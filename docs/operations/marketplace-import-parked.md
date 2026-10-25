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
