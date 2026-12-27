-- Every company uses everything again. What was switched off stays in the table, which nothing reads; migrating up again switches
-- it on, as it cannot be told from rows that were put in by hand.
DROP FUNCTION company_uses(BIGINT, TEXT);
ALTER TABLE company_module_features ALTER COLUMN enabled SET DEFAULT FALSE;
