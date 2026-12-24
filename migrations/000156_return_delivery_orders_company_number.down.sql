-- The earlier release needs a delivery return number to be unique across companies.
-- Which of two would have to be renumbered is not for a migration to decide.
DO $$
DECLARE
    doubled TEXT;
BEGIN
    SELECT STRING_AGG(number, ', ' ORDER BY number) INTO doubled
    FROM (SELECT number FROM return_delivery_orders GROUP BY number HAVING COUNT(*) > 1) d;
    IF doubled IS NOT NULL THEN
        RAISE EXCEPTION 'delivery return numbers used by more than one company: %. Renumber all but one, run migrate force 156, then migrate down again', doubled;
    END IF;
END $$;

ALTER TABLE return_delivery_orders DROP CONSTRAINT return_delivery_orders_company_number_key, ADD CONSTRAINT return_delivery_orders_number_key UNIQUE (number);
