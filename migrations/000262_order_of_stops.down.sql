-- The earlier release has no place for the coordinates that people entered.
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM delivery_places) THEN
        RAISE EXCEPTION 'the earlier release would lose the coordinates of customers and warehouses (delivery_places); keep a copy and empty it first';
    END IF;
END $$;

ALTER TABLE loads DROP COLUMN route_basis;
DROP TABLE delivery_places;
