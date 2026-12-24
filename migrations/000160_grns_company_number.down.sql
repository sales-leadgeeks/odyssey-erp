-- The earlier release needs a goods receipt number to be unique across companies.
-- Which of two would have to be renumbered is not for a migration to decide.
DO $$
DECLARE
    doubled TEXT;
BEGIN
    SELECT STRING_AGG(number, ', ' ORDER BY number) INTO doubled
    FROM (SELECT number FROM grns GROUP BY number HAVING COUNT(*) > 1) d;
    IF doubled IS NOT NULL THEN
        RAISE EXCEPTION 'goods receipt numbers used by more than one company: %. Renumber all but one, run migrate force 160, then migrate down again', doubled;
    END IF;
END $$;

ALTER TABLE grns DROP CONSTRAINT grns_company_number_key, ADD CONSTRAINT grns_number_key UNIQUE (number);
