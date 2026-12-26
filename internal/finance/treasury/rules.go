package treasury

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/finance/automation"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
)

// Rules are what a company decides about payments that go out in batches, about its cash forecast and about bank feeds.
type Rules struct {
	automation.Settings
	Policy  PaymentPolicy // its holidays are there too when the bank takes payments every day, for when that changes
	Version string        // of what was read; saving compares it
}

// Closed says why the bank takes no payments at a moment, and nothing when it does.
func (p PaymentPolicy) Closed(now time.Time) error {
	now = now.In(shared.BusinessLocation)
	if p.CalendarID != nil {
		today := now.Format(time.DateOnly)
		if now.Weekday() == time.Saturday || now.Weekday() == time.Sunday || slices.ContainsFunc(p.Holidays, func(day time.Time) bool { return day.Format(time.DateOnly) == today }) {
			return shared.NewValidationError("", "Bank tidak menerima pembayaran hari ini; kirim pada hari kerja berikutnya / The bank takes no payments today; send it on the next working day")
		}
	}
	if p.CutOffTime != nil {
		midnight := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
		if last := midnight.Add(*p.CutOffTime); !now.Before(last) {
			clock := last.Format("15:04")
			return shared.NewValidationError("", "Bank menerima pembayaran sampai pukul "+clock+"; kirim pada hari kerja berikutnya / The bank takes payments until "+clock+"; send it on the next working day")
		}
	}
	return nil
}

// RulesRepository keeps the rules of companies.
type RulesRepository struct{ pool *pgxpool.Pool }

func NewRulesRepository(pool *pgxpool.Pool) *RulesRepository { return &RulesRepository{pool: pool} }

const rulesVersion = `SELECT md5(s::text||COALESCE((SELECT p::text FROM treasury_payment_policies p WHERE p.company_id=s.company_id),'')
	||COALESCE((SELECT string_agg(h.holiday_date::text,',' ORDER BY h.calendar_id,h.holiday_date) FROM treasury_payment_calendars c JOIN treasury_payment_calendar_holidays h ON h.calendar_id=c.id WHERE c.company_id=s.company_id),'')) FROM finance_automation_settings s WHERE s.company_id=$1 FOR UPDATE`

// Rules reads the rules of a company. One that has saved none has the strict ones: nobody approves what they proposed.
func (r *RulesRepository) Rules(ctx context.Context, companyID int64) (rules Rules, err error) {
	err = pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		rules, err = readRules(ctx, tx, companyID)
		return err
	})
	return rules, err
}

func readRules(ctx context.Context, tx pgx.Tx, companyID int64) (rules Rules, err error) {
	if err = tx.QueryRow(ctx, rulesVersion, companyID).Scan(&rules.Version); err != nil {
		return rules, fmt.Errorf("treasury: rules of company %d: %w", companyID, err)
	}
	if rules.Settings, err = automation.NewRepositoryOn(tx).Settings(ctx, companyID); err != nil {
		return rules, err
	}
	if rules.Policy, err = (&PGRepository{queries: sqlc.New(tx)}).GetPaymentPolicy(ctx, companyID); err != nil {
		return rules, err
	}
	rules.PaymentMakerCheckerEnabled = rules.PaymentMakerCheckerEnabled || rules.Policy.RequiresMakerChecker // kept twice
	if rules.Policy.CalendarID == nil {
		var rows pgx.Rows
		if rows, err = tx.Query(ctx, `SELECT holiday_date FROM treasury_payment_calendar_holidays WHERE calendar_id=(SELECT MAX(id) FROM treasury_payment_calendars WHERE company_id=$1) ORDER BY 1`, companyID); err == nil {
			rules.Policy.Holidays, err = pgx.CollectRows(rows, pgx.RowTo[time.Time])
		}
	}
	return rules, err
}

// Save keeps new rules of a company if nobody has changed them since they were read, and writes down who did it.
// workingDays says whether the bank takes payments on working days only.
func (r *RulesRepository) Save(ctx context.Context, rules Rules, workingDays bool) error {
	if err := rules.Validate(); err != nil {
		return err
	}
	if err := rules.Policy.Validate(); err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		before, err := readRules(ctx, tx, rules.CompanyID)
		if err != nil {
			return err
		}
		if before.Version != rules.Version {
			return shared.ErrChangedMeanwhile
		}
		// Not on the page: nothing uses them yet.
		rules.P2PAutoPostEnabled, rules.AssetOperationsEnabled = before.P2PAutoPostEnabled, before.AssetOperationsEnabled
		if _, err := automation.NewRepositoryOn(tx).SaveSettings(ctx, rules.Settings); err != nil {
			return err
		}
		if rules.CashForecastEnabled {
			if err := sqlc.New(tx).EnsureForecastScenario(ctx, rules.CompanyID); err != nil {
				return err
			}
		}
		days := before.Policy.CalendarID
		if days == nil && (workingDays || len(rules.Policy.Holidays) > 0) {
			var id int64
			err := tx.QueryRow(ctx, `SELECT COALESCE(MAX(id),0) FROM treasury_payment_calendars WHERE company_id=$1`, rules.CompanyID).Scan(&id)
			if err == nil && id == 0 {
				err = tx.QueryRow(ctx, `INSERT INTO treasury_payment_calendars(company_id,name) VALUES($1,'Bank') RETURNING id`, rules.CompanyID).Scan(&id)
			}
			if err != nil {
				return err
			}
			days = &id
		}
		calendar := days
		if !workingDays {
			calendar = nil
		}
		if _, err := tx.Exec(ctx, `INSERT INTO treasury_payment_policies(company_id,calendar_id,max_batch_amount,max_item_amount,cut_off_time,requires_maker_checker) VALUES($1,$2,NULLIF($3,'')::numeric,NULLIF($4,'')::numeric,NULLIF($5,'')::time,$6)
			ON CONFLICT (company_id) DO UPDATE SET calendar_id=EXCLUDED.calendar_id,max_batch_amount=EXCLUDED.max_batch_amount,max_item_amount=EXCLUDED.max_item_amount,cut_off_time=EXCLUDED.cut_off_time,requires_maker_checker=EXCLUDED.requires_maker_checker,updated_at=NOW()`,
			rules.CompanyID, calendar, string(rules.Policy.MaxBatchAmount), string(rules.Policy.MaxItemAmount), rules.Policy.cutOff(), rules.Policy.RequiresMakerChecker); err != nil {
			return err
		}
		if days != nil {
			if _, err := tx.Exec(ctx, `DELETE FROM treasury_payment_calendar_holidays WHERE calendar_id=$1`, *days); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO treasury_payment_calendar_holidays(calendar_id,holiday_date) SELECT $1,d FROM UNNEST($2::date[]) d ON CONFLICT DO NOTHING`, *days, rules.Policy.Holidays); err != nil {
				return err
			}
		}
		return shared.RecordAudit(ctx, tx, shared.AuditLog{CompanyID: rules.CompanyID, ActorID: rules.UpdatedBy, Action: "finance.automation.rules", Entity: "company", EntityID: fmt.Sprint(rules.CompanyID),
			Meta: map[string]any{"before": before.summary(before.Policy.CalendarID != nil), "after": rules.summary(workingDays)}})
	})
}

// cutOff is the time of day as text, empty for none.
func (p PaymentPolicy) cutOff() string {
	if p.CutOffTime == nil {
		return ""
	}
	return time.Time{}.Add(*p.CutOffTime).Format("15:04")
}

// summary is what the audit trail keeps.
func (r Rules) summary(workingDays bool) map[string]any {
	days := make([]string, len(r.Policy.Holidays))
	for i, day := range r.Policy.Holidays {
		days[i] = day.Format(time.DateOnly)
	}
	return map[string]any{
		"proposer_cannot_approve": r.PaymentMakerCheckerEnabled && r.Policy.RequiresMakerChecker, "sender_is_somebody_else": r.PaymentExecutorSeparationEnabled,
		"max_item": string(r.Policy.MaxItemAmount), "max_batch": string(r.Policy.MaxBatchAmount), "cut_off": r.Policy.cutOff(), "working_days_only": workingDays, "holidays": strings.Join(days, " "),
		"through_provider": r.PaymentExecutionEnabled, "forecast": r.CashForecastEnabled, "forecast_weeks": r.ForecastHorizonWeeks,
		"forecast_overdue_days": r.ForecastOverdueDays, "vat_due_day": r.VATDueDay, "withheld_tax_due_day": r.WithheldTaxDueDay, "contributions_due_day": r.ContributionsDueDay,
		"bank_feeds": r.BankFeedAutoSyncEnabled, "bank_feed_minutes": r.BankFeedSyncIntervalMinutes,
	}
}
