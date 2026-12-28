-- Money that a customer pays before there is an invoice, or that we pay a supplier: an advance, on an account of its own.
-- It is a payment that names no invoice but whom it is of and the account that has it; invoices use it up later, as they
-- use any money of a payment that settles nothing. That money and its views come from 000192, 000206 and 000215.
--
-- Nothing changes in existing data. Locks, until the migration ends, which is as long as it takes to read both tables of
-- payments and the lines of revaluations once for the checks, and to build an index of sales orders:
--   entirely: ar_payments, ap_payments, sales_orders, fx_revaluation_lines and fx_revaluation_runs;
--   against changes of rows, not against reading: customers, suppliers, accounts, pos, company_openings, companies and users.
-- After 5 seconds of waiting it gives up and has changed nothing; run "migrate force" with the version before and then the
-- migration again.
SET lock_timeout='5s';

ALTER TABLE sales_orders ADD CONSTRAINT uq_sales_orders_company_id UNIQUE (company_id,id);
-- advance_account_id says that a payment is an advance, and where the ledger has it: choosing another account later moves
-- nothing. Refunds and reversals of an advance have it as well.
ALTER TABLE ar_payments ALTER COLUMN ar_invoice_id DROP NOT NULL,
    ADD COLUMN customer_id BIGINT REFERENCES customers(id),
    ADD COLUMN advance_account_id BIGINT REFERENCES accounts(id),
    ADD COLUMN sales_order_id BIGINT,
    ADD COLUMN opening_id BIGINT,
    ADD CONSTRAINT ar_payments_order_fkey FOREIGN KEY (company_id,sales_order_id) REFERENCES sales_orders(company_id,id),
    ADD CONSTRAINT ar_payments_of_an_opening FOREIGN KEY (company_id,opening_id) REFERENCES company_openings(company_id,id),
    ADD CONSTRAINT ar_payments_of_whom CHECK (CASE WHEN advance_account_id IS NULL THEN ar_invoice_id IS NOT NULL AND customer_id IS NULL AND sales_order_id IS NULL AND opening_id IS NULL
        ELSE ar_invoice_id IS NULL AND customer_id IS NOT NULL AND currency IS NOT NULL AND base_amount IS NOT NULL AND fx_rate IS NOT NULL END);
ALTER TABLE ap_payments
    ADD COLUMN advance_account_id BIGINT REFERENCES accounts(id),
    ADD COLUMN purchase_order_id BIGINT,
    ADD COLUMN opening_id BIGINT,
    ADD CONSTRAINT ap_payments_order_fkey FOREIGN KEY (company_id,purchase_order_id) REFERENCES pos(company_id,id),
    ADD CONSTRAINT ap_payments_of_an_opening FOREIGN KEY (company_id,opening_id) REFERENCES company_openings(company_id,id),
    ADD CONSTRAINT ap_payments_of_whom CHECK (CASE WHEN advance_account_id IS NULL THEN purchase_order_id IS NULL AND opening_id IS NULL
        ELSE ap_invoice_id IS NULL AND supplier_id IS NOT NULL AND company_id IS NOT NULL AND currency IS NOT NULL AND base_amount IS NOT NULL AND fx_rate IS NOT NULL END);
CREATE INDEX idx_ar_payments_advance ON ar_payments(customer_id,company_id) WHERE advance_account_id IS NOT NULL;
CREATE INDEX idx_ap_payments_advance ON ap_payments(supplier_id,company_id) WHERE advance_account_id IS NOT NULL;
CREATE INDEX idx_ar_payments_order ON ar_payments(sales_order_id) WHERE sales_order_id IS NOT NULL;
CREATE INDEX idx_ap_payments_order ON ap_payments(purchase_order_id) WHERE purchase_order_id IS NOT NULL;

CREATE OR REPLACE FUNCTION company_of_receivable() RETURNS TRIGGER LANGUAGE plpgsql AS $$
BEGIN
    IF TG_TABLE_NAME = 'ar_payments' THEN
        IF NEW.ar_invoice_id IS NULL THEN
            SELECT company_id INTO NEW.company_id FROM customers WHERE id = NEW.customer_id;
        ELSE
            SELECT company_id INTO NEW.company_id FROM ar_invoices WHERE id = NEW.ar_invoice_id;
        END IF;
    ELSE
        SELECT company_id INTO NEW.company_id FROM customers WHERE id = NEW.customer_id;
    END IF;
    IF NEW.company_id IS NULL THEN
        RAISE EXCEPTION '% needs a company', TG_TABLE_NAME USING ERRCODE = 'not_null_violation', COLUMN = 'company_id', TABLE = TG_TABLE_NAME;
    END IF;
    RETURN NEW;
END $$;
DROP TRIGGER company_of_ar_payment ON ar_payments;
CREATE TRIGGER company_of_ar_payment BEFORE INSERT OR UPDATE OF company_id, ar_invoice_id, customer_id ON ar_payments FOR EACH ROW EXECUTE FUNCTION company_of_receivable();

-- An advance of the opening balances was paid long ago, and nobody is told that it was recorded now.
DROP TRIGGER announce ON ar_payments;
CREATE TRIGGER announce AFTER INSERT ON ar_payments FOR EACH ROW WHEN (NEW.opening_id IS NULL) EXECUTE FUNCTION announce_event('payment');
DROP TRIGGER announce ON ap_payments;
CREATE TRIGGER announce AFTER INSERT ON ap_payments FOR EACH ROW WHEN (NEW.opening_id IS NULL) EXECUTE FUNCTION announce_event('supplier_payment');

-- As before, and with advances: advance_account_id is empty for money that is on the account of receivables or payables.
CREATE OR REPLACE VIEW payment_credits AS
SELECT 'ar' AS side, p.id, p.number, c.id AS party_id, c.name AS party, c.company_id, COALESCE(p.currency, i.currency)::text AS currency, p.paid_at::date AS paid_at,
    p.amount - COALESCE(a.used, 0) + COALESCE(k.amount, 0) AS open,
    p.number LIKE 'PAY-ONL-%' AS by_provider, p.advance_account_id, p.sales_order_id AS order_id
FROM ar_payments p
LEFT JOIN (SELECT ar_payment_id AS id, SUM(amount) AS used, MIN(ar_invoice_id) AS invoice_id FROM ar_payment_allocations GROUP BY ar_payment_id) a ON a.id = p.id
LEFT JOIN (SELECT refunds_id AS id, SUM(amount) AS amount FROM ar_payments WHERE refunds_id IS NOT NULL GROUP BY refunds_id) k ON k.id = p.id
LEFT JOIN ar_invoices i ON i.id = COALESCE(a.invoice_id, p.ar_invoice_id) JOIN customers c ON c.id = COALESCE(p.customer_id, i.customer_id)
WHERE (a.id IS NOT NULL OR p.on_account OR p.advance_account_id IS NOT NULL) AND p.refunds_id IS NULL AND p.reverses_id IS NULL AND NOT EXISTS (SELECT 1 FROM ar_payments r WHERE r.reverses_id = p.id)
UNION ALL
SELECT 'ap', p.id, p.number, s.id, s.name, CASE WHEN p.advance_account_id IS NULL THEN COALESCE(i.company_id, s.company_id) ELSE p.company_id END, COALESCE(p.currency, i.currency)::text, p.paid_at,
    p.amount - COALESCE(a.used, 0) + COALESCE(k.amount, 0),
    EXISTS (SELECT 1 FROM payment_settlement_effect_links l WHERE l.entity_type = 'ap_payment' AND l.entity_id = p.id::text), p.advance_account_id, p.purchase_order_id
FROM ap_payments p
LEFT JOIN (SELECT ap_payment_id AS id, SUM(amount - withheld) AS used, MIN(ap_invoice_id) AS invoice_id FROM ap_payment_allocations GROUP BY ap_payment_id) a ON a.id = p.id
LEFT JOIN (SELECT refunds_id AS id, SUM(amount) AS amount FROM ap_payments WHERE refunds_id IS NOT NULL GROUP BY refunds_id) k ON k.id = p.id
LEFT JOIN ap_invoices i ON i.id = a.invoice_id JOIN suppliers s ON s.id = CASE WHEN p.advance_account_id IS NULL THEN i.supplier_id ELSE p.supplier_id END
WHERE (a.id IS NOT NULL OR p.advance_account_id IS NOT NULL) AND p.refunds_id IS NULL AND p.reverses_id IS NULL AND NOT EXISTS (SELECT 1 FROM ap_payments r WHERE r.reverses_id = p.id);

-- As before, and with advances, whose account of the ledger is advance_account_id.
DROP FUNCTION unused_money(DATE);
CREATE FUNCTION unused_money(as_of DATE) RETURNS TABLE (side TEXT, payment_id BIGINT, company_id BIGINT, party_id BIGINT, currency TEXT, rate NUMERIC, amount NUMERIC, advance_account_id BIGINT)
LANGUAGE sql STABLE AS $$
    SELECT 'ar'::text, p.id, c.company_id, c.id, COALESCE(p.currency, i.currency)::text, COALESCE(NULLIF(p.fx_rate, 0), 1),
        SUM(r.amount - COALESCE((SELECT SUM(a.amount) FROM ar_payment_allocations a JOIN ar_invoices n ON n.id = a.ar_invoice_id WHERE a.ar_payment_id = r.id AND GREATEST(COALESCE(a.applied_on, r.paid_at::date), n.posted_at::date) <= $1), 0)),
        p.advance_account_id
    FROM ar_payments r JOIN ar_payments p ON p.id = COALESCE(r.refunds_id, r.reverses_id, r.id)
    LEFT JOIN ar_invoices i ON i.id = COALESCE(p.ar_invoice_id, (SELECT MIN(a.ar_invoice_id) FROM ar_payment_allocations a WHERE a.ar_payment_id = p.id)) JOIN customers c ON c.id = COALESCE(p.customer_id, i.customer_id)
    WHERE r.paid_at::date <= $1 AND (r.refunds_id IS NOT NULL OR r.on_account OR p.advance_account_id IS NOT NULL OR EXISTS (SELECT 1 FROM ar_payment_allocations a WHERE a.ar_payment_id = r.id))
    GROUP BY p.id, i.id, c.id
    UNION ALL
    SELECT 'ap'::text, p.id, CASE WHEN p.advance_account_id IS NULL THEN COALESCE(i.company_id, s.company_id) ELSE p.company_id END, s.id, COALESCE(p.currency, i.currency)::text, COALESCE(NULLIF(p.fx_rate, 0), 1),
        SUM(r.amount - COALESCE((SELECT SUM(a.amount - a.withheld) FROM ap_payment_allocations a JOIN ap_invoices n ON n.id = a.ap_invoice_id WHERE a.ap_payment_id = r.id AND GREATEST(COALESCE(a.applied_on, r.paid_at), n.posted_at::date) <= $1), 0)),
        p.advance_account_id
    FROM ap_payments r JOIN ap_payments p ON p.id = COALESCE(r.refunds_id, r.reverses_id, r.id)
    LEFT JOIN ap_invoices i ON i.id = COALESCE(p.ap_invoice_id, (SELECT MIN(a.ap_invoice_id) FROM ap_payment_allocations a WHERE a.ap_payment_id = p.id)) JOIN suppliers s ON s.id = CASE WHEN p.advance_account_id IS NULL THEN i.supplier_id ELSE p.supplier_id END
    WHERE r.paid_at <= $1 AND (r.refunds_id IS NOT NULL OR p.advance_account_id IS NOT NULL OR EXISTS (SELECT 1 FROM ap_payment_allocations a WHERE a.ap_payment_id = r.id))
    GROUP BY p.id, i.id, s.id
$$;

-- Whether an invoice of a customer (ar) or a supplier (ap) is for an order, by itself or through a delivery or receipt of it.
CREATE FUNCTION invoice_of_order(side TEXT, invoice BIGINT, for_order BIGINT) RETURNS BOOLEAN LANGUAGE sql STABLE AS $$
    SELECT CASE $1 WHEN 'ar' THEN EXISTS (SELECT 1 FROM ar_invoices i LEFT JOIN delivery_orders d ON d.id=i.delivery_order_id WHERE i.id=$2 AND $3 IN (i.so_id,d.sales_order_id))
        ELSE EXISTS (SELECT 1 FROM ap_invoices i LEFT JOIN grns g ON g.id=i.grn_id WHERE i.id=$2 AND $3 IN (i.po_id,g.po_id))
            OR EXISTS (SELECT 1 FROM ap_invoice_lines l LEFT JOIN po_lines o ON o.id=l.po_line_id LEFT JOIN grn_lines r ON r.id=l.grn_line_id LEFT JOIN grns g ON g.id=r.grn_id WHERE l.ap_invoice_id=$2 AND $3 IN (o.po_id,g.po_id)) END
$$;

-- What a company's accountant chooses about advances. A company without a row keeps them at the rate at which they came.
CREATE TABLE company_advance_settings (
    company_id BIGINT PRIMARY KEY REFERENCES companies(id) ON DELETE CASCADE,
    revalued   BOOLEAN NOT NULL DEFAULT FALSE,                         -- at the end of a month, like what is open
    changed_by BIGINT NOT NULL REFERENCES users(id),
    changed_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
ALTER TABLE fx_revaluation_lines DROP CONSTRAINT fx_revaluation_lines_kind_check,
    ADD CONSTRAINT fx_revaluation_lines_kind_check CHECK (kind IN ('AR_INVOICE','AP_INVOICE','AR_CREDIT','AP_CREDIT','BANK','AR_ADVANCE','AP_ADVANCE')) NOT VALID;
ALTER TABLE fx_revaluation_lines VALIDATE CONSTRAINT fx_revaluation_lines_kind_check;
ALTER TABLE fx_revaluation_runs ADD COLUMN advances BOOLEAN NOT NULL DEFAULT FALSE; -- what the company had chosen then

-- Advances that were open on the day of the opening balances.
CREATE TABLE opening_advances (
    id          BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    opening_id  BIGINT NOT NULL,
    company_id  BIGINT NOT NULL,
    side        TEXT NOT NULL CHECK (side IN ('ar','ap')),
    customer_id BIGINT REFERENCES customers(id),
    supplier_id BIGINT REFERENCES suppliers(id),
    number      TEXT NOT NULL CHECK (number<>'' AND LENGTH(number)<=100),
    paid_on     DATE NOT NULL,
    currency    CHAR(3) NOT NULL,
    rate        NUMERIC(20,10) NOT NULL CHECK (rate>0),                -- at which the old books have it
    amount      NUMERIC(14,2) NOT NULL CHECK (amount>0),               -- not used yet, in its currency
    base_amount NUMERIC(14,2) NOT NULL CHECK (base_amount>0),          -- the same in that of the company
    CHECK ((side='ar')=(customer_id IS NOT NULL) AND (side='ap')=(supplier_id IS NOT NULL)),
    UNIQUE (opening_id,side,number),
    FOREIGN KEY (company_id,opening_id) REFERENCES company_openings(company_id,id) ON DELETE CASCADE
);
SELECT keep_numbers_finite('opening_advances');
CREATE INDEX idx_ar_payments_opening ON ar_payments(opening_id) WHERE opening_id IS NOT NULL;
CREATE INDEX idx_ap_payments_opening ON ap_payments(opening_id) WHERE opening_id IS NOT NULL;

INSERT INTO permissions (name,description) VALUES ('finance.ap.advance','Pay suppliers in advance, without an invoice') ON CONFLICT (name) DO NOTHING;
INSERT INTO role_permissions (role_id,permission_id)
SELECT r.id,p.id FROM roles r CROSS JOIN permissions p WHERE LOWER(TRIM(r.name)) IN ('admin','administrator') AND p.name='finance.ap.advance'
ON CONFLICT DO NOTHING;
RESET lock_timeout;
