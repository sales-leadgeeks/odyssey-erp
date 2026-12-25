//go:build integration

package migrations

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestPostedExpenseClaimsKeepTheirRelease: numbers that started again would meet the entries of the ledger.
func TestPostedExpenseClaimsKeepTheirRelease(t *testing.T) {
	const name = "000203_expense_ledger"
	tx, run := rewind(t, name)
	require.NoError(t, run(name+".up.sql"))
	var claim int64
	require.NoError(t, tx.QueryRow(t.Context(), `WITH c AS (INSERT INTO companies(code,name) VALUES('EXP203','x') RETURNING id),
		e AS (INSERT INTO hr_employees(company_id,employee_number,name,email,hire_date) SELECT id,'1','x','exp203@example.test','2020-01-01' FROM c RETURNING id,company_id)
		INSERT INTO hr_expense_claims(company_id,employee_id,claim_date,category,amount,status) SELECT company_id,id,'2020-01-02','x',1,'APPROVED' FROM e RETURNING id`).Scan(&claim))
	_, err := tx.Exec(t.Context(), `UPDATE hr_expense_claims SET posting=1 WHERE id=$1`, claim)
	require.NoError(t, err)
	_, err = tx.Exec(t.Context(), `SAVEPOINT s`)
	require.NoError(t, err)
	require.ErrorContains(t, run(name+".down.sql"), "expense claims were posted")
	_, err = tx.Exec(t.Context(), `ROLLBACK TO s; UPDATE hr_expense_claims SET posting=0 WHERE posting>0`)
	require.NoError(t, err)
	require.NoError(t, run(name+".down.sql"))
	require.NoError(t, run(name+".up.sql"))
}
