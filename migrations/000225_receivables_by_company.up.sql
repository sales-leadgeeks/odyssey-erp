-- Invoices, payments and notes of customers and suppliers name their company, and their numbers are unique in it. Until
-- now a number was unique in the installation: whoever typed one that another company had was refused, and learned
-- that it exists; and the gaps in the numbers of a company told how much business the others do.
--
-- Pre-check, records whose company cannot be found. They stay without one, which nobody sees:
--   SELECT 'ap_invoices', i.id FROM ap_invoices i JOIN suppliers s ON s.id = i.supplier_id WHERE COALESCE(i.company_id, s.company_id) IS NULL
--   UNION ALL SELECT 'ap_payments', p.id FROM ap_payments p LEFT JOIN suppliers s ON s.id = p.supplier_id
--     LEFT JOIN ap_invoices i ON i.id = COALESCE(p.ap_invoice_id, (SELECT MIN(a.ap_invoice_id) FROM ap_payment_allocations a WHERE a.ap_payment_id = p.id))
--     LEFT JOIN suppliers t ON t.id = i.supplier_id WHERE COALESCE(i.company_id, t.company_id, s.company_id) IS NULL;
-- The programs have to be stopped: the tables are locked while the company is filled in.

UPDATE ap_invoices i SET company_id = s.company_id FROM suppliers s WHERE s.id = i.supplier_id AND i.company_id IS NULL AND s.company_id IS NOT NULL;

ALTER TABLE ar_invoices ADD COLUMN company_id BIGINT REFERENCES companies(id);
ALTER TABLE ar_payments ADD COLUMN company_id BIGINT REFERENCES companies(id);
ALTER TABLE ar_credit_notes ADD COLUMN company_id BIGINT REFERENCES companies(id);
ALTER TABLE ap_payments ADD COLUMN company_id BIGINT REFERENCES companies(id);
ALTER TABLE ap_debit_notes ADD COLUMN company_id BIGINT REFERENCES companies(id);

UPDATE ar_invoices i SET company_id = c.company_id FROM customers c WHERE c.id = i.customer_id;
UPDATE ar_payments p SET company_id = i.company_id FROM ar_invoices i WHERE i.id = p.ar_invoice_id;
UPDATE ar_credit_notes n SET company_id = c.company_id FROM customers c WHERE c.id = n.customer_id;
UPDATE ap_payments p SET company_id = COALESCE(
    (SELECT i.company_id FROM ap_invoices i WHERE i.id = COALESCE(p.ap_invoice_id, (SELECT MIN(a.ap_invoice_id) FROM ap_payment_allocations a WHERE a.ap_payment_id = p.id))),
    (SELECT s.company_id FROM suppliers s WHERE s.id = p.supplier_id));
UPDATE ap_debit_notes n SET company_id = i.company_id FROM ap_invoices i WHERE i.id = n.ap_invoice_id;

-- The company follows from the customer, the invoice, or the payment that this one takes back. Only an invoice of a
-- supplier that all companies share, and a payment of several of those, have to say it themselves.
CREATE FUNCTION company_of_receivable() RETURNS TRIGGER LANGUAGE plpgsql AS $$
BEGIN
    IF TG_TABLE_NAME = 'ar_payments' THEN
        SELECT company_id INTO NEW.company_id FROM ar_invoices WHERE id = NEW.ar_invoice_id;
    ELSE
        SELECT company_id INTO NEW.company_id FROM customers WHERE id = NEW.customer_id;
    END IF;
    IF NEW.company_id IS NULL THEN
        RAISE EXCEPTION '% needs a company', TG_TABLE_NAME USING ERRCODE = 'not_null_violation', COLUMN = 'company_id', TABLE = TG_TABLE_NAME;
    END IF;
    RETURN NEW;
END $$;
CREATE FUNCTION company_of_payable() RETURNS TRIGGER LANGUAGE plpgsql AS $$
DECLARE
    known BIGINT;
BEGIN
    IF TG_TABLE_NAME <> 'ap_invoices' THEN
        SELECT company_id INTO known FROM ap_invoices WHERE id = NEW.ap_invoice_id;
    END IF;
    IF known IS NULL AND TG_TABLE_NAME = 'ap_payments' THEN
        SELECT company_id INTO known FROM ap_payments WHERE id = COALESCE(NEW.reverses_id, NEW.refunds_id);
    END IF;
    IF NEW.company_id <> known THEN
        RAISE EXCEPTION '% of company % belongs to company %', TG_TABLE_NAME, NEW.company_id, known USING ERRCODE = 'check_violation', TABLE = TG_TABLE_NAME;
    END IF;
    NEW.company_id := COALESCE(NEW.company_id, known, (SELECT company_id FROM suppliers WHERE id = NEW.supplier_id));
    IF NEW.company_id IS NULL THEN
        RAISE EXCEPTION '% needs a company', TG_TABLE_NAME USING ERRCODE = 'not_null_violation', COLUMN = 'company_id', TABLE = TG_TABLE_NAME;
    END IF;
    RETURN NEW;
END $$;
CREATE TRIGGER company_of_ar_invoice BEFORE INSERT OR UPDATE OF company_id, customer_id ON ar_invoices FOR EACH ROW EXECUTE FUNCTION company_of_receivable();
CREATE TRIGGER company_of_ar_payment BEFORE INSERT OR UPDATE OF company_id, ar_invoice_id ON ar_payments FOR EACH ROW EXECUTE FUNCTION company_of_receivable();
CREATE TRIGGER company_of_ar_credit_note BEFORE INSERT OR UPDATE OF company_id, customer_id ON ar_credit_notes FOR EACH ROW EXECUTE FUNCTION company_of_receivable();
CREATE TRIGGER company_of_ap_invoice BEFORE INSERT OR UPDATE OF company_id, supplier_id ON ap_invoices FOR EACH ROW EXECUTE FUNCTION company_of_payable();
CREATE TRIGGER company_of_ap_payment BEFORE INSERT OR UPDATE OF company_id, ap_invoice_id, supplier_id ON ap_payments FOR EACH ROW EXECUTE FUNCTION company_of_payable();
CREATE TRIGGER company_of_ap_debit_note BEFORE INSERT OR UPDATE OF company_id, ap_invoice_id ON ap_debit_notes FOR EACH ROW EXECUTE FUNCTION company_of_payable();

ALTER TABLE ar_invoices DROP CONSTRAINT ar_invoices_number_key, ADD CONSTRAINT ar_invoices_number_company_key UNIQUE NULLS NOT DISTINCT (number, company_id);
ALTER TABLE ar_payments DROP CONSTRAINT ar_payments_number_key, ADD CONSTRAINT ar_payments_number_company_key UNIQUE NULLS NOT DISTINCT (number, company_id);
ALTER TABLE ar_credit_notes DROP CONSTRAINT ar_credit_notes_number_key, ADD CONSTRAINT ar_credit_notes_number_company_key UNIQUE NULLS NOT DISTINCT (number, company_id);
ALTER TABLE ap_invoices DROP CONSTRAINT ap_invoices_number_key, ADD CONSTRAINT ap_invoices_number_company_key UNIQUE NULLS NOT DISTINCT (number, company_id);
ALTER TABLE ap_payments DROP CONSTRAINT ap_payments_number_key, ADD CONSTRAINT ap_payments_number_company_key UNIQUE NULLS NOT DISTINCT (number, company_id);
ALTER TABLE ap_debit_notes DROP CONSTRAINT ap_debit_notes_number_key, ADD CONSTRAINT ap_debit_notes_number_company_key UNIQUE NULLS NOT DISTINCT (number, company_id);
-- So are the numbers that a supplier gives its invoices: one that all companies share would tell who else buys there.
DROP INDEX idx_ap_invoices_supplier_doc;
CREATE UNIQUE INDEX idx_ap_invoices_supplier_doc ON ap_invoices (supplier_id, supplier_document_number, company_id) NULLS NOT DISTINCT WHERE supplier_document_number IS NOT NULL AND status <> 'VOID';
CREATE INDEX idx_ar_invoices_company ON ar_invoices(company_id, status);
CREATE INDEX idx_ar_payments_company ON ar_payments(company_id, paid_at);
CREATE INDEX idx_ar_credit_notes_company ON ar_credit_notes(company_id);
CREATE INDEX idx_ap_payments_company ON ap_payments(company_id, paid_at);
CREATE INDEX idx_ap_debit_notes_company ON ap_debit_notes(company_id);

-- Each company counts for itself. next_document_number leaves out what is taken.
DROP FUNCTION generate_ar_invoice_number();
DROP FUNCTION generate_ar_payment_number();
DROP FUNCTION generate_ar_credit_note_number();
DROP FUNCTION generate_ap_debit_note_number();
INSERT INTO document_sequences (company_id, doc_type, period, seq)
SELECT d.company_id, d.series, SUBSTRING(d.number FROM '-(\d{4})-'), MAX(SUBSTRING(d.number FROM '\d+$')::bigint) FROM (
    SELECT company_id, number, 'INV' AS series FROM ar_invoices UNION ALL SELECT company_id, number, 'PAY' FROM ar_payments UNION ALL SELECT company_id, number, 'CN' FROM ar_credit_notes
    UNION ALL SELECT company_id, number, 'BILL' FROM ap_invoices UNION ALL SELECT company_id, number, 'APPAY' FROM ap_payments UNION ALL SELECT company_id, number, 'DN' FROM ap_debit_notes
) d WHERE d.company_id IS NOT NULL AND d.number ~ ('^' || d.series || '-\d{4}-\d{1,9}$') GROUP BY 1, 2, 3
ON CONFLICT (company_id, doc_type, period) DO UPDATE SET seq = GREATEST(document_sequences.seq, EXCLUDED.seq);
