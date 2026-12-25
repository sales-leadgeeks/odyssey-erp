-- In the last tax period of an employee, December or the month in which they leave, PPh 21 is what
-- the whole year owes less what was withheld. The rates for that are entered for each company and
-- approved by a second person; nothing is preset. Without them such a payroll is refused. The latest
-- approved ones of a year count, so that a mistake can be corrected; earlier ones stay for the
-- payrolls that were calculated with them.
CREATE TABLE payroll_annual_tax_rules (
    id BIGSERIAL PRIMARY KEY,
    company_id BIGINT NOT NULL REFERENCES companies (id) ON DELETE CASCADE,
    from_year INTEGER NOT NULL CHECK (from_year BETWEEN 2000 AND 2200),
    job_expense_rate_bps INTEGER NOT NULL CHECK (job_expense_rate_bps BETWEEN 0 AND 10000),
    job_expense_cap_month BIGINT NOT NULL CHECK (job_expense_cap_month > 0),
    rounding_unit BIGINT NOT NULL CHECK (rounding_unit > 0),
    source TEXT NOT NULL CHECK (source <> ''),
    created_by BIGINT NOT NULL REFERENCES users (id) ON DELETE RESTRICT,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    reviewed_by BIGINT REFERENCES users (id) ON DELETE RESTRICT,
    reviewed_at TIMESTAMPTZ,
    CHECK ((reviewed_by IS NULL) = (reviewed_at IS NULL)),
    CHECK (reviewed_by <> created_by)
);
CREATE INDEX idx_payroll_annual_tax_rules_company ON payroll_annual_tax_rules (company_id, from_year);
CREATE INDEX idx_payroll_run_lines_employee ON payroll_run_lines (employee_id);
CREATE TABLE payroll_annual_tax_brackets (
    rule_id BIGINT NOT NULL REFERENCES payroll_annual_tax_rules (id) ON DELETE CASCADE,
    upper_bound BIGINT CHECK (upper_bound > 0),
    rate_bps INTEGER NOT NULL CHECK (rate_bps BETWEEN 0 AND 10000),
    UNIQUE NULLS NOT DISTINCT (rule_id, upper_bound)
);

-- Somebody whose tax of the year was settled without Odyssey, and what they were given back in it. That
-- holds for payrolls until the last one that they had then: later ones are settled again.
CREATE TABLE payroll_tax_settled (
    employee_id BIGINT NOT NULL REFERENCES hr_employees (id) ON DELETE CASCADE,
    tax_year INTEGER NOT NULL CHECK (tax_year BETWEEN 2000 AND 2200),
    reason TEXT NOT NULL CHECK (reason <> ''),
    returned BIGINT NOT NULL CHECK (returned >= 0),
    until DATE,
    created_by BIGINT NOT NULL REFERENCES users (id) ON DELETE RESTRICT,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (employee_id, tax_year)
);

-- What an employee had in a tax year before it was paid with Odyssey.
CREATE TABLE payroll_tax_openings (
    employee_id BIGINT NOT NULL REFERENCES hr_employees (id) ON DELETE CASCADE,
    tax_year INTEGER NOT NULL CHECK (tax_year BETWEEN 2000 AND 2200),
    months INTEGER NOT NULL CHECK (months BETWEEN 0 AND 12),
    gross BIGINT NOT NULL CHECK (gross >= 0),
    pension BIGINT NOT NULL CHECK (pension >= 0),
    withheld BIGINT NOT NULL CHECK (withheld >= 0),
    source TEXT NOT NULL,
    created_by BIGINT NOT NULL REFERENCES users (id) ON DELETE RESTRICT,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (employee_id, tax_year)
);
