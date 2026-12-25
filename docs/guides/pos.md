# Point of Sale (POS)

## Current status

**Partial.** Cashiers can open a till, sell, take payments and close it with a
counted drawer; managers can refund. Loyalty programmes, gift cards and devices are
records without a workflow. The page is `/pos/terminal`, the code is in
`internal/pos/`.

## Permissions

| Permission | Allows |
| --- | --- |
| `pos.view` | The catalog and the last tickets |
| `pos.sell` | Open a till, sell, take payments, close the own till |
| `pos.manage` | All of it, and: discounts, refunds, closing the till of another cashier, terminals, devices, loyalty members, gift cards |

## Before the first sale

1. A manager creates a terminal on the page. A terminal with a warehouse takes its
   goods out of that warehouse; one without a warehouse moves no stock.
2. Every product needs a tax in its master data. The till has no rate of its own: a
   product without a tax is refused, and 0% says that it is not taxed.
3. Finance, Account mapping names the accounts for the till (`pos.cash`), its
   revenue (`pos.sales`) and output tax (`ar.invoice.tax`). A payment is refused
   while one is missing or no accounting period is open.

## Selling

- One terminal has one open session, which belongs to one cashier.
- How VAT of the till is reported is a choice of the company; see
  [Sales at the till](tax-compliance.md#sales-at-the-till).
- The server takes price and tax from the product data and rounds the tax of each
  line. If the till shows an old price, the sale is refused and the catalog loaded
  again.
- Tickets are in the base currency of the company.
- A ticket can be paid in parts (`CASH`, `CARD`, `BANK`). The payment that settles it
  completes it, takes the goods out of stock and posts the journal in one
  transaction; when one of them is refused, nothing is saved.
- Each payment carries an `idempotency_key`. Repeating it returns the first payment
  and the status of its ticket, so a lost connection does not charge twice. The page
  keeps such a sale until the server has said what became of it, and does not let the
  cart be changed before that.

| Journal of a sale | Debit | Credit |
| --- | --- | --- |
| Till | total | |
| Point of sale revenue | | total less tax |
| Output tax | | tax |

The cost of the goods is posted by their stock movements. Payments by card and bank
are debited to the till account as well until settlements exist for them.

## Refunds

A refund returns the whole ticket and needs a reason. It takes the goods back at the
cost at which they left and reverses the journal of the sale. Cash comes out of the
drawer that is open at the terminal of the sale, so one has to be open. A ticket that
is only paid in part becomes `VOID`; it has moved neither goods nor revenue.

## Closing

The expected amount is the opening float, plus the cash taken, less the cash given
back out of this drawer. Closing records the counted amount and the difference; it
posts no journal, because which account takes a difference is the owner's decision.
Tickets nobody has paid become `VOID`. A ticket that is paid in part has to be
completed or refunded first; the refusal names it, and the list of tickets shows it
at the top. Search that list by number to refund an older sale.

## After an upgrade

Run the migrations before starting the new release: migration `000164` lets those
sell who could until now. Its checks list what the earlier release left behind:

- sessions that are open. Only their own cashier or a manager can close them, and
  nobody else can open the same terminal before that;
- tickets paid in part, which a manager refunds or a cashier completes;
- sales and refunds without their journal or stock, which need a manual correction.

## Gaps

Returning single lines, exchanging goods, settlement of card and bank payments,
journals for drawer differences, discounts on the page, a list of all sessions and
tickets, scanner and receipt-printer devices, loyalty points, gift cards and working
offline. Loyalty, gift cards and devices are planned in the
[`Product Workflow Depth Execution Plan`](product-workflow-depth-plan.md).
