# Loads and transfer orders

What leaves a warehouse together, and what goes from one warehouse to another. Pages under
`/distribution`, in the menu under Logistics and Stock.

## Loads

A load (`/distribution/loads`) is a list of confirmed delivery orders and approved transfer orders
of one warehouse that leave with one vehicle or one carrier. It moves no stock itself: its documents
do, each in its own way, and its page does it for all of them at once.

| Step | Who | What happens |
| --- | --- | --- |
| New | `distribution.loads.create` | On the page of what waits in a warehouse, with weight and volume where products have them. "Add up first" says what the chosen documents come to, and whether that fits the vehicle and the rules, before anything is made. A document is on one open load, or on a [trip](logistics.md#trips) by itself, never on both. |
| Add, take off | `distribution.loads.create` | Until the load has left. |
| Order of the stops | by hand `distribution.routes.create`, [suggested](#the-order-of-the-stops) `distribution.routes.optimize` | Documents for one customer or warehouse are one stop. |
| Who carries it | a trip: `logistics.plan.manage`; a carrier: `distribution.loads.create` or `.dispatch` | A trip that is planned, or a carrier with its service and the tracking number. DHL Express can be [booked](carriers-by-interface.md) from here. A load on a trip is taken off on the page of the trip. When the trip is over and nobody has sent the load off yet, that can still be done. |
| Send it off | `distribution.loads.dispatch`, and `delivery.order.ship` or `distribution.transfers.dispatch` for what is on it | Every delivery order is on its way and every transfer in transit with all that was approved, in one transaction, or nothing has happened and the page names the document and the line that hinders: too little stock, a quality hold, a document that somebody cancelled or sent by itself, a missing right. |
| It got there | `delivery.order.complete` for a delivery, `distribution.transfers.receive` for a transfer | One by one. A transfer is received with all that is on its way; if something is missing, on its own page. |
| It did not get there | `distribution.loads.dispatch` to try again; `delivery.order.ship` or `distribution.transfers.receive` when the goods came back | With a reason. To try again, the document stays on its way and the load open; when its trip is over, the page asks for another one or a carrier. A delivery whose goods came back is confirmed again and waits for another load; to give the goods up, cancel it on its page. A transfer whose goods came back [is over](#transfer-orders). |
| Cancel | `distribution.loads.create` or `.dispatch` | With a reason, before it has left. Its documents wait again, and a planned trip does not carry it any more. |

A load is complete when none of its documents is open any more, whoever finished the last one and
on whatever page. How it stands is not stored but read from its documents (`v_loads`,
`v_load_documents`). When everything came back, it counts as cancelled.

The stock of a delivery order leaves the books when the order is confirmed, which is what reserves
it, and its cost is posted then. So the departure of a load posts nothing about deliveries. Goods of
transfers leave the stock when the load leaves.

### The order of the stops

"Suggest an order" goes from the warehouse always to the nearest stop that is left. It asks nobody
outside. When the coordinates of the warehouse and of all stops are known, it measures in a straight
line. Otherwise it compares postcodes, which are the nearer the more digits they have in common from
the left, and cities; the postcode of a warehouse is the last number of five digits in its address.
What it knows nothing about comes last. The page says which of the two it was, or that somebody
arranged the stops by hand.

This is a start, not the shortest way: roads, traffic and opening hours are not looked at, and the
nearest next stop can lead to a long way back. Somebody can put each stop earlier. New documents
are added at the end.

Coordinates of customers and warehouses are entered on the page of a load, as a map gives them
(`distribution.routes.create`). They are kept for the next loads (`delivery_places`), and are not
part of the customer.

### What a carrier asks for a load

For a load that a carrier took, its page leads to a [freight charge](freight.md). The charge of a
load with transfers only can become part of the cost of their goods once they have arrived. When
deliveries to customers were on it, it is an expense, or it has to be divided into one charge for
the transfers and one that is an expense. A trip with an own vehicle has its costs on
[its page](logistics.md#trips).

### Weight, volume and rules

A product has a weight and a volume on its page, both of one unit with its packing. The page counts
the products that have none, because the load is more than it says then. A load that is heavier than
its vehicle may carry, with all else on the trip, does not leave. More volume than the vehicle has
is a warning. What a carrier takes is not known to the program.

`/distribution/planning/rules` has the rules of each warehouse (`distribution.planning.view`, to
change them `distribution.planning.manage`): at most so much weight, volume or quantity, hours of
departure (in Jakarta time), or a type of the own vehicle. A rule either holds a load back or only
warns. The page of a load shows every rule that counts with what it says, to everybody who sees the
load, and a refused departure names the rule. Rules with an expression of an earlier release cannot
be checked and hold loads back until somebody switches them off.

### Loads of earlier releases

They name goods without a document. Those that were sent and never finished, because delivering
them failed or nobody did, are under "Left open by an earlier release" in the list
(`/distribution/loads?status=DISPATCHED`), which also says that there are some. On its page somebody
with `distribution.loads.dispatch` says either that the goods got there: then they leave the stock
now as cost of sales, or go to the own warehouse for which the load was. Or that they never left:
then the stock stays as it is. Goods of a shipment that belongs to an order move with that order and
not with the load, because those of a delivery left the books when it was confirmed; the page names
the order. The shipments end with their load. Loads that were only planned have to be cancelled and
made again from documents.

The requests in JSON for loads, routes, horizons and rules are gone; nothing in the program used
them. What was stored about routes and horizons stays in the tables `delivery_routes`,
`route_stops` and `planning_horizons`.

## Transfer orders

`/distribution/transfers` (menu: Stock → Transfer orders) moves goods from one warehouse of
a company to another, when that takes time or somebody else has to agree. A stock transfer
under `/inventory/transfers` moves them at once.

| Step | Who | What happens |
| --- | --- | --- |
| New, change | `distribution.transfers.create` | A draft with products, quantities, and lots if they are known. Only its creator changes it. Nothing moves. |
| Approve | `distribution.transfers.approve` | Somebody other than the creator, administrators included. |
| Cancel | `.create` or `.approve` | With a reason, until something has left. |
| Send | `distribution.transfers.dispatch` | What really leaves, not more than was approved. It is taken from the stock at its average cost and with its lots. A quality hold keeps it there, unless the destination is on hold as well. A vehicle with its driver, or a carrier, can be named; those of the [trip](logistics.md#trips) that carries it are proposed. |
| Receive | `distribution.transfers.receive` | In one or several parts, together not more than was sent. The goods are in stock at the destination at the cost at which they left, with their lots and expiry dates. The order is complete with the last part. |
| Come back | `distribution.transfers.receive` | What never got there is in stock again at the warehouse that it left, at its cost and with its lots, with a reason. When nothing at all has arrived, the order is cancelled with it; to send the goods again, write a new order. |
| Close | `distribution.transfers.close` | What is still on its way is written off, with a reason. This cannot be undone. |

Between sending and receiving the goods are in no warehouse, so nobody can sell or count
them. The company still owns them: the stock value on the dashboard and on the valuation
page includes them, reorder requests do not order them again, and production planning
expects them on the day of arrival. An order that should have left or arrived before today
is marked as late, and can be filtered.

Each step is one transaction with its movements, its journal and its line in the audit
trail. The same page sent twice is carried out once, and a page that is out of date is
refused. The page of an order shows its movements, its journals (with `finance.gl.view`)
and who did what. Serial numbers that somebody names for the goods that left are in the
destination once all goods of the line have arrived. If a part of them is lost, the page
asks which ones came.

| Step | Debit | Credit |
| --- | --- | --- |
| Send | `inventory.transfer.in_transit` | `inventory.adjustment.inventory` |
| Receive | `inventory.adjustment.inventory`, in the branch of the destination | `inventory.transfer.in_transit` |
| Come back | `inventory.adjustment.inventory`, in the branch that they left | `inventory.transfer.in_transit` |
| Close with goods missing | `inventory.adjustment.loss` | `inventory.transfer.in_transit` |

Goods on their way stay in the branch that they left. Without an account for them they stay
in the account of the stock. They leave the account into which the dispatch put them, even
if another one has been chosen since. A transfer keeps the account of goods on their way
equal to `v_goods_in_transit`, and changes that of the stock by what the warehouses lose and
gain, to the cent; averages of the stock itself are rounded to four decimals, and may leave
a difference of cents there.

Migration `000235` sends orders that an earlier release calls dispatched or in transit back
to approved, with a note, because their goods were never taken out of the stock. Send them
again, or cancel them if somebody has corrected the stock by hand.

## Tests

Over HTTP, with the rows, the stock and the ledger afterwards: loads in
`cmd/odyssey/loads_integration_test.go`, also steps in any order by several people at once, and
transfer orders in `cmd/odyssey/transfers_integration_test.go`. Run them with
`PG_DSN=<local server> make integration-test`.

Proof of delivery is not there. DHL Express can be [booked from a load](carriers-by-interface.md). Carriers, vehicles and trips have
[a guide of their own](logistics.md), and so has [freight](freight.md), also that of a transfer.
