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

## From the proposal to the payment

| Step | Page | Permission |
|---|---|---|
| Record a bank account of a supplier, with its evidence | `/finance/treasury/accounts` | `finance.payment.propose` |
| Approve or reject it; release one that is on hold | same | `finance.payment.approve` |
| Put an account on hold, or close it, with a reason | same | propose, approve or execute |
| Choose invoices that are due, for a new batch | `/finance/treasury/batches/new` | `finance.payment.propose` |
| Submit the batch | `/finance/treasury/batches/{id}` | whoever proposed it |
| Approve it, or send it back with a reason | same | `finance.payment.approve` |
| Export the file for the bank and download it | same | `finance.payment.export` |
| Say that the bank has paid, and on which day; or that it did not | same | `finance.payment.execute` |

The page offers posted invoices with what is left for the supplier: less payments,
debit notes, tax that is withheld, and what is in another batch already. Suppliers
without an approved account in the currency are shown and cannot be chosen. A
batch is paid from one bank account of the company, which needs an account in the
ledger. Changing what is in a batch takes its approval away, and whoever added a
payment counts as somebody who proposed it. A batch that has not gone out can be
cancelled with a reason, and its invoices can be paid again.

The accounts are looked at again when a batch is approved and when it goes out: one
that has been put on hold or closed meanwhile keeps the whole batch back until its
payment is taken out or the hold is released. Whoever recorded an account does not
release it.

Accounts are never edited: a new number is a new account, approved anew. Every
step is in the audit trail with who took it (`treasury_payment_batch`,
`treasury_supplier_bank_account`).

## The file

A CSV with one line for each account that gets money: `Reference`, `Beneficiary`
(the holder, or the supplier), `Bank`, `BankCode`, `AccountNumber`, `Amount`,
`Currency`, `Invoices`. It is kept as it was made and can be downloaded again.
Formats of particular banks are not made; the file is what a person or a small
program turns into them.

## Programs

The paths of the actions take JSON as well: `POST /finance/treasury/batches`,
`/batches/{id}/items`, `/submit`, `/approve`, `/export` (answers with the file),
`/settle`, `/cancel` and `/execute`, and `POST
/finance/treasury/suppliers/{id}/bank-accounts`.
