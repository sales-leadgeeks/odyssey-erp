package jobs

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/hibiken/asynq"
	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/finance/automation"
	"github.com/odyssey-erp/odyssey-erp/internal/finance/forecasting"
	"github.com/odyssey-erp/odyssey-erp/internal/fx"
)

type cashForecastSettingsReaderFake struct {
	settings automation.Settings
	err      error
}

func (f cashForecastSettingsReaderFake) Settings(context.Context, int64) (automation.Settings, error) {
	return f.settings, f.err
}

func TestCashForecastProcessorRejectsUnconfiguredOrInvalidTasks(t *testing.T) {
	validTask := asynq.NewTask(TypeCashForecastRefresh, []byte(`{"company_id":1,"scenario_id":2}`))
	processor := NewCashForecastProcessor(forecasting.NewService(nil, nil, nil, nil), nil, nil)
	tests := []struct {
		name      string
		processor *CashForecastProcessor
		task      *asynq.Task
	}{
		{name: "processor service", processor: NewCashForecastProcessor(nil, nil, nil), task: validTask},
		{name: "nil processor", task: validTask},
		{name: "nil task", processor: processor},
		{name: "malformed payload", processor: processor, task: asynq.NewTask(TypeCashForecastRefresh, []byte("{"))},
		{name: "missing company", processor: processor, task: asynq.NewTask(TypeCashForecastRefresh, []byte(`{"scenario_id":2}`))},
		{name: "missing scenario", processor: processor, task: asynq.NewTask(TypeCashForecastRefresh, []byte(`{"company_id":1}`))},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.processor.ProcessRefreshTask(context.Background(), tt.task)
			require.Error(t, err)
			require.True(t, errors.Is(err, asynq.SkipRetry), "error = %v", err)
		})
	}
}

func TestCashForecastProcessorPropagatesServiceErrorWithoutLogger(t *testing.T) {
	settings := automation.DefaultSettings(1)
	settings.CashForecastEnabled = true
	processor := NewCashForecastProcessor(forecasting.NewService(nil, nil, nil, nil), nil, cashForecastSettingsReaderFake{settings: settings})
	task := asynq.NewTask(TypeCashForecastRefresh, []byte(`{"company_id":1,"scenario_id":2}`))

	err := processor.ProcessRefreshTask(context.Background(), task)
	require.Error(t, err)
	require.Contains(t, err.Error(), "forecast repository is not configured")
}

func TestCashForecastProcessorRechecksCompanyFlagBeforeRefresh(t *testing.T) {
	settings := automation.DefaultSettings(1)
	processor := NewCashForecastProcessor(
		forecasting.NewService(nil, nil, nil, nil),
		nil,
		cashForecastSettingsReaderFake{settings: settings},
	)
	task := asynq.NewTask(TypeCashForecastRefresh, []byte(`{"company_id":1,"scenario_id":2}`))

	err := processor.ProcessRefreshTask(context.Background(), task)
	require.Error(t, err)
	require.ErrorIs(t, err, asynq.SkipRetry)
	require.Contains(t, err.Error(), "is disabled")
}

func TestCashForecastProcessorRetriesSettingsLookupFailure(t *testing.T) {
	processor := NewCashForecastProcessor(
		forecasting.NewService(nil, nil, nil, nil),
		nil,
		cashForecastSettingsReaderFake{err: errors.New("settings unavailable")},
	)
	task := asynq.NewTask(TypeCashForecastRefresh, []byte(`{"company_id":1,"scenario_id":2}`))

	err := processor.ProcessRefreshTask(context.Background(), task)
	require.Error(t, err)
	require.NotErrorIs(t, err, asynq.SkipRetry)
	require.Contains(t, err.Error(), "settings unavailable")
}

func TestCashForecastProcessorRejectsSettingsScopeMismatch(t *testing.T) {
	settings := automation.DefaultSettings(99)
	settings.CashForecastEnabled = true
	processor := NewCashForecastProcessor(
		forecasting.NewService(nil, nil, nil, nil),
		nil,
		cashForecastSettingsReaderFake{settings: settings},
	)
	task := asynq.NewTask(TypeCashForecastRefresh, []byte(`{"company_id":1,"scenario_id":2}`))

	err := processor.ProcessRefreshTask(context.Background(), task)
	require.Error(t, err)
	require.ErrorIs(t, err, asynq.SkipRetry)
	require.Contains(t, err.Error(), "settings company mismatch")
}

// forecastRuns knows scenario 2 of company 1.
type forecastRuns struct {
	forecasting.Repository
	begin, fail error
}

func (r forecastRuns) Begin(_ context.Context, _, scenarioID int64, _ time.Time) (forecasting.ForecastRun, error) {
	if scenarioID != 2 {
		return forecasting.ForecastRun{}, forecasting.ErrNotFound
	}
	return forecasting.ForecastRun{ID: 1}, r.begin
}

func (r forecastRuns) Fail(context.Context, forecasting.ForecastRun, string, time.Time) error {
	return r.fail
}

type brokenBooks struct{}

func (brokenBooks) Read(context.Context, int64, int64, time.Time, time.Time) (forecasting.Reading, error) {
	return forecasting.Reading{}, errors.New("no such column")
}

// What the run says is not tried again by the queue: three failures would only say it three times.
func TestCashForecastProcessorLeavesWhatIsWrittenDown(t *testing.T) {
	settings := automation.DefaultSettings(1)
	settings.CashForecastEnabled = true
	unknown := errors.New("connection lost")
	for name, tt := range map[string]struct {
		runs     forecastRuns
		scenario string
		want     error
	}{
		"failed":            {forecastRuns{}, "2", nil},
		"refreshed already": {forecastRuns{begin: forecasting.ErrBusy}, "2", nil},
		"not written down":  {forecastRuns{fail: unknown}, "2", unknown},
		"cannot begin":      {forecastRuns{begin: unknown}, "2", unknown},
		"gone":              {forecastRuns{}, "3", asynq.SkipRetry},
	} {
		t.Run(name, func(t *testing.T) {
			processor := NewCashForecastProcessor(forecasting.NewService(tt.runs, brokenBooks{}, fx.Resolver{}, nil), nil, cashForecastSettingsReaderFake{settings: settings})
			err := processor.ProcessRefreshTask(context.Background(), asynq.NewTask(TypeCashForecastRefresh, []byte(`{"company_id":1,"scenario_id":`+tt.scenario+`}`)))
			require.ErrorIs(t, err, tt.want)
		})
	}
}
