# Transaction-level FX operations

Daily transaction FX supports AR/AP. It is separate from the monthly
`fx_rates` table used by consolidation.

## Accounting policy

- Company base currency is configurable and defaults to `IDR`.
- Quotes use `1 transaction currency = N base currency`. The provider quotes the
  other way round; its rates are asked for in US dollars and converted before they
  are stored, which keeps six digits.
- A goods receipt is converted at the rate of the day of receipt and remembers it.
  Without a rate it stays a draft.
- Invoice rates are locked when invoices are posted.
- Payment rates are locked when payments are recorded.
- Amounts and rates are persisted as PostgreSQL `NUMERIC`; AR/AP arithmetic uses exact decimals.

## Daily rate operations

The provider is configured with:

```text
FX_PROVIDER=exchangerate-api
FX_API_BASE_URL=https://open.er-api.com/v6
FX_API_KEY=
FX_BASE_CURRENCY=IDR
FX_FETCH_TIMEOUT=10s
FX_MAX_RATE_AGE=48h
```

Fetches are stored in `fx_daily_rates` and audited in `fx_fetch_runs`. The
worker determines the business date in `Asia/Jakarta`, fetches one rate set for
each configured company base currency, and retries transient failures.

Rates can be entered at `/accounting/exchange-rates` with `finance.fx.override` and,
in an installation with several companies, `org.edit`. Each entry is audited, and
goes before a fetched rate of the same day. A rate serves a document for
`FX_MAX_RATE_AGE` after its day; a rate for today must also have been fetched or
entered within that time.

Manual operations:

```bash
odyssey fx fetch --date 2026-08-01
odyssey fx status --date 2026-08-01
```

The Makefile equivalents are:

```bash
FX_DATE=2026-08-01 make fx-fetch
FX_DATE=2026-08-01 make fx-status
```

Do not expose `FX_API_KEY` to templates, browser code, or logs.

## AR/AP behavior

Invoice posting stores the original currency amount, base amount, rate, rate
date, source, and lock timestamp. Missing or stale local rates reject posting.

Payment allocations calculate realized FX only for the allocated amount. Each payment and
note is rounded by itself, so cents of the invoice may be left when nothing is owed any
more. The one that settles the invoice takes them, and `rounding` on its allocation says how
much, for a reversal to give back. Journal source keys are deterministic and protected by `fx_journal_idempotency`:

```text
AR_PAYMENT_FX:<payment-id>:<invoice-id>
AP_PAYMENT_FX:<payment-id>:<invoice-id>
```

## Revaluation at the end of a month

`/accounting/revaluations` (**Akuntansi > Revaluasi valas**) shows what a company had open in foreign
currencies on the last day of a month, at the rate of that day: invoices of customers and suppliers,
[money that settles none](accounting.md), and what is on bank accounts. Whoever has `finance.fx.revalue` posts the difference to
what the ledger carries, once for each month:

- one journal on the last day, against `ar.invoice.ar`, `ar.payment.ar`, `ap.invoice.ap` and
  `ap.payment.ap`, with gains on `fx.revaluation.gain` and losses on `fx.revaluation.loss`;
- its opposite on the next day, so that payments of the next month are booked against the original rates.

[Advances](advances.md#foreign-currency) are among them only if the company has chosen so, on their accounts.

The month has to be over, and it and the next one have to be open. What was valued stays with the run
(`fx_revaluation_runs`, `fx_revaluation_lines`). If documents or rates of the month change afterwards, the
page of the run says so; undo it with a reason and post it again. On the last day of the month the
control accounts differ from the ageing by the revaluation, as the ageing is at the rates of the documents.

Bank accounts are valued by their account in the ledger: what is on them, without rows of statements that nobody
has booked yet, against the balance of that account. Their difference has a journal of its own on the last day
(`FX.REVALUATION.BANK`) which is not taken back, as money in the bank has no original rate; it holds what was gained
or lost on money that has left as well. Listed and not valued, as nobody could say what the difference is, are:

- an account of the ledger that takes money in several currencies, or that `ar.payment.cash` or `ap.payment.cash`
  names: give each bank account in a foreign currency an account of its own, and name the bank account when a payment
  is recorded;
- an account with rows of a statement that were reconciled by hand, without a journal. Take the reconciliation back, and
  match the row with its entry, or post it. If the payment went to the cash account of all payments, post it against
  that one: this moves the money to where it is. If the row is in a closed period, add the bank account anew with an
  account of the ledger of its own, and transfer the balance. What the old account then has below zero is on the cash
  account of all payments: move it with a journal;
- an account whose opening balance is not in the ledger on that day, or that was added after the month and used in it.

## Local acceptance result

Local FX acceptance gates are complete. The clean schema was migrated through version 61;
the FX account mappings, AR/AP FX columns, fetch-run audit behavior, CLI redaction,
focused tests, tagged integration tests, full test suite, lint, and build all passed.
The exact checklist and command evidence are recorded in
`docs/guides/phase14-p7-acceptance-evidence.md`.

The development `fx fetch` command may return `FAILED` when no live
`EXCHANGERATE_API` key is configured. This is expected safe-failure behavior when the
failure is recorded in `fx_fetch_runs` and the key is absent from output and logs.

## Deployment and acceptance checklist

The implementation is locally certified. It is not production-certified until all of
the following staging and production checks are completed:

1. Back up the database.
2. Deploy the corrected application and worker code.
3. Run `make migrate-up` with the selected `PG_DSN`, including
   `000053_transaction_fx`.
4. Verify migration version and the four `FX` account mappings on staging and
   production.
5. Run database-backed USD AR and USD AP end-to-end tests against PostgreSQL.
6. Start the application and worker processes; confirm the daily FX job is
   deployed and running in `Asia/Jakarta`.
7. Fetch rates and inspect `fx_fetch_runs`.
8. Run post-migration smoke tests for invoice posting, partial payment,
   revaluation, and reversal.

The release gate remains open until staging and production migration execution,
account mapping verification, worker confirmation, and post-migration smoke evidence
are recorded.
