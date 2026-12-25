-- The earlier release knows neither payments nor reversed runs, and would pay or mail them again.
DO $$ BEGIN
    IF EXISTS (SELECT 1 FROM payroll_payments) OR EXISTS (SELECT 1 FROM payroll_runs WHERE status = 'REVERSED') THEN
        RAISE EXCEPTION 'payroll runs were paid or reversed, which the earlier release does not know';
    END IF;
END $$;
CREATE OR REPLACE FUNCTION prevent_posted_payroll_line_mutation() RETURNS TRIGGER AS $$
DECLARE target_run_id BIGINT;
BEGIN
    IF TG_OP = 'DELETE' THEN target_run_id := OLD.run_id; ELSE target_run_id := NEW.run_id; END IF;
    IF EXISTS (SELECT 1 FROM payroll_runs WHERE id=target_run_id AND status='POSTED') THEN
        RAISE EXCEPTION 'posted payroll lines are immutable';
    END IF;
    IF TG_OP = 'DELETE' THEN RETURN OLD; ELSE RETURN NEW; END IF;
END;
$$ LANGUAGE plpgsql;
CREATE OR REPLACE FUNCTION prevent_posted_payroll_run_mutation() RETURNS TRIGGER AS $$
BEGIN
    IF OLD.status = 'POSTED' AND NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'posted payroll runs are immutable';
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;
ALTER TABLE payroll_run_events DROP CONSTRAINT payroll_run_events_event_type_check;
ALTER TABLE payroll_run_events ADD CONSTRAINT payroll_run_events_event_type_check CHECK (event_type IN ('REJECTED'));
ALTER TABLE payroll_payment_batches DROP COLUMN payable_account_id;
DROP TABLE payroll_payments;
