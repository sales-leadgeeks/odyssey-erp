-- Trips say what they carry, when they left and came back, and what they cost. A carrier is a supplier that sends
-- invoices, and a shipment belongs to an order.
--
-- Existing data: a trip that an earlier release calls dispatched is on the road, as one in progress is; both have the
-- same status now, and the last change of the trip counts as its start when none is known. A vehicle in use without
-- such a trip becomes available, because only the return of a trip does that from now on. Carriers have no supplier until
-- somebody chooses one. To see the trips before:
--   SELECT company_id, trip_number, status, actual_start_at, updated_at FROM trips WHERE status IN ('DISPATCHED', 'IN_PROGRESS') ORDER BY 1, 2;
--
-- Locks: the tables below while the statements run; the unique keys on delivery orders and purchase orders read those
-- tables once. After 5 seconds of waiting the migration gives up and has changed nothing; run "migrate force" with the
-- version before and then the migration again.
SET lock_timeout = '5s';

ALTER TABLE carriers ADD COLUMN supplier_id BIGINT REFERENCES suppliers(id);   -- who sends the invoices
CREATE INDEX idx_carriers_supplier ON carriers(supplier_id);

-- So that what refers to them names the same company.
ALTER TABLE delivery_orders ADD CONSTRAINT uq_delivery_orders_company_id UNIQUE (company_id, id);
ALTER TABLE transfer_orders ADD CONSTRAINT uq_transfer_orders_company_id UNIQUE (company_id, id);
ALTER TABLE pos ADD CONSTRAINT uq_pos_company_id UNIQUE (company_id, id);
ALTER TABLE loads ADD CONSTRAINT uq_loads_company_id UNIQUE (company_id, id);
ALTER TABLE shipments ADD CONSTRAINT uq_shipments_company_id UNIQUE (company_id, id);
ALTER TABLE trips ADD CONSTRAINT uq_trips_company_id UNIQUE (company_id, id);

ALTER TABLE shipments
    ADD COLUMN delivery_order_id BIGINT,
    ADD COLUMN transfer_order_id BIGINT,
    ADD COLUMN po_id BIGINT,
    ADD CONSTRAINT shipments_delivery_order_fkey FOREIGN KEY (company_id, delivery_order_id) REFERENCES delivery_orders(company_id, id),
    ADD CONSTRAINT shipments_transfer_order_fkey FOREIGN KEY (company_id, transfer_order_id) REFERENCES transfer_orders(company_id, id),
    ADD CONSTRAINT shipments_po_fkey FOREIGN KEY (company_id, po_id) REFERENCES pos(company_id, id),
    ADD CONSTRAINT shipments_one_order CHECK (num_nonnulls(delivery_order_id, transfer_order_id, po_id) <= 1);
CREATE INDEX idx_shipments_delivery_order ON shipments(delivery_order_id);
CREATE INDEX idx_shipments_transfer_order ON shipments(transfer_order_id);
CREATE INDEX idx_shipments_po ON shipments(po_id);

UPDATE trips SET status = 'IN_PROGRESS', actual_start_at = COALESCE(actual_start_at, updated_at) WHERE status = 'DISPATCHED';
UPDATE vehicles v SET status = 'AVAILABLE', updated_at = NOW() WHERE v.status = 'IN_USE' AND NOT EXISTS (SELECT 1 FROM trips t WHERE t.vehicle_id = v.id AND t.status = 'IN_PROGRESS');
ALTER TABLE trips
    ADD COLUMN reason TEXT NOT NULL DEFAULT '',          -- why it was cancelled
    DROP CONSTRAINT trips_status_check,
    ADD CONSTRAINT trips_status_check CHECK (status IN ('PLANNED', 'IN_PROGRESS', 'COMPLETED', 'CANCELLED')),
    ADD CONSTRAINT trips_back_after_leaving CHECK (actual_end_at IS NULL OR actual_start_at IS NULL OR actual_end_at >= actual_start_at) NOT VALID;

-- What is brought to a stop, or fetched there. The weight is what somebody wrote down; without it that of the document counts.
ALTER TABLE trip_stops
    ADD COLUMN delivery_order_id BIGINT,
    ADD COLUMN transfer_order_id BIGINT,
    ADD COLUMN load_id BIGINT,
    ADD COLUMN weight_kg NUMERIC(14,4) CHECK (weight_kg > 0),
    ADD CONSTRAINT trip_stops_delivery_order_fkey FOREIGN KEY (company_id, delivery_order_id) REFERENCES delivery_orders(company_id, id),
    ADD CONSTRAINT trip_stops_transfer_order_fkey FOREIGN KEY (company_id, transfer_order_id) REFERENCES transfer_orders(company_id, id),
    ADD CONSTRAINT trip_stops_load_fkey FOREIGN KEY (company_id, load_id) REFERENCES loads(company_id, id),
    ADD CONSTRAINT trip_stops_one_document CHECK (num_nonnulls(shipment_id, delivery_order_id, transfer_order_id, load_id) <= 1);
CREATE INDEX idx_trip_stops_delivery_order ON trip_stops(delivery_order_id);
CREATE INDEX idx_trip_stops_transfer_order ON trip_stops(transfer_order_id);
CREATE INDEX idx_trip_stops_load ON trip_stops(load_id);
SELECT keep_numbers_finite('trip_stops');

-- In the base currency of the company. Nothing is posted from here.
CREATE TABLE trip_costs (
    id BIGSERIAL PRIMARY KEY,
    company_id BIGINT NOT NULL REFERENCES companies(id),
    trip_id BIGINT NOT NULL,
    kind TEXT NOT NULL CHECK (kind IN ('FUEL', 'TOLL', 'PARKING', 'FERRY', 'DRIVER', 'REPAIR', 'OTHER')),
    amount NUMERIC(18,2) NOT NULL CHECK (amount > 0),
    spent_on DATE NOT NULL,
    note TEXT NOT NULL DEFAULT '',
    created_by BIGINT NOT NULL REFERENCES users(id),
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    FOREIGN KEY (company_id, trip_id) REFERENCES trips(company_id, id)
);
CREATE INDEX idx_trip_costs_trip ON trip_costs(company_id, trip_id);
SELECT keep_numbers_finite('trip_costs');

RESET lock_timeout;
