# Accounting Operations

The accounting area is mounted at `/accounting`. It provides chart-of-accounts,
general-ledger, trial-balance, profit-and-loss, balance-sheet, cash-flow, budget,
dimension, report-schedule, and fixed-asset workflows.


## Budgets

A company plans an amount for each month and income or expense account, also for accounts
that all companies share. `/accounting/budgets` lists the accounts with the sum of a
year; the page of an account takes twelve months, or an amount for the year that it
spreads evenly, the last month taking the remaining cents. A month without an amount
has no budget. Changing takes `finance.gl.edit`, refuses a month that somebody else has
changed since the page was opened, and is in the audit log (`budget.changed`).
`/accounting/budget` compares the budget with the ledger. The pages for entering are not
part of `v0.10-core`.

## Operating boundaries

- Post only to an open accounting period; period and journal controls are enforced
  by the accounting services.
- Use the journal workflow for manual entries. Void or reverse a posted entry
  through the available journal actions instead of changing records directly.
- A payment that bounced or was entered wrongly is taken back under **Balik / Reverse** in
  `/finance/ar/payments`, or on the page of a supplier payment. The reversal is a payment of
  its own, with the opposite sign and `-R` after the number, on the day that is chosen. Its
  invoices are open again, and the journal, exchange differences and tax withheld are taken
  back on that day, which needs an open accounting period and tax period. A payment that a
  provider settled goes back through the provider. Not part of `v0.10-core`.
- Reconciliation and statement import are managed under `/accounting/banks`.
- Use the reports at `/accounting/trial-balance`, `/accounting/pnl`,
  `/accounting/balance-sheet`, `/accounting/cash-flow`, and `/accounting/budget`.
  These reports are for the active company; see
  [Company scope of the accounting statements](../reference/reporting-catalog.md#company-scope-of-the-accounting-statements).
  Trial Balance, Balance Sheet and Cash Flow accept an optional
  `as_of=YYYY-MM-DD` query parameter: figures run up to and including that date,
  and cover all dates when it is omitted.

## Related references

- [Account mapping](../reference/account-mapping.md)
- [Period policy](../reference/period-policy.md)
- [Reporting catalog](../reference/reporting-catalog.md)

For database maintenance, use the supported Make targets in
`QUICK_REFERENCE.md`; do not run undocumented jobs or alter accounting data
directly in production.
