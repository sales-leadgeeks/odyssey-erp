package mrp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/odyssey-erp/odyssey-erp/internal/inventory"
	"github.com/odyssey-erp/odyssey-erp/internal/outbox"
	"github.com/odyssey-erp/odyssey-erp/internal/qms"
	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/signin"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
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
	templates  *view.Engine
	csrf       *shared.CSRFManager
	qms        QMSService
	outbox     *outbox.Repository
	holds      inventory.HoldChecker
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
	return &Handler{service: s, rbac: m, pool: p, planner: NewPlanningRunService(p), scheduler: NewSchedulingService(p), exceptions: NewExceptionService(p), analytics: NewManufacturingAnalytics(p), compliance: NewComplianceService(p, nil, false)}
}

// SetSignIn connects the check of the password or code with which users sign, and says
// whether they need the role to sign in the company of the record.
func (h *Handler) SetSignIn(checker *signin.Checker, rolesInCompany bool) {
	h.compliance = NewComplianceService(h.pool, checker, rolesInCompany)
}

func (h *Handler) SetInventoryService(stock *inventory.Service) {
	h.stock = stock
	h.executor = NewProductionExecutor(h.pool, stock)
	h.executor.SetHoldChecker(h.holds)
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
func (h *Handler) MountRoutes(r chi.Router) {
	workOrder := shared.OwnRecord(h.pool, nil, "id", `SELECT 1 FROM mrp_work_orders WHERE id=$1 AND company_id=$2`)
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAny("mrp.manage"))
		r.Get("/boms", h.bomRevisionPage)
		r.Post("/boms", h.createBOM)
		r.Get("/wip-locations", h.listWIPLocations)
		r.Get("/wip-locations/manage", h.wipLocationsPage)
		r.Post("/wip-locations", h.createWIPLocation)
		r.Post("/wip-locations/{id}/deactivate", h.deactivateWIPLocation)
		r.Get("/boms/revisions", h.listBOMRevisions)
		r.Post("/boms/{id}/revisions", h.createBOMRevision)
		r.Post("/boms/{id}/approve", h.approveBOM)
		r.Post("/work-centers", h.createWorkCenter)
		r.Post("/work-centers/{id}/shifts", h.createWorkCenterShift)
		r.Post("/work-centers/{id}/calendar-exceptions", h.createCalendarException)
		r.Post("/routings", h.createRouting)
		r.Post("/planning-policies", h.createPlanningPolicy)
		r.Post("/planning-runs", h.runPlanning)
		r.Post("/scheduling/run", h.runScheduling)
		r.Post("/operations/{id}/reschedule", h.rescheduleOperation)
		r.Post("/operations/{id}/split", h.splitOperation)
		r.Get("/scheduling", h.schedulingPage)
		r.Get("/exceptions", h.exceptionWorkbench)
		r.Post("/exceptions/{id}/actions", h.exceptionAction)
		r.Post("/inspections", h.createInspection)
		r.Post("/inspection-plans", h.createInspectionPlan)
		r.Post("/quality-holds", h.createQualityHold)
		// Releasing goods is the decision of quality, here as under /qms.
		r.With(h.rbac.RequireAny(shared.PermQMSHoldManage)).Post("/quality-holds/{id}/release", h.releaseQualityHold)
		r.Get("/genealogy", h.genealogy)
		r.Post("/nonconformances", h.createNCR)
		r.Post("/capas", h.createCAPA)
		r.Post("/subcontract-operations", h.createSubcontractOperation)
		r.Post("/subcontract-operations/{id}/receive", h.receiveSubcontractOperation)
		r.Get("/quality", h.qualityPage)
		r.Get("/analytics", h.analyticsDashboard)
		r.Get("/analytics/export.csv", h.analyticsExport)
		r.Get("/compliance/audit-export.csv", h.complianceAuditExport)
		r.Post("/planning-recommendations/{id}/firm", h.firmPlanningRecommendation)
		r.Post("/work-orders", h.createWorkOrder)
		r.Post("/work-orders/{id}/release", h.release)
		r.Post("/work-orders/{id}/start", h.start)
		r.Post("/work-orders/{id}/complete", h.complete)
		r.With(workOrder).Get("/work-orders/{id}/operations", h.listWorkOrderOperations)
		r.With(workOrder).Get("/work-orders/{id}/wip", h.workOrderWIP)
		r.With(workOrder).Get("/work-orders/{id}/dispatch", h.dispatchPage)
		r.Get("/dispatch", h.dispatch)
		r.Post("/work-orders/{id}/operations/{operationID}/report", h.reportOperation)
		r.Post("/work-orders/{id}/materials/issue", h.issueMaterial)
		r.Post("/work-orders/{id}/materials/return", h.returnMaterial)
	})
	// Governance read pages: any MRP user may read the audit log and gates.
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAny("mrp.view", "mrp.manage"))
		r.Get("/decisions/audit", h.auditLogViewer)
		r.Get("/gates/{gateType}/status", h.gateStatusDisplay)
	})
	// Governance signing: the decision form and its POST need
	// mrp.quality.approve; which record types a signer may sign is still
	// decided per policy (approver_roles) inside ComplianceService.Sign. Both
	// POSTs share one limit per user after the RBAC check, because every
	// attempt verifies a password or TOTP code.
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAny("mrp.quality.approve"))
		r.Get("/decisions/form", h.decisionSubmissionForm)
		limited := r.With(decisionRateLimiter())
		limited.Post("/decisions", h.submitDecision)
		limited.Post("/compliance/signatures", h.signControlledRecord)
	})
}
func (h *Handler) listWorkOrderOperations(w http.ResponseWriter, r *http.Request) {
	_, c, ok := ids(r)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil || id <= 0 {
		http.Error(w, "invalid work order id", http.StatusBadRequest)
		return
	}
	rows, err := h.pool.Query(r.Context(), `SELECT id,company_id,work_order_id,COALESCE(routing_operation_id,0),work_center_id,sequence,code,name,status,planned_setup_minutes::float8,planned_run_minutes::float8,actual_setup_minutes::float8,actual_run_minutes::float8,good_quantity::float8,scrap_quantity::float8,operator_id FROM mrp_work_order_operations WHERE company_id=$1 AND work_order_id=$2 ORDER BY sequence`, c, id)
	if err != nil {
		shared.WriteErrorStatus(w, 400, err)
		return
	}
	defer rows.Close()
	items := []WorkOrderOperation{}
	for rows.Next() {
		var item WorkOrderOperation
		if err := rows.Scan(&item.ID, &item.CompanyID, &item.WorkOrderID, &item.RoutingOperationID, &item.WorkCenterID, &item.Sequence, &item.Code, &item.Name, &item.Status, &item.PlannedSetupMinutes, &item.PlannedRunMinutes, &item.ActualSetupMinutes, &item.ActualRunMinutes, &item.GoodQuantity, &item.ScrapQuantity, &item.OperatorID); err != nil {
			shared.WriteErrorStatus(w, 500, err)
			return
		}
		items = append(items, item)
	}
	out(w, 200, items)
}
func (h *Handler) workOrderWIP(w http.ResponseWriter, r *http.Request) {
	_, c, ok := ids(r)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil || id <= 0 {
		http.Error(w, "invalid work order id", http.StatusBadRequest)
		return
	}
	rows, err := h.pool.Query(r.Context(), `SELECT product_id,COALESCE(SUM(CASE WHEN movement_type='ISSUE' THEN quantity ELSE -quantity END),0)::float8 FROM mrp_material_movements WHERE company_id=$1 AND work_order_id=$2 GROUP BY product_id ORDER BY product_id`, c, id)
	if err != nil {
		shared.WriteErrorStatus(w, 400, err)
		return
	}
	defer rows.Close()
	type balance struct {
		ProductID int64   `json:"product_id"`
		Quantity  float64 `json:"quantity"`
	}
	items := []balance{}
	for rows.Next() {
		var item balance
		if err := rows.Scan(&item.ProductID, &item.Quantity); err != nil {
			shared.WriteErrorStatus(w, 500, err)
			return
		}
		items = append(items, item)
	}
	out(w, 200, items)
}
func (h *Handler) dispatch(w http.ResponseWriter, r *http.Request) {
	if !strings.Contains(r.Header.Get("Accept"), "application/json") && h.templates != nil {
		h.schedulingPage(w, r)
		return
	}
	_, c, ok := ids(r)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	workCenterID, _ := strconv.ParseInt(r.URL.Query().Get("work_center_id"), 10, 64)
	status := strings.TrimSpace(r.URL.Query().Get("status"))
	rows, err := h.pool.Query(r.Context(), `SELECT id,company_id,work_order_id,COALESCE(routing_operation_id,0),work_center_id,sequence,code,name,status,planned_setup_minutes::float8,planned_run_minutes::float8,actual_setup_minutes::float8,actual_run_minutes::float8,good_quantity::float8,scrap_quantity::float8,operator_id FROM mrp_work_order_operations WHERE company_id=$1 AND ($2=0 OR work_center_id=$2) AND ($3='' OR status=$3) ORDER BY work_center_id,sequence,id`, c, workCenterID, status)
	if err != nil {
		shared.WriteErrorStatus(w, 400, err)
		return
	}
	defer rows.Close()
	items := []WorkOrderOperation{}
	for rows.Next() {
		var item WorkOrderOperation
		if err := rows.Scan(&item.ID, &item.CompanyID, &item.WorkOrderID, &item.RoutingOperationID, &item.WorkCenterID, &item.Sequence, &item.Code, &item.Name, &item.Status, &item.PlannedSetupMinutes, &item.PlannedRunMinutes, &item.ActualSetupMinutes, &item.ActualRunMinutes, &item.GoodQuantity, &item.ScrapQuantity, &item.OperatorID); err != nil {
			shared.WriteErrorStatus(w, 500, err)
			return
		}
		items = append(items, item)
	}
	out(w, 200, items)
}
func (h *Handler) bomRevisionPage(w http.ResponseWriter, r *http.Request) {
	if h.templates == nil {
		http.Error(w, "BOM revision UI is unavailable", http.StatusServiceUnavailable)
		return
	}
	_, companyID, ok := ids(r)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	productID, err := strconv.ParseInt(r.URL.Query().Get("product_id"), 10, 64)
	if err != nil || productID <= 0 {
		// /mrp/boms is a browser page as well as the entry point for the
		// revision workflow. Pick the first company product when the page is
		// opened without a query so a bare route remains a useful page.
		if h.pool != nil {
			_ = h.pool.QueryRow(r.Context(), `SELECT id FROM products WHERE company_id=$1 ORDER BY id LIMIT 1`, companyID).Scan(&productID)
		}
	}
	var revisions []BOM
	if productID > 0 {
		revisions, err = h.service.ListBOMRevisions(r.Context(), companyID, productID)
		if err != nil {
			shared.WriteErrorStatus(w, http.StatusBadRequest, err)
			return
		}
	}
	token := h.csrfToken(r)
	if err := h.templates.Render(w, "pages/mrp/bom_revisions.html", view.TemplateData{Title: "BOM Revisions", CurrentPath: r.URL.Path, CSRFToken: token, Data: map[string]any{"ProductID": productID, "Revisions": revisions}}); err != nil {
		http.Error(w, "render BOM revisions", http.StatusInternalServerError)
	}
}
func (h *Handler) wipLocationsPage(w http.ResponseWriter, r *http.Request) {
	if h.templates == nil {
		http.Error(w, "WIP UI unavailable", http.StatusServiceUnavailable)
		return
	}
	_, c, ok := ids(r)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	items, err := h.service.ListWIPLocations(r.Context(), c)
	if err != nil {
		shared.WriteErrorStatus(w, 400, err)
		return
	}
	if err = h.templates.Render(w, "pages/mrp/wip_locations.html", view.TemplateData{Title: "WIP locations", CurrentPath: r.URL.Path, CSRFToken: h.csrfToken(r), Data: map[string]any{"Locations": items}}); err != nil {
		http.Error(w, "render WIP locations", http.StatusInternalServerError)
	}
}
func (h *Handler) dispatchPage(w http.ResponseWriter, r *http.Request) {
	if h.templates == nil {
		http.Error(w, "dispatch UI unavailable", http.StatusServiceUnavailable)
		return
	}
	_, _, ok := ids(r)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil || id <= 0 {
		http.Error(w, "invalid work order id", http.StatusBadRequest)
		return
	}
	if err = h.templates.Render(w, "pages/mrp/work_order_dispatch.html", view.TemplateData{Title: "Work order dispatch", CurrentPath: r.URL.Path, CSRFToken: h.csrfToken(r), Data: map[string]any{"WorkOrderID": id}}); err != nil {
		http.Error(w, "render dispatch", http.StatusInternalServerError)
	}
}
func (h *Handler) createPlanningPolicy(w http.ResponseWriter, r *http.Request) {
	u, c, ok := ids(r)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if h.planner == nil {
		http.Error(w, "mrp planning service is unavailable", http.StatusServiceUnavailable)
		return
	}
	var in PlanningPolicyInput
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		http.Error(w, "invalid JSON", http.StatusBadRequest)
		return
	}
	outv, err := h.planner.CreatePolicy(r.Context(), c, u, in)
	if errors.Is(err, ErrNotFound) {
		http.Error(w, "product or warehouse not found for company", http.StatusNotFound)
		return
	}
	if err != nil {
		shared.WriteErrorStatus(w, http.StatusBadRequest, err)
		return
	}
	out(w, http.StatusCreated, outv)
}
func (h *Handler) runPlanning(w http.ResponseWriter, r *http.Request) {
	u, c, ok := ids(r)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if h.planner == nil {
		http.Error(w, "mrp planning service is unavailable", http.StatusServiceUnavailable)
		return
	}
	var in struct {
		AsOfDate time.Time `json:"as_of_date"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		http.Error(w, "invalid JSON", http.StatusBadRequest)
		return
	}
	if in.AsOfDate.IsZero() {
		in.AsOfDate = time.Now()
	}
	outv, err := h.planner.Run(r.Context(), c, u, in.AsOfDate)
	if err != nil {
		shared.WriteErrorStatus(w, http.StatusBadRequest, err)
		return
	}
	out(w, http.StatusCreated, outv)
}
func (h *Handler) runScheduling(w http.ResponseWriter, r *http.Request) {
	u, c, ok := ids(r)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if h.scheduler == nil {
		http.Error(w, "scheduling unavailable", http.StatusServiceUnavailable)
		return
	}
	var in struct {
		AsOf time.Time `json:"as_of"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		http.Error(w, "invalid JSON", http.StatusBadRequest)
		return
	}
	issues, err := h.scheduler.Run(r.Context(), c, u, in.AsOf)
	if err != nil {
		shared.WriteErrorStatus(w, 400, err)
		return
	}
	out(w, 200, issues)
}
func (h *Handler) rescheduleOperation(w http.ResponseWriter, r *http.Request) {
	u, c, ok := ids(r)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil || id <= 0 {
		http.Error(w, "invalid operation id", http.StatusBadRequest)
		return
	}
	var in struct {
		Start time.Time `json:"start"`
		End   time.Time `json:"end"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		http.Error(w, "invalid JSON", http.StatusBadRequest)
		return
	}
	if err = h.scheduler.Reschedule(r.Context(), c, u, id, in.Start, in.End); err != nil {
		shared.WriteErrorStatus(w, 400, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
func (h *Handler) splitOperation(w http.ResponseWriter, r *http.Request) {
	_, c, ok := ids(r)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil || id <= 0 {
		http.Error(w, "invalid operation id", http.StatusBadRequest)
		return
	}
	var in struct {
		RunMinutes float64 `json:"run_minutes"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.RunMinutes <= 0 {
		http.Error(w, "invalid split duration", http.StatusBadRequest)
		return
	}
	tx, err := h.pool.Begin(r.Context())
	if err != nil {
		shared.WriteErrorStatus(w, 500, err)
		return
	}
	defer func() { _ = tx.Rollback(r.Context()) }()
	var workOrderID int64
	var sequence int
	var run float64
	err = tx.QueryRow(r.Context(), `SELECT work_order_id,sequence,planned_run_minutes::float8 FROM mrp_work_order_operations WHERE id=$1 AND company_id=$2 FOR UPDATE`, id, c).Scan(&workOrderID, &sequence, &run)
	if err != nil || in.RunMinutes >= run {
		http.Error(w, "operation cannot be split", http.StatusBadRequest)
		return
	}
	// (work_order_id, sequence) is unique and checked row by row, so make room
	// by moving the later operations far away first and then into place.
	for _, move := range []string{
		`UPDATE mrp_work_order_operations SET sequence=sequence+1000001 WHERE work_order_id=$1 AND sequence>$2`,
		`UPDATE mrp_work_order_operations SET sequence=sequence-1000000 WHERE work_order_id=$1 AND sequence>$2+1000000`,
	} {
		if _, err = tx.Exec(r.Context(), move, workOrderID, sequence); err != nil {
			shared.WriteErrorStatus(w, 500, err)
			return
		}
	}
	var newID int64
	err = tx.QueryRow(r.Context(), `INSERT INTO mrp_work_order_operations(company_id,work_order_id,routing_operation_id,work_center_id,sequence,code,name,status,planned_setup_minutes,planned_run_minutes) SELECT company_id,work_order_id,routing_operation_id,work_center_id,sequence+1,code||'-SPLIT',name||' (split)','PENDING',0,$3 FROM mrp_work_order_operations WHERE id=$1 AND company_id=$2 RETURNING id`, id, c, in.RunMinutes).Scan(&newID)
	if err != nil {
		shared.WriteErrorStatus(w, 500, err)
		return
	}
	if _, err = tx.Exec(r.Context(), `UPDATE mrp_work_order_operations SET planned_run_minutes=planned_run_minutes-$2 WHERE id=$1`, id, in.RunMinutes); err != nil {
		shared.WriteErrorStatus(w, 500, err)
		return
	}
	if err = tx.Commit(r.Context()); err != nil {
		shared.WriteErrorStatus(w, 500, err)
		return
	}
	out(w, 201, map[string]int64{"operation_id": newID})
}
func (h *Handler) firmPlanningRecommendation(w http.ResponseWriter, r *http.Request) {
	u, c, ok := ids(r)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if h.planner == nil {
		http.Error(w, "mrp planning service is unavailable", http.StatusServiceUnavailable)
		return
	}
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil || id <= 0 {
		http.Error(w, "invalid planning recommendation id", http.StatusBadRequest)
		return
	}
	outv, err := h.planner.FirmRecommendation(r.Context(), c, u, id)
	if errors.Is(err, ErrNotFound) {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	if err != nil {
		shared.WriteErrorStatus(w, http.StatusBadRequest, err)
		return
	}
	out(w, http.StatusCreated, outv)
}
func (h *Handler) createWorkCenter(w http.ResponseWriter, r *http.Request) {
	u, c, ok := ids(r)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	var in WorkCenter
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		http.Error(w, "invalid JSON", http.StatusBadRequest)
		return
	}
	in.CompanyID, in.CreatedBy = c, u
	outv, err := h.service.CreateWorkCenter(r.Context(), in)
	if err != nil {
		shared.WriteErrorStatus(w, http.StatusBadRequest, err)
		return
	}
	out(w, http.StatusCreated, outv)
}
func (h *Handler) createWorkCenterShift(w http.ResponseWriter, r *http.Request) {
	_, c, ok := ids(r)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil || id <= 0 {
		http.Error(w, "invalid work center id", http.StatusBadRequest)
		return
	}
	var in struct {
		Weekday       int `json:"weekday"`
		Start, End    string
		CapacityHours float64 `json:"capacity_hours"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.Weekday < 0 || in.Weekday > 6 || in.CapacityHours <= 0 {
		http.Error(w, "invalid shift", http.StatusBadRequest)
		return
	}
	_, err = h.pool.Exec(r.Context(), `INSERT INTO mrp_work_center_shifts(company_id,work_center_id,weekday,start_time,end_time,capacity_hours) SELECT $1,id,$3,$4::time,$5::time,$6 FROM mrp_work_centers WHERE id=$2 AND company_id=$1`, c, id, in.Weekday, in.Start, in.End, in.CapacityHours)
	if err != nil {
		shared.WriteErrorStatus(w, 400, err)
		return
	}
	w.WriteHeader(http.StatusCreated)
}
func (h *Handler) createCalendarException(w http.ResponseWriter, r *http.Request) {
	_, c, ok := ids(r)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil || id <= 0 {
		http.Error(w, "invalid work center id", http.StatusBadRequest)
		return
	}
	var in struct {
		Date          time.Time `json:"date"`
		Type          string    `json:"type"`
		CapacityHours float64   `json:"capacity_hours"`
		Note          string    `json:"note"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.Date.IsZero() {
		http.Error(w, "invalid calendar exception", http.StatusBadRequest)
		return
	}
	_, err = h.pool.Exec(r.Context(), `INSERT INTO mrp_work_center_calendar_exceptions(company_id,work_center_id,exception_date,exception_type,capacity_hours,note) SELECT $1,id,$3,$4,$5,$6 FROM mrp_work_centers WHERE id=$2 AND company_id=$1 ON CONFLICT(work_center_id,exception_date) DO UPDATE SET exception_type=EXCLUDED.exception_type,capacity_hours=EXCLUDED.capacity_hours,note=EXCLUDED.note`, c, id, in.Date, in.Type, in.CapacityHours, in.Note)
	if err != nil {
		shared.WriteErrorStatus(w, 400, err)
		return
	}
	w.WriteHeader(http.StatusCreated)
}
func (h *Handler) schedulingPage(w http.ResponseWriter, r *http.Request) {
	if h.templates == nil {
		http.Error(w, "scheduling UI unavailable", http.StatusServiceUnavailable)
		return
	}
	if _, _, ok := ids(r); !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if err := h.templates.Render(w, "pages/mrp/scheduling_board.html", view.TemplateData{Title: "Scheduling board", CurrentPath: r.URL.Path, CSRFToken: h.csrfToken(r)}); err != nil {
		http.Error(w, "render scheduling board", http.StatusInternalServerError)
	}
}
func (h *Handler) exceptionWorkbench(w http.ResponseWriter, r *http.Request) {
	_, c, ok := ids(r)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	items, err := h.exceptions.List(r.Context(), c, strings.TrimSpace(r.URL.Query().Get("status")), strings.TrimSpace(r.URL.Query().Get("severity")))
	if err != nil {
		shared.WriteErrorStatus(w, 400, err)
		return
	}
	if strings.Contains(r.Header.Get("Accept"), "application/json") {
		out(w, 200, items)
		return
	}
	if h.templates == nil {
		http.Error(w, "exception UI unavailable", http.StatusServiceUnavailable)
		return
	}
	if err = h.templates.Render(w, "pages/mrp/exceptions.html", view.TemplateData{Title: "MRP exceptions", CurrentPath: r.URL.Path, CSRFToken: h.csrfToken(r), Data: map[string]any{"Exceptions": items}}); err != nil {
		http.Error(w, "render exceptions", http.StatusInternalServerError)
	}
}
func (h *Handler) exceptionAction(w http.ResponseWriter, r *http.Request) {
	u, c, ok := ids(r)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil || id <= 0 {
		http.Error(w, "invalid exception id", http.StatusBadRequest)
		return
	}
	var in struct {
		Action, Comment string
		OwnerID         *int64 `json:"owner_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		http.Error(w, "invalid JSON", http.StatusBadRequest)
		return
	}
	if err = h.exceptions.Act(r.Context(), c, u, id, strings.TrimSpace(in.Action), strings.TrimSpace(in.Comment), in.OwnerID); err != nil {
		shared.WriteErrorStatus(w, 400, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
func (h *Handler) createInspection(w http.ResponseWriter, r *http.Request) {
	u, c, ok := ids(r)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	var in struct {
		PlanID      int64           `json:"plan_id"`
		WorkOrderID int64           `json:"work_order_id"`
		OperationID int64           `json:"operation_id"`
		Result      json.RawMessage `json:"result"`
		Status      string          `json:"status"`
		DefectCode  string          `json:"defect_code"`
		Disposition string          `json:"disposition"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.WorkOrderID <= 0 {
		http.Error(w, "invalid inspection", http.StatusBadRequest)
		return
	}

	tx, err := h.pool.Begin(r.Context())
	if err != nil {
		shared.WriteErrorStatus(w, 500, err)
		return
	}
	defer func() { _ = tx.Rollback(r.Context()) }()

	req := qms.CreateInspectionRequest{
		CompanyID:       c,
		Name:            fmt.Sprintf("MRP Inspection - WO %d", in.WorkOrderID),
		Description:     "Migrated from MRP",
		ReferenceModule: qms.HoldModuleWorkOrder,
		ReferenceID:     &in.WorkOrderID,
		ActorID:         u,
	}

	_, err = h.outbox.InsertEventTx(r.Context(), tx, outbox.PublishRequest{
		CompanyID:     c,
		CorrelationID: uuid.New(),
		EventType:     "mrp.inspection.requested",
		AggregateType: "WorkOrder",
		AggregateID:   in.WorkOrderID,
		Payload:       req,
	})
	if err != nil {
		shared.WriteErrorStatus(w, 500, err)
		return
	}

	if err := tx.Commit(r.Context()); err != nil {
		shared.WriteErrorStatus(w, 500, err)
		return
	}

	out(w, 202, map[string]string{"message": "inspection requested"})
}
func (h *Handler) createInspectionPlan(w http.ResponseWriter, r *http.Request) {
	u, c, ok := ids(r)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	var in struct {
		ProductID, RoutingOperationID int64
		Name                          string
		Required                      bool
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.ProductID <= 0 || strings.TrimSpace(in.Name) == "" {
		http.Error(w, "invalid inspection plan", http.StatusBadRequest)
		return
	}

	tx, err := h.pool.Begin(r.Context())
	if err != nil {
		shared.WriteErrorStatus(w, 500, err)
		return
	}
	defer func() { _ = tx.Rollback(r.Context()) }()

	req := qms.CreateInspectionPlanRequest{
		CompanyID:       c,
		Name:            in.Name,
		Description:     "Migrated from MRP",
		ReferenceModule: qms.HoldModuleProduct,
		ReferenceID:     in.ProductID,
		ActorID:         u,
	}

	_, err = h.outbox.InsertEventTx(r.Context(), tx, outbox.PublishRequest{
		CompanyID:     c,
		CorrelationID: uuid.New(),
		EventType:     "mrp.inspection_plan.requested",
		AggregateType: "Product",
		AggregateID:   in.ProductID,
		Payload:       req,
	})
	if err != nil {
		shared.WriteErrorStatus(w, 500, err)
		return
	}

	if err := tx.Commit(r.Context()); err != nil {
		shared.WriteErrorStatus(w, 500, err)
		return
	}

	out(w, 202, map[string]string{"message": "inspection plan requested"})
}
func (h *Handler) createNCR(w http.ResponseWriter, r *http.Request) {
	u, c, ok := ids(r)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	var in struct {
		InspectionID        int64 `json:"inspection_id"`
		Number, Description string
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil || strings.TrimSpace(in.Number) == "" || strings.TrimSpace(in.Description) == "" {
		http.Error(w, "invalid non-conformance", http.StatusBadRequest)
		return
	}

	tx, err := h.pool.Begin(r.Context())
	if err != nil {
		shared.WriteErrorStatus(w, 500, err)
		return
	}
	defer func() { _ = tx.Rollback(r.Context()) }()

	var srcID *int64
	if in.InspectionID > 0 {
		srcID = &in.InspectionID
	}

	req := qms.CreateNCRRequest{
		CompanyID:   c,
		Title:       in.Number,
		Description: in.Description,
		SourceType:  "INSPECTION",
		SourceID:    srcID,
		DetectedBy:  u,
		ActorID:     u,
	}

	_, err = h.outbox.InsertEventTx(r.Context(), tx, outbox.PublishRequest{
		CompanyID:     c,
		CorrelationID: uuid.New(),
		EventType:     "mrp.ncr.requested",
		AggregateType: "WorkOrder",
		AggregateID:   in.InspectionID,
		Payload:       req,
	})
	if err != nil {
		shared.WriteErrorStatus(w, 500, err)
		return
	}

	if err := tx.Commit(r.Context()); err != nil {
		shared.WriteErrorStatus(w, 500, err)
		return
	}

	out(w, 202, map[string]string{"message": "ncr requested"})
}
func (h *Handler) createCAPA(w http.ResponseWriter, r *http.Request) {
	u, c, ok := ids(r)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	var in struct {
		NCRID   int64 `json:"ncr_id"`
		Action  string
		DueDate *time.Time `json:"due_date"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.NCRID <= 0 || strings.TrimSpace(in.Action) == "" {
		http.Error(w, "invalid CAPA", http.StatusBadRequest)
		return
	}

	tx, err := h.pool.Begin(r.Context())
	if err != nil {
		shared.WriteErrorStatus(w, 500, err)
		return
	}
	defer func() { _ = tx.Rollback(r.Context()) }()

	req := qms.CreateCAPARequest{
		CompanyID:   c,
		Title:       fmt.Sprintf("CAPA for NCR %d", in.NCRID),
		Description: in.Action,
		SourceType:  "NCR",
		SourceID:    &in.NCRID,
		TargetDate:  in.DueDate,
		ActorID:     u,
		OwnerID:     u,
	}

	_, err = h.outbox.InsertEventTx(r.Context(), tx, outbox.PublishRequest{
		CompanyID:     c,
		CorrelationID: uuid.New(),
		EventType:     "mrp.capa.requested",
		AggregateType: "WorkOrder",
		AggregateID:   in.NCRID,
		Payload:       req,
	})
	if err != nil {
		shared.WriteErrorStatus(w, 500, err)
		return
	}

	if err := tx.Commit(r.Context()); err != nil {
		shared.WriteErrorStatus(w, 500, err)
		return
	}

	out(w, 202, map[string]string{"message": "capa requested"})
}
func (h *Handler) createSubcontractOperation(w http.ResponseWriter, r *http.Request) {
	_, c, ok := ids(r)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	var in struct {
		OperationID, SupplierID int64
		Quantity, Cost          float64
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.OperationID <= 0 || in.SupplierID <= 0 || in.Quantity <= 0 {
		http.Error(w, "invalid subcontract operation", http.StatusBadRequest)
		return
	}
	var id int64
	err := h.pool.QueryRow(r.Context(), `INSERT INTO mrp_subcontract_operations(company_id,operation_id,supplier_id,sent_quantity,sent_cost) SELECT $1,op.id,$3,$4,$5 FROM mrp_work_order_operations op WHERE op.id=$2 AND op.company_id=$1 RETURNING id`, c, in.OperationID, in.SupplierID, in.Quantity, in.Cost).Scan(&id)
	if err != nil {
		shared.WriteErrorStatus(w, 400, err)
		return
	}
	out(w, 201, map[string]int64{"id": id})
}
func (h *Handler) receiveSubcontractOperation(w http.ResponseWriter, r *http.Request) {
	_, c, ok := ids(r)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil || id <= 0 {
		http.Error(w, "invalid subcontract id", http.StatusBadRequest)
		return
	}
	var in struct {
		Quantity     float64 `json:"quantity"`
		InspectionID int64   `json:"inspection_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.Quantity <= 0 {
		http.Error(w, "invalid received quantity", http.StatusBadRequest)
		return
	}
	res, err := h.pool.Exec(r.Context(), `UPDATE mrp_subcontract_operations SET received_quantity=received_quantity+$1,received_at=NOW(),inspection_id=NULLIF($2,0),status='INSPECTING' WHERE id=$3 AND company_id=$4 AND status='SENT' AND ($2=0 OR EXISTS (SELECT 1 FROM mrp_inspections i WHERE i.id=$2 AND i.company_id=$4))`, in.Quantity, in.InspectionID, id, c)
	if err != nil {
		shared.WriteErrorStatus(w, 400, err)
		return
	}
	if res.RowsAffected() == 0 {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
func (h *Handler) qualityPage(w http.ResponseWriter, r *http.Request) {
	if h.templates == nil {
		http.Error(w, "quality UI unavailable", http.StatusServiceUnavailable)
		return
	}
	if _, _, ok := ids(r); !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if err := h.templates.Render(w, "pages/mrp/quality.html", view.TemplateData{Title: "Production quality", CurrentPath: r.URL.Path, CSRFToken: h.csrfToken(r)}); err != nil {
		http.Error(w, "render quality", http.StatusInternalServerError)
	}
}
func (h *Handler) analyticsDashboard(w http.ResponseWriter, r *http.Request) {
	_, c, ok := ids(r)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	wc, _ := strconv.ParseInt(r.URL.Query().Get("work_center_id"), 10, 64)
	product, _ := strconv.ParseInt(r.URL.Query().Get("product_id"), 10, 64)
	metrics, err := h.analytics.Metrics(r.Context(), c, wc, product, time.Time{}, time.Time{})
	if err != nil {
		shared.WriteErrorStatus(w, 400, err)
		return
	}
	if strings.Contains(r.Header.Get("Accept"), "application/json") {
		out(w, 200, metrics)
		return
	}
	if h.templates == nil {
		http.Error(w, "analytics UI unavailable", http.StatusServiceUnavailable)
		return
	}
	if err = h.templates.Render(w, "pages/mrp/analytics.html", view.TemplateData{Title: "Manufacturing analytics", CurrentPath: r.URL.Path, CSRFToken: h.csrfToken(r), Data: metrics}); err != nil {
		http.Error(w, "render analytics", http.StatusInternalServerError)
	}
}

func (h *Handler) csrfToken(r *http.Request) string {
	if h.csrf != nil {
		token, _ := h.csrf.EnsureToken(r.Context(), shared.SessionFromContext(r.Context()))
		return token
	}
	return shared.CSRFTokenFromContext(r.Context())
}
func (h *Handler) analyticsExport(w http.ResponseWriter, r *http.Request) {
	_, c, ok := ids(r)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	metrics, err := h.analytics.Metrics(r.Context(), c, 0, 0, time.Time{}, time.Time{})
	if err != nil {
		shared.WriteErrorStatus(w, 400, err)
		return
	}
	w.Header().Set("Content-Type", "text/csv")
	w.Header().Set("Content-Disposition", "attachment; filename=manufacturing-analytics.csv")
	if _, err := fmt.Fprintf(w, "good_quantity,scrap_quantity,wip_value,on_time_operations,completed_operations\n%.4f,%.4f,%.4f,%d,%d\n", metrics.GoodQuantity, metrics.ScrapQuantity, metrics.WIPValue, metrics.OnTimeOperations, metrics.CompletedOperations); err != nil {
		return
	}
}
func (h *Handler) signControlledRecord(w http.ResponseWriter, r *http.Request) {
	u, c, ok := ids(r)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	var in struct {
		SignatureInput
		Reason string `json:"reason,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		http.Error(w, "invalid JSON", http.StatusBadRequest)
		return
	}
	if in.ReauthToken == "" {
		in.ReauthToken = in.ReauthenticationEvidence
	}
	req := submitDecisionRequest{RecordType: strings.TrimSpace(in.RecordType), RecordID: in.RecordID, Meaning: strings.TrimSpace(in.Meaning), Reason: strings.TrimSpace(in.Reason), RecordVersion: strings.TrimSpace(in.RecordVersion), ReauthToken: in.ReauthToken}
	if _, message := req.validate(); message != "" {
		shared.JSONError(w, http.StatusBadRequest, message)
		return
	}
	if err := h.compliance.Sign(r.Context(), c, u, req.signature(in.ChallengeID)); err != nil {
		shared.WriteErrorStatus(w, 400, err)
		return
	}
	w.WriteHeader(http.StatusCreated)
}
func (h *Handler) complianceAuditExport(w http.ResponseWriter, r *http.Request) {
	_, c, ok := ids(r)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	rows, err := h.pool.Query(r.Context(), `SELECT record_type,record_id,event_type,actor_id,created_at,detail::text FROM mrp_audit_events WHERE company_id=$1 ORDER BY created_at`, c)
	if err != nil {
		shared.WriteErrorStatus(w, 400, err)
		return
	}
	defer rows.Close()
	w.Header().Set("Content-Type", "text/csv")
	w.Header().Set("Content-Disposition", "attachment; filename=mrp-audit.csv")
	_, _ = w.Write([]byte("record_type,record_id,event_type,actor_id,created_at,detail\n"))
	for rows.Next() {
		var recordType, eventType, detail string
		var recordID, actorID int64
		var at time.Time
		if err := rows.Scan(&recordType, &recordID, &eventType, &actorID, &at, &detail); err != nil {
			return
		}
		if _, err := fmt.Fprintf(w, "%q,%d,%q,%d,%q,%q\n", recordType, recordID, eventType, actorID, at.Format(time.RFC3339), detail); err != nil {
			return
		}
	}
}
func (h *Handler) createQualityHold(w http.ResponseWriter, r *http.Request) {
	u, c, ok := ids(r)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	var in struct {
		WorkOrderID, OperationID, InspectionID int64
		Reason                                 string
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.WorkOrderID <= 0 || strings.TrimSpace(in.Reason) == "" {
		http.Error(w, "invalid quality hold", http.StatusBadRequest)
		return
	}

	tx, err := h.pool.Begin(r.Context())
	if err != nil {
		shared.WriteErrorStatus(w, 500, err)
		return
	}
	defer func() { _ = tx.Rollback(r.Context()) }()

	req := qms.CreateQualityHoldRequest{
		CompanyID:       c,
		ReferenceModule: qms.HoldModuleWorkOrder,
		ReferenceID:     in.WorkOrderID,
		Reason:          in.Reason,
		ActorID:         u,
	}

	_, err = h.outbox.InsertEventTx(r.Context(), tx, outbox.PublishRequest{
		CompanyID:     c,
		CorrelationID: uuid.New(),
		EventType:     "mrp.quality_hold.requested",
		AggregateType: "WorkOrder",
		AggregateID:   in.WorkOrderID,
		Payload:       req,
	})
	if err != nil {
		shared.WriteErrorStatus(w, 500, err)
		return
	}

	if err := tx.Commit(r.Context()); err != nil {
		shared.WriteErrorStatus(w, 500, err)
		return
	}

	out(w, 202, map[string]string{"message": "quality hold requested"})
}
func (h *Handler) releaseQualityHold(w http.ResponseWriter, r *http.Request) {
	u, c, ok := ids(r)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil || id <= 0 {
		http.Error(w, "invalid hold id", http.StatusBadRequest)
		return
	}

	tx, err := h.pool.Begin(r.Context())
	if err != nil {
		shared.WriteErrorStatus(w, 500, err)
		return
	}
	defer func() { _ = tx.Rollback(r.Context()) }()
	var workOrder int64
	err = tx.QueryRow(r.Context(), `SELECT reference_id FROM qms_holds WHERE id=$1 AND company_id=$2 AND reference_module=$3 AND status='ACTIVE'`, id, c, qms.HoldModuleWorkOrder).Scan(&workOrder)
	if errors.Is(err, pgx.ErrNoRows) {
		shared.WriteHTTPError(w, http.StatusNotFound, "No active hold of a work order has this number")
		return
	}
	if err != nil {
		shared.WriteErrorStatus(w, 500, err)
		return
	}

	payload := struct {
		HoldID  int64 `json:"hold_id"`
		ActorID int64 `json:"actor_id"`
	}{
		HoldID:  id,
		ActorID: u,
	}

	_, err = h.outbox.InsertEventTx(r.Context(), tx, outbox.PublishRequest{
		CompanyID:     c,
		CorrelationID: uuid.New(),
		EventType:     "mrp.quality_hold.release_requested",
		AggregateType: "WorkOrder",
		AggregateID:   workOrder,
		Payload:       payload,
	})
	if err != nil {
		shared.WriteErrorStatus(w, 500, err)
		return
	}

	if err := tx.Commit(r.Context()); err != nil {
		shared.WriteErrorStatus(w, 500, err)
		return
	}

	w.WriteHeader(202)
}
func (h *Handler) genealogy(w http.ResponseWriter, r *http.Request) {
	_, c, ok := ids(r)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	lotID, _ := strconv.ParseInt(r.URL.Query().Get("lot_id"), 10, 64)
	serialID, _ := strconv.ParseInt(r.URL.Query().Get("serial_id"), 10, 64)
	rows, err := h.pool.Query(r.Context(), `SELECT id,work_order_id,operation_id,component_product_id,consumed_lot_id,consumed_serial_id,produced_lot_id,produced_serial_id,quantity::float8,created_at FROM mrp_genealogy WHERE company_id=$1 AND ($2=0 OR consumed_lot_id=$2 OR produced_lot_id=$2) AND ($3=0 OR consumed_serial_id=$3 OR produced_serial_id=$3) ORDER BY id`, c, lotID, serialID)
	if err != nil {
		shared.WriteErrorStatus(w, 400, err)
		return
	}
	defer rows.Close()
	var items []map[string]any
	for rows.Next() {
		var id, wo int64
		var op, prod, cl, cs, pl, ps *int64
		var qty float64
		var at time.Time
		if err := rows.Scan(&id, &wo, &op, &prod, &cl, &cs, &pl, &ps, &qty, &at); err != nil {
			shared.WriteErrorStatus(w, 500, err)
			return
		}
		items = append(items, map[string]any{"id": id, "work_order_id": wo, "operation_id": op, "component_product_id": prod, "consumed_lot_id": cl, "consumed_serial_id": cs, "produced_lot_id": pl, "produced_serial_id": ps, "quantity": qty, "created_at": at})
	}
	out(w, 200, items)
}
func (h *Handler) createRouting(w http.ResponseWriter, r *http.Request) {
	u, c, ok := ids(r)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	var in Routing
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		http.Error(w, "invalid JSON", http.StatusBadRequest)
		return
	}
	in.CompanyID, in.CreatedBy = c, u
	outv, err := h.service.CreateRouting(r.Context(), in)
	if err != nil {
		shared.WriteErrorStatus(w, http.StatusBadRequest, err)
		return
	}
	out(w, http.StatusCreated, outv)
}

func (h *Handler) createBOM(w http.ResponseWriter, r *http.Request) {
	u, c, ok := ids(r)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	var in BOM
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		http.Error(w, "invalid JSON", http.StatusBadRequest)
		return
	}
	in.CompanyID = c
	in.CreatedBy = u
	outv, err := h.service.CreateBOM(r.Context(), in)
	if err != nil {
		shared.WriteErrorStatus(w, 400, err)
		return
	}
	out(w, 201, outv)
}
func (h *Handler) listWIPLocations(w http.ResponseWriter, r *http.Request) {
	if !strings.Contains(r.Header.Get("Accept"), "application/json") && h.templates != nil {
		h.wipLocationsPage(w, r)
		return
	}
	_, c, ok := ids(r)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	items, err := h.service.ListWIPLocations(r.Context(), c)
	if err != nil {
		shared.WriteErrorStatus(w, 400, err)
		return
	}
	out(w, 200, items)
}
func (h *Handler) createWIPLocation(w http.ResponseWriter, r *http.Request) {
	u, c, ok := ids(r)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	var in WIPLocation
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		http.Error(w, "invalid JSON", http.StatusBadRequest)
		return
	}
	in.CompanyID, in.CreatedBy = c, u
	item, err := h.service.CreateWIPLocation(r.Context(), in)
	if err != nil {
		shared.WriteErrorStatus(w, 400, err)
		return
	}
	out(w, 201, item)
}
func (h *Handler) deactivateWIPLocation(w http.ResponseWriter, r *http.Request) {
	_, c, ok := ids(r)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil || id <= 0 {
		http.Error(w, "invalid WIP location id", http.StatusBadRequest)
		return
	}
	if err = h.service.DeactivateWIPLocation(r.Context(), c, id); err != nil {
		if errors.Is(err, ErrNotFound) {
			http.Error(w, "not found", http.StatusNotFound)
		} else {
			shared.WriteErrorStatus(w, 400, err)
		}
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
func (h *Handler) listBOMRevisions(w http.ResponseWriter, r *http.Request) {
	_, c, ok := ids(r)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	productID, err := strconv.ParseInt(r.URL.Query().Get("product_id"), 10, 64)
	if err != nil || productID <= 0 {
		http.Error(w, "product_id is required", http.StatusBadRequest)
		return
	}
	items, err := h.service.ListBOMRevisions(r.Context(), c, productID)
	if err != nil {
		shared.WriteErrorStatus(w, http.StatusBadRequest, err)
		return
	}
	out(w, http.StatusOK, items)
}
func (h *Handler) createBOMRevision(w http.ResponseWriter, r *http.Request) {
	u, c, ok := ids(r)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil || id <= 0 {
		http.Error(w, "invalid BOM id", http.StatusBadRequest)
		return
	}
	var in BOMRevisionInput
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		http.Error(w, "invalid JSON", http.StatusBadRequest)
		return
	}
	bom, err := h.service.CreateBOMRevision(r.Context(), c, id, u, in)
	if errors.Is(err, ErrNotFound) {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	if err != nil {
		shared.WriteErrorStatus(w, http.StatusBadRequest, err)
		return
	}
	out(w, http.StatusCreated, bom)
}
func (h *Handler) approveBOM(w http.ResponseWriter, r *http.Request) {
	u, c, ok := ids(r)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil || id <= 0 {
		http.Error(w, "invalid BOM id", http.StatusBadRequest)
		return
	}
	var in struct {
		ChangeReason string `json:"change_reason"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		http.Error(w, "invalid JSON", http.StatusBadRequest)
		return
	}
	bom, err := h.service.ApproveBOM(r.Context(), c, id, u, in.ChangeReason)
	if errors.Is(err, ErrNotFound) {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	if err != nil {
		shared.WriteErrorStatus(w, http.StatusBadRequest, err)
		return
	}
	out(w, http.StatusOK, bom)
}
func (h *Handler) createWorkOrder(w http.ResponseWriter, r *http.Request) {
	u, c, ok := ids(r)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	var in WorkOrder
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		http.Error(w, "invalid JSON", http.StatusBadRequest)
		return
	}
	in.CompanyID = c
	in.CreatedBy = u
	outv, err := h.service.CreateWorkOrder(r.Context(), in)
	if err != nil {
		shared.WriteErrorStatus(w, 400, err)
		return
	}
	out(w, 201, outv)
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
func (h *Handler) transition(w http.ResponseWriter, r *http.Request, fn func(int64, int64) (WorkOrder, error)) {
	_, c, ok := ids(r)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	id, e := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if e != nil {
		http.Error(w, "invalid work order id", http.StatusBadRequest)
		return
	}
	o, e := fn(c, id)
	if errors.Is(e, ErrNotFound) {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	if e != nil {
		shared.WriteErrorStatus(w, 400, e)
		return
	}
	out(w, 200, o)
}
func (h *Handler) release(w http.ResponseWriter, r *http.Request) {
	h.transition(w, r, func(c, id int64) (WorkOrder, error) { return h.service.Release(r.Context(), c, id) })
}
func (h *Handler) start(w http.ResponseWriter, r *http.Request) {
	h.transition(w, r, func(c, id int64) (WorkOrder, error) { return h.service.Start(r.Context(), c, id) })
}
func (h *Handler) complete(w http.ResponseWriter, r *http.Request) {
	u, c, ok := ids(r)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	id, e := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if e != nil {
		http.Error(w, "invalid work order id", http.StatusBadRequest)
		return
	}
	var in struct {
		Quantity         float64 `json:"quantity"`
		ProducedLotID    int64   `json:"produced_lot_id"`
		ProducedSerialID int64   `json:"produced_serial_id"`
	}
	if e = json.NewDecoder(r.Body).Decode(&in); e != nil {
		http.Error(w, "invalid JSON", http.StatusBadRequest)
		return
	}
	if h.executor == nil {
		http.Error(w, "mrp production inventory service is unavailable", http.StatusServiceUnavailable)
		return
	}
	o, e := h.executor.Complete(r.Context(), CompletionInput{CompanyID: c, ActorID: u, WorkOrderID: id, Quantity: in.Quantity, ProducedLotID: in.ProducedLotID, ProducedSerialID: in.ProducedSerialID, IdempotencyKey: strings.TrimSpace(r.Header.Get("Idempotency-Key"))})
	if errors.Is(e, ErrNotFound) {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	if errors.Is(e, ErrIdempotencyKeyRequired) {
		shared.WriteErrorStatus(w, http.StatusBadRequest, e)
		return
	}
	if e != nil {
		shared.WriteErrorStatus(w, 400, e)
		return
	}
	out(w, 200, o)
}

func (h *Handler) reportOperation(w http.ResponseWriter, r *http.Request) {
	u, c, ok := ids(r)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	workOrderID, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil || workOrderID <= 0 {
		http.Error(w, "invalid work order id", http.StatusBadRequest)
		return
	}
	opID, err := strconv.ParseInt(chi.URLParam(r, "operationID"), 10, 64)
	if err != nil || opID <= 0 {
		http.Error(w, "invalid operation id", http.StatusBadRequest)
		return
	}
	var in struct {
		SetupMinutes  float64 `json:"setup_minutes"`
		RunMinutes    float64 `json:"run_minutes"`
		GoodQuantity  float64 `json:"good_quantity"`
		ScrapQuantity float64 `json:"scrap_quantity"`
		Complete      bool    `json:"complete"`
	}
	if err = json.NewDecoder(r.Body).Decode(&in); err != nil {
		http.Error(w, "invalid JSON", http.StatusBadRequest)
		return
	}
	if h.executor == nil {
		http.Error(w, "mrp production service is unavailable", http.StatusServiceUnavailable)
		return
	}
	outv, err := h.executor.ReportOperation(r.Context(), OperationReportInput{CompanyID: c, ActorID: u, WorkOrderID: workOrderID, OperationID: opID, SetupMinutes: in.SetupMinutes, RunMinutes: in.RunMinutes, GoodQuantity: in.GoodQuantity, ScrapQuantity: in.ScrapQuantity, Complete: in.Complete})
	if err != nil {
		shared.WriteErrorStatus(w, 400, err)
		return
	}
	out(w, 200, outv)
}

func (h *Handler) issueMaterial(w http.ResponseWriter, r *http.Request)  { h.moveMaterial(w, r, false) }
func (h *Handler) returnMaterial(w http.ResponseWriter, r *http.Request) { h.moveMaterial(w, r, true) }
func (h *Handler) moveMaterial(w http.ResponseWriter, r *http.Request, returning bool) {
	u, c, ok := ids(r)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	workOrderID, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil || workOrderID <= 0 {
		http.Error(w, "invalid work order id", http.StatusBadRequest)
		return
	}
	var in struct {
		OperationID int64   `json:"operation_id"`
		ProductID   int64   `json:"product_id"`
		Quantity    float64 `json:"quantity"`
		LotID       int64   `json:"lot_id"`
		SerialID    int64   `json:"serial_id"`
	}
	if err = json.NewDecoder(r.Body).Decode(&in); err != nil {
		http.Error(w, "invalid JSON", http.StatusBadRequest)
		return
	}
	if h.executor == nil {
		http.Error(w, "mrp production service is unavailable", http.StatusServiceUnavailable)
		return
	}
	err = h.executor.MoveMaterial(r.Context(), MaterialMovementInput{CompanyID: c, ActorID: u, WorkOrderID: workOrderID, OperationID: in.OperationID, ProductID: in.ProductID, Quantity: in.Quantity, LotID: in.LotID, SerialID: in.SerialID, Return: returning, IdempotencyKey: strings.TrimSpace(r.Header.Get("Idempotency-Key"))})
	if message, held := inventory.QualityHoldMessage(err); held {
		http.Error(w, message, http.StatusConflict)
		return
	}
	if err != nil {
		shared.WriteErrorStatus(w, 400, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// governanceAuditPageSize is the fixed page size of the governance audit log.
const governanceAuditPageSize = 50

// governanceRecordTypes are the canonical record type names produced by
// normalizeRecordType, in display order.
var governanceRecordTypes = []string{"BOM", "WORK_ORDER", "OPERATION", "ROUTING", "INSPECTION", "QUALITY_HOLD", "NCR", "CAPA"}

// governanceMeanings are the signature meanings the decision form accepts.
var governanceMeanings = []string{"Approve", "Release", "Complete", "Reject", "Revise"}

// governanceNav carries what the governance tab bar needs on every page.
type governanceNav struct {
	CanSign  bool
	GateType string
}

// decisionFormValues re-populates the decision form. It never holds the
// reauthentication token.
type decisionFormValues struct {
	RecordType    string
	RecordID      string
	Meaning       string
	Reason        string
	RecordVersion string
}

type decisionFormPage struct {
	governanceNav
	Policies []ControlledRecordPolicy
	Meanings []string
	Form     decisionFormValues
	Error    string
}

type auditLogFilters struct {
	RecordType string
	EventType  string
	RecordID   string
}

type auditLogPage struct {
	governanceNav
	CanExport   bool
	RecordTypes []string
	Filters     auditLogFilters
	Rows        []AuditEventRow
	Page        int
	From        int
	To          int
	Total       int
	HasPrev     bool
	HasNext     bool
	PrevURL     string
	NextURL     string
}

type gateStatusPage struct {
	governanceNav
	RecordType         string
	HasPolicy          bool
	Policy             ControlledRecordPolicy
	RecordID           int64
	Status             string
	Signatures         []SignatureRow
	CurrentVersion     string
	HashPrefix         string
	VersionKnown       bool
	RecordNotFound     bool
	VersionUnavailable bool
	// CanSubmit mirrors the preconditions Sign enforces before it looks at
	// the record: a "Submit decision" entry point is shown only when the
	// submission could pass the policy check.
	CanSubmit bool
}

// governancePageIDs runs the guard shared by the governance pages: 503
// without templates or a governance store, 401 without a session user and
// company. It returns ok=false after writing the response.
func (h *Handler) governancePageIDs(w http.ResponseWriter, r *http.Request) (int64, int64, bool) {
	if h.templates == nil {
		http.Error(w, "governance UI unavailable", http.StatusServiceUnavailable)
		return 0, 0, false
	}
	u, c, ok := ids(r)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return 0, 0, false
	}
	if h.compliance == nil {
		http.Error(w, "governance service unavailable", http.StatusServiceUnavailable)
		return 0, 0, false
	}
	return u, c, true
}

// popFlash returns the session's oldest flash message, or nil without a
// session.
func popFlash(r *http.Request) *shared.FlashMessage {
	if sess := shared.SessionFromContext(r.Context()); sess != nil {
		return sess.PopFlash()
	}
	return nil
}

// cappedVersion trims a record version and drops it when it exceeds the
// 200-character cap.
func cappedVersion(raw string) (string, bool) {
	v := strings.TrimSpace(raw)
	if utf8.RuneCountInString(v) > decisionRecordVersionMax {
		return "", false
	}
	return v, true
}

// decisionSubmissionForm renders the governance decision form (GET
// /mrp/decisions/form), pre-filled from record_type, record_id and
// record_version query parameters (the gate page's "Submit decision" link).
func (h *Handler) decisionSubmissionForm(w http.ResponseWriter, r *http.Request) {
	_, c, ok := h.governancePageIDs(w, r)
	if !ok {
		return
	}
	policies, err := h.compliance.ListControlledRecordPolicies(r.Context(), c)
	if err != nil {
		shared.WriteErrorStatus(w, http.StatusInternalServerError, err)
		return
	}
	q := r.URL.Query()
	form := decisionFormValues{Meaning: governanceMeanings[0]}
	if rt := strings.TrimSpace(q.Get("record_type")); rt != "" {
		if canonical, err := normalizeRecordType(rt); err == nil {
			form.RecordType = canonical
		}
	}
	if id, err := strconv.ParseInt(strings.TrimSpace(q.Get("record_id")), 10, 64); err == nil && id > 0 {
		form.RecordID = strconv.FormatInt(id, 10)
	}
	if v, ok := cappedVersion(q.Get("record_version")); ok {
		form.RecordVersion = v
	}
	data := decisionFormPage{
		governanceNav: governanceNav{CanSign: h.canSign(r), GateType: form.RecordType},
		Policies:      policies,
		Meanings:      governanceMeanings,
		Form:          form,
	}
	if err := h.templates.Render(w, "pages/mrp/governance/decision_form.html", view.TemplateData{Title: "Submit governance decision", CurrentPath: r.URL.Path, CSRFToken: h.csrfToken(r), Flash: popFlash(r), Data: data}); err != nil {
		http.Error(w, "render decision form", http.StatusInternalServerError)
	}
}

// renderDecisionForm re-renders the decision form after a rejected POST with
// the submitted values (never the token) and an error message.
func (h *Handler) renderDecisionForm(w http.ResponseWriter, r *http.Request, companyID int64, form decisionFormValues, message string) {
	policies, err := h.compliance.ListControlledRecordPolicies(r.Context(), companyID)
	if err != nil {
		policies = nil
	}
	gateType := ""
	if canonical, err := normalizeRecordType(form.RecordType); err == nil {
		gateType = canonical
	}
	data := decisionFormPage{
		governanceNav: governanceNav{CanSign: h.canSign(r), GateType: gateType},
		Policies:      policies,
		Meanings:      governanceMeanings,
		Form:          form,
		Error:         message,
	}
	if err := h.templates.RenderStatus(w, "pages/mrp/governance/decision_form.html", view.TemplateData{Title: "Submit governance decision", CurrentPath: "/mrp/decisions/form", CSRFToken: h.csrfToken(r), Data: data}, http.StatusBadRequest); err != nil {
		http.Error(w, "render decision form", http.StatusInternalServerError)
	}
}

// auditLogViewer renders one page of mrp_audit_events (GET
// /mrp/decisions/audit) with record type, event type and record id filters.
func (h *Handler) auditLogViewer(w http.ResponseWriter, r *http.Request) {
	_, c, ok := h.governancePageIDs(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	page := 1
	if parsed, err := strconv.Atoi(q.Get("page")); err == nil && parsed > 0 {
		page = parsed
	}
	filters := auditLogFilters{EventType: strings.TrimSpace(q.Get("event_type"))}
	if utf8.RuneCountInString(filters.EventType) > 100 {
		filters.EventType = ""
	}
	if rt := strings.TrimSpace(q.Get("record_type")); rt != "" {
		if canonical, err := normalizeRecordType(rt); err == nil {
			filters.RecordType = canonical
		}
	}
	var recordID int64
	if id, err := strconv.ParseInt(strings.TrimSpace(q.Get("record_id")), 10, 64); err == nil && id > 0 {
		recordID = id
		filters.RecordID = strconv.FormatInt(id, 10)
	}
	offset := (page - 1) * governanceAuditPageSize
	rows, total, err := h.compliance.ListAuditEvents(r.Context(), c, AuditEventFilter{RecordType: filters.RecordType, EventType: filters.EventType, RecordID: recordID, Limit: governanceAuditPageSize, Offset: offset})
	if err != nil {
		shared.WriteErrorStatus(w, http.StatusInternalServerError, err)
		return
	}
	data := auditLogPage{
		governanceNav: governanceNav{CanSign: h.canSign(r)},
		CanExport:     h.hasPermission(r, "mrp.manage"),
		RecordTypes:   governanceRecordTypes,
		Filters:       filters,
		Rows:          rows,
		Page:          page,
		Total:         total,
	}
	if len(rows) > 0 {
		data.From = offset + 1
		data.To = offset + len(rows)
	}
	pageURL := func(p int) string {
		v := url.Values{}
		if filters.RecordType != "" {
			v.Set("record_type", filters.RecordType)
		}
		if filters.EventType != "" {
			v.Set("event_type", filters.EventType)
		}
		if filters.RecordID != "" {
			v.Set("record_id", filters.RecordID)
		}
		v.Set("page", strconv.Itoa(p))
		return "/mrp/decisions/audit?" + v.Encode()
	}
	if page > 1 {
		data.HasPrev = true
		prev := page - 1
		if lastPage := (total + governanceAuditPageSize - 1) / governanceAuditPageSize; lastPage >= 1 && prev > lastPage {
			prev = lastPage
		}
		data.PrevURL = pageURL(prev)
	}
	if offset+len(rows) < total {
		data.HasNext = true
		data.NextURL = pageURL(page + 1)
	}
	if err := h.templates.Render(w, "pages/mrp/governance/audit_log.html", view.TemplateData{Title: "Governance audit log", CurrentPath: r.URL.Path, CSRFToken: h.csrfToken(r), Flash: popFlash(r), Data: data}); err != nil {
		http.Error(w, "render audit log", http.StatusInternalServerError)
	}
}

// gateStatus derives the gate badge for one record. An inactive policy is
// INACTIVE and a policy that needs no signature is NOT_REQUIRED. With a known
// current version, SIGNED needs a signature over that exact version (a
// signature over an older version leaves the gate PENDING); when the version
// is unknown any signature counts and the page says the check was skipped.
func gateStatus(data gateStatusPage, signatures []SignatureRow) string {
	switch {
	case data.HasPolicy && !data.Policy.Active:
		return "INACTIVE"
	case data.HasPolicy && !data.Policy.RequiresSignature:
		return "NOT_REQUIRED"
	case data.VersionKnown:
		for _, sig := range signatures {
			if sig.RecordVersion == data.CurrentVersion {
				return "SIGNED"
			}
		}
		return "PENDING"
	case len(signatures) > 0:
		return "SIGNED"
	default:
		return "PENDING"
	}
}

// gateStatusDisplay renders the policy and signatures of one controlled
// record type (GET /mrp/gates/{gateType}/status). The type is normalized to
// its canonical name; only an unknown type is a 404. A missing policy renders
// an empty state while historical signatures stay visible.
func (h *Handler) gateStatusDisplay(w http.ResponseWriter, r *http.Request) {
	canonicalType, err := normalizeRecordType(chi.URLParam(r, "gateType"))
	if err != nil {
		http.Error(w, "unknown gate type", http.StatusNotFound)
		return
	}
	_, c, ok := h.governancePageIDs(w, r)
	if !ok {
		return
	}
	data := gateStatusPage{
		governanceNav: governanceNav{CanSign: h.canSign(r), GateType: canonicalType},
		RecordType:    canonicalType,
	}
	policy, err := h.compliance.GetControlledRecordPolicy(r.Context(), c, canonicalType)
	switch {
	case err == nil:
		data.HasPolicy, data.Policy = true, policy
	case errors.Is(err, ErrPolicyNotFound):
	default:
		shared.WriteErrorStatus(w, http.StatusInternalServerError, err)
		return
	}
	if id, err := strconv.ParseInt(strings.TrimSpace(r.URL.Query().Get("record_id")), 10, 64); err == nil && id > 0 {
		data.RecordID = id
		signatures, err := h.compliance.ListSignatures(r.Context(), c, canonicalType, id)
		if err != nil {
			shared.WriteErrorStatus(w, http.StatusInternalServerError, err)
			return
		}
		data.Signatures = signatures
		version, hash, err := h.compliance.CurrentRecordVersion(r.Context(), c, canonicalType, id)
		var gateErr *ComplianceGateError
		switch {
		case err == nil:
			data.CurrentVersion, data.VersionKnown = version, true
			data.HashPrefix = hash
			if len(hash) > 12 {
				data.HashPrefix = hash[:12]
			}
		case errors.As(err, &gateErr) && gateErr.Code == "RECORD_NOT_FOUND":
			data.RecordNotFound = true
		default:
			code := "UNKNOWN"
			if gateErr != nil {
				code = gateErr.Code
			}
			// err.Error() is "[code] message" for a gate error and never
			// includes Details, which can carry raw database text.
			slog.ErrorContext(r.Context(), "mrp governance: current record version unavailable", slog.String("code", code), slog.String("record_type", canonicalType), slog.Int64("record_id", id), slog.String("error", err.Error()))
			data.VersionUnavailable = true
		}
		data.Status = gateStatus(data, signatures)
	}
	data.CanSubmit = data.CanSign && data.HasPolicy && data.Policy.Active && data.Policy.RequiresSignature && data.Policy.ReauthenticationRequired
	if err := h.templates.Render(w, "pages/mrp/governance/gate_status.html", view.TemplateData{Title: "Certification gate: " + canonicalType, CurrentPath: r.URL.Path, CSRFToken: h.csrfToken(r), Flash: popFlash(r), Data: data}); err != nil {
		http.Error(w, "render gate status", http.StatusInternalServerError)
	}
}
