-- The earlier release needs a quotation number to be unique across companies.
-- Which of two would have to be renumbered is not for a migration to decide.
DO $$
DECLARE
    doubled TEXT;
BEGIN
    SELECT STRING_AGG(doc_number, ', ' ORDER BY doc_number) INTO doubled
    FROM (SELECT doc_number FROM quotations GROUP BY doc_number HAVING COUNT(*) > 1) d;
    IF doubled IS NOT NULL THEN
        RAISE EXCEPTION 'quotation numbers used by more than one company: %. Renumber all but one, run migrate force 154, then migrate down again', doubled;
    END IF;
END $$;

ALTER TABLE quotations DROP CONSTRAINT quotations_company_number_key, ADD CONSTRAINT quotations_doc_number_key UNIQUE (doc_number);
