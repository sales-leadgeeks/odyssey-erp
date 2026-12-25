-- Policies that were withdrawn before they began count on their first day again.
DROP VIEW po_matching_facts;
CREATE VIEW po_matching_facts AS
SELECT l.po_id, l.id AS po_line_id, l.product_id, l.price, COALESCE(t.rate, 0)::numeric(5,2) AS tax_pct, COALESCE(o.is_service, FALSE) AS is_service,
       SUM(l.qty) OVER (PARTITION BY l.po_id, l.product_id) AS ordered_qty,
       COALESCE(r.qty, 0)::numeric(18,4) AS received_qty,
       COALESCE(b.qty, 0)::numeric(18,4) AS billed_qty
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
    SELECT SUM(al.quantity) AS qty FROM (
        SELECT al.product_id, al.quantity, i.po_id, i.grn_id FROM ap_invoices i JOIN ap_invoice_lines al ON al.ap_invoice_id = i.id WHERE i.status IN ('POSTED', 'PAID')
        UNION ALL
        SELECT nl.product_id, -nl.quantity, i.po_id, i.grn_id FROM ap_debit_notes n JOIN ap_debit_note_lines nl ON nl.ap_debit_note_id = n.id JOIN ap_invoices i ON i.id = n.ap_invoice_id WHERE n.status = 'POSTED'
    ) al
    WHERE al.product_id = l.product_id
      AND (al.po_id = l.po_id OR (al.po_id IS NULL AND al.grn_id IN (SELECT g.id FROM grns g WHERE g.po_id = l.po_id)))
) b ON TRUE;

UPDATE ap_matching_policies SET effective_to = effective_from WHERE effective_to < effective_from;
ALTER TABLE ap_matching_policies
    DROP CONSTRAINT ap_matching_policies_tolerances,
    ADD CONSTRAINT ap_matching_policies_dates CHECK (effective_to IS NULL OR effective_to >= effective_from),
    ADD CONSTRAINT ap_matching_policies_tolerances CHECK (
        qty_tolerance_pct BETWEEN 0 AND 100 AND price_tolerance_pct BETWEEN 0 AND 100 AND tax_tolerance_pct BETWEEN 0 AND 100
        AND total_tolerance_amt >= 0 AND total_tolerance_amt <> 'NaN'::numeric) NOT VALID;
ALTER TABLE ap_invoices DROP COLUMN filled_in_by;
DROP INDEX idx_ap_debit_note_lines_invoice_line, idx_ap_matching_run_lines_run, idx_ap_matching_runs_invoice, idx_grns_po, idx_ap_invoices_grn, idx_ap_invoice_lines_po_line, idx_ap_invoice_lines_invoice;
