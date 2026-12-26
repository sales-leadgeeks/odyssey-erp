# Payment Connector Recovery Runbook

This runbook covers provider-status recovery, unmatched-payment alerts, refund
state persistence, connector dead letters, and worker metrics. It applies to the
payment connector worker and is separate from bank-statement reconciliation.

## Runtime contract

The worker registers two scheduled tasks:

| Task | Schedule | Scope |
|---|---:|---|
| `payments:reconcile` | every 5 minutes | Checks up to 100 stale payment intents through a provider status API |
| `connectors:dead_letter_audit` | every 5 minutes | Tells about commands and news that have stopped, and asks the providers of connections that are due |

Reconciliation takes the payments whose last lookup (`payment_intents.looked_up_at`) is the
longest ago, so that none of them holds up the others:

| State | Asked again after | Until |
|---|---|---|
| `CREATED`, `PENDING`, `AUTHORIZED` | two minutes | 180 days after the start |
| `FAILED` (another card may be tried) | two minutes | two days after the start, and once after that |
| `CAPTURED`, `SETTLED`, `PARTIALLY_REFUNDED` | a day, for refunds whose notice was lost | 180 days after the start |

A link that nobody has opened is unknown to the provider. That is no issue, and after two days
the payment is `EXPIRED`.

A lookup is passed through the same rules as a webhook, and books what it finds. News without
money (pending, failed, expired) is ignored when newer news is known. News of money counts
whenever it arrives, on the day the provider names: a payment, a refund, a dispute, and a
cancellation or refusal after the money had come, which takes the whole payment back.

A notice of Midtrans only says that there is news. Its signature does not cover the state of the payment, so the
program asks Midtrans what the state is, and answers 503 when it gets no answer; the notice then comes again.

## What is booked

| News | In the books |
|---|---|
| A payment | It settles its invoice. What was paid beyond the open amount is unused money of the customer |
| A payment for an invoice that is paid or voided | Unused money of the customer, and an issue: use it for another invoice, or refund it on the page of its invoice |
| A refund, whole or in part | A refund of the payment, once for each name that the provider gives it. It takes unused money first, and then money of the invoice, which is owed again by that amount. A credit note may settle it, before or after |
| A refund that failed after it had been reported | The refund is taken back; the money is unused money again, and an issue says so |
| A dispute | Nothing yet, and an issue. When it is lost, a refund; when it is won, the payment stands and the issue is closed |

News about one payment are booked one after the other, in the order in which they came; what cannot be booked holds up
what comes after it. A refund that the provider has reported as failed stays failed, also if the news that it was made
comes later.

Exchange differences of a payment go back with the part that is refunded, at the rates of the payment and the invoice.

Run the worker and web application from the same release commit. Apply migration
`000120_payment_reconciliation_operations` before starting a worker that contains
these tasks. When upgrading, stop the earlier worker before the new web application starts: it
does not understand the events that the new one writes.

Customers may try to pay several times on one page. News about one attempt does not change what
another one paid, and after a payment was taken back the next one is booked under a number of its
own (`PAY-ONL-…-2`).

Connections reach public addresses only, whatever address was entered, follow no redirects and use
no outbound proxy (`HTTPS_PROXY` is ignored).
In `CONNECTORS_DEVELOPMENT_MODE` they reach every address.

## Durable evidence

The following tables are the operational source of truth:

- `payment_reconciliation_runs` — one row per scheduled pass, including status,
  scanned/recovered/matched/unmatched counts, refund count, and error text.
- `payment_reconciliation_issues` — deduplicated open/resolved issues for provider
  outages, lookup failures, unmapped statuses, missing intents, and state mismatches.
- `connector_dead_letter_events` — connector commands that exhausted five attempts,
  including provider, correlation ID, error, alert, and replay timestamps.
- `payment_refunds` — refund request and provider-confirmation state. A request is
  persisted before its `payment.refund` outbox command is queued.

Useful read-only triage queries:

```sql
-- Recent reconciliation runs
SELECT id, started_at, finished_at, status, scanned_count, recovered_count,
       matched_count, unmatched_count, unsupported_count, error_count,
       refunds_persisted, error_message
FROM payment_reconciliation_runs
ORDER BY started_at DESC
LIMIT 20;

-- Open payment issues, oldest first
SELECT id, company_id, connection_id, payment_intent_id, provider,
       provider_reference, issue_type, expected_status, observed_status,
       last_seen_at, alerted_at, details
FROM payment_reconciliation_issues
WHERE status = 'OPEN'
ORDER BY last_seen_at ASC;

-- Unreplayed connector dead letters
SELECT d.id, d.company_id, d.connection_id, c.provider, d.command_type,
       d.correlation_id, d.attempts, d.dead_lettered_at, d.alerted_at,
       d.error_message
FROM connector_dead_letter_events d
JOIN connector_connections c
  ON c.id = d.connection_id AND c.company_id = d.company_id
JOIN connector_outbox_commands o ON o.id = d.command_id AND o.state = 'dead_letter'
WHERE d.replayed_at IS NULL
ORDER BY d.dead_lettered_at ASC;

-- Refunds requiring attention
SELECT r.id, i.company_id, i.connection_id, i.provider_reference AS order_reference,
       r.provider_reference AS refund_key, r.amount, r.currency, r.status,
       r.reason, r.created_at, r.updated_at
FROM payment_refunds r
JOIN payment_intents i ON i.id = r.payment_intent_id
WHERE r.status IN ('PENDING', 'PROCESSING', 'FAILED')
ORDER BY r.updated_at ASC;
```

Do not include secret references, decrypted credentials, or raw provider payloads
in tickets or chat messages.

## What needs a person

`/finance/ar/online-payments` (full profile, `finance.ar.view`) lists the open issues of a company with what to do about
each. Whoever has `finance.ar.edit` closes one with a note of what was done, or tries again to book news that could not
be booked, for example because the month was closed. Both are in the audit log. An issue that says more than what somebody has
read is not closed: the page asks to read it first. Closing `NOT_BOOKED` leaves out that one piece of news and goes on
with the next. News are tried ten times over about six
hours before they show up here.

| Kind | Opened by | Closed by |
|---|---|---|
| `NOTHING_OWED`, `UNEXPECTED_NEWS`, `REFUND_FAILED`, `MISSING_LOCAL_INTENT` | news of the provider | a person |
| `REFUND_UNKNOWN` | a refund whose request got no clear answer | news of the refund, closing its command, or a person |
| `NOT_BOOKED` | the scheduled pass, for news that failed ten times | a person, or "try again" |
| `DISPUTED` | news of a dispute | its end, or a person |
| `PROVIDER_UNAVAILABLE`, `LOOKUP_FAILED`, `UNKNOWN_PROVIDER_STATUS`, `STATE_MISMATCH` | a lookup | the next lookup that works |

## Alerts and issue resolution

The worker sends in-app and email notifications to active global administrators and
company-scoped administrators. A given issue is alerted when first opened, when it
reopens, or after the one-hour alert interval. Notification keys include the hourly
bucket so a persistent issue can generate a fresh alert without creating duplicates
inside the same interval.

An issue that a lookup opened is resolved when a later lookup produces an accepted, duplicate, or
out-of-order lifecycle result for the provider reference. If a provider is
unavailable or does not implement status lookup, leave the issue open while the
connection, credentials, or adapter is repaired; the next scheduled pass retries it.

## Refund recovery

Refunds follow this state contract:

```text
PENDING -> PROCESSING -> PARTIALLY_REFUNDED -> REFUNDED
                     \-> REFUNDED
PENDING -> FAILED              (the provider refused it five times, or somebody closed it; a late confirmation still counts)
any -> RETURNED                (the provider says that the money did not reach the customer)
```

The stable refund key is the idempotency boundary. Never create a second refund
request because a command response timed out. Check the provider by the original
order reference and reuse the same refund key. A provider callback or status lookup
persists the returned refund key/amount and advances the local payment intent through
the lifecycle reducer. Terminal provider-confirmed states are not overwritten by a
dead-letter update.

For a `PENDING` or `PROCESSING` refund:

1. Inspect the provider reference, refund key, and latest connector error.
2. Query the provider status endpoint or merchant console using the original order
   reference.
3. If the provider accepted the refund, deliver/allow the callback or reconciliation
   pass to persist `PARTIALLY_REFUNDED` or `REFUNDED`.
4. If the provider rejected it, record the reason and submit a new request only with
   an intentionally new refund key and approved amount.

## Dead-letter recovery

After five failed attempts a command stops (`dead_letter`), and a row is written to
`connector_dead_letter_events`. So does a command during whose last attempt the worker
stopped; it says that nobody knows whether the provider did it. People with `org.edit`
are told once, and together about those of one connection.

`/settings/integrations/{id}` shows them first, with the reason. **Send again** gives a
command five more attempts; before that, check that the provider has not done it
already, for example in its console. **Close** ends it without sending. Both are in the
audit trail. Do not edit the rows in SQL.

Refunds depend on how the attempts ended:

- **The provider refused it every time** (answers in the 400s): the refund is `FAILED` and its amount
  can be refunded again. Ask for it on the page of the invoice; the command cannot be sent
  again, as another refund may have been made since.
- **Nobody knows** (once no answer, an answer in the 500s, or the worker stopped): the refund
  stays `PENDING` or `PROCESSING`, its amount stays reserved, and `/finance/ar/online-payments`
  shows `REFUND_UNKNOWN`. Look at the pages of the provider. Sending the command again uses
  the same key, and first asks the provider which refunds it has made, so that the money goes
  back once. Closing it says that the provider has not made the refund, and frees the amount.
  News of the provider that it was made settle it, too.

## Metrics and health checks

Set `WORKER_METRICS_ADDR` to an internal-only listener; it defaults to `:9091`.
Scrape:

```bash
curl -fsS http://127.0.0.1:9091/metrics \
  | rg 'odyssey_payment_reconciliation|odyssey_payment_recovery|odyssey_payment_refund|odyssey_connector_dead_letters'
```

The recovery metric families are:

- `odyssey_payment_reconciliation_runs_total{status}`
- `odyssey_payment_reconciliation_candidates_total{provider,local_status}`
- `odyssey_payment_recovery_transitions_total{provider,from_status,to_status}`
- `odyssey_payment_reconciliation_issues_total{provider,issue_type}`
- `odyssey_payment_refund_status_total{provider,status}`
- `odyssey_connector_dead_letters_total{command_type}`

Alert when reconciliation runs stop arriving, `PARTIAL`/`FAILED` runs persist,
open issues or unreplayed dead letters grow, or refund states remain `PENDING`,
`PROCESSING`, or `FAILED` beyond the provider's documented SLA. Keep the worker
metrics listener off the public interface.

## Local acceptance

The deterministic Midtrans contract covers duplicate/out-of-order callbacks,
expiry, partial/full refunds, payout equation checks, and timeout recovery:

```bash
make midtrans-sandbox-certify
```

The local contract does not replace merchant sandbox evidence for customer
completion, provider expiry timing, bank-confirmed refunds, payout reports, or
limited-production credentials.
