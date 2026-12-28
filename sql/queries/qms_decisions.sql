-- Decisions about goods that failed an inspection.

-- name: OrderOfInspection :one
-- The production order that the pieces of an inspection are on, for update: whatever changes one takes it first.
SELECT o.id FROM qms_inspections i JOIN mrp_work_orders o ON o.id = i.reference_id AND o.company_id = i.company_id
WHERE i.id = @id AND i.company_id = @company_id AND i.operation_id IS NOT NULL AND i.reference_module = 'WORK_ORDER' FOR UPDATE OF o;

-- name: GoodsToDecide :many
-- What of a failed inspection waits for a decision in warehouses: each part of its hold, or, after the inspection of a step,
-- the finished goods that the hold on their order keeps. whole says that the hold does not count them. missing is what a
-- count did not find; the hold itself remembers it. came_lot is the lot that was inspected.
SELECT h.id AS hold_id, h.product_id::bigint AS product_id, h.warehouse_id::bigint AS warehouse_id, w.name AS warehouse, COALESCE(l.lot_number, '')::text AS lot, TRIM_SCALE(h.qty)::text AS quantity, TRIM_SCALE(h.counted_off)::text AS missing,
    FALSE AS whole, COALESCE((SELECT x.lot_number FROM inventory_lots x WHERE x.id = i.lot_id), '')::text AS came_lot
FROM qms_inspections i JOIN qms_holds h ON h.company_id = i.company_id AND (h.id = i.hold_id OR h.part_of = i.hold_id) AND h.status = 'ACTIVE' AND h.qty IS NOT NULL JOIN warehouses w ON w.id = h.warehouse_id LEFT JOIN inventory_lots l ON l.id = h.lot_id
WHERE i.id = @id AND i.company_id = @company_id AND i.status = 'HOLD' AND i.quantity IS NOT NULL AND i.operation_id IS NULL
UNION ALL
SELECT h.id, b.product_id, b.warehouse_id, w.name, g.lot, TRIM_SCALE(GREATEST(LEAST(CASE WHEN g.lot = '' THEN b.qty - COALESCE((SELECT SUM(x.qty_on_hand) FROM inventory_lots x WHERE x.product_id = b.product_id AND x.warehouse_id = b.warehouse_id), 0) ELSE COALESCE(l.qty_on_hand, 0) END, g.qty)
        - CASE WHEN h.qty IS NULL THEN COALESCE((SELECT SUM(d.quantity) FROM qms_goods_decisions d WHERE d.company_id = i.company_id AND d.inspection_id = i.id AND d.decision = 'USE_AS_IS' AND d.hold_id = h.id AND d.warehouse_id = b.warehouse_id AND d.lot_number = g.lot), 0) ELSE 0 END, 0))::text, '0', h.qty IS NULL, ''
FROM qms_inspections i JOIN inventory_balances b ON b.product_id = i.product_id AND b.qty > 0 JOIN warehouses w ON w.id = b.warehouse_id JOIN branches r ON r.id = w.branch_id AND r.company_id = i.company_id
    CROSS JOIN LATERAL held_goods(b.warehouse_id, b.product_id) g JOIN qms_holds h ON h.id = g.hold_id AND h.company_id = i.company_id AND i.hold_id IN (h.id, h.part_of) LEFT JOIN inventory_lots l ON l.product_id = b.product_id AND l.warehouse_id = b.warehouse_id AND l.lot_number = g.lot AND g.lot <> ''
WHERE i.id = @id AND i.company_id = @company_id AND i.status = 'HOLD' AND i.quantity IS NOT NULL AND i.operation_id IS NOT NULL
ORDER BY 1, 3, 5;

-- name: PiecesToDecide :one
-- How many pieces of an inspected step nobody has decided about, and how many of them are still at the step: its good ones
-- that were not received, as long as somebody works on the order.
SELECT TRIM_SCALE(i.quantity - d.all_of_them)::text AS quantity, TRIM_SCALE(CASE WHEN o.status IN ('RELEASED', 'IN_PROGRESS') THEN GREATEST(s.good_quantity - o.completed_qty - d.used, 0) ELSE 0 END)::text AS at_step
FROM qms_inspections i JOIN mrp_work_order_operations s ON s.id = i.operation_id AND s.company_id = i.company_id JOIN mrp_work_orders o ON o.id = s.work_order_id AND o.company_id = i.company_id
    CROSS JOIN LATERAL (SELECT COALESCE(SUM(x.quantity), 0) AS all_of_them, COALESCE(SUM(x.quantity) FILTER (WHERE x.decision = 'USE_AS_IS' AND x.hold_id IS NULL), 0) AS used FROM qms_goods_decisions x WHERE x.company_id = i.company_id AND x.inspection_id = i.id) d
WHERE i.id = @id AND i.company_id = @company_id AND i.status = 'HOLD' AND i.quantity IS NOT NULL;

-- name: WhoeverInspected :one
-- Whether somebody has inspected goods, or withdrawn their inspection.
SELECT (EXISTS (SELECT 1 FROM qms_inspection_results r WHERE r.inspection_id = i.id AND r.company_id = i.company_id AND r.created_by = @user_id::bigint) OR i.status = 'CANCELLED' AND i.updated_by = @user_id::bigint)::boolean AS inspected_it
FROM qms_inspections i WHERE i.id = @id AND i.company_id = @company_id;

-- name: LockHoldOfInspection :exec
SELECT h.id FROM qms_holds h WHERE h.company_id = @company_id AND (h.id = @hold_id::bigint OR h.part_of = @hold_id::bigint) ORDER BY h.id FOR UPDATE;

-- name: NextGoodsDecision :one
SELECT nextval('qms_goods_decisions_id_seq')::bigint AS id;

-- name: HoldLess :execrows
-- So many of what a hold keeps may go. The rest stays.
UPDATE qms_holds SET qty = qty - NULLIF(@quantity::text, '')::numeric WHERE id = @id AND company_id = @company_id AND status = 'ACTIVE' AND qty >= NULLIF(@quantity::text, '')::numeric;

-- name: ExpectNoMore :exec
UPDATE qms_holds SET counted_off = 0 WHERE company_id = @company_id AND (id = @hold_id::bigint OR part_of = @hold_id::bigint) AND status = 'ACTIVE';

-- name: AddGoodsDecision :exec
INSERT INTO qms_goods_decisions (id, company_id, inspection_id, hold_id, decision, quantity, warehouse_id, lot_number, reason, decided_by, goods_return_id, report_id)
VALUES (@id, @company_id, @inspection_id, NULLIF(@hold_id::bigint, 0), @decision, NULLIF(@quantity::text, '')::numeric, NULLIF(@warehouse_id::bigint, 0), @lot_number, @reason, @decided_by, NULLIF(@goods_return_id::bigint, 0), NULLIF(@report_id::bigint, 0));

-- name: CloseDecidedInspection :execrows
UPDATE qms_inspections SET status = 'CLOSED', completed_at = NOW(), updated_by = @actor_id, updated_at = NOW() WHERE id = @id AND company_id = @company_id AND status = 'HOLD';

-- name: GoodsDecisions :many
SELECT d.id, d.decision, TRIM_SCALE(d.quantity)::text AS quantity, COALESCE(w.name, '')::text AS warehouse, d.lot_number, d.reason, d.decided_at, COALESCE(NULLIF(u.name, ''), u.email)::text AS decided_by, COALESCE(d.goods_return_id, 0)::bigint AS goods_return_id, COALESCE(r.number, '')::text AS goods_return
FROM qms_goods_decisions d JOIN users u ON u.id = d.decided_by LEFT JOIN warehouses w ON w.id = d.warehouse_id LEFT JOIN goods_return_grns r ON r.id = d.goods_return_id AND r.company_id = d.company_id
WHERE d.company_id = @company_id AND d.inspection_id = @inspection_id ORDER BY d.id;

-- name: ReceiptsOfGoods :many
-- The receipts by which goods of an inspection can go back from a warehouse: that which it is about, or the latest that
-- brought such goods there.
SELECT g.id, g.number, g.received_at, s.name AS supplier, TRIM_SCALE(SUM(l.qty - COALESCE(back.qty, 0)))::text AS quantity
FROM qms_inspections i JOIN grns g ON g.company_id = i.company_id AND g.status = 'POSTED' AND g.warehouse_id = @warehouse_id::bigint AND (i.reference_module IS DISTINCT FROM 'GRN' OR g.id = i.reference_id)
    JOIN grn_lines l ON l.grn_id = g.id AND l.product_id = i.product_id AND COALESCE(l.lot_number, '') = @lot::text
    JOIN suppliers s ON s.id = g.supplier_id
    LEFT JOIN LATERAL (SELECT SUM(x.quantity_returned) AS qty FROM goods_return_grn_lines x JOIN goods_return_grns h ON h.id = x.goods_return_grn_id WHERE x.grn_line_id = l.id AND h.status <> 'CANCELLED') back ON TRUE
WHERE i.id = @id AND i.company_id = @company_id AND i.operation_id IS NULL AND i.reference_module IS DISTINCT FROM 'WORK_ORDER'
GROUP BY g.id, g.number, g.received_at, s.name HAVING SUM(l.qty - COALESCE(back.qty, 0)) > 0 ORDER BY g.received_at DESC, g.id DESC LIMIT 50;

-- name: PiecesOfGoods :many
-- The serial numbers of a product in a warehouse, of one lot or without one.
SELECT s.id, s.serial_number FROM inventory_serials s JOIN warehouses w ON w.id = s.warehouse_id JOIN branches b ON b.id = w.branch_id LEFT JOIN inventory_lots l ON l.id = s.lot_id
WHERE b.company_id = @company_id AND s.product_id = @product_id AND s.warehouse_id = @warehouse_id::bigint AND s.status IN ('IN_STOCK', 'RESERVED') AND COALESCE(l.lot_number, '') = @lot::text ORDER BY s.serial_number LIMIT 500;
