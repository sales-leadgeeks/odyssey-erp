-- name: GetOrderFacts :many
SELECT f.po_line_id, f.product_id, p.name AS product, f.is_service, f.price::text AS price, f.tax_pct::text AS tax_pct, f.ordered_qty::text AS ordered, f.received_qty::text AS received, f.billed_qty::text AS billed,
    f.line_ordered_qty::text AS line_ordered, f.line_billed_qty::text AS line_billed
FROM po_matching_facts f JOIN products p ON p.id = f.product_id
WHERE f.po_id = $1;

-- name: UpdateAPInvoiceDuplicateStatus :exec
UPDATE ap_invoices
SET duplicate_status = $2, updated_at = NOW()
WHERE id = $1;

-- name: CheckDuplicateInvoice :one
SELECT id, status, total, issued_at 
FROM ap_invoices
WHERE supplier_id = $1 AND supplier_document_number = $2 AND status != 'VOID'
LIMIT 1;
