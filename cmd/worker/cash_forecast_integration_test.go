//go:build integration

package main

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/hibiken/asynq"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/finance/automation"
	"github.com/odyssey-erp/odyssey-erp/internal/finance/forecasting"
	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/jobs"
)

// TestTheNightMakesForecasts: a company whose forecast is on gets one every night, also when nobody has made a scenario,
// and old ones go, except for the last of each week of two years.
func TestTheNightMakesForecasts(t *testing.T) {
	pool, err := pgxpool.New(t.Context(), os.Getenv("PG_DSN"))
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	text := func(query string, args ...any) (v string) {
		t.Helper()
		require.NoError(t, pool.QueryRow(context.Background(), query, args...).Scan(&v), query)
		return v
	}
	suffix := fmt.Sprint(time.Now().UnixNano())
	on, off := text(`INSERT INTO companies(code,name) VALUES($1,'x') RETURNING id::text`, "N"+suffix), text(`INSERT INTO companies(code,name) VALUES($1,'x') RETURNING id::text`, "F"+suffix)
	_, err = pool.Exec(t.Context(), `UPDATE finance_automation_settings SET cash_forecast_enabled=TRUE,forecast_horizon_weeks=2 WHERE company_id=$1::bigint`, on)
	require.NoError(t, err)

	service := forecasting.NewService(forecasting.NewPGRepository(pool), forecasting.NewBooks(pool), fx.Resolver{Repo: fx.NewRepository(pool)}, nil)
	processor := jobs.NewCashForecastProcessor(service, nil, automation.NewRepository(pool))
	night := func() {
		t.Helper()
		scan := jobs.HandleCashForecastRefreshScanTask(newCashForecastScheduleStore(pool), func(ctx context.Context, companyID, scenarioID int64) error {
			if fmt.Sprint(companyID) != on {
				require.NotEqual(t, off, fmt.Sprint(companyID))
				return nil // of another test
			}
			task, err := jobs.NewCashForecastRefreshTask(companyID, scenarioID)
			require.NoError(t, err)
			return processor.ProcessRefreshTask(ctx, task)
		})
		require.NoError(t, scan(t.Context(), asynq.NewTask(jobs.TypeCashForecastRefreshScan, nil)))
	}
	runs := func() string {
		return text(`SELECT COUNT(*)||' of '||COUNT(DISTINCT scenario_id)||', '||COUNT(*) FILTER (WHERE status='COMPLETED' AND started_by IS NULL) FROM forecast_runs WHERE company_id=$1::bigint`, on)
	}
	night()
	require.Equal(t, "1 of 1, 1", runs())
	_, err = pool.Exec(t.Context(), `INSERT INTO forecast_adjustments(company_id,scenario_id,adjustment_type,description,amount,currency,expected_date,certainty) SELECT company_id,id,'MANUAL','x',a.amount,'IDR',CURRENT_DATE+2,a.certainty FROM forecast_scenarios
		CROSS JOIN (VALUES (-10,'COMMITTED'),(-20,'COMMITTED'),(-5,'PROBABLE')) a(amount,certainty) WHERE company_id=$1::bigint`, on)
	require.NoError(t, err)
	// Only the last run shows its lines; the others keep what each kind of money came to on a day.
	lines := func() string {
		return text(`SELECT STRING_AGG(ref,', ' ORDER BY id) FROM (SELECT r.id,STRING_AGG(TRIM_SCALE(l.amount)::text||CASE l.source_ref WHEN 'sum' THEN ' sum' ELSE '' END,' ' ORDER BY l.amount) AS ref FROM forecast_runs r JOIN forecast_source_lines l ON l.run_id=r.id WHERE r.company_id=$1::bigint GROUP BY r.id) x`, on)
	}
	night()
	require.Equal(t, "-20 -10 -5", lines())
	night()
	require.Equal(t, "-30 sum -5 sum, -20 -10 -5", lines())
	_, err = pool.Exec(t.Context(), `DELETE FROM forecast_runs WHERE company_id=$1::bigint AND id<(SELECT MAX(id) FROM forecast_runs WHERE company_id=$1::bigint)`, on)
	require.NoError(t, err)
	require.Equal(t, "14", text(`SELECT COUNT(*)::text FROM forecast_daily_buckets b JOIN forecast_runs r ON r.id=b.run_id WHERE r.company_id=$1::bigint`, on), "as many weeks as the company says")

	_, err = pool.Exec(t.Context(), `INSERT INTO forecast_runs(company_id,scenario_id,status,as_of) SELECT company_id,id,d.status,DATE_TRUNC('week',CURRENT_DATE)::date-70+d.day FROM forecast_scenarios
		CROSS JOIN (VALUES (0,'COMPLETED'),(3,'COMPLETED'),(5,'INCOMPLETE'),(7,'COMPLETED'),(-700,'COMPLETED')) d(day,status) WHERE company_id=$1::bigint`, on)
	require.NoError(t, err)
	night()
	require.Equal(t, "2 of 1, 3 7", text(`SELECT COUNT(*) FILTER (WHERE as_of=CURRENT_DATE)||' of '||COUNT(DISTINCT scenario_id)||', '||STRING_AGG((as_of-DATE_TRUNC('week',CURRENT_DATE)::date+70)::text,' ' ORDER BY as_of) FILTER (WHERE as_of<CURRENT_DATE) FROM forecast_runs WHERE company_id=$1::bigint`, on))
}
