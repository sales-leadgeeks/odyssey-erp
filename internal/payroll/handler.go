package payroll

import (
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

type Handler struct {
	logger    *slog.Logger
	service   *Service
	repo      *Repository
	processor *PayslipProcessor
	templates *view.Engine
	csrf      *shared.CSRFManager
	rbac      rbac.Middleware
	pages     bool
}

// OfferPages adds everything but the list of runs with its buttons, the payslips and the file for the
// bank, which is what v0.10-core has.
func (h *Handler) OfferPages() { h.pages = true }

// NewHandler serves payroll. The pages read and change what a run is made from through repo.
func NewHandler(logger *slog.Logger, service *Service, repo *Repository, processor *PayslipProcessor, templates *view.Engine, csrf *shared.CSRFManager, middleware rbac.Middleware) *Handler {
	return &Handler{logger: logger, service: service, repo: repo, processor: processor, templates: templates, csrf: csrf, rbac: middleware}
}

// MountRoutes registers payroll.
func (h *Handler) MountRoutes(r chi.Router) {
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAny(shared.PermPayrollView, shared.PermPayrollProcess))
		r.Get("/", h.list)
		if h.pages {
			r.Get("/{id}", func(w http.ResponseWriter, r *http.Request) { h.run(w, r, nil) })
		}
	})
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAny(shared.PermPayrollProcess))
		r.Post("/", h.create)
		r.Post("/{id}/calculate", h.act("Penggajian dihitung / The payroll was calculated", func(r *http.Request, company, _, id int64) error {
			_, err := h.service.Calculate(r.Context(), company, id)
			return err
		}))
		r.Post("/{id}/submit", h.act("Penggajian diajukan untuk disetujui / The payroll was submitted for approval", func(r *http.Request, company, user, id int64) error {
			_, err := h.service.Submit(r.Context(), company, id, user, r.PostFormValue("figures"))
			return err
		}))
		if h.pages {
			r.Post("/{id}/discard", h.discard)
			h.mountInputs(r)
		}
	})
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAny(shared.PermPayrollPost))
		r.Get("/{id}/bank.csv", h.bankCSV)
		if !h.pages {
			return
		}
		r.Post("/{id}/post", h.act("Penggajian dibukukan / The payroll was posted", func(r *http.Request, company, user, id int64) error {
			return h.service.Finish(r.Context(), company, id, user)
		}))
		r.Post("/{id}/draft", h.act("Kembali menjadi draf / It is a draft again", func(r *http.Request, company, user, id int64) error {
			return h.service.BackToDraft(r.Context(), company, user, id, r.PostFormValue("draft_reason"))
		}))
		r.Post("/{id}/pay", h.act("Pembayaran dicatat / The payment was recorded", func(r *http.Request, company, user, id int64) error {
			bank, _ := strconv.ParseInt(r.PostFormValue("bank_account_id"), 10, 64)
			day, err := shared.DayOr(r.PostFormValue("paid_on"), time.Time{})
			if err != nil {
				return err
			}
			return h.service.Pay(r.Context(), company, user, id, bank, day)
		}))
		r.Post("/{id}/pay/undo", h.act("Catatan pembayaran dibatalkan / The payment was undone", func(r *http.Request, company, user, id int64) error {
			return h.service.UndoPayment(r.Context(), company, user, id, r.PostFormValue("undo_reason"))
		}))
		r.Post("/{id}/reverse", h.act("Penggajian dibatalkan; periodenya terbuka lagi / The payroll was reversed; its period is open again", func(r *http.Request, company, user, id int64) error {
			return h.service.Reverse(r.Context(), company, user, id, r.PostFormValue("reverse_reason"))
		}))
	})
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAny(shared.PermPayrollPayslipOwn, shared.PermPayrollPayslipManager, shared.PermPayrollView))
		r.Get("/payslips/{id}.pdf", h.payslip)
	})
	if h.pages {
		h.mountSettings(r)
		h.mountAnnual(r)
	}
}

func payrollUserID(r *http.Request) int64 {
	s := shared.SessionFromContext(r.Context())
	if s == nil {
		return 0
	}
	id, _ := strconv.ParseInt(s.User(), 10, 64)
	return id
}
func payrollCompanyID(r *http.Request) int64 {
	s := shared.SessionFromContext(r.Context())
	if s == nil {
		return 0
	}
	id, _ := strconv.ParseInt(s.Get("company_id"), 10, 64)
	return id
}

func (h *Handler) bankCSV(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	data, err := h.service.BankCSV(r.Context(), payrollCompanyID(r), id)
	if err != nil {
		shared.WriteErrorStatus(w, http.StatusConflict, err)
		return
	}
	w.Header().Set("Content-Type", "text/csv")
	w.Header().Set("Content-Disposition", "attachment; filename=payroll-bank.csv")
	_, _ = w.Write(data)
}
func (h *Handler) payslip(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	var perms []string
	if h.rbac.Service != nil {
		perms, _ = h.rbac.Service.EffectivePermissions(r.Context(), payrollUserID(r))
	}
	staff := slices.ContainsFunc(perms, func(p string) bool { return p == "payroll.view" || p == "payroll.process" || p == "payroll.post" })
	line, err := h.service.Payslip(r.Context(), payrollCompanyID(r), id, payrollUserID(r), staff)
	if own := line.UserID != nil && *line.UserID == payrollUserID(r); err == nil && !staff && !own && !slices.Contains(perms, shared.PermPayrollPayslipManager) {
		err = ErrUnauthorized // somebody else's takes the permission for that
	}
	if err != nil {
		// Missing and unauthorized payslips are deliberately indistinguishable.
		shared.WriteHTTPError(w, http.StatusNotFound, "")
		return
	}
	pdf, err := h.processor.Render(r.Context(), payrollCompanyID(r), PayslipRecord{ID: id, Line: line, PeriodCode: line.PeriodCode})
	if err != nil {
		shared.WriteHTTPError(w, http.StatusBadGateway, "")
		return
	}
	w.Header().Set("Content-Type", "application/pdf")
	w.Header().Set("Content-Disposition", "inline; filename=payslip.pdf")
	_, _ = w.Write(pdf)
}
