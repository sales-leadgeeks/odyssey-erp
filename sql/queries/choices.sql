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

-- name: UnitsOfProducts :many
-- The further units of the products of a company, or of some of them.
SELECT x.id, x.product_id, u.code AS name, x.num, x.den, x.buys, x.sells, x.active
FROM product_units x JOIN units u ON u.id = x.unit_id JOIN products p ON p.id = x.product_id
WHERE (p.company_id = @company_id::bigint OR p.company_id IS NULL) AND (CARDINALITY(@products::bigint[]) = 0 OR x.product_id = ANY(@products::bigint[]))
ORDER BY x.product_id, x.num::numeric / x.den, x.id;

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
SELECT DISTINCT ON (l.product_id) l.product_id, COALESCE(l.written_price, l.price)::text AS price, COALESCE(l.tax_id, 0)::bigint AS tax_id, COALESCE(l.written_unit_id, 0)::bigint AS unit_id, COALESCE(l.written_num, 1)::bigint AS num, COALESCE(l.written_den, 1)::bigint AS den
FROM po_lines l JOIN pos o ON o.id = l.po_id
WHERE o.company_id = @company_id::bigint AND o.supplier_id = @supplier_id AND o.currency = @currency AND o.status IN ('APPROVED', 'CLOSED') AND l.product_id = ANY(@products::bigint[])
ORDER BY l.product_id, o.approved_at DESC NULLS LAST, l.id DESC;

-- name: LatestDocuments :many
-- Documents of a kind that a form can name by their number, the newest first, and only those that something can still
-- follow.
SELECT x.id, x.number::text AS number, x.party::text AS party FROM (
    SELECT 'SALES_ORDER' AS kind, o.id, o.company_id, o.doc_number AS number, c.name AS party FROM sales_orders o JOIN customers c ON c.id = o.customer_id WHERE o.status NOT IN ('DRAFT', 'CANCELLED')
    UNION ALL SELECT 'PURCHASE_ORDER', p.id, p.company_id, p.number, s.name FROM pos p JOIN suppliers s ON s.id = p.supplier_id WHERE p.status IN ('APPROVED', 'CLOSED') AND (NOT EXISTS (SELECT 1 FROM ap_invoices i WHERE i.po_id = p.id AND i.status <> 'VOID')
        OR p.id >= COALESCE((SELECT MIN(l.id) FROM (SELECT o.id FROM pos o WHERE o.company_id = @company_id::bigint ORDER BY o.id DESC LIMIT 2000) l), 0) -- an older one can be typed
            AND NOT EXISTS (SELECT 1 FROM ap_invoices i LEFT JOIN grns g ON g.id = i.grn_id WHERE COALESCE(i.po_id, g.po_id) = p.id AND i.status = 'DRAFT')
            AND EXISTS (SELECT 1 FROM po_matching_facts f WHERE f.po_id = p.id AND f.billed_qty < CASE WHEN f.is_service OR f.received_qty = 0 THEN f.ordered_qty ELSE f.received_qty END))
    UNION ALL SELECT 'GOODS_RECEIPT', g.id, g.company_id, g.number, s.name FROM grns g JOIN suppliers s ON s.id = g.supplier_id WHERE g.status = 'POSTED' AND g.po_id IS NOT NULL AND NOT EXISTS (SELECT 1 FROM ap_invoices i WHERE i.grn_id = g.id AND i.status <> 'VOID')
    UNION ALL SELECT 'RECEIVED_GOODS', g.id, g.company_id, g.number, s.name FROM grns g JOIN suppliers s ON s.id = g.supplier_id WHERE g.status <> 'CANCELLED'
    UNION ALL SELECT 'WORK_ORDER', w.id, w.company_id, w.number, p.name FROM mrp_work_orders w JOIN products p ON p.id = w.product_id WHERE w.status IN ('RELEASED', 'IN_PROGRESS', 'COMPLETED')
    UNION ALL SELECT 'NCR', n.id, n.company_id, n.number, n.title FROM ncrs n WHERE n.status NOT IN ('CLOSED', 'CANCELLED')
) x WHERE x.kind = @kind::text AND x.company_id = @company_id::bigint ORDER BY x.id DESC LIMIT 500;

-- name: FindDocument :one
-- A document of a kind by its number, and whose it is: a customer or a supplier, or zero. As it is written comes first;
-- alike says how many there are if case does not matter.
SELECT x.id, x.party_id::bigint AS party_id, (x.number = @number::text)::boolean AS exact, COUNT(*) OVER () AS alike, (STRING_AGG(x.number, ', ') OVER ())::text AS numbers FROM (
    SELECT 'SALES_ORDER' AS kind, id, company_id, doc_number AS number, customer_id AS party_id FROM sales_orders WHERE status <> 'CANCELLED'
    UNION ALL SELECT 'PURCHASE_ORDER', id, company_id, number, supplier_id FROM pos
    UNION ALL SELECT 'GOODS_RECEIPT', id, company_id, number, supplier_id FROM grns
    UNION ALL SELECT 'WORK_ORDER', id, company_id, number, 0 FROM mrp_work_orders
    UNION ALL SELECT 'NCR', id, company_id, number, 0 FROM ncrs
    UNION ALL SELECT 'AP_INVOICE', i.id, COALESCE(i.company_id, s.company_id), i.number, i.supplier_id FROM ap_invoices i JOIN suppliers s ON s.id = i.supplier_id
) x WHERE x.kind = @kind::text AND x.company_id = @company_id::bigint AND UPPER(x.number) = UPPER(@number::text) ORDER BY x.number = @number::text DESC, x.id DESC LIMIT 1;

-- name: ListBranchChoices :many
SELECT id, code, name FROM branches WHERE company_id = @company_id::bigint ORDER BY name, id;
