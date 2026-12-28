# Point of Sale (POS)

## Current status

**Partial.** Cashiers can open a till, sell, take payments and close it with a
counted drawer; managers take goods back, all of them or some, and see every session
and ticket. Card and transfer money is followed to the bank account. Loyalty
programmes, gift cards and devices are records without a workflow. The pages are
`/pos/terminal` and `/pos/history`, the code is in `internal/pos/`.

`v0.10-core` serves the till alone: `/pos/history` and `/finance/banking/till` belong
to `v0.11-finance` and `full`.

## Permissions

| Permission | Allows |
| --- | --- |
| `pos.view` | The catalog, the last tickets, and the pages of sessions and tickets |
| `pos.sell` | Open a till, sell, take payments, close the own till |
| `pos.manage` | All of it, and: discounts, refunds, closing the till of another cashier, accepting the difference of a drawer, terminals, devices, loyalty members, gift cards |

## Before the first sale

1. A manager creates a terminal on the page. A terminal with a warehouse takes its
   goods out of that warehouse; one without a warehouse moves no stock.
2. Every product needs a tax in its master data. The till has no rate of its own: a
   product without a tax is refused, and 0% says that it is not taxed.
3. Finance, Account mapping names the accounts for the till (`pos.cash`), its
   revenue (`pos.sales`) and output tax (`ar.invoice.tax`). A payment is refused
   while one is missing or no accounting period is open.
4. Three more accounts can be chosen there. Money of cards (`pos.card`) and of QRIS and
   transfers (`pos.transfer`) is on its way to the bank; without accounts of their own
   it is debited to the till. Charges of the bank (`pos.fee`) and differences of the
   drawer (`pos.difference`) have no substitute: what needs them is refused until
   somebody has chosen.

## Selling

- One terminal has one open session, which belongs to one cashier.
- How VAT of the till is reported is a choice of the company; see
  [Sales at the till](tax-compliance.md#sales-at-the-till).
- The server takes the price from the general [price list](sales.md#prices) of the company, by the quantity of the line, or else from the product, and the tax from the product. It rounds the tax of each
  line. If the till shows an old price, the sale is refused and the catalog loaded
  again.
- Tickets are in the base currency of the company.
- A ticket can be paid in parts (`CASH`, `CARD`, `BANK`). The payment that settles it
  completes it, takes the goods out of stock and posts the journal in one
  transaction; when one of them is refused, nothing is saved.
- A product can be sold in further [units](units.md#at-the-till), such as a carton; its barcode adds one to the cart.
- Each payment carries an `idempotency_key`. Repeating it returns the first payment
  and the status of its ticket, so a lost connection does not charge twice. The page
  keeps such a sale until the server has said what became of it, and does not let the
  cart be changed before that.

| Journal of a sale | Debit | Credit |
| --- | --- | --- |
| Till | total | |
| Point of sale revenue | | total less tax |
| Output tax | | tax |

The cost of the goods is posted by their stock movements. A ticket that was paid by
several methods debits the account of each.

## Returns

"Refund" at the till returns all that is left of a ticket. The page of the ticket
(`/pos/history/tickets/{id}`, also from the list of tickets at the till) takes single
lines back, in whole pieces, or in whole cartons if they were sold by the [carton](units.md#at-the-till).

- Each return needs a reason. It takes the goods back at the cost at which they left.
- A line gives back its part of price, discount and tax. In money and in the accounts of
  the sale, all returns together are the ticket to the cent. Tax records are in whole
  rupiah, each rounded by itself like every tax document, so those of many small returns
  can differ from that of the sale by a rupiah each. The value of the goods is rounded for
  each movement as well, and can differ by a cent.
- Money goes back the way it was paid. If a ticket was paid by several methods, whoever
  records the return chooses which comes first, and what that one cannot cover goes
  back by the others. The page says how much to give back by which method. Money of cards
  and QRIS is given back at their machine; here it is only recorded.
- Cash comes out of the drawer that is open at the terminal of the sale, so one has to
  be open.
- A ticket that comes back at once has its journal reversed. Otherwise each return has
  a journal of its own (`POS.REFUND`), and a tax record of its own if the company
  reports retail sales in total.
- A ticket that is only paid in part becomes `VOID`; it has moved neither goods nor
  revenue. A ticket of a release before migration `000193` booked no output tax and can
  only be refunded as a whole.

There is no exchange: take the goods back and sell the others.

## Card and transfer money

`/finance/banking/till` lists what customers paid by card, QRIS or transfer, less what
was given back, by day, terminal and method, until somebody records that it reached a
bank account. It takes the permissions of bank accounts (`finance.gl.view`,
`finance.gl.edit`).

| Journal of an arrival | Debit | Credit |
| --- | --- | --- |
| Bank account | received | |
| Charges of the bank | what is missing | |
| Card or transfer money on its way | | what was chosen |

The bank account gets a transaction, which the row of the statement is matched with
later. If somebody sells something on a chosen day meanwhile, the record is refused and
the list has to be looked at again. An arrival can be taken back with a reason: the
opposite journal and transaction, and the money waits again.

If more was given back than taken on the chosen days, the bank takes money: enter it with a
minus. The page shows the 300 oldest rows and says when there are more; narrow the dates.
The journal names the warehouse and branch of the terminals, as the sales do.

The bank account has to be in the base currency of the company.

## Closing

While a drawer is open the page of its session does not show the cash that was taken: the
cashier counts first. The expected amount is the opening float, plus the cash taken, less the cash given
back out of this drawer. Closing records the counted amount and the difference and
posts nothing. Somebody who is neither the cashier nor who counted then accepts the
difference on the page of the session, with a reason and a date. That posts it between
the till and `pos.difference` (`POS.DRAWER`), unless they say that it was posted before.
Tickets nobody has paid become `VOID`. A ticket that is paid in part has to be
completed or refunded first; the refusal names it, and the list of tickets shows it
at the top. Search that list by number to refund an older sale.

## After an upgrade

Migration `000208` adds returns of single lines, arrivals at the bank and accepted
differences.

- `/finance/banking/till` lists card and transfer payments of the past as on their way,
  on the account of the till, where earlier releases debited them. If they were posted by
  hand, use "Everything until a day was posted before" at the end of the page: they leave
  the list at once, without a journal. "Posted before" does the same for single rows.
- Differences of drawers that were closed before are listed as not accepted. The same
  choice is there for those that were posted by hand.
- Going back to the release before is refused while there are returns of single lines,
  tax records of new refunds or arrivals that were not taken back.

Migration `000164` lets those sell who could until then. Its checks list what the
earlier release left behind:

- sessions that are open. Only their own cashier or a manager can close them, and
  nobody else can open the same terminal before that;
- tickets paid in part, which a manager refunds or a cashier completes;
- sales and refunds without their journal or stock, which need a manual correction.

## Gaps

Exchanging goods in one step, discounts on the page, scanner and receipt-printer
devices, loyalty points, gift cards and working offline. Loyalty, gift cards and
devices are planned in the
[`Product Workflow Depth Execution Plan`](product-workflow-depth-plan.md).
