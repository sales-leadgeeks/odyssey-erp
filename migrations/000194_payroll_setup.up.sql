-- Payroll could only be set up in the database. The pages need some things more:
--
-- A company chooses whether overtime is paid on the base salary alone, as before, or with the fixed
-- allowances.
--
-- Components can be retired, and a deduction can name the account that it is owed to (a cooperative, a
-- loan); without one it stays in payroll payable, as before.
--
-- Each line keeps which deductions it consists of. The table was there and nothing wrote it; rows of
-- the demo data have no component.
ALTER TABLE payroll_company_policies ADD COLUMN overtime_with_allowances BOOLEAN NOT NULL DEFAULT FALSE;
ALTER TABLE payroll_components ADD COLUMN is_active BOOLEAN NOT NULL DEFAULT TRUE;
ALTER TABLE payroll_components ADD COLUMN account_id BIGINT REFERENCES accounts (id) ON DELETE RESTRICT;
ALTER TABLE payroll_run_deductions ADD COLUMN component_id BIGINT REFERENCES payroll_components (id) ON DELETE RESTRICT;
CREATE INDEX idx_payroll_run_deductions_line ON payroll_run_deductions (run_line_id);
CREATE INDEX idx_payroll_adjustments_period ON payroll_adjustments (period_id, employee_id);
CREATE INDEX idx_payroll_recurring_components_assignment ON payroll_recurring_components (assignment_id);
