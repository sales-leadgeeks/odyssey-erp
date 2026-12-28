-- Master data from files, see internal/masterdata/imports. The arrays hold one value for each record, all in the same
-- order; the values of a record that was found are in the order of the columns of its kind. A company reaches its own
-- records and those that every company uses, as in internal/masterdata/shared.

-- name: AddDataImport :one
INSERT INTO data_imports(company_id, kind, file_name, content, uploaded_by) VALUES (@company_id, @kind, @file_name, @content, @uploaded_by) RETURNING id;

-- name: GetDataImport :one
SELECT id, kind, file_name, content, uploaded_at, taken_at, rows_new, rows_changed, rows_same
FROM data_imports WHERE id = @id AND company_id = @company_id AND uploaded_by = @uploaded_by;

-- name: LockDataImport :one
SELECT id, kind, file_name, content, uploaded_at, taken_at, rows_new, rows_changed, rows_same
FROM data_imports WHERE id = @id AND company_id = @company_id AND uploaded_by = @uploaded_by FOR UPDATE;

-- name: FinishDataImport :execrows
UPDATE data_imports SET content = NULL, taken_at = NOW(), rows_new = @rows_new::int, rows_changed = @rows_changed::int, rows_same = @rows_same::int
WHERE id = @id AND company_id = @company_id AND taken_at IS NULL;

-- name: DropDataImport :execrows
DELETE FROM data_imports WHERE id = @id AND company_id = @company_id AND uploaded_by = @uploaded_by AND taken_at IS NULL;

-- name: ListDataImports :many
SELECT d.id, d.kind, d.file_name, d.taken_at, d.rows_new, d.rows_changed, d.rows_same, COALESCE(u.name, u.email, '')::text AS person
FROM data_imports d JOIN users u ON u.id = d.uploaded_by
WHERE d.company_id = @company_id AND d.taken_at IS NOT NULL AND d.kind = ANY(@kinds::text[]) ORDER BY d.taken_at DESC, d.id DESC LIMIT 20;

-- name: OneImportAtATime :exec
SELECT pg_advisory_xact_lock(hashtextextended('data import:' || @kind::text, @company_id::bigint));

-- name: OtherSpellings :many
-- Codes that are the same as others but for capitals and blanks: @spelled is what is left without them.
SELECT x.code::text AS code, LOWER(TRANSLATE(x.code, U&' \0009\000A\00A0\2007\2009\202F\3000', ''))::text AS spelled FROM (
    SELECT a.code::text AS code FROM accounts a WHERE @kind::text = 'accounts' AND (a.company_id = @company_id::bigint OR a.company_id IS NULL)
    UNION ALL SELECT u.code FROM units u WHERE @kind::text = 'units'
    UNION ALL SELECT c.code FROM categories c WHERE @kind::text = 'categories' AND (c.company_id = @company_id::bigint OR c.company_id IS NULL)
    UNION ALL SELECT p.sku FROM products p WHERE @kind::text = 'products' AND (p.company_id = @company_id::bigint OR p.company_id IS NULL)
    UNION ALL SELECT c.code FROM customers c WHERE @kind::text = 'customers' AND c.company_id = @company_id::bigint
    UNION ALL SELECT s.code FROM suppliers s WHERE @kind::text = 'suppliers' AND (s.company_id = @company_id::bigint OR s.company_id IS NULL)
    UNION ALL SELECT e.employee_number FROM hr_employees e WHERE @kind::text = 'employees' AND e.company_id = @company_id::bigint
) x WHERE LOWER(TRANSLATE(x.code, U&' \0009\000A\00A0\2007\2009\202F\3000', '')) IN (SELECT UNNEST(@spelled::text[])) ORDER BY x.code;

-- =============================================================================
-- CHART OF ACCOUNTS
-- =============================================================================

-- name: LockAccountsForImport :exec
SELECT 1 FROM accounts WHERE (company_id = @company_id::bigint OR company_id IS NULL) AND code = ANY(@codes::text[]) ORDER BY id FOR UPDATE;

-- name: AccountsForImport :many
SELECT a.id, (a.company_id IS NULL)::boolean AS shared,
    ARRAY[a.code::text, a.name::text, a.type::text, COALESCE(p.code, '')::text, CASE WHEN a.is_active THEN 'yes' ELSE 'no' END]::text[] AS record,
    EXISTS (SELECT 1 FROM journal_lines l WHERE l.account_id = a.id) AS posted,
    EXISTS (SELECT 1 FROM account_mappings m WHERE m.account_id = a.id) AS mapped
FROM accounts a LEFT JOIN accounts p ON p.id = a.parent_id
WHERE a.company_id = @company_id::bigint OR a.company_id IS NULL;

-- name: ImportNewAccounts :execrows
INSERT INTO accounts(code, name, type, company_id)
SELECT n.code, n.name, n.type::account_type, @company_id::bigint
FROM (SELECT unnest(@codes::text[]) AS code, unnest(@names::text[]) AS name, unnest(@types::text[]) AS type) n;

-- name: ImportAccounts :execrows
UPDATE accounts a SET name = n.name, type = n.type::account_type, is_active = n.active, updated_at = NOW(),
    parent_id = (SELECT p.id FROM accounts p WHERE p.code = n.parent AND (p.company_id = @company_id::bigint OR p.company_id IS NULL))
FROM (SELECT unnest(@codes::text[]) AS code, unnest(@names::text[]) AS name, unnest(@types::text[]) AS type, unnest(@parents::text[]) AS parent, unnest(@active::boolean[]) AS active) n
WHERE a.code = n.code AND (a.company_id = @company_id::bigint OR a.company_id IS NULL)
  AND (n.parent = '' OR EXISTS (SELECT 1 FROM accounts p WHERE p.code = n.parent AND (p.company_id = @company_id::bigint OR p.company_id IS NULL)));

-- name: AccountsOfCodes :many
SELECT a.id, a.code::text AS code, COALESCE(a.company_id, 0)::bigint AS company_id FROM accounts a
WHERE (a.company_id = @company_id::bigint OR a.company_id IS NULL) AND a.code = ANY(@codes::text[]);

-- =============================================================================
-- UNITS AND CATEGORIES
-- =============================================================================

-- name: LockUnitsForImport :exec
SELECT 1 FROM units WHERE code = ANY(@codes::text[]) ORDER BY id FOR NO KEY UPDATE;

-- name: UnitsForImport :many
SELECT id, TRUE AS shared, ARRAY[code, name]::text[] AS record FROM units WHERE code = ANY(@codes::text[]);

-- name: ImportNewUnits :execrows
INSERT INTO units(code, name) SELECT unnest(@codes::text[]), unnest(@names::text[]);

-- name: ImportUnits :execrows
UPDATE units u SET name = n.name, updated_at = NOW()
FROM (SELECT unnest(@ids::bigint[]) AS id, unnest(@names::text[]) AS name) n WHERE u.id = n.id;

-- name: LockCategoriesForImport :exec
SELECT 1 FROM categories WHERE (company_id = @company_id::bigint OR company_id IS NULL) AND code = ANY(@codes::text[]) ORDER BY id FOR NO KEY UPDATE;

-- name: CategoriesForImport :many
SELECT id, (company_id IS NULL)::boolean AS shared, ARRAY[code, name]::text[] AS record
FROM categories WHERE (company_id = @company_id::bigint OR company_id IS NULL) AND code = ANY(@codes::text[]);

-- name: ImportNewCategories :execrows
INSERT INTO categories(code, name, company_id) SELECT unnest(@codes::text[]), unnest(@names::text[]), @company_id::bigint;

-- name: ImportCategories :execrows
UPDATE categories c SET name = n.name, updated_at = NOW()
FROM (SELECT unnest(@ids::bigint[]) AS id, unnest(@names::text[]) AS name) n
WHERE c.id = n.id AND (c.company_id = @company_id::bigint OR c.company_id IS NULL);

-- =============================================================================
-- CUSTOMERS AND SUPPLIERS
-- =============================================================================

-- name: LockCustomersForImport :exec
SELECT 1 FROM customers WHERE company_id = @company_id AND code = ANY(@codes::text[]) ORDER BY id FOR NO KEY UPDATE;

-- name: CustomersForImport :many
SELECT id, FALSE AS shared, ARRAY[code, name, COALESCE(email, ''), COALESCE(phone, ''), COALESCE(tax_id, ''), trim_scale(credit_limit)::text, payment_terms_days::text,
    COALESCE(address_line1, ''), COALESCE(address_line2, ''), COALESCE(city, ''), COALESCE(state, ''), COALESCE(postal_code, ''), country, COALESCE(notes, '')]::text[] AS record
FROM customers WHERE company_id = @company_id AND code = ANY(@codes::text[]);

-- name: ImportNewCustomers :execrows
INSERT INTO customers(company_id, created_by, code, name, email, phone, tax_id, credit_limit, payment_terms_days, address_line1, address_line2, city, state, postal_code, country, notes)
SELECT @company_id::bigint, @created_by::bigint, n.code, n.name, NULLIF(n.email, ''), NULLIF(n.phone, ''), NULLIF(n.tax_id, ''), n.credit_limit::numeric, n.terms,
    NULLIF(n.address1, ''), NULLIF(n.address2, ''), NULLIF(n.city, ''), NULLIF(n.state, ''), NULLIF(n.postal_code, ''), n.country, NULLIF(n.notes, '')
FROM (SELECT unnest(@codes::text[]) AS code, unnest(@names::text[]) AS name, unnest(@emails::text[]) AS email, unnest(@phones::text[]) AS phone, unnest(@tax_ids::text[]) AS tax_id,
    unnest(@credit_limits::text[]) AS credit_limit, unnest(@terms::int[]) AS terms, unnest(@addresses1::text[]) AS address1, unnest(@addresses2::text[]) AS address2,
    unnest(@cities::text[]) AS city, unnest(@states::text[]) AS state, unnest(@postal_codes::text[]) AS postal_code, unnest(@countries::text[]) AS country, unnest(@notes::text[]) AS notes) n;

-- name: ImportCustomers :execrows
UPDATE customers c SET name = n.name, email = NULLIF(n.email, ''), phone = NULLIF(n.phone, ''), tax_id = NULLIF(n.tax_id, ''), credit_limit = n.credit_limit::numeric, payment_terms_days = n.terms,
    address_line1 = NULLIF(n.address1, ''), address_line2 = NULLIF(n.address2, ''), city = NULLIF(n.city, ''), state = NULLIF(n.state, ''), postal_code = NULLIF(n.postal_code, ''),
    country = n.country, notes = NULLIF(n.notes, ''), updated_at = NOW()
FROM (SELECT unnest(@ids::bigint[]) AS id, unnest(@names::text[]) AS name, unnest(@emails::text[]) AS email, unnest(@phones::text[]) AS phone, unnest(@tax_ids::text[]) AS tax_id,
    unnest(@credit_limits::text[]) AS credit_limit, unnest(@terms::int[]) AS terms, unnest(@addresses1::text[]) AS address1, unnest(@addresses2::text[]) AS address2,
    unnest(@cities::text[]) AS city, unnest(@states::text[]) AS state, unnest(@postal_codes::text[]) AS postal_code, unnest(@countries::text[]) AS country, unnest(@notes::text[]) AS notes) n
WHERE c.id = n.id AND c.company_id = @company_id;

-- name: LockSuppliersForImport :exec
SELECT 1 FROM suppliers WHERE (company_id = @company_id::bigint OR company_id IS NULL) AND code = ANY(@codes::text[]) ORDER BY id FOR NO KEY UPDATE;

-- name: SuppliersForImport :many
SELECT id, (company_id IS NULL)::boolean AS shared, ARRAY[code, name, email, phone, tax_id, address, CASE WHEN is_active THEN 'yes' ELSE 'no' END]::text[] AS record
FROM suppliers WHERE (company_id = @company_id::bigint OR company_id IS NULL) AND code = ANY(@codes::text[]);

-- name: ImportNewSuppliers :execrows
INSERT INTO suppliers(company_id, code, name, email, phone, tax_id, address, is_active)
SELECT @company_id::bigint, unnest(@codes::text[]), unnest(@names::text[]), unnest(@emails::text[]), unnest(@phones::text[]), unnest(@tax_ids::text[]), unnest(@addresses::text[]), unnest(@active::boolean[]);

-- name: ImportSuppliers :execrows
UPDATE suppliers s SET name = n.name, email = n.email, phone = n.phone, tax_id = n.tax_id, address = n.address, is_active = n.active
FROM (SELECT unnest(@ids::bigint[]) AS id, unnest(@names::text[]) AS name, unnest(@emails::text[]) AS email, unnest(@phones::text[]) AS phone, unnest(@tax_ids::text[]) AS tax_id,
    unnest(@addresses::text[]) AS address, unnest(@active::boolean[]) AS active) n
WHERE s.id = n.id AND (s.company_id = @company_id::bigint OR s.company_id IS NULL);

-- =============================================================================
-- PRODUCTS
-- =============================================================================

-- name: LockProductsForImport :exec
SELECT 1 FROM products WHERE (company_id = @company_id::bigint OR company_id IS NULL) AND sku = ANY(@codes::text[]) ORDER BY id FOR NO KEY UPDATE;

-- name: ProductsForImport :many
SELECT p.id, (p.company_id IS NULL)::boolean AS shared, ARRAY[p.sku, p.name, c.code, u.code,
    COALESCE((SELECT string_agg(b.barcode, ' · ' ORDER BY b.id) FROM wms_barcode_aliases b WHERE b.product_id = p.id AND b.product_unit_id IS NULL AND b.company_id = @company_id::bigint), ''),
    trim_scale(p.price)::text, trim_scale(p.min_stock)::text, trim_scale(p.reorder_target)::text, p.cost_method,
    CASE WHEN p.track_serial THEN 'SERIAL' WHEN p.track_batch THEN 'LOT' ELSE 'NONE' END,
    COALESCE(t.code, ''), COALESCE(s.code, ''), trim_scale(COALESCE(p.weight_kg, 0))::text, CASE WHEN p.is_active THEN 'yes' ELSE 'no' END]::text[] AS record
FROM products p JOIN categories c ON c.id = p.category_id JOIN units u ON u.id = p.unit_id LEFT JOIN taxes t ON t.id = p.tax_id
LEFT JOIN suppliers s ON s.id = p.preferred_supplier_id AND (s.company_id = @company_id::bigint OR s.company_id IS NULL)
WHERE (p.company_id = @company_id::bigint OR p.company_id IS NULL) AND p.sku = ANY(@codes::text[]);

-- name: UnitCodesForImport :many
SELECT code FROM units WHERE code = ANY(@codes::text[]);

-- name: TaxCodesForImport :many
SELECT code FROM taxes WHERE code = ANY(@codes::text[]);

-- name: CategoryCodesForImport :many
SELECT code FROM categories WHERE (company_id = @company_id::bigint OR company_id IS NULL) AND code = ANY(@codes::text[]);

-- name: SupplierCodesForImport :many
SELECT code FROM suppliers WHERE (company_id = @company_id::bigint OR company_id IS NULL) AND code = ANY(@codes::text[]);

-- name: BarcodesForImport :many
SELECT b.barcode, COALESCE(p.sku, '')::text AS sku FROM wms_barcode_aliases b LEFT JOIN products p ON p.id = b.product_id
WHERE b.company_id = @company_id AND b.barcode = ANY(@barcodes::text[]);

-- name: ImportNewProducts :execrows
INSERT INTO products(company_id, sku, name, category_id, unit_id, price, min_stock, reorder_target, cost_method, track_batch, track_serial, tax_id, preferred_supplier_id, weight_kg, is_active)
SELECT @company_id::bigint, n.sku, n.name, c.id, u.id, n.price::numeric, n.min_stock::numeric, n.reorder_target::numeric, n.cost_method, n.tracking = 'LOT', n.tracking = 'SERIAL', t.id, s.id,
    NULLIF(n.weight::numeric, 0), n.active
FROM (SELECT unnest(@codes::text[]) AS sku, unnest(@names::text[]) AS name, unnest(@categories::text[]) AS category, unnest(@units::text[]) AS unit, unnest(@prices::text[]) AS price,
    unnest(@min_stocks::text[]) AS min_stock, unnest(@reorder_targets::text[]) AS reorder_target, unnest(@cost_methods::text[]) AS cost_method, unnest(@trackings::text[]) AS tracking,
    unnest(@taxes::text[]) AS tax, unnest(@suppliers::text[]) AS supplier, unnest(@weights::text[]) AS weight, unnest(@active::boolean[]) AS active) n
JOIN categories c ON c.code = n.category AND (c.company_id = @company_id::bigint OR c.company_id IS NULL) JOIN units u ON u.code = n.unit
LEFT JOIN taxes t ON t.code = n.tax LEFT JOIN suppliers s ON s.code = n.supplier AND (s.company_id = @company_id::bigint OR s.company_id IS NULL)
WHERE (n.tax = '' OR t.id IS NOT NULL) AND (n.supplier = '' OR s.id IS NOT NULL);

-- name: ImportProducts :execrows
UPDATE products p SET name = n.name, category_id = c.id, unit_id = u.id, price = n.price::numeric, min_stock = n.min_stock::numeric, reorder_target = n.reorder_target::numeric, cost_method = n.cost_method,
    track_batch = n.tracking = 'LOT', track_serial = n.tracking = 'SERIAL', tax_id = t.id, preferred_supplier_id = s.id, weight_kg = NULLIF(n.weight::numeric, 0), is_active = n.active
FROM (SELECT unnest(@ids::bigint[]) AS id, unnest(@names::text[]) AS name, unnest(@categories::text[]) AS category, unnest(@units::text[]) AS unit, unnest(@prices::text[]) AS price,
    unnest(@min_stocks::text[]) AS min_stock, unnest(@reorder_targets::text[]) AS reorder_target, unnest(@cost_methods::text[]) AS cost_method, unnest(@trackings::text[]) AS tracking,
    unnest(@taxes::text[]) AS tax, unnest(@suppliers::text[]) AS supplier, unnest(@weights::text[]) AS weight, unnest(@active::boolean[]) AS active) n
JOIN categories c ON c.code = n.category AND (c.company_id = @company_id::bigint OR c.company_id IS NULL) JOIN units u ON u.code = n.unit
LEFT JOIN taxes t ON t.code = n.tax LEFT JOIN suppliers s ON s.code = n.supplier AND (s.company_id = @company_id::bigint OR s.company_id IS NULL)
WHERE p.id = n.id AND (p.company_id = @company_id::bigint OR p.company_id IS NULL) AND (n.tax = '' OR t.id IS NOT NULL) AND (n.supplier = '' OR s.id IS NOT NULL);

-- name: ImportNewBarcodes :execrows
INSERT INTO wms_barcode_aliases(company_id, barcode, product_id)
SELECT @company_id::bigint, n.barcode, p.id FROM (SELECT unnest(@codes::text[]) AS sku, unnest(@barcodes::text[]) AS barcode) n
JOIN products p ON p.sku = n.sku AND (p.company_id = @company_id::bigint OR p.company_id IS NULL);

-- =============================================================================
-- EMPLOYEES. They are written by internal/hr/employees, with the history of their job.
-- =============================================================================

-- name: LockEmployeesForImport :exec
SELECT 1 FROM hr_employees WHERE company_id = @company_id AND employee_number = ANY(@codes::text[]) ORDER BY id FOR NO KEY UPDATE;

-- name: EmployeesForImport :many
SELECT e.id, FALSE AS shared, ARRAY[e.employee_number, e.name, e.email, e.phone, e.hire_date::text, e.employment_type, COALESCE(d.code, ''), COALESCE(p.code, ''), COALESCE(m.employee_number, ''),
    COALESCE(e.gender, ''), COALESCE(e.marital_status, ''), e.dependents_count::text, COALESCE(e.contract_start_date::text, ''), COALESCE(e.contract_end_date::text, ''), COALESCE(e.probation_end_date::text, ''),
    COALESCE(e.date_of_birth::text, ''), e.national_id, e.tax_id, e.address_line1, e.address_line2, e.city, e.province, e.postal_code, e.country]::text[] AS record
FROM hr_employees e LEFT JOIN hr_departments d ON d.id = e.department_id LEFT JOIN hr_positions p ON p.id = e.position_id LEFT JOIN hr_employees m ON m.id = e.manager_id
WHERE e.company_id = @company_id AND e.employee_number = ANY(@codes::text[]);

-- name: SalariesForImport :many
-- The last salary and bank account of each employee, only for whoever may change them.
SELECT DISTINCT ON (e.id) e.employee_number, ARRAY[trim_scale(a.base_salary)::text, a.ptkp_code, CASE WHEN a.bpjs_health THEN 'yes' ELSE 'no' END, CASE WHEN a.bpjs_employment THEN 'yes' ELSE 'no' END,
    a.bank_code, a.bank_account_number, a.bank_account_name]::text[] AS record
FROM hr_employees e JOIN payroll_compensation_assignments a ON a.employee_id = e.id
WHERE e.company_id = @company_id AND e.employee_number = ANY(@codes::text[]) ORDER BY e.id, a.effective_from DESC;

-- name: DepartmentsForImport :many
SELECT id, code FROM hr_departments WHERE company_id = @company_id AND code = ANY(@codes::text[]);

-- name: PositionsForImport :many
SELECT id, code FROM hr_positions WHERE company_id = @company_id AND code = ANY(@codes::text[]);

-- name: ManagersForImport :many
SELECT id, employee_number FROM hr_employees WHERE company_id = @company_id AND employee_number = ANY(@codes::text[]);

-- name: AccountOfEmployee :one
SELECT user_id FROM hr_employees WHERE id = @id AND company_id = @company_id;
