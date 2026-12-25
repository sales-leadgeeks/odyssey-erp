-- Files that Coretax imports for output tax invoices, what they need beyond our invoices, and the numbers that Coretax
-- gives. Nothing changes for a company until it says that Coretax gives its numbers.
--
-- Locks: ACCESS EXCLUSIVE on company_tax_identities and tax_export_schemas for new columns, which are small tables; the
-- rest is new.

-- From the day on which this holds, output documents get no number from a range of ours. transaction_code is what most
-- invoices of the company are.
ALTER TABLE company_tax_identities ADD COLUMN coretax_numbers BOOLEAN NOT NULL DEFAULT FALSE,
    ADD COLUMN transaction_code TEXT NOT NULL DEFAULT '04' CHECK (transaction_code ~ '^(0[1-9]|10)$');

-- The file that the tax office publishes, and the VAT rate that its invoices name. created_by lets a second person review it.
ALTER TABLE tax_export_schemas DROP CONSTRAINT tax_export_schemas_export_kind_check;
ALTER TABLE tax_export_schemas ADD CONSTRAINT tax_export_schemas_export_kind_check CHECK (export_kind IN ('CORETAX_OUTPUT_VAT', 'CORETAX_WITHHOLDING', 'CORETAX_TAX_INVOICE')),
    ADD COLUMN created_by BIGINT REFERENCES users(id) ON DELETE RESTRICT,
    ADD COLUMN vat_rate NUMERIC(5, 2) CHECK (vat_rate > 0 AND vat_rate < 100);

CREATE TABLE tax_buyer_details (
    customer_id BIGINT PRIMARY KEY REFERENCES customers(id) ON DELETE CASCADE,
    identity_kind TEXT NOT NULL CHECK (identity_kind IN ('TIN', 'National ID', 'Passport', 'Other ID')),
    identity_number TEXT NOT NULL,
    nitku TEXT NOT NULL CHECK (nitku ~ '^[0-9]{22}$'),
    country TEXT NOT NULL CHECK (country ~ '^[A-Z]{3}$'),
    updated_by BIGINT NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE TABLE tax_unit_codes (
    unit_id BIGINT PRIMARY KEY REFERENCES units(id) ON DELETE CASCADE,
    code TEXT NOT NULL CHECK (code ~ '^UM\.[0-9]{4}$')
);
CREATE TABLE tax_product_codes (
    product_id BIGINT PRIMARY KEY REFERENCES products(id) ON DELETE CASCADE,
    service BOOLEAN NOT NULL,
    code TEXT NOT NULL CHECK (code ~ '^[0-9]{6}$')
);
-- What a single invoice needs: another code than the usual, and what it was for if it has no lines.
CREATE TABLE tax_invoice_details (
    ar_invoice_id BIGINT PRIMARY KEY REFERENCES ar_invoices(id) ON DELETE CASCADE,
    transaction_code TEXT CHECK (transaction_code ~ '^(0[1-9]|10)$'),
    description TEXT NOT NULL DEFAULT '',
    service BOOLEAN NOT NULL DEFAULT FALSE
);

CREATE TABLE tax_invoice_files (
    id BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    company_id BIGINT NOT NULL REFERENCES companies(id) ON DELETE RESTRICT,
    tax_period_id BIGINT NOT NULL REFERENCES tax_periods(id) ON DELETE RESTRICT,
    schema_id BIGINT NOT NULL REFERENCES tax_export_schemas(id) ON DELETE RESTRICT,
    content TEXT NOT NULL,
    sha256 TEXT NOT NULL,
    invoices INTEGER NOT NULL,
    taxable_base NUMERIC(20, 2) NOT NULL,
    vat_amount NUMERIC(20, 2) NOT NULL,
    created_by BIGINT NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    withdrawn_by BIGINT REFERENCES users(id) ON DELETE RESTRICT,
    withdrawn_at TIMESTAMPTZ,
    withdrawn_reason TEXT
);
CREATE INDEX idx_tax_invoice_files_period ON tax_invoice_files(company_id, tax_period_id, id DESC);
CREATE TABLE tax_invoice_file_documents (
    file_id BIGINT NOT NULL REFERENCES tax_invoice_files(id) ON DELETE CASCADE,
    tax_document_id BIGINT NOT NULL REFERENCES tax_documents(id) ON DELETE RESTRICT,
    PRIMARY KEY (file_id, tax_document_id)
);
CREATE INDEX idx_tax_invoice_file_documents_document ON tax_invoice_file_documents(tax_document_id);

-- Numbers that Coretax gave. The document itself never changes.
CREATE TABLE tax_document_numbers (
    tax_document_id BIGINT PRIMARY KEY REFERENCES tax_documents(id) ON DELETE RESTRICT,
    number TEXT NOT NULL UNIQUE CHECK (number ~ '^[0-9]{16,17}$'),
    entered_by BIGINT NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
    entered_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE OR REPLACE VIEW v_tax_document_status AS
SELECT d.id, d.company_id, d.tax_period_id, d.source_type, d.source_id, d.source_number, d.source_posted_at, d.document_kind, d.direction,
    COALESCE(d.tax_number, (SELECT n.number FROM tax_document_numbers n WHERE n.tax_document_id = d.id)) AS tax_number,
    d.issue_date, d.counterparty_name, d.counterparty_tax_id, COALESCE(c.taxable_base, d.taxable_base) AS taxable_base, COALESCE(c.vat_amount, d.vat_amount) AS vat_amount,
    COALESCE(c.gross_amount, d.gross_amount) AS gross_amount, d.sign, d.tax_code_id, d.rule_version_id, d.replacement_of_id, d.source_hash, d.created_by, d.created_at,
    CASE WHEN EXISTS (SELECT 1 FROM tax_document_events e WHERE e.tax_document_id = d.id AND e.event_type = 'CANCELLED') THEN 'CANCELLED'
         WHEN EXISTS (SELECT 1 FROM tax_document_events e WHERE e.tax_document_id = d.id AND e.event_type = 'REPLACED') THEN 'REPLACED' ELSE 'ISSUED' END AS status
FROM tax_documents d LEFT JOIN tax_document_corrections c ON c.tax_document_id = d.id;
