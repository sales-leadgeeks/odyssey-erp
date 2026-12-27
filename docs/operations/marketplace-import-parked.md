# Marketplace Order Import (Parked)

Under `v0.10-core` and `v0.11-finance` the worker does not take orders of web shops. `ecommerce.order.created` and
`ecommerce.order.cancelled` are held in the outbox by the dispatcher (`internal/outbox/dispatcher.go`, `Hold`; wired in
`cmd/worker/marketplace.go` through `marketplace.Park`). `full` takes them, see the [guide](../guides/web-shops.md).

Held events are never claimed: `publish_attempts` stays 0, `last_error` stays NULL, no warnings are logged and they do not
take claim slots from other events. `ecommerce.order.updated` is acknowledged by a no-op handler, so updates do not accumulate.

## Inspect held events (read-only)

```sql
SELECT id, company_id, aggregate_id AS connection_id, event_type, publish_attempts, created_at
FROM outbox_events
WHERE event_type IN ('ecommerce.order.created', 'ecommerce.order.cancelled') AND published_at IS NULL
ORDER BY created_at;
```

## Replay

There is nothing to run. A worker that is started with `RELEASE_PROFILE=full` claims the held events, oldest first. They only
store the orders on `/sales/shop-orders`, where these wait: a sales order is made of them after somebody has switched the
import on for the connection, and only of those since the day that they choose. The shop is asked for each order before that,
so it does not matter how old the event is.

Orders that the live import of long ago has made have no `connector_object_mappings` row, because it never recorded the number
of the order at the shop (finder query in
[Order-to-Cash Audit Data Checks](o2c-audit-data-checks.md#orders-created-by-the-live-marketplace-import)). They would come a
second time: choose a later day, or leave them out on the page.

Going back to an earlier release holds the events of the orders that are still waiting again (`000266` down), unless they are
older than 30 days.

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
