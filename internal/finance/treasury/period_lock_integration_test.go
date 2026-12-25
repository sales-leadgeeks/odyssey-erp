//go:build integration

package treasury

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	closing "github.com/odyssey-erp/odyssey-erp/internal/close"
)

// TestSettlementAndCloseTakeTurns: a settlement being posted holds back the
// close of its period, and finds no period once that is closed.
func TestSettlementAndCloseTakeTurns(t *testing.T) {
	if os.Getenv("PG_DSN") == "" {
		t.Skip("PG_DSN is required")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, os.Getenv("PG_DSN"))
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	id := func(query string, args ...any) int64 {
		t.Helper()
		var v int64
		require.NoError(t, pool.QueryRow(ctx, query, args...).Scan(&v), query)
		return v
	}
	mark := fmt.Sprint(time.Now().UnixNano())
	user := id(`INSERT INTO users(email,password_hash) VALUES($1,'x') RETURNING id`, "lock-"+mark+"@example.test")
	company := id(`INSERT INTO companies(code,name) VALUES($1,'Lock') RETURNING id`, "L"+mark)
	ledger := id(`INSERT INTO periods(code,start_date,end_date) VALUES($1,'2089-05-01','2089-05-31') RETURNING id`, "L"+mark[10:])
	period := id(`INSERT INTO accounting_periods(period_id,company_id,name,start_date,end_date) VALUES($1,$2,'May','2089-05-01','2089-05-31') RETURNING id`, ledger, company)
	service := closing.NewService(closing.NewRepository(pool))
	run, err := service.StartCloseRun(ctx, closing.StartCloseRunInput{CompanyID: company, PeriodID: period, ActorID: user})
	require.NoError(t, err)
	softClose := func(wait time.Duration) error {
		ctx, cancel := context.WithTimeout(ctx, wait)
		defer cancel()
		_, err := service.SoftClose(ctx, closing.TransitionInput{CompanyID: company, RunID: run.ID, ActorID: user})
		return err
	}
	day := time.Date(2089, 5, 31, 15, 0, 0, 0, time.UTC)

	posting, err := pool.Begin(ctx)
	require.NoError(t, err)
	got, err := lockOpenPeriod(ctx, posting, company, day)
	require.NoError(t, err)
	require.Equal(t, ledger, got)
	require.ErrorIs(t, softClose(300*time.Millisecond), context.DeadlineExceeded, "waits for the posting")
	require.NoError(t, posting.Commit(ctx))
	require.NoError(t, softClose(5*time.Second))

	late := func() error {
		return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error { _, err := lockOpenPeriod(ctx, tx, company, day); return err })
	}
	require.ErrorIs(t, late(), pgx.ErrNoRows)
	// Records that disagree about a hard close still keep the ledger shut.
	_, err = pool.Exec(ctx, `UPDATE periods SET status='OPEN' WHERE id=$1`, ledger)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `UPDATE accounting_periods SET status='HARD_CLOSED' WHERE id=$1`, period)
	require.NoError(t, err)
	require.ErrorIs(t, late(), pgx.ErrNoRows)
}
