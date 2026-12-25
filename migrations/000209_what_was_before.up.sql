-- Three things remember what was there before, so that they can be taken back.
--
-- Locks: ACCESS EXCLUSIVE on bank_transactions, tax_rule_versions and tax_invoice_number_ranges for new empty columns;
-- only the ranges, of which there are few, are written.

-- The state of a transaction before it was reconciled. It is empty for those reconciled by an earlier release.
ALTER TABLE bank_transactions ADD COLUMN reconciled_from TEXT;

-- The rule that ended another one early, and the end that somebody had entered for that one.
ALTER TABLE tax_rule_versions ADD COLUMN shortened_by BIGINT REFERENCES tax_rule_versions(id) ON DELETE SET NULL,
    ADD COLUMN planned_to DATE;

-- With how many digits the numbers of a range are written. It was the length of the last one, which a range that is
-- ended early loses. For those the numbers that were given out tell it.
ALTER TABLE tax_invoice_number_ranges ADD COLUMN digits SMALLINT;
UPDATE tax_invoice_number_ranges r SET digits = GREATEST(LENGTH(r.range_end::text), (
    SELECT MAX(LENGTH(d.tax_number)) - LENGTH(r.prefix) FROM tax_documents d
    WHERE d.company_id = r.company_id AND d.direction = 'OUTPUT' AND LEFT(d.tax_number, LENGTH(r.prefix)) = r.prefix
        AND CASE WHEN SUBSTR(d.tax_number, LENGTH(r.prefix) + 1) ~ '^[0-9]{1,16}$' THEN SUBSTR(d.tax_number, LENGTH(r.prefix) + 1)::bigint BETWEEN r.range_start AND r.next_number - 1 ELSE FALSE END));
