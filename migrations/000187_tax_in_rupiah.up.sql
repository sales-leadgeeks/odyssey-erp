-- Tax documents of invoices in a foreign currency carried their amounts as if they were rupiah.
-- Records of tax cannot be changed, so what is right is kept beside them, and the tax ledger gets
-- a second entry for the difference. Only in tax periods that are open, and for documents that are
-- still issued: what was reported for a locked period has to be corrected with the tax office.
-- Pre-check, documents that stay as they are:
--   SELECT d.company_id,d.source_type,d.source_number,p.status FROM v_tax_document_status d
--   JOIN tax_periods p ON p.id=d.tax_period_id JOIN (SELECT 'AR_INVOICE' t,id,currency,base_currency
--   FROM ar_invoices UNION ALL SELECT 'AP_INVOICE',id,currency,base_currency FROM ap_invoices) i
--   ON i.t=d.source_type AND i.id=d.source_id WHERE i.currency<>COALESCE(i.base_currency,'IDR') AND
--   p.status='LOCKED';
CREATE TABLE tax_document_corrections (
    tax_document_id BIGINT PRIMARY KEY REFERENCES tax_documents(id) ON DELETE RESTRICT,
    taxable_base NUMERIC(18,2) NOT NULL CHECK (taxable_base >= 0),
    vat_amount NUMERIC(18,2) NOT NULL CHECK (vat_amount >= 0),
    gross_amount NUMERIC(18,2) NOT NULL CHECK (gross_amount >= 0),
    reason TEXT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE TRIGGER trg_tax_document_corrections_immutable BEFORE UPDATE OR DELETE ON tax_document_corrections FOR EACH ROW EXECUTE FUNCTION reject_tax_immutable_change();

INSERT INTO tax_document_corrections (tax_document_id, taxable_base, vat_amount, gross_amount, reason)
SELECT d.id, ROUND(ROUND(s.subtotal * s.rate, 2)), ROUND(ROUND(s.tax_amount * s.rate, 2)), ROUND(ROUND(s.total * s.rate, 2)), 'Amounts of ' || s.currency || ' in rupiah'
FROM v_tax_document_status d JOIN tax_periods p ON p.id = d.tax_period_id AND p.status = 'OPEN' JOIN (
    SELECT 'AR_INVOICE' AS source_type, i.id, i.subtotal, i.tax_amount, i.total, i.currency, i.base_amount / NULLIF(i.total, 0) AS rate, i.base_currency FROM ar_invoices i
    UNION ALL SELECT 'AP_INVOICE', i.id, i.subtotal, i.tax_amount, i.total, i.currency, i.base_amount / NULLIF(i.total, 0), i.base_currency FROM ap_invoices i
    UNION ALL SELECT 'AR_CREDIT_NOTE', n.id, n.subtotal, n.tax_amount, n.total, i.currency, i.base_amount / NULLIF(i.total, 0), i.base_currency FROM ar_credit_notes n JOIN ar_invoices i ON i.id = n.ar_invoice_id
    UNION ALL SELECT 'AP_DEBIT_NOTE', n.id, n.subtotal, n.tax_amount, n.total, i.currency, i.base_amount / NULLIF(i.total, 0), i.base_currency FROM ap_debit_notes n JOIN ap_invoices i ON i.id = n.ap_invoice_id
) s ON s.source_type = d.source_type AND s.id = d.source_id
WHERE d.status = 'ISSUED' AND s.base_currency = 'IDR' AND s.currency <> 'IDR' AND s.rate > 0;

INSERT INTO tax_ledger_entries (company_id, tax_period_id, category, tax_document_id, account_id, source_type, source_id, source_date, taxable_base, tax_amount, sign)
SELECT l.company_id, l.tax_period_id, l.category, l.tax_document_id, l.account_id, l.source_type || '_RATE', l.tax_document_id, l.source_date, c.taxable_base - l.taxable_base, c.vat_amount - l.tax_amount, l.sign
FROM tax_document_corrections c JOIN tax_documents d ON d.id = c.tax_document_id JOIN tax_ledger_entries l ON l.tax_document_id = d.id AND l.source_type = d.source_type;

UPDATE ar_invoices i SET faktur_taxable_base = c.taxable_base, faktur_vat_amount = c.vat_amount FROM tax_document_corrections c WHERE i.tax_document_id = c.tax_document_id;

CREATE OR REPLACE VIEW v_tax_document_status AS
SELECT d.id, d.company_id, d.tax_period_id, d.source_type, d.source_id, d.source_number, d.source_posted_at, d.document_kind, d.direction, d.tax_number, d.issue_date, d.counterparty_name, d.counterparty_tax_id,
    COALESCE(c.taxable_base, d.taxable_base)::numeric(18,2) AS taxable_base, COALESCE(c.vat_amount, d.vat_amount)::numeric(18,2) AS vat_amount, COALESCE(c.gross_amount, d.gross_amount)::numeric(18,2) AS gross_amount,
    d.sign, d.tax_code_id, d.rule_version_id, d.replacement_of_id, d.source_hash, d.created_by, d.created_at,
    CASE WHEN EXISTS (SELECT 1 FROM tax_document_events e WHERE e.tax_document_id = d.id AND e.event_type = 'CANCELLED') THEN 'CANCELLED'
         WHEN EXISTS (SELECT 1 FROM tax_document_events e WHERE e.tax_document_id = d.id AND e.event_type = 'REPLACED') THEN 'REPLACED'
         ELSE 'ISSUED' END AS status
FROM tax_documents d LEFT JOIN tax_document_corrections c ON c.tax_document_id = d.id;
