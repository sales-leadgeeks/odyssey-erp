-- Three things remember what was there before, so that they can be taken back.
--
-- Locks: ACCESS EXCLUSIVE on bank_transactions, tax_rule_versions and tax_invoice_number_ranges for new empty columns;
-- only the rules and ranges, of which there are few, are written.

-- The state of a transaction before it was reconciled. It is empty for those reconciled by an earlier release.
ALTER TABLE bank_transactions ADD COLUMN reconciled_from TEXT;

-- The rule that ended another one early, and the end that somebody had entered for that one. Of what an earlier release
-- did, a rule that ends the day before the next begins counts as ended by it. It goes on as long as those after it do.
ALTER TABLE tax_rule_versions ADD COLUMN shortened_by BIGINT REFERENCES tax_rule_versions(id) ON DELETE SET NULL,
    ADD COLUMN planned_to DATE;
WITH RECURSIVE next AS (
    SELECT p.id, n.id AS next_id, n.effective_to FROM tax_rule_versions p JOIN tax_rule_versions n ON n.rule_kind = p.rule_kind AND n.effective_from = p.effective_to + 1
    WHERE p.reviewed_at IS NOT NULL AND n.reviewed_at IS NOT NULL
), chain(id, next_id, last_id, until) AS (
    SELECT id, next_id, next_id, effective_to FROM next
    UNION ALL SELECT c.id, c.next_id, n.next_id, n.effective_to FROM chain c JOIN next n ON n.id = c.last_id
)
UPDATE tax_rule_versions r SET shortened_by = c.next_id, planned_to = c.until FROM chain c
WHERE c.id = r.id AND NOT EXISTS (SELECT 1 FROM next n WHERE n.id = c.last_id);

-- With how many digits the numbers of a range are written. It was the length of the last one, which a range that is
-- ended early loses. For those the numbers that were given out tell it.
ALTER TABLE tax_invoice_number_ranges ADD COLUMN digits SMALLINT;
UPDATE tax_invoice_number_ranges r SET digits = GREATEST(LENGTH(r.range_end::text), (
    SELECT MAX(LENGTH(d.tax_number)) - LENGTH(r.prefix) FROM tax_documents d
    WHERE d.company_id = r.company_id AND d.direction = 'OUTPUT' AND LEFT(d.tax_number, LENGTH(r.prefix)) = r.prefix
        AND CASE WHEN SUBSTR(d.tax_number, LENGTH(r.prefix) + 1) ~ '^[0-9]{1,16}$' THEN SUBSTR(d.tax_number, LENGTH(r.prefix) + 1)::bigint BETWEEN r.range_start AND r.next_number - 1 ELSE FALSE END));
