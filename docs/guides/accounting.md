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
  An entry can have any number of lines. It is in the month of its date.
- A manual journal that comes again every month, such as rent: post it once, open it, and choose **Repeat every month** with
  a day. In a shorter month it is due on the last day. What is due waits at `/accounting/journals/repeating`, and those with
  `finance.gl.edit` are told in the morning. **Nothing is posted by itself:** somebody opens the prepared entry, changes the
  amounts if they differ, and posts it, or skips the month with a reason. Each month is posted once; after a void it waits
  again, after a reversal it does not. Lines that were changed are used for the following months only if that is ticked.
- A payment that bounced or was entered wrongly is taken back under **Balik / Reverse** in
  `/finance/ar/payments`, or on the page of a supplier payment. The reversal is a payment of
  its own, with the opposite sign and `-R` after the number, on the day that is chosen. Its
  invoices are open again, and the journal, exchange differences and tax withheld are taken
  back on that day, which needs an open accounting period and tax period. A payment that a
  provider settled goes back through the provider. Not part of `v0.10-core`.
- Money that comes or goes before there is an invoice is an [advance](advances.md), on an account of its own.
- Money that settles no invoice is on `/finance/ar/credits` and `/finance/ap/credits` (from the
  list of payments). It comes from a payment of more than its invoice, or from a credit or debit
  note for an invoice that was paid already: the note takes money of the latest payment off the
  invoice. Use it for another open invoice of the same customer or supplier, which needs no
  journal, or record that it was paid back, which posts one (`ar.payment.ar` against
  `ar.payment.cash`, or `ap.payment.cash` against `ap.payment.ap`; the ledger account of a
  [bank account](banking.md) takes the place of the cash account when the refund names one). A refund that was recorded
  by mistake can be taken back. The ageing shows unused money with a minus, so that its total
  is that of the control account. Tax that was withheld with the money is given back with
  it ([guide](tax-compliance.md#tax-withheld-from-suppliers)). In a foreign currency the ledger keeps unused money at the rate of its payment: a
  note takes back the exchange difference of the part that it frees, using it for an invoice with
  another rate brings a new one, and money that is paid back is booked at the rate of its day. Not
  possible: paying back by hand what a payment provider settled. Not
  part of `v0.10-core`.
- Statements are imported and matched at their account, under `/finance/banking/accounts`; `/accounting/banks/statements` lists them.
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
