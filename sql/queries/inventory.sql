-- name: GetStockCard :many
-- The latest movements, the last one at the end.
SELECT tx_code, tx_type, posted_at, qty_in, qty_out, balance_qty, unit_cost, balance_cost, note
FROM (
    SELECT * FROM inventory_cards
    WHERE warehouse_id = $1
      AND product_id = $2
      AND posted_at >= COALESCE(sqlc.narg('from_date')::timestamptz, '-infinity')
      AND posted_at <= COALESCE(sqlc.narg('to_date')::timestamptz, 'infinity')
    ORDER BY posted_at DESC, id DESC
    LIMIT $3
) latest
ORDER BY posted_at ASC, id ASC;

-- name: InsertTransaction :one
INSERT INTO inventory_tx (
    code, tx_type, warehouse_id, ref_module, ref_id, note, posted_at, created_by, returns_tx_id, created_at, company_id
) VALUES (
    $1, $2, $3, $4, $5, $6, $7, $8, $9, NOW(),
    (SELECT b.company_id FROM warehouses w JOIN branches b ON b.id = w.branch_id WHERE w.id = $3)
) RETURNING id;

-- name: EnsureBalance :exec
-- A row to lock, so that two first movements of a product wait for each other.
INSERT INTO inventory_balances (warehouse_id, product_id, qty, avg_cost, updated_at)
VALUES ($1, $2, 0, 0, NOW())
ON CONFLICT (warehouse_id, product_id) DO NOTHING;

-- name: AverageCostElsewhere :one
-- The average cost of a product in the other warehouses of the company, null
-- when none of them has it.
SELECT (SUM(b.qty * b.avg_cost) / NULLIF(SUM(b.qty), 0))::numeric(14,4) AS avg_cost
FROM inventory_balances b
JOIN warehouses w ON w.id = b.warehouse_id
JOIN branches br ON br.id = w.branch_id
WHERE b.product_id = @product_id AND b.qty > 0 AND b.warehouse_id <> @warehouse_id
  AND br.company_id = (SELECT own.company_id FROM warehouses hw JOIN branches own ON own.id = hw.branch_id WHERE hw.id = @warehouse_id);

-- name: MovementCost :one
-- The unit cost at which a movement of the company of a warehouse booked a product.
SELECT l.unit_cost FROM inventory_tx t JOIN inventory_tx_lines l ON l.tx_id = t.id
WHERE t.code = @code AND l.product_id = @product_id AND t.company_id = (SELECT b.company_id FROM warehouses w JOIN branches b ON b.id = w.branch_id WHERE w.id = @warehouse_id) LIMIT 1;

-- name: GetBalanceForUpdate :one
SELECT warehouse_id, product_id, qty, avg_cost, updated_at 
FROM inventory_balances 
WHERE warehouse_id = $1 AND product_id = $2 
FOR UPDATE;

-- name: GetStockBalance :one
SELECT warehouse_id, product_id, qty, avg_cost, updated_at 
FROM inventory_balances 
WHERE warehouse_id = $1 AND product_id = $2;

-- name: UpsertBalance :exec
INSERT INTO inventory_balances (
    warehouse_id, product_id, qty, avg_cost, updated_at
) VALUES (
    $1, $2, $3, $4, NOW()
)
ON CONFLICT (warehouse_id, product_id) 
DO UPDATE SET 
    qty = EXCLUDED.qty, 
    avg_cost = EXCLUDED.avg_cost, 
    updated_at = NOW();

-- name: InsertCardEntry :exec
INSERT INTO inventory_cards (
    warehouse_id, product_id, tx_id, tx_code, tx_type, 
    qty_in, qty_out, balance_qty, unit_cost, balance_cost, 
    posted_at, note
) VALUES (
    $1, $2, $3, $4, $5, 
    $6, $7, $8, $9, $10, 
    $11, $12
);
