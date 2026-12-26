package fixedassets

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/odyssey-erp/odyssey-erp/internal/accounting/journals"
	"github.com/odyssey-erp/odyssey-erp/internal/accounting/shared"
	closepkg "github.com/odyssey-erp/odyssey-erp/internal/close"
	"github.com/odyssey-erp/odyssey-erp/internal/fx"
)

const (
	sourceModuleDepreciation = "FIXED_ASSET_DEPRECIATION"
	sourceModuleDisposal     = "FIXED_ASSET_DISPOSAL"
	eventAssetDisposed       = "fixed_assets.asset.disposed"
)

// Service owns monthly straight-line depreciation and disposal accounting.
type Service struct {
	db       *pgxpool.Pool
	journals *journals.Service
	guard    journals.PeriodGuard
}

// NewService builds the fixed assets service. RunMonthlyDepreciation posts with
// no actor (PostedBy 0), so the journal service given to a depreciation runner
// must not have a transactional audit port: audit_logs.actor_id is a NOT NULL
// foreign key to users and would reject the system actor. Build it like the
// worker does: journals.NewService(journals.NewRepository(p), nil, nil).
func NewService(db *pgxpool.Pool, journalService *journals.Service) *Service {
	return &Service{db: db, journals: journalService}
}

// WithPeriodGuard sets the optional hard-close guard consulted before posting.
// PostJournalInTx does not call the guard itself, so the service does.
func (s *Service) WithPeriodGuard(g journals.PeriodGuard) *Service {
	s.guard = g
	return s
}

// ensurePeriodOpen calls the optional hard-close guard. A hard-closed period
// maps to shared.ErrPeriodLocked, exactly as journals.Service.PostJournal does;
// a ledger period with no close-management row maps to ErrNoOpenPeriod.
func (s *Service) ensurePeriodOpen(ctx context.Context, companyID, periodID int64) error {
	if s.guard == nil {
		return nil
	}
	if err := s.guard.EnsurePeriodOpenForPosting(ctx, periodID, []int64{companyID}); err != nil {
		switch {
		case errors.Is(err, closepkg.ErrPeriodHardClosed):
			return shared.ErrPeriodLocked
		case errors.Is(err, pgx.ErrNoRows):
			return ErrNoOpenPeriod
		default:
			return fmt.Errorf("fixed assets: check period %d: %w", periodID, err)
		}
	}
	return nil
}

type depreciationCandidate struct {
	assetID, companyID int64
	periodID           int64
}

// RunMonthlyDepreciation posts one journal per eligible asset for the supplied
// month. Each asset is depreciated in its own transaction under the same
// fixed_assets row lock that Dispose takes, so the two cannot interleave.
// Depreciation posts with no actor; do not give this service a journal service
// that has a transactional audit port (see NewService).
func (s *Service) RunMonthlyDepreciation(ctx context.Context, month time.Time) (int, error) {
	if s.db == nil || s.journals == nil {
		return 0, fmt.Errorf("fixed assets not configured")
	}
	month = time.Date(month.Year(), month.Month(), 1, 0, 0, 0, 0, time.UTC)
	rows, err := s.db.Query(ctx, `SELECT a.id,a.company_id,p.id
 FROM fixed_assets a JOIN fixed_asset_categories c ON c.id=a.category_id JOIN periods p ON p.id=ledger_period_of(a.company_id,$1::date)
 WHERE a.status='ACTIVE' AND a.in_service_date <= $1 AND (a.last_depreciated_on IS NULL OR a.last_depreciated_on < $1) AND ledger_period_status(p.id,ARRAY[a.company_id])='OPEN'`, month)
	if err != nil {
		return 0, err
	}
	var candidates []depreciationCandidate
	for rows.Next() {
		var c depreciationCandidate
		if err := rows.Scan(&c.assetID, &c.companyID, &c.periodID); err != nil {
			rows.Close()
			return 0, err
		}
		candidates = append(candidates, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	// One asset that cannot be posted must not hold back the others. The run
	// still fails, naming each of them, so it is retried and reported.
	count := 0
	var failures []error
	for _, c := range candidates {
		posted, err := s.depreciateAsset(ctx, c, month)
		if ctx.Err() != nil {
			return count, errors.Join(append(failures, ctx.Err())...)
		}
		if err != nil {
			failures = append(failures, fmt.Errorf("fixed assets: depreciate asset %d for %s: %w", c.assetID, month.Format("2006-01"), err))
			continue
		}
		if posted {
			count++
		}
	}
	return count, errors.Join(failures...)
}

// depreciateAsset re-reads one asset under a row lock and, if it is still
// ACTIVE and not yet depreciated for the month, posts the journal and updates
// the asset in the same transaction. It reports whether a journal was posted.
func (s *Service) depreciateAsset(ctx context.Context, c depreciationCandidate, month time.Time) (bool, error) {
	// The guard uses the pool, so it runs before this takes a connection and a
	// row lock. The posting re-checks the period under its lock.
	if err := s.ensurePeriodOpen(ctx, c.companyID, c.periodID); err != nil {
		return false, err
	}
	tx, err := s.db.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var expense, accum int64
	var name string
	var life int64
	var costText, residualText, accumulatedText string
	err = tx.QueryRow(ctx, `SELECT a.name,a.acquisition_cost::text,a.residual_value::text,a.useful_life_months::bigint,a.accumulated_depreciation::text,c.depreciation_expense_account_id,c.accumulated_depreciation_account_id
 FROM fixed_assets a JOIN fixed_asset_categories c ON c.id=a.category_id
 WHERE a.id=$1 AND a.status='ACTIVE' AND (a.last_depreciated_on IS NULL OR a.last_depreciated_on < $2)
 FOR UPDATE OF a`, c.assetID, month).Scan(&name, &costText, &residualText, &life, &accumulatedText, &expense, &accum)
	if errors.Is(err, pgx.ErrNoRows) {
		// Disposed or already depreciated for this month meanwhile.
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var figures [3]fx.Decimal
	for i, text := range []string{costText, residualText, accumulatedText} {
		if figures[i], err = fx.ParseDecimal(text); err != nil {
			return false, err
		}
	}
	amount := monthlyDepreciation(figures[0], figures[1], life, figures[2])
	if amount.IsZero() {
		return false, nil
	}
	source := uuid.NewSHA1(uuid.Nil, []byte(fmt.Sprintf("asset-depreciation:%d:%s", c.assetID, month.Format("2006-01"))))
	if _, err := s.journals.PostJournalInTx(ctx, tx, journals.PostingInput{CompanyID: c.companyID, PeriodID: c.periodID, Date: month, SourceModule: sourceModuleDepreciation, SourceID: source, Memo: "Depreciation: " + name, OpenPeriodOnly: true, Lines: []journals.PostingLineInput{{AccountID: expense, DebitDecimal: amount}, {AccountID: accum, CreditDecimal: amount}}}); err != nil {
		return false, err
	}
	if _, err := tx.Exec(ctx, `UPDATE fixed_assets SET accumulated_depreciation=accumulated_depreciation+$1::numeric,last_depreciated_on=$2,status=CASE WHEN accumulated_depreciation+$1::numeric>=acquisition_cost-residual_value THEN 'FULLY_DEPRECIATED' ELSE status END,updated_at=NOW() WHERE id=$3`, amount.String(), month, c.assetID); err != nil {
		return false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return false, err
	}
	return true, nil
}

// monthlyDepreciation is one month of a straight line, in cents, and at most what is left. An asset that has been
// depreciated for some months stands at its share of the whole; the next month brings it to the next share, so that
// cents do not add up and the last month ends the life. One that stands elsewhere, from an earlier system, goes on by
// a month's amount.
func monthlyDepreciation(cost, residual fx.Decimal, usefulLifeMonths int64, accumulated fx.Decimal) fx.Decimal {
	zero, whole := fx.Decimal{}, cost.Sub(residual)
	left := whole.Sub(accumulated)
	if usefulLifeMonths <= 0 || residual.Cmp(zero) < 0 || left.Cmp(zero) <= 0 {
		return zero
	}
	life := fx.MustDecimal(strconv.FormatInt(usefulLifeMonths, 10))
	after := func(months fx.Decimal) fx.Decimal { return whole.Mul(months).Div(life).Round(2) }
	one := fx.MustDecimal("1")
	amount := after(one)
	months := accumulated.Mul(life).Div(whole).Round(0)
	off := after(months).Sub(accumulated) // by the cents that an earlier release has rounded away
	if off.Cmp(zero) < 0 {
		off = zero.Sub(off)
	}
	if off.Cmp(life.Mul(fx.MustDecimal("0.005"))) <= 0 && off.Add(off).Cmp(amount) < 0 {
		amount = after(months.Add(one)).Sub(accumulated)
	}
	if cent := fx.MustDecimal("0.01"); amount.Cmp(cent) < 0 {
		amount = cent // or the asset would never be written off
	}
	if amount.Cmp(left) > 0 {
		return left
	}
	return amount
}

// DisposeInput is one disposal request. CompanyID and ActorID come from the
// session, never from the form.
type DisposeInput struct {
	CompanyID     int64
	AssetID       int64
	Date          time.Time
	ProceedsCents int64
	ActorID       int64
}

func (in DisposeInput) validate() error {
	if in.CompanyID <= 0 || in.AssetID <= 0 || in.ActorID <= 0 || in.ProceedsCents < 0 || in.Date.IsZero() {
		return ErrInvalidDisposalInput
	}
	return nil
}

// disposalPayload keeps the keys of the previous hand-built payload; proceeds
// is an exact JSON number rendered from cents.
type disposalPayload struct {
	AssetID  int64       `json:"asset_id"`
	Date     string      `json:"date"`
	Proceeds json.Number `json:"proceeds"`
}

func disposalSourceID(assetID int64) uuid.UUID {
	return uuid.NewSHA1(uuid.Nil, []byte(fmt.Sprintf("asset-disposal:%d", assetID)))
}

// Dispose posts the derecognition journal, records the disposal, marks the
// asset disposed and emits the outbox event, all in one transaction.
func (s *Service) Dispose(ctx context.Context, in DisposeInput) error {
	if err := in.validate(); err != nil {
		return err
	}
	if s.db == nil || s.journals == nil {
		return fmt.Errorf("fixed assets not configured")
	}
	date := time.Date(in.Date.Year(), in.Date.Month(), in.Date.Day(), 0, 0, 0, 0, time.UTC)

	// Found and checked before the transaction, so nothing waits for a second
	// connection while the asset is locked. OpenPeriodOnly makes the posting
	// re-check it under the period lock, which a concurrent close also takes.
	var periodID int64
	var state string
	periodErr := s.db.QueryRow(ctx, `SELECT id,ledger_period_status(id,ARRAY[$2::bigint]) FROM periods WHERE id=ledger_period_of($2,$1::date)`, date, in.CompanyID).Scan(&periodID, &state)
	switch {
	case errors.Is(periodErr, pgx.ErrNoRows):
		periodErr = ErrNoOpenPeriod
	case periodErr != nil:
		return fmt.Errorf("fixed assets: find period: %w", periodErr)
	case state == "LOCKED":
		periodErr = shared.ErrPeriodLocked
	case state != "OPEN":
		periodErr = ErrNoOpenPeriod
	default:
		periodErr = s.ensurePeriodOpen(ctx, in.CompanyID, periodID)
	}

	// READ COMMITTED: a lock that had to wait re-reads the committed row.
	tx, err := s.db.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var acc disposalAccounts
	var name, status string
	var costCents, accumulatedCents int64
	var inService time.Time
	var lastDepreciated *time.Time
	err = tx.QueryRow(ctx, `SELECT a.name,c.asset_account_id,c.accumulated_depreciation_account_id,COALESCE(c.cash_proceeds_account_id,0),COALESCE(c.disposal_gain_account_id,0),COALESCE(c.disposal_loss_account_id,0),
 ROUND(a.acquisition_cost*100)::bigint,ROUND(a.accumulated_depreciation*100)::bigint,a.in_service_date,a.last_depreciated_on,a.status
 FROM fixed_assets a JOIN fixed_asset_categories c ON c.id=a.category_id AND c.company_id=a.company_id
 WHERE a.id=$1 AND a.company_id=$2
 FOR UPDATE OF a`, in.AssetID, in.CompanyID).Scan(&name, &acc.Asset, &acc.Accumulated, &acc.Cash, &acc.Gain, &acc.Loss, &costCents, &accumulatedCents, &inService, &lastDepreciated, &status)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrAssetNotFound
	}
	if err != nil {
		return fmt.Errorf("fixed assets: load asset %d: %w", in.AssetID, err)
	}
	if status == "DISPOSED" {
		return ErrAlreadyDisposed
	}
	if date.Before(inService) || (lastDepreciated != nil && date.Before(*lastDepreciated)) {
		return ErrInvalidDisposalDate
	}
	// Reported only now: an asset that is missing or already disposed says so
	// first, whatever its period.
	if periodErr != nil {
		return periodErr
	}

	lines, err := disposalLines(costCents, accumulatedCents, in.ProceedsCents, acc)
	if err != nil {
		return err
	}

	entry, err := s.journals.PostJournalInTx(ctx, tx, journals.PostingInput{
		CompanyID:      in.CompanyID,
		PeriodID:       periodID,
		Date:           date,
		SourceModule:   sourceModuleDisposal,
		SourceID:       disposalSourceID(in.AssetID),
		OpenPeriodOnly: true,
		Memo:           "Disposal: " + name,
		PostedBy:       in.ActorID,
		Lines:          lines,
	})
	if errors.Is(err, shared.ErrInvalidPeriod) {
		return ErrNoOpenPeriod
	}
	if err != nil {
		return err
	}

	if _, err := tx.Exec(ctx, `INSERT INTO fixed_asset_disposals(asset_id,disposal_date,proceeds,journal_entry_id) VALUES($1,$2,$3::numeric/100,$4)`, in.AssetID, date, in.ProceedsCents, entry.ID); err != nil {
		return fmt.Errorf("fixed assets: record disposal: %w", err)
	}
	tag, err := tx.Exec(ctx, `UPDATE fixed_assets SET status='DISPOSED',updated_at=NOW() WHERE id=$1 AND company_id=$2`, in.AssetID, in.CompanyID)
	if err != nil {
		return fmt.Errorf("fixed assets: mark disposed: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return ErrAssetNotFound
	}
	payload, err := json.Marshal(disposalPayload{
		AssetID:  in.AssetID,
		Date:     date.Format(time.RFC3339),
		Proceeds: json.Number(formatCents(in.ProceedsCents)),
	})
	if err != nil {
		return fmt.Errorf("fixed assets: encode event: %w", err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO outbox_events (company_id, correlation_id, event_type, aggregate_type, aggregate_id, payload)
 VALUES ($1, gen_random_uuid(), $2, 'fixed_asset', $3, $4::jsonb)`, in.CompanyID, eventAssetDisposed, in.AssetID, string(payload)); err != nil {
		return fmt.Errorf("fixed assets: enqueue event: %w", err)
	}
	return tx.Commit(ctx)
}
