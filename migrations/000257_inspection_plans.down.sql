-- An earlier release knows no hold on a quantity: those keep all of the product in the warehouse, or all of the lot, until
-- somebody releases them. That goes for those of which a count found nothing (qty = 0) as well: look at them first. The inspections stay without their goods, and a plan with the criteria that count now.
CREATE OR REPLACE FUNCTION held_goods(warehouse BIGINT, product BIGINT) RETURNS TABLE (hold_id BIGINT, document TEXT, lot TEXT, qty NUMERIC) LANGUAGE sql STABLE AS $$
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
DROP FUNCTION held_lots(BIGINT, BIGINT);
UPDATE qms_inspections SET status = 'CLOSED', withdrawn_because = NULL WHERE status = 'CANCELLED'; -- as nobody inspects them any more
ALTER TABLE qms_inspections DROP CONSTRAINT chk_qms_inspections_status, DROP COLUMN withdrawn_because,
    ADD CONSTRAINT chk_qms_inspections_status CHECK (status IN ('PLANNED', 'IN_PROGRESS', 'PASSED', 'FAILED', 'HOLD', 'CLOSED'));
ALTER TABLE qms_inspections
    DROP COLUMN plan_id, DROP COLUMN plan_version, DROP COLUMN product_id, DROP COLUMN warehouse_id, DROP COLUMN lot_id, DROP COLUMN operation_id,
    DROP COLUMN quantity, DROP COLUMN sample, DROP COLUMN hold_id,
    DROP CONSTRAINT qms_inspections_company_id_id_key;
SELECT keep_numbers_finite('qms_inspections');
DROP INDEX idx_qms_inspections_reference;
ALTER TABLE qms_holds DROP COLUMN qty, DROP COLUMN counted_off, DROP COLUMN part_of;
SELECT keep_numbers_finite('qms_holds');
DELETE FROM qms_inspection_plan_steps s USING qms_inspection_plans p WHERE p.id = s.plan_id AND s.version <> p.version;
ALTER TABLE qms_inspection_plan_steps DROP COLUMN company_id, DROP COLUMN version, DROP COLUMN kind, DROP COLUMN lower_limit, DROP COLUMN upper_limit, DROP COLUMN unit;
SELECT keep_numbers_finite('qms_inspection_plan_steps');
DROP TABLE qms_inspection_plan_versions;
ALTER TABLE qms_inspection_plans
    DROP COLUMN product_id, DROP COLUMN category_id, DROP COLUMN occasion, DROP COLUMN step, DROP COLUMN version,
    DROP CONSTRAINT qms_inspection_plans_company_id_id_key;
DROP TABLE qms_settings;
