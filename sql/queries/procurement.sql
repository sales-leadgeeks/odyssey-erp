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

-- name: InsertPRLine :one
-- No row when the product belongs to another company.
INSERT INTO pr_lines (pr_id, product_id, qty, note)
SELECT pr.id, p.id, @qty, @note FROM prs pr JOIN products p ON p.company_id = pr.company_id OR p.company_id IS NULL
WHERE pr.id = @pr_id AND pr.company_id IS NOT DISTINCT FROM NULLIF(@company_id::bigint, 0) AND p.id = @product_id RETURNING pr_lines.id;

-- name: GetPR :one
-- Of a company, or one of an earlier release that has none.
SELECT id, number, supplier_id, request_by, status, note, company_id
FROM prs WHERE id = @id AND company_id IS NOT DISTINCT FROM sqlc.narg(company_id)::bigint;

-- name: GetPRLines :many
SELECT id, pr_id, product_id, qty, note
FROM pr_lines WHERE pr_id = $1 ORDER BY id;

-- name: MovePRStatus :execrows
UPDATE prs SET status = @to_status WHERE id = @id AND COALESCE(company_id, 0) = @company_id::bigint AND status = @from_status;

-- name: ListPurchaseRequests :many
SELECT r.id, r.number, r.status, r.note, r.created_at, COALESCE(s.name, '')::text AS supplier,
       COALESCE(NULLIF(u.name, ''), u.email)::text AS requester, l.lines, l.products
FROM prs r JOIN users u ON u.id = r.request_by LEFT JOIN suppliers s ON s.id = r.supplier_id
CROSS JOIN LATERAL (
    SELECT COUNT(*) AS lines, COALESCE(STRING_AGG(p.sku || ' × ' || TRIM_SCALE(COALESCE(x.written_qty, x.qty)) || COALESCE(' ' || x.written_unit, ''), ', ' ORDER BY x.id) FILTER (WHERE x.nr <= 3), '')::text AS products
    FROM (SELECT y.id, y.product_id, y.qty, y.written_qty, y.written_unit, ROW_NUMBER() OVER (ORDER BY y.id) AS nr FROM pr_lines y WHERE y.pr_id = r.id) x JOIN products p ON p.id = x.product_id
) l
WHERE r.company_id = @company_id::bigint AND (@status::text = '' OR r.status = @status)
ORDER BY r.created_at DESC, r.id DESC LIMIT @row_limit OFFSET @row_offset;

-- =============================================================================
-- PURCHASE ORDERS (PO)
-- =============================================================================

-- name: CreatePO :one
INSERT INTO pos (number, supplier_id, status, currency, expected_date, expected_warehouse_id, note, company_id, is_service, written_by, created_at)
SELECT $1, $2, $3, $4, $5, warehouse.id, $7, $8, $9, ARRAY_REMOVE(ARRAY[sqlc.arg(actor_id)::bigint], 0), NOW()
FROM warehouses warehouse
JOIN branches branch ON branch.id=warehouse.branch_id AND branch.company_id=$8
JOIN suppliers supplier ON supplier.id=$2 AND (supplier.company_id=$8 OR supplier.company_id IS NULL)
WHERE warehouse.id=$6
RETURNING id;

-- name: InsertPOLine :one
-- No row when the product belongs to another company.
INSERT INTO po_lines (po_id, product_id, qty, price, tax_id, note)
SELECT o.id, p.id, @qty, @price, @tax_id, @note FROM pos o JOIN products p ON p.company_id = o.company_id OR p.company_id IS NULL
WHERE o.id = @po_id AND o.company_id = @company_id::bigint AND p.id = @product_id RETURNING po_lines.id;

-- name: UpdateDraftPO :execrows
-- No row when it is no draft any more, or the supplier or warehouse belongs to another company.
UPDATE pos o SET supplier_id = s.id, currency = @currency, expected_date = @expected_date, expected_warehouse_id = w.id, note = @note, is_service = @is_service,
    written_by = CASE WHEN @actor_id::bigint = 0 OR @actor_id::bigint = ANY(o.written_by) THEN o.written_by ELSE o.written_by || @actor_id::bigint END
FROM suppliers s, warehouses w JOIN branches b ON b.id = w.branch_id
WHERE o.id = @id AND o.company_id = @company_id::bigint AND o.status = 'DRAFT'
  AND s.id = @supplier_id AND (s.company_id = o.company_id OR s.company_id IS NULL) AND w.id = @warehouse_id AND b.company_id = o.company_id;

-- name: UpdatePOLine :exec
-- What somebody accepted as different from a contract was accepted at the price of that time, for the unit of the line.
WITH asked AS (
    UPDATE po_contract_variances v SET approval_status = 'PENDING', approved_by = NULL, approved_at = NULL, updated_at = NOW()
    FROM po_lines was WHERE was.id = @id AND v.po_line_id = was.id AND v.company_id = @company_id::bigint AND v.approval_status = 'APPROVED' AND (COALESCE(was.written_price, was.price) <> @each OR COALESCE(was.written_unit_id, 0) <> @unit_id::bigint OR @currency_changed::boolean)
)
-- The caller writes the further unit of the line, if it has one, after this.
UPDATE po_lines l SET qty = @qty, price = @price, tax_id = @tax_id, note = @note, written_unit_id = NULL, written_unit = NULL, written_num = NULL, written_den = NULL, written_qty = NULL, written_price = NULL WHERE l.id = @id;

-- name: DeletePOLines :exec
DELETE FROM po_lines WHERE po_id = $1 AND id = ANY(@lines::bigint[]);

-- name: CancelGRN :execrows
UPDATE grns SET status = 'CANCELLED' WHERE id = @id AND status = 'DRAFT' AND company_id IS NOT DISTINCT FROM sqlc.narg(company_id)::bigint;

-- name: KnownSerials :many
-- Those that cannot be received: they are in stock, or another company had them.
SELECT s.serial_number FROM (SELECT UNNEST(@products::bigint[]) AS product_id, UNNEST(@serials::text[]) AS serial_number) n
JOIN inventory_serials s ON s.product_id = n.product_id AND s.serial_number = n.serial_number
LEFT JOIN warehouses w ON w.id = s.warehouse_id LEFT JOIN branches b ON b.id = w.branch_id
WHERE s.status NOT IN ('SOLD', 'VOID') OR b.company_id IS DISTINCT FROM @company_id::bigint;

-- name: CompanyCurrency :one
SELECT UPPER(base_currency)::text AS currency FROM companies WHERE id = $1;

-- name: OrderHeader :one
SELECT o.id, o.number, o.status, o.currency, o.expected_date, o.note, o.created_at, o.is_service, o.supplier_id, s.name AS supplier,
       COALESCE(o.expected_warehouse_id, 0)::bigint AS warehouse_id, COALESCE(w.name, '')::text AS warehouse, COALESCE(NULLIF(u.name, ''), u.email, '')::text AS approved_by, o.approved_at
FROM pos o JOIN suppliers s ON s.id = o.supplier_id LEFT JOIN warehouses w ON w.id = o.expected_warehouse_id LEFT JOIN users u ON u.id = o.approved_by
WHERE o.id = @id AND o.company_id = @company_id::bigint;

-- name: OrderLines :many
SELECT l.id, l.product_id, p.sku, p.name, COALESCE(l.written_unit, u.code)::text AS unit, COALESCE(l.written_qty, l.qty)::text AS qty, COALESCE(l.written_price, l.price)::text AS price, COALESCE(l.tax_id, 0)::bigint AS tax_id, l.note,
       COALESCE(l.tax_rate, 0)::text AS tax_rate, ROUND(x.value, 2)::text AS net, ROUND(ROUND(x.value, 2) * COALESCE(l.tax_rate, 0) / 100, 2)::text AS tax, u.code AS base_unit, l.qty::text AS base_qty, COALESCE(l.written_unit_id, 0)::bigint AS unit_id,
       COALESCE(f.received_qty, 0)::text AS received, COALESCE(f.billed_qty, 0)::text AS billed
FROM po_lines l JOIN products p ON p.id = l.product_id JOIN units u ON u.id = p.unit_id LEFT JOIN po_matching_facts f ON f.po_id = $1 AND f.po_line_id = l.id
CROSS JOIN LATERAL (SELECT COALESCE(l.written_qty * l.written_price, l.qty * l.price) AS value) x
WHERE l.po_id = $1 ORDER BY l.id;

-- name: OrderIsStillToCome :many
-- The products of an order that have not come, drafts of receipts included, at their price. What
-- went back to the supplier can come again.
SELECT x.product_id, p.sku, p.name, p.track_batch, p.track_serial, (x.qty - COALESCE(r.qty, 0))::text AS qty, ROUND(x.value / x.qty, 4)::text AS price, x.unit_id, x.num, x.den, x.unit, ROUND(x.value / x.qty * x.num / x.den, 4)::text AS unit_price
FROM (SELECT l.product_id, SUM(l.qty) AS qty, SUM(COALESCE(ROUND(l.written_qty * l.written_price, 2), l.qty * l.price)) AS value, MIN(l.id) AS first,
        CASE WHEN COUNT(DISTINCT COALESCE(l.written_unit_id, 0)) = 1 THEN COALESCE(MAX(l.written_unit_id), 0) ELSE 0 END::bigint AS unit_id, COALESCE(MAX(l.written_num), 1)::bigint AS num, COALESCE(MAX(l.written_den), 1)::bigint AS den, COALESCE(MAX(l.written_unit), '')::text AS unit FROM pos o JOIN po_lines l ON l.po_id = o.id WHERE o.id = @po_id AND o.company_id = @company_id::bigint GROUP BY l.product_id) x
JOIN products p ON p.id = x.product_id
LEFT JOIN (SELECT gl.product_id, SUM(gl.qty - COALESCE((SELECT SUM(x.quantity_returned) FROM goods_return_grn_lines x JOIN goods_return_grns h ON h.id = x.goods_return_grn_id WHERE x.grn_line_id = gl.id AND h.status = 'CONFIRMED'), 0)) AS qty FROM pos o JOIN grns g ON g.po_id = o.id JOIN grn_lines gl ON gl.grn_id = g.id WHERE o.id = @po_id AND o.company_id = @company_id::bigint AND g.status IN ('DRAFT', 'POSTED') GROUP BY gl.product_id) r ON r.product_id = x.product_id
WHERE x.qty > COALESCE(r.qty, 0) ORDER BY x.first;

-- name: OpenOrders :many
-- Orders that goods can still arrive for.
SELECT o.id, o.number, s.name AS supplier FROM pos o JOIN suppliers s ON s.id = o.supplier_id
WHERE o.company_id = @company_id::bigint AND o.status = 'APPROVED' ORDER BY o.created_at DESC, o.id DESC LIMIT 500;

-- name: LockCompanyForReorder :exec
SELECT 1 FROM companies WHERE id = $1 FOR NO KEY UPDATE;

-- name: ProductsToReorder :many
-- What warehouses of a company miss, less what is on its way from another one, and what is requested
-- or ordered and has not come. Drafts of orders without any price do not count: those of earlier
-- releases never become an order.
SELECT p.preferred_supplier_id::bigint AS supplier_id, p.id AS product_id, p.sku, (n.qty - COALESCE(q.qty, 0) - COALESCE(o.qty, 0))::float8 AS qty
FROM products p
JOIN suppliers s ON s.id = p.preferred_supplier_id AND (s.company_id = @company_id::bigint OR s.company_id IS NULL)
JOIN (SELECT b.product_id, SUM(GREATEST(x.reorder_target, x.min_stock) - b.qty - COALESCE(v.qty, 0)) AS qty
      FROM inventory_balances b JOIN products x ON x.id = b.product_id JOIN warehouses w ON w.id = b.warehouse_id JOIN branches br ON br.id = w.branch_id
      LEFT JOIN (SELECT to_warehouse_id, product_id, SUM(qty) AS qty FROM v_goods_in_transit WHERE company_id = @company_id::bigint GROUP BY to_warehouse_id, product_id) v ON v.to_warehouse_id = b.warehouse_id AND v.product_id = b.product_id
      WHERE br.company_id = @company_id::bigint AND b.qty + COALESCE(v.qty, 0) < x.min_stock GROUP BY b.product_id) n ON n.product_id = p.id
LEFT JOIN (SELECT l.product_id, SUM(l.qty) AS qty FROM prs r JOIN pr_lines l ON l.pr_id = r.id WHERE r.company_id = @company_id AND r.status IN ('DRAFT', 'SUBMITTED') GROUP BY l.product_id) q ON q.product_id = p.id
LEFT JOIN (SELECT y.product_id, SUM(GREATEST(y.qty - COALESCE((SELECT SUM(gl.qty) FROM grns g JOIN grn_lines gl ON gl.grn_id = g.id WHERE g.po_id = y.po_id AND g.status = 'POSTED' AND gl.product_id = y.product_id), 0), 0)) AS qty
           FROM (SELECT l.po_id, l.product_id, SUM(l.qty) AS qty FROM pos z JOIN po_lines l ON l.po_id = z.id WHERE z.company_id = @company_id AND NOT z.is_service AND (z.status IN ('APPROVAL', 'APPROVED') OR z.status = 'DRAFT' AND EXISTS (SELECT 1 FROM po_lines v WHERE v.po_id = z.id AND v.price > 0)) GROUP BY l.po_id, l.product_id) y
           GROUP BY y.product_id) o ON o.product_id = p.id
WHERE p.is_active AND p.deleted_at IS NULL AND n.qty > COALESCE(q.qty, 0) + COALESCE(o.qty, 0)
ORDER BY supplier_id, p.sku;

-- name: CompanyOfOrder :one
-- Nothing but the company, for an approval that was asked for without one. An order of an
-- earlier release may have none, which is no row.
SELECT c.id FROM companies c JOIN pos p ON p.company_id = c.id WHERE p.id = @id;

-- name: GetPO :one
-- As GetPR.
SELECT id, number, supplier_id, status, currency, expected_date, expected_warehouse_id, note, company_id, is_service
FROM pos WHERE id = @id AND company_id IS NOT DISTINCT FROM sqlc.narg(company_id)::bigint;

-- name: GetPOLines :many
SELECT id, po_id, product_id, qty, price, tax_id, note
FROM po_lines WHERE po_id = $1 ORDER BY id;

-- name: MovePOStatus :execrows
UPDATE pos SET status = sqlc.arg(to_status)
WHERE id = sqlc.arg(id) AND COALESCE(company_id, 0) = sqlc.arg(company_id)::bigint AND status = sqlc.arg(from_status);

-- name: SetPOApproval :execrows
UPDATE pos SET approved_by = $1, approved_at = $2 WHERE id = $3 AND company_id IS NOT DISTINCT FROM sqlc.narg(company_id)::bigint;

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
-- As GetPR.
SELECT id, number, po_id, supplier_id, warehouse_id, status, received_at, note, company_id
FROM grns WHERE id = @id AND company_id IS NOT DISTINCT FROM sqlc.narg(company_id)::bigint;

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
WHERE g.id = @id AND g.company_id IS NOT DISTINCT FROM sqlc.narg(company_id)::bigint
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
WHERE g.id = @id AND g.company_id IS NOT DISTINCT FROM sqlc.narg(company_id)::bigint;

-- name: PostGRNHeader :execrows
UPDATE grns SET status = 'POSTED', fx_rate = sqlc.narg('fx_rate'), fx_rate_date = sqlc.narg('fx_rate_date'), fx_rate_source = sqlc.narg('fx_rate_source')
WHERE id = @id AND status = 'DRAFT' AND company_id IS NOT DISTINCT FROM sqlc.narg(company_id)::bigint;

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

-- name: ConfirmGoodsReturnGRN :execrows
UPDATE goods_return_grns
SET status = 'CONFIRMED', confirmed_by = $2, confirmed_at = NOW(), updated_at = NOW()
WHERE id = $1 AND company_id = $3 AND status = 'DRAFT';

-- name: CancelGoodsReturnGRN :execrows
UPDATE goods_return_grns
SET status = 'CANCELLED', voided_by = $2, voided_at = NOW(), updated_at = NOW()
WHERE id = $1 AND company_id = $3 AND status = 'DRAFT';

-- name: GetGoodsReturnGRN :one
SELECT
    r.id, r.number, r.company_id, r.supplier_id, r.grn_id, r.warehouse_id,
    r.return_date, r.status, r.reason, r.notes,
    r.created_by, r.confirmed_by, r.confirmed_at, r.voided_by, r.voided_at,
    r.created_at, r.updated_at
FROM goods_return_grns r
WHERE r.company_id = $1 AND r.id = $2;

-- name: ListGoodsReturnGRNLines :many
SELECT l.id, l.goods_return_grn_id, l.grn_line_id, l.product_id,
       l.quantity_returned, l.unit_cost, l.notes, l.line_order, l.created_at, l.updated_at, COALESCE(g.lot_number, '')::text AS lot_number,
       (g.unit_cost * COALESCE(r.fx_rate, 1))::numeric(18,4) AS receipt_cost, COALESCE(l.value::text, '')::text AS value
FROM goods_return_grn_lines l LEFT JOIN grn_lines g ON g.id = l.grn_line_id LEFT JOIN grns r ON r.id = g.grn_id
WHERE l.goods_return_grn_id = $1
ORDER BY l.line_order;

-- name: ReceivedParts :many
-- What an order has received besides one receipt, drafts included, less what went back. Without a value where the cost was
-- typed or the receipt has none: the caller knows what such a part costs in the order.
SELECT l.product_id, (l.qty - COALESCE(b.qty, 0))::text AS qty, COALESCE((CASE WHEN NOT l.value_typed THEN l.value - COALESCE(b.value, 0) END)::text, '')::text AS value
FROM grns g JOIN grn_lines l ON l.grn_id = g.id
LEFT JOIN LATERAL (SELECT SUM(x.quantity_returned) AS qty, SUM(x.value) AS value FROM goods_return_grn_lines x JOIN goods_return_grns h ON h.id = x.goods_return_grn_id WHERE x.grn_line_id = l.id AND h.status = 'CONFIRMED') b ON TRUE
WHERE g.po_id = @po_id::bigint AND g.company_id IS NOT DISTINCT FROM sqlc.narg(company_id)::bigint AND g.id <> @besides AND g.status IN ('DRAFT', 'POSTED') ORDER BY l.id;

-- name: ValueReturnedPart :exec
-- The part of a line of a receipt that goes back has its part of the value: that of all that went back up to it, rounded to
-- cents, less what the others have.
UPDATE goods_return_grn_lines x SET value = GREATEST(ROUND(l.value * (o.qty + x.quantity_returned) / l.qty, 2) - o.value, 0)
FROM grn_lines l CROSS JOIN LATERAL (SELECT COALESCE(SUM(y.quantity_returned), 0) AS qty, COALESCE(SUM(y.value), 0) AS value FROM goods_return_grn_lines y JOIN goods_return_grns h ON h.id = y.goods_return_grn_id WHERE y.grn_line_id = l.id AND y.id <> $1 AND h.status <> 'CANCELLED') o
WHERE x.id = $1 AND l.id = x.grn_line_id AND l.value IS NOT NULL;

-- name: LockReturnedReceiptLines :exec
SELECT 1 FROM grn_lines WHERE id IN (SELECT grn_line_id FROM goods_return_grn_lines WHERE goods_return_grn_id = $1) ORDER BY id FOR UPDATE;

-- name: ReturnValues :many
-- Each return has what all confirmed returns of the line come to, less what they came to without it.
SELECT x.id, (ROUND((o.value + x.value) * COALESCE(g.fx_rate, 1), 2) - ROUND(o.value * COALESCE(g.fx_rate, 1), 2))::text AS value
FROM goods_return_grn_lines x JOIN grn_lines l ON l.id = x.grn_line_id JOIN grns g ON g.id = l.grn_id
CROSS JOIN LATERAL (SELECT COALESCE(SUM(y.value), 0) AS value FROM goods_return_grn_lines y JOIN goods_return_grns h ON h.id = y.goods_return_grn_id
    WHERE y.grn_line_id = x.grn_line_id AND (h.status = 'CONFIRMED' AND h.id <> x.goods_return_grn_id OR h.id = x.goods_return_grn_id AND y.id < x.id)) o
WHERE x.goods_return_grn_id = $1 AND x.value IS NOT NULL ORDER BY x.id;

-- name: ListGoodsReturnGRNs :many
SELECT
    r.id, r.number, r.company_id, r.supplier_id, r.grn_id, r.warehouse_id,
    r.return_date, r.status, r.reason, r.notes,
    r.created_by, r.confirmed_by, r.confirmed_at, r.voided_by, r.voided_at,
    r.created_at, r.updated_at
FROM goods_return_grns r
ORDER BY r.created_at DESC;

-- name: LinesToReturn :many
-- The lines of a posted receipt with what can still go back, less what other returns have, those
-- included that are not confirmed yet.
SELECT l.id, l.product_id, p.sku, p.name, u.code AS unit, COALESCE(l.written_unit_id, 0)::bigint AS unit_id, l.qty::text AS received, l.unit_cost::text AS unit_cost, COALESCE(l.lot_number, '')::text AS lot_number,
    (l.qty - COALESCE((SELECT SUM(x.quantity_returned) FROM goods_return_grn_lines x JOIN goods_return_grns h ON h.id = x.goods_return_grn_id WHERE x.grn_line_id = l.id AND h.status <> 'CANCELLED'), 0))::text AS quantity_left
FROM grn_lines l JOIN grns g ON g.id = l.grn_id JOIN products p ON p.id = l.product_id JOIN units u ON u.id = p.unit_id
WHERE g.id = @receipt_id AND g.company_id = @company_id::bigint AND g.status = 'POSTED' ORDER BY l.id;

-- name: ReturnsToSuppliers :many
SELECT h.id, h.number, h.return_date, h.status::text AS status, h.reason, h.grn_id, g.number AS receipt, s.name AS supplier, w.name AS warehouse,
    EXISTS (SELECT 1 FROM ap_debit_notes d WHERE d.goods_return_grn_id = h.id AND d.status <> 'VOID')::boolean AS credited,
    EXISTS (SELECT 1 FROM goods_return_grn_lines x JOIN receipt_lines_kept k ON k.id = x.grn_line_id WHERE x.goods_return_grn_id = h.id AND k.billed > k.kept)::boolean AS billed
FROM goods_return_grns h JOIN grns g ON g.id = h.grn_id JOIN suppliers s ON s.id = h.supplier_id JOIN warehouses w ON w.id = h.warehouse_id
WHERE h.company_id = @company_id AND (@receipt_id::bigint = 0 OR h.grn_id = @receipt_id::bigint) AND (@status::text = '' OR h.status::text = @status::text)
    AND (@search::text = '' OR POSITION(LOWER(@search::text) IN LOWER(h.number || ' ' || g.number || ' ' || s.name)) > 0)
ORDER BY h.return_date DESC, h.id DESC LIMIT 201;

-- name: ReturnToSupplier :one
SELECT h.id, h.number, h.return_date, h.status::text AS status, h.reason, COALESCE(h.notes, '')::text AS notes, h.grn_id, g.number AS receipt, s.name AS supplier, w.name AS warehouse,
    COALESCE(NULLIF(c.name, ''), c.email)::text AS author, COALESCE(NULLIF(k.name, ''), k.email, '')::text AS confirmer, h.confirmed_at
FROM goods_return_grns h JOIN grns g ON g.id = h.grn_id JOIN suppliers s ON s.id = h.supplier_id JOIN warehouses w ON w.id = h.warehouse_id
JOIN users c ON c.id = h.created_by LEFT JOIN users k ON k.id = h.confirmed_by
WHERE h.id = @id AND h.company_id = @company_id;

-- name: LinesOfReturn :many
SELECT p.id AS product_id, p.sku, p.name, p.track_serial, COALESCE(x.written_unit, u.name)::text AS unit, COALESCE(x.written_qty, x.quantity_returned)::text AS quantity, x.quantity_returned::text AS base_quantity, u.code AS base_unit, COALESCE(l.lot_number, '')::text AS lot_number, COALESCE(x.notes, '')::text AS notes
FROM goods_return_grn_lines x JOIN grn_lines l ON l.id = x.grn_line_id JOIN products p ON p.id = x.product_id JOIN units u ON u.id = p.unit_id
WHERE x.goods_return_grn_id = $1 ORDER BY x.line_order, x.id;

-- name: CreditsOfReturn :many
SELECT d.id, d.number, d.status::text AS status, d.currency, d.total::numeric(18,2)::text AS total, i.number AS invoice
FROM ap_debit_notes d JOIN goods_return_grns r ON r.id = d.goods_return_grn_id JOIN ap_invoices i ON i.id = d.ap_invoice_id
WHERE r.id = @return_id AND r.company_id = @company_id ORDER BY d.id;
