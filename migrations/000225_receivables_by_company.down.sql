-- Fails when two companies use the same number by now: the earlier release cannot have both. The pre-check:
--   SELECT number, ARRAY_AGG(company_id) FROM ar_invoices GROUP BY 1 HAVING COUNT(*) > 1;  -- and the same for the other five
--   SELECT supplier_id, supplier_document_number FROM ap_invoices WHERE supplier_document_number IS NOT NULL AND status <> 'VOID' GROUP BY 1, 2 HAVING COUNT(*) > 1;
DELETE FROM document_sequences WHERE company_id <> 0 AND doc_type IN ('INV', 'PAY', 'CN', 'BILL', 'APPAY', 'DN');
CREATE FUNCTION generate_ar_invoice_number() RETURNS TEXT LANGUAGE sql AS $$ SELECT next_document_number('ar_invoices', 'number', NULL, 'INV', TO_CHAR(NOW(), 'YYMM'), 5); $$;
CREATE FUNCTION generate_ar_payment_number() RETURNS TEXT LANGUAGE sql AS $$ SELECT next_document_number('ar_payments', 'number', NULL, 'PAY', TO_CHAR(NOW(), 'YYMM'), 5); $$;
CREATE FUNCTION generate_ar_credit_note_number() RETURNS TEXT LANGUAGE sql AS $$ SELECT next_document_number('ar_credit_notes', 'number', NULL, 'CN', TO_CHAR(NOW(), 'YYMM'), 5); $$;
CREATE FUNCTION generate_ap_debit_note_number() RETURNS TEXT LANGUAGE sql AS $$ SELECT next_document_number('ap_debit_notes', 'number', NULL, 'DN', TO_CHAR(NOW(), 'YYMM'), 5); $$;
DROP TRIGGER company_of_ar_invoice ON ar_invoices;
ALTER TABLE ar_invoices DROP CONSTRAINT ar_invoices_number_company_key, ADD CONSTRAINT ar_invoices_number_key UNIQUE (number);
DROP TRIGGER company_of_ar_payment ON ar_payments;
ALTER TABLE ar_payments DROP CONSTRAINT ar_payments_number_company_key, ADD CONSTRAINT ar_payments_number_key UNIQUE (number);
DROP TRIGGER company_of_ar_credit_note ON ar_credit_notes;
ALTER TABLE ar_credit_notes DROP CONSTRAINT ar_credit_notes_number_company_key, ADD CONSTRAINT ar_credit_notes_number_key UNIQUE (number);
DROP TRIGGER company_of_ap_invoice ON ap_invoices;
ALTER TABLE ap_invoices DROP CONSTRAINT ap_invoices_number_company_key, ADD CONSTRAINT ap_invoices_number_key UNIQUE (number);
DROP TRIGGER company_of_ap_payment ON ap_payments;
ALTER TABLE ap_payments DROP CONSTRAINT ap_payments_number_company_key, ADD CONSTRAINT ap_payments_number_key UNIQUE (number);
DROP TRIGGER company_of_ap_debit_note ON ap_debit_notes;
ALTER TABLE ap_debit_notes DROP CONSTRAINT ap_debit_notes_number_company_key, ADD CONSTRAINT ap_debit_notes_number_key UNIQUE (number);
DROP FUNCTION company_of_receivable();
DROP FUNCTION company_of_payable();
ALTER TABLE ar_invoices DROP COLUMN company_id;
ALTER TABLE ar_payments DROP COLUMN company_id;
ALTER TABLE ar_credit_notes DROP COLUMN company_id;
ALTER TABLE ap_payments DROP COLUMN company_id;
ALTER TABLE ap_debit_notes DROP COLUMN company_id;
DROP INDEX idx_ap_invoices_supplier_doc;
CREATE UNIQUE INDEX idx_ap_invoices_supplier_doc ON ap_invoices (supplier_id, supplier_document_number) WHERE supplier_document_number IS NOT NULL AND status <> 'VOID';
