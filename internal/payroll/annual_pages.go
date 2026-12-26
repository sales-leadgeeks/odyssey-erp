package payroll

import (
	"encoding/csv"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

func (h *Handler) mountAnnual(r chi.Router) {
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAny(shared.PermPayrollView, shared.PermPayrollProcess))
		r.Get("/tax", func(w http.ResponseWriter, r *http.Request) { h.taxYear(w, r, nil) })
		r.Get("/tax.csv", h.taxYearCSV)
	})
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAny(shared.PermPayrollProcess))
		r.Post("/tax/openings", h.saveYear("Angka awal disimpan / The opening figures were saved", func(r *http.Request, company, user, _ int64) error {
			in := Opening{Year: taxYearOf(r), Source: r.PostFormValue("opening_source")}
			in.Months, _ = strconv.Atoi(strings.TrimSpace(r.PostFormValue("months")))
			var err error
			for field, amount := range map[string]*Money{"gross": &in.Gross, "pension": &in.Pension, "withheld": &in.Withheld} {
				if *amount, err = rupiah(r.PostFormValue(field)); err != nil {
					return err
				}
			}
			return h.repo.SetOpening(r.Context(), company, user, r.PostFormValue("employee"), in)
		}))
		r.Post("/tax/openings/import", h.saveYear("Angka awal disimpan / The opening figures were saved", func(r *http.Request, company, user, _ int64) error {
			_, err := h.repo.ImportOpenings(r.Context(), company, user, taxYearOf(r), r.PostFormValue("import_source"), r.PostFormValue("openings"))
			return err
		}))
		r.Post("/tax/former", h.saveYear("Bukti potong disimpan / The certificate was saved", func(r *http.Request, company, user, _ int64) error {
			var in FormerIncome
			for field, amount := range map[string]*Money{"former_net": &in.Net, "former_withheld": &in.Withheld} {
				var err error
				if *amount, err = rupiah(r.PostFormValue(field)); err != nil {
					return err
				}
			}
			return h.repo.SetFormer(r.Context(), company, user, r.PostFormValue("former_employee"), taxYearOf(r), in, r.PostFormValue("former_source"))
		}))
		r.Post("/tax/settled/{id}", h.saveYear("Dicatat / Recorded", func(r *http.Request, company, user, id int64) error {
			returned, err := shared.ParseOptionalMoney(r.PostFormValue("returned"))
			if err != nil {
				return err
			}
			return h.repo.SettleElsewhere(r.Context(), company, user, id, taxYearOf(r), Money(returned), r.PostFormValue("settled_reason"))
		}))
		r.Post("/tax/openings/{id}/remove", h.saveYear("Angka awal dihapus / The opening figures were removed", func(r *http.Request, company, user, id int64) error {
			return h.repo.RemoveOpening(r.Context(), company, user, id, taxYearOf(r))
		}))
	})
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAny(shared.PermPayrollPolicyAdmin))
		set := func(path, done string, do change) {
			r.Post("/settings/annual-rules"+path, h.save(h.settings, "/payroll/settings#annual", done, do))
		}
		set("", "Aturan disimpan; orang lain harus meninjaunya / The rules were saved; somebody else has to review them", func(r *http.Request, company, user, _ int64) error {
			rule, err := annualRuleForm(r)
			if err != nil {
				return err
			}
			return h.repo.AddAnnualRule(r.Context(), company, user, rule)
		})
		set("/{id}/review", "Aturan berlaku / The rules hold now", func(r *http.Request, company, user, id int64) error {
			return h.repo.ReviewAnnualRule(r.Context(), company, user, id)
		})
		set("/{id}/delete", "Aturan dihapus / The rules were deleted", func(r *http.Request, company, user, id int64) error {
			return h.repo.DeleteAnnualRule(r.Context(), company, user, id)
		})
	})
}

// taxYearOf is the year that a page or form is about; without one it is this year.
func taxYearOf(r *http.Request) int {
	year, err := strconv.Atoi(strings.TrimSpace(r.FormValue("year")))
	if err != nil || year < 2000 || year > 2200 {
		return shared.BusinessToday().Year()
	}
	return year
}

func (h *Handler) saveYear(done string, do change) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		h.save(h.taxYear, "/payroll/tax?year="+strconv.Itoa(taxYearOf(r)), done, do)(w, r)
	}
}

// bps reads a rate in per cent.
func bps(raw string) (int64, error) {
	rate, err := shared.ParseAmount(raw)
	if err != nil {
		return 0, err
	}
	if rate < 0 || rate > 100 {
		return 0, invalid("Persentase antara 0 dan 100", "A rate is between 0 and 100 per cent")
	}
	return int64(rate*100 + 0.5), nil
}

func annualRuleForm(r *http.Request) (rule AnnualRule, err error) {
	rule.FromYear, _ = strconv.Atoi(strings.TrimSpace(r.PostFormValue("from_year")))
	rule.Source = r.PostFormValue("source")
	if rule.JobExpenseBPS, err = bps(r.PostFormValue("job_expense")); err != nil {
		return rule, err
	}
	if rule.JobExpenseCap, err = rupiah(r.PostFormValue("job_expense_cap")); err != nil {
		return rule, err
	}
	if rule.Rounding, err = rupiah(r.PostFormValue("tax_rounding")); err != nil {
		return rule, err
	}
	limits, rates := r.PostForm["upper"], r.PostForm["rate"]
	for i, raw := range rates {
		limit := ""
		if i < len(limits) {
			limit = strings.TrimSpace(limits[i])
		}
		if strings.TrimSpace(raw) == "" && limit == "" {
			continue
		}
		var bracket PPh21AnnualBracket
		if bracket.RateBPS, err = bps(raw); err != nil {
			return rule, err
		}
		if limit != "" {
			upper, err := rupiah(limit)
			if err != nil {
				return rule, err
			}
			bracket.UpperBound = &upper
		}
		rule.Brackets = append(rule.Brackets, bracket)
	}
	return rule, nil
}

func (h *Handler) taxYear(w http.ResponseWriter, r *http.Request, problem error) {
	year := taxYearOf(r)
	people, err := h.repo.TaxYears(r.Context(), payrollCompanyID(r), year)
	if err != nil {
		h.logger.Error("tax of the year", slog.Int("year", year), slog.Any("error", err))
		shared.WriteHTTPError(w, http.StatusInternalServerError, "")
		return
	}
	h.render(w, r, "tax_year", "PPh 21 setahun / PPh 21 of a year", map[string]any{"People": people, "Year": year, "Past": year < shared.BusinessToday().Year()}, problem)
}

func (h *Handler) taxYearCSV(w http.ResponseWriter, r *http.Request) {
	year := taxYearOf(r)
	people, err := h.repo.TaxYears(r.Context(), payrollCompanyID(r), year)
	if err != nil {
		h.logger.Error("tax of the year as CSV", slog.Int("year", year), slog.Any("error", err))
		shared.WriteHTTPError(w, http.StatusInternalServerError, "")
		return
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", "attachment; filename=pph21-"+strconv.Itoa(year)+".csv")
	writer := csv.NewWriter(w)
	defer writer.Flush()
	_ = writer.Write([]string{"employee_number", "name", "tax_id", "ptkp", "months", "gross", "pension", "job_expense", "net_income", "ptkp_annual", "taxable_income", "tax_of_year", "withheld", "settled", "religious", "former_net", "former_withheld"})
	amount := func(m Money) string { return strconv.FormatInt(int64(m), 10) }
	for _, p := range people {
		row := []string{p.Number, p.Name, p.TaxID, p.PTKP, strconv.FormatInt(p.Months, 10), amount(p.Gross), amount(p.Pension), "", "", "", "", "", amount(p.Withheld), strconv.FormatBool(p.Final), "", amount(p.Former.Net), amount(p.Former.Withheld)}
		if p.Final {
			row[7], row[8], row[9], row[10], row[11], row[14] = amount(p.JobExpense), amount(p.Net), amount(p.PTKPAnnual), amount(p.Taxable), amount(p.Owed), amount(p.Religious)
		}
		if err := shared.WriteCSVRow(writer, row...); err != nil {
			h.logger.Error("write tax of the year", slog.Any("error", err))
			return
		}
	}
}
