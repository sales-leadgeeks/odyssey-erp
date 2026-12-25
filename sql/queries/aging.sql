-- What is open at the end of a day, by how long it is overdue, in the currency of the
-- company at the rates of the invoices. What was settled after the day was open on it.

-- name: OpenReceivables :one
SELECT COALESCE(SUM(o.amount) FILTER (WHERE o.days <= 0), 0)::float8 AS not_due,
    COALESCE(SUM(o.amount) FILTER (WHERE o.days BETWEEN 1 AND 30), 0)::float8 AS days30,
    COALESCE(SUM(o.amount) FILTER (WHERE o.days BETWEEN 31 AND 60), 0)::float8 AS days60,
    COALESCE(SUM(o.amount) FILTER (WHERE o.days BETWEEN 61 AND 90), 0)::float8 AS days90,
    COALESCE(SUM(o.amount) FILTER (WHERE o.days > 90), 0)::float8 AS older
FROM (
    SELECT (t.day - i.due_at::date)::int AS days,
        ROUND(GREATEST(CASE WHEN i.status = 'PAID' THEN 0 ELSE i.total - settled.amount END + settled.later, 0) * COALESCE(i.fx_rate, 1), 2) AS amount
    FROM (SELECT @as_of::date AS day) t
    CROSS JOIN ar_invoices i
    JOIN customers c ON c.id = i.customer_id
    LEFT JOIN delivery_orders d ON d.id = i.delivery_order_id
    LEFT JOIN warehouses w ON w.id = d.warehouse_id
    CROSS JOIN LATERAL (
        SELECT COALESCE(SUM(s.amount), 0) AS amount, COALESCE(SUM(s.amount) FILTER (WHERE s.day > t.day), 0) AS later
        FROM (
            SELECT a.amount, COALESCE(a.applied_on, p.paid_at::date) AS day FROM ar_payment_allocations a JOIN ar_payments p ON p.id = a.ar_payment_id WHERE a.ar_invoice_id = i.id
            UNION ALL SELECT a.amount, COALESCE(n.posted_at, a.created_at)::date FROM ar_credit_note_allocations a JOIN ar_credit_notes n ON n.id = a.ar_credit_note_id WHERE a.ar_invoice_id = i.id
        ) s
    ) settled
    WHERE c.company_id = @company_id AND i.status <> 'DRAFT' AND COALESCE(i.posted_at, i.created_at)::date <= t.day
        AND (i.status <> 'VOID' OR i.voided_at::date > t.day)
        AND (sqlc.narg(branch_id)::bigint IS NULL OR w.branch_id = sqlc.narg(branch_id)::bigint)
        AND (sqlc.narg(customer_id)::bigint IS NULL OR c.id = sqlc.narg(customer_id)::bigint)
) o;

-- name: OpenPayables :one
SELECT COALESCE(SUM(o.amount) FILTER (WHERE o.days <= 0), 0)::float8 AS not_due,
    COALESCE(SUM(o.amount) FILTER (WHERE o.days BETWEEN 1 AND 30), 0)::float8 AS days30,
    COALESCE(SUM(o.amount) FILTER (WHERE o.days BETWEEN 31 AND 60), 0)::float8 AS days60,
    COALESCE(SUM(o.amount) FILTER (WHERE o.days BETWEEN 61 AND 90), 0)::float8 AS days90,
    COALESCE(SUM(o.amount) FILTER (WHERE o.days > 90), 0)::float8 AS older
FROM (
    SELECT (t.day - COALESCE(i.due_at, i.issued_at))::int AS days,
        ROUND(GREATEST(CASE WHEN i.status = 'PAID' THEN 0 ELSE i.total - settled.amount END + settled.later, 0) * COALESCE(i.fx_rate, 1), 2) AS amount
    FROM (SELECT @as_of::date AS day) t
    CROSS JOIN ap_invoices i
    JOIN suppliers v ON v.id = i.supplier_id
    LEFT JOIN grns g ON g.id = i.grn_id
    LEFT JOIN warehouses w ON w.id = g.warehouse_id
    CROSS JOIN LATERAL (
        SELECT COALESCE(SUM(s.amount), 0) AS amount, COALESCE(SUM(s.amount) FILTER (WHERE s.day > t.day), 0) AS later
        FROM (
            SELECT a.amount, COALESCE(a.applied_on, p.paid_at) AS day FROM ap_payment_allocations a JOIN ap_payments p ON p.id = a.ap_payment_id WHERE a.ap_invoice_id = i.id
            UNION ALL SELECT a.amount, COALESCE(n.posted_at, a.created_at)::date FROM ap_debit_note_allocations a JOIN ap_debit_notes n ON n.id = a.ap_debit_note_id WHERE a.ap_invoice_id = i.id
        ) s
    ) settled
    WHERE COALESCE(i.company_id, v.company_id) = @company_id::bigint AND i.status <> 'DRAFT' AND COALESCE(i.posted_at::date, i.issued_at) <= t.day
        AND (i.status <> 'VOID' OR i.voided_at::date > t.day)
        AND (sqlc.narg(branch_id)::bigint IS NULL OR w.branch_id = sqlc.narg(branch_id)::bigint)
) o;

-- name: UnusedCustomerMoney :one
-- What customers had paid at the end of a day that settled no invoice then.
SELECT COALESCE(SUM(ROUND((p.amount - COALESCE((SELECT SUM(a.amount) FROM ar_payment_allocations a WHERE a.ar_payment_id = p.id AND COALESCE(a.applied_on, p.paid_at::date) <= @as_of::date), 0)) * COALESCE(p.fx_rate, 1), 2)), 0)::float8 AS amount
FROM ar_payments p JOIN ar_invoices i ON i.id = p.ar_invoice_id JOIN customers c ON c.id = i.customer_id
WHERE c.company_id = @company_id AND (sqlc.narg(customer_id)::bigint IS NULL OR c.id = sqlc.narg(customer_id)::bigint) AND p.paid_at::date <= @as_of::date AND (p.refunds_id IS NOT NULL OR p.on_account OR EXISTS (SELECT 1 FROM ar_payment_allocations a WHERE a.ar_payment_id = p.id));

-- name: UnusedSupplierMoney :one
-- What suppliers had got at the end of a day that settled no invoice then.
SELECT COALESCE(SUM(ROUND((p.amount - COALESCE((SELECT SUM(a.amount - a.withheld) FROM ap_payment_allocations a WHERE a.ap_payment_id = p.id AND COALESCE(a.applied_on, p.paid_at) <= @as_of::date), 0)) * COALESCE(p.fx_rate, 1), 2)), 0)::float8 AS amount
FROM ap_payments p JOIN ap_invoices i ON i.id = COALESCE(p.ap_invoice_id, (SELECT MIN(a.ap_invoice_id) FROM ap_payment_allocations a WHERE a.ap_payment_id = p.id)) JOIN suppliers s ON s.id = i.supplier_id
WHERE COALESCE(i.company_id, s.company_id) = @company_id::bigint AND p.paid_at <= @as_of::date AND (p.refunds_id IS NOT NULL OR EXISTS (SELECT 1 FROM ap_payment_allocations a WHERE a.ap_payment_id = p.id));
