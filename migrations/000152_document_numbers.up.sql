-- Document numbers were counted per company but unique across the installation,
-- so the first order, delivery or return of a month failed in every company but
-- one. Others were MAX+1 or COUNT+1 without a lock, cut off after 9999, or a
-- timestamp. One function now counts in document_sequences, whose row stays
-- locked until the document is stored, and a number is unique in its company.
--
-- Read-only pre-check: the index builds need no number to occur twice within
-- one company, which the constraints they replace already guarantee. This lists
-- requests, orders and receipts without a company, which share one series:
--
--   SELECT 'prs', COUNT(*) FROM prs WHERE company_id IS NULL
--   UNION ALL SELECT 'pos', COUNT(*) FROM pos WHERE company_id IS NULL
--   UNION ALL SELECT 'grns', COUNT(*) FROM grns WHERE company_id IS NULL;
--
-- Locks: each ALTER TABLE takes an exclusive lock for one index build. The
-- previous release keeps working: the functions it calls stay, with their names.

ALTER TABLE sales_orders DROP CONSTRAINT sales_orders_doc_number_key,
    ADD CONSTRAINT sales_orders_company_number_key UNIQUE (company_id, doc_number);
ALTER TABLE quotations DROP CONSTRAINT quotations_doc_number_key,
    ADD CONSTRAINT quotations_company_number_key UNIQUE (company_id, doc_number);
ALTER TABLE delivery_orders DROP CONSTRAINT delivery_orders_doc_number_key,
    ADD CONSTRAINT delivery_orders_company_number_key UNIQUE (company_id, doc_number);
ALTER TABLE return_delivery_orders DROP CONSTRAINT return_delivery_orders_number_key,
    ADD CONSTRAINT return_delivery_orders_company_number_key UNIQUE (company_id, number);
ALTER TABLE goods_return_grns DROP CONSTRAINT goods_return_grns_number_key,
    ADD CONSTRAINT goods_return_grns_company_number_key UNIQUE (company_id, number);
ALTER TABLE prs DROP CONSTRAINT prs_number_key,
    ADD CONSTRAINT prs_company_number_key UNIQUE NULLS NOT DISTINCT (company_id, number);
ALTER TABLE pos DROP CONSTRAINT pos_number_key,
    ADD CONSTRAINT pos_company_number_key UNIQUE NULLS NOT DISTINCT (company_id, number);
ALTER TABLE grns DROP CONSTRAINT grns_number_key,
    ADD CONSTRAINT grns_company_number_key UNIQUE NULLS NOT DISTINCT (company_id, number);

-- next_document_number returns <series>-<period>-<number> for the next document
-- of a series, and skips what somebody typed by hand. Without a company the
-- series is the installation's, for tables that name no company. The number
-- grows past p_digits instead of being cut.
CREATE FUNCTION next_document_number(p_table regclass, p_column text, p_company bigint, p_series text, p_period text, p_digits int)
RETURNS text LANGUAGE plpgsql AS $$
DECLARE
    v_seq    bigint;
    v_number text;
    v_taken  boolean;
BEGIN
    LOOP
        INSERT INTO document_sequences (company_id, doc_type, period, seq)
        VALUES (COALESCE(p_company, 0), p_series, p_period, 1)
        ON CONFLICT (company_id, doc_type, period) DO UPDATE SET seq = document_sequences.seq + 1
        RETURNING seq INTO v_seq;
        v_number := p_series || '-' || p_period || '-' || LPAD(v_seq::text, GREATEST(p_digits, LENGTH(v_seq::text)), '0');
        EXECUTE format('SELECT EXISTS (SELECT 1 FROM %s WHERE %I = $1%s)', p_table, p_column,
            CASE WHEN p_company IS NULL THEN '' ELSE ' AND company_id = $2' END)
            INTO v_taken USING v_number, p_company;
        IF NOT v_taken THEN
            RETURN v_number;
        END IF;
    END LOOP;
END;
$$;

CREATE OR REPLACE FUNCTION generate_delivery_order_number(p_company_id bigint, p_date date) RETURNS text LANGUAGE sql AS $$
    SELECT next_document_number('delivery_orders', 'doc_number', p_company_id, 'DO', TO_CHAR(p_date, 'YYYYMM'), 5);
$$;
CREATE OR REPLACE FUNCTION generate_return_delivery_order_number(p_company_id bigint, p_date date) RETURNS text LANGUAGE sql AS $$
    SELECT next_document_number('return_delivery_orders', 'number', p_company_id, 'RDO', TO_CHAR(p_date, 'YYYYMM'), 5);
$$;
CREATE OR REPLACE FUNCTION generate_goods_return_grn_number() RETURNS text LANGUAGE sql AS $$
    SELECT next_document_number('goods_return_grns', 'number', NULL, 'GRN-RET', TO_CHAR(NOW(), 'YYMM'), 5);
$$;
CREATE OR REPLACE FUNCTION generate_ar_invoice_number() RETURNS text LANGUAGE sql AS $$
    SELECT next_document_number('ar_invoices', 'number', NULL, 'INV', TO_CHAR(NOW(), 'YYMM'), 5);
$$;
CREATE OR REPLACE FUNCTION generate_ar_payment_number() RETURNS text LANGUAGE sql AS $$
    SELECT next_document_number('ar_payments', 'number', NULL, 'PAY', TO_CHAR(NOW(), 'YYMM'), 5);
$$;
CREATE OR REPLACE FUNCTION generate_ar_credit_note_number() RETURNS text LANGUAGE sql AS $$
    SELECT next_document_number('ar_credit_notes', 'number', NULL, 'CN', TO_CHAR(NOW(), 'YYMM'), 5);
$$;
CREATE OR REPLACE FUNCTION generate_ap_debit_note_number() RETURNS text LANGUAGE sql AS $$
    SELECT next_document_number('ap_debit_notes', 'number', NULL, 'DN', TO_CHAR(NOW(), 'YYMM'), 5);
$$;

-- Continue where the existing documents stopped, so that the function does not
-- have to step over them one by one.
INSERT INTO document_sequences (company_id, doc_type, period, seq)
SELECT company, series, SUBSTRING(rest FROM '^\d+'), MAX(SUBSTRING(rest FROM '\d+$')::bigint)
FROM (
    SELECT company_id AS company, 'DO' AS series, SUBSTRING(doc_number FROM '^DO-(\d{6}-\d{1,9})$') AS rest FROM delivery_orders
    UNION ALL SELECT company_id, 'RDO', SUBSTRING(number FROM '^RDO-(\d{6}-\d{1,9})$') FROM return_delivery_orders
    UNION ALL SELECT 0, 'GRN-RET', SUBSTRING(number FROM '^GRN-RET-(\d{4}-\d{1,9})$') FROM goods_return_grns
    UNION ALL SELECT 0, 'INV', SUBSTRING(number FROM '^INV-(\d{4}-\d{1,9})$') FROM ar_invoices
    UNION ALL SELECT 0, 'PAY', SUBSTRING(number FROM '^PAY-(\d{4}-\d{1,9})$') FROM ar_payments
    UNION ALL SELECT 0, 'CN', SUBSTRING(number FROM '^CN-(\d{4}-\d{1,9})$') FROM ar_credit_notes
    UNION ALL SELECT 0, 'DN', SUBSTRING(number FROM '^DN-(\d{4}-\d{1,9})$') FROM ap_debit_notes
    UNION ALL SELECT company_id, 'WO', SUBSTRING(number FROM '^WO-(\d{4}-\d{1,9})$') FROM work_orders
) AS existing
WHERE rest IS NOT NULL
GROUP BY company, series, SUBSTRING(rest FROM '^\d+')
ON CONFLICT (company_id, doc_type, period) DO UPDATE SET seq = GREATEST(document_sequences.seq, EXCLUDED.seq);
