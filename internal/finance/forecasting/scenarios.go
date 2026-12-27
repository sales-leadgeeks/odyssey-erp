package forecasting

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
)

// maxScenarios keeps the nights short: each scenario reads all the books.
const maxScenarios = 10

func invalid(message string) error { return shared.NewValidationError("", message) }

// Scenarios keeps the scenarios of companies, and what people add to the books in them.
type Scenarios struct {
	pool    *pgxpool.Pool
	queries *sqlc.Queries
}

// NewScenarios returns them.
func NewScenarios(pool *pgxpool.Pool) *Scenarios {
	return &Scenarios{pool: pool, queries: sqlc.New(pool)}
}

// ScenarioForm is what people type about a scenario.
type ScenarioForm struct {
	Name      string
	WarnBelow string // empty for no notices
	From      int64  // the scenario whose adjustments a new one begins with
}

func (f *ScenarioForm) check() error {
	f.Name = shared.CleanText(strings.TrimSpace(f.Name), 80)
	if f.Name == "" {
		return invalid("Tulis nama skenario / Enter a name for the scenario")
	}
	if f.WarnBelow = strings.TrimSpace(f.WarnBelow); f.WarnBelow != "" {
		amount, err := shared.ParseMoneyText(f.WarnBelow)
		if err != nil {
			return err
		}
		if err := small(amount); err != nil {
			return err
		}
	}
	return nil
}

// small refuses amounts that no column has room for.
func small(amount string) error {
	value, err := fx.ParseDecimal(amount)
	most := fx.MustDecimal("1000000000000000")
	if err != nil || value.Cmp(most) >= 0 || value.Cmp(fx.Decimal{}.Sub(most)) <= 0 {
		return shared.ErrInvalidAmount
	}
	return nil
}

func record(ctx context.Context, tx pgx.Tx, by shared.RequestIdentity, action, entity string, id int64, meta map[string]any) error {
	return shared.RecordAudit(ctx, tx, shared.AuditLog{CompanyID: by.CompanyID, ActorID: by.UserID, Action: action, Entity: entity, EntityID: strconv.FormatInt(id, 10), Meta: meta})
}

// Add makes a scenario.
func (s *Scenarios) Add(ctx context.Context, by shared.RequestIdentity, form ScenarioForm) (id int64, err error) {
	if err := form.check(); err != nil {
		return 0, err
	}
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := shared.FirstTime(ctx, tx); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `SELECT 1 FROM companies WHERE id=$1 FOR NO KEY UPDATE`, by.CompanyID); err != nil {
			return err
		}
		q := sqlc.New(tx)
		have, err := q.ListForecastScenarios(ctx, by.CompanyID)
		if err != nil {
			return err
		}
		if len(have) >= maxScenarios {
			return invalid("Paling banyak 10 skenario; hapus yang tidak dipakai lagi / At most 10 scenarios; remove one that nobody uses any more")
		}
		if slices.ContainsFunc(have, func(other sqlc.ForecastScenario) bool { return strings.EqualFold(other.Name, form.Name) }) {
			return errSameName
		}
		if id, err = q.AddForecastScenario(ctx, sqlc.AddForecastScenarioParams{CompanyID: by.CompanyID, Name: form.Name}); err != nil {
			return err
		}
		if form.From > 0 {
			if err := q.CopyForecastAdjustments(ctx, sqlc.CopyForecastAdjustmentsParams{ToScenario: id, FromScenario: form.From, CompanyID: by.CompanyID}); err != nil {
				return err
			}
		}
		return record(ctx, tx, by, "create", "forecast_scenario", id, map[string]any{"name": form.Name, "adjustments_of": form.From})
	})
	return id, err
}

var errSameName = invalid("Sudah ada skenario dengan nama ini / There is a scenario of this name already")

// Change gives a scenario another name, or another balance from which on people are warned.
func (s *Scenarios) Change(ctx context.Context, by shared.RequestIdentity, id int64, form ScenarioForm) error {
	if err := form.check(); err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := shared.StillAsSeen(ctx); err != nil {
			return err
		}
		q := sqlc.New(tx)
		have, err := q.ListForecastScenarios(ctx, by.CompanyID)
		if err != nil {
			return err
		}
		if slices.ContainsFunc(have, func(other sqlc.ForecastScenario) bool {
			return other.ID != id && strings.EqualFold(other.Name, form.Name)
		}) {
			return errSameName
		}
		changed, err := q.ChangeForecastScenario(ctx, sqlc.ChangeForecastScenarioParams{ID: id, CompanyID: by.CompanyID, Name: form.Name, WarnBelow: form.WarnBelow})
		if err != nil {
			return err
		}
		if changed == 0 {
			return ErrNotFound
		}
		return record(ctx, tx, by, "update", "forecast_scenario", id, map[string]any{"name": form.Name, "warn_below": form.WarnBelow})
	})
}

// Remove takes a scenario away with its adjustments and forecasts. The last one stays.
func (s *Scenarios) Remove(ctx context.Context, by shared.RequestIdentity, id int64) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT 1 FROM companies WHERE id=$1 FOR NO KEY UPDATE`, by.CompanyID); err != nil {
			return err
		}
		q := sqlc.New(tx)
		have, err := q.ListForecastScenarios(ctx, by.CompanyID)
		if err != nil {
			return err
		}
		place := slices.IndexFunc(have, func(one sqlc.ForecastScenario) bool { return one.ID == id })
		switch {
		case place < 0:
			return ErrNotFound
		case len(have) == 1:
			return invalid("Skenario terakhir tidak dapat dihapus / The last scenario cannot be removed")
		}
		adjustments, err := q.ForecastAdjustmentList(ctx, sqlc.ForecastAdjustmentListParams{ScenarioID: id, CompanyID: by.CompanyID})
		if err != nil {
			return err
		}
		if _, err := q.RemoveForecastScenario(ctx, sqlc.RemoveForecastScenarioParams{ID: id, CompanyID: by.CompanyID}); err != nil {
			return err
		}
		return record(ctx, tx, by, "delete", "forecast_scenario", id, map[string]any{"name": have[place].Name, "adjustments": adjustments})
	})
}

// AdjustmentForm is what people type about money that the books do not know of.
type AdjustmentForm struct {
	Description, Amount, Currency, Date, Certainty string
	Out                                            bool   // the money goes
	Every                                          string // "", WEEK or MONTH
	Until                                          string
}

// checked is an adjustment that can be stored.
func (f *AdjustmentForm) checked(currencies []string) (row sqlc.ChangeForecastAdjustmentParams, err error) {
	f.Description = shared.CleanText(strings.TrimSpace(f.Description), 200)
	if f.Description == "" {
		return row, invalid("Tulis untuk apa uang ini / Say what this money is for")
	}
	f.Amount = strings.TrimSpace(f.Amount)
	amount, err := shared.ParseMoneyText(f.Amount)
	if err != nil {
		return row, err
	}
	if err := small(amount); err != nil {
		return row, err
	}
	value, _ := fx.ParseDecimal(amount)
	if amount = plain(value); value.Round(2).Cmp(fx.Decimal{}) <= 0 {
		return row, invalid("Tulis jumlah di atas nol, dan pilih masuk atau keluar / Enter an amount above zero, and choose in or out")
	}
	if f.Out {
		amount = "-" + amount
	}
	if !slices.Contains(currencies, f.Currency) {
		return row, invalid("Pilih mata uang perusahaan atau salah satu rekening banknya / Choose the currency of the company or of one of its bank accounts")
	}
	first, err := time.Parse(time.DateOnly, f.Date)
	if err != nil {
		return row, shared.ErrInvalidDay
	}
	if today := shared.BusinessToday(); first.Before(today.AddDate(-5, 0, 0)) || first.After(today.AddDate(5, 0, 0)) {
		return row, invalid("Pilih hari yang paling jauh lima tahun dari sekarang / Choose a day that is at most five years away")
	}
	var until time.Time
	switch {
	case f.Every == "":
		f.Until = ""
	case f.Every != "WEEK" && f.Every != "MONTH":
		return row, invalid("Pilih seberapa sering / Choose how often")
	case strings.TrimSpace(f.Until) != "":
		if until, err = time.Parse(time.DateOnly, f.Until); err != nil {
			return row, shared.ErrInvalidDay
		}
		if until.Before(first) {
			return row, invalid("Hari terakhir tidak boleh sebelum yang pertama / The last day cannot be before the first")
		}
	}
	if f.Certainty != string(CertaintyCommitted) {
		f.Certainty = string(CertaintyProbable)
	}
	return sqlc.ChangeForecastAdjustmentParams{Description: f.Description, Amount: amount, Currency: f.Currency, ExpectedDate: date(first), Certainty: f.Certainty, Every: f.Every, Until: date(until)}, nil
}

func (f AdjustmentForm) meta(scenario int64) map[string]any {
	return map[string]any{"scenario_id": scenario, "description": f.Description, "amount": f.Amount, "out": f.Out, "currency": f.Currency, "date": f.Date, "certainty": f.Certainty, "every": f.Every, "until": f.Until}
}

// formOf is an adjustment as people have typed it.
func formOf(row sqlc.ForecastAdjustmentByIDRow) AdjustmentForm {
	amount, _ := fx.ParseDecimal(row.Amount)
	form := AdjustmentForm{Description: row.Description, Currency: row.Currency, Date: day(row.ExpectedDate), Certainty: row.Certainty, Every: row.Every, Until: day(row.Until)}
	if form.Out = amount.Cmp(fx.Decimal{}) < 0; form.Out {
		amount = fx.Decimal{}.Sub(amount)
	}
	form.Amount = strings.TrimSuffix(plain(amount), ".00")
	return form
}

func day(of pgtype.Date) string {
	if !of.Valid {
		return ""
	}
	return of.Time.Format(time.DateOnly)
}

// touch marks the last forecast of a scenario as out of date.
func touch(ctx context.Context, q *sqlc.Queries, company, scenario int64) error {
	return shared.Changed(q.TouchForecastScenario(ctx, sqlc.TouchForecastScenarioParams{ID: scenario, CompanyID: company}))
}

// AddAdjustment adds money to a scenario.
func (s *Scenarios) AddAdjustment(ctx context.Context, by shared.RequestIdentity, scenario int64, form AdjustmentForm) error {
	currencies, err := s.queries.ForecastCurrencies(ctx, by.CompanyID)
	if err != nil {
		return err
	}
	row, err := form.checked(currencies)
	if err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := shared.FirstTime(ctx, tx); err != nil {
			return err
		}
		q := sqlc.New(tx)
		if err := touch(ctx, q, by.CompanyID, scenario); err != nil {
			return err
		}
		id, err := q.AddForecastAdjustment(ctx, sqlc.AddForecastAdjustmentParams{CompanyID: by.CompanyID, ScenarioID: scenario, Description: row.Description, Amount: row.Amount, Currency: row.Currency, ExpectedDate: row.ExpectedDate, Certainty: row.Certainty, Every: row.Every, Until: row.Until})
		if err != nil {
			return err
		}
		return record(ctx, tx, by, "create", "forecast_adjustment", id, form.meta(scenario))
	})
}

// ChangeAdjustment replaces one; the audit trail keeps what it was.
func (s *Scenarios) ChangeAdjustment(ctx context.Context, by shared.RequestIdentity, id int64, form AdjustmentForm) (scenario int64, err error) {
	currencies, err := s.queries.ForecastCurrencies(ctx, by.CompanyID)
	if err != nil {
		return 0, err
	}
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := shared.StillAsSeen(ctx); err != nil {
			return err
		}
		q := sqlc.New(tx)
		before, err := q.ForecastAdjustmentByID(ctx, sqlc.ForecastAdjustmentByIDParams{ID: id, CompanyID: by.CompanyID})
		if err != nil {
			return err
		}
		scenario = before.ScenarioID
		row, err := form.checked(append(currencies, before.Currency)) // whose account may be gone
		if err != nil {
			return err
		}
		if err := touch(ctx, q, by.CompanyID, scenario); err != nil {
			return err
		}
		row.ID, row.CompanyID = id, by.CompanyID
		if err := shared.Changed(q.ChangeForecastAdjustment(ctx, row)); err != nil {
			return err
		}
		return record(ctx, tx, by, "update", "forecast_adjustment", id, map[string]any{"before": formOf(before).meta(scenario), "after": form.meta(scenario)})
	})
	return scenario, err
}

// RemoveAdjustment takes one away; the audit trail keeps what it was.
func (s *Scenarios) RemoveAdjustment(ctx context.Context, by shared.RequestIdentity, id int64) (scenario int64, err error) {
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := sqlc.New(tx)
		before, err := q.ForecastAdjustmentByID(ctx, sqlc.ForecastAdjustmentByIDParams{ID: id, CompanyID: by.CompanyID})
		if err != nil {
			return err
		}
		scenario = before.ScenarioID
		if err := errors.Join(touch(ctx, q, by.CompanyID, scenario), shared.Changed(q.RemoveForecastAdjustment(ctx, sqlc.RemoveForecastAdjustmentParams{ID: id, CompanyID: by.CompanyID}))); err != nil {
			return err
		}
		return record(ctx, tx, by, "delete", "forecast_adjustment", id, formOf(before).meta(scenario))
	})
	return scenario, err
}
