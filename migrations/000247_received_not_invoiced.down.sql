-- The journals of clearings stay in the ledger, so their reasons may not get lost.
DO $$ BEGIN
    IF EXISTS (SELECT 1 FROM grir_clearings) THEN
        RAISE EXCEPTION 'there are clearings of goods received and not invoiced; keep a copy of grir_clearings and empty it first';
    END IF;
END $$;
DROP TABLE grir_clearings;
