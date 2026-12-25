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
    effective_from DESC,
    id DESC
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
-- A policy of the company does not count any more, from this day on. Those of all companies
-- are not changed here.
UPDATE ap_matching_policies SET effective_to = CURRENT_DATE - 1, updated_at = NOW()
WHERE id = @id AND company_id = @company_id::bigint AND (effective_to IS NULL OR effective_to >= CURRENT_DATE);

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

-- name: MatchingStanding :one
-- What the last comparison of an invoice is worth by now. It describes the invoice if that has
-- not been changed since. The order has moved if something else was billed for it, or goods went
-- back; more has arrived is good news. Runs of earlier releases said less, and what was
-- accepted under their rules, by anybody and without a reason, does not count.
SELECT r.id AS run_id, r.status, r.action_recommended, i.total::text AS total, i.tax_amount::text AS tax_amount,
    (r.invoice_total = i.total AND NOT EXISTS (
        SELECT 1 FROM ap_invoice_lines a WHERE a.ap_invoice_id = i.id AND NOT EXISTS (
            SELECT 1 FROM ap_matching_run_lines l WHERE l.ap_matching_run_id = r.id AND l.ap_invoice_line_id = a.id
                AND l.invoice_qty = a.quantity AND l.invoice_price = a.unit_price AND COALESCE(l.invoice_tax_pct, a.tax_pct) = a.tax_pct)))::bool AS describes,
    EXISTS (SELECT 1 FROM ap_matching_run_lines l JOIN po_matching_facts f ON f.po_id = i.po_id AND f.po_line_id = l.po_line_id
        WHERE l.ap_matching_run_id = r.id AND l.prior_qty IS NOT NULL AND (l.prior_qty <> f.billed_qty OR f.received_qty < l.grn_qty))::bool AS moved,
    EXISTS (SELECT 1 FROM ap_matching_run_lines l JOIN po_matching_facts f ON f.po_id = i.po_id AND f.po_line_id = l.po_line_id
        WHERE l.ap_matching_run_id = r.id AND f.received_qty > COALESCE(l.grn_qty, 0))::bool AS more_arrived,
    (COALESCE((SELECT BOOL_AND(e.status = 'RESOLVED') FROM ap_exceptions e WHERE e.ap_matching_run_id = r.id), FALSE)
        AND NOT EXISTS (SELECT 1 FROM ap_matching_run_lines l WHERE l.ap_matching_run_id = r.id AND l.invoice_tax_pct IS NULL))::bool AS accepted
FROM ap_invoices i
JOIN LATERAL (SELECT * FROM ap_matching_runs x WHERE x.ap_invoice_id = i.id ORDER BY x.run_at DESC, x.id DESC LIMIT 1) r ON TRUE
WHERE i.id = $1;

-- name: CloseSupersededExceptions :exec
-- A new comparison replaces what the earlier ones asked somebody to decide.
UPDATE ap_exceptions SET status = 'REJECTED', comments = COALESCE(comments, '{}') || ARRAY['Digantikan oleh pencocokan baru / Replaced by a new comparison'], resolved_at = NOW(), updated_at = NOW()
WHERE ap_invoice_id = @invoice_id AND ap_matching_run_id IS DISTINCT FROM @run_id::bigint AND exception_type IN ('MISMATCH', 'MISSING_MAPPING') AND status IN ('OPEN', 'IN_REVIEW');

-- name: FilledInBy :one
SELECT filled_in_by FROM ap_invoices WHERE id = @id AND company_id IS NOT DISTINCT FROM sqlc.narg(company_id)::bigint;

-- name: UpdateDraftInvoice :execrows
UPDATE ap_invoices
SET supplier_document_number = NULLIF(@document_number::text, ''), due_at = @due_at, subtotal = @subtotal, tax_amount = @tax_amount, total = @total, updated_at = NOW(),
    filled_in_by = CASE WHEN @filled_in_by::bigint = ANY(filled_in_by) THEN filled_in_by ELSE filled_in_by || @filled_in_by::bigint END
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
