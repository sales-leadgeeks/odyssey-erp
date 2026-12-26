-- Two companies can use the same code. Until now the code of an account, a supplier, a product, a category, a branch or
-- a warehouse was unique in the installation, so a second company could not have a branch HQ or an account 1101, and
-- learned that somebody else had it.
--
-- What has no company is shared by all, so its code stays unique among all: a company cannot take it, and nothing can be
-- shared with a code that a company has. Each company would have two of them otherwise.
--
-- Nothing has to be checked first: codes that are unique everywhere are unique in each company. The new indexes are
-- built while the tables are locked, which takes seconds for a hundred thousand rows.
ALTER TABLE accounts DROP CONSTRAINT accounts_code_key, ADD CONSTRAINT accounts_code_key UNIQUE NULLS NOT DISTINCT (code, company_id);
ALTER TABLE categories DROP CONSTRAINT categories_code_key, ADD CONSTRAINT categories_code_key UNIQUE NULLS NOT DISTINCT (code, company_id);
ALTER TABLE suppliers DROP CONSTRAINT suppliers_code_key, ADD CONSTRAINT suppliers_code_key UNIQUE NULLS NOT DISTINCT (code, company_id);
ALTER TABLE products DROP CONSTRAINT products_sku_key, ADD CONSTRAINT products_sku_key UNIQUE NULLS NOT DISTINCT (sku, company_id);
ALTER TABLE branches DROP CONSTRAINT branches_code_key, ADD CONSTRAINT branches_code_key UNIQUE (code, company_id);
ALTER TABLE warehouses DROP CONSTRAINT warehouses_code_key, ADD CONSTRAINT warehouses_code_key UNIQUE (code, branch_id);
-- The same truck or driver can work for two companies.
ALTER TABLE vehicles DROP CONSTRAINT vehicles_license_plate_key, ADD CONSTRAINT vehicles_license_plate_key UNIQUE (license_plate, company_id);
ALTER TABLE vehicles DROP CONSTRAINT vehicles_vin_key, ADD CONSTRAINT vehicles_vin_key UNIQUE (vin, company_id);
ALTER TABLE drivers DROP CONSTRAINT drivers_license_number_key, ADD CONSTRAINT drivers_license_number_key UNIQUE (license_number, company_id);

-- keep_code_apart(column, constraint) refuses a code that is shared and a company's at once. Companies do not wait for
-- each other: only whoever stores something shared waits for all others, and they for them. That is one lock for each
-- table, however many rows somebody stores at once.
CREATE FUNCTION keep_code_apart() RETURNS TRIGGER LANGUAGE plpgsql AS $$
DECLARE
    code TEXT := to_jsonb(NEW) ->> TG_ARGV[0];
    taken BOOLEAN;
BEGIN
    IF code IS NULL THEN
        RETURN NEW;
    END IF;
    IF NEW.company_id IS NULL THEN
        PERFORM pg_advisory_xact_lock(hashtextextended('code:' || TG_TABLE_NAME, 0));
    ELSE
        PERFORM pg_advisory_xact_lock_shared(hashtextextended('code:' || TG_TABLE_NAME, 0));
    END IF;
    EXECUTE format('SELECT EXISTS (SELECT 1 FROM %I WHERE %I = $1 AND id <> $2 AND (company_id IS NULL) <> ($3 IS NULL))', TG_TABLE_NAME, TG_ARGV[0]) INTO taken USING code, NEW.id, NEW.company_id;
    IF taken THEN
        RAISE EXCEPTION 'code % is shared by all companies, or one of them has it', code USING ERRCODE = 'unique_violation', CONSTRAINT = TG_ARGV[1], TABLE = TG_TABLE_NAME;
    END IF;
    RETURN NEW;
END;
$$;
CREATE TRIGGER accounts_code_apart BEFORE INSERT OR UPDATE OF code, company_id ON accounts FOR EACH ROW EXECUTE FUNCTION keep_code_apart('code', 'accounts_code_key');
CREATE TRIGGER categories_code_apart BEFORE INSERT OR UPDATE OF code, company_id ON categories FOR EACH ROW EXECUTE FUNCTION keep_code_apart('code', 'categories_code_key');
CREATE TRIGGER suppliers_code_apart BEFORE INSERT OR UPDATE OF code, company_id ON suppliers FOR EACH ROW EXECUTE FUNCTION keep_code_apart('code', 'suppliers_code_key');
CREATE TRIGGER products_sku_apart BEFORE INSERT OR UPDATE OF sku, company_id ON products FOR EACH ROW EXECUTE FUNCTION keep_code_apart('sku', 'products_sku_key');

-- A warehouse belongs to a branch, and its code is unique in the company of that. The constraint sees to the same branch,
-- so that ON CONFLICT works there; this trigger, which runs before it, to the others.
CREATE FUNCTION keep_warehouse_code_apart() RETURNS TRIGGER LANGUAGE plpgsql AS $$
DECLARE
    company BIGINT;
BEGIN
    SELECT b.company_id INTO company FROM branches b WHERE b.id = NEW.branch_id;
    PERFORM pg_advisory_xact_lock(hashtextextended('code:warehouses', COALESCE(company, 0)));
    IF EXISTS (SELECT 1 FROM warehouses w JOIN branches b ON b.id = w.branch_id WHERE w.code = NEW.code AND w.id <> NEW.id AND w.branch_id <> NEW.branch_id AND b.company_id = company) THEN
        RAISE EXCEPTION 'the company has a warehouse % already', NEW.code USING ERRCODE = 'unique_violation', CONSTRAINT = 'warehouses_code_key', TABLE = 'warehouses';
    END IF;
    RETURN NEW;
END;
$$;
CREATE TRIGGER warehouses_code_apart BEFORE INSERT OR UPDATE OF code, branch_id ON warehouses FOR EACH ROW EXECUTE FUNCTION keep_warehouse_code_apart();
