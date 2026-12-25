-- What was taken back stays as it is; what was not cannot be any more.
ALTER TABLE tax_invoice_number_ranges DROP COLUMN digits;
ALTER TABLE tax_rule_versions DROP COLUMN planned_to, DROP COLUMN shortened_by;
ALTER TABLE bank_transactions DROP COLUMN reconciled_from;
