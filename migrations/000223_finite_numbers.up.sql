-- A number that is none (NaN) is larger than every other for PostgreSQL, so it passes CHECK (amount > 0), and every sum
-- with it is none as well. No amount, quantity or rate can be NaN or infinite any more.
--
-- keep_numbers_finite adds the check for all numeric and floating-point columns of a table; a migration that adds such
-- a column calls it again. TestEveryNumberIsOne fails if one forgets.
--
-- Every table is read once, and locked until the migration ends: with a million journal lines that was less than half a
-- second. A row that has such a value stops the migration with the name of its table. To list the columns to look at
-- beforehand, run the statements that this prints:
--   SELECT format('SELECT %L, COUNT(*) FROM %I WHERE %I = ''NaN'' HAVING COUNT(*) > 0;', table_name || '.' || column_name, table_name, column_name)
--   FROM information_schema.columns JOIN information_schema.tables USING (table_schema, table_name)
--   WHERE table_schema = 'public' AND table_type = 'BASE TABLE' AND data_type IN ('numeric', 'double precision', 'real');
CREATE FUNCTION keep_numbers_finite(of_table regclass) RETURNS VOID LANGUAGE plpgsql AS $$
DECLARE
    checks TEXT;
BEGIN
    -- NaN is above infinity. A column with a precision cannot be infinite.
    SELECT STRING_AGG(CASE WHEN a.atttypid = 'numeric'::regtype AND a.atttypmod <> -1 THEN format('%I <> ''NaN''', a.attname)
        ELSE format('%1$I < ''Infinity'' AND %1$I > ''-Infinity''', a.attname) END, ' AND ' ORDER BY a.attnum) INTO checks
    FROM pg_attribute a WHERE a.attrelid = of_table AND a.attnum > 0 AND NOT a.attisdropped AND a.atttypid IN ('numeric'::regtype, 'float8'::regtype, 'float4'::regtype);
    EXECUTE format('ALTER TABLE %s DROP CONSTRAINT IF EXISTS finite_numbers', of_table);
    IF checks IS NOT NULL THEN
        EXECUTE format('ALTER TABLE %s ADD CONSTRAINT finite_numbers CHECK (%s)', of_table, checks);
    END IF;
END;
$$;
DO $$
DECLARE
    found regclass;
BEGIN
    FOR found IN SELECT DISTINCT c.oid::regclass FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace AND n.nspname = 'public' JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum > 0 AND NOT a.attisdropped
            AND a.atttypid IN ('numeric'::regtype, 'float8'::regtype, 'float4'::regtype)
        WHERE c.relkind IN ('r', 'p') AND NOT c.relispartition LOOP
        PERFORM keep_numbers_finite(found);
    END LOOP;
END $$;
