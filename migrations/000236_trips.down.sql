-- The earlier release does not know what trips cost.
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM trip_costs) THEN
        RAISE EXCEPTION 'trips have costs, which the earlier release would lose; keep a copy of trip_costs and empty it first';
    END IF;
END $$;

DROP TABLE trip_costs;
ALTER TABLE trip_stops
    DROP CONSTRAINT trip_stops_one_document,
    DROP COLUMN delivery_order_id,
    DROP COLUMN transfer_order_id,
    DROP COLUMN load_id,
    DROP COLUMN weight_kg;
SELECT keep_numbers_finite('trip_stops');
ALTER TABLE trips
    DROP COLUMN reason,
    DROP CONSTRAINT trips_back_after_leaving,
    DROP CONSTRAINT trips_status_check,
    ADD CONSTRAINT trips_status_check CHECK (status IN ('PLANNED', 'DISPATCHED', 'IN_PROGRESS', 'COMPLETED', 'CANCELLED'));
ALTER TABLE shipments
    DROP CONSTRAINT shipments_one_order,
    DROP COLUMN delivery_order_id,
    DROP COLUMN transfer_order_id,
    DROP COLUMN po_id;
ALTER TABLE trips DROP CONSTRAINT uq_trips_company_id;
ALTER TABLE shipments DROP CONSTRAINT uq_shipments_company_id;
ALTER TABLE loads DROP CONSTRAINT uq_loads_company_id;
ALTER TABLE pos DROP CONSTRAINT uq_pos_company_id;
ALTER TABLE transfer_orders DROP CONSTRAINT uq_transfer_orders_company_id;
ALTER TABLE delivery_orders DROP CONSTRAINT uq_delivery_orders_company_id;
ALTER TABLE carriers DROP COLUMN supplier_id;
