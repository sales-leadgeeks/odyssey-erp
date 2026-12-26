-- Contracts with suppliers get a number, versions that replace each other, what was agreed to be bought, and who did what.
-- Orders remember which line of a contract they were made under, and a company chooses what happens to orders that differ
-- from its contracts.
--
-- Existing contracts: each gets a number of its own in the order in which they were made. Two contracts with the same
-- supplier were called versions 1 and 2 of one another, but the second never ended the first, so they stay side by side
-- and keep what they were called. The earlier release could not change them, so only the maker has written them.
--
-- Who has written into an order is remembered from now on, because they do not accept their own difference from a
-- contract. For orders that are not approved yet it is read from the audit log.
--
-- Locks: supplier_contracts, contract_price_lines, po_contract_variances, po_lines, pos and documents while the
-- statements run. The new columns have no value to fill in, but the index on po_lines and that on documents are built
-- meanwhile. After 5 seconds of waiting the migration gives up and has changed nothing; run "migrate force" with the
-- version before and then the migration again.
SET lock_timeout = '5s';

ALTER TABLE documents ADD CONSTRAINT documents_of_a_company UNIQUE (company_id, id);

ALTER TABLE supplier_contracts
    ADD COLUMN number TEXT,
    ADD COLUMN replaces_id BIGINT,                                      -- the version before this one
    ADD COLUMN document_id BIGINT,                                      -- the paper that was signed
    ADD COLUMN changed_by BIGINT REFERENCES users(id) ON DELETE RESTRICT, -- who changed it last
    ADD COLUMN written_by BIGINT[] NOT NULL DEFAULT '{}',               -- everybody who has written into it: they do not approve it
    ADD COLUMN state_by BIGINT REFERENCES users(id) ON DELETE RESTRICT, -- who submitted, rejected or ended it last, and why
    ADD COLUMN state_note TEXT NOT NULL DEFAULT '',
    ADD COLUMN notice_for DATE,                                         -- the last day about which people have been told
    DROP CONSTRAINT supplier_contracts_company_id_supplier_id_version_key,
    DROP CONSTRAINT supplier_contracts_status_check,
    DROP CONSTRAINT supplier_contracts_check;

UPDATE supplier_contracts c SET changed_by = c.created_by, written_by = ARRAY[c.created_by], number = n.number, notice_for = CASE WHEN c.expiry_notification_sent THEN c.effective_to END
FROM (SELECT id, 'CTR-' || TO_CHAR(created_at AT TIME ZONE 'Asia/Jakarta', 'YYMM') || '-' || LPAD(ROW_NUMBER() OVER (PARTITION BY company_id, TO_CHAR(created_at AT TIME ZONE 'Asia/Jakarta', 'YYMM') ORDER BY created_at, id)::text, 5, '0') AS number FROM supplier_contracts) n
WHERE n.id = c.id;
ALTER TABLE supplier_contracts
    ALTER COLUMN number SET NOT NULL,
    DROP COLUMN expiry_notification_sent,
    ADD CONSTRAINT supplier_contracts_of_a_company UNIQUE (company_id, id),
    ADD CONSTRAINT supplier_contracts_number UNIQUE (company_id, number, version),
    ADD CONSTRAINT supplier_contracts_replaces FOREIGN KEY (company_id, replaces_id) REFERENCES supplier_contracts(company_id, id),
    ADD CONSTRAINT supplier_contracts_document FOREIGN KEY (company_id, document_id) REFERENCES documents(company_id, id) ON DELETE SET NULL (document_id),
    ADD CONSTRAINT supplier_contracts_status_check CHECK (status IN ('DRAFT', 'APPROVAL', 'ACTIVE', 'EXPIRED', 'TERMINATED', 'REPLACED', 'CANCELLED')),
    ADD CONSTRAINT supplier_contracts_days CHECK (effective_to IS NULL OR effective_to >= effective_from); -- one day is enough
-- One version at a time is being written.
CREATE UNIQUE INDEX supplier_contracts_one_draft ON supplier_contracts (company_id, number) WHERE status IN ('DRAFT', 'APPROVAL');

ALTER TABLE contract_price_lines
    ADD COLUMN agreed_quantity NUMERIC(18,4) CHECK (agreed_quantity > 0),
    ADD COLUMN agreed_value NUMERIC(20,2) CHECK (agreed_value > 0),     -- in the currency of the contract
    ADD COLUMN tolerance_percent NUMERIC(5,2) NOT NULL DEFAULT 0 CHECK (tolerance_percent BETWEEN 0 AND 100), -- that an order may be dearer
    ADD CONSTRAINT contract_lines_one_agreement CHECK (agreed_quantity IS NULL OR agreed_value IS NULL);
SELECT keep_numbers_finite('contract_price_lines');

ALTER TABLE pos ADD COLUMN written_by BIGINT[] NOT NULL DEFAULT '{}'; -- everybody who has written into it
UPDATE pos o SET written_by = w.people
FROM (SELECT p.id, ARRAY_AGG(DISTINCT a.actor_id) AS people FROM pos p JOIN audit_logs a ON a.entity = 'procurement' AND a.entity_id = p.id::text AND a.action IN ('PO_CREATE', 'PO_EDIT') AND a.actor_id IS NOT NULL
    WHERE p.status IN ('DRAFT', 'APPROVAL') GROUP BY p.id) w WHERE w.id = o.id;
ALTER TABLE po_lines ADD COLUMN contract_line_id BIGINT REFERENCES contract_price_lines(id) ON DELETE SET NULL; -- when it was submitted
CREATE INDEX idx_po_lines_contract_line ON po_lines (contract_line_id) WHERE contract_line_id IS NOT NULL;
ALTER TABLE po_contract_variances ADD COLUMN raised_by BIGINT REFERENCES users(id) ON DELETE SET NULL; -- who submitted the order

CREATE TABLE procurement_settings (
    company_id BIGINT PRIMARY KEY REFERENCES companies(id) ON DELETE CASCADE,
    -- An order that is dearer than its contract, or goes to somebody else than the contract names: OFF does not look, WARN
    -- lets it be approved after somebody has accepted the difference, STOP does not let it be submitted.
    contract_rule TEXT NOT NULL DEFAULT 'WARN' CHECK (contract_rule IN ('OFF', 'WARN', 'STOP')),
    updated_by BIGINT NOT NULL REFERENCES users(id),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

RESET lock_timeout;
