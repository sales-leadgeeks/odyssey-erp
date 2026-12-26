-- name: InsertStockTake :one
INSERT INTO inventory_stock_takes (
    number, warehouse_id, status, note, taken_at, created_by, created_at
) VALUES (
    $1, $2, $3, $4, $5, $6, NOW()
) RETURNING id;

-- name: GetStockTake :one
SELECT st.*, w.name as warehouse_name, u.email as creator_email
FROM inventory_stock_takes st
JOIN warehouses w ON st.warehouse_id = w.id
JOIN branches b ON b.id = w.branch_id
JOIN users u ON st.created_by = u.id
WHERE st.id = @id AND b.company_id = @company_id;

-- name: ListStockTakes :many
SELECT st.*, w.name as warehouse_name
FROM inventory_stock_takes st
JOIN warehouses w ON st.warehouse_id = w.id
JOIN branches b ON b.id = w.branch_id
WHERE b.company_id = @company_id
ORDER BY st.created_at DESC;

-- name: LockDraftStockTake :one
SELECT id FROM inventory_stock_takes t WHERE t.id = @id AND t.status = 'DRAFT' AND t.warehouse_id IN (SELECT w.id FROM warehouses w JOIN branches b ON b.id = w.branch_id WHERE b.company_id = @company_id) FOR UPDATE OF t;

-- name: DeleteStockTakeLine :exec
DELETE FROM inventory_stock_take_lines WHERE stock_take_id = $1 AND product_id = $2;

-- name: InsertStockTakeLine :exec
INSERT INTO inventory_stock_take_lines (
    stock_take_id, product_id, system_qty, physical_qty, note, unit_cost
) VALUES (
    $1, $2, $3, $4, $5, $6
);

-- name: GetStockTakeLines :many
SELECT stl.*, p.name as product_name
FROM inventory_stock_take_lines stl
JOIN products p ON stl.product_id = p.id
WHERE stl.stock_take_id = $1
ORDER BY stl.id;

-- name: PostStockTakeHeader :execrows
UPDATE inventory_stock_takes t
SET status = 'POSTED', posted_by = @posted_by, posted_at = @posted_at
WHERE t.id = @id AND t.status = 'DRAFT' AND t.warehouse_id IN (SELECT w.id FROM warehouses w JOIN branches b ON b.id = w.branch_id WHERE b.company_id = @company_id);

-- name: GetStockValuation :many
SELECT b.warehouse_id, w.name as warehouse_name, b.product_id, p.name as product_name, p.sku, b.qty, b.avg_cost, (b.qty * b.avg_cost)::numeric(14,2) as total_value
FROM inventory_balances b
JOIN warehouses w ON b.warehouse_id = w.id
JOIN products p ON b.product_id = p.id
JOIN branches br ON br.id = w.branch_id
WHERE br.company_id = @company_id AND (b.warehouse_id = @warehouse_id OR @warehouse_id = 0)
ORDER BY w.name, p.name;
