-- VAT on advances: a company says from which day a tax invoice is due when a customer pays before there is an invoice, or
-- that suppliers give one for our advances. The advance then has a VAT of its own, which goes back as invoices use it.
--
-- Nothing changes in existing data, and new columns rewrite nothing. Locks, until the migration ends, which is as long as it
-- takes to read the tables of payments, allocations, tax documents and the list of what tax has to record once for the checks:
--   entirely: ar_payments, ap_payments, ar_payment_allocations, ap_payment_allocations, tax_documents, tax_capture_outbox,
--     opening_advances and company_advance_settings;
--   against changes of rows, not against reading: accounts, companies, users, ar_invoices and ap_invoices.
-- After 5 seconds of waiting it gives up and has changed nothing; run "migrate force" with the version before and then the
-- migration again.
SET lock_timeout='5s';

-- Empty is never, as before.
ALTER TABLE company_advance_settings ADD COLUMN customer_vat_from DATE, ADD COLUMN supplier_vat_from DATE;

-- vat is the part of an amount that is VAT, in the currency of the payment and with the sign of the amount, and vat_base the
-- same in whole rupiah, as the tax records and the ledger have it. The rest of an advance is on its account; this part is on
-- vat_account_id. An allocation has what its use of an advance has given back. tax_number is on the tax invoice of a supplier.
ALTER TABLE ar_payments ADD COLUMN vat NUMERIC(14,2) NOT NULL DEFAULT 0, ADD COLUMN vat_base NUMERIC(14,2) NOT NULL DEFAULT 0, ADD COLUMN vat_account_id BIGINT REFERENCES accounts(id),
    ADD CONSTRAINT ar_payments_vat CHECK (vat=0 AND vat_base=0 AND vat_account_id IS NULL OR advance_account_id IS NOT NULL AND vat_account_id IS NOT NULL AND SIGN(vat)*SIGN(amount)>=0 AND SIGN(vat_base)*SIGN(amount)>=0 AND ABS(vat)<ABS(amount) AND ABS(vat_base)<ABS(base_amount) AND vat_base=ROUND(vat_base));
ALTER TABLE ap_payments ADD COLUMN vat NUMERIC(14,2) NOT NULL DEFAULT 0, ADD COLUMN vat_base NUMERIC(14,2) NOT NULL DEFAULT 0, ADD COLUMN vat_account_id BIGINT REFERENCES accounts(id), ADD COLUMN tax_number TEXT NOT NULL DEFAULT '',
    ADD CONSTRAINT ap_payments_vat CHECK (vat=0 AND vat_base=0 AND vat_account_id IS NULL AND tax_number='' OR advance_account_id IS NOT NULL AND vat_account_id IS NOT NULL AND SIGN(vat)*SIGN(amount)>=0 AND SIGN(vat_base)*SIGN(amount)>=0 AND ABS(vat)<ABS(amount) AND ABS(vat_base)<ABS(base_amount) AND vat_base=ROUND(vat_base));
ALTER TABLE ar_payment_allocations ADD COLUMN vat NUMERIC(14,2) NOT NULL DEFAULT 0, ADD COLUMN vat_base NUMERIC(14,2) NOT NULL DEFAULT 0;
ALTER TABLE ap_payment_allocations ADD COLUMN vat NUMERIC(14,2) NOT NULL DEFAULT 0, ADD COLUMN vat_base NUMERIC(14,2) NOT NULL DEFAULT 0;
-- An advance of the old books has had its tax there; amount and base_amount are without it, as in the trial balance.
ALTER TABLE opening_advances ADD COLUMN vat NUMERIC(14,2) NOT NULL DEFAULT 0 CHECK (vat>=0);
SELECT keep_numbers_finite('ar_payments'), keep_numbers_finite('ap_payments'), keep_numbers_finite('ar_payment_allocations'), keep_numbers_finite('ap_payment_allocations'), keep_numbers_finite('opening_advances');

-- As before, and with the VAT that is left.
CREATE OR REPLACE VIEW payment_credits AS
SELECT 'ar' AS side, p.id, p.number, c.id AS party_id, c.name AS party, c.company_id, COALESCE(p.currency, i.currency)::text AS currency, p.paid_at::date AS paid_at,
    p.amount - COALESCE(a.used, 0) + COALESCE(k.amount, 0) AS open,
    p.number LIKE 'PAY-ONL-%' AS by_provider, p.advance_account_id, p.sales_order_id AS order_id,
    p.vat - COALESCE(a.vat, 0) + COALESCE(k.vat, 0) AS vat, p.vat_base - COALESCE(a.vat_base, 0) + COALESCE(k.vat_base, 0) AS vat_base
FROM ar_payments p
LEFT JOIN (SELECT ar_payment_id AS id, SUM(amount) AS used, SUM(vat) AS vat, SUM(vat_base) AS vat_base, MIN(ar_invoice_id) AS invoice_id FROM ar_payment_allocations GROUP BY ar_payment_id) a ON a.id = p.id
LEFT JOIN (SELECT refunds_id AS id, SUM(amount) AS amount, SUM(vat) AS vat, SUM(vat_base) AS vat_base FROM ar_payments WHERE refunds_id IS NOT NULL GROUP BY refunds_id) k ON k.id = p.id
LEFT JOIN ar_invoices i ON i.id = COALESCE(a.invoice_id, p.ar_invoice_id) JOIN customers c ON c.id = COALESCE(p.customer_id, i.customer_id)
WHERE (a.id IS NOT NULL OR p.on_account OR p.advance_account_id IS NOT NULL) AND p.refunds_id IS NULL AND p.reverses_id IS NULL AND NOT EXISTS (SELECT 1 FROM ar_payments r WHERE r.reverses_id = p.id)
UNION ALL
SELECT 'ap', p.id, p.number, s.id, s.name, CASE WHEN p.advance_account_id IS NULL THEN COALESCE(i.company_id, s.company_id) ELSE p.company_id END, COALESCE(p.currency, i.currency)::text, p.paid_at,
    p.amount - COALESCE(a.used, 0) + COALESCE(k.amount, 0),
    EXISTS (SELECT 1 FROM payment_settlement_effect_links l WHERE l.entity_type = 'ap_payment' AND l.entity_id = p.id::text), p.advance_account_id, p.purchase_order_id,
    p.vat - COALESCE(a.vat, 0) + COALESCE(k.vat, 0), p.vat_base - COALESCE(a.vat_base, 0) + COALESCE(k.vat_base, 0)
FROM ap_payments p
LEFT JOIN (SELECT ap_payment_id AS id, SUM(amount - withheld) AS used, SUM(vat) AS vat, SUM(vat_base) AS vat_base, MIN(ap_invoice_id) AS invoice_id FROM ap_payment_allocations GROUP BY ap_payment_id) a ON a.id = p.id
LEFT JOIN (SELECT refunds_id AS id, SUM(amount) AS amount, SUM(vat) AS vat, SUM(vat_base) AS vat_base FROM ap_payments WHERE refunds_id IS NOT NULL GROUP BY refunds_id) k ON k.id = p.id
LEFT JOIN ap_invoices i ON i.id = a.invoice_id JOIN suppliers s ON s.id = CASE WHEN p.advance_account_id IS NULL THEN i.supplier_id ELSE p.supplier_id END
WHERE (a.id IS NOT NULL OR p.advance_account_id IS NOT NULL) AND p.refunds_id IS NULL AND p.reverses_id IS NULL AND NOT EXISTS (SELECT 1 FROM ap_payments r WHERE r.reverses_id = p.id);

DROP FUNCTION unused_money(DATE);
CREATE FUNCTION unused_money(as_of DATE) RETURNS TABLE (side TEXT, payment_id BIGINT, company_id BIGINT, party_id BIGINT, currency TEXT, rate NUMERIC, amount NUMERIC, advance_account_id BIGINT, vat NUMERIC, vat_base NUMERIC)
LANGUAGE sql STABLE AS $$
    SELECT 'ar'::text, p.id, c.company_id, c.id, COALESCE(p.currency, i.currency)::text, COALESCE(NULLIF(p.fx_rate, 0), 1),
        SUM(r.amount - COALESCE((SELECT SUM(a.amount) FROM ar_payment_allocations a JOIN ar_invoices n ON n.id = a.ar_invoice_id WHERE a.ar_payment_id = r.id AND GREATEST(COALESCE(a.applied_on, r.paid_at::date), n.posted_at::date) <= $1), 0)),
        p.advance_account_id,
        SUM(r.vat - COALESCE((SELECT SUM(a.vat) FROM ar_payment_allocations a JOIN ar_invoices n ON n.id = a.ar_invoice_id WHERE a.ar_payment_id = r.id AND GREATEST(COALESCE(a.applied_on, r.paid_at::date), n.posted_at::date) <= $1), 0)),
        SUM(r.vat_base - COALESCE((SELECT SUM(a.vat_base) FROM ar_payment_allocations a JOIN ar_invoices n ON n.id = a.ar_invoice_id WHERE a.ar_payment_id = r.id AND GREATEST(COALESCE(a.applied_on, r.paid_at::date), n.posted_at::date) <= $1), 0))
    FROM ar_payments r JOIN ar_payments p ON p.id = COALESCE(r.refunds_id, r.reverses_id, r.id)
    LEFT JOIN ar_invoices i ON i.id = COALESCE(p.ar_invoice_id, (SELECT MIN(a.ar_invoice_id) FROM ar_payment_allocations a WHERE a.ar_payment_id = p.id)) JOIN customers c ON c.id = COALESCE(p.customer_id, i.customer_id)
    WHERE r.paid_at::date <= $1 AND (r.refunds_id IS NOT NULL OR r.on_account OR p.advance_account_id IS NOT NULL OR EXISTS (SELECT 1 FROM ar_payment_allocations a WHERE a.ar_payment_id = r.id))
    GROUP BY p.id, i.id, c.id
    UNION ALL
    SELECT 'ap'::text, p.id, CASE WHEN p.advance_account_id IS NULL THEN COALESCE(i.company_id, s.company_id) ELSE p.company_id END, s.id, COALESCE(p.currency, i.currency)::text, COALESCE(NULLIF(p.fx_rate, 0), 1),
        SUM(r.amount - COALESCE((SELECT SUM(a.amount - a.withheld) FROM ap_payment_allocations a JOIN ap_invoices n ON n.id = a.ap_invoice_id WHERE a.ap_payment_id = r.id AND GREATEST(COALESCE(a.applied_on, r.paid_at), n.posted_at::date) <= $1), 0)),
        p.advance_account_id,
        SUM(r.vat - COALESCE((SELECT SUM(a.vat) FROM ap_payment_allocations a JOIN ap_invoices n ON n.id = a.ap_invoice_id WHERE a.ap_payment_id = r.id AND GREATEST(COALESCE(a.applied_on, r.paid_at), n.posted_at::date) <= $1), 0)),
        SUM(r.vat_base - COALESCE((SELECT SUM(a.vat_base) FROM ap_payment_allocations a JOIN ap_invoices n ON n.id = a.ap_invoice_id WHERE a.ap_payment_id = r.id AND GREATEST(COALESCE(a.applied_on, r.paid_at), n.posted_at::date) <= $1), 0))
    FROM ap_payments r JOIN ap_payments p ON p.id = COALESCE(r.refunds_id, r.reverses_id, r.id)
    LEFT JOIN ap_invoices i ON i.id = COALESCE(p.ap_invoice_id, (SELECT MIN(a.ap_invoice_id) FROM ap_payment_allocations a WHERE a.ap_payment_id = p.id)) JOIN suppliers s ON s.id = CASE WHEN p.advance_account_id IS NULL THEN i.supplier_id ELSE p.supplier_id END
    WHERE r.paid_at <= $1 AND (r.refunds_id IS NOT NULL OR p.advance_account_id IS NOT NULL OR EXISTS (SELECT 1 FROM ap_payment_allocations a WHERE a.ap_payment_id = r.id))
    GROUP BY p.id, i.id, s.id
$$;

-- Advances that an invoice in draft is to use when it is posted, so that the tax invoice can name them.
CREATE TABLE advance_plans (
    id            BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    company_id    BIGINT NOT NULL REFERENCES companies(id),
    ar_invoice_id BIGINT REFERENCES ar_invoices(id) ON DELETE CASCADE,
    ar_payment_id BIGINT REFERENCES ar_payments(id) ON DELETE CASCADE,
    ap_invoice_id BIGINT REFERENCES ap_invoices(id) ON DELETE CASCADE,
    ap_payment_id BIGINT REFERENCES ap_payments(id) ON DELETE CASCADE,
    amount        NUMERIC(14,2) NOT NULL CHECK (amount>0),
    note          TEXT NOT NULL DEFAULT '',
    created_by    BIGINT NOT NULL REFERENCES users(id),
    created_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CHECK (ar_invoice_id IS NOT NULL AND ar_payment_id IS NOT NULL AND ap_invoice_id IS NULL AND ap_payment_id IS NULL
        OR ap_invoice_id IS NOT NULL AND ap_payment_id IS NOT NULL AND ar_invoice_id IS NULL AND ar_payment_id IS NULL),
    UNIQUE (ar_invoice_id,ar_payment_id),
    UNIQUE (ap_invoice_id,ap_payment_id)
);
SELECT keep_numbers_finite('advance_plans');
CREATE INDEX advance_plans_ar_payment ON advance_plans(ar_payment_id) WHERE ar_payment_id IS NOT NULL;
CREATE INDEX advance_plans_ap_payment ON advance_plans(ap_payment_id) WHERE ap_payment_id IS NOT NULL;

-- AR_ADVANCE and AP_ADVANCE are payments with VAT, and what gives them back; the others are allocations that use it.
ALTER TABLE tax_documents DROP CONSTRAINT tax_documents_source_type_check,
    ADD CONSTRAINT tax_documents_source_type_check CHECK (source_type IN ('AR_INVOICE','AR_CREDIT_NOTE','AP_INVOICE','AP_DEBIT_NOTE','POS_TICKET','POS_REFUND','AR_ADVANCE','AR_ADVANCE_USE','AP_ADVANCE','AP_ADVANCE_USE'));
ALTER TABLE tax_capture_outbox DROP CONSTRAINT tax_capture_outbox_source_type_check,
    ADD CONSTRAINT tax_capture_outbox_source_type_check CHECK (source_type IN ('AR_INVOICE','AR_CREDIT_NOTE','AP_INVOICE','AP_DEBIT_NOTE','AP_PAYMENT','POS_TICKET','POS_REFUND','AR_ADVANCE','AR_ADVANCE_USE','AP_ADVANCE','AP_ADVANCE_USE'));
-- Somebody has replaced or cancelled a tax invoice at the tax office since its advances changed. vat is what it says of them now.
CREATE TABLE tax_invoice_replacements (
    id              BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    tax_document_id BIGINT NOT NULL REFERENCES tax_documents(id) ON DELETE RESTRICT,
    vat             BIGINT NOT NULL,
    replaced_by     BIGINT NOT NULL REFERENCES users(id),
    replaced_at     TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX tax_invoice_replacements_document ON tax_invoice_replacements(tax_document_id,id);
CREATE FUNCTION enqueue_advance_tax() RETURNS TRIGGER LANGUAGE plpgsql AS $$
BEGIN
    IF TG_TABLE_NAME IN ('ar_payments','ap_payments') THEN
        INSERT INTO tax_capture_outbox(source_type,source_id,actor_id) VALUES(TG_ARGV[0],NEW.id,NEW.created_by) ON CONFLICT(source_type,source_id) DO NOTHING;
    ELSIF TG_TABLE_NAME = 'ar_payment_allocations' THEN
        INSERT INTO tax_capture_outbox(source_type,source_id,actor_id) SELECT TG_ARGV[0],NEW.id,p.created_by FROM ar_payments p WHERE p.id=NEW.ar_payment_id ON CONFLICT(source_type,source_id) DO NOTHING;
    ELSE
        INSERT INTO tax_capture_outbox(source_type,source_id,actor_id) SELECT TG_ARGV[0],NEW.id,p.created_by FROM ap_payments p WHERE p.id=NEW.ap_payment_id ON CONFLICT(source_type,source_id) DO NOTHING;
    END IF;
    RETURN NULL;
END $$;
CREATE TRIGGER trg_ar_advance_tax AFTER INSERT ON ar_payments FOR EACH ROW WHEN (NEW.vat_base<>0 AND NEW.opening_id IS NULL) EXECUTE FUNCTION enqueue_advance_tax('AR_ADVANCE');
CREATE TRIGGER trg_ap_advance_tax AFTER INSERT ON ap_payments FOR EACH ROW WHEN (NEW.vat_base<>0 AND NEW.opening_id IS NULL) EXECUTE FUNCTION enqueue_advance_tax('AP_ADVANCE');
CREATE TRIGGER trg_ar_advance_use_tax AFTER INSERT ON ar_payment_allocations FOR EACH ROW WHEN (NEW.vat_base<>0) EXECUTE FUNCTION enqueue_advance_tax('AR_ADVANCE_USE');
CREATE TRIGGER trg_ap_advance_use_tax AFTER INSERT ON ap_payment_allocations FOR EACH ROW WHEN (NEW.vat_base<>0) EXECUTE FUNCTION enqueue_advance_tax('AP_ADVANCE_USE');
RESET lock_timeout;
