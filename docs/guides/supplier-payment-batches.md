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
| Send batches through a connected payment provider ([below](#through-a-payment-provider)) | off: a file |
| [Forecast](cash-forecast.md) every morning, and for how many weeks | off, 13 weeks |
| Receivables that are later than so many days are not expected any more | 30 days |
| Day of the following month on which VAT, withheld income tax and BPJS are due: an assumption, not advice | the last, 15, 10 |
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
payment is taken out or the hold is released; of a batch that goes through a provider, only
the payment to that account is left out. Whoever recorded an account does not release it.

Accounts are never edited: a new number is a new account, approved anew. Every
step is in the audit trail with who took it (`treasury_payment_batch`,
`treasury_supplier_bank_account`).

## The file

A CSV with one line for each account that gets money: `Reference`, `Beneficiary`
(the holder, or the supplier), `Bank`, `BankCode`, `AccountNumber`, `Amount`,
`Currency`, `Invoices`. It is kept as it was made and can be downloaded again.
Formats of particular banks are not made; the file is what a person or a small
program turns into them.

## Through a payment provider

Served by `full`, and by `v0.11-finance` in the finance sandbox only. A person with `org.edit`
connects **Midtrans Payouts (Iris)** at `/settings/integrations` with the API key of a creator,
and enables it; the program then asks the provider whether it takes the key. Outside
`APP_ENV=production` keys for real money are refused, so that a copy of a database pays
nobody; in production every other key is refused, as nothing may be booked that nobody was
paid. When the rules of the company allow it, an approved batch in rupiah can be sent
through the connection instead of being exported (`finance.payment.execute`).

The worker sends each payment once a minute, and looks at its account and at the hours of the
bank in the last moment: a payment to an account that is on hold by then, or through a
connection that is switched off, is not made, and one
after the cut-off time waits for the next day on which the bank is open. It asks for results
every five minutes. A payout may need the approval of a person in the portal of the provider.

| On the page of the batch | Meaning | What people can do |
|---|---|---|
| Not sent yet | The worker has not sent it, or the provider could not be reached (the reason is shown) | Send again, or stop it |
| Accepted, not paid yet | The provider has it | Stop it; the provider refuses that when it is too late |
| Unclear whether it arrived | The connection broke while it was sent, or the provider gave an answer that is neither a yes nor a no. It is never sent a second time by itself | Look in the portal for the reference shown. **Found**: enter its number; the provider is asked and has to name the same reference and amount. **The provider does not have this payment**: somebody other than the sender says so (`finance.payment.approve`) |
| Paid in part | The provider has paid less | Say that the rest will not be paid; the provider is asked first |
| Paid | It is booked: payable, withheld tax, exchange difference, fee, bank account | |
| Not paid | Refused, stopped or not sent, with the reason | Put the invoice into another batch |

What the provider has paid is booked in any case, also when the account was put on hold
afterwards, on the day that the provider names, or today when the books of that day are closed.
If it cannot be booked, for example because an account mapping is missing, it is tried again
every five minutes, and holders of the finance roles are told. A batch is finished when none of
its payments is on its way.

If the bank or the provider sends money back that had been paid, somebody who records payments
reverses the payment on its page and confirms that the money is back. Fees of the provider stay
an expense.

## Programs

The paths of the actions take JSON as well: `POST /finance/treasury/batches`,
`/batches/{id}/items`, `/submit`, `/approve`, `/export` (answers with the file),
`/settle`, `/cancel` and `/execute`, and `POST
/finance/treasury/suppliers/{id}/bank-accounts`.
