DO $$
DECLARE
    found regclass;
BEGIN
    FOR found IN SELECT conrelid::regclass FROM pg_constraint WHERE conname = 'finite_numbers' LOOP
        EXECUTE format('ALTER TABLE %s DROP CONSTRAINT finite_numbers', found);
    END LOOP;
END $$;
DROP FUNCTION keep_numbers_finite(regclass);
