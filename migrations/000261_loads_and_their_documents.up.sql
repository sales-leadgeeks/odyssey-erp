-- A load knows the delivery orders and transfer orders that it carries. Loads of earlier releases name goods without a
-- document (load_items). Those that were sent and never delivered are found with
--   SELECT load_number FROM v_loads WHERE state = 'DISPATCHED';
-- and /distribution/loads?status=DISPATCHED puts them right.
--
-- Locks: loads, planning_rules, products, delivery_orders and transfer_orders for a moment each. After 5 seconds of waiting
-- the migration gives up and has changed nothing; run "migrate force" with the version before and then the migration again.
SET lock_timeout = '5s';

CREATE TABLE load_documents (
    id BIGSERIAL PRIMARY KEY,
    company_id BIGINT NOT NULL REFERENCES companies(id),
    load_id BIGINT NOT NULL,
    delivery_order_id BIGINT,
    transfer_order_id BIGINT,
    stop INTEGER NOT NULL CHECK (stop > 0),
    active BOOLEAN NOT NULL DEFAULT TRUE,
    failed_at TIMESTAMPTZ,
    reason TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT load_documents_one_document CHECK (num_nonnulls(delivery_order_id, transfer_order_id) = 1),
    CONSTRAINT load_documents_load_fkey FOREIGN KEY (company_id, load_id) REFERENCES loads(company_id, id),
    CONSTRAINT load_documents_delivery_order_fkey FOREIGN KEY (company_id, delivery_order_id) REFERENCES delivery_orders(company_id, id),
    CONSTRAINT load_documents_transfer_order_fkey FOREIGN KEY (company_id, transfer_order_id) REFERENCES transfer_orders(company_id, id)
);
COMMENT ON COLUMN load_documents.stop IS 'documents for one place have the same number';
COMMENT ON COLUMN load_documents.active IS 'false once the load was cancelled or the goods came back: another load may take the document';
CREATE INDEX idx_load_documents_load ON load_documents (load_id, stop);
CREATE UNIQUE INDEX uq_load_documents_delivery_order ON load_documents (delivery_order_id) WHERE active;
CREATE UNIQUE INDEX uq_load_documents_transfer_order ON load_documents (transfer_order_id) WHERE active;

ALTER TABLE loads ADD COLUMN tracking_number TEXT NOT NULL DEFAULT '', ADD COLUMN reason TEXT NOT NULL DEFAULT '';
ALTER TABLE planning_rules ADD COLUMN effect TEXT NOT NULL DEFAULT 'BLOCK' CHECK (effect IN ('BLOCK', 'WARN'));
UPDATE planning_rules SET is_active = TRUE WHERE is_active IS NULL;
ALTER TABLE planning_rules ALTER COLUMN is_active SET NOT NULL;
ALTER TABLE products ADD COLUMN volume_cbm NUMERIC(14, 6) CHECK (volume_cbm > 0);
SELECT keep_numbers_finite('products');

-- How a document of a load stands is what the document itself says.
CREATE VIEW v_load_documents AS
SELECT d.id, d.company_id, d.load_id, d.stop, d.active, d.failed_at, d.reason,
    CASE WHEN d.delivery_order_id IS NULL THEN 'TRANSFER' ELSE 'DELIVERY' END AS kind,
    COALESCE(d.delivery_order_id, d.transfer_order_id) AS document_id,
    COALESCE(o.doc_number, t.transfer_number) AS number,
    CASE WHEN NOT d.active THEN 'BACK'
        WHEN o.status = 'DELIVERED' OR t.status = 'RECEIVED' THEN 'ARRIVED'
        WHEN o.status = 'IN_TRANSIT' OR t.status = 'IN_TRANSIT' THEN 'IN_TRANSIT'
        WHEN o.status = 'CONFIRMED' OR t.status = 'APPROVED' THEN 'WAITING'
        WHEN t.actual_dispatch_at IS NOT NULL THEN 'BACK'
        ELSE 'CANCELLED' END AS state,
    COALESCE(o.delivered_at, t.actual_arrival_at) AS arrived_at
FROM load_documents d
LEFT JOIN delivery_orders o ON o.id = d.delivery_order_id
LEFT JOIN transfer_orders t ON t.id = d.transfer_order_id;

-- So a load on its way has arrived when nothing on it is open any more, whoever finished the last document and where.
CREATE VIEW v_loads AS
SELECT l.id, l.company_id, d.documents, d.open, d.failed,
    CASE WHEN l.status IN ('DRAFT', 'PLANNED', 'READY') THEN 'PLANNED'
        WHEN l.status IN ('DISPATCHED', 'IN_TRANSIT') AND d.documents = 0 THEN 'DISPATCHED'
        WHEN l.status = 'IN_TRANSIT' AND d.open = 0 AND d.arrived = 0 THEN 'CANCELLED'
        WHEN l.status = 'IN_TRANSIT' AND d.open = 0 THEN 'DELIVERED'
        ELSE l.status END AS state,
    COALESCE(l.actual_delivery_at, CASE WHEN d.open = 0 THEN d.last_arrival END) AS arrived_at
FROM loads l
CROSS JOIN LATERAL (
    SELECT COUNT(*)::int AS documents,
        (COUNT(*) FILTER (WHERE x.state IN ('WAITING', 'IN_TRANSIT')))::int AS open,
        (COUNT(*) FILTER (WHERE x.state = 'ARRIVED'))::int AS arrived,
        (COUNT(*) FILTER (WHERE x.state = 'IN_TRANSIT' AND x.failed_at IS NOT NULL))::int AS failed,
        MAX(x.arrived_at) AS last_arrival
    FROM v_load_documents x WHERE x.load_id = l.id
) d;

RESET lock_timeout;
