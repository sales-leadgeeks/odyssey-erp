-- Fails where a return has a voided debit note and another one: the earlier release allowed one.
DROP INDEX uq_ap_debit_notes_return;
CREATE UNIQUE INDEX uq_ap_debit_notes_return ON ap_debit_notes(goods_return_grn_id) WHERE goods_return_grn_id IS NOT NULL;
ALTER TABLE ap_matching_runs ALTER COLUMN invoice_total TYPE NUMERIC(15,4), ALTER COLUMN po_total TYPE NUMERIC(15,4), ALTER COLUMN grn_total TYPE NUMERIC(15,4);
ALTER TABLE ap_matching_run_lines DROP COLUMN line_prior_qty;
