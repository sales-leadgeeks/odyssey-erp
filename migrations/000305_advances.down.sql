SET lock_timeout='5s';
-- The earlier release would not find these payments anywhere, and the ledger would have money of nobody.
DO $$ BEGIN
    IF EXISTS (SELECT 1 FROM ar_payments WHERE advance_account_id IS NOT NULL) OR EXISTS (SELECT 1 FROM ap_payments WHERE advance_account_id IS NOT NULL) THEN
        RAISE EXCEPTION 'there are advances of customers or to suppliers (advance_account_id), which the earlier release does not know';
    END IF;
    IF EXISTS (SELECT 1 FROM fx_revaluation_lines WHERE kind IN ('AR_ADVANCE','AP_ADVANCE')) THEN
        RAISE EXCEPTION 'advances have been revalued, which the earlier release cannot show';
    END IF;
END $$;
DELETE FROM role_permissions WHERE permission_id IN (SELECT id FROM permissions WHERE name='finance.ap.advance');
DELETE FROM permissions WHERE name='finance.ap.advance';
DROP FUNCTION invoice_of_order(TEXT,BIGINT,BIGINT);
DROP TABLE opening_advances, company_advance_settings;
ALTER TABLE fx_revaluation_lines DROP CONSTRAINT fx_revaluation_lines_kind_check,
    ADD CONSTRAINT fx_revaluation_lines_kind_check CHECK (kind IN ('AR_INVOICE','AP_INVOICE','AR_CREDIT','AP_CREDIT','BANK'));
ALTER TABLE fx_revaluation_runs DROP COLUMN advances;
DROP FUNCTION unused_money(DATE);
CREATE FUNCTION unused_money(as_of DATE) RETURNS TABLE (side TEXT, payment_id BIGINT, company_id BIGINT, party_id BIGINT, currency TEXT, rate NUMERIC, amount NUMERIC)
LANGUAGE sql STABLE AS $$
    SELECT 'ar'::text, p.id, c.company_id, c.id, COALESCE(p.currency, i.currency)::text, COALESCE(NULLIF(p.fx_rate, 0), 1),
        SUM(r.amount - COALESCE((SELECT SUM(a.amount) FROM ar_payment_allocations a JOIN ar_invoices n ON n.id = a.ar_invoice_id WHERE a.ar_payment_id = r.id AND GREATEST(COALESCE(a.applied_on, r.paid_at::date), n.posted_at::date) <= $1), 0))
    FROM ar_payments r JOIN ar_payments p ON p.id = COALESCE(r.refunds_id, r.reverses_id, r.id)
    JOIN ar_invoices i ON i.id = COALESCE(p.ar_invoice_id, (SELECT MIN(a.ar_invoice_id) FROM ar_payment_allocations a WHERE a.ar_payment_id = p.id)) JOIN customers c ON c.id = i.customer_id
    WHERE r.paid_at::date <= $1 AND (r.refunds_id IS NOT NULL OR r.on_account OR EXISTS (SELECT 1 FROM ar_payment_allocations a WHERE a.ar_payment_id = r.id))
    GROUP BY p.id, i.id, c.id
    UNION ALL
    SELECT 'ap'::text, p.id, COALESCE(i.company_id, s.company_id), s.id, COALESCE(p.currency, i.currency)::text, COALESCE(NULLIF(p.fx_rate, 0), 1),
        SUM(r.amount - COALESCE((SELECT SUM(a.amount - a.withheld) FROM ap_payment_allocations a JOIN ap_invoices n ON n.id = a.ap_invoice_id WHERE a.ap_payment_id = r.id AND GREATEST(COALESCE(a.applied_on, r.paid_at), n.posted_at::date) <= $1), 0))
    FROM ap_payments r JOIN ap_payments p ON p.id = COALESCE(r.refunds_id, r.reverses_id, r.id)
    JOIN ap_invoices i ON i.id = COALESCE(p.ap_invoice_id, (SELECT MIN(a.ap_invoice_id) FROM ap_payment_allocations a WHERE a.ap_payment_id = p.id)) JOIN suppliers s ON s.id = i.supplier_id
    WHERE r.paid_at <= $1 AND (r.refunds_id IS NOT NULL OR EXISTS (SELECT 1 FROM ap_payment_allocations a WHERE a.ap_payment_id = r.id))
    GROUP BY p.id, i.id, s.id
$$;
DROP VIEW payment_credits;
CREATE VIEW payment_credits AS
SELECT 'ar' AS side, p.id, p.number, i.customer_id AS party_id, c.name AS party, c.company_id, COALESCE(p.currency, i.currency)::text AS currency, p.paid_at::date AS paid_at,
    p.amount - COALESCE(a.used, 0) + COALESCE(k.amount, 0) AS open,
    p.number LIKE 'PAY-ONL-%' AS by_provider
FROM ar_payments p
LEFT JOIN (SELECT ar_payment_id AS id, SUM(amount) AS used, MIN(ar_invoice_id) AS invoice_id FROM ar_payment_allocations GROUP BY ar_payment_id) a ON a.id = p.id
LEFT JOIN (SELECT refunds_id AS id, SUM(amount) AS amount FROM ar_payments WHERE refunds_id IS NOT NULL GROUP BY refunds_id) k ON k.id = p.id
JOIN ar_invoices i ON i.id = COALESCE(a.invoice_id, p.ar_invoice_id) JOIN customers c ON c.id = i.customer_id
WHERE (a.id IS NOT NULL OR p.on_account) AND p.refunds_id IS NULL AND p.reverses_id IS NULL AND NOT EXISTS (SELECT 1 FROM ar_payments r WHERE r.reverses_id = p.id)
UNION ALL
SELECT 'ap', p.id, p.number, i.supplier_id, s.name, COALESCE(i.company_id, s.company_id), COALESCE(p.currency, i.currency)::text, p.paid_at,
    p.amount - a.used + COALESCE(k.amount, 0),
    EXISTS (SELECT 1 FROM payment_settlement_effect_links l WHERE l.entity_type = 'ap_payment' AND l.entity_id = p.id::text)
FROM ap_payments p
JOIN (SELECT ap_payment_id AS id, SUM(amount - withheld) AS used, MIN(ap_invoice_id) AS invoice_id FROM ap_payment_allocations GROUP BY ap_payment_id) a ON a.id = p.id
LEFT JOIN (SELECT refunds_id AS id, SUM(amount) AS amount FROM ap_payments WHERE refunds_id IS NOT NULL GROUP BY refunds_id) k ON k.id = p.id
JOIN ap_invoices i ON i.id = a.invoice_id JOIN suppliers s ON s.id = i.supplier_id
WHERE p.refunds_id IS NULL AND p.reverses_id IS NULL AND NOT EXISTS (SELECT 1 FROM ap_payments r WHERE r.reverses_id = p.id);
DROP TRIGGER company_of_ar_payment ON ar_payments;
CREATE OR REPLACE FUNCTION company_of_receivable() RETURNS TRIGGER LANGUAGE plpgsql AS $$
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
CREATE TRIGGER company_of_ar_payment BEFORE INSERT OR UPDATE OF company_id, ar_invoice_id ON ar_payments FOR EACH ROW EXECUTE FUNCTION company_of_receivable();
DROP TRIGGER announce ON ar_payments;
CREATE TRIGGER announce AFTER INSERT ON ar_payments FOR EACH ROW EXECUTE FUNCTION announce_event('payment');
DROP TRIGGER announce ON ap_payments;
CREATE TRIGGER announce AFTER INSERT ON ap_payments FOR EACH ROW EXECUTE FUNCTION announce_event('supplier_payment');
ALTER TABLE ar_payments DROP CONSTRAINT ar_payments_of_whom, DROP COLUMN customer_id, DROP COLUMN advance_account_id, DROP COLUMN sales_order_id, DROP COLUMN opening_id,
    ALTER COLUMN ar_invoice_id SET NOT NULL;
ALTER TABLE ap_payments DROP CONSTRAINT ap_payments_of_whom, DROP COLUMN advance_account_id, DROP COLUMN purchase_order_id, DROP COLUMN opening_id;
ALTER TABLE sales_orders DROP CONSTRAINT uq_sales_orders_company_id;
RESET lock_timeout;
