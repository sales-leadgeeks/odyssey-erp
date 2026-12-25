-- A retired component is offered again, and the account of a deduction is forgotten.
DROP INDEX idx_payroll_recurring_components_assignment;
DROP INDEX idx_payroll_adjustments_period;
DROP INDEX idx_payroll_run_deductions_line;
ALTER TABLE payroll_run_deductions DROP COLUMN component_id;
ALTER TABLE payroll_components DROP COLUMN account_id;
ALTER TABLE payroll_components DROP COLUMN is_active;
ALTER TABLE payroll_company_policies DROP COLUMN overtime_with_allowances;
