package forecasting

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// weeksBack is how many weeks people see next to what was forecast for them.
const weeksBack = 8

// against is a kind of money in a week: what was forecast, and what came or went.
type against struct {
	Group                        string
	Forecast, Actual, Difference fx.Decimal
}

// pastWeek compares a week that is over with the last forecast before it. That one put what was late on its first day,
// so the comparison begins there.
type pastWeek struct {
	Monday, Sunday time.Time
	From           time.Time // the day of the forecast; zero without one
	Rows           []against
	Total          against
	NoRate         []string // currencies of which nobody knows the value
}

// came is what the books say about some days, $3 to $2, by kind and currency. Payments of customers, to suppliers, of
// payroll and claims are counted where they are recorded, and money of the till when it arrives; what the bank accounts
// show besides is tax when its journal touches an account of taxes. Transfers between accounts of the company are none.
// Rows that nobody has booked are a kind of their own, see weeksBefore.
const came = `WITH base AS (SELECT base_currency AS currency FROM companies WHERE id=$1),
	tax AS (SELECT account_id FROM tax_account_mappings WHERE company_id=$1 UNION SELECT account_id FROM tax_ledger_entries WHERE company_id=$1 UNION SELECT account_id FROM payroll_account_mappings WHERE company_id=$1 AND mapping_type IN ('PPH21_PAYABLE','BPJS_PAYABLE')),
	cash AS (SELECT account_id FROM account_mappings WHERE (module,key) IN (('AR','ar.payment.cash'),('AP','ap.payment.cash')) AND (company_id=$1 OR company_id IS NULL)),
	moved AS (
		SELECT 'customers' AS kind,COALESCE(p.currency::text,(SELECT currency FROM base)) AS currency,p.amount FROM ar_payments p WHERE p.company_id=$1 AND p.opening_id IS NULL AND p.paid_at::date BETWEEN $3::date AND $2::date
		UNION ALL SELECT 'suppliers',COALESCE(p.currency::text,(SELECT currency FROM base)),-p.amount FROM ap_payments p WHERE p.company_id=$1 AND p.opening_id IS NULL AND p.paid_at BETWEEN $3::date AND $2::date
		UNION ALL SELECT 'payroll',b.currency,-x.amount FROM payroll_payments x JOIN payroll_runs r ON r.id=x.run_id JOIN bank_accounts b ON b.id=x.bank_account_id WHERE r.company_id=$1 AND x.undone_at IS NULL AND x.paid_on BETWEEN $3::date AND $2::date
		UNION ALL SELECT 'claims',b.currency,-x.amount FROM expense_payments x JOIN bank_accounts b ON b.id=x.bank_account_id WHERE x.company_id=$1 AND x.undone_at IS NULL AND x.paid_on BETWEEN $3::date AND $2::date
		UNION ALL SELECT 'till',b.currency,x.received FROM pos_settlements x JOIN bank_accounts b ON b.id=x.bank_account_id WHERE x.company_id=$1 AND x.undone_at IS NULL AND x.day BETWEEN $3::date AND $2::date
		UNION ALL SELECT CASE WHEN EXISTS (SELECT 1 FROM journal_lines l JOIN tax ON tax.account_id=l.account_id WHERE l.je_id=j.id) THEN 'taxes' ELSE 'other' END,b.currency,t.amount
			FROM bank_transactions t JOIN bank_accounts b ON b.id=t.bank_account_id JOIN journal_entries j ON j.id=t.gl_journal_id
			WHERE b.company_id=$1 AND t.status<>'MATCHED' AND t.date BETWEEN $3::date AND $2::date AND j.source_module IN ('FINANCE.BANKING','FINANCE.BANKING:REVERSAL')
				AND NOT EXISTS (SELECT 1 FROM journal_lines l JOIN cash ON cash.account_id=l.account_id WHERE l.je_id=j.id AND l.account_id<>b.gl_account_id))
	SELECT kind,currency,SUM(amount)::text FROM moved GROUP BY kind,currency HAVING SUM(amount)<>0`

var groupOfCame = map[string]string{"customers": groupCustomers, "till": groupTill, "suppliers": groupSuppliers, "payroll": groupPayroll, "claims": groupClaims, "taxes": groupTaxes, "other": groupOther}

// pastWeeks compares the last weeks with the forecasts of a scenario, the latest week first.
func (p *Pages) pastWeeks(ctx context.Context, companyID, scenarioID int64, today time.Time, committed bool) (weeks []pastWeek, err error) {
	err = pgx.BeginTxFunc(ctx, p.pool, booksAtOnce, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, withoutCompiling); err != nil {
			return err
		}
		weeks, err = p.weeksBefore(ctx, tx, companyID, scenarioID, today, committed)
		return err
	})
	return weeks, err
}

func (p *Pages) weeksBefore(ctx context.Context, tx pgx.Tx, companyID, scenarioID int64, today time.Time, committed bool) ([]pastWeek, error) {
	var base string
	if err := tx.QueryRow(ctx, `SELECT base_currency FROM companies WHERE id=$1`, companyID).Scan(&base); err != nil {
		return nil, err
	}
	monday := today.AddDate(0, 0, -(int(today.Weekday())+6)%7)
	var weeks []pastWeek
	for range weeksBack {
		monday = monday.AddDate(0, 0, -7)
		week := pastWeek{Monday: monday, Sunday: monday.AddDate(0, 0, 6)}
		var run int64
		var snapshot []byte
		err := tx.QueryRow(ctx, `SELECT id,as_of,fx_snapshot FROM forecast_runs WHERE company_id=$1 AND scenario_id=$2 AND status='COMPLETED' AND as_of<$3::date AND as_of>=$3::date-7 ORDER BY as_of DESC,id DESC LIMIT 1`, companyID, scenarioID, monday).Scan(&run, &week.From, &snapshot)
		if errors.Is(err, pgx.ErrNoRows) {
			weeks = append(weeks, week)
			continue
		}
		if err != nil {
			return nil, err
		}
		rates := FXSnapshot{}
		if err := json.Unmarshal(snapshot, &rates); err != nil {
			return nil, fmt.Errorf("rates of run %d: %w", run, err)
		}
		sums := map[string]*against{}
		add := func(group, currency, text string, actual bool) error {
			amount, err := fx.ParseDecimal(text)
			if err != nil {
				return err
			}
			if currency != base {
				rate, err := rates.value(currency)
				if err != nil {
					quote, err := p.service.rates.Resolve(ctx, base, currency, week.From)
					if err != nil {
						if !slices.Contains(week.NoRate, currency) {
							week.NoRate = append(week.NoRate, currency)
						}
						return nil // it is said on the page
					}
					rate = quote.Rate
				}
				amount = amount.Mul(rate).Round(2)
			}
			s := sums[group]
			if s == nil {
				s = &against{Group: group}
				sums[group] = s
			}
			if actual {
				s.Actual = s.Actual.Add(amount)
			} else {
				s.Forecast = s.Forecast.Add(amount)
			}
			return nil
		}
		var kind, currency, amount string
		rows, err := tx.Query(ctx, `SELECT source_type,currency,SUM(amount)::text FROM forecast_source_lines WHERE run_id=$1 AND expected_date<=$2::date AND (certainty='COMMITTED' OR NOT $3::boolean) GROUP BY 1,2`, run, week.Sunday, committed)
		if err != nil {
			return nil, err
		}
		if _, err := pgx.ForEachRow(rows, []any{&kind, &currency, &amount}, func() error {
			if SourceType(kind).opening() {
				return nil
			}
			return add(kinds[SourceType(kind)].group, currency, amount, false)
		}); err != nil {
			return nil, err
		}
		if rows, err = tx.Query(ctx, came, companyID, week.Sunday, week.From); err != nil {
			return nil, err
		}
		if _, err := pgx.ForEachRow(rows, []any{&kind, &currency, &amount}, func() error {
			return add(groupOfCame[kind], strings.TrimSpace(currency), amount, true)
		}); err != nil {
			return nil, err
		}
		bank, err := readStatement(ctx, tx, companyID, week.Sunday, week.Sunday.AddDate(0, 0, 1))
		if err != nil {
			return nil, err
		}
		for _, row := range bank.unbooked() { // but not those that show a payment, which counts as such
			if rest := row.rest(); rest != 0 && !row.Day.Before(week.From) {
				if err := add(groupUnbooked, row.Currency, amountOf(rest), true); err != nil {
					return nil, err
				}
			}
		}
		for _, group := range groups {
			if s := sums[group]; s != nil {
				s.Difference = s.Actual.Sub(s.Forecast)
				week.Rows = append(week.Rows, *s)
				week.Total.Forecast, week.Total.Actual, week.Total.Difference = week.Total.Forecast.Add(s.Forecast), week.Total.Actual.Add(s.Actual), week.Total.Difference.Add(s.Difference)
			}
		}
		weeks = append(weeks, week)
	}
	return weeks, nil
}

func (p *Pages) actuals(w http.ResponseWriter, r *http.Request) {
	identity, _ := shared.IdentityFromContext(r.Context())
	l := lookOf(r)
	f, err := p.read(r, l.Scenario)
	if err != nil {
		p.failed(w, r, err)
		return
	}
	currencies, err := p.queries.ForecastCurrencies(r.Context(), identity.CompanyID)
	if err != nil {
		p.failed(w, r, err)
		return
	}
	weeks, err := p.pastWeeks(r.Context(), identity.CompanyID, f.Scenario.ID, shared.BusinessToday(), l.Committed)
	if err != nil {
		p.failed(w, r, err)
		return
	}
	var missing []pastWeek
	for _, week := range weeks {
		if week.From.IsZero() {
			missing = append(missing, week)
		}
	}
	p.render(w, r, http.StatusOK, "actuals", "Prakiraan dan kenyataan / Forecast and actual", map[string]any{"F": f, "Look": l, "Weeks": weeks, "Missing": missing, "Currency": currencies[0]})
}
