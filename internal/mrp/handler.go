package mrp

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/inventory"
	"github.com/odyssey-erp/odyssey-erp/internal/outbox"
	"github.com/odyssey-erp/odyssey-erp/internal/qms"
	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/signin"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

type Handler struct {
	service    *Service
	rbac       rbac.Middleware
	pool       *pgxpool.Pool
	stock      *inventory.Service
	executor   *ProductionExecutor
	planner    *PlanningRunService
	scheduler  *SchedulingService
	exceptions *ExceptionService
	analytics  *ManufacturingAnalytics
	compliance GovernanceStore
	decisions  *DecisionService
	gates      bool
	costs      bool
	templates  *view.Engine
	csrf       *shared.CSRFManager
	qms        QMSService
	outbox     *outbox.Repository
	holds      inventory.HoldChecker
	quality    *qms.Service
}

type QMSService interface {
	CreateQualityHold(ctx context.Context, req qms.CreateQualityHoldRequest) (qms.QualityHold, error)
	ReleaseQualityHold(ctx context.Context, id, companyID, actorID int64) error
	CreateInspection(ctx context.Context, req qms.CreateInspectionRequest) (qms.Inspection, error)
}

func NewHandler(s *Service, m rbac.Middleware, pools ...*pgxpool.Pool) *Handler {
	var p *pgxpool.Pool
	if len(pools) > 0 {
		p = pools[0]
	}
	h := &Handler{service: s, rbac: m, pool: p, planner: NewPlanningRunService(p), scheduler: NewSchedulingService(p), exceptions: NewExceptionService(p), analytics: NewManufacturingAnalytics(p)}
	h.SetSignIn(nil, false)
	return h
}

// SetSignIn connects the check of the password or code with which users sign, and says
// whether they need the role to sign in the company of the record.
func (h *Handler) SetSignIn(checker *signin.Checker, rolesInCompany bool) {
	signer := NewComplianceService(h.pool, checker, rolesInCompany)
	signer.releases = h.gates
	h.compliance, h.decisions = signer, NewDecisionService(h.pool, signer)
}

// SetDecisionGates lets production wait for the decisions that a company wants. A profile without the pages on which
// people decide leaves it off.
func (h *Handler) SetDecisionGates(on bool) {
	h.gates = on
	h.decisions.signer.releases = on
	if h.executor != nil {
		h.executor.gates = on
	}
}

// SetProductionCosts lets the minutes at workplaces and the work of suppliers become part of the cost of goods.
func (h *Handler) SetProductionCosts(on bool) {
	h.costs = on
	if h.executor != nil {
		h.executor.costs = on
	}
}

func (h *Handler) SetInventoryService(stock *inventory.Service) {
	h.stock = stock
	h.executor = NewProductionExecutor(h.pool, stock)
	h.executor.SetHoldChecker(h.holds)
	h.executor.SetInspections(h.quality)
	h.executor.gates, h.executor.costs = h.gates, h.costs
}
func (h *Handler) SetQMSService(qms QMSService) {
	h.qms = qms
}

// SetGovernanceStore replaces the governance store (signing and the
// governance read models). Production keeps the ComplianceService built by
// NewHandler; handler tests inject a fake.
func (h *Handler) SetGovernanceStore(store GovernanceStore) {
	h.compliance = store
}

// SetHoldChecker stores the quality-hold checker and applies it to the
// production executor, whose Complete and ReportOperation then refuse a work
// order with an ACTIVE WORK_ORDER hold. It is re-applied when
// SetInventoryService rebuilds the executor. Only the full release profile
// wires it (cmd/odyssey wireQualityHolds); SetQMSService never does.
func (h *Handler) SetHoldChecker(checker inventory.HoldChecker) {
	h.holds = checker
	if h.executor != nil {
		h.executor.SetHoldChecker(checker)
	}
}

// Executor carries out production. Quality asks it for what somebody has decided.
func (h *Handler) Executor() *ProductionExecutor { return h.executor }

// SetInspections stores the service that asks for inspections, and applies it to the production executor, as
// SetHoldChecker does.
func (h *Handler) SetInspections(quality *qms.Service) {
	h.quality = quality
	if h.executor != nil {
		h.executor.SetInspections(quality)
	}
}

// InspectionsConfigured reports whether quality hears of steps and finished goods.
func (h *Handler) InspectionsConfigured() bool { return h.quality != nil }

// HoldCheckerConfigured reports whether a quality-hold checker is attached.
func (h *Handler) HoldCheckerConfigured() bool {
	return h.holds != nil
}
func (h *Handler) SetManufacturingAccounting(accounting ManufacturingAccounting) {
	if h.executor != nil {
		h.executor.SetAccounting(accounting)
	}
}
func (h *Handler) SetUI(templates *view.Engine, csrf *shared.CSRFManager) {
	h.templates, h.csrf = templates, csrf
}
func (h *Handler) SetOutboxRepository(repo *outbox.Repository) {
	h.outbox = repo
}

// Permissions of this module. Whoever manages it may do everything but sign; planners plan, operators produce.
const (
	permView     = "mrp.view"
	permManage   = "mrp.manage"
	permPlanner  = "mrp.planner"
	permOperator = "mrp.operator"
	permPolicy   = "mrp.policy.manage"
)

// MountRoutes registers the routes below /mrp. Pages and other programs use the same addresses: a program that
// accepts JSON gets that.
func (h *Handler) MountRoutes(r chi.Router) {
	workOrder := shared.OwnRecord(h.pool, nil, "id", `SELECT 1 FROM mrp_work_orders WHERE id=$1 AND company_id=$2`)
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAny(permView, permManage, permPlanner, permOperator))
		r.Get("/dispatch", h.orPage(h.dispatch, h.ordersPage))
		r.With(workOrder).Get("/work-orders/{id}/dispatch", h.orderPage)
		r.With(workOrder).Get("/work-orders/{id}/operations", h.listWorkOrderOperations)
		r.With(workOrder).Get("/work-orders/{id}/wip", h.workOrderWIP)
		r.Get("/boms", h.recipesPage)
		r.Get("/boms/revisions", h.listBOMRevisions)
		r.Get("/wip-locations", h.orPage(h.listWIPLocations, h.workplacesPage))
		r.Get("/wip-locations/manage", h.workplacesPage)
		r.Get("/scheduling", h.schedulePage)
		r.Get("/exceptions", h.orPage(h.listExceptions, h.planningPage))
		// It has always answered programs without asking what they accept.
		r.Get("/genealogy", func(w http.ResponseWriter, r *http.Request) {
			if strings.Contains(r.Header.Get("Accept"), "text/html") {
				h.tracePage(w, r)
				return
			}
			h.genealogy(w, r)
		})
		r.Get("/quality", h.qualityPage)
		r.Get("/analytics", h.orPage(h.analyticsJSON, h.analyticsPage))
		r.Get("/analytics/export.csv", h.analyticsExport)
	})
	post := func(r chi.Router, path string, status int, action, done string, do func(context.Context, *request) (int64, any, error)) {
		r.Post(path, h.act(status, action, done, do))
	}
	r.Group(func(r chi.Router) { // what people at the machines do
		r.Use(h.rbac.RequireAny(permManage, permOperator), body.Middleware)
		post(r, "/work-orders/{id}/start", http.StatusOK, "mrp.work_order.start", "Produksi dimulai / Production has started", h.start)
		post(r, "/work-orders/{id}/complete", http.StatusOK, "mrp.work_order.complete", "Tersimpan / Saved", h.complete)
		post(r, "/work-orders/{id}/operations/{operationID}/report", http.StatusOK, "mrp.work_order.report", "Laporan disimpan / The report was saved", h.reportOperation)
		post(r, "/work-orders/{id}/reports/{reportID}/take-back", http.StatusOK, "mrp.work_order.unreport", "Laporan ditarik kembali / The report was taken back", h.takeBackReport)
		post(r, "/work-orders/{id}/materials/issue", http.StatusNoContent, "mrp.work_order.issue", "Bahan dikeluarkan / The material was issued", h.moveMaterial(false))
		post(r, "/work-orders/{id}/materials/return", http.StatusNoContent, "mrp.work_order.return", "Bahan dikembalikan / The material went back", h.moveMaterial(true))
	})
	r.Group(func(r chi.Router) { // what planners do
		r.Use(h.rbac.RequireAny(permManage, permPlanner), body.Middleware)
		post(r, "/work-orders", http.StatusCreated, "mrp.work_order.create", "Perintah produksi dibuat / The production order was created", h.createWorkOrder)
		post(r, "/work-orders/{id}/release", http.StatusOK, "mrp.work_order.release", "Perintah produksi dirilis / The production order was released", h.release)
		post(r, "/planning-policies", http.StatusCreated, "mrp.planning_rule.save", "Aturan disimpan / The rule was saved", h.createPlanningPolicy)
		post(r, "/planning-runs", http.StatusCreated, "mrp.planning_run.create", "Perencanaan selesai / Planning is done", h.runPlanning)
		post(r, "/planning-timetable", http.StatusNoContent, "mrp.planning_timetable.save", "Jadwal perencanaan disimpan / The timetable of planning was saved", h.savePlanningTimetable)
		post(r, "/planning-recommendations/{id}/firm", http.StatusCreated, "mrp.planning_recommendation.firm", "Pesanan dibuat sebagai draf / The order was made as a draft", h.firmPlanningRecommendation)
		post(r, "/exceptions/{id}/actions", http.StatusNoContent, "mrp.exception.act", "Tersimpan / Saved", h.exceptionAction)
		post(r, "/scheduling/run", http.StatusOK, "mrp.schedule.run", "Jadwal dihitung / The schedule was worked out", h.runScheduling)
		post(r, "/operations/{id}/reschedule", http.StatusNoContent, "mrp.operation.reschedule", "Jadwal disimpan / The schedule was saved", h.rescheduleOperation)
		post(r, "/operations/{id}/split", http.StatusCreated, "mrp.operation.split", "Langkah dibagi / The step was split", h.splitOperation)
	})
	r.Group(func(r chi.Router) { // recipes, workplaces, and what goes to quality
		r.Use(h.rbac.RequireAny(permManage))
		r.Get("/compliance/audit-export.csv", h.complianceAuditExport)
		r = r.With(body.Middleware)
		post(r, "/boms", http.StatusCreated, "mrp.bom.create", "Resep disimpan sebagai draf / The recipe was saved as a draft", h.createBOM)
		post(r, "/boms/{id}/revisions", http.StatusCreated, "mrp.bom.revise", "Revisi disimpan sebagai draf / The revision was saved as a draft", h.createBOMRevision)
		post(r, "/boms/{id}/approve", http.StatusOK, "mrp.bom.approve", "Resep disetujui / The recipe was approved", h.approveBOM)
		post(r, "/routings", http.StatusCreated, "mrp.routing.create", "Langkah kerja disimpan / The steps were saved", h.createRouting)
		post(r, "/work-centers", http.StatusCreated, "mrp.work_center.save", "Tempat kerja disimpan / The workplace was saved", h.createWorkCenter)
		post(r, "/work-centers/{id}/shifts", http.StatusCreated, "mrp.work_center.shift", "Jam kerja disimpan / The hours were saved", h.createWorkCenterShift)
		post(r, "/work-centers/{id}/calendar-exceptions", http.StatusCreated, "mrp.work_center.day", "Hari khusus disimpan / The special day was saved", h.createCalendarException)
		post(r, "/wip-locations", http.StatusCreated, "mrp.wip_location.save", "Gudang barang dalam proses disimpan / The warehouse for work in progress was saved", h.createWIPLocation)
		post(r, "/wip-locations/{id}/deactivate", http.StatusNoContent, "mrp.wip_location.deactivate", "Tidak dipakai lagi / Not in use any more", h.deactivateWIPLocation)
		post(r, "/subcontract-operations", http.StatusCreated, "mrp.subcontract.send", "Dikirim ke pemasok / Sent to the supplier", h.createSubcontractOperation)
		post(r, "/subcontract-operations/{id}/receive", http.StatusNoContent, "mrp.subcontract.receive", "Diterima dari pemasok / Received from the supplier", h.receiveSubcontractOperation)
		post(r, "/subcontract-operations/{id}/judge", http.StatusNoContent, "mrp.subcontract.judge", "Hasil pemeriksaan disimpan / The outcome of the inspection was saved", h.judgeSubcontractOperation)
		post(r, "/subcontract-operations/{id}/take-back", http.StatusNoContent, "mrp.subcontract.unaccept", "Barang yang sudah diterima ditarik kembali / The accepted goods were taken back", h.takeBackSubcontractGoods)
		post(r, "/inspections", http.StatusAccepted, "mrp.quality.inspection", "Pemeriksaan diminta / The inspection was asked for", h.createInspection)
		post(r, "/inspection-plans", http.StatusAccepted, "mrp.quality.plan", "Rencana pemeriksaan diminta / The inspection plan was asked for", h.createInspectionPlan)
		post(r, "/quality-holds", http.StatusAccepted, "mrp.quality.hold", "Penahanan diminta; berlaku sebentar lagi / The hold was asked for and takes effect shortly", h.createQualityHold)
		// Releasing goods is the decision of quality, here as under /qms.
		post(r.With(h.rbac.RequireAny(shared.PermQMSHoldManage)), "/quality-holds/{id}/release", http.StatusAccepted, "mrp.quality.release", "Pelepasan diminta / The release was asked for", h.releaseQualityHold)
		post(r, "/nonconformances", http.StatusAccepted, "mrp.quality.nonconformity", "Ketidaksesuaian dilaporkan / The nonconformity was reported", h.createNCR)
		post(r, "/capas", http.StatusAccepted, "mrp.quality.action", "Tindakan diminta / The action was asked for", h.createCAPA)
		// Who signs is a matter of access, not of production.
		post(r.With(h.rbac.RequireAny(shared.PermPermissionsAssign)), "/policies", http.StatusNoContent, "", "Kebijakan disimpan / The policy was saved", h.savePolicy)
	})
	// Governance read pages: any MRP user may read the audit log and gates.
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAny(permView, permManage))
		r.Get("/decisions/audit", h.auditLogViewer)
		r.Get("/gates/{gateType}/status", h.gateStatusDisplay)
	})
	// Decisions that production waits for. Whoever may do something asks for its decision; who takes a step is in the
	// policy.
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAny(permView, permManage, permPlanner, permOperator, permissionQualityApprove, permPolicy))
		r.Get("/decisions", h.decisionsPage)
		r.Get("/decisions/{id}", h.decisionPage)
		r.Get("/decisions/{id}/evidence/{evidenceID}", h.evidenceFile)
		r.With(h.rbac.RequireAny(permManage, permPlanner, permOperator)).Post("/decisions/ask", h.askDecision)
		r.With(h.rbac.RequireAny(permManage, permPlanner, permOperator)).Post("/decisions/{id}/withdraw", h.withdrawDecision)
		r.With(h.rbac.RequireAny(permManage, permPlanner, permOperator, permissionQualityApprove)).Post("/decisions/{id}/evidence", h.addEvidence)
	})
	r.With(h.rbac.RequireAny(permPolicy)).Get("/decision-policies", h.decisionPoliciesPage)
	r.With(h.rbac.RequireAny(permPolicy)).Post("/decision-policies", h.saveDecisionPolicy)
	// Governance signing: the decision form and its POST need
	// mrp.quality.approve; which record types a signer may sign is still
	// decided per policy (approver_roles) inside ComplianceService.Sign. Both
	// POSTs share one limit per user after the RBAC check, because every
	// attempt verifies a password or TOTP code.
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAny("mrp.quality.approve"))
		r.Get("/decisions/form", h.decisionSubmissionForm)
		limited := r.With(decisionRateLimiter(decisionRateLimit))
		limited.Post("/decisions", h.submitDecision)
		limited.Post("/compliance/signatures", h.signControlledRecord)
		r.With(decisionRateLimiter(voteRateLimit)).Post("/decisions/{id}/vote", h.vote)
	})
}

// orPage answers a program with JSON and a browser with a page.
func (h *Handler) orPage(program, page http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.Header.Get("Accept"), "application/json") || h.templates == nil {
			program(w, r)
			return
		}
		page(w, r)
	}
}

// body reads what the pages and other programs send. The lists are the materials of a recipe or an issue and the steps of a
// routing.
var body = shared.FormBody{
	Names: []string{"product_id", "warehouse_id", "wip_warehouse_id", "work_center_id", "bom_id", "operation_id", "lot_id", "serial_id", "produced_lot_id", "produced_serial_id", "supplier_id", "work_order_id", "routing_operation_id", "inspection_id", "delivery_id", "plan_id", "ncr_id", "owner_id",
		"product", "number", "code", "name", "version", "effective_from", "change_reason", "scrap_pct", "capacity_hours_per_day", "weekday", "start", "end", "capacity_hours", "date", "type", "note", "active", "change", "remove", "order_type", "lead_days", "safety_stock", "lot_sizing", "lot_quantity", "inactive",
		"as_of_date", "as_of", "run_minutes", "setup_minutes", "good_quantity", "scrap_quantity", "complete", "action", "comment", "quantity", "cost", "service_order", "inspect", "accepted", "back", "refused", "hourly_rate", "lot_number", "expiry_date", "idempotency_key", "close", "leftover", "planned_qty", "planned_start", "planned_due",
		"record_type", "requires_signature", "retention_days", "approver_role", "description", "reason", "result", "status", "defect_code", "disposition", "due_date", "required",
		"line_product_id", "line_product", "line_quantity", "line_scrap_pct", "line_lot_id", "line_lot", "line_operation_id",
		"step_work_center_id", "step_sequence", "step_code", "step_name", "step_setup_minutes", "step_run_minutes", "step_yield_pct", "step_per_piece"},
	Amounts: []string{"scrap_pct", "capacity_hours_per_day", "capacity_hours", "safety_stock", "lot_quantity", "run_minutes", "setup_minutes", "good_quantity", "scrap_quantity", "quantity", "cost", "accepted", "back", "refused", "hourly_rate", "planned_qty", "line_quantity", "line_scrap_pct", "step_setup_minutes", "step_run_minutes", "step_yield_pct"},
	Lists:   map[string]string{"lines": "line_", "operations": "step_"},
}

// request is what somebody asks for in their company.
type request struct {
	*http.Request
	user, company, id int64
	next              string // the page to go to, where it is another one
}

// act does what somebody asks for. A form goes back to its page with a message; a program gets the result, or a status
// that says what was wrong.
func (h *Handler) act(status int, action, done string, do func(context.Context, *request) (int64, any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		user, company, ok := ids(r)
		if !ok {
			shared.WriteHTTPError(w, http.StatusUnauthorized, "")
			return
		}
		ctx := r.Context()
		q := &request{Request: r, user: user, company: company, id: shared.FormID(chi.URLParam(r, "id"))}
		if chi.URLParam(r, "id") != "" && q.id <= 0 {
			shared.WriteHTTPError(w, http.StatusBadRequest, "")
			return
		}
		id, result, err := do(ctx, q)
		if q.id != 0 {
			id = q.id
		}
		var pg *pgconn.PgError
		if errors.As(err, &pg) {
			slog.WarnContext(ctx, "mrp", slog.String("path", r.URL.Path), slog.Any("error", err))
			switch {
			case pg.Code == "23505":
				err = refuse("Sudah ada yang bernama demikian, atau berlaku pada hari yang sama / There is one of that name already, or for the same day")
			case strings.HasPrefix(pg.Code, "22"), strings.HasPrefix(pg.Code, "23"):
				err = refuse("Periksa isian Anda / Check the form")
			}
		}
		if err == nil && action != "" {
			fields := map[string]string{}
			for name, values := range r.PostForm {
				if name != shared.CSRFFormField && name != "idempotency_key" {
					fields[name] = strings.Join(values, ", ")
				}
			}
			entity := "mrp_" + strings.Split(action, ".")[1]
			if err := shared.RecordAudit(ctx, h.pool, shared.AuditLog{CompanyID: company, ActorID: user, Action: action, Entity: entity, EntityID: strconv.FormatInt(id, 10), Meta: map[string]any{"fields": fields}}); err != nil {
				slog.ErrorContext(ctx, "audit "+action, slog.Any("error", err))
			}
		}
		if shared.SentAsForm(r) {
			h.answerForm(w, r, q, done, err)
			return
		}
		held, isHeld := inventory.QualityHoldMessage(err)
		switch {
		case isHeld && errors.Is(err, ErrInvalidState): // of the order
			shared.WriteHTTPError(w, http.StatusBadRequest, held)
		case isHeld: // of its goods
			shared.WriteHTTPError(w, http.StatusConflict, held)
		case errors.Is(err, errForbidden):
			shared.WriteHTTPError(w, http.StatusForbidden, "")
		case errors.Is(err, ErrNotFound):
			shared.WriteHTTPError(w, http.StatusNotFound, "not found")
		case errors.Is(err, ErrInvalidState), errors.Is(err, ErrIdempotencyKeyRequired), errors.Is(err, ErrInvalidPlanningInput), errors.Is(err, ErrInvalidSchedule):
			shared.WriteHTTPError(w, http.StatusBadRequest, shared.UserMessage(err))
		case err != nil:
			slog.WarnContext(ctx, "mrp", slog.String("path", r.URL.Path), slog.Any("error", err))
			shared.WriteErrorStatus(w, http.StatusBadRequest, err)
		case status == http.StatusNoContent || result == nil:
			w.WriteHeader(status)
		default:
			out(w, status, result)
		}
	}
}

func (h *Handler) answerForm(w http.ResponseWriter, r *http.Request, q *request, done string, err error) {
	if errors.Is(err, errForbidden) {
		shared.WriteHTTPError(w, http.StatusForbidden, "")
		return
	}
	flash := shared.FlashMessage{Kind: "success", Message: done}
	if err != nil {
		flash = shared.FlashMessage{Kind: "error", Message: shared.UserMessage(err)}
		if errors.Is(err, ErrNotFound) {
			flash.Message = "Tidak ditemukan di perusahaan ini / Not found in this company"
		}
		if hold, held := inventory.QualityHoldMessage(err); held {
			flash.Message = hold
		}
		slog.WarnContext(r.Context(), "mrp", slog.String("path", r.URL.Path), slog.Any("error", err))
	}
	shared.SessionFromContext(r.Context()).AddFlash(flash)
	next := q.next
	if next == "" || err != nil {
		next = "/mrp/dispatch"
		if from, parsed := url.Parse(r.Referer()); parsed == nil && strings.HasPrefix(from.Path, "/mrp/") {
			next = from.Path
			if from.RawQuery != "" {
				next += "?" + from.RawQuery
			}
		}
	}
	http.Redirect(w, r, next, http.StatusSeeOther)
}

// errForbidden is for what a permission of the route does not cover.
var errForbidden = errors.New("mrp: forbidden")

func (h *Handler) csrfToken(r *http.Request) string {
	if h.csrf != nil {
		token, _ := h.csrf.EnsureToken(r.Context(), shared.SessionFromContext(r.Context()))
		return token
	}
	return shared.CSRFTokenFromContext(r.Context())
}

func ids(r *http.Request) (int64, int64, bool) {
	s := shared.SessionFromContext(r.Context())
	if s == nil {
		return 0, 0, false
	}
	u, e := strconv.ParseInt(s.User(), 10, 64)
	if e != nil || u < 1 {
		return 0, 0, false
	}
	c, e := strconv.ParseInt(s.Get("company_id"), 10, 64)
	return u, c, e == nil && c > 0
}

func out(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
