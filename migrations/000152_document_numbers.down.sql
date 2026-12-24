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

DROP FUNCTION next_document_number(regclass, text, bigint, text, text, int, text);

-- document_sequences keeps its rows, and a later upgrade continues from them.
-- The earlier release reads only the series of sales orders and quotations, by
-- the year in four digits.
INSERT INTO document_sequences (company_id, doc_type, period, seq)
SELECT company_id, doc_type, '20' || period, seq FROM document_sequences WHERE doc_type IN ('SO', 'QT') AND period ~ '^\d{4}$'
ON CONFLICT (company_id, doc_type, period) DO UPDATE SET seq = GREATEST(document_sequences.seq, EXCLUDED.seq);
