-- The release before cannot finish a load of documents: it would take their goods out of the stock once more.
DO $$
DECLARE
    numbers TEXT;
BEGIN
    SELECT STRING_AGG(l.load_number, ', ' ORDER BY l.id) INTO numbers FROM loads l JOIN v_loads v ON v.id = l.id WHERE v.documents > 0 AND v.state IN ('PLANNED', 'IN_TRANSIT');
    IF numbers IS NOT NULL THEN
        RAISE EXCEPTION 'loads carry documents, which the release before does not know: %. Let them arrive, or cancel them.', numbers;
    END IF;
END $$;

UPDATE loads l SET status = v.state, actual_delivery_at = v.arrived_at FROM v_loads v WHERE v.id = l.id AND v.documents > 0;
DROP VIEW v_loads;
DROP VIEW v_load_documents;
ALTER TABLE products DROP COLUMN volume_cbm;
SELECT keep_numbers_finite('products');
ALTER TABLE planning_rules DROP COLUMN effect, ALTER COLUMN is_active DROP NOT NULL;
ALTER TABLE loads DROP COLUMN reason, DROP COLUMN tracking_number;
DROP TABLE load_documents;
