-- The release before gives every output document a number from a range. This stops while a company lets Coretax give
-- them, or has documents that got theirs from there or wait for it.
DO $$ BEGIN
    IF EXISTS (SELECT 1 FROM company_tax_identities WHERE coretax_numbers) OR EXISTS (SELECT 1 FROM tax_document_numbers) OR EXISTS (SELECT 1 FROM tax_invoice_files)
        OR EXISTS (SELECT 1 FROM tax_documents WHERE source_type = 'AR_INVOICE' AND direction = 'OUTPUT' AND tax_number IS NULL) THEN
        RAISE EXCEPTION 'Coretax gives the numbers of tax invoices, which the earlier release does not know';
    END IF;
END $$;
CREATE OR REPLACE VIEW v_tax_document_status AS
SELECT d.id, d.company_id, d.tax_period_id, d.source_type, d.source_id, d.source_number, d.source_posted_at, d.document_kind, d.direction, d.tax_number,
    d.issue_date, d.counterparty_name, d.counterparty_tax_id, COALESCE(c.taxable_base, d.taxable_base) AS taxable_base, COALESCE(c.vat_amount, d.vat_amount) AS vat_amount,
    COALESCE(c.gross_amount, d.gross_amount) AS gross_amount, d.sign, d.tax_code_id, d.rule_version_id, d.replacement_of_id, d.source_hash, d.created_by, d.created_at,
    CASE WHEN EXISTS (SELECT 1 FROM tax_document_events e WHERE e.tax_document_id = d.id AND e.event_type = 'CANCELLED') THEN 'CANCELLED'
         WHEN EXISTS (SELECT 1 FROM tax_document_events e WHERE e.tax_document_id = d.id AND e.event_type = 'REPLACED') THEN 'REPLACED' ELSE 'ISSUED' END AS status
FROM tax_documents d LEFT JOIN tax_document_corrections c ON c.tax_document_id = d.id;
DROP TABLE tax_document_numbers, tax_invoice_file_documents, tax_invoice_files, tax_invoice_details, tax_product_codes, tax_unit_codes, tax_buyer_details;
DELETE FROM tax_export_schemas WHERE export_kind = 'CORETAX_TAX_INVOICE';
ALTER TABLE tax_export_schemas DROP COLUMN vat_rate, DROP COLUMN created_by, DROP CONSTRAINT tax_export_schemas_export_kind_check;
ALTER TABLE tax_export_schemas ADD CONSTRAINT tax_export_schemas_export_kind_check CHECK (export_kind IN ('CORETAX_OUTPUT_VAT', 'CORETAX_WITHHOLDING'));
ALTER TABLE company_tax_identities DROP COLUMN transaction_code, DROP COLUMN coretax_numbers;
