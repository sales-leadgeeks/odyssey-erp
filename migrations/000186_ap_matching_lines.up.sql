-- Comparisons know what was billed before on the line of the order, and not only of its
-- product; comparisons that did not are made again before the invoice is posted. Totals of
-- comparisons hold every amount that an invoice can have. A return whose debit note was voided
-- can have another one.
-- Locks: ACCESS EXCLUSIVE on ap_matching_runs while it is rewritten, on the others for a moment.
ALTER TABLE ap_matching_run_lines ADD COLUMN line_prior_qty NUMERIC(15,4);
ALTER TABLE ap_matching_runs ALTER COLUMN invoice_total TYPE NUMERIC(19,4), ALTER COLUMN po_total TYPE NUMERIC(19,4), ALTER COLUMN grn_total TYPE NUMERIC(19,4);
DROP INDEX uq_ap_debit_notes_return;
CREATE UNIQUE INDEX uq_ap_debit_notes_return ON ap_debit_notes(goods_return_grn_id) WHERE goods_return_grn_id IS NOT NULL AND status <> 'VOID';
