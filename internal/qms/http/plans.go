package qmshttp

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/masterdata/choices"
	"github.com/odyssey-erp/odyssey-erp/internal/qms"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

func by(r *http.Request) qms.By {
	return qms.By{CompanyID: currentCompany(r), UserID: currentUser(r)}
}

func (h *Handler) mountPlans(r chi.Router) {
	r.Route("/plans", func(r chi.Router) {
		r.Use(h.rbac.RequireAny(shared.PermQMSSpecificationView, shared.PermQMSSpecificationManage, shared.PermQMSInspectionView, shared.PermQMSAdmin))
		manages := h.rbac.RequireAny(shared.PermQMSSpecificationManage, shared.PermQMSAdmin)
		r.Get("/", h.listPlans)
		r.With(manages).Get("/new", func(w http.ResponseWriter, r *http.Request) { h.planForm(w, r, 0, newPlan(), nil) })
		r.With(manages).Post("/", h.savePlan)
		r.Get("/{id}", h.showPlan)
		r.With(manages).Get("/{id}/edit", h.editPlan)
		r.With(manages).Post("/{id}/edit", h.savePlan)
		r.With(manages).Post("/{id}/use", h.form("/qms/plans/{id}", "Tersimpan / Saved", func(ctx context.Context, r *http.Request, id int64) error {
			return h.service.SwitchPlan(ctx, by(r), id, r.PostFormValue("use") == "yes")
		}))
		// What happens to goods is the company's rule, and not that of whoever writes plans.
		r.With(h.rbac.RequireAny(shared.PermQMSAdmin)).Post("/rule", h.form("/qms/plans", "Tersimpan; berlaku untuk barang yang datang sesudah ini / Saved; it counts for goods that come from now on", func(ctx context.Context, r *http.Request, _ int64) error {
			return h.service.SetInspectionRule(ctx, by(r), r.PostFormValue("rule"))
		}))
	})
}

// renderStatus shows a page with a status of its own, for a form that was refused.
func (h *Handler) renderStatus(w http.ResponseWriter, r *http.Request, status int, page, title string, data map[string]any) {
	sess := shared.SessionFromContext(r.Context())
	token, _ := h.csrf.EnsureToken(r.Context(), sess)
	var flash *shared.FlashMessage
	if sess != nil {
		flash = sess.PopFlash()
	}
	if err := h.templates.RenderStatus(w, "pages/qms/"+page+".html", view.TemplateData{Title: title, CSRFToken: token, Flash: flash, CurrentPath: r.URL.Path, Data: data}, status); err != nil {
		h.logger.ErrorContext(r.Context(), "render a page of quality", slog.String("page", page), slog.Any("error", err))
	}
}

func (h *Handler) listPlans(w http.ResponseWriter, r *http.Request) {
	plans, err := h.service.Plans(r.Context(), currentCompany(r))
	if err != nil {
		h.failed(w, r, err, nil)
		return
	}
	rule, err := h.service.InspectionRule(r.Context(), currentCompany(r))
	if err != nil {
		h.failed(w, r, err, nil)
		return
	}
	h.render(w, r, "pages/qms/plans.html", "Rencana pemeriksaan / Inspection plans", map[string]any{"Plans": plans, "Rule": rule, "Rules": qms.Rules,
		"Manages": h.may(r, shared.PermQMSSpecificationManage, shared.PermQMSAdmin), "Governs": h.may(r, shared.PermQMSAdmin)})
}

func (h *Handler) showPlan(w http.ResponseWriter, r *http.Request) {
	company, id := currentCompany(r), parseInt64(chi.URLParam(r, "id"))
	plan, err := h.service.Plan(r.Context(), company, id)
	if err != nil {
		h.failed(w, r, err, qms.ErrInspectionPlanNotFound)
		return
	}
	history, err := h.service.PlanHistory(r.Context(), company, id)
	if err != nil {
		h.failed(w, r, err, nil)
		return
	}
	h.render(w, r, "pages/qms/plan.html", plan.Name, map[string]any{"Plan": plan, "History": history, "Manages": h.may(r, shared.PermQMSSpecificationManage, shared.PermQMSAdmin)})
}

// planForm shows the form with what is known or was typed.
func (h *Handler) planForm(w http.ResponseWriter, r *http.Request, id int64, plan typedPlan, problem error) {
	lists := choices.NewService(h.pool)
	products, err := lists.Products(r.Context(), currentCompany(r))
	categories, err2 := h.service.Categories(r.Context(), currentCompany(r))
	if err := errors.Join(err, err2); err != nil {
		h.failed(w, r, err, nil)
		return
	}
	title, status := "Rencana baru / New plan", http.StatusOK
	if id != 0 {
		title = "Ubah rencana / Change the plan"
	}
	data := map[string]any{"ID": id, "Plan": plan, "Blank": qms.Criterion{Kind: qms.ByMeasure}, "Products": products, "Categories": categories, "Occasions": qms.Occasions}
	if problem != nil {
		h.logger.WarnContext(r.Context(), "inspection plan", slog.Any("error", problem))
		status, data["Problem"] = http.StatusBadRequest, qms.UserMessage(problem)
	}
	h.renderStatus(w, r, status, "plan_form", title, data)
}

// typedPlan is a plan as it stands in the form.
type typedPlan struct {
	qms.PlanInput
	Product, StepText string
}

func newPlan() typedPlan {
	return typedPlan{PlanInput: qms.PlanInput{Occasion: qms.OnReceipt, SampleKind: qms.SampleAll, Criteria: []qms.Criterion{{Kind: qms.ByMeasure}}}}
}

func (h *Handler) editPlan(w http.ResponseWriter, r *http.Request) {
	id := parseInt64(chi.URLParam(r, "id"))
	plan, err := h.service.Plan(r.Context(), currentCompany(r), id)
	if err != nil {
		h.failed(w, r, err, qms.ErrInspectionPlanNotFound)
		return
	}
	typed := typedPlan{PlanInput: qms.PlanInput{Name: plan.Name, Description: plan.Description, ProductID: plan.ProductID, CategoryID: plan.CategoryID, Occasion: plan.Occasion, Step: plan.Step, SampleKind: plan.SampleKind, SampleNumber: plan.SampleNumber, Criteria: plan.Criteria}, Product: plan.Product}
	if plan.Step > 0 {
		typed.StepText = strconv.Itoa(int(plan.Step))
	}
	if len(typed.Criteria) == 0 {
		typed.Criteria = newPlan().Criteria
	}
	h.planForm(w, r, id, typed, nil)
}

func (h *Handler) savePlan(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		shared.WriteHTTPError(w, http.StatusBadRequest, "")
		return
	}
	id := parseInt64(chi.URLParam(r, "id"))
	typed, err := h.readPlan(r)
	if err != nil {
		h.planForm(w, r, id, typed, err)
		return
	}
	saved, err := h.service.SavePlan(shared.OnceOnly(r, "inspection plan"), by(r), id, typed.PlanInput)
	if errors.Is(err, qms.ErrInspectionPlanNotFound) {
		h.failed(w, r, err, qms.ErrInspectionPlanNotFound)
		return
	}
	if err != nil {
		h.planForm(w, r, id, typed, err)
		return
	}
	h.redirectWithFlash(w, r, "/qms/plans/"+strconv.FormatInt(saved, 10), "success", "Rencana disimpan / The plan was saved")
}

func (h *Handler) readPlan(r *http.Request) (typedPlan, error) {
	field := func(name string) string { return strings.TrimSpace(r.PostFormValue(name)) }
	plan := typedPlan{Product: field("product"), StepText: field("step"), PlanInput: qms.PlanInput{Name: field("name"), Description: field("description"), CategoryID: parseInt64(r.PostFormValue("category_id")), Occasion: field("occasion"),
		SampleKind: field("sample_kind"), SampleNumber: field("sample_number")}}
	column := func(name string, line int) string {
		if values := r.PostForm[name]; line < len(values) {
			return strings.TrimSpace(values[line])
		}
		return ""
	}
	for i := range r.PostForm["criterion"] {
		c := qms.Criterion{Name: column("criterion", i), Kind: column("kind", i), Lower: column("lower", i), Upper: column("upper", i), Unit: column("unit", i), Instructions: column("instructions", i), Optional: column("required", i) == "no"}
		if c.Name != "" || c.Lower != "" || c.Upper != "" || c.Unit != "" || c.Instructions != "" {
			plan.Criteria = append(plan.Criteria, c)
		}
	}
	if plan.StepText != "" {
		step, err := strconv.ParseInt(plan.StepText, 10, 32)
		if err != nil || step <= 0 {
			return plan, shared.NewValidationError("", "Nomor langkah adalah angka seperti di routing, misalnya 10 / The number of a step is as in the routing, for example 10")
		}
		plan.Step = int32(step)
	}
	if plan.Product != "" {
		found, err := choices.NewService(h.pool).Find(r.Context(), currentCompany(r), []string{plan.Product})
		if err != nil {
			return plan, err
		}
		product, ok := found[plan.Product]
		if !ok {
			return plan, qms.ErrProductNotFound
		}
		plan.ProductID = product.ID
	}
	if len(plan.Criteria) == 0 {
		plan.Criteria = newPlan().Criteria
	}
	return plan, nil
}

// states are what a list of inspections can be narrowed to.
var (
	inspectionStates  = []string{"PLANNED", "IN_PROGRESS", "HOLD", "PASSED", "CLOSED", "FAILED", "CANCELLED"}
	inspectionModules = []string{qms.HoldModuleGRN, qms.HoldModuleWorkOrder, "INVENTORY", "OTHER"}
)

func oneOf(value string, known []string) string {
	if slices.Contains(known, value) {
		return value
	}
	return ""
}
