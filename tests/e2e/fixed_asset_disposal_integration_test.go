//go:build integration

package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/accounting/journals"
	"github.com/odyssey-erp/odyssey-erp/internal/accounting/shared"
	closepkg "github.com/odyssey-erp/odyssey-erp/internal/close"
	"github.com/odyssey-erp/odyssey-erp/internal/fixedassets"
	appshared "github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// Fixed-asset disposal and depreciation against a real PostgreSQL.
//
// The whole suite runs in one scratch database created on the PG_DSN server by
// newRC11ScratchDB (dropped when the suite ends; skipped without PG_DSN). That
// isolation matters here: RunMonthlyDepreciation is not company scoped, so on a
// shared database it would also depreciate every other ACTIVE asset. Inside the
// scratch database each case uses its own company, accounts, category, assets
// and its own calendar month(s), and marks its assets FULLY_DEPRECIATED on
// cleanup so later cases' RunMonthlyDepreciation only sees their own assets.
//
// Like the other RC11 suites it must not call t.Parallel() (the cases share the
// ledger tables and sequence numbering) and CI runs the package with -p 1.
//
// The service is built the way cmd/odyssey/main.go builds it: the journal
// service carries the real close service as its guard and an audit logger, and
// fixedassets.Service gets the same close service through WithPeriodGuard.

const (
	faModule    = "FIXED_ASSET_DISPOSAL"
	faDepModule = "FIXED_ASSET_DEPRECIATION"
	faEvent     = "fixed_assets.asset.disposed"
)

// Money used by every case: cost 1200.00, accumulated depreciation 400.00,
// so the net book value is 800.00.
const (
	faCostCents  = 120000
	faAccumCents = 40000
)

type faSuite struct {
	pool *pgxpool.Pool
	svc  *fixedassets.Service
	// depSvc is built like the worker: no audit port, since depreciation posts
	// with PostedBy 0 and audit_logs.actor_id is a NOT NULL FK to users.
	depSvc *fixedassets.Service
	seq    int // fixture counter: unique codes, one month window per fixture
}

type faFixture struct {
	CompanyID int64
	ActorID   int64
	Accounts  struct{ Asset, Accum, Expense, Cash, Gain, Loss int64 }
	Category  int64
	AssetID   int64
	Base      time.Time // first day of this fixture's base month
}

// faSnapshot is everything a rejected disposal must leave untouched.
type faSnapshot struct {
	Journals, SourceLinks, Disposals, Outbox int
	Asset                                    faAssetRow
}

// faAssetRow is the asset row as text/cents so snapshots compare exactly.
type faAssetRow struct {
	Status           string
	AccumulatedCents int64
	LastDepreciated  *string
	UpdatedAt        string
}

func newFASuite(t *testing.T) *faSuite {
	t.Helper()
	dsn, _, _ := newRC11ScratchDB(t) // skips when PG_DSN is unset
	p, err := pgxpool.New(context.Background(), dsn)
	require.NoError(t, err)
	t.Cleanup(p.Close)

	closeSvc := closepkg.NewService(closepkg.NewRepository(p))
	journalSvc := journals.NewService(journals.NewRepository(p), appshared.NewAuditLogger(p), closeSvc)
	return &faSuite{
		pool:   p,
		svc:    fixedassets.NewService(p, journalSvc).WithPeriodGuard(closeSvc),
		depSvc: fixedassets.NewService(p, journals.NewService(journals.NewRepository(p), nil, nil)).WithPeriodGuard(closeSvc),
	}
}

func faMonth(i int) time.Time { return time.Date(2030, time.Month(1+i), 1, 0, 0, 0, 0, time.UTC) }

func (s *faSuite) scan(t *testing.T, dst any, sql string, args ...any) {
	t.Helper()
	require.NoError(t, s.pool.QueryRow(context.Background(), sql, args...).Scan(dst), sql)
}

func (s *faSuite) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	_, err := s.pool.Exec(context.Background(), sql, args...)
	require.NoError(t, err, sql)
}

func (s *faSuite) count(t *testing.T, sql string, args ...any) int {
	t.Helper()
	var n int
	s.scan(t, &n, sql, args...)
	return n
}

// newFixture creates one company with a fixed-asset category and one ACTIVE
// asset (cost 1200.00, accumulated 400.00, in service on the first day of the
// fixture's base month). withGain/withLoss/withCash control which optional
// category accounts exist. Each fixture owns months base .. base+2 (3 slots).
func (s *faSuite) newFixture(t *testing.T, withGain, withLoss, withCash bool) faFixture {
	t.Helper()
	s.seq++
	n := s.seq
	f := faFixture{Base: faMonth(n * 3)}
	tag := fmt.Sprintf("FA%d", n)

	s.scan(t, &f.CompanyID, `INSERT INTO companies(code,name,base_currency) VALUES($1,'FA disposal integration','IDR') RETURNING id`, tag)
	s.scan(t, &f.ActorID, `INSERT INTO users(email,password_hash) VALUES($1,'integration') RETURNING id`, strings.ToLower(tag)+"@example.test")

	account := func(dst *int64, suffix, typ string) {
		s.scan(t, dst, `INSERT INTO accounts(code,name,type) VALUES($1,$2,$3::account_type) RETURNING id`, tag+"-"+suffix, "FA "+suffix, typ)
	}
	account(&f.Accounts.Asset, "AS", "ASSET")
	account(&f.Accounts.Accum, "AD", "ASSET")
	account(&f.Accounts.Expense, "DE", "EXPENSE")
	account(&f.Accounts.Cash, "CA", "ASSET")
	account(&f.Accounts.Gain, "GA", "REVENUE")
	account(&f.Accounts.Loss, "LO", "EXPENSE")

	optional := func(on bool, id int64) any {
		if on {
			return id
		}
		return nil
	}
	s.scan(t, &f.Category, `INSERT INTO fixed_asset_categories(company_id,code,name,asset_account_id,accumulated_depreciation_account_id,depreciation_expense_account_id,useful_life_months,
 disposal_gain_account_id,disposal_loss_account_id,cash_proceeds_account_id)
 VALUES($1,$2,'FA category',$3,$4,$5,12,$6,$7,$8) RETURNING id`,
		f.CompanyID, tag, f.Accounts.Asset, f.Accounts.Accum, f.Accounts.Expense,
		optional(withGain, f.Accounts.Gain), optional(withLoss, f.Accounts.Loss), optional(withCash, f.Accounts.Cash))

	f.AssetID = s.newAsset(t, f, f.CompanyID, "1", f.Base, faAccumCents)

	t.Cleanup(func() {
		_, err := s.pool.Exec(context.Background(), `UPDATE fixed_assets SET status='FULLY_DEPRECIATED' WHERE company_id=$1 AND status='ACTIVE'`, f.CompanyID)
		if err != nil {
			t.Logf("cleanup assets of company %d: %v", f.CompanyID, err)
		}
	})
	return f
}

// newAsset inserts an ACTIVE asset (cost 1200.00, life 12, residual 0).
func (s *faSuite) newAsset(t *testing.T, f faFixture, companyID int64, number string, inService time.Time, accumulatedCents int64) int64 {
	t.Helper()
	var id int64
	s.scan(t, &id, `INSERT INTO fixed_assets(company_id,category_id,number,name,acquisition_date,in_service_date,acquisition_cost,residual_value,useful_life_months,accumulated_depreciation)
 VALUES($1,$2,$3,'Press '||$3,$4,$4,1200,0,12,$5::numeric/100) RETURNING id`,
		companyID, f.Category, fmt.Sprintf("N%d-%s", f.CompanyID, number), inService, accumulatedCents)
	return id
}

// newPeriod inserts the ledger period for the month of `month` (status in
// periods: OPEN/CLOSED/LOCKED) and, unless accountingStatus is empty, the
// matching close-management accounting_periods row (OPEN/SOFT_CLOSED/HARD_CLOSED).
func (s *faSuite) newPeriod(t *testing.T, f faFixture, month time.Time, ledgerStatus, accountingStatus string) int64 {
	t.Helper()
	var id int64
	s.scan(t, &id, `INSERT INTO periods(code,start_date,end_date,status)
 VALUES('FA'||to_char($1::date,'YYYYMM'), $1::date, ($1::date + interval '1 month - 1 day')::date, $2::period_status) RETURNING id`, month, ledgerStatus)
	if accountingStatus != "" {
		s.exec(t, `INSERT INTO accounting_periods(period_id,company_id,name,start_date,end_date,status)
 SELECT id,$2,code,start_date,end_date,$3::accounting_period_status FROM periods WHERE id=$1`, id, f.CompanyID, accountingStatus)
	}
	return id
}

func (s *faSuite) assetRow(t *testing.T, assetID int64) faAssetRow {
	t.Helper()
	var r faAssetRow
	s.scan(t, &r.Status, `SELECT status FROM fixed_assets WHERE id=$1`, assetID)
	s.scan(t, &r.AccumulatedCents, `SELECT ROUND(accumulated_depreciation*100)::bigint FROM fixed_assets WHERE id=$1`, assetID)
	s.scan(t, &r.LastDepreciated, `SELECT last_depreciated_on::text FROM fixed_assets WHERE id=$1`, assetID)
	s.scan(t, &r.UpdatedAt, `SELECT updated_at::text FROM fixed_assets WHERE id=$1`, assetID)
	return r
}

func (s *faSuite) snapshot(t *testing.T, assetID int64) faSnapshot {
	t.Helper()
	var sn faSnapshot
	sn.Journals = s.count(t, `SELECT COUNT(*) FROM journal_entries`)
	sn.SourceLinks = s.count(t, `SELECT COUNT(*) FROM source_links`)
	sn.Disposals = s.count(t, `SELECT COUNT(*) FROM fixed_asset_disposals`)
	sn.Outbox = s.count(t, `SELECT COUNT(*) FROM outbox_events`)
	sn.Asset = s.assetRow(t, assetID)
	return sn
}

func faRef(assetID int64) uuid.UUID {
	return uuid.NewSHA1(uuid.Nil, []byte(fmt.Sprintf("asset-disposal:%d", assetID)))
}

func (s *faSuite) dispose(f faFixture, companyID, assetID int64, date time.Time, proceedsCents int64) error {
	return s.svc.Dispose(context.Background(), fixedassets.DisposeInput{
		CompanyID: companyID, AssetID: assetID, Date: date, ProceedsCents: proceedsCents, ActorID: f.ActorID,
	})
}

type faLine struct{ debit, credit int64 } // cents

// journalLines returns account id -> total debit/credit cents of one entry.
func (s *faSuite) journalLines(t *testing.T, entryID int64) map[int64]faLine {
	t.Helper()
	rows, err := s.pool.Query(context.Background(), `SELECT account_id, ROUND(debit*100)::bigint, ROUND(credit*100)::bigint FROM journal_lines WHERE je_id=$1`, entryID)
	require.NoError(t, err)
	defer rows.Close()
	out := map[int64]faLine{}
	for rows.Next() {
		var acct, d, c int64
		require.NoError(t, rows.Scan(&acct, &d, &c))
		l := out[acct]
		l.debit += d
		l.credit += c
		out[acct] = l
	}
	require.NoError(t, rows.Err())
	return out
}

// requireDisposed asserts the full effect of one successful disposal.
func (s *faSuite) requireDisposed(t *testing.T, f faFixture, date time.Time, proceedsCents int64, want map[int64]faLine) {
	t.Helper()

	// Exactly one POSTED journal for the asset's deterministic source ref.
	var entryID int64
	var status, module string
	var entryDate time.Time
	var postedBy *int64
	require.Equal(t, 1, s.count(t, `SELECT COUNT(*) FROM journal_entries WHERE source_module=$1 AND source_id=$2`, faModule, faRef(f.AssetID)))
	s.scan(t, &entryID, `SELECT id FROM journal_entries WHERE source_module=$1 AND source_id=$2`, faModule, faRef(f.AssetID))
	s.scan(t, &status, `SELECT status::text FROM journal_entries WHERE id=$1`, entryID)
	s.scan(t, &module, `SELECT source_module FROM journal_entries WHERE id=$1`, entryID)
	s.scan(t, &entryDate, `SELECT date FROM journal_entries WHERE id=$1`, entryID)
	s.scan(t, &postedBy, `SELECT posted_by FROM journal_entries WHERE id=$1`, entryID)
	require.Equal(t, "POSTED", status)
	require.True(t, date.Equal(entryDate), "journal date %s, want %s", entryDate, date)
	require.NotNil(t, postedBy)
	require.Equal(t, f.ActorID, *postedBy)
	require.Equal(t, 1, s.count(t, `SELECT COUNT(*) FROM source_links WHERE module=$1 AND ref_id=$2 AND je_id=$3`, faModule, faRef(f.AssetID), entryID))

	// Lines are on the category accounts and balanced.
	got := s.journalLines(t, entryID)
	require.Equal(t, want, got)
	var debit, credit int64
	for _, l := range got {
		debit += l.debit
		credit += l.credit
	}
	require.Equal(t, debit, credit, "journal must balance")

	// One disposal row pointing at the journal.
	require.Equal(t, 1, s.count(t, `SELECT COUNT(*) FROM fixed_asset_disposals WHERE asset_id=$1`, f.AssetID))
	var disposalDate time.Time
	var proceeds, journalID int64
	s.scan(t, &disposalDate, `SELECT disposal_date FROM fixed_asset_disposals WHERE asset_id=$1`, f.AssetID)
	s.scan(t, &proceeds, `SELECT ROUND(proceeds*100)::bigint FROM fixed_asset_disposals WHERE asset_id=$1`, f.AssetID)
	s.scan(t, &journalID, `SELECT journal_entry_id FROM fixed_asset_disposals WHERE asset_id=$1`, f.AssetID)
	require.True(t, date.Equal(disposalDate), "disposal date %s, want %s", disposalDate, date)
	require.Equal(t, proceedsCents, proceeds)
	require.Equal(t, entryID, journalID)

	// Asset is DISPOSED.
	var assetStatus string
	s.scan(t, &assetStatus, `SELECT status FROM fixed_assets WHERE id=$1`, f.AssetID)
	require.Equal(t, "DISPOSED", assetStatus)

	// One outbox event, scoped to the company, with an exact payload.
	require.Equal(t, 1, s.count(t, `SELECT COUNT(*) FROM outbox_events WHERE event_type=$1 AND aggregate_type='fixed_asset' AND aggregate_id=$2 AND company_id=$3`, faEvent, f.AssetID, f.CompanyID))
	var raw []byte
	s.scan(t, &raw, `SELECT payload FROM outbox_events WHERE event_type=$1 AND aggregate_id=$2`, faEvent, f.AssetID)
	var payload struct {
		AssetID  int64       `json:"asset_id"`
		Date     string      `json:"date"`
		Proceeds json.Number `json:"proceeds"`
	}
	require.NoError(t, json.Unmarshal(raw, &payload))
	require.Equal(t, f.AssetID, payload.AssetID)
	require.Equal(t, date.Format(time.RFC3339), payload.Date)
	require.Equal(t, fmt.Sprintf("%d.%02d", proceedsCents/100, proceedsCents%100), payload.Proceeds.String())
}

// requireNothingWritten asserts the snapshot is unchanged since `before`.
func (s *faSuite) requireNothingWritten(t *testing.T, before faSnapshot, assetID int64) {
	t.Helper()
	require.Equal(t, before, s.snapshot(t, assetID), "journals, source_links, fixed_asset_disposals, outbox_events and the asset row must be unchanged")
}

func TestFixedAssetDisposalIntegration(t *testing.T) {
	s := newFASuite(t)

	// (a) Disposal with proceeds above net book value: gain.
	t.Run("a_gain", func(t *testing.T) {
		f := s.newFixture(t, true, true, true)
		s.newPeriod(t, f, f.Base, "OPEN", "OPEN")
		date := f.Base.AddDate(0, 0, 14)

		require.NoError(t, s.dispose(f, f.CompanyID, f.AssetID, date, 100000)) // NBV 800.00, proceeds 1000.00

		s.requireDisposed(t, f, date, 100000, map[int64]faLine{
			f.Accounts.Accum: {debit: faAccumCents},
			f.Accounts.Cash:  {debit: 100000},
			f.Accounts.Asset: {credit: faCostCents},
			f.Accounts.Gain:  {credit: 20000},
		})
	})

	// (b) Disposal with proceeds below net book value: loss.
	t.Run("b_loss", func(t *testing.T) {
		f := s.newFixture(t, true, true, true)
		s.newPeriod(t, f, f.Base, "OPEN", "OPEN")
		date := f.Base.AddDate(0, 0, 14)

		require.NoError(t, s.dispose(f, f.CompanyID, f.AssetID, date, 50000)) // NBV 800.00, proceeds 500.00

		s.requireDisposed(t, f, date, 50000, map[int64]faLine{
			f.Accounts.Accum: {debit: faAccumCents},
			f.Accounts.Cash:  {debit: 50000},
			f.Accounts.Loss:  {debit: 30000},
			f.Accounts.Asset: {credit: faCostCents},
		})
	})

	// (c) A second disposal of the same asset is rejected and posts nothing.
	t.Run("c_second_disposal", func(t *testing.T) {
		f := s.newFixture(t, true, true, true)
		s.newPeriod(t, f, f.Base, "OPEN", "OPEN")
		date := f.Base.AddDate(0, 0, 14)
		require.NoError(t, s.dispose(f, f.CompanyID, f.AssetID, date, 100000))
		before := s.snapshot(t, f.AssetID)

		err := s.dispose(f, f.CompanyID, f.AssetID, date, 100000)

		require.ErrorIs(t, err, fixedassets.ErrAlreadyDisposed)
		s.requireNothingWritten(t, before, f.AssetID)
		require.Equal(t, 1, s.count(t, `SELECT COUNT(*) FROM journal_entries WHERE source_module=$1 AND source_id=$2`, faModule, faRef(f.AssetID)))
	})

	// (c2) A source link already exists for an asset that is still ACTIVE: the
	// pre-check reports the typed error, not a raw unique violation.
	t.Run("c2_source_already_linked", func(t *testing.T) {
		f := s.newFixture(t, true, true, true)
		periodID := s.newPeriod(t, f, f.Base, "OPEN", "OPEN")
		var entryID int64
		s.scan(t, &entryID, `INSERT INTO journal_entries(period_id,date,source_module,source_id,memo,status)
 VALUES($1,$2,$3,$4,'pre-existing link','POSTED') RETURNING id`, periodID, f.Base, faModule, faRef(f.AssetID))
		s.exec(t, `INSERT INTO source_links(module,ref_id,je_id) VALUES($1,$2,$3)`, faModule, faRef(f.AssetID), entryID)
		before := s.snapshot(t, f.AssetID)

		err := s.dispose(f, f.CompanyID, f.AssetID, f.Base.AddDate(0, 0, 14), 100000)

		require.ErrorIs(t, err, shared.ErrSourceAlreadyLinked)
		require.NotContains(t, err.Error(), "uq_source_links", "must be the typed error, not a raw unique violation")
		require.NotContains(t, err.Error(), "23505", "must be the typed error, not a raw unique violation")
		s.requireNothingWritten(t, before, f.AssetID)
	})

	// (d) Another company cannot dispose the asset.
	t.Run("d_other_company", func(t *testing.T) {
		f := s.newFixture(t, true, true, true)
		other := s.newFixture(t, true, true, true)
		s.newPeriod(t, f, f.Base, "OPEN", "OPEN")
		before := s.snapshot(t, f.AssetID)

		err := s.dispose(f, other.CompanyID, f.AssetID, f.Base.AddDate(0, 0, 14), 100000)

		require.ErrorIs(t, err, fixedassets.ErrAssetNotFound)
		s.requireNothingWritten(t, before, f.AssetID)
	})

	// (d2) An asset whose category belongs to another company is not found.
	t.Run("d2_category_other_company", func(t *testing.T) {
		f := s.newFixture(t, true, true, true)
		other := s.newFixture(t, true, true, true)
		s.newPeriod(t, f, f.Base, "OPEN", "OPEN")
		mismatched := f
		mismatched.Category = other.Category
		assetID := s.newAsset(t, mismatched, f.CompanyID, "x", f.Base, faAccumCents)
		before := s.snapshot(t, assetID)

		err := s.dispose(f, f.CompanyID, assetID, f.Base.AddDate(0, 0, 14), 100000)

		require.ErrorIs(t, err, fixedassets.ErrAssetNotFound)
		s.requireNothingWritten(t, before, assetID)
	})

	// (e) No OPEN ledger period covers the date.
	t.Run("e_no_open_period", func(t *testing.T) {
		f := s.newFixture(t, true, true, true)
		// Base month has no period row at all; base+1 has a CLOSED one.
		closedMonth := f.Base.AddDate(0, 1, 0)
		s.newPeriod(t, f, closedMonth, "CLOSED", "SOFT_CLOSED")

		for name, date := range map[string]time.Time{
			"no period row":        f.Base.AddDate(0, 0, 14),
			"closed ledger period": closedMonth.AddDate(0, 0, 14),
		} {
			before := s.snapshot(t, f.AssetID)
			err := s.dispose(f, f.CompanyID, f.AssetID, date, 100000)
			require.ErrorIs(t, err, fixedassets.ErrNoOpenPeriod, name)
			s.requireNothingWritten(t, before, f.AssetID)
		}
	})

	// (f) Gain without a configured gain account.
	t.Run("f_missing_gain_account", func(t *testing.T) {
		f := s.newFixture(t, false, true, true)
		s.newPeriod(t, f, f.Base, "OPEN", "OPEN")
		before := s.snapshot(t, f.AssetID)

		err := s.dispose(f, f.CompanyID, f.AssetID, f.Base.AddDate(0, 0, 14), 100000) // gain of 200.00

		require.ErrorIs(t, err, fixedassets.ErrGainAccountRequired)
		s.requireNothingWritten(t, before, f.AssetID)
	})

	// (g2) Ledger period OPEN, but close management has no row for it.
	t.Run("g2_no_accounting_period_row", func(t *testing.T) {
		f := s.newFixture(t, true, true, true)
		s.newPeriod(t, f, f.Base, "OPEN", "")
		before := s.snapshot(t, f.AssetID)

		err := s.dispose(f, f.CompanyID, f.AssetID, f.Base.AddDate(0, 0, 14), 100000)

		require.ErrorIs(t, err, fixedassets.ErrNoOpenPeriod)
		s.requireNothingWritten(t, before, f.AssetID)
	})

	// (g) Ledger period OPEN, but close management hard-closed it.
	t.Run("g_hard_closed_period", func(t *testing.T) {
		f := s.newFixture(t, true, true, true)
		s.newPeriod(t, f, f.Base, "OPEN", "HARD_CLOSED")
		before := s.snapshot(t, f.AssetID)

		err := s.dispose(f, f.CompanyID, f.AssetID, f.Base.AddDate(0, 0, 14), 100000)

		require.ErrorIs(t, err, shared.ErrPeriodLocked)
		s.requireNothingWritten(t, before, f.AssetID)
	})

	// (h) Disposal dated before depreciation already booked is rejected.
	t.Run("h_date_before_last_depreciation", func(t *testing.T) {
		f := s.newFixture(t, true, true, true)
		// Asset in service from the base month; depreciated for base+1, so the
		// disposal date (last day of the base month) is after in-service but
		// before last_depreciated_on. Both months are open so only the date
		// rule can reject.
		s.newPeriod(t, f, f.Base, "OPEN", "OPEN")
		month := f.Base.AddDate(0, 1, 0)
		s.newPeriod(t, f, month, "OPEN", "OPEN")

		posted, err := s.depSvc.RunMonthlyDepreciation(context.Background(), month)
		require.NoError(t, err)
		require.Equal(t, 1, posted)
		var last time.Time
		s.scan(t, &last, `SELECT last_depreciated_on FROM fixed_assets WHERE id=$1`, f.AssetID)
		require.True(t, month.Equal(last), "last_depreciated_on %s, want %s", last, month)
		before := s.snapshot(t, f.AssetID)

		err = s.dispose(f, f.CompanyID, f.AssetID, month.AddDate(0, 0, -1), 100000)

		require.ErrorIs(t, err, fixedassets.ErrInvalidDisposalDate)
		s.requireNothingWritten(t, before, f.AssetID)
	})

	// (i) A disposed asset is skipped by monthly depreciation; an untouched
	// ACTIVE asset in the same run is depreciated exactly once.
	t.Run("i_depreciation_after_disposal", func(t *testing.T) {
		f := s.newFixture(t, true, true, true)
		s.newPeriod(t, f, f.Base, "OPEN", "OPEN")
		untouched := s.newAsset(t, f, f.CompanyID, "2", f.Base, 0)
		require.NoError(t, s.dispose(f, f.CompanyID, f.AssetID, f.Base, 100000))
		disposed := s.assetRow(t, f.AssetID)

		depJournals := func(assetID int64) int {
			src := uuid.NewSHA1(uuid.Nil, []byte(fmt.Sprintf("asset-depreciation:%d:%s", assetID, f.Base.Format("2006-01"))))
			return s.count(t, `SELECT COUNT(*) FROM journal_entries WHERE source_module=$1 AND source_id=$2`, faDepModule, src)
		}

		posted, err := s.depSvc.RunMonthlyDepreciation(context.Background(), f.Base)
		require.NoError(t, err)
		require.Equal(t, 1, posted, "only the untouched asset is depreciated")

		require.Equal(t, 0, depJournals(f.AssetID), "disposed asset must not be depreciated")
		require.Equal(t, disposed, s.assetRow(t, f.AssetID), "disposed asset row must be unchanged by the run")
		require.Equal(t, 1, depJournals(untouched))
		var accumulated int64
		var last time.Time
		s.scan(t, &accumulated, `SELECT ROUND(accumulated_depreciation*100)::bigint FROM fixed_assets WHERE id=$1`, untouched)
		s.scan(t, &last, `SELECT last_depreciated_on FROM fixed_assets WHERE id=$1`, untouched)
		require.Equal(t, int64(10000), accumulated, "1200.00 over 12 months is 100.00 once")
		require.True(t, f.Base.Equal(last), "last_depreciated_on %s, want %s", last, f.Base)

		// Re-running the same month posts nothing more.
		journalsBefore := s.count(t, `SELECT COUNT(*) FROM journal_entries`)
		posted, err = s.depSvc.RunMonthlyDepreciation(context.Background(), f.Base)
		require.NoError(t, err)
		require.Equal(t, 0, posted)
		require.Equal(t, journalsBefore, s.count(t, `SELECT COUNT(*) FROM journal_entries`))
		require.Equal(t, 1, depJournals(untouched))
		s.scan(t, &accumulated, `SELECT ROUND(accumulated_depreciation*100)::bigint FROM fixed_assets WHERE id=$1`, untouched)
		require.Equal(t, int64(10000), accumulated)
	})
}
