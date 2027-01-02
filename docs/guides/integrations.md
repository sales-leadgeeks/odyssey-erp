# Integration Boundaries

The [authoritative feature matrix](../reference/feature-matrix.md) is the release
status source. The [module catalog](../reference/module-catalog.md) is the capability
inventory. In this guide, **Implemented** means a scoped code path exists; it does not
mean integration-complete or production-certified. The cross-connector architecture,
sequencing, and acceptance gates are defined in the [External Integrations Plan](external-integrations-plan.md).

| Integration | Status | Boundary |
|---|---|---|
| Public REST API | Partial | `/api/v1` and `/api/v2`; API keys with a page, scopes, authenticated `/me`, projects, readings of devices, and [reading documents](#reading-documents). It creates projects only |
| Devices | Implemented | Sensors of machines and test equipment send what they measure to `/api/v1`, see [Devices](#devices). No protocol of a machine (MQTT, OPC UA, Modbus) is spoken: a gateway has to translate |
| Webhooks | Implemented | [Others are told](#webhooks) of orders, deliveries, invoices, payments and master data; signed, repeated, delivered to public addresses only |
| SMTP/email | Implemented | Worker-owned SMTP delivery for transactional email; credentials remain environment configuration |
| PDF/Gotenberg | Implemented | Server-side document rendering, through one client (`report/gotenberg.go`); the pages answer 502 while Gotenberg is down. |
| Indonesian tax/Coretax export | Code-complete; release validation pending | Versioned XML export and hashes; official portal/XSD acceptance remains an external gate |
| Banking statement import | Code-complete | CSV/OFX statement import; no live bank API connection |
| **Connector foundation** | **Code-complete; integration partial** | Provider-neutral `ProviderAdapter` interface, vault-encrypted `SecretRef`, transactional outbox/inbox, deduplication, canonical event routing to domain modules, and `/settings/integrations` administration UI |
| **Payment gateways — Midtrans** | **Code-complete; certification pending** | Snap checkout intent, SHA-512 webhook signature verification, monotonic payment lifecycle transitions, expiry/refund commands, status recovery, payout equation checks, and automatic AR invoice allocation via worker outbox. Sandbox mode default; production requires structured credentials with `is_prod=true`. |
| **Payment gateways — Stripe** | **Code-complete; certification pending** | Checkout pages for invoices, signed notices of payments, refunds and disputes, refunds, and status lookup. Amounts are exact in every currency. |
| **Payouts to suppliers — Midtrans Payouts (Iris)** | **Code-complete; certification pending** | Payment batches go out through the provider, results are asked for and booked, unclear payments are resolved by people, money that comes back is reversed ([guide](supplier-payment-batches.md#through-a-payment-provider)); tested against a stand-in with the paths and fields of the provider's own client. The key has to be one of the Payouts API; the BI-SNAP interface of the provider collects money and is refused. Real money only with `APP_ENV=production` and `is_prod=true`, and there no other key is taken. |
| **Payment gateways — MockPay** | **Development-only** | Test-only adapter for local and CI environments |
| **E-commerce — Shopify** | **Code-complete; certification pending** | Orders become drafts of sales orders, the shop is told what was shipped and what can still be sold; each behind a switch that is off ([guide](web-shops.md)). Tested against a stand-in with the paths and fields of the provider's own client; nobody has tried it against a real shop. Lost notices are not found by themselves. |
| **Shipping — DHL Express** | **Code-complete; certification pending** | Parcels of a load are booked with their label and a courier, once even if an answer is lost, and followed until they arrive; each behind a switch that is off ([guide](carriers-by-interface.md)). |
| **Object storage — AWS S3** | **Code-complete; integration partial** | Board-pack and document storage of the server, and [scheduled reports](reports.md#connected-storage) of a company in a bucket that it connects itself, through S3-compatible `PutObject`; tested against a stand-in. An `endpoint` has to be an https address on the internet. |
| **OIDC / identity providers** | **Code-complete; certification pending** | Vault-resolved issuer/client configuration, live discovery/JWKS verification for back-channel logout, and SCIM provisioning/deprovisioning calls. |
| **WhatsApp** | **Code-complete; certification pending** | Notices reach the phones of people who have confirmed their number, with approved templates; states come back, and what fails goes by email. Off until a company switches it on ([guide](whatsapp.md)). Tested against a stand-in; nobody has tried it against a real account. |
| SMS or push providers | Planned | SMS fallback and client-dependent push delivery are specified; no provider is implemented |
| External BI tools | Planned | Versioned, company-scoped export contracts are specified; no managed BI connector is implemented |

Integrations must preserve company scope, avoid logging secrets, use idempotency for retries, reject unverifiable callbacks, and record failures without silently changing source-document state. See [`horizon-mvp.md`](horizon-mvp.md) and [`security.md`](security.md).

## Runtime safety

Provider adapters resolve `Connection.SecretRef` through the application vault. Production requires `APP_MASTER_KEY`; a missing vault is a startup/configuration failure and never falls back to simulated credentials. Set `CONNECTORS_DEVELOPMENT_MODE=true` only in an isolated development or test process when explicit local fakes are required. The default is `false`.

Webhook inbox keys use provider event IDs where available and a SHA-256 payload key otherwise. This prevents identical callbacks from being accepted repeatedly even when a provider omits an event ID. Outbound commands retain their durable outbox correlation and command IDs as provider idempotency keys where the provider supports request headers; S3 exports use deterministic object keys.

## Looking after a connection

The list under `/settings/integrations` leads to a page for each connection (`org.view`; changes need `org.edit`):

- **State:** the worker asks each provider every hour whether the connection works. After one failure it asks again five
  minutes later; after the second the connection does not work, no new payment batch can be sent through it, and people
  with `org.edit` are told. Batches that were sent before go on. It is asked every ten minutes until the provider takes it
  again; then it works again by itself. "Check now" asks at once.
- **Secret:** a new one is tried first and stored only if the provider takes it, unless somebody says otherwise, for a
  provider that is down. It has to belong to the same account: payments that are on their way are looked up with it. Notices
  that were signed with the old secret are refused; providers send them again. Values of the secret that a provider repeats
  in its answers are taken out before anything is shown, stored or sent.
- **What was sent:** commands with their attempts, the answer of the provider, and why it refused. Those that have stopped
  come first and can be sent again or closed, see the [runbook](payment-recovery.md#dead-letter-recovery).
- **What was received:** notices, and whether they were handled.
- **Mappings** (marketplaces): the numbers of the provider for products (by SKU), customers and warehouses. Orders are
  mapped when they are taken over, and keep that, so that none comes twice.
- **What is done by itself** (marketplaces): the switches of a shop, how its last run went, and what it refuses. See
  [Web shops](web-shops.md).
- **Loads that this carrier takes** (DHL Express): the two switches, and bookings that need somebody. See
  [Booking a carrier](carriers-by-interface.md).

News between modules that could not be handled ten times, such as a finding from production for a product that does not exist,
are listed below the connections with the reason. Put it right and try again, or close it. News about payments are under
`/finance/ar/online-payments`.

## Devices

Sensors and test equipment have no session. They send JSON to `/api/v1`, which only `full` serves, with an API key in the
header `X-API-Key`:

| Address | Scope of the key | Items |
|---|---|---|
| `POST /api/v1/cmms/readings` | `cmms.readings.write` | `readings`: `sensor` (code), `key`, `at`, `value` |
| `POST /api/v1/qms/results` | `qms.results.write` | `results`: `equipment` (number on the page of the measurements), `key`, `at`, `serial`, `test`, `pass`, and `data` with anything else |

- **The company** is that of the key. Sensors and equipment of another one are not known.
- **`key`** is a text of up to 100 characters, or a number, that the device chooses, such as a counter. The same key and `at`
  of the same sensor or equipment are stored once, so a device repeats a delivery, unchanged, until it has an answer. A
  counter may begin again, for example after a loss of power: with another time it is another item. The same key and time
  with other content are refused, and the first one stays.
- **`at`** is the time of the measurement with its zone (RFC 3339), not that of sending: it stays the same when the item is
  sent again. Clocks may be five minutes ahead; anything later is refused. So is what is more than a year old, as many
  clocks begin at 1970 after a loss of power: the device has to set its clock first.
- **The log** of the server has a warning for each known sensor or equipment whose items were refused because of the key or
  the clock ("items of a device refused"), as nobody else may notice that nothing arrives any more.
- **The answer** has `stored`, `repeated` and `refused`, with position, key and reason of each item that was refused. A
  field of another kind than it should be is refused in its item only.
  Those will be refused again; the others were stored. The status is 200, or 422 when every item was refused.
- **Limits**: 500 items and 256 KB for a call, 5 calls a second for a key (20 at once). Beyond that the answers are
  400, 413 and 429.

`/api/v1/openapi.json` describes both. The pages `/cmms/sensors` and `/qms/measurements` show an example. The JSON routes
`/cmms/iot/readings` and `/qms/ate/results` stay for people who are signed in; what they enter is in the audit trail.

Somebody with `api.manage` makes keys under `/settings/api`: a name, what the key may do, and the day on which it ends, if
there is one. The key is shown once. Give each device its own, so that revoking it stops one of them only. The page shows
when a key was last used. A program that has a key with the scope `api.manage` can do the same with `POST /api/v1/keys`
and `POST /api/v1/keys/{id}/revoke`. A key that it makes has at most its own scopes, ends when it ends, and is revoked with
it. Closing the account of a person does not revoke the keys that they have made, but these
[read no documents](#reading-documents) any more: the page shows whose they are.

## Reading documents

A program that was told of something by a [webhook](#webhooks) reads the rest under `/api/v2`: `aggregate.id` of the event is the id
in the address. Each kind also has a list of what has changed. Only `full` serves it, and it only reads.

| Address | Events | Scope of the key | Right of the person |
|---|---|---|---|
| `/sales-orders` | `sales_order` | `sales.read` | `sales.order.view` |
| `/deliveries` | `delivery` | `sales.read` | `delivery.order.view` |
| `/invoices` | `invoice` | `receivables.read` | `finance.ar.view` |
| `/credit-notes` | `credit_note` | `receivables.read` | `finance.ar.credit_note.view` |
| `/payments` | `payment` | `receivables.read` | `finance.ar.view` |
| `/purchase-orders` | `purchase_order` | `purchasing.read` | `procurement.view` |
| `/goods-receipts` | `goods_receipt` | `purchasing.read` | `procurement.view` |
| `/supplier-invoices` | `supplier_invoice` | `payables.read` | `finance.ap.view` |
| `/supplier-payments` | `supplier_payment` | `payables.read` | `finance.ap.view` |
| `/products` | `product` | `masterdata.read` | `master.view` |
| `/customers` | `customer` | `masterdata.read` | `sales.customer.view` |
| `/suppliers` | `supplier` | `masterdata.read` | `master.view` |
| `/projects` | `project` | `projects.read` | `projects.view` |

**Whose rights count:** those of the person who made the key, in the company of the key, at every call. When that person loses
the right, leaves, or has a closed account, the key reads nothing here any more, although it is still valid for other things: somebody
who stays has to create a new one. Roles that are limited to a branch do not count.

All fields are described in `/api/v2/openapi.json`. One invoice:

```http
GET /api/v2/invoices/7
X-API-Key: odk_…
```

```json
{"data": {
  "id": 7, "number": "INV-2701-00007", "status": "POSTED", "changed_at": "2027-01-02T10:15:00.123456+07:00",
  "customer": {"id": 3, "code": "C3", "name": "Toko Maju"},
  "order": {"id": 4, "number": "SO-2701-0001"}, "delivery": {"id": 2, "number": "DO-202701-00001"},
  "issued_on": "2027-01-02", "due_on": "2027-01-16", "currency": "IDR",
  "subtotal": "26260.5000", "tax": "2888.6600", "total": "29149.16", "open": "9149.1600",
  "opening": false, "posted_at": "2027-01-02T10:14:00.5+07:00", "voided_at": null, "void_reason": "",
  "lines": [{
    "product": {"id": 13, "sku": "BOLT", "name": "Bolt"}, "description": "Bolt",
    "written": {"unit": "CTN", "quantity": "3.0000", "price": "8753.5000"}, "base": {"unit": "PCS", "quantity": "21.0000"},
    "discount_percent": "0.00", "tax_percent": "11.00", "subtotal": "26260.5000", "tax": "2888.6600", "total": "29149.1600"}],
  "payments": [{"id": 5, "number": "PAY-2701-00001", "amount": "20000.0000"}], "credit_notes": []}}
```

- **Money and quantities** are text with a point, as JSON has no exact numbers. Do not read them as binary floating point.
- **`written`** is the line as it stands on the document, in the unit in which it was sold or bought, and `base` the same in the base unit
  of the product, in which stock counts. `price` is for one of `unit`. See [units](units.md).
- **`open`** is what is still owed, and zero for drafts and what was voided. A payment that was taken back is listed again, below zero.
- **Links** have the id and the number. A document names those it was made from, and not what was made from it later: a delivery names
  its order. What is missing is `null`. Documents from the opening balances have `"opening": true` and no lines.
- **Received and billed** quantities in the lines of a purchase order are those of this moment. Receipts and supplier invoices change
  them, and have lists of their own; the order does not count as changed by them.
- **Personal data:** e-mail, telephone, address and tax number are only on `/customers` and `/suppliers`. A delivery names its driver.

What has changed, here the payments of customers:

```http
GET /api/v2/payments?changed_since=2026-12-31T00:00:00%2B07:00
X-API-Key: odk_…
```

```json
{"data": [{
  "id": 5, "number": "PAY-2701-00001", "changed_at": "2027-01-02T10:15:00.123456+07:00",
  "customer": {"id": 3, "code": "C3", "name": "Toko Maju"}, "order": null,
  "paid_on": "2027-01-02", "method": "TRANSFER", "note": "", "currency": "IDR", "amount": "20000.00", "unused": "0.00",
  "advance": false, "opening": false, "reverses": null, "reversed_by": null, "refunds": null}],
 "next": "1798863300123456-0", "more": false, "complete_until": "2027-01-02T11:15:00.123456+07:00"}
```

1. Begin without anything, which gives all there is, or with `changed_since`.
2. Store what is in `data` by its `id`, and then `next`. Lines are not in the list; ask for the document if you need them.
3. Ask again with `?cursor=` and that `next`: at once if `more` is true, otherwise whenever you like. `next` is also there when the
   list is empty. Do not put one together yourself.

- **The order** is that in which they have changed, a change of a line or of what was paid included, and nothing else can be
  chosen. What changes while a program reads moves to the end. So it may come twice, and nothing is missed.
- **`status`** limits the list: `?status=POSTED,PAID`. Payments have none. A document that gets another status is no longer on such a list, and
  nothing says so; leave `status` out to hear of it. `limit` is 1 to 100, and 100 if it is left out.
- **Drafts** are on the lists, too. Products, customers and suppliers are `ACTIVE` or `INACTIVE`. Products and suppliers that
  all companies share are there for each of them.
- **What is being written** at this moment comes later: a list ends before the oldest change that has not been finished, so a long
  import holds back what came after it until it is through. `complete_until` is that end: when `more` is false, everything that has
  changed before it has been told. If it is about now, there is nothing new; if it stays long ago, something is held back. After that
  a few may come twice.
- **Deleted** is almost nothing here. Only opening balances that somebody withdraws take their invoices and payments with them. No
  list tells of that, and their id is not found.
- **`/projects`** is older: its list has `limit` and `offset`, and, like creating one, asks for the scope only, not for the rights or the account of the person.

Answers other than 200 have a reason:

```json
{"error": {"code": "Not Found", "message": "The requested item was not found."}}
```

| Status | Why |
|---|---|
| 400 | A parameter that does not exist or cannot be read |
| 401 | The key is missing, was revoked or has ended |
| 403 | The key does not have the scope, or the person who made it does not have the right |
| 404 | The company of the key has nothing with this id, or does not use the module |
| 429 | More than 60 calls a minute from one address, for all keys together. Wait for the next minute |
| 503 | Somebody changes the database with another user than that of the program, so the end of the list is not known. Ask again after `Retry-After` |

If 503 stays, somebody has left a transaction open in the database. Should such users be at work all the time, give the one of the program
`GRANT pg_read_all_stats`; then a list only ends before their change.

## Webhooks

Under `/settings/api` (`api.manage`, `full` only) an address is subscribed to events: orders, deliveries, invoices, notes,
payments, purchase orders, receipts, products, customers, suppliers and projects. The list is on the page and in
`/api/v1/openapi.json`. Whatever makes it happen, a page, the worker or an import, the event is written down in the same
transaction (migration 000252), so what is rolled back is not announced and nothing is forgotten.

People can only send elsewhere what they may see here: invoices need `finance.ar.view`, credit notes `finance.ar.credit_note.view`, customers `sales.customer.view`, and
so on. For a subscription that a program makes, the rights of the person who made its key count.
An event has the head of a document; its lines can be [read](#reading-documents).

The worker sends each event within a minute, as JSON with `POST`:

```json
{"event_id": "…", "event_type": "invoice.posted", "occurred_at": "…", "company_id": 1, "schema_version": "1.0",
 "aggregate": {"id": 7, "number": "INV-7", "status": "POSTED", "currency": "IDR", "total": 250000.00, "customer": {"id": 3, "code": "C3", "name": "…"}}}
```

- **Signature:** `X-Odyssey-Signature` is the HMAC-SHA256 of `X-Odyssey-Timestamp`, a dot and the body, in hexadecimal, with
  the secret that the page shows once. Refuse others, and timestamps that are more than some minutes old.
- **Repeated:** anything but an answer of the 200s within ten seconds is tried again after 2, 4, 8 minutes and so on, eight
  times in all. Then somebody sends it again on the page. An event can arrive more than once and out of order: keep
  `event_id`, and compare `occurred_at`.
- **Left alone:** an address that does not answer, or answers 429 or in the 500s, gets nothing for one minute, then two, four
  and so on up to half an hour, and the others do not wait for it. When it has taken nothing for three days, what has
  waited that long is given up. Another answer in the 400s, such as 422, refuses that delivery only.
- **Once:** `invoice.posted` is sent when an invoice is posted, not when a reversed payment opens it again; that is
  `invoice.reopened`.
- **Paused**, an address is not told of what happens meanwhile; what was waiting is sent when it goes on, within 30 days.
- **Closed accounts:** while the account of the person who subscribed is closed, nothing is sent, and the page says so. What waits goes out
  if the account is opened again within 30 days. Let somebody else subscribe.
- Deliveries are forgotten 30 days after they were sent or given up, as they name people.

Secrets are sealed with `APP_MASTER_KEY`. Those of earlier releases, which were sealed with `SESSION_SECRET`, are sealed
anew when they are used; change `SESSION_SECRET` only after every address has been sent something.

## Provider credential payloads

Connections are created at `/settings/integrations`, with `org.edit`, for the active company. The page shows what the secret of each provider looks like and, for each connection, the address that belongs into the settings of the provider: `APP_BASE_URL/webhooks/connectors/<company>/<connection>`.

A new connection is disabled. Enabling it asks the provider: it becomes `healthy`, or `action_required` with the reason on the page. While it is disabled, no payment page is made with it, its commands wait, and notices are answered with 503 so that the provider sends them again.

A provider can only be chosen when its adapter is part of the running program. MockPay is there only with `CONNECTORS_DEVELOPMENT_MODE=true`. OIDC, for [single sign-on](sign-in.md#single-sign-on), needs `APP_BASE_URL`. The secret is encrypted with `APP_MASTER_KEY` and has at most 8,000 bytes.

The integration administration flow encrypts the provider credential JSON before storing it in `Connection.SecretRef`. The following fields are the provider contract; they are a schema reference for the administration/API layer, not a reason to insert plaintext secrets directly into the database:

| Provider | Required fields | Optional fields |
|---|---|---|
| Midtrans | `server_key` | `is_prod` (defaults to `false`), `base_url` (provider-compatible HTTPS endpoint) |
| Stripe | `api_key`, `webhook_secret` | — |
| AWS S3 | `access_key_id`, `secret_access_key`, `region`, `bucket` | `session_token`, `endpoint`, `use_path_style` |
| WhatsApp | `access_token`, `phone_number_id`, `business_account_id`, `app_secret` | — |
| DHL Express | `api_key`, `api_secret` | `account_number` (to book), `test`, `base_url`, `webhook_secret` |
| Shopify | `shop_url`, `access_token` | `app_secret`, `webhook_secret` |
| OIDC | `issuer`, `client_id` | `client_secret`, `scim_endpoint`, `scim_token` |

Provider adapters decrypt these values only while handling a request. They must not log credential payloads or retain decrypted secrets in long-lived adapter state. `AllowPlaintextCredentials` exists only for in-process provider contract tests and must not be enabled by application wiring.

## Payments of invoices

Customers with access to the portal find a button for each connected provider in
the list of their invoices. Staff can start the same payment and send the link:
on a posted invoice, under **Pembayaran online / Online payments**, users with
`finance.ar.edit` create a payment link for what is open and send it to the customer. While a
link for the same amount is open, the same one is shown again.

```text
notice of the provider -> signature -> stored -> applied, all in one transaction:
    canonical event, state of the payment, news for the other modules, "processed"
news (outbox) -> worker -> payment on the invoice, with ledger, tax and audit
```

- A payment is booked for the invoice for which its link was made, with the amount and
  currency that the provider reports, on the day it says. What exceeds the balance stays on
  the account of the customer. A payment in another currency than the invoice is not booked.
- A notice about a payment that was not started here is kept as an open issue. Another shop
  may use the same merchant account.
- Midtrans payments count when the fraud check has accepted them.
- Notices may be repeated and come in any order. A status lookup every five minutes finds the
  ones that never came, and goes the same way.
- **Refund** needs `finance.ap.payment` as well. When the provider confirms it, that amount is booked as a refund on that
  day: from unused money of the payment first, and then from the invoice, which is owed again by it.
- Money for an invoice that is paid or voided stays on the account of the customer. That, a dispute, a refund that failed
  and news that could not be booked are listed under **Receivables, Online payments**, with what to do about each; see
  [payment recovery](payment-recovery.md#what-needs-a-person).
- For Stripe, let the notification address have these events: `checkout.session.completed`, `checkout.session.expired`,
  `checkout.session.async_payment_succeeded`, `checkout.session.async_payment_failed`, `charge.succeeded`,
  `refund.created`, `refund.updated`, `refund.failed`, `charge.dispute.created` and `charge.dispute.closed`.
- The web application asks Midtrans about each of its notices, so it needs to reach its API, like the worker.
- A payment made online cannot be reversed by hand before the provider has given it back.

## Events between modules

The worker leases one event of `outbox_events` at a time. A failure waits 2, 4, 8 minutes and
so on, an hour at most, ten times in all. What cannot succeed, or what nobody handles, is
parked with the reason and never counts as delivered:

```sql
SELECT id, company_id, event_type, created_at, last_error FROM outbox_events
WHERE published_at IS NULL AND publish_attempts >= 10 ORDER BY id;
```

## Midtrans sandbox certification

Run the deterministic provider-compatible sandbox contract with:

```bash
make midtrans-sandbox-certify
```

The gate covers Snap checkout, duplicate and out-of-order callbacks, expiry,
partial and full refunds, gross/fee/tax/net/payout reconciliation, and recovery
after a provider-accepted checkout whose response times out. It asserts that a
callback replay cannot regress a terminal intent or create a second confirmation.
The test uses an injected sandbox transport and never requires credentials.

External Midtrans certification still requires a merchant sandbox account and
operator evidence for customer completion, provider expiry timing, refund bank
confirmation, and payout reporting. Keep those credentials outside the test
fixtures; the live connector defaults to the Midtrans sandbox unless
`is_prod=true` is explicitly configured.

## Payment reconciliation operations

See the [Payment Connector Recovery Runbook](payment-recovery.md) for operator
queries, refund triage, dead-letter replay controls, and metric alerts.

The worker runs `payments:reconcile` and `connectors:dead_letter_audit` every five
minutes. Reconciliation checks stale `CREATED`, `PENDING`, `AUTHORIZED`, `CAPTURED`,
`SETTLED`, and `PARTIALLY_REFUNDED` intents through adapters that implement status
lookup, then applies the same monotonic reducer used by callbacks. Each pass stores
run counts and duration evidence in `payment_reconciliation_runs`.

Lookup failures, unmapped provider statuses, missing local intents, and invalid state
transitions are persisted as open `payment_reconciliation_issues`. The worker sends
deduplicated in-app/email notifications to company administrators and resolves the
issue when a later provider lookup succeeds.

Refund requests are persisted before their `payment.refund` command is queued. They
move through `PENDING` → `PROCESSING` → provider-confirmed `PARTIALLY_REFUNDED` or
`REFUNDED`; a command that exhausts retries becomes `FAILED`. Connector dead letters
are retained in `connector_dead_letter_events`, told once, and [sent again](#looking-after-a-connection)
by people only.

Recovery counters are exposed on the worker's `WORKER_METRICS_ADDR` endpoint
(default `:9091`) as Prometheus metrics, including
`odyssey_payment_recovery_transitions_total`,
`odyssey_payment_reconciliation_issues_total`,
`odyssey_payment_refund_status_total`, and
`odyssey_connector_dead_letters_total`.

## Adding a New Provider

1. Create `internal/connectors/providers/<name>/adapter.go` implementing `connectors.ProviderAdapter`.
2. Resolve credentials through `ProviderOptions.ResolveSecret`/the application vault — never store keys in struct fields or accept plaintext production secrets.
3. Register the adapter in both `cmd/odyssey/main.go` and `cmd/worker/main.go`.
4. Add a test file `adapter_test.go` covering: signature verification (valid, invalid, wrong key, malformed), webhook translation (all status paths), command dispatch (supported and unsupported), retry/idempotency behavior, and a provider sandbox contract using an injected HTTP transport.
5. Update this document and `ROADMAP.md`.
