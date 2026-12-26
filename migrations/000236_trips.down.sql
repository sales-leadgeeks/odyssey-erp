-- The earlier release has no place for what trips carry and cost, for the orders of shipments and for the suppliers of
-- carriers. It would lose them without a word, so somebody has to take them away first, and keep a copy.
DO $$
DECLARE
    lost TEXT;
BEGIN
    SELECT CONCAT_WS(', ',
        CASE WHEN EXISTS (SELECT 1 FROM trip_costs) THEN 'costs of trips (trip_costs)' END,
        CASE WHEN EXISTS (SELECT 1 FROM trip_stops WHERE num_nonnulls(delivery_order_id, transfer_order_id, load_id, weight_kg) > 0) THEN 'what trips carry (delivery_order_id, transfer_order_id, load_id and weight_kg of trip_stops)' END,
        CASE WHEN EXISTS (SELECT 1 FROM shipments WHERE num_nonnulls(delivery_order_id, transfer_order_id, po_id) > 0) THEN 'orders of shipments (delivery_order_id, transfer_order_id and po_id of shipments)' END,
        CASE WHEN EXISTS (SELECT 1 FROM carriers WHERE supplier_id IS NOT NULL) THEN 'suppliers of carriers (supplier_id of carriers)' END) INTO lost;
    IF lost <> '' THEN
        RAISE EXCEPTION 'the earlier release would lose: %; keep a copy and empty it first', lost;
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
