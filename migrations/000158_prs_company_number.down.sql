-- The earlier release needs a purchase request number to be unique across companies.
-- Which of two would have to be renumbered is not for a migration to decide.
DO $$
DECLARE
    doubled TEXT;
BEGIN
    SELECT STRING_AGG(number, ', ' ORDER BY number) INTO doubled
    FROM (SELECT number FROM prs GROUP BY number HAVING COUNT(*) > 1) d;
    IF doubled IS NOT NULL THEN
        RAISE EXCEPTION 'purchase request numbers used by more than one company: %. Renumber all but one, run migrate force 158, then migrate down again', doubled;
    END IF;
END $$;

ALTER TABLE prs DROP CONSTRAINT prs_company_number_key, ADD CONSTRAINT prs_number_key UNIQUE (number);
