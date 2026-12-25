//go:build integration

package migrations

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestPayrollMigrationsAgainstExistingData: components and runs of an earlier release stay as they
// are, and rules for the tax of a year are not dropped.
func TestPayrollMigrationsAgainstExistingData(t *testing.T) {
	tx, run := rewind(t, "000196_payroll_payments", "000195_payroll_annual_tax", "000194_payroll_setup")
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

// TestReversedPayrollMigration: a posted run can become reversed and nothing else, and the earlier
// release does not get such runs.
func TestReversedPayrollMigration(t *testing.T) {
	tx, run := rewind(t, "000196_payroll_payments")
	exec := func(query string, args ...any) error {
		_, err := tx.Exec(t.Context(), query, args...)
		return err
	}
	var id int64
	require.NoError(t, tx.QueryRow(t.Context(), `WITH c AS (INSERT INTO companies(code,name) VALUES('PAYREV','x') RETURNING id), u AS (INSERT INTO users(email,password_hash) VALUES('payrev@example.test','x') RETURNING id),
			p AS (INSERT INTO payroll_periods(company_id,code,starts_on,ends_on,pay_date) SELECT id,'P',DATE '2026-07-01',DATE '2026-07-31',DATE '2026-07-31' FROM c RETURNING id),
			o AS (INSERT INTO payroll_company_policies(company_id,rule_version_id,effective_from) SELECT c.id,(SELECT MIN(id) FROM payroll_rule_versions),DATE '2026-01-01' FROM c RETURNING id)
		INSERT INTO payroll_runs(run_uuid,company_id,period_id,tax_rule_version_id,bpjs_rule_version_id,company_policy_id,status,created_by) SELECT gen_random_uuid(),c.id,p.id,(SELECT MIN(id) FROM payroll_rule_versions),(SELECT MIN(id) FROM payroll_rule_versions),o.id,'POSTED',u.id FROM c,u,p,o RETURNING id`).Scan(&id))
	// Its journal has credited the account of the settings; that of another run has not.
	require.NoError(t, exec(`WITH a AS (INSERT INTO accounts(code,name,type) VALUES('PAYREV-1','x','LIABILITY'),('PAYREV-2','x','LIABILITY') RETURNING id,code), r AS (SELECT * FROM payroll_runs WHERE id=$1),
			m AS (INSERT INTO payroll_account_mappings(company_id,mapping_type,account_id) SELECT r.company_id,'PAYROLL_PAYABLE',a.id FROM r,a WHERE a.code='PAYREV-1'),
			p AS (INSERT INTO periods(code,start_date,end_date) VALUES('PAYREV','1990-01-01','1990-01-31') RETURNING id),
			j AS (INSERT INTO journal_entries(period_id,date,source_module,memo,company_id) SELECT p.id,DATE '1990-01-31','PAYROLL',a.code,r.company_id FROM p,r,a RETURNING id,memo),
			l AS (INSERT INTO journal_lines(je_id,account_id,debit,credit) SELECT j.id,a.id,0,5 FROM j JOIN a ON a.code=j.memo),
			o AS (INSERT INTO payroll_runs(run_uuid,company_id,period_id,run_type,tax_rule_version_id,bpjs_rule_version_id,company_policy_id,status,created_by,journal_entry_id) SELECT gen_random_uuid(),r.company_id,r.period_id,'ADJUSTMENT',r.tax_rule_version_id,r.bpjs_rule_version_id,r.company_policy_id,'POSTED',r.created_by,j.id FROM r,j RETURNING id,journal_entry_id)
		INSERT INTO payroll_payment_batches(run_id,instruction_count,total_amount) SELECT id,1,5 FROM o`, id))
	require.NoError(t, run("000196_payroll_payments.up.sql"))
	var accounts string
	require.NoError(t, tx.QueryRow(t.Context(), `SELECT STRING_AGG(e.memo||' '||COALESCE(a.code,'none'),', ' ORDER BY e.memo) FROM payroll_payment_batches b JOIN payroll_runs r ON r.id=b.run_id JOIN journal_entries e ON e.id=r.journal_entry_id LEFT JOIN accounts a ON a.id=b.payable_account_id WHERE e.memo LIKE 'PAYREV-%'`).Scan(&accounts))
	require.Equal(t, "PAYREV-1 PAYREV-1, PAYREV-2 none", accounts)
	for _, change := range []string{`status='DRAFT'`, `status='REVERSED',submitted_at=NOW()`, `submitted_at=NOW()`} {
		require.NoError(t, exec(`SAVEPOINT wrong`))
		require.Error(t, exec(`UPDATE payroll_runs SET `+change+` WHERE id=$1`, id), change)
		require.NoError(t, exec(`ROLLBACK TO wrong`))
	}
	require.NoError(t, exec(`SAVEPOINT posted`))
	require.NoError(t, exec(`UPDATE payroll_runs SET status='REVERSED',updated_at=NOW() WHERE id=$1`, id))
	require.NoError(t, exec(`SAVEPOINT reversed`))
	require.ErrorContains(t, exec(`UPDATE payroll_runs SET status='POSTED' WHERE id=$1`, id), "immutable")
	require.NoError(t, exec(`ROLLBACK TO reversed`))
	require.ErrorContains(t, run("000196_payroll_payments.down.sql"), "paid or reversed")
	require.NoError(t, exec(`ROLLBACK TO posted`))
	require.NoError(t, run("000196_payroll_payments.down.sql"))
}
