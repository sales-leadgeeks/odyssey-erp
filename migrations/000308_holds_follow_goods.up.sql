-- Goods of a whole lot, a receipt or a work order on hold that are in another lot now, or without one, are a part of that hold
-- with a quantity. held_goods is that of 000257, but those parts are goods of their own: they are no longer among what the hold
-- itself is on, so their quantities add up. Finished goods without a lot that somebody has scrapped do not count any more.
SET lock_timeout = '5s';
CREATE OR REPLACE FUNCTION held_goods(warehouse BIGINT, product BIGINT) RETURNS TABLE (hold_id BIGINT, document TEXT, lot TEXT, qty NUMERIC) LANGUAGE sql STABLE AS $$
    WITH holds AS MATERIALIZED (
        SELECT h.*, CASE WHEN whole.id IS NULL THEN h.reference_module || ' ' || h.reference_id ELSE 'HOLD ' || whole.id END AS document, i.reference_module AS came_with, i.reference_id AS came_with_id, i.created_at AS asked, CASE WHEN i.operation_id IS NOT NULL THEN i.created_at END AS since
        FROM warehouses w JOIN branches b ON b.id = w.branch_id JOIN qms_holds h ON h.company_id = b.company_id LEFT JOIN qms_inspections i ON i.hold_id = h.id LEFT JOIN qms_holds whole ON whole.id = h.part_of AND whole.qty IS NULL
        WHERE w.id = warehouse AND h.status = 'ACTIVE' AND h.qty IS DISTINCT FROM 0 AND COALESCE(h.warehouse_id, w.id) = w.id AND COALESCE(h.product_id, product) = product
    ), documents AS MATERIALIZED (SELECT h.reference_module, h.reference_id, h.since FROM holds h WHERE h.product_id IS NULL)
    SELECT h.id, h.document, NULL::text, NULL::numeric FROM holds h WHERE h.product_id IS NOT NULL AND h.lot_id IS NULL AND h.qty IS NULL
    UNION ALL
    SELECT h.id, h.document, l.lot_number, h.qty FROM holds h JOIN inventory_lots l ON l.id = h.lot_id AND l.product_id = product
    UNION ALL
    SELECT h.id, h.document, '', h.qty FROM holds h WHERE h.lot_id IS NULL AND h.qty IS NOT NULL
        -- A hold on all that the document of the inspection brought means these goods as well.
        AND NOT EXISTS (SELECT 1 FROM documents d WHERE d.reference_module = h.came_with AND d.reference_id = h.came_with_id AND h.asked >= COALESCE(d.since, '-infinity'))
    UNION ALL
    SELECT h.id, h.document, COALESCE(l.lot_number, ''), CASE WHEN COALESCE(l.lot_number, '') = '' THEN SUM(l.qty) END
    FROM holds h JOIN grns g ON g.id = h.reference_id AND g.company_id = h.company_id AND g.status = 'POSTED' JOIN grn_lines l ON l.grn_id = g.id AND l.product_id = product
    WHERE h.product_id IS NULL AND h.reference_module = 'GRN' AND (COALESCE(l.lot_number, '') <> '' OR g.warehouse_id = warehouse)
    GROUP BY 1, 2, 3
    UNION ALL
    -- What a work order made is in the movements of its receipts.
    SELECT h.id, h.document, COALESCE(l.lot_number, ''), CASE WHEN l.id IS NULL THEN SUM(m.qty) - COALESCE(MAX(gone.qty), 0) END
    FROM holds h JOIN mrp_work_orders o ON o.id = h.reference_id AND o.company_id = h.company_id AND o.product_id = product
        JOIN mrp_production_events e ON e.company_id = o.company_id AND e.work_order_id = o.id
        -- one by one through the index on the code, however many there are
        CROSS JOIN LATERAL (SELECT x.id, x.warehouse_id FROM inventory_tx x WHERE x.code = 'MRP-RECEIPT-' || o.id || '-' || e.id AND x.created_at >= COALESCE(h.since, '-infinity') OFFSET 0) t JOIN inventory_tx_lines m ON m.tx_id = t.id AND m.product_id = product LEFT JOIN inventory_lots l ON l.id = m.lot_id
        LEFT JOIN LATERAL (SELECT SUM(d.quantity) AS qty FROM qms_goods_decisions d WHERE d.company_id = h.company_id AND d.hold_id = h.id AND d.decision = 'SCRAP' AND d.warehouse_id = warehouse AND d.lot_number = '') gone ON l.id IS NULL
    WHERE h.product_id IS NULL AND h.reference_module = 'WORK_ORDER' AND (l.id IS NOT NULL OR t.warehouse_id = warehouse)
    GROUP BY 1, 2, 3, l.id HAVING l.id IS NOT NULL OR SUM(m.qty) > COALESCE(MAX(gone.qty), 0);
$$;
RESET lock_timeout;
