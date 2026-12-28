-- name: CreateAPInvoice :one
INSERT INTO ap_invoices (
    number, supplier_id, grn_id, po_id, currency, 
    supplier_document_number, attachment_hash,
    subtotal, tax_amount, total, status, 
    due_at, created_by, company_id, created_at, updated_at
) VALUES (
    $1, $2, $3, $4, $5, 
    $6, $7,
    $8, $9, $10, $11, 
    $12, $13, @company_id::bigint, NOW(), NOW()
) RETURNING id;

-- name: UpdateAPStatus :execrows
UPDATE ap_invoices i
SET status = $2, updated_at = NOW()
WHERE i.id = $1 AND EXISTS (SELECT 1 FROM suppliers s WHERE s.id = i.supplier_id AND COALESCE(i.company_id, s.company_id) = @company_id::bigint);

-- name: PostAPInvoice :execrows
UPDATE ap_invoices i
SET status = 'POSTED', posted_at = NOW(), posted_by = $2, updated_at = NOW()
WHERE i.id = $1 AND i.status = 'DRAFT' AND EXISTS (SELECT 1 FROM suppliers s WHERE s.id = i.supplier_id AND COALESCE(i.company_id, s.company_id) = @company_id::bigint);

-- name: VoidAPInvoice :execrows
UPDATE ap_invoices i
SET status = 'VOID', voided_at = NOW(), voided_by = $2, void_reason = $3, updated_at = NOW()
WHERE i.id = $1 AND i.status IN ('DRAFT', 'POSTED') AND EXISTS (SELECT 1 FROM suppliers s WHERE s.id = i.supplier_id AND COALESCE(i.company_id, s.company_id) = @company_id::bigint);

-- name: CompanyOfAPInvoice :one
-- Nothing but the company, for a task that an earlier release has queued without it.
SELECT c.id FROM companies c WHERE c.id = (
    SELECT COALESCE(i.company_id, s.company_id) FROM ap_invoices i JOIN suppliers s ON s.id = i.supplier_id WHERE i.id = @id);

-- name: GetAPInvoice :one
SELECT 
    i.id, i.number, i.supplier_id, s.name AS supplier_name, i.grn_id, i.po_id, i.currency, 
    i.supplier_document_number, i.attachment_hash, i.duplicate_status,
    subtotal, tax_amount, total, status, due_at, 
    posted_at, posted_by, voided_at, voided_by, void_reason,
    created_by, created_at, updated_at, COALESCE(i.opening_id, 0)::bigint AS opening_id, i.issued_at
FROM ap_invoices i
JOIN suppliers s ON s.id = i.supplier_id
WHERE i.id = @id AND COALESCE(i.company_id, s.company_id) = @company_id::bigint;

-- name: CreateAPInvoiceLine :one
INSERT INTO ap_invoice_lines (
    ap_invoice_id, grn_line_id, po_line_id, product_id, description,
    quantity, unit_price, discount_pct, tax_pct,
    subtotal, tax_amount, total, created_at, freight_charge_id
) VALUES (
    $1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, NOW(), $13
) RETURNING id;

-- name: ListAPInvoiceLines :many
-- The units are named as soon as one of the lines is in a further unit.
SELECT 
    l.id, l.ap_invoice_id, l.grn_line_id, l.po_line_id, COALESCE(l.product_id, 0)::bigint AS product_id, l.description,
    l.quantity, l.unit_price, l.discount_pct, l.tax_pct,
    l.subtotal, l.tax_amount, l.total, l.created_at, l.freight_charge_id, (CASE WHEN COUNT(l.written_unit_id) OVER () > 0 THEN COALESCE(l.written_unit, u.code) ELSE '' END)::text AS unit
FROM ap_invoice_lines l LEFT JOIN products p ON p.id = l.product_id LEFT JOIN units u ON u.id = p.unit_id
WHERE l.ap_invoice_id = $1
ORDER BY l.id;

-- name: ListAPInvoices :many
SELECT 
    i.id, i.number, i.supplier_id, s.name AS supplier_name, i.grn_id, i.po_id, i.currency, 
    subtotal, tax_amount, total, status, due_at, 
    posted_at, posted_by, voided_at, voided_by, void_reason,
    created_by, created_at, updated_at, i.company_id
FROM ap_invoices i
JOIN suppliers s ON s.id = i.supplier_id
-- The release before 000151 leaves the company out, also while the new one is
-- being rolled out; its supplier then says whose invoice it is.
WHERE (i.company_id = @company_id::bigint OR (i.company_id IS NULL AND s.company_id = @company_id::bigint))
  AND (sqlc.narg(status)::text IS NULL OR i.status = sqlc.narg(status))
  AND (sqlc.narg(supplier_id)::bigint IS NULL OR i.supplier_id = sqlc.narg(supplier_id))
ORDER BY i.created_at DESC, i.id DESC;

-- name: CreateAPPayment :one
INSERT INTO ap_payments (
    number, ap_invoice_id, supplier_id, amount, paid_at, method, note, 
    created_by, company_id, bank_account_id, created_at, updated_at
) VALUES (
    $1, $2, $3, $4, $5, $6, $7, $8, @company_id::bigint, NULLIF(@bank_account_id::bigint, 0), NOW(), NOW()
) RETURNING id;

-- name: CreateAPPaymentAllocation :one
INSERT INTO ap_payment_allocations (
    ap_payment_id, ap_invoice_id, amount, withheld, created_at
) VALUES ($1, $2, $3, $4, NOW())
RETURNING id;

-- name: ListAPPayments :many
SELECT 
    p.id, p.number, p.ap_invoice_id, p.supplier_id, COALESCE(s.name, '') AS supplier_name, p.amount, p.paid_at, p.method, p.note, 
    p.created_by, p.created_at, p.updated_at,
    (p.amount > 0 AND p.reverses_id IS NULL AND p.refunds_id IS NULL AND NOT EXISTS (SELECT 1 FROM ap_payments r WHERE r.reverses_id = p.id)
        AND p.opening_id IS NULL AND (p.advance_account_id IS NOT NULL OR EXISTS (SELECT 1 FROM ap_payment_allocations a WHERE a.ap_payment_id = p.id)))::bool AS reversible,
    (CASE WHEN p.advance_account_id IS NOT NULL THEN COALESCE(p.refunds_id, p.reverses_id, p.id) ELSE 0 END)::bigint AS advance_id
FROM ap_payments p
LEFT JOIN suppliers s ON s.id = p.supplier_id
LEFT JOIN ap_invoices i ON i.id = COALESCE(p.ap_invoice_id, (SELECT MIN(a.ap_invoice_id) FROM ap_payment_allocations a WHERE a.ap_payment_id = p.id))
WHERE (i.company_id = @company_id::bigint OR (i.company_id IS NULL AND COALESCE(p.company_id, s.company_id) = @company_id::bigint))
ORDER BY p.paid_at DESC, p.id DESC;

-- A payment belongs to the company of the invoice it settles; one on account
-- belongs to the company of its supplier.
-- name: ListAPInvoicePayments :many
SELECT 
    p.id, p.number, p.amount, p.paid_at, p.method, p.note,
    pa.amount AS allocated_amount, pa.withheld
FROM ap_payments p
JOIN ap_payment_allocations pa ON pa.ap_payment_id = p.id
WHERE pa.ap_invoice_id = $1
ORDER BY p.paid_at;

-- =============================================================================
-- AP DEBIT NOTES
-- =============================================================================

-- name: CreateAPDebitNote :one
INSERT INTO ap_debit_notes (
    number, supplier_id, ap_invoice_id, goods_return_grn_id,
    currency, reason, subtotal, tax_amount, total,
    status, created_by, created_at, updated_at
) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, NOW(), NOW())
RETURNING id;

-- name: CreateAPDebitNoteLine :one
INSERT INTO ap_debit_note_lines (
    ap_debit_note_id, ap_invoice_line_id, goods_return_grn_line_id, product_id,
    description, quantity, unit_price, discount_pct, tax_pct,
    subtotal, tax_amount, total, created_at
) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, NOW())
RETURNING id;

-- name: GetAPDebitNote :one
SELECT
    d.id, d.number, d.supplier_id, COALESCE(s.name, '') AS supplier_name,
    d.ap_invoice_id, d.goods_return_grn_id,
    d.currency, d.reason, d.subtotal, d.tax_amount, d.total,
    d.status, d.posted_at, d.posted_by, d.voided_at, d.voided_by, d.void_reason,
    d.created_by, d.created_at, d.updated_at,
    COALESCE(i.number, '') AS invoice_number,
    COALESCE(d.account_id, 0)::bigint AS account_id, COALESCE(a.code || ' ' || a.name, '')::text AS account_name
FROM ap_debit_notes d
LEFT JOIN suppliers s ON s.id = d.supplier_id
LEFT JOIN ap_invoices i ON i.id = d.ap_invoice_id
LEFT JOIN accounts a ON a.id = d.account_id
WHERE d.id = @id AND d.company_id = @company_id::bigint;

-- name: ListAPDebitNoteLines :many
SELECT
    l.id, l.ap_debit_note_id, l.ap_invoice_line_id, l.goods_return_grn_line_id, l.product_id,
    l.description, l.quantity, l.unit_price, l.discount_pct, l.tax_pct,
    l.subtotal, l.tax_amount, l.total, l.created_at, (CASE WHEN COUNT(l.written_unit_id) OVER () > 0 THEN COALESCE(l.written_unit, u.code) ELSE '' END)::text AS unit
FROM ap_debit_note_lines l JOIN products p ON p.id = l.product_id JOIN units u ON u.id = p.unit_id
WHERE l.ap_debit_note_id = $1
ORDER BY l.id;

-- name: GetAPInvoiceBalanceWithDebitNotes :one
SELECT
    i.total,
    (COALESCE(pa.paid_amount, 0) + COALESCE(dna.debit_amount, 0))::NUMERIC AS paid_amount,
    (i.total - COALESCE(pa.paid_amount, 0) - COALESCE(dna.debit_amount, 0))::NUMERIC AS balance
FROM ap_invoices i
JOIN suppliers s ON s.id = i.supplier_id
LEFT JOIN (
    SELECT ap_invoice_id, SUM(amount) AS paid_amount
    FROM ap_payment_allocations
    GROUP BY ap_invoice_id
) pa ON pa.ap_invoice_id = i.id
LEFT JOIN (
    SELECT ap_invoice_id, SUM(amount) AS debit_amount
    FROM ap_debit_note_allocations
    GROUP BY ap_invoice_id
) dna ON dna.ap_invoice_id = i.id
WHERE i.id = @id AND COALESCE(i.company_id, s.company_id) = @company_id::bigint;

