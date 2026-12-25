-- Fails where a return has several debit notes: the earlier release allowed one.
DROP VIEW receipt_lines_kept;
CREATE UNIQUE INDEX uq_ap_debit_notes_return ON ap_debit_notes(goods_return_grn_id) WHERE goods_return_grn_id IS NOT NULL AND status <> 'VOID';
