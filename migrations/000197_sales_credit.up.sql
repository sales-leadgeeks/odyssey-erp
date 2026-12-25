-- The credit limit of a customer is enforced when an order is confirmed. Going over it is a duty of its
-- own, for somebody who has not filled in the order. Limits that were entered before count from now on.
-- This lists who is over theirs with posted invoices alone; what was paid in part counts in full here,
-- and orders that are not invoiced come on top:
--   SELECT c.company_id, c.code, c.credit_limit, SUM(i.total * COALESCE(i.fx_rate, 1)) AS invoiced
--   FROM customers c JOIN ar_invoices i ON i.customer_id = c.id AND i.status = 'POSTED'
--   WHERE c.credit_limit > 0 GROUP BY c.id HAVING SUM(i.total * COALESCE(i.fx_rate, 1)) > c.credit_limit;
INSERT INTO permissions (name, description) VALUES
    ('sales.order.credit', 'Confirm a sales order of somebody else that exceeds the credit limit of the customer')
ON CONFLICT (name) DO NOTHING;

INSERT INTO role_permissions (role_id, permission_id)
SELECT r.id, p.id FROM roles r CROSS JOIN permissions p
WHERE LOWER(TRIM(r.name)) IN ('admin', 'administrator') AND p.name = 'sales.order.credit'
ON CONFLICT DO NOTHING;

-- Who has changed a draft, besides created_by.
ALTER TABLE sales_orders ADD COLUMN filled_in_by BIGINT[] NOT NULL DEFAULT '{}';
