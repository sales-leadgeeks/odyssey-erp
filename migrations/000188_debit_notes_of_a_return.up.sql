-- Goods that went back may have been billed on several invoices: the return has a debit note for
-- each of them then. That nothing is credited twice is checked by quantity, with the invoices
-- locked.
DROP INDEX uq_ap_debit_notes_return;

-- What was kept of each line of a posted receipt, and what posted invoices bill of it by name,
-- less debit notes.
CREATE VIEW receipt_lines_kept AS
SELECT l.id, l.grn_id, g.po_id, l.product_id,
    l.qty - COALESCE((SELECT SUM(r.quantity_returned) FROM goods_return_grn_lines r JOIN goods_return_grns h ON h.id = r.goods_return_grn_id WHERE r.grn_line_id = l.id AND h.status = 'CONFIRMED'), 0) AS kept,
    COALESCE((SELECT SUM(b.quantity - COALESCE((SELECT SUM(n.quantity) FROM ap_debit_note_lines n JOIN ap_debit_notes d ON d.id = n.ap_debit_note_id WHERE n.ap_invoice_line_id = b.id AND d.status <> 'VOID'), 0))
        FROM ap_invoice_lines b JOIN ap_invoices i ON i.id = b.ap_invoice_id WHERE b.grn_line_id = l.id AND i.status IN ('POSTED', 'PAID')), 0) AS billed
FROM grn_lines l JOIN grns g ON g.id = l.grn_id WHERE g.status = 'POSTED';
