//go:build integration

package migrations

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestEveryCompanyGetsItsMonths: a closing row without a company becomes one for each, and what hangs on
// it moves along; a month that one company closed for good stays closed for those that exist. The way
// back makes one row of them again, and closes the month for everybody.
func TestEveryCompanyGetsItsMonths(t *testing.T) {
	const name = "000200_periods_per_company"
	tx, run := rewind(t, name)
	ctx := context.Background()
	id := func(query string, args ...any) int64 {
		t.Helper()
		var v int64
		require.NoError(t, tx.QueryRow(ctx, query, args...).Scan(&v), query)
		return v
	}
	text := func(query string, args ...any) (v string) {
		t.Helper()
		require.NoError(t, tx.QueryRow(ctx, query, args...).Scan(&v), query)
		return v
	}
	exec := func(query string, args ...any) {
		t.Helper()
		_, err := tx.Exec(ctx, query, args...)
		require.NoError(t, err, query)
	}
	a, b := id(`INSERT INTO companies(code,name) VALUES('PER200A','x') RETURNING id`), id(`INSERT INTO companies(code,name) VALUES('PER200B','x') RETURNING id`)
	user := id(`INSERT INTO users(email,password_hash) VALUES('per200@example.test','x') RETURNING id`)
	month := func(code, from, to, ledger string, company any, state string) (period, row int64) {
		t.Helper()
		period = id(`INSERT INTO periods(code,start_date,end_date,status) VALUES($1,$2,$3,$4::period_status) RETURNING id`, code, from, to, ledger)
		row = id(`INSERT INTO accounting_periods(period_id,company_id,name,start_date,end_date,status) VALUES($1,$2,$3,$4,$5,$6::accounting_period_status) RETURNING id`, period, company, code, from, to, state)
		return period, row
	}
	shared, sharedRow := month("PER200-1", "2071-01-01", "2071-01-31", "OPEN", nil, "OPEN")
	soft, softRow := month("PER200-2", "2071-02-01", "2071-02-28", "CLOSED", a, "SOFT_CLOSED")
	hard, hardRow := month("PER200-3", "2071-03-01", "2071-03-31", "LOCKED", a, "HARD_CLOSED")
	bare := id(`INSERT INTO periods(code,start_date,end_date,status) VALUES('PER200-4','2071-04-01','2071-04-30','LOCKED') RETURNING id`)
	runs := [2]int64{}
	for i, company := range []int64{a, b} {
		runs[i] = id(`INSERT INTO period_close_runs(company_id,period_id,status,created_by) VALUES($1,$2,$3::period_close_run_status,$4) RETURNING id`, company, sharedRow, []string{"IN_PROGRESS", "COMPLETED"}[i], user)
	}
	tax := id(`INSERT INTO tax_periods(company_id,accounting_period_id) VALUES($1,$2) RETURNING id`, b, sharedRow)
	taxHard := id(`INSERT INTO tax_periods(company_id,accounting_period_id) VALUES($1,$2) RETURNING id`, b, hardRow)
	rule := id(`INSERT INTO variance_rules(company_id,name,comparison_type,base_period_id,compare_period_id,created_by) VALUES($1,'x','MONTH_OVER_MONTH',$2,$2,$3) RETURNING id`, b, sharedRow, user)
	snapshot := id(`INSERT INTO variance_snapshots(rule_id,period_id) VALUES($1,$2) RETURNING id`, rule, sharedRow)

	// What the release before left behind: a run of B on the row of A, and names that would repeat.
	may, mayRow := month("PER200-5", "2071-05-01", "2071-05-31", "OPEN", a, "OPEN")
	stray := id(`INSERT INTO period_close_runs(company_id,period_id,status,created_by) VALUES($1,$2,'IN_PROGRESS',$3) RETURNING id`, b, mayRow, user)
	june, juneRow := month("PER200-6", "2071-06-01", "2071-06-30", "OPEN", nil, "OPEN")
	july, julyRow := month("PER200-7", "2071-07-01", "2071-07-31", "OPEN", nil, "OPEN")
	exec(`UPDATE accounting_periods SET name='same' WHERE id IN ($1,$2)`, juneRow, julyRow)

	state := func(period int64) string {
		return text(`SELECT ledger_period_status($1,ARRAY[$2::bigint])||' '||ledger_period_status($1,ARRAY[$3::bigint])||' '||ledger_period_status($1,ARRAY[$2,$3]::bigint[])||' '||ledger_period_status($1,NULL)`, period, a, b)
	}
	require.NoError(t, run(name+".up.sql"))
	require.Equal(t, "OPEN OPEN OPEN OPEN", state(shared))
	require.Equal(t, "CLOSED OPEN CLOSED CLOSED", state(soft))
	require.Equal(t, "LOCKED LOCKED LOCKED LOCKED", state(hard))
	require.Equal(t, "LOCKED LOCKED LOCKED LOCKED", state(bare), "closed in the ledger alone")
	require.Zero(t, id(`SELECT COUNT(*) FROM accounting_periods WHERE company_id IS NULL`))
	require.Equal(t, id(`SELECT COUNT(*) FROM companies`), id(`SELECT COUNT(*) FROM accounting_periods WHERE period_id=$1`, shared))
	belongs := `SELECT COUNT(*) FROM accounting_periods p WHERE p.id=$1 AND p.period_id=$2 AND p.company_id=$3`
	for i, company := range []int64{a, b} {
		require.EqualValues(t, 1, id(belongs, id(`SELECT period_id FROM period_close_runs WHERE id=$1`, runs[i]), shared, company))
	}
	require.EqualValues(t, 1, id(belongs, id(`SELECT accounting_period_id FROM tax_periods WHERE id=$1`, tax), shared, b))
	require.EqualValues(t, 1, id(belongs, id(`SELECT base_period_id FROM variance_rules WHERE id=$1 AND base_period_id=compare_period_id`, rule), shared, b))
	require.EqualValues(t, 1, id(belongs, id(`SELECT period_id FROM variance_snapshots WHERE id=$1`, snapshot), shared, b))
	require.Equal(t, softRow, id(`SELECT id FROM accounting_periods WHERE period_id=$1`, soft))
	require.EqualValues(t, 1, id(belongs, id(`SELECT period_id FROM period_close_runs WHERE id=$1`, stray), may, b), "a run stands on the row of its company")
	require.EqualValues(t, 2, id(`SELECT COUNT(DISTINCT name) FROM accounting_periods WHERE company_id=$1 AND period_id IN ($2,$3)`, a, june, july))
	later := id(`INSERT INTO companies(code,name) VALUES('PER200C','x') RETURNING id`)
	require.Equal(t, "OPEN", text(`SELECT ledger_period_status($1,ARRAY[$2::bigint])`, hard, later), "a company that is founded later")

	// The way back: B has closed January by now.
	exec(`UPDATE accounting_periods SET status='HARD_CLOSED' WHERE period_id=$1 AND company_id=$2`, shared, b)
	require.NoError(t, run(name+".down.sql"))
	require.Equal(t, "LOCKED CLOSED LOCKED LOCKED", text(`SELECT STRING_AGG(status::text,' ' ORDER BY start_date) FROM periods WHERE id=ANY($1)`, []int64{shared, soft, hard, bare}))
	for _, period := range []int64{shared, soft, hard} {
		require.EqualValues(t, 1, id(`SELECT COUNT(*) FROM accounting_periods WHERE period_id=$1`, period))
	}
	require.EqualValues(t, 2, id(`SELECT COUNT(*) FROM period_close_runs WHERE id=ANY($1)`, runs[:]), "nothing is lost with the rows")
	require.EqualValues(t, 2, id(`SELECT COUNT(*) FROM tax_periods WHERE id=ANY($1)`, []int64{tax, taxHard}))
	require.EqualValues(t, 1, id(`SELECT COUNT(*) FROM variance_snapshots WHERE id=$1`, snapshot))
	require.NoError(t, run(name+".up.sql"))
	require.Equal(t, "LOCKED LOCKED LOCKED LOCKED", state(shared))
}

// TestTwoCalendarsGoOnAfterTheUpgrade: one company closed calendar months for good, another keeps the 26th to the
// 25th, and a third none. What the first closed must not close the open months of the others.
func TestTwoCalendarsGoOnAfterTheUpgrade(t *testing.T) {
	const name = "000200_periods_per_company"
	tx, run := rewind(t, name)
	ctx := context.Background()
	id := func(query string, args ...any) (v int64) {
		t.Helper()
		require.NoError(t, tx.QueryRow(ctx, query, args...).Scan(&v), query)
		return v
	}
	company := func(code string) int64 {
		return id(`INSERT INTO companies(code,name) VALUES($1,'x') RETURNING id`, code)
	}
	calendar, fiscal, none := company("CAL200A"), company("CAL200B"), company("CAL200C")
	month := func(company any, code, from, to, ledger, state string) {
		t.Helper()
		period := id(`INSERT INTO periods(code,start_date,end_date,status) VALUES($1,$2,$3,$4::period_status) RETURNING id`, code, from, to, ledger)
		id(`INSERT INTO accounting_periods(period_id,company_id,name,start_date,end_date,status) VALUES($1,$2,$3,$4,$5,$6::accounting_period_status) RETURNING id`, period, company, code, from, to, state)
	}
	month(nil, "C200-01", "2072-01-01", "2072-01-31", "LOCKED", "HARD_CLOSED")
	month(fiscal, "F200-02", "2072-01-26", "2072-02-25", "OPEN", "OPEN")
	month(calendar, "C200-02", "2072-02-01", "2072-02-29", "LOCKED", "HARD_CLOSED")
	month(calendar, "C200-03", "2072-03-01", "2072-03-31", "LOCKED", "HARD_CLOSED")
	month(calendar, "C200-04", "2072-04-01", "2072-04-30", "OPEN", "OPEN")
	month(fiscal, "F200-03", "2072-02-26", "2072-03-25", "OPEN", "OPEN")
	month(fiscal, "F200-04", "2072-03-26", "2072-04-25", "OPEN", "OPEN")
	require.NoError(t, run(name+".up.sql"))

	at := func(company int64, day string) (v string) {
		t.Helper()
		require.NoError(t, tx.QueryRow(ctx, `SELECT code||' '||ledger_period_status(id,ARRAY[$1::bigint]) FROM periods WHERE id=ledger_period_of($1,$2::date)`, company, day).Scan(&v))
		return v
	}
	require.Equal(t, "F200-02 OPEN", at(fiscal, "2072-01-28"), "its own month, not the one that belonged to nobody")
	require.Equal(t, "C200-01 LOCKED", at(calendar, "2072-01-28"))
	require.Equal(t, "F200-03 OPEN", at(fiscal, "2072-02-28"))
	require.Equal(t, "F200-04 OPEN", at(fiscal, "2072-04-10"))
	require.Equal(t, "C200-03 LOCKED", at(calendar, "2072-03-28"))
	require.Equal(t, "C200-03 LOCKED", at(none, "2072-03-28"), "closed for everybody then")
	require.Equal(t, "C200-04 OPEN", at(none, "2072-04-10"))
	require.Equal(t, "C200-04 OPEN", at(calendar, "2072-04-10"))
	// Without its own month the copy holds.
	id(`DELETE FROM accounting_periods WHERE company_id=$1 AND name='F200-04' RETURNING id`, fiscal)
	require.Equal(t, "C200-03 LOCKED", at(fiscal, "2072-03-28"))
}
