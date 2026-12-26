package forecasting

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/odyssey-erp/odyssey-erp/internal/finance/automation"
	fxservice "github.com/odyssey-erp/odyssey-erp/internal/fx"
)

type forecastRepoFake struct {
	run               ForecastRun
	result            *Result
	latestBuckets     []ForecastDailyBucket
	latestBucketCalls int
	sourceLines       []ForecastSourceLine
	failures          []string
	latestErr         error
}

func (r *forecastRepoFake) Begin(_ context.Context, companyID, scenarioID int64, asOf time.Time) (ForecastRun, error) {
	if scenarioID != 3 || companyID != 7 {
		return ForecastRun{}, ErrNotFound
	}
	r.run = ForecastRun{ID: 41, CompanyID: companyID, ScenarioID: scenarioID, Status: runPending, AsOf: asOf}
	return r.run, nil
}
func (r *forecastRepoFake) Complete(_ context.Context, _ ForecastRun, result Result, _ time.Time) error {
	r.result = &result
	return nil
}
func (r *forecastRepoFake) Fail(_ context.Context, _ ForecastRun, why string, _ time.Time) error {
	r.failures = append(r.failures, why)
	return nil
}
func (r *forecastRepoFake) GetLatestForecastRun(context.Context, ForecastRunQuery) (ForecastRun, error) {
	return r.run, r.latestErr
}
func (r *forecastRepoFake) ListForecastDailyBucketsByRun(context.Context, int64) ([]ForecastDailyBucket, error) {
	r.latestBucketCalls++
	return r.latestBuckets, nil
}
func (r *forecastRepoFake) ListForecastSourceLinesByRun(context.Context, int64, int64) ([]ForecastSourceLine, error) {
	return r.sourceLines, nil
}

// forecastSourceFake has books in dollars.
type forecastSourceFake struct {
	flows      []ExpectedCashFlow
	err        error
	scenarioID *int64
}

func (r forecastSourceFake) Read(_ context.Context, _, scenarioID int64, _, _ time.Time) (Reading, error) {
	if r.scenarioID != nil {
		*r.scenarioID = scenarioID
	}
	return Reading{BaseCurrency: "USD", Flows: r.flows}, r.err
}

type fxResolverFake struct{}

func (fxResolverFake) Resolve(_ context.Context, base, quote string, date time.Time) (fxservice.FXQuote, error) {
	return fxservice.FXQuote{
		BaseCurrency:  base,
		QuoteCurrency: quote,
		Rate:          fxservice.MustDecimal("1"),
		RateDate:      date,
		Source:        "TEST",
	}, nil
}

type noRates struct{}

func (noRates) Resolve(_ context.Context, base, quote string, day time.Time) (fxservice.FXQuote, error) {
	if base == quote {
		return fxResolverFake{}.Resolve(context.Background(), base, quote, day)
	}
	return fxservice.FXQuote{}, fxservice.ErrRateNotFound
}

func flow(kind SourceType, ref, amount, currency string, day time.Time, certainty Certainty) ExpectedCashFlow {
	exact := automation.MustParseExact(amount)
	exact.Currency = currency
	return ExpectedCashFlow{SourceType: kind, SourceRef: ref, Amount: exact, Currency: currency, Date: day, Certainty: certainty}
}

func TestGenerateSnapshotAggregatesFlowsAndPersistsSourceLines(t *testing.T) {
	date := time.Date(2026, 8, 9, 0, 0, 0, 0, time.UTC)
	repo := &forecastRepoFake{}
	service := NewService(repo, forecastSourceFake{flows: []ExpectedCashFlow{
		flow(SourceTypeBankBalance, "bank-1", "1000", "USD", date, CertaintyCommitted),
		flow(SourceTypeOpenAR, "ar-1", "250", "USD", date, CertaintyProbable),
		flow(SourceTypePostedAP, "ap-1", "-75", "USD", date, CertaintyCommitted),
	}}, fxResolverFake{}, slog.Default())
	service.SetNow(func() time.Time { return date })

	if err := service.GenerateSnapshot(context.Background(), 7, 3, 13); err != nil {
		t.Fatal(err)
	}
	if repo.result == nil || len(repo.result.Buckets) != 13*7 || len(repo.result.Buckets[0].Lines) != 3 {
		t.Fatalf("persisted %#v, want 91 days and 3 lines on the first", repo.result)
	}
	bucket := repo.result.Buckets[0]
	if bucket.Currency != "USD" || !bucket.Date.Equal(date) {
		t.Fatalf("bucket = %#v", bucket)
	}
	if bucket.Opening.Amount.String() != "1000.0000" || bucket.Inflow.Amount.String() != "250.0000" || bucket.Outflow.Amount.String() != "-75.0000" || bucket.Closing.Amount.String() != "1175.0000" {
		t.Fatalf("first bucket roll-forward = %#v", bucket)
	}
	if bucket.ProbableInflow.Amount.String() != "250.0000" || bucket.ProbableOutflow.IsPositive() || bucket.ProbableOutflow.Amount.Cmp(nothing) != 0 {
		t.Fatalf("probable part = %#v", bucket)
	}
	if second := repo.result.Buckets[1].Opening.Amount.String(); second != "1175.0000" {
		t.Fatalf("second bucket opening balance = %s, want 1175", second)
	}
	if len(repo.failures) != 0 || plain(repo.result.Lowest) != "1175.00" {
		t.Fatalf("failures = %v, lowest = %s", repo.failures, plain(repo.result.Lowest))
	}
}

func TestGenerateSnapshotMarksRunIncompleteWhenReaderFails(t *testing.T) {
	repo := &forecastRepoFake{}
	service := NewService(repo, forecastSourceFake{err: errors.New("source unavailable")}, fxResolverFake{}, slog.Default())

	err := service.GenerateSnapshot(context.Background(), 7, 3, 13)
	if !errors.Is(err, ErrFailed) || !strings.Contains(err.Error(), "source unavailable") || repo.run.ID != 41 {
		t.Fatalf("GenerateSnapshot() error = %v, run = %#v", err, repo.run)
	}
	if repo.result != nil || len(repo.failures) != 1 || !strings.Contains(repo.failures[0], "The books could not be read") || strings.Contains(repo.failures[0], "source unavailable") {
		t.Fatalf("failures = %q", repo.failures)
	}
}

func TestGenerateSnapshotSaysWhichRateIsMissing(t *testing.T) {
	date := time.Date(2026, 8, 9, 0, 0, 0, 0, time.UTC)
	repo := &forecastRepoFake{}
	euro := flow(SourceTypeOpenAR, "ar-1", "250", "EUR", date, CertaintyCommitted)
	service := NewService(repo, forecastSourceFake{flows: []ExpectedCashFlow{euro}}, noRates{}, nil)
	service.SetNow(func() time.Time { return date })
	if err := service.GenerateSnapshot(context.Background(), 7, 3, 1); !errors.Is(err, ErrFailed) {
		t.Fatalf("GenerateSnapshot() error = %v", err)
	}
	if len(repo.failures) != 1 || !strings.Contains(repo.failures[0], "no rate for EUR") {
		t.Fatalf("failures = %q", repo.failures)
	}
	// An empty account in a currency that nobody uses needs none.
	service.source = forecastSourceFake{flows: []ExpectedCashFlow{flow(SourceTypeBankBalance, "bank-1", "0", "EUR", date, CertaintyCommitted)}}
	if err := service.GenerateSnapshot(context.Background(), 7, 3, 1); err != nil {
		t.Fatal(err)
	}
}

func TestGenerateSnapshotNeedsItsParts(t *testing.T) {
	repo := &forecastRepoFake{}
	for want, service := range map[string]*Service{
		"repository is not configured":  NewService(nil, forecastSourceFake{}, fxResolverFake{}, nil),
		"source is not configured":      NewService(repo, nil, fxResolverFake{}, nil),
		"FX resolver is not configured": NewService(repo, forecastSourceFake{}, nil, nil),
	} {
		if err := service.GenerateSnapshot(context.Background(), 7, 3, 13); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("GenerateSnapshot() error = %v, want %q", err, want)
		}
	}
	if repo.run.ID != 0 {
		t.Fatalf("run = %#v", repo.run)
	}
}

func TestGenerateSnapshotReadsForItsScenario(t *testing.T) {
	date := time.Date(2026, 8, 9, 0, 0, 0, 0, time.UTC)
	var scenario int64
	adjustment := flow(SourceTypeManualAdjustment, "forecast-adjustment:17", "-125.5000", "usd", date, CertaintyProbable)
	adjustment.Amount.Currency = "USD"
	repo := &forecastRepoFake{}
	service := NewService(repo, forecastSourceFake{flows: []ExpectedCashFlow{adjustment}, scenarioID: &scenario}, fxResolverFake{}, nil)
	service.SetNow(func() time.Time { return date })

	if err := service.GenerateSnapshot(context.Background(), 7, 3, 13); err != nil {
		t.Fatal(err)
	}
	if scenario != 3 {
		t.Fatalf("scenario ID = %d, want 3", scenario)
	}
	if len(repo.result.Buckets[0].Lines) != 1 {
		t.Fatalf("persisted %d source lines, want 1", len(repo.result.Buckets[0].Lines))
	}
	line := repo.result.Buckets[0].Lines[0]
	if line.SourceType != SourceTypeManualAdjustment || line.SourceRef != "forecast-adjustment:17" || line.Certainty != CertaintyProbable || line.Currency != "USD" {
		t.Fatalf("normalized source line = %#v", line)
	}
}

func TestGenerateSnapshotRejectsInvalidOrDuplicateSourceIdentity(t *testing.T) {
	date := time.Date(2026, 8, 9, 0, 0, 0, 0, time.UTC)
	good := flow(SourceTypeOpenAR, "ar:1", "10", "USD", date, CertaintyCommitted)
	unnamed, unsure, again, far := good, good, good, good
	unnamed.SourceRef, unsure.Certainty, again.Date, far.Date = "", "POSSIBLE", date.AddDate(0, 0, 1), date.AddDate(0, 0, 13*7)
	for want, flows := range map[string][]ExpectedCashFlow{
		"source reference is required":            {unnamed},
		"certainty must be COMMITTED or PROBABLE": {unsure},
		"duplicate source":                        {good, again},
		"outside forecast horizon":                {far},
	} {
		repo := &forecastRepoFake{}
		service := NewService(repo, forecastSourceFake{flows: flows}, fxResolverFake{}, nil)
		service.SetNow(func() time.Time { return date })
		if err := service.GenerateSnapshot(context.Background(), 7, 3, 13); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("GenerateSnapshot() error = %v, want %q", err, want)
		}
		if len(repo.failures) != 1 || repo.result != nil {
			t.Fatalf("failures = %#v, want one", repo.failures)
		}
	}
}

func TestGenerateSnapshotRejectsForeignScenarioBeforeCreatingRun(t *testing.T) {
	repo := &forecastRepoFake{}
	service := NewService(repo, forecastSourceFake{}, fxResolverFake{}, nil)
	if err := service.GenerateSnapshot(context.Background(), 8, 3, 13); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GenerateSnapshot() error = %v, want a foreign scenario to be rejected", err)
	}
	if repo.run.ID != 0 || len(repo.failures) != 0 {
		t.Fatalf("foreign scenario created run: %+v", repo.run)
	}
}

// Days and weeks add up in the currency of the company, with and without what is only probable.
func TestPeriodsAddUp(t *testing.T) {
	saturday := time.Date(2026, 8, 8, 0, 0, 0, 0, time.UTC)
	rates := FXSnapshot{BaseCurrency: "IDR", Rates: map[string]FXSnapshotRate{"IDR": {Rate: "1"}, "USD": {Rate: "16000.333"}}}
	days := kept(buckets(saturday, saturday.AddDate(0, 0, 14), []string{"IDR", "USD"}, []ExpectedCashFlow{
		flow(SourceTypeBankBalance, "bank:1", "1000", "IDR", saturday, CertaintyCommitted),
		flow(SourceTypeBankTwice, "twice:1", "-100", "IDR", saturday, CertaintyCommitted),
		flow(SourceTypeBankBalance, "bank:2", "0.1", "USD", saturday, CertaintyCommitted),
		flow(SourceTypePostedAP, "ap:1", "-3000", "IDR", saturday.AddDate(0, 0, 3), CertaintyCommitted),
		flow(SourceTypeOpenAR, "ar:1", "5000", "IDR", saturday.AddDate(0, 0, 4), CertaintyCommitted),
		flow(SourceTypeApprovedPO, "po:1", "-0.2", "USD", saturday.AddDate(0, 0, 9), CertaintyProbable),
	}))
	for _, want := range []struct {
		currency string
		probable bool
		weeks    []string
	}{
		{"", true, []string{"2026-08-08 2500.03 0.00 0.00 2500.03 low 2500.03 on 2026-08-08", "2026-08-10 2500.03 5000.00 -3000.00 4500.03 low -499.97 on 2026-08-11", "2026-08-17 4500.03 0.00 -3200.07 1299.96 low 1299.96 on 2026-08-17"}},
		{"", false, []string{"2026-08-08 2500.03 0.00 0.00 2500.03 low 2500.03 on 2026-08-08", "2026-08-10 2500.03 5000.00 -3000.00 4500.03 low -499.97 on 2026-08-11", "2026-08-17 4500.03 0.00 0.00 4500.03 low 4500.03 on 2026-08-17"}},
		{"USD", true, []string{"2026-08-08 0.10 0.00 0.00 0.10 low 0.10 on 2026-08-08", "2026-08-10 0.10 0.00 0.00 0.10 low 0.10 on 2026-08-10", "2026-08-17 0.10 0.00 -0.20 -0.10 low -0.10 on 2026-08-17"}},
	} {
		list, err := Days(days, rates, want.currency, want.probable)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, w := range Weeks(list) {
			got = append(got, strings.Join([]string{w.From.Format(time.DateOnly), plain(w.Opening), plain(w.In.Add(w.MaybeIn)), plain(w.Out.Add(w.MaybeOut)), plain(w.Closing), "low", plain(w.Lowest), "on", w.LowestOn.Format(time.DateOnly)}, " "))
		}
		if strings.Join(got, "\n") != strings.Join(want.weeks, "\n") {
			t.Errorf("%q %v:\n%s\nwant\n%s", want.currency, want.probable, strings.Join(got, "\n"), strings.Join(want.weeks, "\n"))
		}
	}
	if _, err := Days(days, FXSnapshot{BaseCurrency: "IDR"}, "", true); err == nil {
		t.Error("a currency without a rate was passed over")
	}
}
