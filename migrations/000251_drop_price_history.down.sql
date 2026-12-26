-- The table as migrations 000078 and 000223 left it.
SET lock_timeout = '5s';
CREATE TABLE price_history (
    id BIGSERIAL PRIMARY KEY,
    company_id BIGINT NOT NULL REFERENCES companies(id) ON DELETE CASCADE,
    supplier_id BIGINT NOT NULL REFERENCES suppliers(id) ON DELETE RESTRICT,
    product_id BIGINT NOT NULL REFERENCES products(id) ON DELETE RESTRICT,
    source_type TEXT NOT NULL CHECK (source_type IN ('BID','AWARD','CONTRACT','PO')),
    source_id BIGINT NOT NULL,
    currency TEXT NOT NULL,
    unit_price NUMERIC(18,4) NOT NULL CHECK (unit_price >= 0),
    quantity NUMERIC(18,4) NOT NULL CHECK (quantity > 0),
    tax_rate NUMERIC(5,2) NOT NULL DEFAULT 0,
    moq NUMERIC(18,4) NOT NULL DEFAULT 0,
    lead_time_days INTEGER NOT NULL DEFAULT 0,
    fx_rate NUMERIC(18,6),
    base_currency_price NUMERIC(18,4),
    observation_date DATE NOT NULL,
    note TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT price_history_immutable CHECK (created_at = created_at)
);
CREATE INDEX idx_price_history_supplier_product ON price_history(supplier_id, product_id, observation_date DESC);
CREATE INDEX idx_price_history_source ON price_history(source_type, source_id);
CREATE INDEX idx_price_history_company ON price_history(company_id, observation_date DESC);
SELECT keep_numbers_finite('price_history');
RESET lock_timeout;
