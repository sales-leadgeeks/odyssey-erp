-- A posted payroll stayed owed in the ledger for ever, and could not be taken back.
--
-- payroll_payments records what was paid out for a run, from which bank account. A payment that was
-- recorded by mistake is undone, and the run can be paid again.
--
-- A posted run can become REVERSED, once, and nothing else of it can change. Its period can have
-- another run then.
CREATE TABLE payroll_payments (
    id BIGSERIAL PRIMARY KEY,
    run_id BIGINT NOT NULL REFERENCES payroll_runs (id) ON DELETE RESTRICT,
    bank_account_id BIGINT NOT NULL REFERENCES bank_accounts (id) ON DELETE RESTRICT,
    paid_on DATE NOT NULL,
    amount NUMERIC(18, 2) NOT NULL CHECK (amount > 0 AND amount <> 'NaN'),
    created_by BIGINT NOT NULL REFERENCES users (id) ON DELETE RESTRICT,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    undone_by BIGINT REFERENCES users (id) ON DELETE RESTRICT,
    undone_at TIMESTAMPTZ,
    undone_reason TEXT,
    CHECK ((undone_by IS NULL) = (undone_at IS NULL) AND (undone_at IS NULL) = (undone_reason IS NULL))
);
CREATE UNIQUE INDEX payroll_payments_one ON payroll_payments (run_id) WHERE undone_at IS NULL;
CREATE INDEX idx_payroll_payments_bank ON payroll_payments (bank_account_id);

-- The account that the posting used, which the settings may not name any more when the run is paid. For
-- runs of earlier releases it is the account of the settings if their journal has credited it with what
-- is paid, and not only with another part such as BPJS; the
-- others stay without one, and the page asks for a journal by hand. To list them:
--   SELECT b.run_id FROM payroll_payment_batches b JOIN payroll_runs r ON r.id = b.run_id
--   WHERE r.status = 'POSTED' AND b.payable_account_id IS NULL;
ALTER TABLE payroll_payment_batches ADD COLUMN payable_account_id BIGINT REFERENCES accounts (id) ON DELETE RESTRICT;
UPDATE payroll_payment_batches b SET payable_account_id = m.account_id
FROM payroll_runs r JOIN payroll_account_mappings m ON m.company_id = r.company_id AND m.mapping_type = 'PAYROLL_PAYABLE'
WHERE r.id = b.run_id AND (SELECT SUM(l.credit) FROM journal_lines l WHERE l.je_id = r.journal_entry_id AND l.account_id = m.account_id) >= b.total_amount;

ALTER TABLE payroll_run_events DROP CONSTRAINT payroll_run_events_event_type_check;
ALTER TABLE payroll_run_events ADD CONSTRAINT payroll_run_events_event_type_check CHECK (event_type IN ('REJECTED', 'REVERSED'));

CREATE OR REPLACE FUNCTION prevent_posted_payroll_run_mutation() RETURNS TRIGGER AS $$
BEGIN
    IF OLD.status = 'POSTED' AND NEW.status = 'REVERSED' AND to_jsonb(NEW) - 'status' - 'updated_at' = to_jsonb(OLD) - 'status' - 'updated_at' THEN
        RETURN NEW;
    END IF;
    IF OLD.status IN ('POSTED', 'REVERSED') AND NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'posted payroll runs are immutable';
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE OR REPLACE FUNCTION prevent_posted_payroll_line_mutation() RETURNS TRIGGER AS $$
DECLARE target_run_id BIGINT;
BEGIN
    IF TG_OP = 'DELETE' THEN target_run_id := OLD.run_id; ELSE target_run_id := NEW.run_id; END IF;
    IF EXISTS (SELECT 1 FROM payroll_runs WHERE id = target_run_id AND status IN ('POSTED', 'REVERSED')) THEN
        RAISE EXCEPTION 'posted payroll lines are immutable';
    END IF;
    IF TG_OP = 'DELETE' THEN RETURN OLD; ELSE RETURN NEW; END IF;
END;
$$ LANGUAGE plpgsql;
