-- The orders that were taken over stay, with their mappings, so that none comes twice. News of orders that still wait are held
-- again as the earlier release does it, unless they are so old that who has ordered was taken out of them.
UPDATE outbox_events e SET published_at = NULL, publish_attempts = 0, last_error = NULL, next_attempt_at = NOW()
FROM marketplace_orders o
WHERE o.sales_order_id IS NULL AND o.state IN ('WAITING', 'PROBLEM') AND e.event_type = 'ecommerce.order.created' AND e.published_at IS NOT NULL
    AND e.aggregate_type = 'ConnectorConnection' AND e.aggregate_id = o.connection_id AND e.company_id = o.company_id AND e.payload->>'id' = o.remote_id;
ALTER TABLE connector_inbox_events DROP COLUMN problem;
DROP TABLE marketplace_stock;
DROP TABLE marketplace_shipments;
DROP TABLE marketplace_orders;
DROP TABLE marketplace_settings;
ALTER TABLE connector_connections DROP CONSTRAINT connector_connections_id_company_key;
