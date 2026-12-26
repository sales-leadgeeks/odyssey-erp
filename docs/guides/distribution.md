# Distribution planning and load execution

## Current status

The distribution module exposes a usable core outbound lifecycle. It is mounted
under `/distribution` and coordinates planning-owned records with the existing
logistics and inventory services.

The supported core flow is:

```text
planning horizon → load → shipment line → ready → dispatch → in transit
→ delivery → inventory adjustment → existing inventory/GL integration
```

`DispatchLoad` advances linked logistics shipments to `IN_TRANSIT`, and
`DeliverLoad` posts one deterministic negative inventory adjustment per load
item and marks the shipments and the load delivered. Each happens in one
transaction with the shipments, the stock and its journals, or not at all, and a
refusal says why. The application adapter
keeps SQLC and logistics repository types out of the distribution package.

## HTTP endpoints

All endpoints require an authenticated session with a `company_id` scope.

| Method | Path | Purpose |
| --- | --- | --- |
| `GET` | `/distribution/planning/horizons` | List active horizons |
| `POST` | `/distribution/planning/horizons` | Create a warehouse horizon |
| `GET` | `/distribution/planning/rules` | List the active rules of the company, or of `warehouse_id` |
| `POST` | `/distribution/planning/rules` | Add a capacity, weight, time-window or vehicle rule; the last is asked when own transport is dispatched |
| `POST` | `/distribution/planning/rules/{id}/active` | Switch a rule on or off; a rule with an expression from an earlier release blocks its warehouse until it is off |
| `GET` | `/distribution/loads` | List company loads; accepts `status` |
| `POST` | `/distribution/loads` | Create a draft load |
| `GET` | `/distribution/loads/{id}` | Read a load and its items |
| `POST` | `/distribution/loads/{id}/shipments` | Create a logistics shipment and link its lines to the load |
| `POST` | `/distribution/loads/{id}/ready` | Validate rules and mark the load ready |
| `POST` | `/distribution/loads/{id}/dispatch` | Assign carrier/service or vehicle/driver and start transit |
| `POST` | `/distribution/loads/{id}/deliver` | Post outbound inventory and complete delivery |
| `GET` | `/distribution/loads/{id}/utilization` | Return weight, volume, and item utilization |
| `POST` | `/distribution/routes` | Create a route for a ready/planned load |
| `POST` | `/distribution/routes/{id}/stops` | Add a manually sequenced stop |
| `POST` | `/distribution/routes/{id}/optimize` | Calculate deterministic v1 stop order/metrics and mark a route optimized |
| `POST` | `/distribution/routes/{id}/approve` | Approve an optimized route |
| `GET` | `/distribution/routes/{id}/metrics` | Return stop completion metrics |

The planning rules are asked when a load is made ready, when a shipment joins a ready load,
and again when it is dispatched. A rule that became stricter meanwhile stops the load until
the rule is switched off; a load without a pickup date does not pass a time window.

Transfer orders have pages instead, see below. JSON error responses use the shared HTTP error boundary and never expose raw
database errors.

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

## Persistence notes

Migration `000080_distribution_planning_phase5` creates the planning, load,
route, and transfer tables. Migration
`000114_distribution_lifecycle_repair` permits draft and approved transfer
orders to exist without transport assignment. Since `000235` a transfer needs none at all,
but still never both a vehicle and a carrier.

The repository uses typed dates, times, and exact `NUMERIC` values. Load and route
numbers are assigned from the inserted row ID rather than relying on undeclared database
sequences; transfers are numbered by month like other documents (`TO-2612-00001`). Queries also match the actual migration
columns: the child tables do not have `updated_at`, and routes do not have an
`actual_duration_minutes` column.

Route optimization persists stop resequencing, estimated distance, duration, and
coverage score atomically with the `OPTIMIZED` transition. The v1 estimator uses a
deterministic haversine nearest-neighbor order when coordinates are complete and
falls back to the saved manual order when they are not; it does not call live traffic
or carrier routing providers.

## Inventory and GL behavior

Loads do not write journals directly. The application adapter calls
`inventory.Service.PostAdjustmentsTx` with `RefModule: "DISTRIBUTION"` and a
deterministic reference code. The inventory service invokes its configured
integration hooks, which resolve the open accounting period and inventory
adjustment mappings before posting GL. A production environment must therefore
have the normal inventory accounts and mappings configured before delivery is
enabled.

## Tests

The normal package suite contains a complete lifecycle test with fake module
ports. The database-backed lifecycle is opt-in and uses the real distribution,
logistics, and inventory services:

```bash
make migrate-up
DISTRIBUTION_TEST_DSN="$PG_DSN" \
  go test -tags=integration ./internal/distribution \
  -run TestDatabaseLoadLifecycle -v
```

Transfer orders are tested over HTTP with stock, lots and journals in
`cmd/odyssey/transfers_integration_test.go`.

Remaining work includes loads that carry transfer orders, proof of delivery, carrier API execution, and pages for planners.
Carriers, vehicles and trips have [a guide of their own](logistics.md), and so has [freight](freight.md), also that of a transfer.
