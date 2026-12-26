//go:build integration

package migrations

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestForecastsBeforeAndAfter000245: a program could store an adjustment of nothing and scenarios of one name before. The
// first changes no forecast and goes, the second get names that people can tell apart.
func TestForecastsBeforeAndAfter000245(t *testing.T) {
	const name = "000245_cash_forecast"
	tx, run := rewind(t, name)
	id := func(query string, args ...any) (out int64) {
		t.Helper()
		require.NoError(t, tx.QueryRow(t.Context(), query, args...).Scan(&out), query)
		return out
	}
	company := id(`INSERT INTO companies(code,name) VALUES('CF245','x') RETURNING id`)
	var last int64
	for range 2 {
		last = id(`INSERT INTO forecast_scenarios(company_id,name,policy_version) VALUES($1,'Base','1') RETURNING id`, company)
	}
	for _, amount := range []string{"0", "-5"} {
		id(`INSERT INTO forecast_adjustments(company_id,scenario_id,adjustment_type,description,amount,currency,expected_date) VALUES($1,$2,'MANUAL','x',$3::numeric,'IDR','2026-01-01') RETURNING id`, company, last, amount)
	}
	require.NoError(t, run(name+".up.sql"))
	require.EqualValues(t, 1, id(`SELECT COUNT(*) FROM forecast_adjustments WHERE company_id=$1 AND amount=-5 AND certainty='PROBABLE'`, company))
	require.EqualValues(t, 1, id(`SELECT COUNT(*) FROM forecast_adjustments WHERE company_id=$1`, company))
	require.EqualValues(t, 2, id(`SELECT COUNT(DISTINCT name) FROM forecast_scenarios WHERE company_id=$1`, company))
	require.NoError(t, run(name+".down.sql"))
	require.NoError(t, run(name+".up.sql"))
}
