package forecasting

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	accountingmoney "github.com/odyssey-erp/odyssey-erp/internal/accounting/money"
	"github.com/odyssey-erp/odyssey-erp/internal/finance/automation"
	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

var (
	// ErrNotFound says that the company has no such scenario or adjustment.
	ErrNotFound = shared.ErrNotFound
	// ErrBusy refuses a second refresh of a scenario while the first is under way.
	ErrBusy = errors.New("forecasting: a refresh is under way")
	// ErrFailed is a refresh that failed; the run says why, so nobody has to try it again at once.
	ErrFailed = errors.New("forecasting: the forecast could not be made")
)

func init() {
	shared.RegisterUserSafeMessage(ErrBusy, "Prakiraan ini sedang dibuat; muat ulang halaman sebentar lagi / This forecast is being made; reload the page in a moment")
}

// States of a run.
const (
	runPending    = "PENDING"
	runCompleted  = "COMPLETED"
	runIncomplete = "INCOMPLETE"
)

type ForecastRun struct {
	ID           int64     `json:"id"`
	CompanyID    int64     `json:"company_id"`
	ScenarioID   int64     `json:"scenario_id"`
	Status       string    `json:"status"`
	AsOf         time.Time `json:"as_of"`
	FxSnapshot   []byte    `json:"fx_snapshot"`
	CompletedAt  time.Time `json:"completed_at"`
	ErrorDetails string    `json:"error_details"`
	Remarks      []Remark  `json:"remarks"`
	StartedAt    time.Time `json:"-"`
}

type ForecastDailyBucket struct {
	ID              int64      `json:"id"`
	RunID           int64      `json:"run_id"`
	Currency        string     `json:"currency"`
	BucketDate      time.Time  `json:"bucket_date"`
	OpeningBalance  fx.Decimal `json:"opening_balance"`
	TotalInflow     fx.Decimal `json:"total_inflow"`
	TotalOutflow    fx.Decimal `json:"total_outflow"`
	ClosingBalance  fx.Decimal `json:"closing_balance"`
	ProbableInflow  fx.Decimal `json:"probable_inflow"` // the part of the inflow that is only probable
	ProbableOutflow fx.Decimal `json:"probable_outflow"`
}

// Bucket is a day of a run in one currency, with what it is made of.
type Bucket struct {
	Currency                          string
	Date                              time.Time
	Opening, Inflow, Outflow, Closing automation.ExactAmount
	ProbableInflow, ProbableOutflow   automation.ExactAmount
	Lines                             []ExpectedCashFlow
}

// Result is what a run that went well leaves.
type Result struct {
	FX       FXSnapshot
	Buckets  []Bucket
	Remarks  []Remark
	Lowest   fx.Decimal // of all money together, in the currency of the company
	LowestOn time.Time
}

type ForecastRunQuery struct {
	CompanyID  int64
	ScenarioID int64
}

// Repository keeps runs.
type Repository interface {
	// Begin writes down that a scenario of a company is refreshed as of a day: ErrNotFound without such a scenario,
	// ErrBusy while somebody else does it.
	Begin(ctx context.Context, companyID, scenarioID int64, asOf time.Time) (ForecastRun, error)
	Complete(ctx context.Context, run ForecastRun, result Result, at time.Time) error
	Fail(ctx context.Context, run ForecastRun, why string, at time.Time) error
	GetLatestForecastRun(ctx context.Context, query ForecastRunQuery) (ForecastRun, error)
	ListForecastDailyBucketsByRun(ctx context.Context, runID int64) ([]ForecastDailyBucket, error)
	ListForecastSourceLinesByRun(ctx context.Context, companyID, runID int64) ([]ForecastSourceLine, error)
}

// FXResolver finds the rate of a currency on a day.
type FXResolver interface {
	Resolve(context.Context, string, string, time.Time) (fx.FXQuote, error)
}

type FXSnapshot struct {
	BaseCurrency string                    `json:"base_currency"`
	RateDate     time.Time                 `json:"rate_date"`
	Rates        map[string]FXSnapshotRate `json:"rates"`
}

type FXSnapshotRate struct {
	Rate   string    `json:"rate"`
	Date   time.Time `json:"date"`
	Source string    `json:"source"`
}

type Service struct {
	repo   Repository
	source Source
	rates  FXResolver
	logger *slog.Logger
	now    func() time.Time
	warn   func(ctx context.Context, companyID, scenarioID int64) error
}

func NewService(repo Repository, source Source, rates FXResolver, logger *slog.Logger) *Service {
	return &Service{repo: repo, source: source, rates: rates, logger: logger, now: time.Now}
}

// SetNow makes the forecast clock deterministic for application-level tests.
func (s *Service) SetNow(now func() time.Time) {
	if now != nil {
		s.now = now
	}
}

// WarnWith tells people about a forecast that falls below what its scenario allows, see Notices.
func (s *Service) WarnWith(warn func(ctx context.Context, companyID, scenarioID int64) error) {
	s.warn = warn
}

// GenerateSnapshot makes the forecast of a scenario for so many weeks. ErrFailed is written down with the run already,
// in words for people.
func (s *Service) GenerateSnapshot(ctx context.Context, companyID int64, scenarioID int64, weeks int) error {
	switch {
	case s.repo == nil:
		return errors.New("forecast repository is not configured")
	case s.source == nil:
		return errors.New("forecast source is not configured")
	case s.rates == nil:
		return errors.New("forecast FX resolver is not configured")
	case companyID <= 0 || scenarioID <= 0 || weeks <= 0:
		return errors.New("company, scenario and weeks are required")
	}
	today := dateOnlyUTC(s.now())
	run, err := s.repo.Begin(ctx, companyID, scenarioID, today)
	if err != nil {
		return err
	}
	result, err := s.compute(ctx, companyID, scenarioID, today, today.AddDate(0, 0, weeks*7))
	if err == nil {
		err = s.repo.Complete(ctx, run, result, s.now())
	}
	if err != nil {
		if s.logger != nil {
			s.logger.ErrorContext(ctx, "cash forecast", slog.Int64("company_id", companyID), slog.Int64("scenario_id", scenarioID), slog.Any("error", err))
		}
		// Also when the person who asked has gone: a run that says nothing would keep others waiting.
		if told := s.repo.Fail(context.WithoutCancel(ctx), run, reason(err), s.now()); told != nil {
			return errors.Join(err, told)
		}
		return fmt.Errorf("%w: %w", ErrFailed, err)
	}
	if s.warn != nil {
		// The forecast is there, so a notice that cannot be sent is tried again with the next one.
		if err := s.warn(ctx, companyID, scenarioID); err != nil && s.logger != nil {
			s.logger.ErrorContext(ctx, "notice of a low cash forecast", slog.Int64("company_id", companyID), slog.Any("error", err))
		}
	}
	return nil
}

// noRate is a currency without a rate that can be used.
type noRate struct {
	currency string
	cause    error
}

func (e *noRate) Error() string { return "rate of " + e.currency + ": " + e.cause.Error() }
func (e *noRate) Unwrap() error { return e.cause }

// reason says in words for people why a run failed.
func reason(err error) string {
	var missing *noRate
	if errors.As(err, &missing) && (errors.Is(err, fx.ErrRateNotFound) || errors.Is(err, fx.ErrRateStale)) {
		return "Tidak ada kurs " + missing.currency + " yang berlaku untuk hari ini; isi di halaman Kurs, lalu perbarui lagi / There is no rate for " + missing.currency + " that holds today; enter one on the page of exchange rates, then refresh again"
	}
	return "Pembukuan tidak dapat dibaca; perbarui lagi, dan bila tetap gagal, beri tahu administrator / The books could not be read; refresh again, and if it still fails, tell an administrator"
}

func (s *Service) compute(ctx context.Context, companyID, scenarioID int64, from, until time.Time) (Result, error) {
	reading, err := s.source.Read(ctx, companyID, scenarioID, from, until)
	if err != nil {
		return Result{}, err
	}
	base, err := fx.Currency(reading.BaseCurrency)
	if err != nil {
		return Result{}, fmt.Errorf("base currency of company %d: %w", companyID, err)
	}
	flows, err := checked(reading.Flows, from, until)
	if err != nil {
		return Result{}, err
	}
	// An account in a currency that nobody uses any more needs no rate.
	used := map[string]bool{base: true}
	for _, flow := range flows {
		used[flow.Currency] = used[flow.Currency] || flow.Amount.Amount.Cmp(nothing) != 0
	}
	flows = slices.DeleteFunc(flows, func(flow ExpectedCashFlow) bool { return !used[flow.Currency] })
	result := Result{FX: FXSnapshot{BaseCurrency: base, RateDate: from, Rates: map[string]FXSnapshotRate{}}, Remarks: reading.Remarks}
	var currencies []string
	for currency, is := range used {
		if !is {
			continue
		}
		currencies = append(currencies, currency)
		quote, err := s.rates.Resolve(ctx, base, currency, from)
		if err != nil {
			return Result{}, &noRate{currency, err}
		}
		result.FX.Rates[currency] = FXSnapshotRate{Rate: quote.Rate.String(), Date: quote.RateDate, Source: quote.Source}
	}
	slices.Sort(currencies)
	result.Buckets = buckets(from, until, currencies, flows)
	days, err := Days(kept(result.Buckets), result.FX, "", true)
	if err != nil {
		return Result{}, err
	}
	low := together(days)
	result.Lowest, result.LowestOn = low.Lowest, low.LowestOn
	return result, nil
}

// checked refuses flows that nobody could make sense of later: without a name, twice, or outside of the horizon.
func checked(flows []ExpectedCashFlow, from, until time.Time) ([]ExpectedCashFlow, error) {
	seen := make(map[string]bool, len(flows))
	list := make([]ExpectedCashFlow, 0, len(flows))
	for i, flow := range flows {
		flow, err := normalizeExpectedCashFlow(flow)
		if err != nil {
			return nil, fmt.Errorf("flow %d: %w", i, err)
		}
		key := string(flow.SourceType) + "\x00" + flow.SourceRef
		if seen[key] {
			return nil, fmt.Errorf("duplicate source %s/%s", flow.SourceType, flow.SourceRef)
		}
		seen[key] = true
		if flow.Date.Before(from) || !flow.Date.Before(until) {
			return nil, fmt.Errorf("flow %s falls outside forecast horizon", flow.SourceRef)
		}
		list = append(list, flow)
	}
	return list, nil
}

// normalizeExpectedCashFlow validates the source-line contract before any
// bucket or source-line row is persisted. Empty source keys, unsupported
// certainty values, and malformed amounts would otherwise make the snapshot
// impossible to reconcile or replace with a later actual event.
func normalizeExpectedCashFlow(flow ExpectedCashFlow) (ExpectedCashFlow, error) {
	sourceType := strings.ToUpper(strings.TrimSpace(string(flow.SourceType)))
	if sourceType == "" {
		return ExpectedCashFlow{}, errors.New("source type is required")
	}
	if len(sourceType) > 50 {
		return ExpectedCashFlow{}, errors.New("source type exceeds 50 characters")
	}
	sourceRef := strings.TrimSpace(flow.SourceRef)
	if sourceRef == "" {
		return ExpectedCashFlow{}, errors.New("source reference is required")
	}
	if len(sourceRef) > 255 {
		return ExpectedCashFlow{}, errors.New("source reference exceeds 255 characters")
	}
	certainty := strings.ToUpper(strings.TrimSpace(string(flow.Certainty)))
	if certainty != string(CertaintyCommitted) && certainty != string(CertaintyProbable) {
		return ExpectedCashFlow{}, fmt.Errorf("certainty must be %s or %s", CertaintyCommitted, CertaintyProbable)
	}
	if flow.Date.IsZero() {
		return ExpectedCashFlow{}, errors.New("expected date is required")
	}
	currency, err := fx.Currency(flow.Currency)
	if err != nil {
		return ExpectedCashFlow{}, fmt.Errorf("invalid flow currency: %w", err)
	}
	amountCurrency, err := fx.Currency(flow.Amount.Currency)
	if err != nil {
		return ExpectedCashFlow{}, fmt.Errorf("invalid amount currency: %w", err)
	}
	if currency != amountCurrency {
		return ExpectedCashFlow{}, fmt.Errorf("amount currency %s does not match flow currency %s", amountCurrency, currency)
	}
	if err := flow.Amount.Validate(); err != nil {
		return ExpectedCashFlow{}, err
	}
	flow.SourceType = SourceType(sourceType)
	flow.SourceRef = sourceRef
	flow.Certainty = Certainty(certainty)
	flow.Currency = currency
	flow.Amount.Currency = currency
	flow.Date = dateOnlyUTC(flow.Date)
	return flow, nil
}

var nothing = accountingmoney.Must("0", 4)

// buckets has a day after the other for each currency, each beginning with what the one before left.
func buckets(from, until time.Time, currencies []string, flows []ExpectedCashFlow) []Bucket {
	days := int(until.Sub(from) / (24 * time.Hour))
	list := make([]Bucket, 0, days*len(currencies))
	first := map[string]int{}
	for _, currency := range currencies {
		first[currency] = len(list)
		for i := range days {
			none := automation.ExactAmount{Amount: nothing, Currency: currency}
			list = append(list, Bucket{Currency: currency, Date: from.AddDate(0, 0, i), Opening: none, Inflow: none, Outflow: none, ProbableInflow: none, ProbableOutflow: none})
		}
	}
	for _, flow := range flows {
		b := &list[first[flow.Currency]+int(flow.Date.Sub(from)/(24*time.Hour))]
		b.Lines = append(b.Lines, flow)
		probable := flow.Certainty == CertaintyProbable
		switch {
		case flow.SourceType.opening():
			b.Opening = b.Opening.Add(flow.Amount)
		case flow.Amount.IsPositive():
			if b.Inflow = b.Inflow.Add(flow.Amount); probable {
				b.ProbableInflow = b.ProbableInflow.Add(flow.Amount)
			}
		default:
			if b.Outflow = b.Outflow.Add(flow.Amount); probable {
				b.ProbableOutflow = b.ProbableOutflow.Add(flow.Amount)
			}
		}
	}
	for i := range list {
		b := &list[i]
		if i != first[b.Currency] {
			b.Opening = list[i-1].Closing
		}
		b.Closing = b.Opening.Add(b.Inflow).Add(b.Outflow)
	}
	return list
}

// kept is what a page reads of buckets later.
func kept(list []Bucket) []ForecastDailyBucket {
	value := func(a automation.ExactAmount) fx.Decimal { return fx.MustDecimal(a.Amount.String()) }
	days := make([]ForecastDailyBucket, len(list))
	for i, b := range list {
		days[i] = ForecastDailyBucket{Currency: b.Currency, BucketDate: b.Date, OpeningBalance: value(b.Opening), TotalInflow: value(b.Inflow), TotalOutflow: value(b.Outflow), ClosingBalance: value(b.Closing), ProbableInflow: value(b.ProbableInflow), ProbableOutflow: value(b.ProbableOutflow)}
	}
	return days
}

func dateOnlyUTC(value time.Time) time.Time {
	return shared.BusinessDate(value) // also of a date, which is midnight in UTC
}
