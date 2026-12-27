package forecasting

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/analytics/svg"
	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

// Path is where people see the forecast.
const Path = "/finance/forecasting"

// Pages are where people see the forecast, what it is made of, and keep its scenarios.
type Pages struct {
	*Scenarios
	repo      *PGRepository
	service   *Service
	settings  SettingsReader
	logger    *slog.Logger
	templates *view.Engine
	csrf      *shared.CSRFManager
	rbac      rbac.Middleware
}

// NewPages returns the pages of a service.
func NewPages(pool *pgxpool.Pool, service *Service, settings SettingsReader, logger *slog.Logger, templates *view.Engine, csrf *shared.CSRFManager, rbac rbac.Middleware) *Pages {
	return &Pages{Scenarios: NewScenarios(pool), repo: NewPGRepository(pool), service: service, settings: settings, logger: logger, templates: templates, csrf: csrf, rbac: rbac}
}

// SetPages adds the pages.
func (h *Handler) SetPages(pages *Pages) { h.pages = pages }

// MountPages adds what people use. Require asks for one of the permissions it is given.
func (h *Handler) MountPages(r chi.Router, require func(...string) func(http.Handler) http.Handler) {
	p := h.pages
	if p == nil {
		return
	}
	r.Group(func(r chi.Router) {
		r.Use(require(shared.PermFinanceForecastView, shared.PermFinanceForecastManage))
		r.Get("/", p.show)
		r.Get("/detail", p.detail)
		r.Get("/compare", p.compare)
		r.Get("/actuals", p.actuals)
		r.Get("/payments", p.payments)
		r.Get("/export.csv", p.exportCSV)
		r.Get("/export.xlsx", p.exportXLSX)
		r.Get("/scenarios", func(w http.ResponseWriter, r *http.Request) { p.scenarios(w, r, ScenarioForm{}, nil) })
		r.Get("/scenarios/{id}", func(w http.ResponseWriter, r *http.Request) { p.scenario(w, r, scenarioPage{}) })
	})
	r.Group(func(r chi.Router) {
		r.Use(require(shared.PermFinanceForecastManage))
		r.Post("/refresh", p.refresh)
		r.With(require(shared.PermFinanceGLView)).Post("/payments", p.linkRows) // they are rows of statements
		r.Post("/scenarios", p.addScenario)
		r.Post("/scenarios/{id}", p.changeScenario)
		r.Post("/scenarios/{id}/remove", p.removeScenario)
		r.Post("/scenarios/{id}/adjustments", p.addAdjustment)
		r.Get("/adjustments/{id}", func(w http.ResponseWriter, r *http.Request) { p.adjustment(w, r, nil, nil) })
		r.Post("/adjustments/{id}", p.changeAdjustment)
		r.Post("/adjustments/{id}/remove", p.removeAdjustment)
	})
}

func (p *Pages) render(w http.ResponseWriter, r *http.Request, status int, page, title string, data map[string]any) {
	sess := shared.SessionFromContext(r.Context())
	token, _ := p.csrf.EnsureToken(r.Context(), sess)
	var flash *shared.FlashMessage
	if sess != nil {
		flash = sess.PopFlash()
	}
	if err := p.templates.RenderStatus(w, "pages/finance/forecast/"+page+".html", view.TemplateData{Title: title, CSRFToken: token, Flash: flash, CurrentPath: r.URL.Path, Data: data}, status); err != nil {
		p.logger.ErrorContext(r.Context(), "forecast page", slog.String("page", page), slog.Any("error", err))
	}
}

// failed answers what cannot be shown.
func (p *Pages) failed(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, ErrNotFound) || errors.Is(err, pgx.ErrNoRows) {
		shared.WriteHTTPError(w, http.StatusNotFound, "")
		return
	}
	p.logger.ErrorContext(r.Context(), "cash forecast", slog.String("path", r.URL.Path), slog.Any("error", err))
	shared.WriteHTTPError(w, http.StatusInternalServerError, "")
}

// done goes to a page with what was done, or why it was not.
func (p *Pages) done(w http.ResponseWriter, r *http.Request, path, said string, err error) {
	kind := "success"
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			shared.WriteHTTPError(w, http.StatusNotFound, "")
			return
		}
		p.logger.WarnContext(r.Context(), "cash forecast", slog.String("path", r.URL.Path), slog.Any("error", err))
		kind, said = "danger", shared.UserMessage(err)
	}
	if sess := shared.SessionFromContext(r.Context()); sess != nil {
		sess.AddFlash(shared.FlashMessage{Kind: kind, Message: said})
	}
	http.Redirect(w, r, path, http.StatusSeeOther)
}

func (p *Pages) granted(r *http.Request) []string {
	granted, err := p.rbac.Granted(r)
	if err != nil {
		p.logger.ErrorContext(r.Context(), "forecast permissions", slog.Any("error", err))
	}
	return granted
}

// look is how somebody looks at a forecast.
type look struct {
	Scenario  int64
	Currency  string // empty for all together, in that of the company
	ByDay     bool
	Committed bool // without what is only probable
}

func lookOf(r *http.Request) look {
	q := r.URL.Query()
	scenario, _ := strconv.ParseInt(q.Get("scenario"), 10, 64)
	return look{Scenario: scenario, Currency: q.Get("currency"), ByDay: q.Get("by") == "day", Committed: q.Get("money") == "committed"}
}

// Query is the look in an address.
func (l look) Query() template.URL {
	q := url.Values{"scenario": {strconv.FormatInt(l.Scenario, 10)}}
	if l.Currency != "" {
		q.Set("currency", l.Currency)
	}
	if l.ByDay {
		q.Set("by", "day")
	}
	if l.Committed {
		q.Set("money", "committed")
	}
	return template.URL(q.Encode()) //nolint:gosec // encoded in the line above
}

// forecast is the last good run of a scenario.
type forecast struct {
	Scenario  sqlc.ForecastScenario
	Scenarios []sqlc.ForecastScenario
	Run       *ForecastRun // nil before the first one
	Last      *ForecastRun // the last attempt, when that is another one
	Rates     FXSnapshot
	buckets   []ForecastDailyBucket
}

// read finds the scenario, or the first one for 0, and its last good run.
func (p *Pages) read(r *http.Request, scenario int64) (f forecast, err error) {
	ctx := r.Context()
	identity, _ := shared.IdentityFromContext(ctx)
	if f.Scenarios, err = p.queries.ListForecastScenarios(ctx, identity.CompanyID); err != nil {
		return f, err
	}
	place := slices.IndexFunc(f.Scenarios, func(s sqlc.ForecastScenario) bool { return s.ID == scenario || scenario == 0 })
	if place < 0 {
		if scenario == 0 {
			return f, nil // the forecast was never switched on
		}
		return f, ErrNotFound
	}
	f.Scenario = f.Scenarios[place]
	last, err := p.repo.GetLatestForecastRun(ctx, ForecastRunQuery{CompanyID: identity.CompanyID, ScenarioID: f.Scenario.ID})
	if errors.Is(err, pgx.ErrNoRows) {
		return f, nil
	}
	if err != nil {
		return f, err
	}
	if last.Status != runCompleted {
		f.Last = &last
	}
	row, err := p.queries.LatestCompleteForecastRun(ctx, sqlc.LatestCompleteForecastRunParams{CompanyID: identity.CompanyID, ScenarioID: f.Scenario.ID})
	if errors.Is(err, pgx.ErrNoRows) {
		return f, nil
	}
	if err != nil {
		return f, err
	}
	run, err := mapForecastRun(row)
	if err != nil {
		return f, err
	}
	f.Run = &run
	if err := json.Unmarshal(run.FxSnapshot, &f.Rates); err != nil {
		return f, fmt.Errorf("rates of run %d: %w", run.ID, err)
	}
	f.buckets, err = p.repo.ListForecastDailyBucketsByRun(ctx, run.ID)
	return f, err
}

// Outdated says that somebody has changed the adjustments since.
func (f forecast) Outdated() bool {
	return f.Run != nil && f.Scenario.UpdatedAt.Time.After(f.Run.StartedAt)
}

// Fresh says that the forecast is of the last 24 hours.
func (f forecast) Fresh() bool {
	fresh, _ := forecastFreshness(*f.Run, time.Now())
	return fresh
}

// Failed is why the last attempt has failed, if it has.
func (f forecast) Failed() string {
	if f.Last == nil || f.Last.Status == runPending {
		return ""
	}
	return f.Last.ErrorDetails
}

// Busy says that somebody is refreshing it.
func (f forecast) Busy() bool {
	return f.Last != nil && f.Last.Status == runPending && time.Since(f.Last.StartedAt) < 5*time.Minute
}

// inCurrency is a run in one of its currencies.
type inCurrency struct {
	Currency string
	Rate     FXSnapshotRate
	Period
}

func (f forecast) currencies(probable bool) ([]inCurrency, error) {
	var list []inCurrency
	for currency, rate := range f.Rates.Rates {
		days, err := Days(f.buckets, f.Rates, currency, probable)
		if err != nil {
			return nil, err
		}
		list = append(list, inCurrency{Currency: currency, Rate: rate, Period: together(days)})
	}
	slices.SortFunc(list, func(a, b inCurrency) int { return strings.Compare(a.Currency, b.Currency) })
	return list, nil
}

// shownRemark is a remark with its words.
type shownRemark struct {
	Remark
	Text string
	Link *Link
	Sums []string // amounts as currency and number
}

func (f forecast) remarks(granted []string) []shownRemark {
	var list []shownRemark
	for _, remark := range f.Run.Remarks {
		words := remarks[remark.Code]
		shown := shownRemark{Remark: remark, Text: words.text}
		if words.page != "" && anyOf(words.needs, granted) {
			shown.Link = &Link{Href: words.page, Route: "GET " + words.page}
		}
		for currency, amount := range remark.Amounts {
			shown.Sums = append(shown.Sums, money(currency, amount))
		}
		slices.Sort(shown.Sums)
		list = append(list, shown)
	}
	return list
}

// chart draws the balance at the end of each day.
func chart(days []Period, currency string) template.HTML {
	balances, labels, weeks := make([]float64, len(days)), make([]string, len(days)), 0
	for i, d := range days {
		balances[i] = d.Closing.Float64()
		if d.From.Weekday() == time.Monday {
			if weeks++; len(days) <= 63 || weeks%2 == 1 {
				labels[i] = d.From.Format("02/01")
			}
		}
	}
	drawn, err := svg.Line(960, 260, balances, labels, svg.LineOpts{Title: "Saldo setiap akhir hari / Balance at the end of each day", Description: currency, AxisColor: "currentColor", Padding: 48})
	if err != nil {
		return ""
	}
	return drawn
}

func (p *Pages) show(w http.ResponseWriter, r *http.Request) {
	identity, _ := shared.IdentityFromContext(r.Context())
	l := lookOf(r)
	f, err := p.read(r, l.Scenario)
	if err != nil {
		p.failed(w, r, err)
		return
	}
	settings, err := p.settings.Settings(r.Context(), identity.CompanyID)
	if err != nil {
		p.failed(w, r, err)
		return
	}
	granted := p.granted(r)
	l.Scenario = f.Scenario.ID
	data := map[string]any{"F": f, "Look": l, "Enabled": settings.CashForecastEnabled, "Weeks": settings.ForecastHorizonWeeks, "Overdue": settings.ForecastOverdueDays,
		"Manage": anyOf(shared.PermFinanceForecastManage, granted), "Rules": anyOf(shared.PermFinanceAutomationManage, granted)}
	if f.Run != nil {
		if _, known := f.Rates.Rates[l.Currency]; !known {
			l.Currency = ""
		}
		days, err := Days(f.buckets, f.Rates, l.Currency, !l.Committed)
		if err != nil {
			p.failed(w, r, err)
			return
		}
		currencies, err := f.currencies(!l.Committed)
		if err != nil {
			p.failed(w, r, err)
			return
		}
		rows := days
		if !l.ByDay {
			rows = Weeks(days)
		}
		data["Look"], data["Currency"], data["Total"], data["Rows"], data["Currencies"] = l, f.unit(l), together(days), rows, currencies
		data["Chart"], data["Remarks"] = chart(days, f.unit(l)), f.remarks(granted)
	}
	p.render(w, r, http.StatusOK, "show", "Prakiraan kas / Cash forecast", data)
}

// unit is the currency of the amounts that somebody looks at.
func (f forecast) unit(l look) string {
	if l.Currency != "" {
		return l.Currency
	}
	return f.Rates.BaseCurrency
}

// refresh makes the forecast of chosen scenarios at once: even with 20,000 open invoices that is a matter of seconds.
func (p *Pages) refresh(w http.ResponseWriter, r *http.Request) {
	identity, _ := shared.IdentityFromContext(r.Context())
	back := Path + "?scenario=" + r.PostFormValue("scenario_id")
	if len(r.PostForm["scenario_id"]) == 2 {
		back = Path + "/compare?" + url.Values{"a": {r.PostForm["scenario_id"][0]}, "b": {r.PostForm["scenario_id"][1]}}.Encode()
	}
	settings, err := p.settings.Settings(r.Context(), identity.CompanyID)
	if err == nil && !settings.CashForecastEnabled {
		err = invalid("Prakiraan kas dimatikan di aturan perusahaan / The forecast is switched off in the rules of the company")
	}
	// It goes on when the person leaves the page.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 2*time.Minute)
	defer cancel()
	for i, one := range r.PostForm["scenario_id"] {
		id, _ := strconv.ParseInt(one, 10, 64)
		if err == nil && i < 2 {
			err = p.service.GenerateSnapshot(ctx, identity.CompanyID, id, int(settings.ForecastHorizonWeeks))
		}
	}
	if errors.Is(err, ErrFailed) {
		http.Redirect(w, r, back, http.StatusSeeOther) // which says why
		return
	}
	p.done(w, r, back, "Prakiraan diperbarui / The forecast is refreshed", err)
}

const linesPerPage = 100

func pageOf(text string) int {
	page, _ := strconv.Atoi(text)
	return min(max(page, 1), 1_000_000)
}

// shownLine is a line with its words, and its amount in the currency that somebody looks at.
type shownLine struct {
	ForecastSourceLine
	Name  string
	Link  *Link
	Worth fx.Decimal
}

func size(amount fx.Decimal) fx.Decimal {
	if amount.Cmp(fx.Decimal{}) < 0 {
		return fx.Decimal{}.Sub(amount)
	}
	return amount
}

// sum is what one kind of source brings and takes.
type sum struct {
	Kind, Name string
	Count      int
	In, Out    fx.Decimal
}

func (p *Pages) detail(w http.ResponseWriter, r *http.Request) {
	l, q := lookOf(r), r.URL.Query()
	f, err := p.read(r, l.Scenario)
	if err == nil && f.Run == nil { // nothing has been calculated yet: there it can be
		http.Redirect(w, r, Path, http.StatusSeeOther)
		return
	}
	if err != nil {
		p.failed(w, r, err)
		return
	}
	l.Scenario = f.Scenario.ID
	from, err := shared.DayOr(q.Get("from"), f.Run.AsOf)
	until := from
	if err == nil {
		until, err = shared.DayOr(q.Get("to"), from)
	}
	if err != nil {
		p.failed(w, r, ErrNotFound)
		return
	}
	days, err := Days(f.buckets, f.Rates, l.Currency, !l.Committed)
	if err != nil {
		p.failed(w, r, err)
		return
	}
	days = slices.DeleteFunc(days, func(d Period) bool { return d.From.Before(from) || d.From.After(until) })
	if len(days) == 0 {
		p.failed(w, r, ErrNotFound)
		return
	}
	granted, kind := p.granted(r), q.Get("kind")
	lines, err := p.lines(r, f, l, days[0].From, days[len(days)-1].To)
	if err != nil {
		p.failed(w, r, err)
		return
	}
	var opening, flows []shownLine
	sums := map[string]*sum{}
	for _, line := range lines {
		if line.Link = linkTo(line.SourceRef, granted); strings.HasPrefix(line.SourceRef, "forecast-adjustment:") {
			line.Link = &Link{Href: fmt.Sprintf("%s/scenarios/%d", Path, f.Scenario.ID), Route: "GET " + Path + "/scenarios/{id}"}
		}
		if SourceType(line.SourceType).opening() {
			opening = append(opening, line)
			continue
		}
		s := sums[line.SourceType]
		if s == nil {
			s = &sum{Kind: line.SourceType, Name: line.Name}
			sums[line.SourceType] = s
		}
		if s.Count++; line.Worth.Cmp(fx.Decimal{}) > 0 {
			s.In = s.In.Add(line.Worth)
		} else {
			s.Out = s.Out.Add(line.Worth)
		}
		if kind == "" || kind == line.SourceType {
			flows = append(flows, line)
		}
	}
	var summary []sum
	for _, s := range sums {
		summary = append(summary, *s)
	}
	slices.SortFunc(summary, func(a, b sum) int { return strings.Compare(a.Name, b.Name) })
	page := pageOf(q.Get("page"))
	first := min((page-1)*linesPerPage, len(flows))
	shown := flows[first:min(first+linesPerPage, len(flows))]
	p.render(w, r, http.StatusOK, "detail", "Isi prakiraan / What the forecast is made of", map[string]any{"F": f, "Look": l, "Currency": f.unit(l), "Period": together(days), "Opening": opening, "Sums": summary, "Kind": kind, "KindName": nameOf(kind),
		"Lines": shown, "Count": len(flows), "First": first + 1, "Until": first + len(shown), "Page": page, "Earlier": page > 1, "Later": first+len(shown) < len(flows), "Day": len(days) == 1})
}

// lines are those of some days in a currency, the largest of a day first.
func (p *Pages) lines(r *http.Request, f forecast, l look, from, until time.Time) ([]shownLine, error) {
	identity, _ := shared.IdentityFromContext(r.Context())
	rows, err := p.pool.Query(r.Context(), `SELECT `+lineColumns+` FROM forecast_source_lines l JOIN forecast_runs run ON run.id=l.run_id
		WHERE run.company_id=$1 AND l.run_id=$2 AND l.expected_date BETWEEN $3::date AND $4::date AND ($5='' OR l.currency=$5) AND (l.certainty='COMMITTED' OR NOT $6::boolean) ORDER BY l.id`,
		identity.CompanyID, f.Run.ID, from, until, l.Currency, l.Committed)
	if err != nil {
		return nil, err
	}
	found, err := pgx.CollectRows(rows, pgx.RowToStructByPos[ForecastSourceLine])
	if err != nil {
		return nil, err
	}
	list := make([]shownLine, len(found))
	for i, line := range found {
		worth, err := fx.ParseDecimal(line.Amount)
		if err != nil {
			return nil, err
		}
		if l.Currency == "" && line.Currency != f.Rates.BaseCurrency {
			rate, err := f.Rates.value(line.Currency)
			if err != nil {
				return nil, err
			}
			worth = worth.Mul(rate).Round(2)
		}
		list[i] = shownLine{ForecastSourceLine: line, Name: nameOf(line.SourceType), Worth: worth}
	}
	slices.SortStableFunc(list, func(a, b shownLine) int {
		return cmp.Or(a.ExpectedDate.Compare(b.ExpectedDate), size(b.Worth).Cmp(size(a.Worth)))
	})
	return list, nil
}

// compared is a week of two forecasts.
type compared struct {
	From, To   time.Time
	A, B       *Period // nil when a forecast does not have the week
	Difference fx.Decimal
	Both       bool
}

func (p *Pages) compare(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	a, _ := strconv.ParseInt(q.Get("a"), 10, 64)
	b, _ := strconv.ParseInt(q.Get("b"), 10, 64)
	committed := q.Get("money") == "committed"
	first, err := p.read(r, a)
	if err != nil {
		p.failed(w, r, err)
		return
	}
	if b == 0 { // the first other one
		for _, s := range first.Scenarios {
			if s.ID != first.Scenario.ID {
				b = s.ID
				break
			}
		}
	}
	data := map[string]any{"A": first, "Scenarios": first.Scenarios, "Committed": committed, "Manage": anyOf(shared.PermFinanceForecastManage, p.granted(r))}
	if b != 0 {
		second, err := p.read(r, b)
		if err != nil {
			p.failed(w, r, err)
			return
		}
		data["B"], data["Both"] = second, []forecast{first, second}
		if first.Run != nil && second.Run != nil {
			one, err := Days(first.buckets, first.Rates, "", !committed)
			if err != nil {
				p.failed(w, r, err)
				return
			}
			other, err := Days(second.buckets, second.Rates, "", !committed)
			if err != nil {
				p.failed(w, r, err)
				return
			}
			lows := []Period{together(one), together(other)}
			data["Rows"], data["Lows"], data["LowDifference"], data["Currency"] = sideBySide(Weeks(one), Weeks(other)), lows, lows[1].Lowest.Sub(lows[0].Lowest), first.Rates.BaseCurrency
			data["OtherDay"] = !first.Run.AsOf.Equal(second.Run.AsOf)
		}
	}
	p.render(w, r, http.StatusOK, "compare", "Bandingkan skenario / Compare scenarios", data)
}

// sideBySide puts the weeks of two forecasts next to each other by their last day.
func sideBySide(a, b []Period) []compared {
	var rows []compared
	for len(a) > 0 || len(b) > 0 {
		var row compared
		if len(b) == 0 || len(a) > 0 && !a[0].To.After(b[0].To) {
			row.A, row.From, row.To = &a[0], a[0].From, a[0].To
		}
		if len(a) == 0 || len(b) > 0 && !b[0].To.After(a[0].To) {
			row.B, row.From, row.To = &b[0], b[0].From, b[0].To
		}
		if row.A != nil {
			a = a[1:]
		}
		if row.B != nil {
			b = b[1:]
		}
		if row.Both = row.A != nil && row.B != nil; row.Both {
			row.Difference = row.B.Closing.Sub(row.A.Closing)
		}
		rows = append(rows, row)
	}
	return rows
}

func (p *Pages) scenarios(w http.ResponseWriter, r *http.Request, form ScenarioForm, problem error) {
	identity, _ := shared.IdentityFromContext(r.Context())
	list, err := p.queries.ForecastScenarioList(r.Context(), identity.CompanyID)
	var currencies []string
	if err == nil {
		currencies, err = p.queries.ForecastCurrencies(r.Context(), identity.CompanyID)
	}
	if err != nil {
		p.failed(w, r, err)
		return
	}
	data, status := map[string]any{"Scenarios": list, "Currency": currencies[0], "Form": form, "Manage": anyOf(shared.PermFinanceForecastManage, p.granted(r))}, http.StatusOK
	if problem != nil {
		data["Problem"], status = shared.UserMessage(problem), http.StatusUnprocessableEntity
	}
	p.render(w, r, status, "scenarios", "Skenario prakiraan / Forecast scenarios", data)
}

func (p *Pages) addScenario(w http.ResponseWriter, r *http.Request) {
	identity, _ := shared.IdentityFromContext(r.Context())
	from, _ := strconv.ParseInt(r.PostFormValue("from_scenario_id"), 10, 64)
	form := ScenarioForm{Name: r.PostFormValue("name"), From: from}
	id, err := p.Add(shared.OnceOnly(r, "forecast scenario"), identity, form)
	if err != nil && !errors.Is(err, shared.ErrSentTwice) {
		p.logger.WarnContext(r.Context(), "add forecast scenario", slog.Any("error", err))
		p.scenarios(w, r, form, err)
		return
	}
	if err != nil {
		p.done(w, r, Path+"/scenarios", "", err)
		return
	}
	p.done(w, r, fmt.Sprintf("%s/scenarios/%d", Path, id), "Skenario dibuat / The scenario is there", nil)
}

// scenarioPage is what somebody typed on the page of a scenario, when it was refused.
type scenarioPage struct {
	Scenario   *ScenarioForm
	Adjustment *AdjustmentForm
	Problem    error
}

func param(r *http.Request, name string) int64 {
	id, _ := strconv.ParseInt(chi.URLParam(r, name), 10, 64)
	return id
}

func (p *Pages) scenario(w http.ResponseWriter, r *http.Request, typed scenarioPage) {
	identity, _ := shared.IdentityFromContext(r.Context())
	ctx, id := r.Context(), param(r, "id")
	list, err := p.queries.ForecastScenarioList(ctx, identity.CompanyID)
	if err != nil {
		p.failed(w, r, err)
		return
	}
	place := slices.IndexFunc(list, func(s sqlc.ForecastScenarioListRow) bool { return s.ID == id })
	if place < 0 {
		p.failed(w, r, ErrNotFound)
		return
	}
	adjustments, err := p.queries.ForecastAdjustmentList(ctx, sqlc.ForecastAdjustmentListParams{ScenarioID: id, CompanyID: identity.CompanyID})
	var currencies []string
	if err == nil {
		currencies, err = p.queries.ForecastCurrencies(ctx, identity.CompanyID)
	}
	if err != nil {
		p.failed(w, r, err)
		return
	}
	one := list[place]
	if typed.Scenario == nil {
		typed.Scenario = &ScenarioForm{Name: one.Name}
		if one.WarnBelow != "" {
			amount, _ := fx.ParseDecimal(one.WarnBelow)
			typed.Scenario.WarnBelow = strings.TrimSuffix(plain(amount), ".00")
		}
	}
	if typed.Adjustment == nil {
		typed.Adjustment = &AdjustmentForm{Currency: currencies[0], Date: shared.BusinessToday().Format(time.DateOnly), Out: true}
	}
	data, status := map[string]any{"Scenario": one, "Adjustments": adjustments, "Currencies": currencies, "Form": typed.Scenario, "New": typed.Adjustment, "Only": len(list) == 1, "Manage": anyOf(shared.PermFinanceForecastManage, p.granted(r))}, http.StatusOK
	if typed.Problem != nil {
		data["Problem"], status = shared.UserMessage(typed.Problem), http.StatusUnprocessableEntity
	}
	p.render(w, r, status, "scenario", "Skenario prakiraan / Forecast scenario", data)
}

func (p *Pages) changeScenario(w http.ResponseWriter, r *http.Request) {
	identity, _ := shared.IdentityFromContext(r.Context())
	form := ScenarioForm{Name: r.PostFormValue("name"), WarnBelow: r.PostFormValue("warn_below")}
	err := p.Change(r.Context(), identity, param(r, "id"), form)
	if err != nil && !errors.Is(err, ErrNotFound) {
		p.logger.WarnContext(r.Context(), "change forecast scenario", slog.Any("error", err))
		p.scenario(w, r, scenarioPage{Scenario: &form, Problem: err})
		return
	}
	p.done(w, r, fmt.Sprintf("%s/scenarios/%d", Path, param(r, "id")), "Skenario disimpan / The scenario is saved", err)
}

func (p *Pages) removeScenario(w http.ResponseWriter, r *http.Request) {
	identity, _ := shared.IdentityFromContext(r.Context())
	p.done(w, r, Path+"/scenarios", "Skenario dihapus / The scenario is removed", p.Remove(r.Context(), identity, param(r, "id")))
}

func adjustmentOf(r *http.Request) AdjustmentForm {
	return AdjustmentForm{Description: r.PostFormValue("description"), Amount: r.PostFormValue("amount"), Currency: r.PostFormValue("currency"), Date: r.PostFormValue("date"), Certainty: r.PostFormValue("certainty"),
		Out: r.PostFormValue("direction") != "in", Every: r.PostFormValue("every"), Until: r.PostFormValue("until")}
}

func (p *Pages) addAdjustment(w http.ResponseWriter, r *http.Request) {
	identity, _ := shared.IdentityFromContext(r.Context())
	form, id := adjustmentOf(r), param(r, "id")
	err := p.AddAdjustment(shared.OnceOnly(r, "forecast adjustment"), identity, id, form)
	if err != nil && !errors.Is(err, ErrNotFound) && !errors.Is(err, shared.ErrSentTwice) {
		p.logger.WarnContext(r.Context(), "add forecast adjustment", slog.Any("error", err))
		p.scenario(w, r, scenarioPage{Adjustment: &form, Problem: err})
		return
	}
	p.done(w, r, fmt.Sprintf("%s/scenarios/%d", Path, id), "Penyesuaian ditambahkan; perbarui prakiraannya / The adjustment is added; refresh the forecast", err)
}

// adjustment shows one to be changed: as it is, or as somebody typed it when that was refused.
func (p *Pages) adjustment(w http.ResponseWriter, r *http.Request, typed *AdjustmentForm, problem error) {
	identity, _ := shared.IdentityFromContext(r.Context())
	row, err := p.queries.ForecastAdjustmentByID(r.Context(), sqlc.ForecastAdjustmentByIDParams{ID: param(r, "id"), CompanyID: identity.CompanyID})
	var currencies []string
	if err == nil {
		currencies, err = p.queries.ForecastCurrencies(r.Context(), identity.CompanyID)
	}
	if err != nil {
		p.failed(w, r, err)
		return
	}
	if !slices.Contains(currencies, row.Currency) {
		currencies = append(currencies, row.Currency)
	}
	form, status := formOf(row), http.StatusOK
	data := map[string]any{"Scenario": row.ScenarioID, "ID": row.ID, "Currencies": currencies}
	if problem != nil {
		form, status, data["Problem"] = *typed, http.StatusUnprocessableEntity, shared.UserMessage(problem)
	}
	data["New"] = form
	p.render(w, r, status, "adjustment", "Ubah penyesuaian / Change an adjustment", data)
}

func (p *Pages) changeAdjustment(w http.ResponseWriter, r *http.Request) {
	identity, _ := shared.IdentityFromContext(r.Context())
	form := adjustmentOf(r)
	scenario, err := p.ChangeAdjustment(r.Context(), identity, param(r, "id"), form)
	if err != nil {
		p.logger.WarnContext(r.Context(), "change forecast adjustment", slog.Any("error", err))
		p.adjustment(w, r, &form, err) // which is not found when it is gone
		return
	}
	p.done(w, r, fmt.Sprintf("%s/scenarios/%d", Path, scenario), "Penyesuaian diubah; perbarui prakiraannya / The adjustment is changed; refresh the forecast", nil)
}

func (p *Pages) removeAdjustment(w http.ResponseWriter, r *http.Request) {
	identity, _ := shared.IdentityFromContext(r.Context())
	scenario, err := p.RemoveAdjustment(r.Context(), identity, param(r, "id"))
	if err != nil {
		p.failed(w, r, err)
		return
	}
	p.done(w, r, fmt.Sprintf("%s/scenarios/%d", Path, scenario), "Penyesuaian dihapus; perbarui prakiraannya / The adjustment is removed; refresh the forecast", nil)
}
