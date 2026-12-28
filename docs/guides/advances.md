# Uang muka / Advances

Money that a customer pays before there is an invoice, or that we pay a supplier before theirs, is an advance. It is on an
account of its own, a liability for customers and an asset for suppliers, and never a receivable or payable below zero. Later
invoices use it, in part or whole; what is left is paid back or stays. Not part of `v0.10-core`.

- Pages: `/finance/ar/advances` (**Piutang > Uang muka pelanggan**) and `/finance/ap/advances` (**Utang > Uang muka kepada
  pemasok**).
- First choose the accounts `ar.advance` and `ap.advance` under [Account mappings](../reference/account-mapping.md). Without
  them no advance can be recorded. They cannot be the accounts of receivables or payables. An advance keeps the account that it
  was recorded on when the mapping changes later.
- Money that is paid **beyond** an invoice, and money that a note frees of an ordinary payment, is
  [unused money](accounting.md) as before, within receivables and payables.

## Recording

Who, how much, the day, and maybe a bank account and an order. The order has to be confirmed (or approved, for a purchase),
of the same party and currency, and takes at most what is left of it without an invoice, less the advances that it has
already. Nothing is sent to anybody and no money moves: the page records what has happened.

**From a statement.** A row of a [bank account](banking.md) that waits has a button for it. The day, the amount and the account
come from the row, and the row is matched at once. Taking the match back leaves the advance.

**From the old books.** The [opening balances](starting-a-company.md#opening-balances) have a part for the advances of each side.
[Webhooks](integrations.md) do not hear of these. The opening can be undone while no invoice uses one, also after a use was taken
back; not if money was paid back, or the use had VAT or withheld tax, which keep their records.

## Using

The page of an invoice names the advances of its customer or supplier, those for its order first, while it is a draft and
after posting. Nothing is used by itself: somebody chooses the advance and the amount. An advance for
another order needs a reason, which is kept in the audit.

- **Planned on the draft.** The page of an invoice in draft takes how much of which advance it uses. That happens in the same
  moment in which the invoice is posted, also when it is posted by itself after matching. If too little is left by then, the
  invoice stays in draft and says so. Nothing is reserved: another invoice can be faster.
- Taking a use back: on the page of the advance, with a reason. The invoice is open again and the money is an advance as before.
- Voiding an invoice frees the advances that it has used, on that day. Payments have to be reversed before.
- A credit or debit note on a settled invoice gives the money back to the advance.
- Paid back: record it on the page of the advance; that can be taken back as well. If an invoice has used some in between, the
  cents of a foreign currency may round another way; that cent is an exchange difference.
- Reversing the advance opens every invoice that used it again. Not possible for one from the opening balances, or while money of
  it was paid back.
- Everything counts on the day when somebody does it. A closed month refuses it.
- Two people who use the same advance at once: the second is told that less is left.

**Withholding tax (PPh) on invoices of suppliers.** If tax has to be withheld from the invoice, it is withheld with the use, on
that day, as with a payment. The amount beside the invoice is what is left after it. Tax that may be due already when the
advance is paid is **not** handled: ask your accountant, and record it by hand.

## VAT

Whether an advance has VAT of its own is a choice of the company, for customers and for suppliers, each from a day on
(`/accounting/advances`, off by default). **It is a choice for the company's accountant**, as is every rate: rates come from the
tax settings, none is in the program.

From that day, whoever records an advance chooses its rate or no VAT. The amount contains the VAT, which is whole in rupiah. For
an advance to a supplier the number of their tax invoice is needed. The books have to be in rupiah.

- The VAT goes to the account of output or input tax, and into the tax period of the month in which the money came or went. Only
  the rest is on the account of advances.
- An invoice that uses the advance gives its share of the VAT back on that day: its own VAT is recorded in full, less that of the
  advance. An invoice cannot give back more VAT than it has.
- Money that is paid back, and the reversal of the advance, take the VAT along on their day; a use after the day of the reversal
  goes back on its own day. If the tax period of any of these days is locked, the reversal is refused.
- A credit note on an invoice that used an advance takes off its own VAT as always. So an invoice can have less than no VAT of its
  own left, while the money that the note gives back has its VAT as an advance again. The total of the company is right.
- The recap of the tax counts all of this (`AR_ADVANCE`, `AR_ADVANCE_USE`, `AP_ADVANCE`, `AP_ADVANCE_USE`) and agrees with the
  ledger. These records are changed at the advance, not on the page of tax documents.
- **Coretax.** The file for Coretax has neither advances nor invoices that used one with VAT, as we do not know whether its import
  takes them. `/tax/coretax` lists both to be entered in Coretax itself; their numbers are entered here like others. An advance
  that was reversed in the same tax period, before it had a number, needs none.
- A tax invoice says what of it an advance has had. So plan an advance with VAT on the draft: once the tax invoice of a customer's
  invoice has its number, or is in a file for Coretax, such an advance is refused, and a use cannot be taken back: void the
  invoice, write a credit note if its tax period is locked, or withdraw a file that has no numbers yet. The same holds if the tax record of the invoice was cancelled by hand.
- **To be replaced.** A credit note, a refund and the reversal of an advance are still possible after the number. `/tax/coretax`
  then lists the invoice, or the advance itself, as one whose tax invoice has to be replaced or cancelled in Coretax. Somebody
  marks it when that is done, also in a locked period; who and when is in the audit. A later change lists it again.
- An advance from the opening balances is taken over without its VAT, as the trial balance has it, and with the VAT beside it if
  its tax invoice was made in the old program. Only its use is in the tax records here.

## Journals

| What | Debit | Credit |
| --- | --- | --- |
| A customer pays | bank | `ar.advance` |
| Used for their invoice | `ar.advance` | `ar.payment.ar` |
| Paid back to them | `ar.advance` | bank |
| We pay a supplier | `ap.advance` | bank |
| Used for their invoice | `ap.payment.ap` | `ap.advance`, and withheld tax |
| Paid back by them | bank | `ap.advance` |

VAT of an advance is on `ar.invoice.tax` or `ap.invoice.tax_input` instead, and goes back from there with each use.

The list of advances compares their sum with the ledger at the end of any day.

## Foreign currency

An advance keeps the rate of its day. When an invoice at another rate uses it, the difference goes to `ar.advance.difference` or
`ap.advance.difference`, or without them to the realized exchange accounts. Money that is paid back is booked at the rate of its
day, and the difference is an exchange difference. Goods that were received already are not valued again.

`/accounting/advances` has the choice whether advances are revalued at the end of a month like open receivables and payables. By
default they are not. **This is a choice for the company's accountant.** What we know about it, from memory and to be confirmed by
them: IAS 21 and PSAK 221 tell money that will be received or paid from other items; an advance for goods or services is mostly not
such money and keeps its rate (IFRIC 22, ISAK 122), and one that is to be paid back is. The program does what is chosen and does not
judge it.

## Elsewhere

- [Ageing](accounting.md): a line of its own below the total, which stays that of the control account. The reports have advances of
  customers and to suppliers as sources of their own.
- Statement of a customer: an advance lowers the balance like a payment, and the end says how much of it is not used yet.
- Credit limit: what is not used of an advance lowers what a customer owes.
- [Cash forecast](cash-forecast.md): what is not used is taken off the order that it is for, and otherwise off the oldest invoices.
- [Payment batches](supplier-payment-batches.md) do not pay advances. The choice of invoices marks suppliers who have one.
