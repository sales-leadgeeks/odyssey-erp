# Marketplace Order Import (Parked)

The worker no longer imports marketplace orders. `ecommerce.order.created`
events are held in the outbox by the dispatcher (`internal/outbox/dispatcher.go`,
`Hold`), wired in `cmd/worker/marketplace.go` through
`internal/sales/orders/marketplace_parked.go`.

Held events are never claimed: `publish_attempts` stays 0, `last_error` stays
NULL, no warnings are logged and they do not take claim slots from other events.
`ecommerce.order.updated` is still acknowledged by a no-op handler that logs at
Debug level ("marketplace order update sync not supported"), so updates do not
accumulate.

## Inspect held events (read-only)

```sql
SELECT id, company_id, aggregate_id AS connection_id, event_type, publish_attempts, created_at
FROM outbox_events
WHERE event_type = 'ecommerce.order.created' AND published_at IS NULL
ORDER BY created_at;
```

Before re-enabling the import, check the volume with `SELECT COUNT(*)` over the
same `WHERE` clause.

## Re-enable (code change)

Replay is a code change, not a SQL statement; none is run as part of parking.

Prerequisite: backfill the dedupe rows. The orders the live import created
(listed by the finder query in
[Order-to-Cash Audit Data Checks](o2c-audit-data-checks.md#orders-created-by-the-live-marketplace-import))
have no `connector_object_mappings` row, because the live import never recorded
the Shopify order id. Before re-enabling, add one row per such order that is a
real import (confirm each against Shopify; the query is a heuristic): the
connection's `connection_id` and `company_id`, `remote_entity_type = 'order'`,
`remote_entity_id` = the Shopify order id, `local_entity_type = 'sales_order'`
and `local_entity_id` = the sales order id. Without the row a re-delivered
Shopify order is not recognised as imported and the hardened import creates a
second order. Decide each row with finance; no data fix is shipped here.

1. Remove the `Hold` from `ParkMarketplaceImport`.
2. Register the hardened `RegisterOutboxHandlers` processor in the worker.
3. Deploy. The dispatcher claims the held events in `created_at` order on its
   next poll.

## The hardened import (not registered)

`RegisterOutboxHandlers` in `internal/sales/orders/marketplace.go` is the
processor a re-enable registers. It imports each Shopify order at most once
and never substitutes defaults:

- Dedupe: an existing `connector_object_mappings` row (remote type `order`,
  remote id = Shopify order id) for the connection means "already imported";
  the event is acknowledged without a write. The order and its mapping
  (local type `sales_order`) are written in one transaction; a concurrent
  import that loses the race hits
  `connector_object_mappings_connection_id_remote_entity_type__key`, rolls its
  order back and is acknowledged.
- Mappings it requires for the connection: `customer` (Shopify customer id,
  or `guest` for guest checkouts), `product` (Shopify variant id) and
  `warehouse` / `default`. A missing mapping fails the event permanently
  (`ErrMappingMissing`, parked with `last_error`); create the mapping before
  re-enabling.
- Creator: the worker system user (`WORKER_SYSTEM_USER_ID`), checked to exist
  and be active before each import (`ErrConfiguration`, permanent).
- Unparseable prices, quantities below one, and orders with no id or no lines
  fail permanently (`ErrInvalidPayload`). Database errors are retried.
- `ecommerce.order.updated` stays a Debug no-op: update sync is a later
  feature.

Orders the import created while it was live (with fallback id 1 references,
possibly duplicated) are found with the read-only query in
[Order-to-Cash Audit Data Checks](o2c-audit-data-checks.md#orders-created-by-the-live-marketplace-import).

## Payment events parked by a permanent failure

The AR online-payment handler (`internal/ar/events.go`, registered for
`payment.captured` and `payment.settled`) never acknowledges a failure. When
an event can never succeed it returns an error wrapping `outbox.ErrPermanent`:
the invoice it names does not exist, the invoice belongs to another company
than the event, the event has no captured amount or another currency than the
invoice, nothing is open on the invoice any more, or the worker system user
(`WORKER_SYSTEM_USER_ID`) is not configured. Money for an invoice with nothing
open has been received: refund it or book it to the customer by hand. The dispatcher then records the error in `last_error` and sets
`publish_attempts = 10`, so the event is never claimed again. Transient errors
(database unavailable) are returned plain and retried up to 10 attempts.

Inspect parked payment events (read-only):

```sql
SELECT id, company_id, event_type, publish_attempts, last_error, created_at
FROM outbox_events
WHERE event_type IN ('payment.captured','payment.settled')
  AND published_at IS NULL AND publish_attempts >= 10
ORDER BY created_at;
```

Recovery, after fixing the cause (for example setting `WORKER_SYSTEM_USER_ID`
or correcting the event's company), is a manual statement run by an operator
on the affected database only. It is documented here and is **not run as part
of this change**:

```sql
UPDATE outbox_events SET publish_attempts = 0, last_error = NULL
WHERE event_type IN ('payment.captured','payment.settled')
  AND published_at IS NULL AND publish_attempts >= 10;
```

The dispatcher claims the reset events on its next poll. Narrow the `WHERE`
clause to the inspected ids when only some events should be replayed; an
event naming an invoice of another company fails permanently again.
