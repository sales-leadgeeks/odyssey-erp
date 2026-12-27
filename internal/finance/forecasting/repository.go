package forecasting

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
)

type PGRepository struct {
	db      *pgxpool.Pool
	queries *sqlc.Queries
}

func NewPGRepository(db *pgxpool.Pool) *PGRepository {
	return &PGRepository{db: db, queries: sqlc.New(db)}
}

// Begin implements Repository.
func (r *PGRepository) Begin(ctx context.Context, companyID, scenarioID int64, asOf time.Time) (ForecastRun, error) {
	var run ForecastRun
	err := pgx.BeginFunc(ctx, r.db, func(tx pgx.Tx) error {
		q := sqlc.New(tx)
		busy, err := q.LockForecastScenario(ctx, sqlc.LockForecastScenarioParams{ID: scenarioID, CompanyID: companyID})
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			return ErrNotFound
		case err != nil:
			return err
		case busy:
			return ErrBusy
		}
		who, _ := shared.IdentityFromContext(ctx) // nobody at night
		row, err := q.CreateForecastRun(ctx, sqlc.CreateForecastRunParams{CompanyID: companyID, ScenarioID: scenarioID, AsOf: date(asOf), StartedBy: pgtype.Int8{Int64: who.UserID, Valid: who.UserID > 0}})
		if err != nil {
			return err
		}
		run, err = mapForecastRun(row)
		return err
	})
	return run, err
}

// Fail implements Repository.
func (r *PGRepository) Fail(ctx context.Context, run ForecastRun, why string, at time.Time) error {
	return shared.Changed(r.queries.FailForecastRun(ctx, sqlc.FailForecastRunParams{ID: run.ID, CompanyID: run.CompanyID, CompletedAt: pgtype.Timestamptz{Time: at, Valid: true}, ErrorDetails: pgtype.Text{String: why, Valid: true}}))
}

// Complete implements Repository: all of a run is there, or nothing of it.
func (r *PGRepository) Complete(ctx context.Context, run ForecastRun, result Result, at time.Time) error {
	rates, err := json.Marshal(result.FX)
	if err != nil {
		return err
	}
	remarks, err := json.Marshal(append([]Remark{}, result.Remarks...))
	if err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, r.db, func(tx pgx.Tx) error {
		if err := keepBuckets(ctx, tx, run.ID, result.Buckets); err != nil {
			return err
		}
		q := sqlc.New(tx)
		if err := shared.Changed(q.CompleteForecastRun(ctx, sqlc.CompleteForecastRunParams{ID: run.ID, CompanyID: run.CompanyID, CompletedAt: pgtype.Timestamptz{Time: at, Valid: true}, FxSnapshot: rates, Remarks: remarks, Lowest: plain(result.Lowest), LowestOn: date(result.LowestOn)})); err != nil {
			return err
		}
		if err := q.NoteForecastLow(ctx, sqlc.NoteForecastLowParams{ID: run.ScenarioID, CompanyID: run.CompanyID, RunID: run.ID, Lowest: plain(result.Lowest)}); err != nil {
			return err
		}
		if err := q.ForgetForecastRuns(ctx, sqlc.ForgetForecastRunsParams{CompanyID: run.CompanyID, ScenarioID: run.ScenarioID}); err != nil {
			return err
		}
		return q.SumUpForecastRuns(ctx, sqlc.SumUpForecastRunsParams{CompanyID: run.CompanyID, ScenarioID: run.ScenarioID, ID: run.ID})
	})
}

// keepBuckets stores days and lines with two statements, however many there are.
func keepBuckets(ctx context.Context, tx pgx.Tx, run int64, list []Bucket) error {
	var amounts [6][]string // in the order of the columns
	var currencies []string
	var days []time.Time
	var kinds, refs, labels, sums, certainties, notes []string
	var places []int64
	var due []*time.Time
	for i, b := range list {
		currencies, days = append(currencies, b.Currency), append(days, b.Date)
		for n, amount := range []interface{ String() string }{b.Opening.Amount, b.Inflow.Amount, b.Outflow.Amount, b.Closing.Amount, b.ProbableInflow.Amount, b.ProbableOutflow.Amount} {
			amounts[n] = append(amounts[n], amount.String())
		}
		for _, line := range b.Lines {
			places, kinds, refs, labels = append(places, int64(i+1)), append(kinds, string(line.SourceType)), append(refs, line.SourceRef), append(labels, shared.CleanText(line.Label, 200))
			sums, certainties, notes = append(sums, line.Amount.Amount.String()), append(certainties, string(line.Certainty)), append(notes, line.Note)
			var since *time.Time
			if !line.DueOn.IsZero() {
				since = &line.DueOn
			}
			due = append(due, since)
		}
	}
	if _, err := tx.Exec(ctx, `INSERT INTO forecast_daily_buckets(run_id,currency,bucket_date,opening_balance,total_inflow,total_outflow,closing_balance,probable_inflow,probable_outflow)
		SELECT $1,currency,day,a::numeric,b::numeric,c::numeric,d::numeric,e::numeric,f::numeric FROM UNNEST($2::text[],$3::date[],$4::text[],$5::text[],$6::text[],$7::text[],$8::text[],$9::text[]) AS x(currency,day,a,b,c,d,e,f)`,
		run, currencies, days, amounts[0], amounts[1], amounts[2], amounts[3], amounts[4], amounts[5]); err != nil {
		return fmt.Errorf("days: %w", err)
	}
	if _, err := tx.Exec(ctx, `WITH day AS (SELECT b.id,b.currency,b.bucket_date,x.place FROM UNNEST($2::text[],$3::date[]) WITH ORDINALITY AS x(currency,day,place) JOIN forecast_daily_buckets b ON b.run_id=$1 AND b.currency=x.currency AND b.bucket_date=x.day)
		INSERT INTO forecast_source_lines(run_id,daily_bucket_id,source_type,source_ref,label,amount,currency,expected_date,due_on,certainty,note)
		SELECT $1,day.id,l.kind,l.ref,l.label,l.amount::numeric,day.currency,day.bucket_date,l.due,l.certainty,l.note
		FROM UNNEST($4::bigint[],$5::text[],$6::text[],$7::text[],$8::text[],$9::date[],$10::text[],$11::text[]) AS l(place,kind,ref,label,amount,due,certainty,note) JOIN day USING (place)`,
		run, currencies, days, places, kinds, refs, labels, sums, due, certainties, notes); err != nil {
		return fmt.Errorf("lines: %w", err)
	}
	return nil
}

func (r *PGRepository) GetLatestForecastRun(ctx context.Context, query ForecastRunQuery) (ForecastRun, error) {
	row, err := r.queries.GetLatestForecastRun(ctx, sqlc.GetLatestForecastRunParams{CompanyID: query.CompanyID, ScenarioID: query.ScenarioID})
	if err != nil {
		return ForecastRun{}, err
	}
	return mapForecastRun(row)
}

func (r *PGRepository) ListForecastDailyBucketsByRun(ctx context.Context, runID int64) ([]ForecastDailyBucket, error) {
	rows, err := r.db.Query(ctx, `SELECT id,run_id,currency,bucket_date,opening_balance::text,total_inflow::text,total_outflow::text,closing_balance::text,probable_inflow::text,probable_outflow::text
		FROM forecast_daily_buckets WHERE run_id=$1 ORDER BY bucket_date,currency`, runID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (b ForecastDailyBucket, err error) {
		var texts [6]string
		if err = row.Scan(&b.ID, &b.RunID, &b.Currency, &b.BucketDate, &texts[0], &texts[1], &texts[2], &texts[3], &texts[4], &texts[5]); err != nil {
			return b, err
		}
		for i, to := range []*fx.Decimal{&b.OpeningBalance, &b.TotalInflow, &b.TotalOutflow, &b.ClosingBalance, &b.ProbableInflow, &b.ProbableOutflow} {
			if *to, err = fx.ParseDecimal(texts[i]); err != nil {
				return b, err
			}
		}
		return b, nil
	})
}

const lineColumns = `l.id,l.run_id,l.daily_bucket_id,l.source_type,l.source_ref,l.label,l.amount::text,l.currency,l.expected_date,l.due_on,l.certainty,l.note`

// ListForecastSourceLinesByRun returns the lines of a run of a company.
func (r *PGRepository) ListForecastSourceLinesByRun(ctx context.Context, companyID, runID int64) ([]ForecastSourceLine, error) {
	rows, err := r.db.Query(ctx, `SELECT `+lineColumns+` FROM forecast_source_lines l JOIN forecast_runs run ON run.id=l.run_id WHERE run.company_id=$1 AND l.run_id=$2 ORDER BY l.expected_date,l.id`, companyID, runID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[ForecastSourceLine])
}

func mapForecastRun(row sqlc.ForecastRun) (ForecastRun, error) {
	run := ForecastRun{ID: row.ID, CompanyID: row.CompanyID, ScenarioID: row.ScenarioID, Status: row.Status, AsOf: row.AsOf.Time, FxSnapshot: row.FxSnapshot, CompletedAt: row.CompletedAt.Time, ErrorDetails: row.ErrorDetails.String, StartedAt: row.CreatedAt.Time}
	return run, json.Unmarshal(row.Remarks, &run.Remarks)
}

func date(day time.Time) pgtype.Date { return pgtype.Date{Time: day, Valid: !day.IsZero()} }
