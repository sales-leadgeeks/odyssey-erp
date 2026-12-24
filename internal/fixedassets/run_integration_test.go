//go:build integration

package fixedassets

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/accounting/assets"
	"github.com/odyssey-erp/odyssey-erp/internal/accounting/journals"
	"github.com/odyssey-erp/odyssey-erp/internal/accounting/shared"
	closepkg "github.com/odyssey-erp/odyssey-erp/internal/close"
)

type ledgerFixture struct {
	t        *testing.T
	pool     *pgxpool.Pool
	company  int64
	category int64
	accounts [4]int64
	suffix   string
}

func newLedgerFixture(t *testing.T, maxConns int32) *ledgerFixture {
	t.Helper()
	if os.Getenv("PG_DSN") == "" {
		t.Skip("PG_DSN is required")
	}
	cfg, err := pgxpool.ParseConfig(os.Getenv("PG_DSN"))
	require.NoError(t, err)
	cfg.MaxConns = maxConns
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	f := &ledgerFixture{t: t, pool: pool, suffix: fmt.Sprint(time.Now().UnixNano())[6:]}
	f.company = f.id(`INSERT INTO companies(code,name) VALUES($1,'Assets') RETURNING id`, "FA"+f.suffix)
	for i := range f.accounts {
		f.accounts[i] = f.id(`INSERT INTO accounts(code,name,type,company_id) VALUES($1,$1,'ASSET',$2) RETURNING id`, fmt.Sprintf("FA%d-%s", i, f.suffix), f.company)
	}
	f.category = f.newCategory(f.company, "C")
	return f
}

func (f *ledgerFixture) id(query string, args ...any) int64 {
	f.t.Helper()
	var v int64
	require.NoError(f.t, f.pool.QueryRow(context.Background(), query, args...).Scan(&v), query)
	return v
}

func (f *ledgerFixture) newCategory(company int64, code string) int64 {
	a := f.accounts
	return f.id(`INSERT INTO fixed_asset_categories(company_id,code,name,asset_account_id,accumulated_depreciation_account_id,depreciation_expense_account_id,cash_proceeds_account_id,disposal_gain_account_id,disposal_loss_account_id,useful_life_months,residual_rate)
		VALUES($1,$2,'x',$3,$4,$5,$6,$6,$6,12,10) RETURNING id`, company, code, a[0], a[1], a[2], a[3])
}

// period returns the ledger period for a month no seed uses.
func (f *ledgerFixture) period(year, month int) int64 {
	first := fmt.Sprintf("%d-%02d-01", year, month)
	ledger := f.id(`INSERT INTO periods(code,start_date,end_date) VALUES($1,$2::date,($2::date+INTERVAL '1 month')::date-1) RETURNING id`, fmt.Sprintf("%d%02d%s", year, month, f.suffix), first)
	f.id(`INSERT INTO accounting_periods(period_id,company_id,name,start_date,end_date) SELECT id,$2,code,start_date,end_date FROM periods WHERE id=$1 RETURNING id`, ledger, f.company)
	return ledger
}

func (f *ledgerFixture) asset(number string) int64 {
	return f.id(`INSERT INTO fixed_assets(company_id,category_id,number,name,acquisition_date,in_service_date,acquisition_cost,useful_life_months) VALUES($1,$2,$3,$3,'2090-01-01','2090-01-01',1200,12) RETURNING id`, f.company, f.category, number+f.suffix)
}

func (f *ledgerFixture) service() *Service {
	return NewService(f.pool, journals.NewService(journals.NewRepository(f.pool), nil, nil)).WithPeriodGuard(closepkg.NewService(closepkg.NewRepository(f.pool)))
}

func TestOneStaleSourceLinkDoesNotStopTheDepreciationRun(t *testing.T) {
	f := newLedgerFixture(t, 4)
	ledger := f.period(2093, 1)
	first, stale, last := f.asset("A"), f.asset("B"), f.asset("C")
	entry := f.id(`INSERT INTO journal_entries(period_id,date,source_module,source_id,memo,status) VALUES($1,'2093-01-01','X',$2,'stale','POSTED') RETURNING id`, ledger, uuid.New())
	f.id(`INSERT INTO source_links(module,ref_id,je_id) VALUES($1,$2,$3) RETURNING je_id`, sourceModuleDepreciation, uuid.NewSHA1(uuid.Nil, []byte(fmt.Sprintf("asset-depreciation:%d:2093-01", stale))), entry)

	month := time.Date(2093, 1, 15, 0, 0, 0, 0, time.UTC)
	_, err := f.service().RunMonthlyDepreciation(t.Context(), month)
	require.ErrorIs(t, err, shared.ErrSourceAlreadyLinked)
	require.ErrorContains(t, err, fmt.Sprintf("asset %d", stale))
	accumulated := func(asset int64) int64 {
		return f.id(`SELECT ROUND(accumulated_depreciation)::bigint FROM fixed_assets WHERE id=$1`, asset)
	}
	require.EqualValues(t, 100, accumulated(first))
	require.EqualValues(t, 100, accumulated(last), "assets after the failing one are posted")
	require.Zero(t, accumulated(stale))

	_, err = f.service().RunMonthlyDepreciation(t.Context(), month)
	require.Error(t, err)
	require.EqualValues(t, 100, accumulated(first), "a retry posts nothing twice")
}

func TestDisposeWaitsForACloseAndNeedsOneConnection(t *testing.T) {
	f := newLedgerFixture(t, 1)
	user := f.id(`INSERT INTO users(email,password_hash) VALUES($1,'x') RETURNING id`, "fa-"+f.suffix+"@example.test")
	ledger := f.period(2093, 2)
	dispose := func(asset int64) error {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		return f.service().Dispose(ctx, DisposeInput{CompanyID: f.company, AssetID: asset, Date: time.Date(2093, 2, 28, 0, 0, 0, 0, time.UTC), ProceedsCents: 120000, ActorID: user})
	}
	require.NoError(t, dispose(f.asset("D")), "with a pool of one connection")

	// A close that is committed after the disposal looked the period up.
	closing, err := pgx.Connect(t.Context(), os.Getenv("PG_DSN"))
	require.NoError(t, err)
	defer func() { _ = closing.Close(context.Background()) }()
	tx, err := closing.Begin(t.Context())
	require.NoError(t, err)
	_, err = tx.Exec(t.Context(), `UPDATE periods SET status='CLOSED' WHERE id=$1`, ledger)
	require.NoError(t, err)
	asset := f.asset("E")
	result := make(chan error, 1)
	go func() { result <- dispose(asset) }()
	require.Eventually(t, func() bool {
		var waiting bool
		require.NoError(t, closing.QueryRow(t.Context(), `SELECT EXISTS(SELECT 1 FROM pg_locks WHERE NOT granted)`).Scan(&waiting))
		return waiting
	}, 5*time.Second, 20*time.Millisecond, "the disposal waits on the period")
	require.NoError(t, tx.Commit(t.Context()))
	require.ErrorIs(t, <-result, ErrNoOpenPeriod)
	require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM fixed_assets WHERE id=$1 AND status='ACTIVE'`, asset))
}

func TestCreateAssetTakesItsCategoryFromTheCompany(t *testing.T) {
	f := newLedgerFixture(t, 4)
	other := f.id(`INSERT INTO companies(code,name) VALUES($1,'Other') RETURNING id`, "FB"+f.suffix)
	foreign := f.newCategory(other, "C")
	inactive := f.newCategory(f.company, "OLD")
	f.id(`UPDATE fixed_asset_categories SET is_active=FALSE WHERE id=$1 RETURNING id`, inactive)
	service := assets.NewService(assets.NewRepository(f.pool))
	day := time.Date(2093, 3, 1, 0, 0, 0, 0, time.UTC)
	create := func(category int64) error {
		return service.CreateAsset(t.Context(), f.company, category, "N"+f.suffix, "New", day, day, 1500.55, 12)
	}
	require.ErrorIs(t, create(foreign), assets.ErrCategoryUnavailable)
	require.ErrorIs(t, create(inactive), assets.ErrCategoryUnavailable)
	require.NoError(t, create(f.category))
	require.EqualValues(t, 15006, f.id(`SELECT (residual_value*100)::bigint FROM fixed_assets WHERE number=$1`, "N"+f.suffix), "the category's 10% residual, rounded to cents")
}

// TestPostingInsideACallersTransaction covers what integrations rely on: a
// duplicate is reported, leaves nothing behind, and does not poison the
// caller's transaction.
func TestPostingInsideACallersTransaction(t *testing.T) {
	f := newLedgerFixture(t, 4)
	ledger := f.period(2093, 4)
	service := journals.NewService(journals.NewRepository(f.pool), nil, nil)
	input := func(source uuid.UUID, at time.Time) journals.PostingInput {
		return journals.PostingInput{CompanyID: f.company, PeriodID: ledger, Date: at, SourceModule: "SUITE", SourceID: source, Memo: "suite", Lines: []journals.PostingLineInput{{AccountID: f.accounts[0], Debit: 5}, {AccountID: f.accounts[1], Credit: 5}}}
	}
	entries := func() int64 { return f.id(`SELECT COUNT(*) FROM journal_entries WHERE period_id=$1`, ledger) }
	source := uuid.New()
	lastEvening := time.Date(2093, 4, 30, 21, 45, 0, 0, time.UTC)

	require.NoError(t, pgx.BeginFunc(t.Context(), f.pool, func(tx pgx.Tx) error {
		_, err := service.PostJournalInTx(t.Context(), tx, input(source, lastEvening))
		require.NoError(t, err, "a clock time on the period's last day is inside it")
		_, err = service.PostJournalInTx(t.Context(), tx, input(source, lastEvening))
		require.ErrorIs(t, err, shared.ErrSourceAlreadyLinked)
		_, err = tx.Exec(t.Context(), `UPDATE companies SET name='still usable' WHERE id=$1`, f.company)
		return err
	}))
	require.EqualValues(t, 1, entries())
	require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM companies WHERE id=$1 AND name='still usable'`, f.company))
	_, err := service.PostJournal(t.Context(), input(source, lastEvening))
	require.ErrorIs(t, err, shared.ErrSourceAlreadyLinked)
	_, err = service.PostJournal(t.Context(), input(uuid.New(), lastEvening.AddDate(0, 0, 1)))
	require.ErrorIs(t, err, shared.ErrDateOutOfRange)

	// Hard-closed in close management only: the ledger row still says OPEN.
	f.id(`UPDATE accounting_periods SET status='HARD_CLOSED' WHERE period_id=$1 RETURNING id`, ledger)
	require.ErrorIs(t, pgx.BeginFunc(t.Context(), f.pool, func(tx pgx.Tx) error {
		_, err := service.PostJournalInTx(t.Context(), tx, input(uuid.New(), lastEvening))
		return err
	}), shared.ErrPeriodLocked)
	require.EqualValues(t, 1, entries())
}
