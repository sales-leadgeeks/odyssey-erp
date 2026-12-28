# Cash forecast

`/finance/forecasting` shows how much money a company will have on its bank accounts in the
coming weeks: what is there now, what the books expect to come in and to go out, and what
people add to that. Served by `v0.11-finance` and `full`.

| What | Permission |
|---|---|
| See the forecast, what it is made of, scenarios, comparisons and exports | `finance.forecast.view` or `finance.forecast.manage` |
| Refresh it, keep scenarios and adjustments, be told when cash runs short | `finance.forecast.manage` |
| Link payments to rows of the statement | `finance.forecast.manage` and `finance.gl.view` |
| Switch it on, for how many weeks, and what it assumes | `finance.automation.manage`, on `/finance/treasury/rules` |

A line leads to its invoice, order, payroll, batch or bank account only for those who may open
that page. Everybody who sees the forecast sees numbers, names and amounts of the lines. **The
total of a payroll run is one of them: where a company has one employee, that is the salary of that
person.** Give `finance.forecast.view` only to people who may know that. Expense claims are one line,
without names. Rows of statements can be single salaries; only who may look at the bank accounts
(`finance.gl.view`) sees them here, when they choose the rows of a payment. When somebody has linked a payroll
to all of its transfers but one, what is left of it is that one, in the forecast as well.

## Every morning

1. Switch it on in the [rules](supplier-payment-batches.md#rules-of-a-company). The company has a
   scenario from then on. The worker makes a forecast of every scenario at 07:25 in Jakarta, after
   the exchange rates of the day have come.
2. The page shows the opening balance, the lowest balance and its day, money in and out, and the
   weeks or days with their balance, in one currency or all together in that of the company at the
   rates of the run. A week begins on Monday; the first and the last may be short.
3. **What to know about these figures** says what the forecast leaves out or cannot know, with
   amounts, names, and where somebody can do something about it. Read it before the figures.
4. Open a week or a day to see its lines. The first day has the opening balance and everything
   that is late.
5. **Refresh now** does it at once. With 20,000 open customer invoices, 20,000 supplier invoices
   and 2,000 orders that took three to six seconds on the machine it was built on. One person at a time refreshes a scenario.

When a refresh fails, the page says why, in the same place, and the last good forecast stays below it. A
currency without a valid rate is the usual reason: enter one under `/accounting/exchange-rates`.
Figures that are older than a day are marked.

## What counts

**Committed** money is owed or approved. **Probable** money is only expected. The page can
leave the probable part out; every balance is another one then.

| Money | Day | |
|---|---|---|
| Balance of the active bank accounts, as `/finance/banking/accounts` shows it | first | committed |
| Entries of a bank account that are recorded for a later day | that day | committed |
| Customer invoices, less payments and notes | due day | committed |
| The same, when they are late for no longer than the rules allow (30 days) | first | probable |
| Sales orders, less what is invoiced | delivery, and the days of payment of the customer | probable |
| Card money of the till | the day after it was taken | committed |
| Supplier invoices, less payments, notes and tax that is withheld | due day, or first when late | committed |
| Supplier invoices in draft, unless something is left of their purchase order, which counts in their place | the same | probable |
| Approved, exported and processing [payment batches](supplier-payment-batches.md); their invoices do not count again, and what is paid of them does not count, also when the rest of a batch could not be booked | first | committed |
| Approved purchase orders with their VAT, less what is invoiced | expected delivery | probable |
| Posted payroll that is not recorded as paid | pay day | committed |
| Payroll that waits for approval, with its PPh 21 and BPJS | pay day; see below | probable |
| Approved expense claims that are not paid | first | committed |
| VAT on sales less VAT on purchases; withheld PPh 23 and 4(2); PPh 21 and BPJS of the payroll | see below | committed |
| Adjustments of the scenario | as entered | as entered |

Where the books cannot tell, **money that goes out counts and money that comes in does not**:

- A row of a statement that is the same amount as an entry recorded within a month counts once.
- Payroll, claims and payments to suppliers without a bank account are taken off the balance
  until a row of a statement shows them, for a month at most; see below. Receipts from customers
  without a bank account are only mentioned.
- A customer invoice of exactly the amount of a row that nobody has booked is taken as paid. A
  supplier invoice, payment batch, payroll, tax or the claims in that position still count, but as
  probable, with the words that they may be paid. For a batch, a payroll and the claims, a row for every
  one of their transfers does as well.
- Unused money of a customer is taken off their oldest invoices, then their orders. The same holds for our
  unused money at a supplier. An [advance](advances.md) for an order is taken off that order first.
- Payrolls, taxes, invoices in draft and card money that are more than a month late do not count, and
  are mentioned. So are sales orders whose money should have come by now.

Rows of statements that nobody has booked are in the balance. If they pay something that is still
open and the amounts differ, that counts twice until somebody books them: book the statement first,
then look at the forecast.

### Payments and the statement

Payroll, claims and payments that name no bank account leave the balance of the bank account alone
until the statement comes. The program matches only what can be told:

1. a row of the same amount and currency on the bank account that the payment names, or on any if it
   names none, from five days before the day of the payment to 31 days after it. The nearest day
   comes first, and a row is one payment;
2. for a payroll, or claims that were paid together, a row for every single transfer within five days of
   that day: one for each employee, or for each claim.

A row that somebody has booked to an account that is not for payments (an expense, say) is never
matched, nor are sums. **Everything else is taken off the balance and named**, and a person links it.

`/finance/forecasting/payments` lists the payments of the last month, with rows of the same amount that may
be the one. Somebody who may link them opens a payment and chooses

- **These rows are the payment**: one or several, of any amount, from 31 days before the payment to 31 days
  after it. If they come to less, the rest is still taken off. A row can be chosen for several
  payments, up to its amount, as banks take a list of transfers out as one. Entries that somebody has made
  by hand are among them, and rows in other currencies: such a row is the whole payment;
- **None of these**: the program does not match the rows on that page with this payment. Rows that
  come later are not meant.

What people have linked comes before what the program matches. A link ends when its row is gone (the
import was undone), turns out to be an entry that was recorded before, is not booked or
reconciled any more, or is booked as something else later, and when the payment is undone. The page says
so for a month, and the payment is taken off again until somebody links it anew. A payment from a
bank account that is switched off is not taken off, as the balance of that account does not count. All of this counts for all scenarios from the next refresh on, and is in the audit
trail (`forecast_payment_rows`).

### Taxes

Nobody tells the program that a tax was paid, but the ledger knows: what the accounts of a tax
still owe belongs to its latest months. A payment counts as soon as it is posted to that account.

On which day a tax is due is a rule of the state. The rules of the company have a day of the
following month for VAT (at first the last one), for income tax that is withheld (15) and for BPJS (10).
**These defaults are an assumption**, not advice: compare them with what holds for the company. Weekends
and holidays do not move them. An excess of VAT on purchases is not expected as money, and
is not carried into the months to come. VAT and payroll of months that have no documents yet are
unknown; add them as adjustments.

## Scenarios and adjustments

A scenario takes the same books and adds what the company knows and the books do not: rent, a loan
and its instalments, new capital, sales that are hoped for. The program keeps no loans or leases.
An adjustment has a reason, an amount in or out, a day, and is there once, every week or every
month, until a day or without an end. One for the 31st falls on the last day of a shorter month.
It is probable unless somebody says that it is committed. Adjustments always count in addition: end one
for salaries when the payroll itself is in the books.

A company has up to ten scenarios; a new one can begin with the adjustments of another. The
last one cannot be removed. Additions, changes and removals are in the audit trail with
the values before and after (`forecast_scenario`, `forecast_adjustment`). The page says so when
the adjustments are newer than the forecast.

**Compare** puts the weeks of two scenarios side by side. Refresh both first.

## Warning

A scenario can have a balance from which on people are warned, in the currency of the company
(off at first). When the lowest balance of a new forecast, probable money included, is below it,
everybody with `finance.forecast.manage` in the company gets one [notice](notifications.md). The
next comes only after a forecast was above the limit in between, or when the limit was changed.

## Forecast and actual

`/finance/forecasting/actuals` compares each of the last eight weeks with the last forecast that was made
before its Monday, by kind. That forecast put what was late on its first day, so both sides
are counted from that day on. Receipts of customers and payments to suppliers are taken from their
documents, also when they were cash; payroll, claims and card money when they were recorded as paid; tax and other money from the
entries of the bank accounts. Rows that nobody has booked are a line of their own, except those that show such a payment.

Forecasts of the last five weeks are kept, and the last one of every week for two years. Only the
last forecast of a scenario keeps its lines: with 40,000 of them they take about 9 MB. The others keep a sum for
each day, kind, currency and certainty, which is what this comparison needs.

## Export

The table as CSV, all lines as CSV, and weeks, days and lines as XLSX. A text that looks like a
formula is text there.

## Known limits

- Bank accounts only: cash boxes and cash of the till are not part of it.
- Purchase orders that were closed do not count, also when their invoice has not come; an invoice in draft
  does. A supplier
  invoice that names no order counts next to the order. An order counts on the day of delivery,
  as suppliers have no days of payment here.
- Deductions of the payroll that go to others, such as a cooperative, are not expected.
- Refunds that a customer is promised, and unpaid claims that wait for a decision, are not expected.
- One amount can be another payment. Of equal payments that follow each other within days, a row can
  be taken for the wrong one; choose the rows where that matters. A transfer that came back is not recognised.

## Programs

`GET /finance/forecasting/runs/latest?scenario_id=` answers with the last run, its days and lines,
and `POST /finance/forecasting/runs?scenario_id=` makes a new one.
