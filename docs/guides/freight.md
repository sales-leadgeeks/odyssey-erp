# Freight

What it costs to bring goods becomes part of what the goods cost, or an expense, and is in the
ledger. The page of a purchase order leads to
`/procurement/pos/{id}/trace`: the order, its receipts, its freight, what each product cost with
it, the invoices, the payments, and what is still missing.

## Before you start

Choose four accounts in the [account mapping](../reference/account-mapping.md#freight). Without
them no freight is posted, and the page of a charge says which one is missing.

| Key | For |
| --- | --- |
| `freight.accrued` | Freight that waits for the bill of the carrier |
| `freight.difference` | Shares of goods that are gone already, and what a bill is more or less than expected |
| `freight.expense` | Freight to customers |
| `freight.own` | Where fuel, tolls and drivers are booked; freight with an own vehicle comes out of it |

Choose the supplier of each [carrier](logistics.md#carriers), or nobody can enter its bill.

## A freight charge

`/logistics/freight` lists them. Each says three things:

| | |
| --- | --- |
| Where the amount comes from | The bill of a carrier; a [rate card](#rate-cards) with a weight and a volume; or a trip with an own vehicle, whose costs are taken, each into one charge only |
| What it is for | A purchase order (all goods that arrive for it), receipts, transfer orders, a shipment for one of these, or a [load](distribution.md#what-a-carrier-asks-for-a-load) of transfer orders. Or it is an expense, such as freight to a customer |
| How it is divided | By value, by quantity, or by weight. For the weight, each product needs one on its page |

| Step | Permission | What happens |
| --- | --- | --- |
| Write down, change, set aside | `logistics.freight.manage` | Nothing in the ledger |
| Post, undo | `finance.gl.edit` | See below |
| Enter the bill | `finance.ap.create` | A draft invoice of the supplier |

A charge for an order is posted by itself when the last goods of the order have arrived, by
whoever posts that receipt. If it cannot be, the receipt does not fail: the charge waits, and its
page says why. Somebody can post it earlier; then all of it goes to what has arrived by that time.

### Posting

The amount is divided over the lines of the receipts and transfers. Cents are rounded down, and
the last line takes the rest. Of each share

- the part for goods that are **still in the warehouse where they arrived** raises the value of
  the stock and its average cost;
- the rest, for goods that were sold or moved on, goes to `freight.difference`.

The first goods in count as the first out, so what arrived later is what is still there. Goods
that a customer has sent back do not count as later. Goods without a movement on a stock card never
came to the stock, so nothing of them is there. The average cost has four decimals. What
that rounds off goes to `freight.difference` as well, so stock and ledger change by the same
amount.

The other side waits in `freight.accrued`, or comes out of `freight.own`. Stock and journal change
together, once, today, and not in a period that is closed. A charge in another currency has the
rate of the day.

### Undoing

With a reason, as long as no invoice names the charge. The whole amount is taken back in the
accounts in which it was posted, and the stock costs what it would have cost without the charge.

Posting raised the average cost of all stock of the product in that warehouse. From then on goods
that leave take their part of the freight with them, goods that come back bring it, and a transfer
takes it to another warehouse. Undoing follows this along the stock cards and takes out what is
left, wherever it is. What has left with a sale comes out of `freight.difference`. The part of
material that production orders hold is in the account of work in progress
(`manufacturing.wip.inventory`), when it is posted and when it is undone.

These goods keep their freight, because it has left the stock when the charge is undone:

- goods between two warehouses at that moment: they arrive at the cost at which they left;
- goods that production has used: the finished article keeps its cost;
- goods that were sold before and come back afterwards: they return at the cost of their sale;
- goods that somebody finds in a warehouse without stock of the product, and that took the cost of
  another warehouse while the freight was in it.

What they are worth more came out of `freight.difference`; where it matters, correct the stock or
post the charge again. Afterwards the charge can be changed, posted again or set aside.

## The bill of the carrier

"Enter the bill" on the page of a posted charge makes a draft invoice of the carrier's supplier,
with its tax. It can be for several charges of that supplier in one currency. It is
[compared](procurement.md) like any other: here with the amount and the tax of the charges. If they
differ, somebody has to accept the difference. Posting the invoice clears `freight.accrued` by what
waits there, and what the bill is more or less goes to `freight.difference`; the value of the stock
stays as it is. Voiding the invoice opens the charges again.

A number of a bill that the same supplier has on another charge or invoice is named when a charge is
saved, and on the pages of all its charges. This is a warning: one bill can be for several charges.
Nothing is refused, so look at it before posting.

The page that traces an order shows of each charge what the goods of that order took of it, in the
amounts that were posted and billed and in the difference.

## Rate cards

A rate card is for a route and one carrier, or for all of them: a base rate, a rate per
kilogram and per cubic metre, a lowest charge, and surcharges. Only cards that are in use can be
chosen. Rates of an earlier release that no calculation used are in the list, out of use, until
somebody has looked at them.

## What it does not do

- Amounts that wait in another currency keep the rate of the day on which they were posted; what the
  invoice makes of them is a difference.
- Goods that were moved to another warehouse take no freight there. Their share is a cost.
- Expected and billed freight are not compared with a tolerance of their own; the rules for
  matching invoices apply.

## Upgrading

Migration `000237` sets charges aside that an earlier release called invoiced or paid: they were
never in the ledger. The query at its top lists them. Take a charge up again if its cost is not in
the books in another way. Migration `000238` turns the old rates of carriers into rate cards that
are out of use, and removes tables that nothing has used. It stops if one of them has rows.

Going back is refused while charges are in the ledger or on invoices, and while charges name
goods, products have a weight, or rate cards a lowest charge.

## Tests

`cmd/odyssey/freight_integration_test.go`, over HTTP: `PG_DSN=<local server> make integration-test`.
One of them does receipts, sales, returns, freight, undoing and invoices in any order, and compares
the stock and the open charges with the ledger after each step.
