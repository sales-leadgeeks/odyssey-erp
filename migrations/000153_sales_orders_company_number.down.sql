-- The earlier release needs a sales order number to be unique across companies.
-- Which of two would have to be renumbered is not for a migration to decide.
DO $$
DECLARE
    doubled TEXT;
BEGIN
    SELECT STRING_AGG(doc_number, ', ' ORDER BY doc_number) INTO doubled
    FROM (SELECT doc_number FROM sales_orders GROUP BY doc_number HAVING COUNT(*) > 1) d;
    IF doubled IS NOT NULL THEN
        RAISE EXCEPTION 'sales order numbers used by more than one company: %. Renumber all but one, run migrate force 153, then migrate down again', doubled;
    END IF;
END $$;

ALTER TABLE sales_orders DROP CONSTRAINT sales_orders_company_number_key, ADD CONSTRAINT sales_orders_doc_number_key UNIQUE (doc_number);
