-- name: GetOrderFacts :many
SELECT f.po_line_id, f.product_id, p.name AS product, f.is_service, f.price::text AS price, f.tax_pct::text AS tax_pct, f.ordered_qty::text AS ordered, f.received_qty::text AS received, f.billed_qty::text AS billed,
    f.line_ordered_qty::text AS line_ordered, f.line_billed_qty::text AS line_billed,
    COALESCE(f.written_unit_id, 0)::bigint AS unit_id, COALESCE(f.written_unit, '')::text AS unit, COALESCE(f.written_num, 1)::bigint AS num, COALESCE(f.written_den, 1)::bigint AS den, COALESCE(f.written_price, f.price)::text AS unit_price,
    COALESCE(f.line_value, 0)::text AS line_value, f.line_billed_net::text AS line_billed_net
FROM po_matching_facts f JOIN products p ON p.id = f.product_id
WHERE f.po_id = $1;

-- name: CheckDuplicateInvoice :one
SELECT id, status, total, issued_at 
FROM ap_invoices
WHERE company_id = @company_id::bigint AND supplier_id = @supplier_id AND supplier_document_number = @supplier_document_number AND status != 'VOID'
LIMIT 1;
