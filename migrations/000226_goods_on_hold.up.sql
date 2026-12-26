-- Which goods an active quality hold keeps where they are. Until now only holds that name a product did anything to stock:
-- one on a receipt or a work order kept nothing, and one on a lot kept every lot of the product.
--
-- held_goods lists what is held of a product in a warehouse. Without a lot and a quantity it is all of the product; with a
-- lot, that lot; with an empty lot, so much of what came without one, which nobody can tell apart from the rest. A document
-- with several holds counts once for each of them: whoever adds quantities up takes each document once.
CREATE FUNCTION held_goods(warehouse BIGINT, product BIGINT) RETURNS TABLE (hold_id BIGINT, document TEXT, lot TEXT, qty NUMERIC) LANGUAGE sql STABLE AS $$
    WITH holds AS MATERIALIZED (
        SELECT h.*, h.reference_module || ' ' || h.reference_id AS document FROM warehouses w JOIN branches b ON b.id = w.branch_id JOIN qms_holds h ON h.company_id = b.company_id
        WHERE w.id = warehouse AND h.status = 'ACTIVE' AND COALESCE(h.warehouse_id, w.id) = w.id AND COALESCE(h.product_id, product) = product
    )
    SELECT h.id, h.document, NULL::text, NULL::numeric FROM holds h WHERE h.product_id IS NOT NULL AND h.lot_id IS NULL
    UNION ALL
    SELECT h.id, h.document, l.lot_number, NULL FROM holds h JOIN inventory_lots l ON l.id = h.lot_id AND l.product_id = product
    UNION ALL
    SELECT h.id, h.document, COALESCE(l.lot_number, ''), CASE WHEN COALESCE(l.lot_number, '') = '' THEN SUM(l.qty) END
    FROM holds h JOIN grns g ON g.id = h.reference_id AND g.company_id = h.company_id AND g.status = 'POSTED' JOIN grn_lines l ON l.grn_id = g.id AND l.product_id = product
    WHERE h.product_id IS NULL AND h.reference_module = 'GRN' AND (COALESCE(l.lot_number, '') <> '' OR g.warehouse_id = warehouse)
    GROUP BY 1, 2, 3
    UNION ALL
    -- What a work order made is in the movements of its receipts.
    SELECT h.id, h.document, COALESCE(l.lot_number, ''), CASE WHEN l.id IS NULL THEN SUM(m.qty) END
    FROM holds h JOIN mrp_work_orders o ON o.id = h.reference_id AND o.company_id = h.company_id AND o.product_id = product
        JOIN mrp_production_events e ON e.company_id = o.company_id AND e.work_order_id = o.id
        -- one by one through the index on the code, however many there are
        CROSS JOIN LATERAL (SELECT x.id, x.warehouse_id FROM inventory_tx x WHERE x.code = 'MRP-RECEIPT-' || o.id || '-' || e.id OFFSET 0) t JOIN inventory_tx_lines m ON m.tx_id = t.id AND m.product_id = product LEFT JOIN inventory_lots l ON l.id = m.lot_id
    WHERE h.product_id IS NULL AND h.reference_module = 'WORK_ORDER' AND (l.id IS NOT NULL OR t.warehouse_id = warehouse)
    GROUP BY 1, 2, 3, l.id;
$$;

CREATE OR REPLACE FUNCTION lot_on_hold(lot BIGINT) RETURNS BOOLEAN LANGUAGE sql STABLE AS $$
    SELECT EXISTS (SELECT 1 FROM inventory_lots l, LATERAL held_goods(l.warehouse_id, l.product_id) g WHERE l.id = $1 AND g.lot = l.lot_number AND l.lot_number <> '');
$$;

-- An inspection planned on the page called its documents by other names, so that its hold was on nothing. To see the holds
-- that keep goods from now on:
--   SELECT h.id, h.company_id, i.reference_module, i.reference_id FROM qms_holds h JOIN qms_inspections i ON i.id = h.reference_id AND i.company_id = h.company_id
--   WHERE h.reference_module = 'INSPECTION' AND h.status = 'ACTIVE' AND i.reference_module IN ('PROCUREMENT', 'MANUFACTURING') AND i.reference_id IS NOT NULL
--   UNION ALL SELECT id, company_id, reference_module, reference_id FROM qms_holds WHERE status = 'ACTIVE' AND reference_module IN ('PROCUREMENT', 'MANUFACTURING');
UPDATE qms_holds h SET reference_module = CASE i.reference_module WHEN 'PROCUREMENT' THEN 'GRN' ELSE 'WORK_ORDER' END, reference_id = i.reference_id
FROM qms_inspections i
WHERE i.id = h.reference_id AND i.company_id = h.company_id AND h.reference_module = 'INSPECTION' AND h.status = 'ACTIVE'
    AND i.reference_module IN ('PROCUREMENT', 'MANUFACTURING') AND i.reference_id IS NOT NULL;
-- Those that programs placed by these names, where there is such a document.
UPDATE qms_holds h SET reference_module = 'GRN' WHERE reference_module = 'PROCUREMENT' AND status = 'ACTIVE' AND EXISTS (SELECT 1 FROM grns g WHERE g.id = h.reference_id AND g.company_id = h.company_id);
UPDATE qms_holds h SET reference_module = 'WORK_ORDER' WHERE reference_module = 'MANUFACTURING' AND status = 'ACTIVE' AND EXISTS (SELECT 1 FROM mrp_work_orders o WHERE o.id = h.reference_id AND o.company_id = h.company_id);
UPDATE qms_inspections SET reference_module = CASE reference_module WHEN 'PROCUREMENT' THEN 'GRN' ELSE 'WORK_ORDER' END WHERE reference_module IN ('PROCUREMENT', 'MANUFACTURING');
