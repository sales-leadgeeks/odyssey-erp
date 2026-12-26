-- Goes back to contracts without numbers. What the older release does not know is lost: numbers, documents, reasons, what
-- was agreed to be bought, and under which contract orders were made. A replaced contract was over, and one that was
-- called off never began: both become TERMINATED. A contract of a single day ends on the day after. Versions count by
-- supplier again.
SET lock_timeout = '5s';
DROP TABLE procurement_settings;
ALTER TABLE po_contract_variances DROP COLUMN raised_by;
ALTER TABLE po_lines DROP COLUMN contract_line_id;
ALTER TABLE pos DROP COLUMN written_by;
ALTER TABLE contract_price_lines DROP COLUMN agreed_quantity, DROP COLUMN agreed_value, DROP COLUMN tolerance_percent;
SELECT keep_numbers_finite('contract_price_lines');

DROP INDEX supplier_contracts_one_draft;
ALTER TABLE supplier_contracts
    ADD COLUMN expiry_notification_sent BOOLEAN NOT NULL DEFAULT FALSE,
    DROP CONSTRAINT supplier_contracts_replaces,
    DROP CONSTRAINT supplier_contracts_number,
    DROP CONSTRAINT supplier_contracts_document,
    DROP CONSTRAINT supplier_contracts_of_a_company,
    DROP CONSTRAINT supplier_contracts_status_check,
    DROP CONSTRAINT supplier_contracts_days;
UPDATE supplier_contracts c SET version = n.version, expiry_notification_sent = c.notice_for IS NOT NULL AND c.notice_for = c.effective_to,
    terminated_at = CASE WHEN c.status IN ('REPLACED', 'CANCELLED') THEN COALESCE(c.terminated_at, c.updated_at) ELSE c.terminated_at END,
    status = CASE WHEN c.status IN ('REPLACED', 'CANCELLED') THEN 'TERMINATED' ELSE c.status END,
    effective_to = CASE WHEN c.effective_to = c.effective_from THEN c.effective_to + 1 ELSE c.effective_to END
FROM (SELECT id, ROW_NUMBER() OVER (PARTITION BY company_id, supplier_id ORDER BY version, id) AS version FROM supplier_contracts) n WHERE n.id = c.id;
ALTER TABLE supplier_contracts
    DROP COLUMN number, DROP COLUMN replaces_id, DROP COLUMN document_id, DROP COLUMN changed_by, DROP COLUMN written_by, DROP COLUMN state_by, DROP COLUMN state_note, DROP COLUMN notice_for,
    ADD CONSTRAINT supplier_contracts_company_id_supplier_id_version_key UNIQUE (company_id, supplier_id, version),
    ADD CONSTRAINT supplier_contracts_status_check CHECK (status IN ('DRAFT', 'APPROVAL', 'ACTIVE', 'EXPIRED', 'TERMINATED')),
    ADD CONSTRAINT supplier_contracts_check CHECK (effective_to IS NULL OR effective_to > effective_from);
ALTER TABLE documents DROP CONSTRAINT documents_of_a_company;
RESET lock_timeout;
