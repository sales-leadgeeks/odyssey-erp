ALTER TABLE sales_orders DROP COLUMN filled_in_by;

-- A row that existed before kept its own description and stays.
DELETE FROM permissions
WHERE name = 'sales.order.credit' AND description = 'Confirm a sales order of somebody else that exceeds the credit limit of the customer';
