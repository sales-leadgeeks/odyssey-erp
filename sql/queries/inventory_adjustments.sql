-- name: InsertAdjustment :one
INSERT INTO inventory_adjustments (
    number, warehouse_id, status, note, adjustment_at, created_by, created_at
) VALUES (
    $1, $2, $3, $4, $5, $6, NOW()
) RETURNING id;

-- name: GetAdjustment :one
SELECT adj.*, w.name as warehouse_name, u.email as creator_email
FROM inventory_adjustments adj
JOIN warehouses w ON adj.warehouse_id = w.id
JOIN branches b ON b.id = w.branch_id
JOIN users u ON adj.created_by = u.id
WHERE adj.id = @id AND b.company_id = @company_id;

-- name: ListAdjustments :many
SELECT adj.*, w.name as warehouse_name
FROM inventory_adjustments adj
JOIN warehouses w ON adj.warehouse_id = w.id
JOIN branches b ON b.id = w.branch_id
WHERE b.company_id = @company_id
ORDER BY adj.created_at DESC;

-- name: InsertAdjustmentLine :execrows
-- Waits for a posting under way, and adds nothing once it has gone through.
INSERT INTO inventory_adjustment_lines (adjustment_id, product_id, qty, note, unit_cost, lot_number, expiry_date)
SELECT a.id, @product_id, @qty, @note, sqlc.narg(unit_cost), @lot_number, sqlc.narg(expiry_date)
FROM inventory_adjustments a WHERE a.id = @adjustment_id AND a.status = 'DRAFT' AND a.warehouse_id IN (SELECT w.id FROM warehouses w JOIN branches b ON b.id = w.branch_id WHERE b.company_id = @company_id)
FOR SHARE OF a;

-- name: GetAdjustmentLines :many
SELECT adjl.*, p.name as product_name
FROM inventory_adjustment_lines adjl
JOIN products p ON adjl.product_id = p.id
WHERE adjl.adjustment_id = $1
ORDER BY adjl.id;

-- name: PostAdjustmentHeader :execrows
UPDATE inventory_adjustments a
SET status = 'POSTED', posted_by = @posted_by, posted_at = @posted_at
WHERE a.id = @id AND a.status = 'DRAFT' AND a.warehouse_id IN (SELECT w.id FROM warehouses w JOIN branches b ON b.id = w.branch_id WHERE b.company_id = @company_id);
