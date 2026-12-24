-- =============================================================================
-- PURCHASE REQUESTS (PR)
-- =============================================================================

-- name: CreatePR :one
-- No row when the supplier belongs to another company.
INSERT INTO prs (number, supplier_id, request_by, status, note, company_id, created_at)
SELECT @number, sqlc.narg(supplier_id)::bigint, @request_by, @status, @note, sqlc.narg(company_id)::bigint, NOW()
WHERE sqlc.narg(supplier_id)::bigint IS NULL
   OR EXISTS (SELECT 1 FROM suppliers s WHERE s.id = sqlc.narg(supplier_id) AND (s.company_id = sqlc.narg(company_id) OR s.company_id IS NULL))
RETURNING id;

-- name: InsertPRLine :execrows
-- No row when the product belongs to another company.
INSERT INTO pr_lines (pr_id, product_id, qty, note)
SELECT pr.id, p.id, @qty, @note FROM prs pr JOIN products p ON p.company_id = pr.company_id OR p.company_id IS NULL
WHERE pr.id = @pr_id AND p.id = @product_id;

-- name: GetPR :one
SELECT id, number, supplier_id, request_by, status, note, company_id
FROM prs WHERE id = $1;

-- name: GetPRLines :many
SELECT id, pr_id, product_id, qty, note
FROM pr_lines WHERE pr_id = $1 ORDER BY id;

-- name: UpdatePRStatus :exec
UPDATE prs SET status = $1 WHERE id = $2;

-- =============================================================================
-- PURCHASE ORDERS (PO)
-- =============================================================================

-- name: CreatePO :one
INSERT INTO pos (number, supplier_id, status, currency, expected_date, expected_warehouse_id, note, company_id, created_at)
SELECT $1, $2, $3, $4, $5, warehouse.id, $7, $8, NOW()
FROM warehouses warehouse
JOIN branches branch ON branch.id=warehouse.branch_id AND branch.company_id=$8
JOIN suppliers supplier ON supplier.id=$2 AND (supplier.company_id=$8 OR supplier.company_id IS NULL)
WHERE warehouse.id=$6
RETURNING id;

-- name: InsertPOLine :execrows
-- No row when the product belongs to another company.
INSERT INTO po_lines (po_id, product_id, qty, price, tax_id, note)
SELECT o.id, p.id, @qty, @price, @tax_id, @note FROM pos o JOIN products p ON p.company_id = o.company_id OR p.company_id IS NULL
WHERE o.id = @po_id AND p.id = @product_id;

-- name: GetPO :one
SELECT id, number, supplier_id, status, currency, expected_date, expected_warehouse_id, note, company_id
FROM pos WHERE id = $1;

-- name: GetPOLines :many
SELECT id, po_id, product_id, qty, price, tax_id, note
FROM po_lines WHERE po_id = $1 ORDER BY id;

-- name: MovePOStatus :execrows
UPDATE pos SET status = sqlc.arg(to_status)
WHERE id = sqlc.arg(id) AND COALESCE(company_id, 0) = sqlc.arg(company_id)::bigint AND status = sqlc.arg(from_status);

-- name: SetPOApproval :exec
UPDATE pos SET approved_by = $1, approved_at = $2 WHERE id = $3;

-- =============================================================================
-- GOODS RECEIPTS (GRN)
-- =============================================================================

-- name: CreateGRN :one
INSERT INTO grns (number, po_id, supplier_id, warehouse_id, status, received_at, note, company_id, created_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, NOW())
RETURNING id;

-- name: InsertGRNLine :exec
INSERT INTO grn_lines (grn_id, product_id, qty, unit_cost)
VALUES ($1, $2, $3, $4);

-- name: GetGRN :one
SELECT id, number, po_id, supplier_id, warehouse_id, status, received_at, note, company_id
FROM grns WHERE id = $1;

-- name: GetGRNLines :many
SELECT id, grn_id, product_id, qty, unit_cost
FROM grn_lines WHERE grn_id = $1 ORDER BY id;

-- name: ProductsBookedForGRN :many
-- What a release before 000161 booked for a receipt before posting it failed:
-- it named its movements after number and product, and committed each of them.
SELECT l.product_id FROM grns g
JOIN grn_lines gl ON gl.grn_id = g.id
JOIN inventory_tx t ON t.code = 'GRN-' || g.number || '-' || gl.product_id AND t.warehouse_id = g.warehouse_id
    AND t.ref_id = ANY(@refs::uuid[]) -- a number may repeat, the reference does not
JOIN inventory_tx_lines l ON l.tx_id = t.id AND l.product_id = gl.product_id
WHERE g.id = @id AND g.company_id IS NOT DISTINCT FROM NULLIF(@company_id::bigint, 0)
GROUP BY l.product_id;

-- name: GRNCurrencies :one
-- The currency of the costs of a receipt, that of its order, and the currency
-- of the company.
SELECT UPPER(COALESCE(NULLIF(o.currency, ''), c.base_currency))::text AS currency, UPPER(c.base_currency)::text AS base_currency
FROM grns g
JOIN warehouses w ON w.id = g.warehouse_id
JOIN branches b ON b.id = w.branch_id
JOIN companies c ON c.id = COALESCE(g.company_id, b.company_id)
LEFT JOIN pos o ON o.id = g.po_id
WHERE g.id = @id AND g.company_id IS NOT DISTINCT FROM NULLIF(@company_id::bigint, 0);

-- name: PostGRNHeader :execrows
UPDATE grns SET status = 'POSTED', fx_rate = sqlc.narg('fx_rate'), fx_rate_date = sqlc.narg('fx_rate_date'), fx_rate_source = sqlc.narg('fx_rate_source')
WHERE id = @id AND status = 'DRAFT' AND company_id IS NOT DISTINCT FROM NULLIF(@company_id::bigint, 0);

-- name: POExistsByNumber :one
SELECT EXISTS(SELECT 1 FROM pos WHERE number = @number AND company_id IS NOT DISTINCT FROM NULLIF(@company_id::bigint, 0)) AS exists;

-- =============================================================================
-- GOODS RETURNS (from GRN)
-- =============================================================================

-- name: GetGRNLine :one
SELECT id, grn_id, product_id, qty, unit_cost, lot_number, expiry_date, serial_numbers
FROM grn_lines
WHERE id = $1;

-- name: CreateGoodsReturnGRN :one
INSERT INTO goods_return_grns (
    number, company_id, supplier_id, grn_id, warehouse_id,
    return_date, status, reason, notes, created_by, created_at, updated_at
) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, NOW(), NOW())
RETURNING id;

-- name: CreateGoodsReturnGRNLine :one
INSERT INTO goods_return_grn_lines (
    goods_return_grn_id, grn_line_id, product_id, quantity_returned, unit_cost,
    notes, line_order, created_at, updated_at
) VALUES ($1, $2, $3, $4, $5, $6, $7, NOW(), NOW())
RETURNING id;

-- name: UpdateGoodsReturnGRNStatus :exec
UPDATE goods_return_grns
SET status = $2, updated_at = NOW()
WHERE id = $1;

-- name: ConfirmGoodsReturnGRN :execrows
UPDATE goods_return_grns
SET status = 'CONFIRMED', confirmed_by = $2, confirmed_at = NOW(), updated_at = NOW()
WHERE id = $1 AND status = 'DRAFT';

-- name: CancelGoodsReturnGRN :execrows
UPDATE goods_return_grns
SET status = 'CANCELLED', voided_by = $2, voided_at = NOW(), updated_at = NOW()
WHERE id = $1 AND status IN ('DRAFT', 'CONFIRMED');

-- name: GetGoodsReturnGRN :one
SELECT
    r.id, r.number, r.company_id, r.supplier_id, r.grn_id, r.warehouse_id,
    r.return_date, r.status, r.reason, r.notes,
    r.created_by, r.confirmed_by, r.confirmed_at, r.voided_by, r.voided_at,
    r.created_at, r.updated_at
FROM goods_return_grns r
WHERE r.id = $1;

-- name: ListGoodsReturnGRNLines :many
SELECT id, goods_return_grn_id, grn_line_id, product_id,
       quantity_returned, unit_cost, notes, line_order, created_at, updated_at
FROM goods_return_grn_lines
WHERE goods_return_grn_id = $1
ORDER BY line_order;

-- name: ListGoodsReturnGRNs :many
SELECT
    r.id, r.number, r.company_id, r.supplier_id, r.grn_id, r.warehouse_id,
    r.return_date, r.status, r.reason, r.notes,
    r.created_by, r.confirmed_by, r.confirmed_at, r.voided_by, r.voided_at,
    r.created_at, r.updated_at
FROM goods_return_grns r
ORDER BY r.created_at DESC;

