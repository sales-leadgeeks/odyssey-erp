-- The runs are lost; their journals stay in the ledger.
DROP TABLE fx_revaluation_lines;
DROP TABLE fx_revaluation_runs;

CREATE TABLE fx_revaluations (
    id BIGSERIAL PRIMARY KEY,
    period_id BIGINT NOT NULL REFERENCES periods(id) ON DELETE RESTRICT,
    document_type TEXT NOT NULL CHECK (document_type IN ('AR_INVOICE','AP_INVOICE')),
    document_id BIGINT NOT NULL,
    currency CHAR(3) NOT NULL CHECK (currency ~ '^[A-Z]{3}$'),
    original_balance NUMERIC(20,2) NOT NULL,
    previous_base_amount NUMERIC(20,2) NOT NULL,
    closing_base_amount NUMERIC(20,2) NOT NULL,
    difference NUMERIC(20,2) NOT NULL,
    closing_rate NUMERIC(20,10) NOT NULL CHECK (closing_rate > 0),
    rate_date DATE NOT NULL,
    rate_source TEXT NOT NULL,
    journal_entry_id BIGINT REFERENCES journal_entries(id) ON DELETE RESTRICT,
    actor_id BIGINT REFERENCES users(id) ON DELETE RESTRICT,
    reversed_by_id BIGINT REFERENCES journal_entries(id) ON DELETE RESTRICT,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (period_id, document_type, document_id)
);
CREATE TABLE fx_revaluation_idempotency (
    period_id BIGINT NOT NULL REFERENCES periods(id) ON DELETE RESTRICT,
    document_type TEXT NOT NULL,
    document_id BIGINT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (period_id, document_type, document_id)
);
CREATE TABLE fx_revaluation_reversals (
    id BIGSERIAL PRIMARY KEY,
    revaluation_id BIGINT NOT NULL REFERENCES fx_revaluations(id) ON DELETE RESTRICT,
    next_period_id BIGINT NOT NULL REFERENCES periods(id) ON DELETE RESTRICT,
    journal_entry_id BIGINT NOT NULL REFERENCES journal_entries(id) ON DELETE RESTRICT,
    actor_id BIGINT NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (revaluation_id)
);
