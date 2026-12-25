-- The rules and the opening figures were entered by people, and payrolls were calculated with them;
-- the earlier release would withhold by monthly rates in December.
DO $$ BEGIN
    IF EXISTS (SELECT 1 FROM payroll_annual_tax_rules) OR EXISTS (SELECT 1 FROM payroll_tax_openings) OR EXISTS (SELECT 1 FROM payroll_tax_settled) THEN
        RAISE EXCEPTION 'annual tax rules or opening figures would be lost; export and delete them first';
    END IF;
END $$;
DROP INDEX idx_payroll_run_lines_employee;
DROP TABLE payroll_tax_openings;
DROP TABLE payroll_tax_settled;
DROP TABLE payroll_annual_tax_brackets;
DROP TABLE payroll_annual_tax_rules;
