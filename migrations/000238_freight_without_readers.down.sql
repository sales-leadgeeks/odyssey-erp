-- The tables as migrations 000079, 000086, 000089 and 000207 left them, empty. Rates that became rate cards stay there.
ALTER TABLE freight_charges ADD COLUMN gl_posting_id BIGINT;
CREATE INDEX idx_freight_charges_gl_posting ON freight_charges(gl_posting_id);

CREATE TABLE carrier_rate_cards (
    id BIGSERIAL PRIMARY KEY,
    company_id BIGINT NOT NULL REFERENCES companies(id),
    carrier_id BIGINT NOT NULL REFERENCES carriers(id),
    route_from_city TEXT NOT NULL,
    route_to_city TEXT NOT NULL,
    weight_from NUMERIC(12,4) NOT NULL,
    weight_to NUMERIC(12,4) NOT NULL,
    volume_from NUMERIC(12,4) NOT NULL,
    volume_to NUMERIC(12,4) NOT NULL,
    rate_per_unit NUMERIC(14,4) NOT NULL,
    rate_unit TEXT NOT NULL CHECK (rate_unit IN ('KG', 'CBM', 'SHIPMENT')),
    currency TEXT NOT NULL DEFAULT 'USD',
    effective_from DATE NOT NULL,
    effective_to DATE,
    minimum_charge NUMERIC(14,4),
    fuel_surcharge_pct NUMERIC(6,2),
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (company_id, carrier_id, route_from_city, route_to_city, weight_from, weight_to, effective_from)
);
CREATE INDEX idx_carrier_rate_cards_company_carrier ON carrier_rate_cards(company_id, carrier_id, effective_from);
SELECT keep_numbers_finite('carrier_rate_cards');

CREATE TABLE landed_costs (
    id BIGSERIAL PRIMARY KEY,
    company_id BIGINT NOT NULL CONSTRAINT fk_landed_costs_company REFERENCES companies(id),
    shipment_id BIGINT NOT NULL,
    load_id BIGINT,
    freight_charge_id BIGINT NOT NULL CONSTRAINT fk_landed_costs_freight REFERENCES freight_charges(id),
    po_id BIGINT,
    product_cost NUMERIC(15,4) NOT NULL,
    freight_cost NUMERIC(15,4) NOT NULL,
    duty_cost NUMERIC(15,4) DEFAULT 0,
    tax_cost NUMERIC(15,4) DEFAULT 0,
    insurance_cost NUMERIC(15,4) DEFAULT 0,
    other_cost NUMERIC(15,4) DEFAULT 0,
    total_landed_cost NUMERIC(15,4) NOT NULL,
    cost_per_unit NUMERIC(15,4),
    currency VARCHAR(3) NOT NULL DEFAULT 'USD',
    allocation_method VARCHAR(50) NOT NULL DEFAULT 'WEIGHT',
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX idx_landed_costs_company ON landed_costs(company_id);
CREATE INDEX idx_landed_costs_shipment ON landed_costs(shipment_id);
CREATE INDEX idx_landed_costs_load ON landed_costs(load_id);
SELECT keep_numbers_finite('landed_costs');

CREATE TABLE logistics_route_optimization_jobs (
    id BIGSERIAL PRIMARY KEY,
    company_id BIGINT NOT NULL,
    trip_id BIGINT NOT NULL,
    status VARCHAR(50) NOT NULL,
    engine VARCHAR(50) NOT NULL,
    started_at TIMESTAMPTZ,
    completed_at TIMESTAMPTZ,
    error_message TEXT,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE TABLE logistics_route_sequences (
    id BIGSERIAL PRIMARY KEY,
    optimization_job_id BIGINT NOT NULL REFERENCES logistics_route_optimization_jobs(id) ON DELETE CASCADE,
    trip_stop_id BIGINT NOT NULL,
    optimized_sequence INT NOT NULL,
    estimated_arrival_at TIMESTAMPTZ,
    estimated_distance_km NUMERIC(10,2)
);
SELECT keep_numbers_finite('logistics_route_sequences');
