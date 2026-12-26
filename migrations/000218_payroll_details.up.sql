-- What payroll could not say yet.
--
-- No data has to be checked first: every new column is empty or false, and existing runs, payslips and payments only
-- become harder to change. The tables are locked for a moment.

-- Overtime on rest days and holidays has rates of its own: the first hours, the hour after them, and the rest. Without
-- them it is paid like on working days, as before.
ALTER TABLE payroll_company_policies
    ADD COLUMN rest_hours SMALLINT CHECK (rest_hours BETWEEN 1 AND 24),
    ADD COLUMN rest_first_bps BIGINT,
    ADD COLUMN rest_next_bps BIGINT,
    ADD COLUMN rest_later_bps BIGINT,
    ADD CONSTRAINT payroll_rest_rates_together CHECK (
        rest_hours IS NULL AND rest_first_bps IS NULL AND rest_next_bps IS NULL AND rest_later_bps IS NULL
        OR rest_hours IS NOT NULL AND COALESCE(rest_first_bps, 0) > 0 AND COALESCE(rest_next_bps, 0) > 0 AND COALESCE(rest_later_bps, 0) > 0);

-- A deduction for zakat, or another religious contribution that the employer passes on: it reduces the income of the year.
ALTER TABLE payroll_components ADD COLUMN religious BOOLEAN NOT NULL DEFAULT FALSE, ADD CONSTRAINT payroll_religious_deductions CHECK (NOT religious OR kind = 'DEDUCTION');

-- What the certificate of a former employer says of the same tax year.
CREATE TABLE payroll_former_employers (
    employee_id BIGINT NOT NULL REFERENCES hr_employees (id) ON DELETE CASCADE,
    tax_year INTEGER NOT NULL CHECK (tax_year BETWEEN 2000 AND 2200),
    net BIGINT NOT NULL CHECK (net >= 0),
    withheld BIGINT NOT NULL CHECK (withheld >= 0 AND withheld <= net),
    source TEXT NOT NULL CHECK (source <> ''),
    created_by BIGINT NOT NULL REFERENCES users (id) ON DELETE RESTRICT,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (employee_id, tax_year)
);

-- Who decides a step of a request that nobody else can decide any more, such as after the only person that the policy
-- names has left. Whoever names them is somebody else, and names nobody whom they then stand in for.
CREATE TABLE approval_stand_ins (
    request_id BIGINT NOT NULL REFERENCES approval_requests (id) ON DELETE CASCADE,
    step_order INTEGER NOT NULL,
    user_id BIGINT NOT NULL REFERENCES users (id) ON DELETE RESTRICT,
    named_by BIGINT NOT NULL REFERENCES users (id) ON DELETE RESTRICT,
    reason TEXT NOT NULL CHECK (reason <> ''),
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (request_id, step_order, user_id),
    CHECK (user_id <> named_by)
);

-- The lines of a posted run were kept already; its deductions, payslips and payments are part of the same record.
CREATE FUNCTION keep_posted_payroll_deductions() RETURNS TRIGGER AS $$
BEGIN
    IF EXISTS (SELECT 1 FROM payroll_run_lines l JOIN payroll_runs r ON r.id = l.run_id WHERE l.id IN (CASE WHEN TG_OP <> 'INSERT' THEN OLD.run_line_id END, CASE WHEN TG_OP <> 'DELETE' THEN NEW.run_line_id END) AND r.status IN ('POSTED', 'REVERSED')) THEN
        RAISE EXCEPTION 'deductions of a posted payroll are immutable';
    END IF;
    IF TG_OP = 'DELETE' THEN RETURN OLD; ELSE RETURN NEW; END IF;
END;
$$ LANGUAGE plpgsql;
CREATE TRIGGER payroll_deductions_posted_immutable BEFORE INSERT OR UPDATE OR DELETE ON payroll_run_deductions
FOR EACH ROW EXECUTE FUNCTION keep_posted_payroll_deductions();

CREATE FUNCTION keep_payroll_payslips() RETURNS TRIGGER AS $$
BEGIN
    IF TG_OP = 'UPDATE' THEN
        IF NEW.run_line_id = OLD.run_line_id THEN RETURN NEW; END IF;
    ELSIF NOT EXISTS (SELECT 1 FROM payroll_run_lines l JOIN payroll_runs r ON r.id = l.run_id WHERE l.id = OLD.run_line_id AND r.status IN ('POSTED', 'REVERSED')) THEN
        RETURN OLD;
    END IF;
    RAISE EXCEPTION 'payslips of a posted payroll are immutable';
END;
$$ LANGUAGE plpgsql;
CREATE TRIGGER payroll_payslips_kept BEFORE UPDATE OR DELETE ON payroll_payslips FOR EACH ROW EXECUTE FUNCTION keep_payroll_payslips();

CREATE FUNCTION keep_payroll_payments() RETURNS TRIGGER AS $$
BEGIN
    IF TG_OP = 'UPDATE' AND OLD.undone_at IS NULL AND to_jsonb(NEW) - 'undone_by' - 'undone_at' - 'undone_reason' = to_jsonb(OLD) - 'undone_by' - 'undone_at' - 'undone_reason' THEN
        RETURN NEW;
    END IF;
    RAISE EXCEPTION 'payments of a payroll are undone, not changed';
END;
$$ LANGUAGE plpgsql;
CREATE TRIGGER payroll_payments_kept BEFORE UPDATE OR DELETE ON payroll_payments FOR EACH ROW EXECUTE FUNCTION keep_payroll_payments();
