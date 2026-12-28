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
    status, reasons, prior_qty, invoice_tax_pct, po_tax_pct, line_prior_qty
) VALUES (
    $1, $2, $3, $4,
    $5, $6, $7, $8, $9,
    $10, $11, $12, $13, $14, $15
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
    status, reasons, prior_qty, invoice_tax_pct, po_tax_pct, line_prior_qty
FROM ap_matching_run_lines
WHERE ap_matching_run_id = $1
ORDER BY id;

-- name: LockOrderForPosting :exec
-- One invoice of an order is posted at a time.
SELECT 1 FROM pos p JOIN ap_invoices i ON i.po_id = p.id AND (i.company_id = p.company_id OR p.company_id IS NULL OR i.company_id IS NULL)
JOIN suppliers s ON s.id = i.supplier_id
WHERE i.id = @invoice_id AND COALESCE(i.company_id, s.company_id) = @company_id::bigint FOR UPDATE OF p;

-- name: MatchingStanding :one
-- What the last comparison of an invoice is worth by now. It describes the invoice if that has
-- not been changed since. The order has moved if something else was billed for it, or goods went
-- back; more has arrived is good news. Runs of earlier releases said less, and what was
-- accepted under their rules, by anybody and without a reason, does not count.
SELECT r.id AS run_id, r.status, r.action_recommended, i.total::text AS total, i.tax_amount::text AS tax_amount,
    (r.invoice_total = i.total AND NOT EXISTS (
        SELECT 1 FROM ap_invoice_lines a WHERE a.ap_invoice_id = i.id AND NOT EXISTS (
            SELECT 1 FROM ap_matching_run_lines l WHERE l.ap_matching_run_id = r.id AND l.ap_invoice_line_id = a.id
                AND l.invoice_qty = a.quantity AND l.invoice_price = COALESCE(a.written_price, a.unit_price) AND COALESCE(l.invoice_tax_pct, a.tax_pct) = a.tax_pct)))::bool AS describes,
    EXISTS (SELECT 1 FROM ap_matching_run_lines l JOIN po_matching_facts f ON f.po_id = i.po_id AND f.po_line_id = l.po_line_id
        WHERE l.ap_matching_run_id = r.id AND l.prior_qty IS NOT NULL AND (l.prior_qty <> f.billed_qty OR l.line_prior_qty IS DISTINCT FROM f.line_billed_qty OR f.received_qty < l.grn_qty))::bool AS moved,
    (r.policy_id IS NULL OR EXISTS (SELECT 1 FROM ap_matching_policies p WHERE p.id = r.policy_id AND (p.effective_to IS NULL OR p.effective_to >= CURRENT_DATE)))::bool AS policy_counts,
    EXISTS (SELECT 1 FROM ap_matching_run_lines l JOIN po_matching_facts f ON f.po_id = i.po_id AND f.po_line_id = l.po_line_id
        WHERE l.ap_matching_run_id = r.id AND f.received_qty > COALESCE(l.grn_qty, 0))::bool AS more_arrived,
    (COALESCE((SELECT BOOL_AND(e.status = 'RESOLVED') FROM ap_exceptions e WHERE e.ap_matching_run_id = r.id), FALSE)
        AND NOT EXISTS (SELECT 1 FROM ap_matching_run_lines l WHERE l.ap_matching_run_id = r.id AND l.invoice_tax_pct IS NULL))::bool AS accepted
FROM ap_invoices i
JOIN LATERAL (SELECT * FROM ap_matching_runs x WHERE x.ap_invoice_id = i.id ORDER BY x.run_at DESC, x.id DESC LIMIT 1) r ON TRUE
JOIN suppliers s ON s.id = i.supplier_id
WHERE i.id = @invoice_id AND COALESCE(i.company_id, s.company_id) = @company_id::bigint;

-- name: CloseSupersededExceptions :exec
-- A new comparison replaces what the earlier ones asked somebody to decide. It comes before the
-- comparison is stored: whoever decides locks the exception first and then the invoice, too.
WITH asked AS (
    SELECT e.id, e.status, COALESCE(i.company_id, s.company_id) AS company_id
    FROM ap_exceptions e JOIN ap_invoices i ON i.id = e.ap_invoice_id JOIN suppliers s ON s.id = i.supplier_id
    WHERE e.ap_invoice_id = @invoice_id AND e.exception_type IN ('MISMATCH', 'MISSING_MAPPING') AND e.status IN ('OPEN', 'IN_REVIEW')
    ORDER BY e.id FOR UPDATE OF e
), closed AS (
    UPDATE ap_exceptions e SET status = 'REJECTED', comments = COALESCE(e.comments, '{}') || ARRAY['Digantikan oleh pencocokan baru / Replaced by a new comparison'], resolved_at = NOW(), resolved_by = sqlc.narg(actor_id), updated_at = NOW()
    FROM asked a WHERE e.id = a.id
)
INSERT INTO ap_exception_resolution_events (ap_exception_id, company_id, from_status, to_status, comment, actor_id)
SELECT a.id, a.company_id, a.status, 'REJECTED', 'Digantikan oleh pencocokan baru / Replaced by a new comparison', sqlc.narg(actor_id)::bigint
FROM asked a WHERE sqlc.narg(actor_id)::bigint IS NOT NULL AND a.company_id IS NOT NULL;

-- name: FilledInBy :one
SELECT filled_in_by FROM ap_invoices WHERE id = @id AND company_id IS NOT DISTINCT FROM sqlc.narg(company_id)::bigint;

-- name: UpdateDraftInvoice :execrows
UPDATE ap_invoices
SET supplier_document_number = NULLIF(@document_number::text, ''), due_at = @due_at, subtotal = @subtotal, tax_amount = @tax_amount, total = @total, updated_at = NOW(),
    filled_in_by = CASE WHEN @filled_in_by::bigint = ANY(filled_in_by) THEN filled_in_by ELSE filled_in_by || @filled_in_by::bigint END
WHERE id = @id AND company_id = @company_id::bigint AND status = 'DRAFT';

-- name: UpdateDraftInvoiceLine :execrows
UPDATE ap_invoice_lines
SET quantity = @quantity, unit_price = @unit_price, tax_pct = @tax_pct, subtotal = @subtotal, tax_amount = @tax_amount, total = @total,
    written_unit_id = NULL, written_unit = NULL, written_num = NULL, written_den = NULL, written_qty = NULL, written_price = NULL -- which the caller writes after this
WHERE id = @id AND ap_invoice_id = @ap_invoice_id;

-- name: SupplierDocumentTaken :one
-- Whether another invoice of the supplier in the company, not voided, has this number.
SELECT EXISTS (SELECT 1 FROM ap_invoices WHERE company_id = @company_id::bigint AND id <> @id AND supplier_id = @supplier_id AND supplier_document_number = @supplier_document_number AND status <> 'VOID');

-- name: UnitsOfInvoice :many
-- In which units the lines of an invoice can be written: the base unit of the product, and those that it is bought in.
SELECT l.id, b.code AS base, COALESCE(x.id, 0)::bigint AS unit_id, COALESCE(u.code, '')::text AS unit, COALESCE(x.num, 1)::bigint AS num, COALESCE(x.den, 1)::bigint AS den
FROM ap_invoice_lines l JOIN ap_invoices i ON i.id = l.ap_invoice_id JOIN products p ON p.id = l.product_id JOIN units b ON b.id = p.unit_id
LEFT JOIN product_units x ON x.product_id = p.id AND (x.buys AND x.active OR x.id = l.written_unit_id) LEFT JOIN units u ON u.id = x.unit_id
WHERE i.id = @invoice_id AND i.company_id = @company_id::bigint ORDER BY l.id, x.num::numeric / x.den, x.id;

-- name: SuppliersOfCompany :many
SELECT id, name FROM suppliers WHERE company_id = @company_id::bigint OR company_id IS NULL ORDER BY name, id LIMIT 2000;

-- name: ReturnedGoods :many
-- What went back to a supplier, by line of the receipt, what debit notes have credited of that,
-- what was kept of the line, and what was kept of the order and is on no invoice for its receipt.
SELECT x.id, x.grn_line_id, x.product_id, COALESCE(g.po_id, 0)::bigint AS po_id, k.kept::text AS kept,
       (x.quantity_returned - COALESCE((SELECT SUM(n.quantity) FROM ap_debit_note_lines n JOIN ap_debit_notes d ON d.id = n.ap_debit_note_id WHERE n.goods_return_grn_line_id = x.id AND d.status <> 'VOID'), 0))::text AS returned,
       COALESCE((SELECT SUM(GREATEST(b.kept - b.billed, 0)) FROM receipt_lines_kept b WHERE b.po_id = g.po_id AND b.product_id = x.product_id), 0)::text AS unbilled
FROM goods_return_grn_lines x JOIN goods_return_grns h ON h.id = x.goods_return_grn_id JOIN receipt_lines_kept k ON k.id = x.grn_line_id JOIN grns g ON g.id = k.grn_id
WHERE h.id = @return_id AND h.company_id = @company_id::bigint AND h.status = 'CONFIRMED' ORDER BY x.id;

-- name: LockInvoicesOfReceipts :exec
SELECT 1 FROM ap_invoices i WHERE i.id IN (
    SELECT l.ap_invoice_id FROM ap_invoice_lines l WHERE l.grn_line_id = ANY(@receipt_lines::bigint[])
    UNION SELECT v.id FROM ap_invoices v WHERE v.po_id = ANY(@orders::bigint[]) AND v.company_id = @company_id::bigint) AND i.company_id = @company_id::bigint
ORDER BY i.id FOR UPDATE;

-- name: BilledGoods :many
-- The lines of posted invoices for receipts or orders, with what debit notes took off them,
-- those included that are not posted yet.
SELECT l.id, l.ap_invoice_id, COALESCE(l.grn_line_id, 0)::bigint AS grn_line_id, COALESCE(i.po_id, 0)::bigint AS po_id, COALESCE(l.product_id, 0)::bigint AS product_id, l.description, l.quantity::text AS quantity, l.unit_price::text AS unit_price, l.discount_pct::text AS discount_pct, l.tax_pct::text AS tax_pct, l.subtotal::text AS net,
       (l.quantity - COALESCE(n.quantity, 0))::text AS quantity_left, (l.subtotal - COALESCE(n.subtotal, 0))::text AS net_left, (l.tax_amount - COALESCE(n.tax_amount, 0))::text AS tax_left
FROM ap_invoice_lines l JOIN ap_invoices i ON i.id = l.ap_invoice_id
LEFT JOIN LATERAL (SELECT SUM(x.quantity) AS quantity, SUM(x.subtotal) AS subtotal, SUM(x.tax_amount) AS tax_amount
    FROM ap_debit_note_lines x JOIN ap_debit_notes d ON d.id = x.ap_debit_note_id WHERE x.ap_invoice_line_id = l.id AND d.status <> 'VOID') n ON TRUE
WHERE i.company_id = @company_id::bigint AND i.status IN ('POSTED', 'PAID') AND l.quantity > 0
  AND (l.grn_line_id = ANY(@receipt_lines::bigint[]) OR i.po_id = ANY(@orders::bigint[]))
ORDER BY l.id;

-- name: WithholdingTypes :many
-- What can be withheld from the supplier of an invoice: with its payments what holds today, and with the invoice what
-- held on its day. What it has is there too, even when a later rule has taken its place.
SELECT w.id, w.code, w.name, withholding_rate_bps(s.tax_id, w.rate_bps, w.no_tax_id_rate_bps)::int AS rate_bps, (w.recognition_event = 'INVOICE')::bool AS with_invoice
FROM ap_invoices i JOIN suppliers s ON s.id = i.supplier_id CROSS JOIN tax_withholding_types w JOIN tax_rule_versions v ON v.id = w.rule_version_id
CROSS JOIN LATERAL (SELECT CASE WHEN w.recognition_event = 'INVOICE' THEN COALESCE(i.posted_at::date, CURRENT_DATE) ELSE CURRENT_DATE END AS day) d
WHERE i.id = @invoice_id AND COALESCE(i.company_id, s.company_id) = @company_id::bigint AND (w.id = i.withholding_type_id OR v.reviewed_at IS NOT NULL AND v.effective_from <= d.day AND (v.effective_to IS NULL OR v.effective_to >= d.day))
ORDER BY w.code, w.id;

-- name: InvoiceWithholding :one
-- What is withheld with the payments of the rest of an invoice, or was with the invoice. A draft has nothing yet.
SELECT w.id AS withholding_type_id, w.code, w.name, withholding_rate_bps(s.tax_id, w.rate_bps, w.no_tax_id_rate_bps)::int AS rate_bps,
    (w.recognition_event = 'INVOICE')::bool AS with_invoice, COALESCE(v.due, h.held, 0)::text AS due, (b.balance - COALESCE(v.due, 0))::text AS to_pay
FROM ap_invoices i JOIN suppliers s ON s.id = i.supplier_id JOIN tax_withholding_types w ON w.id = i.withholding_type_id
JOIN invoice_balances b ON b.side = 'ap' AND b.id = i.id AND b.company_id = @company_id::bigint
LEFT JOIN ap_invoice_withholding v ON v.ap_invoice_id = i.id
CROSS JOIN LATERAL (SELECT SUM(a.withheld) AS held FROM ap_payment_allocations a JOIN ap_payments p ON p.id = a.ap_payment_id WHERE a.ap_invoice_id = i.id AND p.amount = 0) h
WHERE i.id = @invoice_id;

-- name: SetInvoiceWithholding :execrows
-- No row when the invoice is settled or void, when a payment batch has it, when an earlier release recorded its tax, or
-- when the type cannot be withheld by a company with books in rupiah: today or, with the invoice, on its day. After a
-- payment it is too late to withhold with the invoice.
UPDATE ap_invoices i SET withholding_type_id = NULLIF(@type_id::bigint, 0), updated_at = NOW()
WHERE i.id = @invoice_id AND i.status IN ('DRAFT', 'POSTED') AND EXISTS (SELECT 1 FROM suppliers s WHERE s.id = i.supplier_id AND COALESCE(i.company_id, s.company_id) = @company_id::bigint)
  AND NOT EXISTS (SELECT 1 FROM treasury_reserved_items t WHERE t.ap_invoice_id = i.id)
  AND NOT EXISTS (SELECT 1 FROM tax_withholding_records r WHERE r.ap_invoice_id = i.id AND r.ap_payment_id IS NULL)
  AND (@type_id::bigint = 0 OR i.subtotal > 0 AND EXISTS (SELECT 1 FROM tax_withholding_types w JOIN tax_rule_versions v ON v.id = w.rule_version_id JOIN companies c ON c.id = @company_id::bigint AND c.base_currency = 'IDR'
      CROSS JOIN LATERAL (SELECT CASE WHEN w.recognition_event = 'INVOICE' THEN COALESCE(i.posted_at::date, CURRENT_DATE) ELSE CURRENT_DATE END AS day) d
      WHERE w.id = @type_id::bigint AND v.reviewed_at IS NOT NULL AND v.effective_from <= d.day AND (v.effective_to IS NULL OR v.effective_to >= d.day)
        AND (w.recognition_event = 'PAYMENT' OR COALESCE((SELECT SUM(a.amount) FROM ap_payment_allocations a WHERE a.ap_invoice_id = i.id), 0) = 0)));

-- name: InvoicesToPay :many
-- Invoices of a company that can be paid, with what is paid and what is withheld of the rest.
SELECT i.id, i.number, s.name AS supplier, i.currency, i.due_at, b.balance::text AS balance, COALESCE(w.due, 0)::text AS withheld, (b.balance - COALESCE(w.due, 0))::text AS to_pay
FROM ap_invoices i JOIN suppliers s ON s.id = i.supplier_id LEFT JOIN ap_invoice_withholding w ON w.ap_invoice_id = i.id
CROSS JOIN LATERAL (SELECT i.total - COALESCE((SELECT SUM(a.amount) FROM ap_payment_allocations a WHERE a.ap_invoice_id = i.id), 0)
    - COALESCE((SELECT SUM(d.amount) FROM ap_debit_note_allocations d WHERE d.ap_invoice_id = i.id), 0) AS balance) b
WHERE COALESCE(i.company_id, s.company_id) = @company_id::bigint AND i.status = 'POSTED' AND b.balance > 0
ORDER BY i.id = @first::bigint DESC, i.due_at, i.id LIMIT 500;
