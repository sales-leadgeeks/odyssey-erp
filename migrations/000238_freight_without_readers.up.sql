-- Three tables that no release has read, one that none has written, and a column without a use.
--
-- carrier_rate_cards had rates of carriers that no calculation knew. They become rate cards that are not in use yet:
-- /logistics/rate-cards shows them, and somebody can put them in use. The countries are not known, and the limits of
-- volume are given up, because a rate card has none. To see them before:
--   SELECT * FROM carrier_rate_cards ORDER BY company_id, carrier_id, id;
-- The other tables have been empty in every release. If somebody has filled one by hand, this migration stops before it
-- changes anything. Save what is in it and empty it.
--
-- The page of freight charges of an earlier release stops working until the program has been replaced.
SET lock_timeout = '5s';

DO $$
DECLARE
    name TEXT;
    filled BOOLEAN;
BEGIN
    FOREACH name IN ARRAY ARRAY['landed_costs', 'logistics_route_optimization_jobs', 'logistics_route_sequences'] LOOP
        EXECUTE format('SELECT EXISTS (SELECT 1 FROM %I)', name) INTO filled;
        IF filled THEN
            RAISE EXCEPTION 'table % has rows, although no release writes it: save them and empty it first', name;
        END IF;
    END LOOP;
END $$;

WITH old AS (
    SELECT r.*, nextval('rate_cards_id_seq') AS card, COALESCE(c.created_by, (SELECT MIN(id) FROM users)) AS author FROM carrier_rate_cards r JOIN carriers c ON c.id = r.carrier_id
), cards AS (
    INSERT INTO rate_cards (id, company_id, carrier_id, origin_city, origin_country, destination_city, destination_country, service_level, min_weight, max_weight,
        base_rate, per_kg_rate, per_cbm_rate, minimum_charge, currency, effective_date, expiration_date, is_active, created_by, created_at)
    SELECT card, company_id, carrier_id, LEFT(route_from_city, 100), '', LEFT(route_to_city, 100), '', 'STANDARD', weight_from, weight_to,
        CASE WHEN rate_unit = 'SHIPMENT' THEN rate_per_unit ELSE 0 END, CASE WHEN rate_unit = 'KG' THEN rate_per_unit END, CASE WHEN rate_unit = 'CBM' THEN rate_per_unit END,
        minimum_charge, LEFT(currency, 3), effective_from, effective_to, FALSE, author, created_at FROM old
)
INSERT INTO rate_surcharges (company_id, rate_card_id, surcharge_type, surcharge_name, surcharge_amount, surcharge_percent, effective_date, expiration_date)
SELECT company_id, card, 'FUEL', 'Bahan bakar / Fuel', 0, LEAST(fuel_surcharge_pct, 999.99), effective_from, effective_to FROM old WHERE fuel_surcharge_pct > 0;

DROP TABLE carrier_rate_cards, landed_costs, logistics_route_sequences, logistics_route_optimization_jobs;
ALTER TABLE freight_charges DROP COLUMN gl_posting_id;

RESET lock_timeout;
