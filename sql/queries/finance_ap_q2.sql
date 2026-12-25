-- name: GetActiveMatchingPolicy :one
SELECT 
    id, name, company_id, supplier_id, category_id,
    qty_tolerance_pct, price_tolerance_pct, tax_tolerance_pct,
    freight_tolerance_pct, total_tolerance_amt,
    effective_from, effective_to, require_receipt, auto_post
FROM ap_matching_policies
WHERE 
    (effective_from <= CURRENT_DATE) AND (effective_to IS NULL OR effective_to >= CURRENT_DATE)
    AND (company_id = $1 OR company_id IS NULL)
    AND (supplier_id = $2 OR supplier_id IS NULL)
ORDER BY 
    company_id DESC NULLS LAST,
    supplier_id DESC NULLS LAST,
    category_id DESC NULLS LAST,
    effective_from DESC
LIMIT 1;

-- name: CreateMatchingPolicy :one
INSERT INTO ap_matching_policies (
    name, company_id, supplier_id, qty_tolerance_pct, price_tolerance_pct, tax_tolerance_pct, total_tolerance_amt,
    require_receipt, auto_post, effective_from, created_by
) VALUES (
    @name, @company_id::bigint, sqlc.narg(supplier_id), @qty_pct, @price_pct, @tax_pct, @total_amount,
    @require_receipt, @auto_post, @effective_from, @created_by
) RETURNING id;

-- name: EndMatchingPolicy :execrows
-- The last day on which a policy of the company counts. Those of all companies are not
-- changed here.
UPDATE ap_matching_policies SET effective_to = GREATEST(@last_day::date, effective_from), updated_at = NOW()
WHERE id = @id AND company_id = @company_id::bigint AND (effective_to IS NULL OR effective_to > @last_day::date);

-- name: ListMatchingPolicies :many
SELECT p.id, p.name, p.company_id, p.supplier_id, COALESCE(s.name, '')::text AS supplier_name,
       p.qty_tolerance_pct, p.price_tolerance_pct, p.tax_tolerance_pct, p.total_tolerance_amt, p.require_receipt, p.auto_post, p.effective_from, p.effective_to
FROM ap_matching_policies p LEFT JOIN suppliers s ON s.id = p.supplier_id
WHERE p.company_id = @company_id::bigint OR (p.company_id IS NULL AND (s.id IS NULL OR s.company_id IS NULL OR s.company_id = @company_id::bigint))
ORDER BY (p.effective_to IS NOT NULL AND p.effective_to < CURRENT_DATE), p.company_id NULLS LAST, s.name NULLS FIRST, p.effective_from DESC, p.id DESC;

-- name: CreateMatchingRun :one
INSERT INTO ap_matching_runs (
    ap_invoice_id, policy_id, status, 
    invoice_total, po_total, grn_total,
    reasons, action_recommended, run_by
) VALUES (
    $1, $2, $3, 
    $4, $5, $6,
    $7, $8, $9
) RETURNING id;

-- name: CreateMatchingRunLine :one
INSERT INTO ap_matching_run_lines (
    ap_matching_run_id, ap_invoice_line_id, po_line_id, grn_line_id,
    invoice_qty, invoice_price, po_qty, po_price, grn_qty,
    status, reasons, prior_qty, invoice_tax_pct, po_tax_pct
) VALUES (
    $1, $2, $3, $4,
    $5, $6, $7, $8, $9,
    $10, $11, $12, $13, $14
) RETURNING id;

-- name: GetMatchingRun :one
SELECT 
    id, ap_invoice_id, policy_id, status,
    invoice_total, po_total, grn_total,
    reasons, action_recommended, run_at, run_by
FROM ap_matching_runs
WHERE id = $1;

-- name: ListMatchingRunLines :many
SELECT 
    id, ap_matching_run_id, ap_invoice_line_id, po_line_id, grn_line_id,
    invoice_qty, invoice_price, po_qty, po_price, grn_qty,
    status, reasons, prior_qty, invoice_tax_pct, po_tax_pct
FROM ap_matching_run_lines
WHERE ap_matching_run_id = $1
ORDER BY id;

-- name: LockOrderForPosting :exec
-- One invoice of an order is posted at a time.
SELECT 1 FROM pos p JOIN ap_invoices i ON i.po_id = p.id AND i.company_id = p.company_id WHERE i.id = @invoice_id FOR UPDATE OF p;

-- name: OrderMovedSinceMatching :one
-- Whether something else was billed for the order since a run, or goods went back. Runs of an
-- earlier release did not say what they had seen.
SELECT EXISTS (
    SELECT 1 FROM ap_matching_run_lines l JOIN po_matching_facts f ON f.po_line_id = l.po_line_id
    WHERE l.ap_matching_run_id = $1 AND l.prior_qty IS NOT NULL AND (l.prior_qty <> f.billed_qty OR f.received_qty < l.grn_qty)
);

-- name: UpdateDraftInvoice :execrows
UPDATE ap_invoices
SET supplier_document_number = NULLIF(@document_number::text, ''), due_at = @due_at, subtotal = @subtotal, tax_amount = @tax_amount, total = @total, updated_at = NOW()
WHERE id = @id AND company_id = @company_id::bigint AND status = 'DRAFT';

-- name: UpdateDraftInvoiceLine :execrows
UPDATE ap_invoice_lines
SET quantity = @quantity, unit_price = @unit_price, tax_pct = @tax_pct, subtotal = @subtotal, tax_amount = @tax_amount, total = @total
WHERE id = @id AND ap_invoice_id = @ap_invoice_id;

-- name: SupplierDocumentTaken :one
-- Whether another invoice of the supplier that was not voided has this number.
SELECT EXISTS (SELECT 1 FROM ap_invoices WHERE supplier_id = $1 AND supplier_document_number = $2 AND status <> 'VOID' AND id <> $3);

-- name: SuppliersOfCompany :many
SELECT id, name FROM suppliers WHERE company_id = @company_id::bigint OR company_id IS NULL ORDER BY name, id LIMIT 2000;
