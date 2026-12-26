-- This fails when two companies use the same code: rename one of them first. To list them:
--   SELECT code, ARRAY_AGG(company_id) FROM accounts GROUP BY code HAVING COUNT(*) > 1;
-- and the same for categories, suppliers, branches, warehouses, products (sku), vehicles (license_plate, vin) and drivers.
DROP TRIGGER warehouses_code_apart ON warehouses;
DROP FUNCTION keep_warehouse_code_apart();
DROP TRIGGER products_sku_apart ON products;
DROP TRIGGER suppliers_code_apart ON suppliers;
DROP TRIGGER categories_code_apart ON categories;
DROP TRIGGER accounts_code_apart ON accounts;
DROP FUNCTION keep_code_apart();
ALTER TABLE drivers DROP CONSTRAINT drivers_license_number_key, ADD CONSTRAINT drivers_license_number_key UNIQUE (license_number);
ALTER TABLE vehicles DROP CONSTRAINT vehicles_vin_key, ADD CONSTRAINT vehicles_vin_key UNIQUE (vin);
ALTER TABLE vehicles DROP CONSTRAINT vehicles_license_plate_key, ADD CONSTRAINT vehicles_license_plate_key UNIQUE (license_plate);
ALTER TABLE warehouses DROP CONSTRAINT warehouses_code_key, ADD CONSTRAINT warehouses_code_key UNIQUE (code);
ALTER TABLE branches DROP CONSTRAINT branches_code_key, ADD CONSTRAINT branches_code_key UNIQUE (code);
ALTER TABLE products DROP CONSTRAINT products_sku_key, ADD CONSTRAINT products_sku_key UNIQUE (sku);
ALTER TABLE suppliers DROP CONSTRAINT suppliers_code_key, ADD CONSTRAINT suppliers_code_key UNIQUE (code);
ALTER TABLE categories DROP CONSTRAINT categories_code_key, ADD CONSTRAINT categories_code_key UNIQUE (code);
ALTER TABLE accounts DROP CONSTRAINT accounts_code_key, ADD CONSTRAINT accounts_code_key UNIQUE (code);
