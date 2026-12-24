-- The earlier release needs a number to be unique across companies. Once two
-- companies have used the same one, this cannot go back; which document would
-- have to be renumbered is not for a migration to decide.
DO $$
DECLARE
    doubled TEXT;
BEGIN
    SELECT STRING_AGG(what, ', ' ORDER BY what) INTO doubled FROM (
        SELECT 'sales order ' || doc_number AS what FROM sales_orders GROUP BY doc_number HAVING COUNT(*) > 1
        UNION ALL SELECT 'quotation ' || doc_number FROM quotations GROUP BY doc_number HAVING COUNT(*) > 1
        UNION ALL SELECT 'delivery order ' || doc_number FROM delivery_orders GROUP BY doc_number HAVING COUNT(*) > 1
        UNION ALL SELECT 'delivery return ' || number FROM return_delivery_orders GROUP BY number HAVING COUNT(*) > 1
        UNION ALL SELECT 'goods return ' || number FROM goods_return_grns GROUP BY number HAVING COUNT(*) > 1
        UNION ALL SELECT 'purchase request ' || number FROM prs GROUP BY number HAVING COUNT(*) > 1
        UNION ALL SELECT 'purchase order ' || number FROM pos GROUP BY number HAVING COUNT(*) > 1
        UNION ALL SELECT 'goods receipt ' || number FROM grns GROUP BY number HAVING COUNT(*) > 1
    ) d;
    IF doubled IS NOT NULL THEN
        RAISE EXCEPTION 'numbers used by more than one company: %. Renumber all but one, run migrate force 152, then migrate down again', doubled;
    END IF;
END $$;

ALTER TABLE sales_orders DROP CONSTRAINT sales_orders_company_number_key, ADD CONSTRAINT sales_orders_doc_number_key UNIQUE (doc_number);
ALTER TABLE quotations DROP CONSTRAINT quotations_company_number_key, ADD CONSTRAINT quotations_doc_number_key UNIQUE (doc_number);
ALTER TABLE delivery_orders DROP CONSTRAINT delivery_orders_company_number_key, ADD CONSTRAINT delivery_orders_doc_number_key UNIQUE (doc_number);
ALTER TABLE return_delivery_orders DROP CONSTRAINT return_delivery_orders_company_number_key, ADD CONSTRAINT return_delivery_orders_number_key UNIQUE (number);
ALTER TABLE goods_return_grns DROP CONSTRAINT goods_return_grns_company_number_key, ADD CONSTRAINT goods_return_grns_number_key UNIQUE (number);
ALTER TABLE prs DROP CONSTRAINT prs_company_number_key, ADD CONSTRAINT prs_number_key UNIQUE (number);
ALTER TABLE pos DROP CONSTRAINT pos_company_number_key, ADD CONSTRAINT pos_number_key UNIQUE (number);
ALTER TABLE grns DROP CONSTRAINT grns_company_number_key, ADD CONSTRAINT grns_number_key UNIQUE (number);

CREATE OR REPLACE FUNCTION generate_delivery_order_number(p_company_id bigint, p_date date)
 RETURNS text
 LANGUAGE plpgsql
AS $$
DECLARE
    v_count INT;
    v_year_month TEXT;
    v_doc_number TEXT;
BEGIN
    v_year_month := TO_CHAR(p_date, 'YYYYMM');

    -- Count existing DOs in the same month
    SELECT COUNT(*) INTO v_count
    FROM delivery_orders
    WHERE company_id = p_company_id
      AND DATE_TRUNC('month', delivery_date) = DATE_TRUNC('month', p_date);

    v_doc_number := 'DO-' || v_year_month || '-' || LPAD((v_count + 1)::TEXT, 5, '0');

    RETURN v_doc_number;
END;
$$;

CREATE OR REPLACE FUNCTION generate_return_delivery_order_number(p_company_id bigint, p_date date)
 RETURNS text
 LANGUAGE plpgsql
AS $$
DECLARE
    v_count INT;
    v_year_month TEXT;
    v_doc_number TEXT;
BEGIN
    v_year_month := TO_CHAR(p_date, 'YYYYMM');

    SELECT COUNT(*) INTO v_count
    FROM return_delivery_orders
    WHERE company_id = p_company_id
      AND DATE_TRUNC('month', return_date) = DATE_TRUNC('month', p_date);

    v_doc_number := 'RDO-' || v_year_month || '-' || LPAD((v_count + 1)::TEXT, 5, '0');

    RETURN v_doc_number;
END;
$$;

CREATE OR REPLACE FUNCTION generate_goods_return_grn_number()
 RETURNS text
 LANGUAGE plpgsql
AS $$
DECLARE
    prefix TEXT := 'GRN-RET-' || TO_CHAR(NOW(), 'YYMM') || '-';
    seq INT;
BEGIN
    SELECT COALESCE(MAX(CAST(SUBSTRING(number FROM LENGTH(prefix)+1) AS INT)), 0) + 1
    INTO seq
    FROM goods_return_grns
    WHERE number LIKE prefix || '%';
    RETURN prefix || LPAD(seq::TEXT, 5, '0');
END;
$$;

CREATE OR REPLACE FUNCTION generate_ar_invoice_number()
 RETURNS text
 LANGUAGE plpgsql
AS $$
DECLARE
    prefix TEXT := 'INV-' || TO_CHAR(NOW(), 'YYMM') || '-';
    seq INT;
BEGIN
    SELECT COALESCE(MAX(CAST(SUBSTRING(number FROM LENGTH(prefix)+1) AS INT)), 0) + 1
    INTO seq
    FROM ar_invoices
    WHERE number LIKE prefix || '%';
    RETURN prefix || LPAD(seq::TEXT, 5, '0');
END;
$$;

CREATE OR REPLACE FUNCTION generate_ar_payment_number()
 RETURNS text
 LANGUAGE plpgsql
AS $$
DECLARE
    prefix TEXT := 'PAY-' || TO_CHAR(NOW(), 'YYMM') || '-';
    seq INT;
BEGIN
    SELECT COALESCE(MAX(CAST(SUBSTRING(number FROM LENGTH(prefix)+1) AS INT)), 0) + 1
    INTO seq
    FROM ar_payments
    WHERE number LIKE prefix || '%';
    RETURN prefix || LPAD(seq::TEXT, 5, '0');
END;
$$;

CREATE OR REPLACE FUNCTION generate_ar_credit_note_number()
 RETURNS text
 LANGUAGE plpgsql
AS $$
DECLARE
    prefix TEXT := 'CN-' || TO_CHAR(NOW(), 'YYMM') || '-';
    seq INT;
BEGIN
    SELECT COALESCE(MAX(CAST(SUBSTRING(number FROM LENGTH(prefix)+1) AS INT)), 0) + 1
    INTO seq
    FROM ar_credit_notes
    WHERE number LIKE prefix || '%';
    RETURN prefix || LPAD(seq::TEXT, 5, '0');
END;
$$;

CREATE OR REPLACE FUNCTION generate_ap_debit_note_number()
 RETURNS text
 LANGUAGE plpgsql
AS $$
DECLARE
    prefix TEXT := 'DN-' || TO_CHAR(NOW(), 'YYMM') || '-';
    seq INT;
BEGIN
    SELECT COALESCE(MAX(CAST(SUBSTRING(number FROM LENGTH(prefix)+1) AS INT)), 0) + 1
    INTO seq
    FROM ap_debit_notes
    WHERE number LIKE prefix || '%';
    RETURN prefix || LPAD(seq::TEXT, 5, '0');
END;
$$;

DROP FUNCTION next_document_number(regclass, text, bigint, text, text, int);

-- document_sequences keeps its rows: the earlier release does not read these
-- series, and a later upgrade continues from them.
