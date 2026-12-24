-- The earlier release needs a purchase order number to be unique across companies.
-- Which of two would have to be renumbered is not for a migration to decide.
DO $$
DECLARE
    doubled TEXT;
BEGIN
    SELECT STRING_AGG(number, ', ' ORDER BY number) INTO doubled
    FROM (SELECT number FROM pos GROUP BY number HAVING COUNT(*) > 1) d;
    IF doubled IS NOT NULL THEN
        RAISE EXCEPTION 'purchase order numbers used by more than one company: %. Renumber all but one, run migrate force 159, then migrate down again', doubled;
    END IF;
END $$;

ALTER TABLE pos DROP CONSTRAINT pos_company_number_key, ADD CONSTRAINT pos_number_key UNIQUE (number);
