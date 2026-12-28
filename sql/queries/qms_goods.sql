-- name: InspectionRule :one
-- What a company does with goods that a plan asks an inspection for: OFF, WARN or HOLD, which is what it does until it chooses.
-- A company that does without quality has nobody who could inspect them.
SELECT CASE WHEN company_uses(@company_id::bigint, 'qms') THEN COALESCE((SELECT s.inspection_rule FROM qms_settings s WHERE s.company_id = @company_id::bigint), 'HOLD') ELSE 'OFF' END::text AS rule;

-- name: SetInspectionRule :exec
INSERT INTO qms_settings (company_id, inspection_rule, changed_by) VALUES (@company_id, @rule, @actor_id)
ON CONFLICT (company_id) DO UPDATE SET inspection_rule = EXCLUDED.inspection_rule, changed_by = EXCLUDED.changed_by, changed_at = NOW();

-- name: ListInspectionPlans :many
-- With an id only that one.
SELECT p.id, p.name, COALESCE(p.description, '')::text AS description, p.is_active, COALESCE(p.occasion, '')::text AS occasion, COALESCE(p.step, 0)::int AS step, p.version,
    COALESCE(p.product_id, 0)::bigint AS product_id, COALESCE(x.sku || ' — ' || x.name, '')::text AS product, COALESCE(p.category_id, 0)::bigint AS category_id, COALESCE(c.code || ' — ' || c.name, '')::text AS category,
    COALESCE(v.sample_kind, 'ALL')::text AS sample_kind, COALESCE(TRIM_SCALE(v.sample_number)::text, '')::text AS sample_number, COALESCE(NULLIF(u.name, ''), u.email, '')::text AS written_by, v.written_at,
    (SELECT COUNT(*) FROM qms_inspection_plan_steps s WHERE s.company_id = p.company_id AND s.plan_id = p.id AND s.version = p.version)::int AS criteria
FROM qms_inspection_plans p LEFT JOIN products x ON x.id = p.product_id LEFT JOIN categories c ON c.id = p.category_id
    LEFT JOIN qms_inspection_plan_versions v ON v.company_id = p.company_id AND v.plan_id = p.id AND v.version = p.version LEFT JOIN users u ON u.id = v.written_by
WHERE p.company_id = sqlc.arg(company_id) AND (sqlc.arg(id)::bigint = 0 OR p.id = sqlc.arg(id)::bigint)
ORDER BY p.is_active DESC, p.occasion NULLS FIRST, p.name, p.id LIMIT 500;

-- name: PlanVersions :many
SELECT v.version, v.sample_kind, COALESCE(TRIM_SCALE(v.sample_number)::text, '')::text AS sample_number, v.written_at, COALESCE(NULLIF(u.name, ''), u.email)::text AS written_by
FROM qms_inspection_plan_versions v JOIN users u ON u.id = v.written_by WHERE v.company_id = @company_id AND v.plan_id = @plan_id ORDER BY v.version DESC LIMIT 100;

-- name: PlanCriteria :many
SELECT s.id, s.step_sequence, s.name, COALESCE(s.instructions, '')::text AS instructions, s.is_required, s.kind, COALESCE(TRIM_SCALE(s.lower_limit)::text, '')::text AS lower_limit, COALESCE(TRIM_SCALE(s.upper_limit)::text, '')::text AS upper_limit, s.unit
FROM qms_inspection_plan_steps s WHERE s.company_id = @company_id AND s.plan_id = @plan_id AND s.version = @version ORDER BY s.step_sequence, s.id;

-- name: AddInspectionPlan :one
INSERT INTO qms_inspection_plans (company_id, name, is_active, created_by) VALUES (@company_id, @name, FALSE, @actor_id) RETURNING id;

-- name: LockInspectionPlan :one
SELECT p.version, p.is_active, (p.occasion IS NOT NULL)::boolean AS complete FROM qms_inspection_plans p WHERE p.id = @id AND p.company_id = @company_id FOR UPDATE;

-- name: AddPlanVersion :exec
INSERT INTO qms_inspection_plan_versions (company_id, plan_id, version, sample_kind, sample_number, written_by) VALUES (@company_id, @plan_id, @version, @sample_kind, NULLIF(@sample_number::text, '')::numeric, @actor_id);

-- name: AddPlanCriterion :exec
INSERT INTO qms_inspection_plan_steps (company_id, plan_id, version, step_sequence, name, instructions, is_required, kind, lower_limit, upper_limit, unit)
VALUES (@company_id, @plan_id, @version, @step_sequence, @name, NULLIF(@instructions::text, ''), @is_required, @kind, NULLIF(@lower_limit::text, '')::numeric, NULLIF(@upper_limit::text, '')::numeric, @unit);

-- name: UseInspectionPlan :exec
UPDATE qms_inspection_plans SET name = @name, description = NULLIF(@description::text, ''), product_id = NULLIF(@product_id::bigint, 0), category_id = NULLIF(@category_id::bigint, 0), occasion = @occasion::text, step = NULLIF(@step::int, 0),
    version = @version, is_active = @is_active, updated_at = NOW()
WHERE id = @id AND company_id = @company_id;

-- name: SwitchInspectionPlan :exec
UPDATE qms_inspection_plans SET is_active = @is_active, updated_at = NOW() WHERE id = @id AND company_id = @company_id;

-- name: ListCategoriesOfCompany :many
SELECT c.id, c.code, c.name FROM categories c WHERE c.company_id IS NULL OR c.company_id = @company_id::bigint ORDER BY c.code, c.id LIMIT 2000;

-- name: CategoryVisibleToCompany :one
SELECT EXISTS (SELECT 1 FROM categories c WHERE c.id = @id::bigint AND (c.company_id IS NULL OR c.company_id = @company_id::bigint)) AS visible;

-- name: StepsOfProduct :many
-- The steps of the routings that a product is made by now.
SELECT DISTINCT o.sequence, o.name FROM mrp_routings r JOIN mrp_routing_operations o ON o.routing_id = r.id WHERE r.company_id = @company_id AND r.product_id = @product_id AND r.active ORDER BY o.sequence, o.name;

-- name: PlansFor :many
-- The plan for each of these products on an occasion: its own, else that of its category, else that of the nearest one above.
WITH RECURSIVE above(product_id, category_id, distance) AS (
    SELECT p.id, p.category_id, 1 FROM products p WHERE p.id = ANY(@products::bigint[]) AND (p.company_id IS NULL OR p.company_id = @company_id::bigint)
    UNION ALL SELECT a.product_id, c.parent_id, a.distance + 1 FROM above a JOIN categories c ON c.id = a.category_id WHERE c.parent_id IS NOT NULL AND a.distance < 20
)
SELECT DISTINCT ON (a.product_id) a.product_id::bigint AS product_id, x.sku, x.name AS product, p.id AS plan_id, p.version, v.sample_kind, COALESCE(v.sample_number::text, '')::text AS sample_number
FROM above a JOIN products x ON x.id = a.product_id
    JOIN qms_inspection_plans p ON p.company_id = @company_id::bigint AND p.is_active AND p.occasion = @occasion::text AND COALESCE(p.step, 0) = @step::int AND (p.product_id = a.product_id AND a.distance = 1 OR p.category_id = a.category_id)
    JOIN qms_inspection_plan_versions v ON v.company_id = p.company_id AND v.plan_id = p.id AND v.version = p.version
ORDER BY a.product_id, p.product_id IS NULL, a.distance;

-- name: AskForInspection :one
INSERT INTO qms_inspections (company_id, name, description, reference_module, reference_id, status, inspector_id, scheduled_at, created_by, updated_by,
    plan_id, plan_version, product_id, warehouse_id, lot_id, operation_id, quantity, sample)
VALUES (@company_id, @name, NULLIF(@description::text, ''), @reference_module, NULLIF(@reference_id::bigint, 0), 'PLANNED', NULLIF(@inspector_id::bigint, 0), COALESCE(sqlc.narg(scheduled_at)::timestamptz, NOW()), @actor_id, @actor_id,
    NULLIF(@plan_id::bigint, 0), NULLIF(@plan_version::int, 0), @product_id::bigint, NULLIF(@warehouse_id::bigint, 0), NULLIF(@lot_id::bigint, 0), NULLIF(@operation_id::bigint, 0), NULLIF(@quantity::text, '')::numeric, NULLIF(@sample::text, '')::numeric)
RETURNING id;

-- name: InspectionHeldBy :exec
UPDATE qms_inspections SET hold_id = @hold_id::bigint WHERE id = @id AND company_id = @company_id;

-- name: StockNotHeld :one
-- What is there of the goods of an inspection and is not on hold for others. A hold on the document that brought them means
-- the same goods. The caller has the balance locked.
SELECT GREATEST(COALESCE((SELECT CASE WHEN @lot_id::bigint = 0 THEN b.qty - COALESCE((SELECT SUM(l.qty_on_hand) FROM inventory_lots l WHERE l.product_id = b.product_id AND l.warehouse_id = b.warehouse_id), 0)
            ELSE COALESCE((SELECT l.qty_on_hand FROM inventory_lots l WHERE l.id = @lot_id::bigint), 0) END
        FROM inventory_balances b JOIN warehouses w ON w.id = b.warehouse_id JOIN branches r ON r.id = w.branch_id WHERE b.product_id = @product_id AND b.warehouse_id = @warehouse_id AND r.company_id = @company_id), 0)
    - COALESCE((SELECT SUM(d.qty) FROM (SELECT MAX(g.qty) AS qty FROM held_goods(@warehouse_id::bigint, @product_id::bigint) g WHERE g.qty IS NOT NULL AND g.document <> @document::text
            AND g.lot = COALESCE((SELECT l.lot_number FROM inventory_lots l WHERE l.id = @lot_id::bigint), '') GROUP BY g.document) d), 0), 0)::numeric(14,4)::text AS quantity;

-- name: LockHoldsOfProduct :exec
-- A count changes the holds on a quantity of a product in all warehouses of the company, and every count takes them in the
-- same order: two at the same time would wait for each other otherwise. With them those on whole lots and documents there.
SELECT h.id FROM qms_holds h WHERE h.company_id = (SELECT b.company_id FROM warehouses w JOIN branches b ON b.id = w.branch_id WHERE w.id = @warehouse_id::bigint) AND h.status = 'ACTIVE'
    AND (h.qty IS NOT NULL AND h.product_id = @product_id::bigint OR h.id IN (SELECT g.hold_id FROM held_goods(@warehouse_id::bigint, @product_id::bigint) g))
ORDER BY h.id FOR UPDATE;

-- name: PartsOnHold :many
-- The holds on a quantity of a product in a warehouse, the newest first, with what is there of the lot or without one. whole is
-- the one that remembers what is missing: a hold on a whole lot or document has no quantity, and its parts do so themselves.
SELECT h.id, h.company_id, COALESCE((SELECT x.id FROM qms_holds x WHERE x.id = h.part_of AND x.qty IS NOT NULL), h.id)::bigint AS whole, h.qty::text AS quantity, COALESCE(h.lot_id, 0)::bigint AS lot_id,
    CASE WHEN h.lot_id IS NOT NULL THEN COALESCE((SELECT l.qty_on_hand FROM inventory_lots l WHERE l.id = h.lot_id), 0)
        ELSE GREATEST(COALESCE((SELECT s.qty FROM inventory_balances s WHERE s.product_id = h.product_id AND s.warehouse_id = h.warehouse_id), 0) - COALESCE((SELECT SUM(l.qty_on_hand) FROM inventory_lots l WHERE l.product_id = h.product_id AND l.warehouse_id = h.warehouse_id), 0), 0) END::numeric(14,4)::text AS there
FROM qms_holds h WHERE h.company_id = (SELECT b.company_id FROM warehouses w JOIN branches b ON b.id = w.branch_id WHERE w.id = @warehouse_id::bigint) AND h.status = 'ACTIVE' AND h.qty > 0 AND h.product_id = @product_id::bigint AND h.warehouse_id = @warehouse_id::bigint
ORDER BY h.id DESC FOR UPDATE OF h;

-- name: HoldsToPutBack :many
-- The holds of a company of which a count did not find everything, for goods of the product that one has found in a warehouse:
-- first those on the same lot there, then those of that warehouse, the oldest first.
SELECT h.id, h.company_id, h.counted_off::text AS missing, found.lot_id, (h.warehouse_id = @warehouse_id::bigint AND COALESCE(h.lot_id, 0) = found.lot_id)::boolean AS here
FROM qms_holds h CROSS JOIN (SELECT COALESCE((SELECT l.id FROM inventory_lots l WHERE l.product_id = @product_id::bigint AND l.warehouse_id = @warehouse_id::bigint AND l.lot_number = @lot::text), 0)::bigint AS lot_id) found
WHERE h.company_id = (SELECT b.company_id FROM warehouses w JOIN branches b ON b.id = w.branch_id WHERE w.id = @warehouse_id::bigint) AND h.status = 'ACTIVE' AND h.counted_off > 0 AND h.product_id = @product_id::bigint
ORDER BY 5 DESC, h.warehouse_id = @warehouse_id::bigint DESC, h.id FOR UPDATE OF h;

-- name: ChangeHold :exec
UPDATE qms_holds SET qty = qty + NULLIF(@more::text, '')::numeric, counted_off = counted_off + NULLIF(@missing::text, '')::numeric WHERE id = @id AND company_id = @company_id AND status = 'ACTIVE';

-- name: AlreadyOnHold :one
-- Whether a hold on a whole lot or document means the goods of a lot, or without one, in a warehouse already. hold can be a part of it.
SELECT EXISTS (SELECT 1 FROM qms_holds h JOIN qms_holds w ON w.id = COALESCE(h.part_of, h.id) AND w.qty IS NULL JOIN held_goods(@warehouse_id::bigint, h.product_id) g ON g.hold_id = w.id AND g.lot = @lot::text WHERE h.id = @hold::bigint AND h.company_id = @company_id) AS known;
-- name: WholeOnHold :many
-- The holds on whole lots and documents that keep goods of a product in a warehouse: which lots, and of what came without one
-- how much, in ten-thousandths; 0 is all of the lot.
SELECT h.id, h.company_id, g.lot::text AS lot, COALESCE(g.qty * 10000, 0)::bigint AS units FROM held_goods(@warehouse_id::bigint, @product_id::bigint) g JOIN qms_holds h ON h.id = g.hold_id WHERE h.qty IS NULL AND g.lot IS NOT NULL ORDER BY h.id, g.lot;
-- name: LotNamed :one
SELECT COALESCE((SELECT l.id FROM inventory_lots l WHERE l.product_id = @product_id AND l.warehouse_id = @warehouse_id AND l.lot_number = @lot), 0)::bigint AS id;
-- name: FollowGoods :exec
-- A part of a hold on a whole lot or document, for goods of it that are in another lot now.
INSERT INTO qms_holds (company_id, reference_module, reference_id, reason, created_by, product_id, warehouse_id, lot_id, qty, part_of)
SELECT h.company_id, h.reference_module, h.reference_id, h.reason, h.created_by, @product_id::bigint, @warehouse_id::bigint, NULLIF(@lot_id::bigint, 0), NULLIF(@more::text, '')::numeric, h.id FROM qms_holds h WHERE h.id = @whole AND h.company_id = @company_id;
-- name: AddToPart :execrows
UPDATE qms_holds h SET qty = h.qty + NULLIF(@more::text, '')::numeric WHERE h.part_of = (SELECT COALESCE(x.part_of, x.id) FROM qms_holds x WHERE x.id = @whole::bigint AND x.company_id = @company_id) AND h.product_id = @product_id::bigint AND h.company_id = @company_id AND h.status = 'ACTIVE' AND h.warehouse_id = @warehouse_id::bigint AND COALESCE(h.lot_id, 0) = @lot_id::bigint;

-- name: AddPart :exec
-- Of the hold that part is of, if it is one itself.
INSERT INTO qms_holds (company_id, reference_module, reference_id, reason, created_by, product_id, warehouse_id, lot_id, qty, part_of)
SELECT h.company_id, h.reference_module, h.reference_id, h.reason, h.created_by, h.product_id, @warehouse_id::bigint, NULLIF(@lot_id::bigint, 0), NULLIF(@more::text, '')::numeric, COALESCE(h.part_of, h.id) FROM qms_holds h WHERE h.id = @whole AND h.company_id = @company_id;

-- name: CountedOffSince :one
-- How many of the product counts and adjustments have taken off the books of a warehouse since an inspection was asked for.
SELECT GREATEST(-COALESCE(SUM(l.qty), 0), 0)::numeric(14,4)::text AS quantity FROM qms_inspections i JOIN inventory_tx t ON t.warehouse_id = i.warehouse_id AND t.created_at >= i.created_at AND t.ref_module IN ('STOCK_TAKE', 'STOCK_ADJUSTMENT')
    JOIN inventory_tx_lines l ON l.tx_id = t.id AND l.product_id = i.product_id WHERE i.id = @id AND i.company_id = @company_id;

-- name: WithdrawInspection :execrows
UPDATE qms_inspections SET status = 'CANCELLED', withdrawn_because = @reason::text, completed_at = NOW(), updated_by = @actor_id, updated_at = NOW() WHERE id = @id AND company_id = @company_id AND status IN ('PLANNED', 'IN_PROGRESS');

-- name: SupplierWaitsForInspection :one
-- Goods that came back from a supplier of a step are accepted when this inspection has passed.
SELECT EXISTS (SELECT 1 FROM mrp_subcontract_deliveries d WHERE d.qms_inspection_id = @inspection_id::bigint AND d.company_id = @company_id) AS waits;

-- name: LockStepInspections :many
-- The inspections of steps of an order that nobody has made yet.
SELECT i.id, COALESCE(i.hold_id, 0)::bigint AS hold_id FROM qms_inspections i WHERE i.company_id = @company_id AND i.reference_module = 'WORK_ORDER' AND i.reference_id = @order_id::bigint AND i.operation_id IS NOT NULL AND i.status IN ('PLANNED', 'IN_PROGRESS') ORDER BY i.id FOR UPDATE;

-- name: OrderStopped :one
-- The hold on an order that is there for more than an inspection of a step that nobody has made yet.
SELECT h.id, h.reason FROM qms_holds h WHERE h.company_id = @company_id AND h.reference_module = 'WORK_ORDER' AND h.reference_id = @order_id::bigint AND h.status = 'ACTIVE'
    AND NOT EXISTS (SELECT 1 FROM qms_inspections i WHERE i.hold_id = COALESCE(h.part_of, h.id) AND i.company_id = h.company_id AND i.status IN ('PLANNED', 'IN_PROGRESS')) ORDER BY h.id LIMIT 1;

-- name: SayWhyHeld :execrows
-- Of the hold that waited for an inspection, with its parts. Nothing changes if somebody released it.
UPDATE qms_holds SET reason = @reason WHERE COALESCE(part_of, id) = @id::bigint AND company_id = @company_id AND status = 'ACTIVE';

-- name: InspectionOfHold :one
-- The inspection that a hold is there for, and whether somebody has made it, or withdrawn it when nothing was there.
SELECT i.id, i.status, (EXISTS (SELECT 1 FROM qms_inspection_results r WHERE r.inspection_id = i.id AND r.company_id = i.company_id AND r.created_by = @user_id) OR i.status = 'CANCELLED' AND i.updated_by = @user_id)::boolean AS inspected_it, (i.quantity IS NOT NULL)::boolean AS has_goods
FROM qms_inspections i WHERE i.hold_id = (SELECT COALESCE(h.part_of, h.id) FROM qms_holds h WHERE h.id = @hold_id::bigint AND h.company_id = @company_id) AND i.company_id = @company_id;

-- name: CloseFailedInspection :exec
-- With the release of its hold somebody has decided that the goods may go.
UPDATE qms_inspections SET status = 'CLOSED', completed_at = NOW(), updated_by = @actor_id, updated_at = NOW() 
WHERE hold_id = (SELECT COALESCE(h.part_of, h.id) FROM qms_holds h WHERE h.id = @hold_id::bigint AND h.company_id = @company_id) AND company_id = @company_id AND status = 'HOLD';

-- name: OpenStepInspection :one
-- An inspection of a step that nobody has made yet, with how much its version of the plan looks at.
SELECT i.id, COALESCE(i.hold_id, 0)::bigint AS hold_id, COALESCE(v.sample_kind, 'ALL')::text AS sample_kind, COALESCE(v.sample_number::text, '')::text AS sample_number
FROM qms_inspections i LEFT JOIN qms_inspection_plan_versions v ON v.company_id = i.company_id AND v.plan_id = i.plan_id AND v.version = i.plan_version
WHERE i.company_id = @company_id AND i.operation_id = @operation_id::bigint AND i.status IN ('PLANNED', 'IN_PROGRESS') ORDER BY i.id LIMIT 1 FOR UPDATE OF i;

-- name: MeasureStepInspection :exec
UPDATE qms_inspections SET quantity = NULLIF(@quantity::text, '')::numeric, sample = NULLIF(@sample::text, '')::numeric, updated_by = @actor_id, updated_at = NOW() WHERE id = @id AND company_id = @company_id;

-- name: StepToInspect :one
-- The good pieces of a step that no inspection has let pass, nor a decision after one that failed.
SELECT TRIM_SCALE(GREATEST(o.good_quantity - COALESCE((SELECT SUM(i.quantity - COALESCE((SELECT SUM(d.quantity) FROM qms_goods_decisions d WHERE d.company_id = i.company_id AND d.inspection_id = i.id AND d.report_id IS NOT NULL), 0)) FROM qms_inspections i WHERE i.company_id = o.company_id AND i.operation_id = o.id AND i.status IN ('PASSED', 'CLOSED')), 0), 0))::text AS quantity
FROM mrp_work_order_operations o WHERE o.id = @id AND o.company_id = @company_id;

-- name: StepNotReported :one
-- A step of an order that a plan asks an inspection for, and that is not reported as finished with as many good pieces as the
-- order will have made: nobody would have been asked to inspect the others.
SELECT o.sequence, o.name, (o.status = 'COMPLETED')::boolean AS finished, TRIM_SCALE(good.pieces)::text AS good FROM mrp_work_order_operations o JOIN mrp_work_orders w ON w.id = o.work_order_id AND w.company_id = o.company_id
    JOIN qms_inspection_plans p ON p.company_id = w.company_id AND p.is_active AND p.occasion = 'PRODUCTION' AND p.product_id = w.product_id AND p.step = o.sequence
    CROSS JOIN LATERAL (SELECT SUM(x.good_quantity) AS pieces FROM mrp_work_order_operations x WHERE x.work_order_id = o.work_order_id AND COALESCE(x.routing_operation_id, -x.id) = COALESCE(o.routing_operation_id, -o.id)) good
WHERE w.id = @order_id AND w.company_id = @company_id AND (o.status <> 'COMPLETED' OR good.pieces < NULLIF(@made::text, '')::numeric) ORDER BY o.status = 'COMPLETED', o.sequence LIMIT 1;

-- name: LockStockToInspect :one
-- Whoever plans an inspection waits here for others. What they have planned is for the next statement to see.
SELECT b.product_id FROM inventory_balances b JOIN warehouses w ON w.id = b.warehouse_id JOIN branches r ON r.id = w.branch_id WHERE b.product_id = @product_id AND b.warehouse_id = @warehouse_id AND r.company_id = @company_id FOR UPDATE OF b;

-- name: StockToInspect :one
-- What there is of a product in a warehouse, or of one lot of it, without what other inspections are still about.
SELECT GREATEST(CASE WHEN @lot_id::bigint = 0 THEN b.qty - COALESCE((SELECT SUM(l.qty_on_hand) FROM inventory_lots l WHERE l.product_id = b.product_id AND l.warehouse_id = b.warehouse_id), 0)
        ELSE COALESCE((SELECT l.qty_on_hand FROM inventory_lots l WHERE l.id = @lot_id::bigint), 0) END
    - COALESCE((SELECT SUM(h.qty) FROM qms_holds h WHERE h.company_id = @company_id AND h.status = 'ACTIVE' AND h.product_id = b.product_id AND h.warehouse_id = b.warehouse_id AND COALESCE(h.lot_id, 0) = @lot_id::bigint AND h.qty IS NOT NULL), 0)
    - COALESCE((SELECT SUM(i.quantity) FROM qms_inspections i WHERE i.company_id = @company_id AND i.product_id = b.product_id AND i.warehouse_id = b.warehouse_id AND COALESCE(i.lot_id, 0) = @lot_id::bigint AND i.quantity IS NOT NULL AND i.status IN ('PLANNED', 'IN_PROGRESS') AND i.hold_id IS NULL), 0), 0)::numeric(14,4)::text AS quantity
FROM inventory_balances b JOIN warehouses w ON w.id = b.warehouse_id JOIN branches r ON r.id = w.branch_id WHERE b.product_id = @product_id AND b.warehouse_id = @warehouse_id AND r.company_id = @company_id;

-- name: LotHere :one
SELECT l.id FROM inventory_lots l JOIN warehouses w ON w.id = l.warehouse_id JOIN branches b ON b.id = w.branch_id WHERE l.product_id = @product_id AND l.warehouse_id = @warehouse_id AND l.lot_number = @lot_number AND b.company_id = @company_id;

-- name: GoodsOfInspection :one
-- What an inspection is about, by names for people.
SELECT COALESCE(g.number, o.number, '')::text AS document, COALESCE(p.sku || ' — ' || p.name, '')::text AS product, COALESCE(w.name, '')::text AS warehouse, COALESCE(l.lot_number, '')::text AS lot,
    COALESCE(s.sequence || ' · ' || s.name, '')::text AS step, COALESCE(TRIM_SCALE(i.quantity)::text, '')::text AS quantity, COALESCE(TRIM_SCALE(i.sample)::text, '')::text AS sample, COALESCE(y.code, '')::text AS unit,
    COALESCE(n.name, '')::text AS plan, COALESCE(i.plan_id, 0)::bigint AS plan_id, COALESCE(i.plan_version, 0)::int AS plan_version, COALESCE(h.held, FALSE)::boolean AS held,
    COALESCE(TRIM_SCALE(h.qty)::text, '')::text AS held_quantity, COALESCE(TRIM_SCALE(NULLIF(h.missing, 0))::text, '')::text AS missing, COALESCE(i.withdrawn_because, '')::text AS withdrawn_because, COALESCE(NULLIF(u.name, ''), u.email, '')::text AS inspector
FROM qms_inspections i LEFT JOIN products p ON p.id = i.product_id LEFT JOIN units y ON y.id = p.unit_id LEFT JOIN warehouses w ON w.id = i.warehouse_id LEFT JOIN inventory_lots l ON l.id = i.lot_id
    LEFT JOIN grns g ON i.reference_module = 'GRN' AND g.id = i.reference_id AND g.company_id = i.company_id LEFT JOIN mrp_work_orders o ON i.reference_module = 'WORK_ORDER' AND o.id = i.reference_id AND o.company_id = i.company_id
    LEFT JOIN mrp_work_order_operations s ON s.id = i.operation_id AND s.company_id = i.company_id LEFT JOIN qms_inspection_plans n ON n.id = i.plan_id AND n.company_id = i.company_id
    LEFT JOIN LATERAL (SELECT BOOL_OR(x.qty IS DISTINCT FROM 0) AS held, SUM(x.qty) FILTER (WHERE i.quantity IS NOT NULL AND i.operation_id IS NULL) AS qty, SUM(x.counted_off) FILTER (WHERE i.quantity IS NOT NULL AND i.operation_id IS NULL) AS missing FROM qms_holds x WHERE x.company_id = i.company_id AND x.status = 'ACTIVE' AND (x.id = i.hold_id OR x.part_of = i.hold_id)) h ON TRUE
    LEFT JOIN users u ON u.id = i.inspector_id
WHERE i.id = sqlc.arg(id) AND i.company_id = sqlc.arg(company_id);

-- name: InspectionsOfDocument :many
SELECT i.id, i.name, i.status, EXISTS (SELECT 1 FROM qms_holds h WHERE h.company_id = i.company_id AND h.status = 'ACTIVE' AND h.qty IS DISTINCT FROM 0 AND (h.id = i.hold_id OR h.part_of = i.hold_id)) AS held FROM qms_inspections i
WHERE i.company_id = @company_id AND i.reference_module = @reference_module::text AND i.reference_id = @reference_id::bigint ORDER BY i.id DESC LIMIT 100;
