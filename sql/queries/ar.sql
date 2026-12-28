-- name: ARStatementCustomers :many
-- Whom a statement can be about, with or without anything on it.
SELECT id, code, name FROM customers WHERE company_id = $1 ORDER BY name, code;

-- name: ARStatement :many
-- What happened between a company and a customer, by currency: first what was open before
-- from_date, then each invoice, payment and credit note with the balance after it.
WITH events AS (
    SELECT i.currency::text AS currency, COALESCE(i.posted_at, i.created_at)::date AS day, 1 AS kind, i.id, i.number, i.id AS invoice_id, i.total AS amount
    FROM ar_invoices i WHERE i.customer_id = @customer_id AND i.company_id = @company_id AND (i.status IN ('POSTED', 'PAID') OR (i.status = 'VOID' AND i.posted_at IS NOT NULL))
    UNION ALL
    SELECT i.currency::text, i.voided_at::date, 5, i.id, i.number, i.id, -i.total
    FROM ar_invoices i WHERE i.customer_id = @customer_id AND i.company_id = @company_id AND i.status = 'VOID' AND i.posted_at IS NOT NULL
    UNION ALL
    SELECT i.currency::text, n.posted_at::date, 2, n.id, n.number, i.id, -n.total
    FROM ar_credit_notes n JOIN ar_invoices i ON i.id = n.ar_invoice_id WHERE n.customer_id = @customer_id AND i.company_id = @company_id AND n.status = 'POSTED'
    UNION ALL
    SELECT COALESCE(p.currency, i.currency)::text, p.paid_at::date, CASE WHEN p.refunds_id IS NOT NULL THEN 6 WHEN p.reverses_id IS NOT NULL THEN 4 WHEN p.advance_account_id IS NOT NULL THEN 7 ELSE 3 END, p.id, p.number, COALESCE(i.id, 0), -p.amount
    FROM ar_payments p LEFT JOIN ar_invoices i ON i.id = p.ar_invoice_id WHERE COALESCE(p.customer_id, i.customer_id) = @customer_id AND p.company_id = @company_id
), balanced AS (
    SELECT e.*, SUM(e.amount) OVER (PARTITION BY e.currency ORDER BY e.day, e.kind, e.id) AS balance FROM events e WHERE e.day <= @to_date::date
)
SELECT b.currency, NULL::date AS day, 0::int AS kind, ''::text AS number, 0::bigint AS invoice_id, 0::float8 AS amount, COALESCE(SUM(b.amount) FILTER (WHERE b.day < @from_date::date), 0)::float8 AS balance, 0::bigint AS id
FROM balanced b GROUP BY b.currency
UNION ALL
SELECT b.currency, b.day, b.kind::int, b.number, b.invoice_id, b.amount::float8, b.balance::float8, b.id
FROM balanced b WHERE b.day >= @from_date::date
ORDER BY 1, 2 NULLS FIRST, 3, 8;

-- name: ARStatementAdvances :many
-- What of the balance at the end of a day are advances that no invoice has used yet, by currency.
SELECT u.currency::text AS currency, SUM(u.amount)::float8 AS amount FROM unused_money(@to_date::date) u
WHERE u.side = 'ar' AND u.company_id = @company_id::bigint AND u.party_id = @customer_id::bigint AND u.advance_account_id IS NOT NULL
GROUP BY u.currency HAVING SUM(u.amount) <> 0 ORDER BY 1;

-- name: InvoicesToCollect :many
-- What customers still owe; first is listed in any case, however many there are.
SELECT i.id, i.number, c.name AS customer, i.currency::text AS currency, b.balance::numeric(18,2)::text AS balance
FROM ar_invoices i JOIN customers c ON c.id = i.customer_id
CROSS JOIN LATERAL (SELECT i.total - COALESCE((SELECT SUM(a.amount) FROM ar_payment_allocations a WHERE a.ar_invoice_id = i.id), 0)
    - COALESCE((SELECT SUM(n.amount) FROM ar_credit_note_allocations n WHERE n.ar_invoice_id = i.id), 0) AS balance) b
WHERE c.company_id = @company_id AND i.status = 'POSTED' AND b.balance > 0
ORDER BY i.id <> @first::bigint, c.name, i.due_at, i.id LIMIT 500;
