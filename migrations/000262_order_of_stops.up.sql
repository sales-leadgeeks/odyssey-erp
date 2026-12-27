-- Where the places of loads are, as far as somebody has said it, and how the order of the stops of a load came about.
-- Nothing is asked of a service outside.
--
-- The tables of the routes and horizons of earlier releases (delivery_routes, route_stops, planning_horizons) stay as they
-- are. Nothing reads them any more.
--
-- Locks: loads for a moment. After 5 seconds of waiting the migration gives up and has changed nothing; run "migrate force"
-- with the version before and then the migration again.
SET lock_timeout = '5s';

CREATE TABLE delivery_places (
    id BIGSERIAL PRIMARY KEY,
    company_id BIGINT NOT NULL REFERENCES companies(id),
    customer_id BIGINT UNIQUE REFERENCES customers(id) ON DELETE CASCADE,
    warehouse_id BIGINT UNIQUE REFERENCES warehouses(id) ON DELETE CASCADE,
    latitude NUMERIC(8, 6) NOT NULL CHECK (latitude BETWEEN -90 AND 90),
    longitude NUMERIC(9, 6) NOT NULL CHECK (longitude BETWEEN -180 AND 180),
    updated_by BIGINT NOT NULL REFERENCES users(id),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT delivery_places_one_place CHECK (num_nonnulls(customer_id, warehouse_id) = 1)
);
CREATE INDEX idx_delivery_places_company ON delivery_places (company_id);
SELECT keep_numbers_finite('delivery_places');
COMMENT ON TABLE delivery_places IS 'coordinates of customers and warehouses, for the order of the stops of a load';

ALTER TABLE loads ADD COLUMN route_basis TEXT NOT NULL DEFAULT '' CHECK (route_basis IN ('', 'COORDINATES', 'AREA', 'HAND'));

RESET lock_timeout;
