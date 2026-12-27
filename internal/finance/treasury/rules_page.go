package treasury

import (
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/finance/automation"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

const rulesPath = "/finance/treasury/rules"

// SetRules adds the page on which a company decides about its payments, its forecast and its bank feeds.
func (h *OperationsHandler) SetRules(rules *RulesRepository) { h.rules = rules }

func (h *OperationsHandler) mountRules(r chi.Router, require func(...string) func(http.Handler) http.Handler) {
	if h == nil || h.rules == nil {
		return
	}
	r.With(require(shared.PermFinanceAutomationManage)).Get("/rules", h.showRules)
	r.With(require(shared.PermFinanceAutomationManage)).Post("/rules", h.saveRules)
}

func (h *OperationsHandler) showRules(w http.ResponseWriter, r *http.Request) {
	identity, _ := shared.IdentityFromContext(r.Context())
	rules, err := h.rules.Rules(r.Context(), identity.CompanyID)
	if err != nil {
		h.renderError(w, r, http.StatusInternalServerError, err)
		return
	}
	h.renderRules(w, r, rules, rulesText{Version: rules.Version, MaxItem: rules.Policy.MaxItemAmount.Short(), MaxBatch: rules.Policy.MaxBatchAmount.Short(), CutOff: rules.Policy.cutOff(),
		WorkingDays: rules.Policy.CalendarID != nil, Holidays: dayList(rules.Policy.Holidays), Weeks: number(rules.ForecastHorizonWeeks), Minutes: strconv.Itoa(rules.BankFeedSyncIntervalMinutes),
		Overdue: number(rules.ForecastOverdueDays), VAT: number(rules.VATDueDay), Withheld: number(rules.WithheldTaxDueDay), Contributions: number(rules.ContributionsDueDay)}, "")
}

// rulesText is what the form shows as text: what is kept, or what somebody typed.
type rulesText struct {
	Version, MaxItem, MaxBatch, CutOff, Holidays, Weeks, Minutes string
	Overdue, VAT, Withheld, Contributions                        string
	WorkingDays                                                  bool
}

func (h *OperationsHandler) renderRules(w http.ResponseWriter, r *http.Request, rules Rules, text rulesText, problem string) {
	h.render(w, r, "pages/finance/payment_rules.html", "Aturan pembayaran / Payment rules", map[string]any{"Rules": rules, "Text": text, "Problem": problem})
}

func (h *OperationsHandler) saveRules(w http.ResponseWriter, r *http.Request) {
	identity, _ := shared.IdentityFromContext(r.Context())
	if err := r.ParseForm(); err != nil {
		shared.WriteHTTPError(w, http.StatusBadRequest, "")
		return
	}
	text := func(name string) string { return strings.TrimSpace(r.PostForm.Get(name)) }
	ticked := func(name string) bool { return r.PostForm.Has(name) }
	form := rulesText{Version: text("version"), MaxItem: text("max_item"), MaxBatch: text("max_batch"), CutOff: text("cut_off"), Holidays: text("holidays"), Weeks: text("forecast_weeks"), Minutes: text("bank_feed_minutes"), WorkingDays: ticked("working_days"),
		Overdue: text("forecast_overdue_days"), VAT: text("vat_due_day"), Withheld: text("withheld_tax_due_day"), Contributions: text("contributions_due_day")}
	rules := Rules{Version: form.Version, Settings: automation.DefaultSettings(identity.CompanyID)}
	rules.UpdatedBy = identity.UserID
	rules.PaymentMakerCheckerEnabled, rules.Policy.RequiresMakerChecker = ticked("maker_checker"), ticked("maker_checker")
	rules.PaymentExecutorSeparationEnabled = ticked("separate_sender")
	rules.PaymentSchedulingEnabled, rules.PaymentExecutionEnabled = ticked("through_provider"), ticked("through_provider")
	rules.CashForecastEnabled, rules.BankFeedAutoSyncEnabled = ticked("forecast"), ticked("bank_feeds")

	err := rules.read(form)
	if err == nil {
		err = h.rules.Save(r.Context(), rules, form.WorkingDays)
	}
	if err != nil {
		h.logger.Warn("save payment rules", "company_id", identity.CompanyID, "error", err)
		w.WriteHeader(http.StatusUnprocessableEntity)
		h.renderRules(w, r, rules, form, shared.UserMessage(err))
		return
	}
	h.flashRedirect(w, r, rulesPath, "success", "Aturan disimpan / The rules are saved")
}

// read takes the numbers and days of the form.
func (rules *Rules) read(form rulesText) error {
	for _, limit := range []struct {
		typed string
		to    *Amount
	}{{form.MaxItem, &rules.Policy.MaxItemAmount}, {form.MaxBatch, &rules.Policy.MaxBatchAmount}} {
		if limit.typed == "" {
			continue
		}
		typed, err := shared.ParseMoneyText(limit.typed)
		if errors.Is(err, shared.ErrUnclearAmount) {
			return err
		}
		amount, invalid := ParseAmount(typed)
		if err != nil || invalid != nil || !amount.IsPositive() {
			return shared.NewValidationError("", "Batas harus angka lebih dari nol, misalnya 1500000.50 / A limit has to be a number above zero, for example 1500000.50")
		}
		*limit.to = amount
	}
	if form.CutOff != "" {
		clock, err := time.Parse("15:04", form.CutOff)
		if err != nil || clock.Hour() == 0 && clock.Minute() == 0 {
			return shared.NewValidationError("", "Tulis batas waktu seperti 15:00 / Write the cut-off time like 15:00")
		}
		rules.Policy.CutOffTime = durationPtr(time.Duration(clock.Hour())*time.Hour + time.Duration(clock.Minute())*time.Minute)
	}
	for _, typed := range strings.Fields(form.Holidays) {
		day, err := time.Parse(time.DateOnly, typed)
		if err != nil {
			shown := shared.CleanText(typed, 20)
			return shared.NewValidationError("", "Hari libur "+shown+" bukan tanggal seperti 2026-08-17 / The holiday "+shown+" is not a date like 2026-08-17")
		}
		rules.Policy.Holidays = append(rules.Policy.Holidays, day)
	}
	slices.SortFunc(rules.Policy.Holidays, time.Time.Compare)
	if len(rules.Policy.Holidays) > 1000 {
		return shared.NewValidationError("", "Paling banyak 1000 hari libur / At most 1000 holidays")
	}
	horizon, weeksErr := strconv.ParseInt(form.Weeks, 10, 16)
	interval, minutesErr := strconv.Atoi(form.Minutes)
	if errors.Join(weeksErr, minutesErr) != nil {
		return errRuleNumbers
	}
	rules.ForecastHorizonWeeks, rules.BankFeedSyncIntervalMinutes = int16(horizon), interval
	if rules.Validate() != nil {
		return errRuleNumbers
	}
	for _, days := range []struct {
		typed string
		to    *int16
	}{{form.Overdue, &rules.ForecastOverdueDays}, {form.VAT, &rules.VATDueDay}, {form.Withheld, &rules.WithheldTaxDueDay}, {form.Contributions, &rules.ContributionsDueDay}} {
		value, err := strconv.ParseInt(days.typed, 10, 16)
		if *days.to = int16(value); err != nil || rules.Validate() != nil {
			return errRuleDays
		}
	}
	return nil
}

func number(value int16) string { return strconv.Itoa(int(value)) }

var errRuleDays = shared.NewValidationError("", "Piutang terlambat 0 sampai 365 hari; tanggal pajak dan iuran 1 sampai 31 / Late receivables for 0 to 365 days; the days for taxes and contributions are 1 to 31")

var errRuleNumbers = shared.NewValidationError("", "Prakiraan 1 sampai 26 minggu, mutasi bank setiap 15 sampai 10080 menit / A forecast of 1 to 26 weeks, bank transactions every 15 to 10080 minutes")

func dayList(days []time.Time) string {
	list := make([]string, len(days))
	for i, day := range days {
		list[i] = day.Format(time.DateOnly)
	}
	return strings.Join(list, "\n")
}
