//go:build integration

package migrations

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestPayrollMigrationsAgainstExistingData: components and runs of an earlier release stay as they
// are, and rules for the tax of a year are not dropped.
func TestPayrollMigrationsAgainstExistingData(t *testing.T) {
	tx, run := rewind(t, "000195_payroll_annual_tax", "000194_payroll_setup")
	exec := func(query string, args ...any) error {
		_, err := tx.Exec(t.Context(), query, args...)
		return err
	}
	var company, author int64
	require.NoError(t, tx.QueryRow(t.Context(), `INSERT INTO companies(code,name) VALUES('PAYMIG','x') RETURNING id`).Scan(&company))
	require.NoError(t, tx.QueryRow(t.Context(), `INSERT INTO users(email,password_hash) VALUES('paymig@example.test','x') RETURNING id`).Scan(&author))
	require.NoError(t, exec(`INSERT INTO payroll_components(company_id,code,name,kind) VALUES($1,'OLD','Old','DEDUCTION')`, company))
	require.NoError(t, run("000194_payroll_setup.up.sql"))
	require.NoError(t, run("000195_payroll_annual_tax.up.sql"))
	var active, owed bool
	require.NoError(t, tx.QueryRow(t.Context(), `SELECT is_active,account_id IS NOT NULL FROM payroll_components WHERE company_id=$1`, company).Scan(&active, &owed))
	require.Equal(t, []bool{true, false}, []bool{active, owed})

	require.NoError(t, exec(`INSERT INTO payroll_annual_tax_rules(company_id,from_year,job_expense_rate_bps,job_expense_cap_month,rounding_unit,source,created_by) VALUES($1,2026,500,500000,1000,'x',$2)`, company, author))
	for name, query := range map[string]string{
		"approved by the author": `UPDATE payroll_annual_tax_rules SET reviewed_by=created_by,reviewed_at=NOW()`,
		"two last brackets":      `INSERT INTO payroll_annual_tax_brackets(rule_id,rate_bps) SELECT id,x FROM payroll_annual_tax_rules,(VALUES(500),(600)) v(x)`,
	} {
		require.NoError(t, exec(`SAVEPOINT wrong`))
		require.Error(t, exec(query), name)
		require.NoError(t, exec(`ROLLBACK TO wrong`))
	}
	require.NoError(t, exec(`SAVEPOINT kept`))
	require.ErrorContains(t, run("000195_payroll_annual_tax.down.sql"), "would be lost")
	require.NoError(t, exec(`ROLLBACK TO kept`))
	require.NoError(t, exec(`DELETE FROM payroll_annual_tax_rules`))
	require.NoError(t, run("000195_payroll_annual_tax.down.sql"))
	require.NoError(t, run("000194_payroll_setup.down.sql"))
}
