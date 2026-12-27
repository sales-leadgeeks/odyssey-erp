SET lock_timeout='5s';
-- What was posted would stay without anything that says where it came from.
DO $$ BEGIN
    IF EXISTS (SELECT 1 FROM company_openings WHERE status='POSTED') THEN
        RAISE EXCEPTION 'a company has posted its opening balances: undo them first';
    END IF;
END $$;
ALTER TABLE bank_accounts DROP COLUMN initial_on;
ALTER TABLE fixed_assets DROP COLUMN opening_id;
ALTER TABLE ap_invoices DROP COLUMN opening_id;
ALTER TABLE ar_invoices DROP COLUMN opening_id, DROP COLUMN issued_on;
DROP TABLE opening_leave, opening_assets, opening_stock, opening_invoices, opening_banks, opening_accounts;
ALTER TABLE companies DROP COLUMN opening_by_one_since;
DROP TABLE company_openings;
