-- =============================================================================
-- CUSTOMERS
-- =============================================================================

-- name: GetCustomer :one
SELECT id, code, name, company_id, email, phone, tax_id,
       credit_limit, payment_terms_days, address_line1, address_line2,
       city, state, postal_code, country, is_active, notes,
       created_by, created_at, updated_at, customer_group_id, price_list_id
FROM customers
WHERE id = sqlc.arg('id') AND company_id = sqlc.arg('company_id');

-- name: GetCustomerByCode :one
SELECT id, code, name, company_id, email, phone, tax_id,
       credit_limit, payment_terms_days, address_line1, address_line2,
       city, state, postal_code, country, is_active, notes,
       created_by, created_at, updated_at, customer_group_id, price_list_id
FROM customers
WHERE company_id = $1 AND code = $2;

-- name: CreateCustomer :one
INSERT INTO customers (
    code, name, company_id, email, phone, tax_id,
    credit_limit, payment_terms_days, address_line1, address_line2,
    city, state, postal_code, country, is_active, notes, created_by
) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17)
RETURNING id;

-- name: UpdateCustomer :exec
UPDATE customers SET 
    name = COALESCE(sqlc.narg('name'), name),
    email = COALESCE(sqlc.narg('email'), email),
    phone = COALESCE(sqlc.narg('phone'), phone),
    address_line1 = COALESCE(sqlc.narg('address_line1'), address_line1),
    address_line2 = COALESCE(sqlc.narg('address_line2'), address_line2),
    city = COALESCE(sqlc.narg('city'), city),
    state = COALESCE(sqlc.narg('state'), state),
    postal_code = COALESCE(sqlc.narg('postal_code'), postal_code),
    country = COALESCE(sqlc.narg('country'), country),
    is_active = COALESCE(sqlc.narg('is_active'), is_active),
    notes = COALESCE(sqlc.narg('notes'), notes),
    updated_at = NOW()
WHERE id = sqlc.arg('id') AND company_id = sqlc.arg('company_id');

-- =============================================================================
-- QUOTATIONS
-- =============================================================================

-- name: GetQuotation :one
SELECT id, doc_number, company_id, customer_id, quote_date, valid_until,
       status, currency, subtotal, tax_amount, total_amount, notes,
       created_by, approved_by, approved_at, rejected_by, rejected_at,
       rejection_reason, created_at, updated_at
FROM quotations
WHERE id = sqlc.arg('id') AND company_id = sqlc.arg('company_id');

-- name: GetQuotationByDocNumber :one
SELECT id, doc_number, company_id, customer_id, quote_date, valid_until,
       status, currency, subtotal, tax_amount, total_amount, notes,
       created_by, approved_by, approved_at, rejected_by, rejected_at,
       rejection_reason, created_at, updated_at
FROM quotations
WHERE doc_number = sqlc.arg('doc_number') AND company_id = sqlc.arg('company_id');

-- name: GetQuotationByCRMOpportunity :one
SELECT id
FROM quotations
WHERE crm_opportunity_id = sqlc.arg('crm_opportunity_id') AND company_id = sqlc.arg('company_id');

-- name: CreateQuotation :one
INSERT INTO quotations (
    doc_number, company_id, customer_id, quote_date, valid_until,
    status, currency, subtotal, tax_amount, total_amount, notes, created_by
) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
RETURNING id;

-- name: InsertQuotationLine :one
INSERT INTO quotation_lines (
    quotation_id, product_id, description, quantity, uom,
    unit_price, discount_percent, discount_amount, tax_percent,
    tax_amount, line_total, notes, line_order
) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)
RETURNING id;

-- name: GetQuotationLines :many
SELECT l.id, l.quotation_id, l.product_id, l.description, l.quantity, l.uom,
       l.unit_price, l.discount_percent, l.discount_amount, l.tax_percent,
       l.tax_amount, l.line_total, l.notes, l.line_order, l.created_at, l.updated_at,
       p.sku AS product_sku, p.name AS product_name,
       COALESCE(l.price_source, '')::text AS price_source, l.price_list_period_id, l.price_listed, l.price_reason, COALESCE(x.name, '')::text AS price_list
FROM quotation_lines l JOIN products p ON p.id = l.product_id LEFT JOIN price_list_periods v ON v.id = l.price_list_period_id LEFT JOIN price_lists x ON x.id = v.price_list_id
WHERE l.quotation_id = $1
ORDER BY l.line_order, l.id;

-- name: UpdateQuotationStatus :execrows
UPDATE quotations SET 
    status = sqlc.arg('status'), 
    approved_by = sqlc.narg('approved_by'),
    approved_at = sqlc.narg('approved_at'),
    rejected_by = sqlc.narg('rejected_by'),
    rejected_at = sqlc.narg('rejected_at'),
    rejection_reason = sqlc.narg('rejection_reason'),
    updated_at = NOW()
WHERE id = sqlc.arg('id') AND company_id = sqlc.arg('company_id')
  AND status::text = ANY(sqlc.arg('from_statuses')::text[]);

-- name: DeleteQuotationLines :exec
DELETE FROM quotation_lines WHERE quotation_id = $1;

-- =============================================================================
-- SALES ORDERS
-- =============================================================================

-- name: GetSalesOrder :one
SELECT id, doc_number, company_id, customer_id, quotation_id, order_date,
       expected_delivery_date, status, currency, subtotal, tax_amount, total_amount,
       notes, created_by, confirmed_by, confirmed_at, cancelled_by, cancelled_at,
       cancellation_reason, created_at, updated_at,
       filled_in_by
FROM sales_orders
WHERE id = sqlc.arg('id') AND company_id = sqlc.arg('company_id');

-- name: GetSalesOrderByDocNumber :one
SELECT id, doc_number, company_id, customer_id, quotation_id, order_date,
       expected_delivery_date, status, currency, subtotal, tax_amount, total_amount,
       notes, created_by, confirmed_by, confirmed_at, cancelled_by, cancelled_at,
       cancellation_reason, created_at, updated_at,
       filled_in_by
FROM sales_orders
WHERE doc_number = sqlc.arg('doc_number') AND company_id = sqlc.arg('company_id');

-- name: CreateSalesOrder :one
INSERT INTO sales_orders (
    doc_number, company_id, customer_id, quotation_id, order_date,
    expected_delivery_date, status, currency, subtotal, tax_amount,
    total_amount, notes, created_by
) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)
RETURNING id;

-- name: InsertSalesOrderLine :one
INSERT INTO sales_order_lines (
    sales_order_id, product_id, description, quantity,
    quantity_delivered, quantity_invoiced, uom, unit_price,
    discount_percent, discount_amount, tax_percent, tax_amount,
    line_total, notes, line_order, fulfillment_warehouse_id
) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16)
RETURNING id;

-- name: GetSalesOrderLines :many
SELECT l.id, l.sales_order_id, l.product_id, l.description, l.quantity,
       l.quantity_delivered, l.quantity_invoiced, l.uom, l.unit_price,
       l.discount_percent, l.discount_amount, l.tax_percent, l.tax_amount,
       l.line_total, l.notes, l.line_order, l.fulfillment_warehouse_id, l.created_at, l.updated_at,
       p.sku AS product_sku, p.name AS product_name, COALESCE(w.name, '')::text AS warehouse_name,
       COALESCE(l.price_source, '')::text AS price_source, l.price_list_period_id, l.price_listed, l.price_reason, COALESCE(x.name, '')::text AS price_list
FROM sales_order_lines l JOIN products p ON p.id = l.product_id LEFT JOIN warehouses w ON w.id = l.fulfillment_warehouse_id
    LEFT JOIN price_list_periods v ON v.id = l.price_list_period_id LEFT JOIN price_lists x ON x.id = v.price_list_id
WHERE l.sales_order_id = $1
ORDER BY l.line_order, l.id;

-- name: CustomerCreditTerms :one
-- What a customer may owe their company, and whether they still buy.
SELECT c.is_active, c.credit_limit::text AS credit_limit, m.base_currency::text AS currency
FROM customers c JOIN companies m ON m.id = c.company_id
WHERE c.id = @customer_id AND c.company_id = @company_id;

-- name: LockCustomerCredit :exec
-- Orders of a customer are confirmed one after the other, so that each counts those before.
SELECT 1 FROM customers WHERE id = @customer_id AND company_id = @company_id FOR NO KEY UPDATE;

-- name: OrdersNotInvoiced :many
-- What a customer has ordered and was not billed for yet, by currency. Invoices name the order, or a
-- delivery of it. Of an order that is done only what was delivered counts: its rest was cancelled.
SELECT o.currency::text AS currency, SUM(GREATEST(CASE WHEN o.status = 'COMPLETED' THEN delivered.amount ELSE o.total_amount END - by_order.amount - by_delivery.amount, 0))::numeric(18,2)::text AS amount
FROM sales_orders o
CROSS JOIN LATERAL (SELECT COALESCE(SUM(ROUND(l.line_total * l.quantity_delivered / l.quantity, 2)), 0) AS amount FROM sales_order_lines l WHERE l.sales_order_id = o.id) delivered
CROSS JOIN LATERAL (SELECT COALESCE(SUM(i.total), 0) AS amount FROM ar_invoices i
    WHERE i.so_id = o.id AND i.customer_id = o.customer_id AND i.currency = o.currency AND i.status IN ('POSTED', 'PAID')) by_order
CROSS JOIN LATERAL (SELECT COALESCE(SUM(i.total), 0) AS amount FROM delivery_orders d JOIN ar_invoices i ON i.delivery_order_id = d.id AND i.so_id IS NULL
    WHERE d.sales_order_id = o.id AND i.customer_id = o.customer_id AND i.currency = o.currency AND i.status IN ('POSTED', 'PAID')) by_delivery
WHERE o.company_id = @company_id AND o.customer_id = @customer_id AND o.id <> @except_order AND o.status NOT IN ('DRAFT', 'CANCELLED')
GROUP BY o.currency ORDER BY o.currency;

-- name: LockSalesOrder :exec
-- Nobody edits, confirms or cancels an order while its credit is checked.
SELECT 1 FROM sales_orders WHERE id = @id AND company_id = @company_id FOR UPDATE;

-- name: CountPendingDeliveriesForOrder :one
SELECT COUNT(*) FROM delivery_orders WHERE sales_order_id = @sales_order_id AND company_id = @company_id AND status IN ('DRAFT', 'CONFIRMED', 'IN_TRANSIT');

-- name: UpdateSalesOrderStatus :execrows
UPDATE sales_orders SET 
    status = sqlc.arg('status'), 
    confirmed_by = COALESCE(sqlc.narg('confirmed_by'), confirmed_by),
    confirmed_at = COALESCE(sqlc.narg('confirmed_at'), confirmed_at),
    cancelled_by = sqlc.narg('cancelled_by'),
    cancelled_at = sqlc.narg('cancelled_at'),
    cancellation_reason = sqlc.narg('cancellation_reason'),
    updated_at = NOW()
WHERE id = sqlc.arg('id') AND company_id = sqlc.arg('company_id')
  AND status::text = ANY(sqlc.arg('from_statuses')::text[]);

-- name: DeleteSalesOrderLines :exec
DELETE FROM sales_order_lines WHERE sales_order_id = $1;

-- name: LockSalesOrderLines :many
-- The shared first lock of every writer that guards a sales order's delivered
-- quantity (sales order Cancel here, the delivery writers in S8): lines are
-- locked in id order so no two writers can take them in opposite orders.
SELECT id FROM sales_order_lines WHERE sales_order_id = $1 ORDER BY id FOR UPDATE;

-- name: CountOpenDeliveriesForOrder :one
SELECT COUNT(*) FROM delivery_orders WHERE sales_order_id = @sales_order_id AND company_id = @company_id AND status <> 'CANCELLED';

-- name: SumDeliveredForOrder :one
SELECT COALESCE(SUM(quantity_delivered), 0)::float8 AS delivered FROM sales_order_lines WHERE sales_order_id = $1;

-- name: UpdateSalesOrderLineDelivered :exec
UPDATE sales_order_lines SET quantity_delivered = $1, updated_at = NOW() WHERE id = $2;
