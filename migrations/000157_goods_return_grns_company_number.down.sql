-- The earlier release needs a goods return number to be unique across companies.
-- Which of two would have to be renumbered is not for a migration to decide.
DO $$
DECLARE
    doubled TEXT;
BEGIN
    SELECT STRING_AGG(number, ', ' ORDER BY number) INTO doubled
    FROM (SELECT number FROM goods_return_grns GROUP BY number HAVING COUNT(*) > 1) d;
    IF doubled IS NOT NULL THEN
        RAISE EXCEPTION 'goods return numbers used by more than one company: %. Renumber all but one, run migrate force 157, then migrate down again', doubled;
    END IF;
END $$;

ALTER TABLE goods_return_grns DROP CONSTRAINT goods_return_grns_company_number_key, ADD CONSTRAINT goods_return_grns_number_key UNIQUE (number);
