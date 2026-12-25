CREATE OR REPLACE VIEW po_matching_facts AS
SELECT l.po_id, l.id AS po_line_id, l.product_id, l.price, COALESCE(t.rate, 0)::numeric(5,2) AS tax_pct, COALESCE(o.is_service, FALSE) AS is_service,
       SUM(l.qty) OVER (PARTITION BY l.po_id, l.product_id) AS ordered_qty,
       COALESCE(r.qty, 0)::numeric(18,4) AS received_qty,
       COALESCE(b.qty, 0)::numeric(18,4) AS billed_qty,
       l.qty AS line_ordered_qty,
       COALESCE(b.line_qty, 0)::numeric(18,4) AS line_billed_qty
FROM po_lines l
JOIN pos o ON o.id = l.po_id
LEFT JOIN taxes t ON t.id = l.tax_id
LEFT JOIN LATERAL (
    SELECT SUM(gl.qty - COALESCE((SELECT SUM(x.quantity_returned) FROM goods_return_grn_lines x JOIN goods_return_grns h ON h.id = x.goods_return_grn_id
                                  WHERE x.grn_line_id = gl.id AND h.status = 'CONFIRMED'), 0)) AS qty
    FROM grns g JOIN grn_lines gl ON gl.grn_id = g.id
    WHERE g.po_id = l.po_id AND g.status = 'POSTED' AND gl.product_id = l.product_id
) r ON TRUE
LEFT JOIN LATERAL (
    SELECT SUM(x.qty) AS qty, SUM(x.qty) FILTER (WHERE x.po_line_id = l.id) AS line_qty
    FROM (SELECT v.id FROM ap_invoices v WHERE v.po_id = l.po_id AND v.status IN ('POSTED', 'PAID')
          UNION ALL
          SELECT v.id FROM grns g JOIN ap_invoices v ON v.grn_id = g.id WHERE g.po_id = l.po_id AND v.po_id IS NULL AND v.status IN ('POSTED', 'PAID')) i
    CROSS JOIN LATERAL (
        SELECT al.po_line_id, al.quantity AS qty FROM ap_invoice_lines al WHERE al.ap_invoice_id = i.id AND al.product_id = l.product_id
        UNION ALL
        SELECT al.po_line_id, -nl.quantity FROM ap_debit_notes n JOIN ap_debit_note_lines nl ON nl.ap_debit_note_id = n.id LEFT JOIN ap_invoice_lines al ON al.id = nl.ap_invoice_line_id
        WHERE n.ap_invoice_id = i.id AND n.status = 'POSTED' AND nl.product_id = l.product_id
    ) x
) b ON TRUE;
DROP TRIGGER trg_po_lines_tax_rate ON po_lines;
DROP FUNCTION set_po_line_tax_rate();
ALTER TABLE po_lines DROP COLUMN tax_rate;
