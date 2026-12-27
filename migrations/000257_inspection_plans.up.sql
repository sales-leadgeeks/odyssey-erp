-- Plans say what is inspected about which goods, and when; receipts, production and stock ask for an inspection by them,
-- and the goods stay until it has passed. What a company wants of that is in qms_settings; without a row they stay.
CREATE TABLE qms_settings (
    company_id BIGINT PRIMARY KEY REFERENCES companies(id) ON DELETE CASCADE,
    inspection_rule TEXT NOT NULL CHECK (inspection_rule IN ('OFF', 'WARN', 'HOLD')),
    changed_by BIGINT NOT NULL REFERENCES users(id),
    changed_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- A plan that names its goods and an occasion is in use. Those of earlier releases do not, until somebody completes them.
ALTER TABLE qms_inspection_plans
    ADD COLUMN product_id BIGINT REFERENCES products(id),
    ADD COLUMN category_id BIGINT REFERENCES categories(id),
    ADD COLUMN occasion TEXT CHECK (occasion IN ('RECEIPT', 'PRODUCTION', 'STOCK')),
    ADD COLUMN step INTEGER CHECK (step > 0), -- of the routing; without one it is about finished goods
    ADD COLUMN version INTEGER NOT NULL DEFAULT 0,
    ADD UNIQUE (company_id, id);

-- What a version says never changes, so that an inspection keeps the plan as it was.
CREATE TABLE qms_inspection_plan_versions (
    company_id BIGINT NOT NULL,
    plan_id BIGINT NOT NULL,
    version INTEGER NOT NULL CHECK (version > 0),
    sample_kind TEXT NOT NULL CHECK (sample_kind IN ('ALL', 'COUNT', 'PERCENT')),
    sample_number NUMERIC(14,4),
    written_by BIGINT NOT NULL REFERENCES users(id),
    written_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (company_id, plan_id, version),
    FOREIGN KEY (company_id, plan_id) REFERENCES qms_inspection_plans(company_id, id) ON DELETE CASCADE,
    CHECK (CASE sample_kind WHEN 'ALL' THEN sample_number IS NULL WHEN 'COUNT' THEN COALESCE(sample_number, 0) > 0 ELSE COALESCE(sample_number, 0) > 0 AND sample_number <= 100 END)
);
SELECT keep_numbers_finite('qms_inspection_plan_versions');

INSERT INTO qms_inspection_plan_versions (company_id, plan_id, version, sample_kind, written_by, written_at)
SELECT p.company_id, p.id, 1, 'ALL', p.created_by, p.created_at FROM qms_inspection_plans p WHERE EXISTS (SELECT 1 FROM qms_inspection_plan_steps s WHERE s.plan_id = p.id);
UPDATE qms_inspection_plans p SET version = 1 WHERE EXISTS (SELECT 1 FROM qms_inspection_plan_steps s WHERE s.plan_id = p.id);
UPDATE qms_inspection_plans p SET product_id = p.reference_id FROM products x
WHERE p.reference_module = 'PRODUCT' AND x.id = p.reference_id AND COALESCE(x.company_id, p.company_id) = p.company_id;

-- The steps of a plan are its criteria: something to measure, or a question to answer with yes.
ALTER TABLE qms_inspection_plan_steps
    ADD COLUMN company_id BIGINT,
    ADD COLUMN version INTEGER NOT NULL DEFAULT 1,
    ADD COLUMN kind TEXT NOT NULL DEFAULT 'YES_NO' CHECK (kind IN ('MEASURE', 'YES_NO')),
    ADD COLUMN lower_limit NUMERIC(18,6),
    ADD COLUMN upper_limit NUMERIC(18,6),
    ADD COLUMN unit TEXT NOT NULL DEFAULT '' CHECK (LENGTH(unit) <= 30);
UPDATE qms_inspection_plan_steps s SET company_id = p.company_id FROM qms_inspection_plans p WHERE p.id = s.plan_id;
ALTER TABLE qms_inspection_plan_steps
    ALTER COLUMN company_id SET NOT NULL,
    ALTER COLUMN version DROP DEFAULT,
    ADD FOREIGN KEY (company_id, plan_id, version) REFERENCES qms_inspection_plan_versions(company_id, plan_id, version) ON DELETE CASCADE,
    ADD CHECK (CASE kind WHEN 'MEASURE' THEN COALESCE(lower_limit, upper_limit) IS NOT NULL ELSE lower_limit IS NULL AND upper_limit IS NULL END),
    ADD CHECK (lower_limit <= upper_limit);
SELECT keep_numbers_finite('qms_inspection_plan_steps');
CREATE INDEX idx_qms_plan_steps_version ON qms_inspection_plan_steps (company_id, plan_id, version, step_sequence);

ALTER TABLE qms_inspection_plans ADD CHECK (occasion IS NULL OR version > 0 AND (product_id IS NULL) <> (category_id IS NULL)), ADD CHECK (step IS NULL OR occasion IS NOT NULL AND occasion = 'PRODUCTION' AND product_id IS NOT NULL);
-- One answer to the question which plan counts.
CREATE UNIQUE INDEX qms_inspection_plans_in_use ON qms_inspection_plans (company_id, occasion, COALESCE(product_id, 0), COALESCE(category_id, 0), COALESCE(step, 0)) WHERE is_active AND occasion IS NOT NULL;
CREATE INDEX idx_qms_plans_category ON qms_inspection_plans (category_id) WHERE category_id IS NOT NULL;

-- A hold on a quantity: so much of a product in a warehouse, or of one lot there. counted_off is what a stock take did not
-- find of it: when a later one does, it is on hold again, as a part of this hold if that is in another lot or warehouse.
ALTER TABLE qms_holds
    ADD COLUMN qty NUMERIC(14,4) CHECK (qty >= 0),
    ADD COLUMN counted_off NUMERIC(14,4) NOT NULL DEFAULT 0 CHECK (counted_off >= 0),
    ADD COLUMN part_of BIGINT REFERENCES qms_holds(id),
    ADD CHECK (qty IS NULL AND counted_off = 0 AND part_of IS NULL OR qty IS NOT NULL AND product_id IS NOT NULL AND warehouse_id IS NOT NULL);
SELECT keep_numbers_finite('qms_holds');
CREATE INDEX idx_qms_holds_part_of ON qms_holds (part_of) WHERE part_of IS NOT NULL;

-- An inspection names its goods: in stock, or on a step of a production order.
ALTER TABLE qms_inspections
    ADD COLUMN plan_id BIGINT,
    ADD COLUMN plan_version INTEGER,
    ADD COLUMN product_id BIGINT REFERENCES products(id),
    ADD COLUMN warehouse_id BIGINT REFERENCES warehouses(id),
    ADD COLUMN lot_id BIGINT REFERENCES inventory_lots(id),
    ADD COLUMN operation_id BIGINT,
    ADD COLUMN quantity NUMERIC(14,4) CHECK (quantity > 0),
    ADD COLUMN sample NUMERIC(14,4) CHECK (sample > 0 AND sample <= quantity),
    ADD COLUMN hold_id BIGINT REFERENCES qms_holds(id),
    ADD COLUMN withdrawn_because TEXT,
    ADD UNIQUE (company_id, id),
    ADD FOREIGN KEY (company_id, plan_id, plan_version) REFERENCES qms_inspection_plan_versions(company_id, plan_id, version),
    ADD FOREIGN KEY (operation_id, company_id) REFERENCES mrp_work_order_operations(id, company_id),
    ADD CHECK ((plan_id IS NULL) = (plan_version IS NULL)),
    ADD CHECK (quantity IS NULL AND lot_id IS NULL AND operation_id IS NULL OR quantity IS NOT NULL AND product_id IS NOT NULL AND (warehouse_id IS NULL) <> (operation_id IS NULL));
SELECT keep_numbers_finite('qms_inspections');
ALTER TABLE qms_inspections DROP CONSTRAINT chk_qms_inspections_status,
    ADD CONSTRAINT chk_qms_inspections_status CHECK (status IN ('PLANNED', 'IN_PROGRESS', 'PASSED', 'FAILED', 'HOLD', 'CLOSED', 'CANCELLED') AND (status = 'CANCELLED') = (withdrawn_because IS NOT NULL));
-- The hold that a failed inspection made, by what earlier releases wrote on it: whoever inspected does not let it go.
UPDATE qms_inspections i SET hold_id = h.id FROM qms_holds h WHERE h.company_id = i.company_id AND h.status = 'ACTIVE' AND i.status = 'HOLD' AND h.reason = 'Inspection ' || i.id || ' failed'
    AND h.id = (SELECT MIN(x.id) FROM qms_holds x WHERE x.company_id = h.company_id AND x.status = 'ACTIVE' AND x.reason = h.reason);
CREATE INDEX idx_qms_inspections_reference ON qms_inspections (company_id, reference_module, reference_id);
CREATE INDEX idx_qms_inspections_goods ON qms_inspections (company_id, product_id, warehouse_id) WHERE quantity IS NOT NULL;
CREATE UNIQUE INDEX qms_inspections_hold ON qms_inspections (hold_id) WHERE hold_id IS NOT NULL;

-- held_goods as in 000226, and holds on a quantity. A lot with a quantity is on hold in one warehouse and in part. A step that
-- is inspected (since) holds its order, and of the finished goods only those that came afterwards.
CREATE OR REPLACE FUNCTION held_goods(warehouse BIGINT, product BIGINT) RETURNS TABLE (hold_id BIGINT, document TEXT, lot TEXT, qty NUMERIC) LANGUAGE sql STABLE AS $$
    WITH holds AS MATERIALIZED (
        SELECT h.*, h.reference_module || ' ' || h.reference_id AS document, i.reference_module AS came_with, i.reference_id AS came_with_id, i.created_at AS asked, CASE WHEN i.operation_id IS NOT NULL THEN i.created_at END AS since
        FROM warehouses w JOIN branches b ON b.id = w.branch_id JOIN qms_holds h ON h.company_id = b.company_id LEFT JOIN qms_inspections i ON i.hold_id = h.id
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
    SELECT h.id, h.document, COALESCE(l.lot_number, ''), CASE WHEN l.id IS NULL THEN SUM(m.qty) END
    FROM holds h JOIN mrp_work_orders o ON o.id = h.reference_id AND o.company_id = h.company_id AND o.product_id = product
        JOIN mrp_production_events e ON e.company_id = o.company_id AND e.work_order_id = o.id
        -- one by one through the index on the code, however many there are
        CROSS JOIN LATERAL (SELECT x.id, x.warehouse_id FROM inventory_tx x WHERE x.code = 'MRP-RECEIPT-' || o.id || '-' || e.id AND x.created_at >= COALESCE(h.since, '-infinity') OFFSET 0) t JOIN inventory_tx_lines m ON m.tx_id = t.id AND m.product_id = product LEFT JOIN inventory_lots l ON l.id = m.lot_id
    WHERE h.product_id IS NULL AND h.reference_module = 'WORK_ORDER' AND (l.id IS NOT NULL OR t.warehouse_id = warehouse)
    GROUP BY 1, 2, 3, l.id;
$$;

-- How much of each lot of a product in a warehouse is on hold.
CREATE FUNCTION held_lots(warehouse BIGINT, product BIGINT) RETURNS TABLE (lot TEXT, qty NUMERIC) LANGUAGE sql STABLE AS $$
    SELECT l.lot_number, CASE WHEN BOOL_OR(g.qty IS NULL) THEN l.qty_on_hand ELSE LEAST(SUM(g.qty), l.qty_on_hand) END
    FROM held_goods(warehouse, product) g JOIN inventory_lots l ON l.product_id = product AND l.warehouse_id = warehouse AND l.lot_number = g.lot
    WHERE g.lot <> '' GROUP BY l.lot_number, l.qty_on_hand;
$$;
