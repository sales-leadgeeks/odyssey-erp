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

Replay is a code change, not a SQL statement; none is run as part of parking:

1. Remove the `Hold` from `ParkMarketplaceImport`.
2. Register the hardened `RegisterOutboxHandlers` processor in the worker.
3. Deploy. The dispatcher claims the held events in `created_at` order on its
   next poll.

## Payment events parked by a permanent failure

The AR online-payment handler (`internal/ar/events.go`, registered for
`payment.captured` and `payment.settled`) never acknowledges a failure. When
an event can never succeed it returns an error wrapping `outbox.ErrPermanent`:
the invoice it names does not exist, the invoice belongs to another company
than the event, or the worker system user (`WORKER_SYSTEM_USER_ID`) is not
configured. The dispatcher then records the error in `last_error` and sets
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
