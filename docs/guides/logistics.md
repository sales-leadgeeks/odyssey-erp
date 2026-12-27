# Carriers, vehicles and trips

Pages under `/logistics`, for goods that the company brings with its own vehicles, and for the
companies that carry the rest. There is one list of carriers and one of vehicles and drivers;
[loads](distribution.md#loads), [transfer orders](distribution.md#transfer-orders), shipments,
freight and rate cards all use them.

| Page | See | Change |
| --- | --- | --- |
| Carriers `/logistics/carriers` | `logistics.carrier.view` | `logistics.carrier.manage` |
| Vehicles `/logistics/fleet`, fleets, drivers | `logistics.fleet.view` | `logistics.fleet.manage` |
| Trips `/logistics/trips`, shipments | `logistics.plan.view` | `logistics.plan.manage` plans, `logistics.dispatch.manage` says when it left, arrived and came back |
| Costs of a trip | `logistics.freight.view` | `logistics.freight.manage` or `logistics.dispatch.manage` |

## Carriers

A carrier sends invoices, so it has a supplier. Carriers of an earlier release have none until
somebody chooses it; the list marks them. The page of a carrier shows its latest loads and
transfers.

## Vehicles, fleets and drivers

A vehicle belongs to a fleet. A company without one names its first fleet on the form of its
first vehicle. The list says which vehicles are on the road and with which trip, whose
insurance has ended and whose maintenance is due. A vehicle on the road stays there until its
trip is back, whatever its form says.

## Trips

A trip is a vehicle of the company with its driver.

| Step | What happens |
| --- | --- |
| Plan | A vehicle, a driver, when it should leave and be back. Then what it carries and where it goes, in order: delivery orders, transfer orders, loads and shipments, or an address alone. The same goods are on one open trip at a time, whether it names their delivery, a shipment of it or the load. A document that is on a load goes with that. Two trips with one vehicle or driver do not overlap, as far as both times are planned. |
| It has left | With the time. Refused when the vehicle is not available, may not carry that much, or is on another trip at that time, and when the driver is not at work, on another trip, or has an expired licence, and while something that it carries was cancelled. |
| It arrived | For each stop, with the time. |
| It is back | With the time and, if known, the distance and the fuel. The vehicle is available again. |
| Cancel | Before it has left, with a reason. What it was to carry waits for another trip. |

A trip moves no stock and does not change its documents: a delivery, a transfer or a load does
that on its own page. The page of the trip shows how each of them stands, and marks goods that
are on the road but not recorded as sent. The page of a transfer names its trip, and proposes
the vehicle and the driver of it.

Costs of a trip (fuel, tolls, the driver's allowance and others) are written down in the base
currency, from when it has left. Writing them down posts nothing. For a trip that has brought
goods to the company, a [freight charge](freight.md) takes them into the cost of those goods;
a cost that is in a charge stays as it is.

## Shipments

Shipments belong to loads of earlier releases; loads name their orders themselves now. On the page
of a shipment somebody chooses the delivery order, transfer order or purchase order that it is for.
They are over with [their load](distribution.md#loads-of-earlier-releases).

## Freight charges and rate cards

They have [a guide of their own](freight.md).

## Upgrading

Migration `000236` gives trips that an earlier release calls dispatched the status of those on
the road; the query at its top lists them. A vehicle that was in use without such a trip is
available again. Going back is refused while trips have costs or documents, shipments have orders or carriers
have suppliers, because the earlier release has no place for them; the message names what.

## Tests

`cmd/odyssey/trips_integration_test.go`, over HTTP: `PG_DSN=<local server> make integration-test`.
