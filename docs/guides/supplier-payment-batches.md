# Payments to suppliers in batches

A batch collects payments to several suppliers, is approved by somebody else, and
goes to the bank as a file or through a payment provider. When the bank has paid,
it books the payments in the payables. Served by `v0.11-finance` and `full`.

## Rules of a company

`/finance/treasury/rules` (`finance.automation.manage`) holds what a company
decides about batches, about its cash forecast and about bank feeds. Each change
is in the audit trail with the values before and after
(`finance.automation.rules`), and somebody who saves a page that others have
changed meanwhile is told so.

| Rule | Without a decision |
|---|---|
| Whoever proposes a batch or records a bank account does not approve it | on |
| Whoever sends a batch to the bank has neither proposed nor approved it | on |
| Limit for a payment, limit for a batch, in the currency of the batch | none |
| Cut-off time of the bank | none |
| Working days only: not on Saturdays, Sundays and the holidays listed | off |
| Send batches through a connected payment provider | off: a file |
| Forecast every night, and for how many weeks | off, 13 weeks |
| Fetch transactions of connected banks, and how often | off, once a day |

The limits hold when a batch is approved and again when it is exported. The
cut-off time and the working days hold when it is exported or sent, by the clock
of the business (`Asia/Jakarta`).
