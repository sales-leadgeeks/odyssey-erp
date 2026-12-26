-- What work and suppliers add to the cost of a production order. Until now goods cost what their material did.
--
-- Locks: ACCESS EXCLUSIVE on mrp_work_order_operations and mrp_subcontract_operations while the unique index of each is
-- built, and on mrp_work_centers, mrp_production_events and mrp_subcontract_operations for new columns, which rewrite
-- nothing.
--
-- Columns of mrp_work_orders and mrp_work_order_operations are part of what people sign. They get none here, so that a
-- signature on an order stays one on the same version of it.

-- What an hour at a workplace costs, in the currency of its company. Without it minutes cost nothing, as before.
ALTER TABLE mrp_work_centers ADD COLUMN hourly_rate NUMERIC(18,2) CHECK (hourly_rate >= 0);
SELECT keep_numbers_finite('mrp_work_centers');

ALTER TABLE mrp_work_order_operations ADD CONSTRAINT mrp_work_order_operations_id_company_key UNIQUE (id, company_id);
ALTER TABLE mrp_subcontract_operations ADD CONSTRAINT mrp_subcontract_operations_id_company_key UNIQUE (id, company_id);

-- Each report on a step, so that one can be taken back. The step has the sum of those that count.
CREATE TABLE mrp_operation_reports (
    id              BIGSERIAL PRIMARY KEY,
    company_id      BIGINT NOT NULL REFERENCES companies(id) ON DELETE CASCADE,
    work_order_id   BIGINT NOT NULL,
    operation_id    BIGINT NOT NULL,
    setup_minutes   NUMERIC(10,2) NOT NULL,
    run_minutes     NUMERIC(10,2) NOT NULL,
    good_quantity   NUMERIC(18,4) NOT NULL,
    scrap_quantity  NUMERIC(18,4) NOT NULL,
    finished        BOOLEAN NOT NULL, -- the step
    hourly_rate     NUMERIC(18,2), -- at that moment; NULL if work was not part of the cost
    idempotency_key TEXT CHECK (idempotency_key <> ''),
    reported_by     BIGINT NOT NULL REFERENCES users(id),
    reported_at     TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    reversed_by     BIGINT REFERENCES users(id),
    reversed_at     TIMESTAMPTZ,
    reversed_reason TEXT,
    UNIQUE (id, company_id),
    FOREIGN KEY (work_order_id, company_id) REFERENCES mrp_work_orders(id, company_id) ON DELETE CASCADE,
    FOREIGN KEY (operation_id, company_id) REFERENCES mrp_work_order_operations(id, company_id) ON DELETE CASCADE,
    CHECK ((reversed_by IS NULL) = (reversed_at IS NULL))
);
CREATE INDEX mrp_operation_reports_order ON mrp_operation_reports (work_order_id, id);
CREATE UNIQUE INDEX mrp_operation_reports_key ON mrp_operation_reports (operation_id, idempotency_key);
SELECT keep_numbers_finite('mrp_operation_reports');
-- Nobody knows the single reports of before. For orders that are still open their sum is one report, by whoever was the last.
INSERT INTO mrp_operation_reports (company_id, work_order_id, operation_id, setup_minutes, run_minutes, good_quantity, scrap_quantity, finished, reported_by, reported_at)
SELECT s.company_id, s.work_order_id, s.id, s.actual_setup_minutes, s.actual_run_minutes, s.good_quantity, s.scrap_quantity, s.status = 'COMPLETED', COALESCE(s.operator_id, o.created_by), s.updated_at
FROM mrp_work_order_operations s JOIN mrp_work_orders o ON o.id = s.work_order_id AND o.company_id = s.company_id AND o.status IN ('RELEASED', 'IN_PROGRESS')
WHERE s.status IN ('IN_PROGRESS', 'COMPLETED');

-- Of what a supplier has sent back (received_quantity), some may still have to be inspected; what was refused does not come
-- again. po_id is the order for the service, whose invoice settles what the step has cost. qms_inspection_id is what earlier
-- releases knew; from now on each delivery has its own.
ALTER TABLE mrp_subcontract_operations
    ADD COLUMN inspecting_quantity NUMERIC(18,4) NOT NULL DEFAULT 0,
    ADD COLUMN rejected_quantity NUMERIC(18,4) NOT NULL DEFAULT 0,
    ADD COLUMN po_id BIGINT REFERENCES pos(id),
    ADD COLUMN idempotency_key TEXT CHECK (idempotency_key <> '');
UPDATE mrp_subcontract_operations SET inspecting_quantity = received_quantity WHERE status = 'INSPECTING';
-- NOT VALID: an earlier release may have written something else, which stays as it is until somebody changes the row. To
-- see it: SELECT * FROM mrp_subcontract_operations WHERE received_quantity > sent_quantity OR received_quantity < 0;
ALTER TABLE mrp_subcontract_operations ADD CONSTRAINT mrp_subcontract_operations_quantities
    CHECK (inspecting_quantity >= 0 AND rejected_quantity >= 0 AND received_quantity >= inspecting_quantity AND received_quantity + rejected_quantity <= sent_quantity) NOT VALID;
SELECT keep_numbers_finite('mrp_subcontract_operations');
CREATE INDEX mrp_subcontract_operations_po ON mrp_subcontract_operations (po_id) WHERE po_id IS NOT NULL;
CREATE UNIQUE INDEX mrp_subcontract_operations_key ON mrp_subcontract_operations (operation_id, idempotency_key);

-- Each time that goods come back from a supplier, with the inspection of these goods. What is neither accepted, nor back at
-- the supplier, nor refused is still being inspected.
CREATE TABLE mrp_subcontract_deliveries (
    id                BIGSERIAL PRIMARY KEY,
    company_id        BIGINT NOT NULL REFERENCES companies(id) ON DELETE CASCADE,
    subcontract_id    BIGINT NOT NULL,
    quantity          NUMERIC(18,4) NOT NULL,
    accepted_quantity NUMERIC(18,4) NOT NULL DEFAULT 0 CHECK (accepted_quantity >= 0),
    returned_quantity NUMERIC(18,4) NOT NULL DEFAULT 0 CHECK (returned_quantity >= 0),
    rejected_quantity NUMERIC(18,4) NOT NULL DEFAULT 0 CHECK (rejected_quantity >= 0),
    -- Of those that were accepted, the ones whose part of the agreed cost is in the order. What was accepted while the
    -- company had no account for it, or before this table was there, costs nothing.
    charged_quantity  NUMERIC(18,4) NOT NULL DEFAULT 0 CHECK (charged_quantity BETWEEN 0 AND accepted_quantity),
    inspected         BOOLEAN NOT NULL, -- before anything of it is accepted
    qms_inspection_id BIGINT REFERENCES qms_inspections(id),
    idempotency_key   TEXT CHECK (idempotency_key <> ''),
    received_by       BIGINT REFERENCES users(id), -- NULL: an earlier release did not know
    received_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (id, company_id),
    UNIQUE (subcontract_id, idempotency_key),
    FOREIGN KEY (subcontract_id, company_id) REFERENCES mrp_subcontract_operations(id, company_id) ON DELETE CASCADE,
    CHECK (quantity > 0 AND accepted_quantity + returned_quantity + rejected_quantity <= quantity)
);
CREATE INDEX mrp_subcontract_deliveries_inspection ON mrp_subcontract_deliveries (qms_inspection_id) WHERE qms_inspection_id IS NOT NULL;
SELECT keep_numbers_finite('mrp_subcontract_deliveries');
INSERT INTO mrp_subcontract_deliveries (company_id, subcontract_id, quantity, accepted_quantity, inspected, qms_inspection_id, received_at)
SELECT company_id, id, received_quantity, received_quantity - inspecting_quantity, inspecting_quantity > 0, qms_inspection_id, COALESCE(received_at, sent_at)
FROM mrp_subcontract_operations WHERE received_quantity > 0 ORDER BY id;

-- What somebody has said about the goods of a delivery. accepted is negative, and has a reason, for goods that were accepted
-- before and turned out to be bad.
CREATE TABLE mrp_subcontract_outcomes (
    id              BIGSERIAL PRIMARY KEY,
    company_id      BIGINT NOT NULL REFERENCES companies(id) ON DELETE CASCADE,
    delivery_id     BIGINT NOT NULL,
    accepted        NUMERIC(18,4) NOT NULL,
    returned        NUMERIC(18,4) NOT NULL CHECK (returned >= 0),
    rejected        NUMERIC(18,4) NOT NULL CHECK (rejected >= 0),
    reason          TEXT NOT NULL DEFAULT '',
    idempotency_key TEXT CHECK (idempotency_key <> ''),
    decided_by      BIGINT NOT NULL REFERENCES users(id),
    decided_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (delivery_id, idempotency_key),
    FOREIGN KEY (delivery_id, company_id) REFERENCES mrp_subcontract_deliveries(id, company_id) ON DELETE CASCADE,
    CHECK (accepted >= 0 OR accepted = -returned - rejected AND reason <> '')
);
SELECT keep_numbers_finite('mrp_subcontract_outcomes');

-- What has entered work in progress besides material: the minutes of a report, or goods that a supplier has worked on. Each
-- has a journal of its amount; what is taken back is an entry of its own.
CREATE TABLE mrp_work_order_costs (
    id             BIGSERIAL PRIMARY KEY,
    company_id     BIGINT NOT NULL REFERENCES companies(id) ON DELETE CASCADE,
    work_order_id  BIGINT NOT NULL,
    operation_id   BIGINT NOT NULL,
    report_id      BIGINT,
    subcontract_id BIGINT,
    quantity       NUMERIC(18,4), -- of goods from a supplier
    amount         NUMERIC(18,2) NOT NULL CHECK (amount <> 0),
    reverses       BIGINT UNIQUE REFERENCES mrp_work_order_costs(id),
    created_by     BIGINT NOT NULL REFERENCES users(id),
    created_at     TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (id, company_id),
    FOREIGN KEY (work_order_id, company_id) REFERENCES mrp_work_orders(id, company_id) ON DELETE CASCADE,
    FOREIGN KEY (operation_id, company_id) REFERENCES mrp_work_order_operations(id, company_id) ON DELETE CASCADE,
    FOREIGN KEY (report_id, company_id) REFERENCES mrp_operation_reports(id, company_id),
    FOREIGN KEY (subcontract_id, company_id) REFERENCES mrp_subcontract_operations(id, company_id),
    CHECK ((report_id IS NULL) <> (subcontract_id IS NULL))
);
CREATE INDEX mrp_work_order_costs_order ON mrp_work_order_costs (work_order_id);
CREATE INDEX mrp_work_order_costs_operation ON mrp_work_order_costs (operation_id);
CREATE INDEX mrp_work_order_costs_report ON mrp_work_order_costs (report_id) WHERE report_id IS NOT NULL;
CREATE INDEX mrp_work_order_costs_subcontract ON mrp_work_order_costs (subcontract_id) WHERE subcontract_id IS NOT NULL;
SELECT keep_numbers_finite('mrp_work_order_costs');

-- What a receipt of finished goods has taken of them.
ALTER TABLE mrp_production_events ADD COLUMN work_cost NUMERIC(18,2) NOT NULL DEFAULT 0;
SELECT keep_numbers_finite('mrp_production_events');

-- Journals are in whole cents, goods are not. rounding is what the journals of an order have left in the account of work in
-- progress that its goods are not worth. When an order closes, the cents that have come together are taken out (settled),
-- and with them the work that no goods have taken (work_left). What is left of a cent goes to the next order that closes:
-- taken_by, whose rounding has it from then on.
CREATE TABLE mrp_work_order_roundings (
    work_order_id BIGINT PRIMARY KEY,
    company_id    BIGINT NOT NULL REFERENCES companies(id) ON DELETE CASCADE,
    rounding      NUMERIC(18,6) NOT NULL DEFAULT 0,
    settled       NUMERIC(18,2) NOT NULL DEFAULT 0,
    work_left     NUMERIC(18,2) NOT NULL DEFAULT 0,
    closed_at     TIMESTAMPTZ,
    taken_by      BIGINT REFERENCES mrp_work_orders(id) ON DELETE CASCADE,
    FOREIGN KEY (work_order_id, company_id) REFERENCES mrp_work_orders(id, company_id) ON DELETE CASCADE
);
CREATE INDEX mrp_work_order_roundings_open ON mrp_work_order_roundings (company_id) WHERE closed_at IS NOT NULL AND taken_by IS NULL;
CREATE INDEX mrp_work_order_roundings_taken ON mrp_work_order_roundings (taken_by) WHERE taken_by IS NOT NULL;
SELECT keep_numbers_finite('mrp_work_order_roundings');

-- The same for the journal of a stock count or write-off, whose part for material that open orders hold is in cents, too.
-- It belongs to no single order. A row of its own needs no lock that somebody who works on an order could hold.
CREATE TABLE mrp_count_roundings (
    id         BIGSERIAL PRIMARY KEY,
    company_id BIGINT NOT NULL REFERENCES companies(id) ON DELETE CASCADE,
    rounding   NUMERIC(18,6) NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    taken_by   BIGINT REFERENCES mrp_work_orders(id) ON DELETE CASCADE
);
CREATE INDEX mrp_count_roundings_open ON mrp_count_roundings (company_id) WHERE taken_by IS NULL;
CREATE INDEX mrp_count_roundings_taken ON mrp_count_roundings (taken_by) WHERE taken_by IS NOT NULL;
SELECT keep_numbers_finite('mrp_count_roundings');
