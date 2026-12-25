-- What a form offers to choose from. Records without a company are shared by all.

-- name: ListProductChoices :many
SELECT p.id, p.sku, p.name, u.code AS unit, COALESCE(p.tax_id, 0)::bigint AS tax_id, p.track_batch, p.track_serial, p.price::text AS price
FROM products p JOIN units u ON u.id = p.unit_id
WHERE (p.company_id = @company_id::bigint OR p.company_id IS NULL) AND p.is_active AND p.deleted_at IS NULL
ORDER BY p.sku LIMIT 3000;

-- name: FindProductChoices :many
SELECT p.id, p.sku, p.name, u.code AS unit, COALESCE(p.tax_id, 0)::bigint AS tax_id, p.track_batch, p.track_serial, p.is_active, p.price::text AS price
FROM products p JOIN units u ON u.id = p.unit_id
WHERE (p.company_id = @company_id::bigint OR p.company_id IS NULL) AND p.deleted_at IS NULL
  AND (UPPER(p.sku) = ANY(@skus::text[]) OR p.id = ANY(@ids::bigint[]));

-- name: ListWarehouseChoices :many
SELECT w.id, w.code, w.name FROM warehouses w JOIN branches b ON b.id = w.branch_id
WHERE b.company_id = @company_id::bigint ORDER BY w.name, w.id;

-- name: ListCustomerChoices :many
SELECT id, code, name FROM customers WHERE company_id = @company_id::bigint AND is_active ORDER BY name, id LIMIT 5000;

-- name: ListColleagues :many
-- Who works in a company now.
SELECT u.id, COALESCE(NULLIF(u.name, ''), u.email)::text AS name FROM users u
WHERE u.is_active AND EXISTS (SELECT 1 FROM rbac_user_role_assignments a WHERE a.user_id = u.id AND a.company_id = @company_id::bigint AND a.valid_from <= NOW() AND (a.valid_to IS NULL OR a.valid_to > NOW()))
ORDER BY 2, 1 LIMIT 2000;

-- name: IsColleague :one
SELECT EXISTS (SELECT 1 FROM users u JOIN rbac_user_role_assignments a ON a.user_id = u.id
    WHERE u.id = @user_id::bigint AND u.is_active AND a.company_id = @company_id::bigint AND a.valid_from <= NOW() AND (a.valid_to IS NULL OR a.valid_to > NOW()))::boolean AS works_here;

-- name: NamesOfUsers :many
SELECT id, COALESCE(NULLIF(name, ''), email)::text AS name FROM users WHERE id = ANY(@ids::bigint[]);

-- name: BaseCurrency :one
SELECT base_currency::text FROM companies WHERE id = @company_id::bigint;

-- name: ListTaxChoices :many
SELECT id, code, name, rate::text AS rate FROM taxes ORDER BY code;

-- name: LastPurchasePrices :many
-- What the products cost in the last order of a supplier that was approved, in a currency.
SELECT DISTINCT ON (l.product_id) l.product_id, l.price::text AS price, COALESCE(l.tax_id, 0)::bigint AS tax_id
FROM po_lines l JOIN pos o ON o.id = l.po_id
WHERE o.company_id = @company_id::bigint AND o.supplier_id = @supplier_id AND o.currency = @currency AND o.status IN ('APPROVED', 'CLOSED') AND l.product_id = ANY(@products::bigint[])
ORDER BY l.product_id, o.approved_at DESC NULLS LAST, l.id DESC;
