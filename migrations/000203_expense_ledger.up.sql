-- Approved expense claims reach the ledger and are paid. Nothing is posted until a company names the
-- account that it owes its employees on. Claims that were approved before wait on the page like new ones;
-- mark those as settled there that were paid another way:
--   SELECT company_id, COUNT(*), SUM(amount) FROM hr_expense_claims WHERE status = 'APPROVED' GROUP BY 1;
INSERT INTO permissions (name, description) VALUES
    ('hr.expense.pay', 'Post and pay approved expense claims of other people')
ON CONFLICT (name) DO NOTHING;

INSERT INTO role_permissions (role_id, permission_id)
SELECT r.id, p.id FROM roles r CROSS JOIN permissions p
WHERE LOWER(TRIM(r.name)) IN ('admin', 'administrator') AND p.name = 'hr.expense.pay'
ON CONFLICT DO NOTHING;

CREATE TABLE expense_settings (
    company_id         BIGINT PRIMARY KEY REFERENCES companies(id) ON DELETE CASCADE,
    payable_account_id BIGINT NOT NULL REFERENCES accounts(id) ON DELETE RESTRICT,
    updated_by         BIGINT NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
    updated_at         TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE expense_categories (
    id         BIGSERIAL PRIMARY KEY,
    company_id BIGINT NOT NULL REFERENCES companies(id) ON DELETE CASCADE,
    name       TEXT NOT NULL CHECK (LENGTH(TRIM(name)) > 0),
    account_id BIGINT NOT NULL REFERENCES accounts(id) ON DELETE RESTRICT,
    is_active  BOOLEAN NOT NULL DEFAULT TRUE
);
CREATE UNIQUE INDEX uq_expense_categories_name ON expense_categories (company_id, LOWER(TRIM(name)));

CREATE TABLE expense_payments (
    id              BIGSERIAL PRIMARY KEY,
    company_id      BIGINT NOT NULL REFERENCES companies(id) ON DELETE RESTRICT,
    bank_account_id BIGINT NOT NULL REFERENCES bank_accounts(id) ON DELETE RESTRICT,
    paid_on         DATE NOT NULL,
    amount          NUMERIC(18,2) NOT NULL CHECK (amount > 0 AND amount <> 'NaN'),
    created_by      BIGINT NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    undone_by       BIGINT REFERENCES users(id) ON DELETE RESTRICT,
    undone_at       TIMESTAMPTZ,
    undone_reason   TEXT,
    CHECK ((undone_at IS NULL) = (undone_by IS NULL) AND (undone_at IS NULL) = (undone_reason IS NULL))
);
CREATE INDEX idx_expense_payments_company ON expense_payments (company_id, id DESC);

-- Where a claim was posted; the accounts are those of its entry, whatever the settings say later. The number
-- tells an entry apart from an earlier one that was taken back.
ALTER TABLE hr_expense_claims
    ADD COLUMN posted_on DATE,
    ADD COLUMN posted_by BIGINT REFERENCES users(id) ON DELETE SET NULL,
    ADD COLUMN posting INTEGER NOT NULL DEFAULT 0,
    ADD COLUMN payable_account_id BIGINT REFERENCES accounts(id) ON DELETE RESTRICT,
    ADD COLUMN payment_id BIGINT REFERENCES expense_payments(id) ON DELETE RESTRICT,
    ADD COLUMN settled_at TIMESTAMPTZ, -- paid another way, without an entry here; one time for those done together
    ADD COLUMN settled_by BIGINT REFERENCES users(id) ON DELETE SET NULL,
    ADD COLUMN settled_note TEXT,
    ADD CONSTRAINT hr_expense_claims_posted CHECK ((posted_on IS NULL) = (payable_account_id IS NULL) AND (payment_id IS NULL OR posted_on IS NOT NULL)
        AND (posted_on IS NULL OR status = 'APPROVED') AND (settled_at IS NULL OR status = 'APPROVED' AND posted_on IS NULL));
CREATE INDEX idx_hr_expense_claims_settled ON hr_expense_claims (company_id, settled_at) WHERE settled_at IS NOT NULL;
CREATE INDEX idx_hr_expense_claims_payment ON hr_expense_claims (payment_id) WHERE payment_id IS NOT NULL;
