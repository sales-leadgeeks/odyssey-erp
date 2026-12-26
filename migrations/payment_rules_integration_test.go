//go:build integration

package migrations

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestOneSetOfPaymentRules000227: of several rules of a company the newest stay, as programs have read them so far.
// Rules and calendars of nobody go, and a calendar of another company is let go.
func TestOneSetOfPaymentRules000227(t *testing.T) {
	const name = "000227_payment_rules"
	tx, run := rewind(t, name)
	exec := func(query string, args ...any) {
		t.Helper()
		_, err := tx.Exec(t.Context(), query, args...)
		require.NoError(t, err, query)
	}
	id := func(query string, args ...any) (out int64) {
		t.Helper()
		require.NoError(t, tx.QueryRow(t.Context(), query, args...).Scan(&out), query)
		return out
	}
	ours, theirs := id(`INSERT INTO companies(code,name) VALUES('PR227','x') RETURNING id`), id(`INSERT INTO companies(code,name) VALUES('PS227','x') RETURNING id`)
	calendar := id(`INSERT INTO treasury_payment_calendars(company_id,name) VALUES($1,'x') RETURNING id`, ours)
	exec(`INSERT INTO treasury_payment_calendars(company_id,name) VALUES(-1,'x')`)
	exec(`INSERT INTO treasury_payment_calendar_holidays(calendar_id,holiday_date) VALUES($1,'2026-08-17'),($1,'2026-08-17'),($1,'2026-12-25')`, calendar)
	exec(`INSERT INTO treasury_payment_policies(company_id,calendar_id,max_item_amount,updated_at) VALUES($1,$2,100,'2026-01-01'),($1,$2,200,'2026-03-01'),($1,NULL,300,'2026-02-01'),($3,$2,400,'2026-01-01'),(-1,NULL,500,'2026-01-01')`, ours, calendar, theirs)
	exec(`INSERT INTO treasury_payment_policies(company_id,max_item_amount,updated_at) VALUES($1,600,'2026-01-01')`, theirs) // of the same moment, and written later

	odd := id(`INSERT INTO companies(code,name) VALUES('PT227','x') RETURNING id`)
	exec(`INSERT INTO treasury_payment_policies(company_id,max_item_amount,max_batch_amount,cut_off_time,requires_maker_checker) VALUES($1,0,50,'24:00',FALSE)`, odd)

	for range 2 {
		require.NoError(t, run(name+".up.sql"))
		var left string
		require.NoError(t, tx.QueryRow(t.Context(), `SELECT STRING_AGG(max_item_amount::int||' '||(calendar_id IS NOT NULL),', ' ORDER BY max_item_amount) FROM treasury_payment_policies WHERE company_id IN ($1,$2,-1)`, ours, theirs).Scan(&left))
		require.Equal(t, "200 true, 600 false", left)
		require.NoError(t, tx.QueryRow(t.Context(), `SELECT CONCAT_WS(' ',COALESCE(max_item_amount::text,'none'),max_batch_amount::int,COALESCE(cut_off_time::text,'none'),requires_maker_checker) FROM treasury_payment_policies WHERE company_id=$1`, odd).Scan(&left))
		require.Equal(t, "none 50 none t", left, "the settings of the company say that nobody approves what they proposed")
		require.EqualValues(t, 2, id(`SELECT COUNT(*) FROM treasury_payment_calendar_holidays WHERE calendar_id=$1`, calendar))
		require.Zero(t, id(`SELECT COUNT(*) FROM treasury_payment_calendars WHERE company_id=-1`))
		require.NoError(t, run(name+".down.sql"))
	}
	require.NoError(t, run(name+".up.sql"))
	exec(`SAVEPOINT here`)
	_, err := tx.Exec(t.Context(), `INSERT INTO treasury_payment_policies(company_id) VALUES($1)`, ours)
	require.ErrorContains(t, err, "treasury_payment_policies_company_key")
	exec(`ROLLBACK TO SAVEPOINT here`)
	_, err = tx.Exec(t.Context(), `UPDATE treasury_payment_policies SET calendar_id=$1 WHERE company_id=$2`, calendar, theirs)
	require.ErrorContains(t, err, "treasury_payment_policies_calendar_fkey")
}
