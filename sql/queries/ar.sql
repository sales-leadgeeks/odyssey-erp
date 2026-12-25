-- name: CreateARInvoice :one
INSERT INTO ar_invoices (
    number, 
    customer_id, 
    so_id, 
    delivery_order_id,
    currency, 
    subtotal,
    tax_amount,
    total, 
    status, 
    due_at,
    created_by,
    created_at, 
    updated_at
) VALUES (
    $1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13
) RETURNING id;

-- name: UpdateARStatus :exec
UPDATE ar_invoices 
SET status = $2, updated_at = NOW()
WHERE id = $1;

-- name: PostARInvoice :exec
UPDATE ar_invoices 
SET status = 'POSTED', posted_at = NOW(), posted_by = $2, updated_at = NOW()
WHERE id = $1 AND status = 'DRAFT';

-- name: VoidARInvoice :exec
UPDATE ar_invoices 
SET status = 'VOID', voided_at = NOW(), voided_by = $2, void_reason = $3, updated_at = NOW()
WHERE id = $1 AND status IN ('DRAFT', 'POSTED');

-- name: GetARInvoice :one
SELECT 
    id, number, customer_id, so_id, delivery_order_id, currency, 
    subtotal, tax_amount, total, status, due_at, 
    posted_at, posted_by, voided_at, voided_by, void_reason,
    created_by, created_at, updated_at 
FROM ar_invoices 
WHERE id = $1;

-- name: GetARInvoiceByNumber :one
SELECT 
    id, number, customer_id, so_id, delivery_order_id, currency, 
    subtotal, tax_amount, total, status, due_at, 
    posted_at, posted_by, voided_at, voided_by, void_reason,
    created_by, created_at, updated_at 
FROM ar_invoices 
WHERE number = $1;

-- name: CreateARPayment :one
INSERT INTO ar_payments (
    number, 
    ar_invoice_id, 
    amount, 
    paid_at, 
    method, 
    note,
    created_by,
    created_at, 
    updated_at
) VALUES (
    $1, $2, $3, $4, $5, $6, $7, $8, $9
) RETURNING id;

-- name: CreateARInvoiceLine :one
INSERT INTO ar_invoice_lines (
    ar_invoice_id,
    delivery_order_line_id,
    product_id,
    description,
    quantity,
    unit_price,
    discount_pct,
    tax_pct,
    subtotal,
    tax_amount,
    total,
    created_at
) VALUES (
    $1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, NOW()
) RETURNING id;

-- name: ListARInvoiceLines :many
SELECT 
    id, ar_invoice_id, delivery_order_line_id, product_id,
    description, quantity, unit_price, discount_pct, tax_pct,
    subtotal, tax_amount, total, created_at
FROM ar_invoice_lines
WHERE ar_invoice_id = $1
ORDER BY id;

-- name: CreatePaymentAllocation :one
INSERT INTO ar_payment_allocations (
    ar_payment_id, ar_invoice_id, amount, created_at
) VALUES ($1, $2, $3, NOW())
RETURNING id;

-- name: ListPaymentAllocations :many
SELECT id, ar_payment_id, ar_invoice_id, amount, created_at
FROM ar_payment_allocations
WHERE ar_payment_id = $1
ORDER BY id;

-- name: ListInvoicePayments :many
SELECT 
    p.id, p.number, p.amount, p.paid_at, p.method, p.note,
    pa.amount AS allocated_amount
FROM ar_payments p
JOIN ar_payment_allocations pa ON pa.ar_payment_id = p.id
WHERE pa.ar_invoice_id = $1
ORDER BY p.paid_at;

-- name: ListARInvoices :many
SELECT 
    id, number, customer_id, so_id, delivery_order_id, currency, 
    subtotal, tax_amount, total, status, due_at, 
    posted_at, posted_by, voided_at, voided_by, void_reason,
    created_by, created_at, updated_at 
FROM ar_invoices 
ORDER BY created_at DESC;

-- name: ListARInvoicesByStatus :many
SELECT 
    id, number, customer_id, so_id, delivery_order_id, currency, 
    subtotal, tax_amount, total, status, due_at, 
    posted_at, posted_by, voided_at, voided_by, void_reason,
    created_by, created_at, updated_at 
FROM ar_invoices 
WHERE status = $1
ORDER BY created_at DESC;

-- name: ListARInvoicesByCustomer :many
SELECT 
    id, number, customer_id, so_id, delivery_order_id, currency, 
    subtotal, tax_amount, total, status, due_at, 
    posted_at, posted_by, voided_at, voided_by, void_reason,
    created_by, created_at, updated_at 
FROM ar_invoices 
WHERE customer_id = $1
ORDER BY created_at DESC;

-- name: ListARPayments :many
SELECT 
    id, number, ar_invoice_id, amount, paid_at, method, note, 
    created_by, created_at, updated_at 
FROM ar_payments 
ORDER BY paid_at DESC;

-- name: GenerateARInvoiceNumber :one
SELECT generate_ar_invoice_number();

-- name: GenerateARPaymentNumber :one
SELECT generate_ar_payment_number();

-- name: CountARInvoicesByDelivery :one
SELECT COUNT(*) FROM ar_invoices WHERE delivery_order_id = $1;

-- name: ARStatementCustomers :many
-- Whom a statement can be about, with or without anything on it.
SELECT id, code, name FROM customers WHERE company_id = $1 ORDER BY name, code;

-- name: ARStatement :many
-- What happened between a company and a customer, by currency: first what was open before
-- from_date, then each invoice, payment and credit note with the balance after it.
WITH events AS (
    SELECT i.currency::text AS currency, COALESCE(i.posted_at, i.created_at)::date AS day, 1 AS kind, i.id, i.number, i.id AS invoice_id, i.total AS amount
    FROM ar_invoices i WHERE i.customer_id = @customer_id AND (i.status IN ('POSTED', 'PAID') OR (i.status = 'VOID' AND i.posted_at IS NOT NULL))
    UNION ALL
    SELECT i.currency::text, i.voided_at::date, 5, i.id, i.number, i.id, -i.total
    FROM ar_invoices i WHERE i.customer_id = @customer_id AND i.status = 'VOID' AND i.posted_at IS NOT NULL
    UNION ALL
    SELECT i.currency::text, n.posted_at::date, 2, n.id, n.number, i.id, -n.total
    FROM ar_credit_notes n JOIN ar_invoices i ON i.id = n.ar_invoice_id WHERE n.customer_id = @customer_id AND n.status = 'POSTED'
    UNION ALL
    SELECT COALESCE(p.currency, i.currency)::text, p.paid_at::date, CASE WHEN p.refunds_id IS NOT NULL THEN 6 WHEN p.reverses_id IS NULL THEN 3 ELSE 4 END, p.id, p.number, i.id, -p.amount
    FROM ar_payments p JOIN ar_invoices i ON i.id = p.ar_invoice_id WHERE i.customer_id = @customer_id
), balanced AS (
    SELECT e.*, SUM(e.amount) OVER (PARTITION BY e.currency ORDER BY e.day, e.kind, e.id) AS balance FROM events e WHERE e.day <= @to_date::date
)
SELECT b.currency, NULL::date AS day, 0::int AS kind, ''::text AS number, 0::bigint AS invoice_id, 0::float8 AS amount, COALESCE(SUM(b.amount) FILTER (WHERE b.day < @from_date::date), 0)::float8 AS balance, 0::bigint AS id
FROM balanced b GROUP BY b.currency
UNION ALL
SELECT b.currency, b.day, b.kind::int, b.number, b.invoice_id, b.amount::float8, b.balance::float8, b.id
FROM balanced b WHERE b.day >= @from_date::date
ORDER BY 1, 2 NULLS FIRST, 3, 8;

-- name: InvoicesToCollect :many
-- What customers still owe; first is listed in any case, however many there are.
SELECT i.id, i.number, c.name AS customer, i.currency::text AS currency, b.balance::numeric(18,2)::text AS balance
FROM ar_invoices i JOIN customers c ON c.id = i.customer_id
CROSS JOIN LATERAL (SELECT i.total - COALESCE((SELECT SUM(a.amount) FROM ar_payment_allocations a WHERE a.ar_invoice_id = i.id), 0)
    - COALESCE((SELECT SUM(n.amount) FROM ar_credit_note_allocations n WHERE n.ar_invoice_id = i.id), 0) AS balance) b
WHERE c.company_id = @company_id AND i.status = 'POSTED' AND b.balance > 0
ORDER BY i.id <> @first::bigint, c.name, i.due_at, i.id LIMIT 500;
