package payroll

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

type change func(r *http.Request, company, user, id int64) error

func (h *Handler) mountInputs(r chi.Router) {
	r.Post("/{id}/adjustments", h.act("Dicatat; hitung lagi / Recorded; calculate again", h.onPeriod(func(r *http.Request, company, user, period int64) error {
		component, _ := strconv.ParseInt(r.PostFormValue("component_id"), 10, 64)
		amount, err := rupiah(r.PostFormValue("amount"))
		if err != nil {
			return err
		}
		return h.repo.AddAdjustment(r.Context(), company, user, period, r.PostFormValue("employee"), component, amount, r.PostFormValue("reason"))
	})))
	r.Post("/{id}/adjustments/{adjustmentID}/remove", h.act("Dihapus; hitung lagi / Removed; calculate again", h.onPeriod(func(r *http.Request, company, user, period int64) error {
		id, _ := strconv.ParseInt(chi.URLParam(r, "adjustmentID"), 10, 64)
		return h.repo.RemoveAdjustment(r.Context(), company, user, period, id)
	})))
	r.Post("/{id}/thr", h.act("THR dicatat; hitung lagi / The holiday allowance was recorded; calculate again", h.onPeriod(func(r *http.Request, company, user, period int64) error {
		amount, err := rupiah(r.PostFormValue("thr_amount"))
		if err != nil {
			return err
		}
		return h.repo.SetTHR(r.Context(), company, user, period, r.PostFormValue("thr_employee"), amount)
	})))
	r.Post("/{id}/thr/propose", h.act("THR diusulkan; periksa lalu hitung lagi / Holiday allowances were proposed; check them and calculate again", h.onPeriod(func(r *http.Request, company, user, period int64) error {
		holiday, err := shared.DayOr(r.PostFormValue("holiday"), time.Time{})
		if err != nil {
			return err
		}
		count, err := h.repo.ProposeTHR(r.Context(), company, user, period, holiday)
		if err == nil && count == 0 {
			err = invalid("Tidak ada karyawan lain yang berhak", "Nobody else is entitled to one")
		}
		return err
	})))
	r.Get("/recurring", func(w http.ResponseWriter, r *http.Request) { h.recurring(w, r, nil) })
	r.Post("/recurring", h.save(h.recurring, "/payroll/recurring", "Komponen bulanan disimpan / The monthly component was saved", func(r *http.Request, company, user, _ int64) error {
		component, _ := strconv.ParseInt(r.PostFormValue("component_id"), 10, 64)
		amount, err := rupiah(r.PostFormValue("amount"))
		if err != nil {
			return err
		}
		from, err := shared.DayOr(r.PostFormValue("from"), time.Time{})
		if err != nil {
			return err
		}
		var until *time.Time
		if last, err := shared.DayOr(r.PostFormValue("until"), time.Time{}); err != nil {
			return err
		} else if !last.IsZero() {
			until = &last
		}
		return h.repo.AddRecurring(r.Context(), company, user, r.PostFormValue("employee"), component, amount, from, until)
	}))
	r.Post("/recurring/{id}/end", h.save(h.recurring, "/payroll/recurring", "Komponen bulanan diakhiri / The monthly component was ended", func(r *http.Request, company, user, id int64) error {
		last, err := shared.DayOr(r.PostFormValue("last_day"), time.Time{})
		if err != nil {
			return err
		}
		return h.repo.EndRecurring(r.Context(), company, user, id, last)
	}))
}

func (h *Handler) mountSettings(r chi.Router) {
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAny(shared.PermPayrollPolicyAdmin))
		r.Get("/settings", func(w http.ResponseWriter, r *http.Request) { h.settings(w, r, nil) })
		set := func(path, done string, do change) {
			r.Post("/settings/"+path, h.save(h.settings, "/payroll/settings", done, do))
		}
		set("policies", "Aturan disimpan / The rules were saved", func(r *http.Request, company, user, _ int64) error {
			policy, err := policyForm(r)
			if err != nil {
				return err
			}
			return h.repo.SetPolicy(r.Context(), company, user, policy)
		})
		set("policies/{id}/remove", "Aturan dihapus / The rules were removed", func(r *http.Request, company, user, id int64) error {
			return h.repo.RemovePolicy(r.Context(), company, user, id)
		})
		set("accounts", "Akun disimpan / The accounts were saved", func(r *http.Request, company, user, _ int64) error {
			accounts := map[string]int64{}
			for kind, id := range map[string]string{
				"SALARY_EXPENSE": r.PostFormValue("salary_account_id"), "EMPLOYER_BPJS_EXPENSE": r.PostFormValue("employer_bpjs_account_id"), "PAYROLL_PAYABLE": r.PostFormValue("payable_account_id"),
				"PPH21_PAYABLE": r.PostFormValue("pph21_account_id"), "BPJS_PAYABLE": r.PostFormValue("bpjs_account_id"),
			} {
				accounts[kind], _ = strconv.ParseInt(id, 10, 64)
			}
			return h.repo.SetAccounts(r.Context(), company, user, accounts)
		})
		set("components", "Komponen disimpan / The component was saved", func(r *http.Request, company, user, _ int64) error {
			account, _ := strconv.ParseInt(r.PostFormValue("account_id"), 10, 64)
			return h.repo.SetComponent(r.Context(), company, user, Component{Code: r.PostFormValue("code"), Name: r.PostFormValue("name"), Kind: r.PostFormValue("kind"), Taxable: r.PostFormValue("taxable") != "", BPJSBase: r.PostFormValue("bpjs_base") != "", AccountID: account, Religious: r.PostFormValue("religious") != ""})
		})
		set("components/{id}/retire", "Komponen tidak ditawarkan lagi / The component is offered no more", func(r *http.Request, company, user, id int64) error {
			return h.repo.RetireComponent(r.Context(), company, user, id)
		})
		set("periods", "Periode dibuka / The period was opened", func(r *http.Request, company, user, _ int64) error {
			in := CreatePeriodInput{CompanyID: company, Code: strings.TrimSpace(r.PostFormValue("period_code"))}
			for field, day := range map[string]*time.Time{"starts_on": &in.StartsOn, "ends_on": &in.EndsOn, "pay_date": &in.PayDate} {
				var err error
				if *day, err = shared.DayOr(r.PostFormValue(field), time.Time{}); err != nil {
					return err
				}
			}
			return h.repo.AddPeriod(r.Context(), user, in)
		})
		set("periods/{id}/elsewhere", "Periode ini tidak dibayar di sini / This period is not paid here", func(r *http.Request, company, user, id int64) error {
			return h.repo.PaidElsewhere(r.Context(), company, user, id, r.PostFormValue("elsewhere_reason"), false)
		})
		set("periods/{id}/reopen", "Periode dibuka lagi / The period is open again", func(r *http.Request, company, user, id int64) error {
			return h.repo.PaidElsewhere(r.Context(), company, user, id, "", true)
		})
		set("periods/{id}/remove", "Periode dihapus / The period was removed", func(r *http.Request, company, user, id int64) error {
			return h.repo.RemovePeriod(r.Context(), company, user, id)
		})
	})
}

func policyForm(r *http.Request) (p CompanyPolicy, err error) {
	if p.From, err = shared.DayOr(r.PostFormValue("policy_from"), time.Time{}); err != nil {
		return p, err
	}
	p.OvertimeDivisor, _ = strconv.ParseInt(strings.TrimSpace(r.PostFormValue("divisor")), 10, 64)
	p.RoundingUnit, _ = strconv.ParseInt(strings.TrimSpace(r.PostFormValue("rounding")), 10, 64)
	p.RiskClass, p.Allowances = r.PostFormValue("risk_class"), r.PostFormValue("overtime_base") == "allowances"
	if r.PostFormValue("overtime_base") == "" {
		return p, invalid("Pilih dasar upah lembur", "Choose what overtime is paid on")
	}
	p.RestHours, _ = strconv.ParseInt(strings.TrimSpace(r.PostFormValue("rest_hours")), 10, 64)
	if p.RestHours == 0 && strings.TrimSpace(r.PostFormValue("rest_hours")) != "" {
		p.RestHours = -1 // refused with a reason
	}
	for field, bps := range map[string]*int64{"first_hour": &p.FirstBPS, "later_hours": &p.NextBPS, "rest_first": &p.RestFirstBPS, "rest_next": &p.RestNextBPS, "rest_later": &p.RestLaterBPS} {
		if strings.HasPrefix(field, "rest_") && strings.TrimSpace(r.PostFormValue(field)) == "" {
			continue // all of them or none
		}
		value, err := shared.ParseAmount(r.PostFormValue(field))
		if err != nil {
			return p, err
		}
		if value > 10 {
			value = 11 // refused with a reason
		}
		*bps = int64(value*10000 + 0.5)
	}
	return p, nil
}

// rupiah reads an amount of money that somebody typed: whole rupiah.
func rupiah(raw string) (Money, error) {
	amount, err := shared.ParseMoney(raw)
	if err != nil {
		return 0, err
	}
	if amount != float64(int64(amount)) || amount > 1e12 || amount < -1e12 {
		return 0, invalid("Isi jumlah dalam rupiah bulat", "Enter whole rupiah")
	}
	return Money(int64(amount)), nil
}

// explain is what somebody may read about a problem.
func explain(err error) string {
	var people PeopleError
	var wrong *shared.ValidationError
	switch {
	case errors.As(err, &people):
		return people.Error()
	case errors.As(err, &wrong):
		return wrong.Error()
	}
	return shared.UserSafeMessage(err)
}

func (h *Handler) id(r *http.Request) int64 {
	id, _ := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	return id
}

func say(r *http.Request, kind, message string) {
	if session := shared.SessionFromContext(r.Context()); session != nil {
		session.AddFlash(shared.FlashMessage{Kind: kind, Message: message})
	}
}

// onPeriod hands do the period of the run in the path.
func (h *Handler) onPeriod(do change) change {
	return func(r *http.Request, company, user, id int64) error {
		run, err := h.repo.GetRun(r.Context(), company, id)
		if err != nil {
			return err
		}
		return do(r, company, user, run.PeriodID)
	}
}

// address is where a run is shown.
func (h *Handler) address(run int64) string {
	if !h.pages {
		return "/payroll"
	}
	return fmt.Sprintf("/payroll/%d", run)
}

// act serves a button or form on the page of a run.
func (h *Handler) act(done string, do change) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		err := do(r, payrollCompanyID(r), payrollUserID(r), h.id(r))
		if err != nil && h.pages {
			h.run(w, r, err)
			return
		}
		if err != nil {
			h.logger.Warn("payroll action refused", slog.String("path", r.URL.Path), slog.Any("error", err))
			say(r, "error", explain(err))
		} else {
			say(r, "success", done)
		}
		http.Redirect(w, r, h.address(h.id(r)), http.StatusSeeOther)
	}
}

// save serves a form of another page.
func (h *Handler) save(page func(http.ResponseWriter, *http.Request, error), path, done string, do change) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if err := do(r, payrollCompanyID(r), payrollUserID(r), h.id(r)); err != nil {
			page(w, r, err)
			return
		}
		say(r, "success", done)
		http.Redirect(w, r, path, http.StatusSeeOther)
	}
}

func (h *Handler) discard(w http.ResponseWriter, r *http.Request) {
	if err := h.service.Discard(r.Context(), payrollCompanyID(r), h.id(r), payrollUserID(r)); err != nil {
		h.run(w, r, err)
		return
	}
	say(r, "success", "Draf dihapus / The draft was deleted")
	http.Redirect(w, r, "/payroll", http.StatusSeeOther)
}

// create makes the run of a period and calculates it.
func (h *Handler) create(w http.ResponseWriter, r *http.Request) {
	period, _ := strconv.ParseInt(r.PostFormValue("period_id"), 10, 64)
	run, err := h.service.CreateDraft(r.Context(), payrollCompanyID(r), period, payrollUserID(r))
	if err != nil {
		h.logger.Warn("create payroll run", slog.Any("error", err))
		say(r, "error", explain(err))
		http.Redirect(w, r, "/payroll", http.StatusSeeOther)
		return
	}
	if _, err := h.service.Calculate(r.Context(), run.CompanyID, run.ID); err != nil {
		h.logger.Warn("calculate payroll run", slog.Int64("run_id", run.ID), slog.Any("error", err))
		say(r, "error", explain(err))
	} else {
		say(r, "success", "Penggajian dibuat dan dihitung / The payroll was created and calculated")
	}
	http.Redirect(w, r, h.address(run.ID), http.StatusSeeOther)
}

func (h *Handler) list(w http.ResponseWriter, r *http.Request) {
	runs, err := h.service.Runs(r.Context(), payrollCompanyID(r))
	settings, err2 := h.repo.Settings(r.Context(), payrollCompanyID(r))
	if err := errors.Join(err, err2); err != nil {
		h.logger.Error("list payroll", slog.Any("error", err))
		shared.WriteHTTPError(w, http.StatusInternalServerError, "")
		return
	}
	var open []Period
	for _, period := range slices.Backward(settings.Periods) {
		if period.Open && period.RunID == 0 {
			open = append(open, period)
		}
	}
	figures := map[int64]string{} // where the list is the only page
	for _, run := range runs {
		if h.pages || run.Status != StatusDraft {
			continue
		}
		if figures[run.ID], err = h.repo.Figures(r.Context(), run.ID); err != nil {
			h.logger.Error("figures of a payroll", slog.Int64("run_id", run.ID), slog.Any("error", err))
		}
	}
	h.render(w, r, "runs", "Penggajian / Payroll", map[string]any{"Runs": runs, "Open": open, "Ready": settings.Ready(), "Figures": figures}, nil)
}

// run shows a run, and after a mistake what was typed.
func (h *Handler) run(w http.ResponseWriter, r *http.Request, problem error) {
	search := r.URL.Query().Get("search")
	detail, err := h.repo.Detail(r.Context(), payrollCompanyID(r), h.id(r), search)
	if errors.Is(err, pgx.ErrNoRows) {
		shared.WriteHTTPError(w, http.StatusNotFound, "")
		return
	}
	if err != nil {
		h.logger.Error("show payroll run", slog.Int64("run_id", h.id(r)), slog.Any("error", err))
		shared.WriteHTTPError(w, http.StatusInternalServerError, "")
		return
	}
	data := map[string]any{"Run": detail, "Search": search}
	if detail.Problem != nil {
		data["Obstacle"] = explain(detail.Problem)
	}
	h.render(w, r, "run", "Penggajian / Payroll "+detail.PeriodCode, data, problem)
}

func (h *Handler) recurring(w http.ResponseWriter, r *http.Request, problem error) {
	company, search := payrollCompanyID(r), r.URL.Query().Get("search")
	items, err := h.repo.ListRecurring(r.Context(), company, search)
	components, err2 := h.repo.Components(r.Context(), company)
	if err := errors.Join(err, err2); err != nil {
		h.logger.Error("list recurring components", slog.Any("error", err))
		shared.WriteHTTPError(w, http.StatusInternalServerError, "")
		return
	}
	components = slices.DeleteFunc(components, func(c Component) bool { return !c.Active })
	h.render(w, r, "recurring", "Komponen gaji bulanan / Monthly pay components", map[string]any{"Items": items, "More": len(items) > 500, "Components": components, "Search": search}, problem)
}

func (h *Handler) settings(w http.ResponseWriter, r *http.Request, problem error) {
	settings, err := h.repo.Settings(r.Context(), payrollCompanyID(r))
	accounts, err2 := h.repo.AccountChoices(r.Context(), payrollCompanyID(r))
	annual, err3 := h.repo.AnnualRules(r.Context(), payrollCompanyID(r))
	if err := errors.Join(err, err2, err3); err != nil {
		h.logger.Error("payroll settings", slog.Any("error", err))
		shared.WriteHTTPError(w, http.StatusInternalServerError, "")
		return
	}
	h.render(w, r, "settings", "Pengaturan penggajian / Payroll settings", map[string]any{"Settings": settings, "Accounts": accounts, "Annual": annual, "User": payrollUserID(r), "Lines": annualLines(r), "Form": settings.form()}, problem)
}

// form starts the form for new rules with those that hold last, so that what somebody does not mean to change stays.
func (s Settings) form() url.Values {
	form := url.Values{}
	if len(s.Policies) == 0 {
		return form
	}
	p := s.Policies[0]
	form.Set("divisor", strconv.FormatInt(p.OvertimeDivisor, 10))
	form.Set("overtime_base", map[bool]string{true: "allowances", false: "base"}[p.Allowances])
	form.Set("first_hour", p.First())
	form.Set("later_hours", p.Later())
	form.Set("risk_class", p.RiskClass)
	form.Set("rounding", strconv.FormatInt(p.RoundingUnit, 10))
	if p.RestHours > 0 {
		form.Set("rest_hours", strconv.FormatInt(p.RestHours, 10))
		form.Set("rest_first", p.RestFirst())
		form.Set("rest_next", p.RestNext())
		form.Set("rest_later", p.RestLater())
	}
	return form
}

// annualLines are the rows for the brackets of the tax of a year, with what was typed.
func annualLines(r *http.Request) [][2]string {
	lines := make([][2]string, 6)
	limits, rates := r.PostForm["upper"], r.PostForm["rate"]
	for i := range lines {
		if i < len(limits) {
			lines[i][0] = limits[i]
		}
		if i < len(rates) {
			lines[i][1] = rates[i]
		}
	}
	return lines
}

func (h *Handler) render(w http.ResponseWriter, r *http.Request, page, title string, data map[string]any, problem error) {
	granted, err := h.rbac.Granted(r)
	if err != nil {
		h.logger.Error("payroll permissions", slog.Any("error", err))
	}
	data["Processes"], data["Posts"], data["Admin"] = slices.Contains(granted, shared.PermPayrollProcess), slices.Contains(granted, shared.PermPayrollPost), slices.Contains(granted, shared.PermPayrollPolicyAdmin)
	if data["Today"] = shared.BusinessToday().Format(time.DateOnly); data["Form"] == nil {
		data["Form"] = url.Values{}
	}
	status := http.StatusOK
	if problem != nil {
		h.logger.Warn("payroll action refused", slog.String("path", r.URL.Path), slog.Any("error", problem))
		data["Problem"], data["Form"], status = explain(problem), r.PostForm, http.StatusBadRequest
	}
	var flash *shared.FlashMessage
	if session := shared.SessionFromContext(r.Context()); session != nil {
		flash = session.PopFlash()
	}
	if err := h.templates.RenderStatus(w, "pages/payroll/"+page+".html", view.TemplateData{Title: title, CSRFToken: shared.CSRFTokenFromContext(r.Context()), Flash: flash, CurrentPath: "/payroll", Data: data}, status); err != nil {
		h.logger.Error("render payroll", slog.String("page", page), slog.Any("error", err))
	}
}
