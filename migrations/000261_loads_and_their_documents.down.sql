-- The earlier release knows no documents of loads: it would take the goods of an open one out of the stock once more, and
-- forget what the others carried. It has no place for the rest either, and would let a rule that only warns hold loads back.
-- So somebody has to take these away first, and keep a copy. Before the documents go, write down how their loads stand:
--   UPDATE loads l SET status = v.state, actual_delivery_at = v.arrived_at FROM v_loads v WHERE v.id = l.id AND v.documents > 0;
DO $$
DECLARE
    lost TEXT;
BEGIN
    SELECT CONCAT_WS(', ',
        CASE WHEN EXISTS (SELECT 1 FROM load_documents) THEN 'what loads carry (load_documents)' END,
        CASE WHEN EXISTS (SELECT 1 FROM planning_rules WHERE effect = 'WARN') THEN 'rules that only warn, which would hold loads back (effect of planning_rules)' END,
        CASE WHEN EXISTS (SELECT 1 FROM products WHERE volume_cbm IS NOT NULL) THEN 'volumes of products (volume_cbm of products)' END,
        CASE WHEN EXISTS (SELECT 1 FROM loads WHERE tracking_number <> '' OR reason <> '') THEN 'tracking numbers and reasons of loads (tracking_number and reason of loads)' END) INTO lost;
    IF lost <> '' THEN
        RAISE EXCEPTION 'the earlier release would lose: %; keep a copy and empty it first', lost;
    END IF;
END $$;

DROP VIEW v_loads;
DROP VIEW v_load_documents;
ALTER TABLE products DROP COLUMN volume_cbm;
SELECT keep_numbers_finite('products');
ALTER TABLE planning_rules DROP COLUMN effect, ALTER COLUMN is_active DROP NOT NULL;
ALTER TABLE loads DROP COLUMN reason, DROP COLUMN tracking_number;
DROP TABLE load_documents;
