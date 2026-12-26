package cmmshttp

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/cmms"
	"github.com/odyssey-erp/odyssey-erp/internal/inventory"
	"github.com/odyssey-erp/odyssey-erp/internal/masterdata/choices"
	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

// Handler wires HTTP endpoints for CMMS.
type Handler struct {
	logger    *slog.Logger
	service   *cmms.Service
	templates *view.Engine
	csrf      *shared.CSRFManager
	rbac      rbac.Middleware
	pool      *pgxpool.Pool
}

// NewHandler constructs a Handler value.
func NewHandler(logger *slog.Logger, service *cmms.Service, templates *view.Engine, csrf *shared.CSRFManager, rbac rbac.Middleware, pool *pgxpool.Pool) *Handler {
	return &Handler{
		logger:    logger,
		service:   service,
		templates: templates,
		csrf:      csrf,
		rbac:      rbac,
		pool:      pool,
	}
}

// MountRoutes registers HTTP routes for CMMS.
func (h *Handler) MountRoutes(r chi.Router) {
	// Work Orders
	r.Route("/work-orders", func(r chi.Router) {
		r.Use(h.rbac.RequireAny(shared.PermCMMSWorkOrderView))
		r.Get("/", h.listWorkOrders)
		r.Get("/new", h.newWorkOrderForm)
		r.With(h.rbac.RequireAny(shared.PermCMMSRequestCreate)).Post("/", h.createWorkOrder)
		r.Get("/{id}", h.getWorkOrder)
		r.With(h.rbac.RequireAny(shared.PermCMMSWorkOrderExecute)).Post("/{id}/status", h.updateWorkOrderStatus)
		r.With(h.rbac.RequireAny(shared.PermCMMSWorkOrderExecute)).Post("/{id}/complete", h.completeWorkOrder)
		r.With(h.rbac.RequireAny(shared.PermCMMSWorkOrderClose)).Post("/{id}/close", h.closeWorkOrder)
		r.With(h.rbac.RequireAny(shared.PermCMMSWorkOrderExecute)).Post("/{id}/spare-parts", h.addWorkOrderSparePart)
		r.With(h.rbac.RequireAny(shared.PermCMMSWorkOrderExecute)).Post("/{id}/tasks", h.addStep())
		r.With(h.rbac.RequireAny(shared.PermCMMSWorkOrderExecute)).Post("/{id}/tasks/{taskID}", h.finishStep())
	})
	r.With(h.rbac.RequireAny(shared.PermCMMSWorkOrderExecute)).Post("/work-order-spare-parts/{id}/issue", h.issueWorkOrderSparePart)
	r.With(h.rbac.RequireAny(shared.PermCMMSWorkOrderExecute)).Post("/work-order-spare-parts/{id}/return", h.returnWorkOrderSparePart)

	// Assets
	r.Route("/assets", func(r chi.Router) {
		r.Use(h.rbac.RequireAny(shared.PermCMMSAssetView))
		r.Get("/", h.listAssets)
		r.Get("/new", h.newAssetForm)
		r.With(h.rbac.RequireAny(shared.PermCMMSAssetManage)).Post("/", h.createAsset)
		r.Get("/{id}", h.getAsset)
		r.With(h.rbac.RequireAny(shared.PermCMMSAssetManage)).Get("/{id}/edit", h.editAsset)
		r.With(h.rbac.RequireAny(shared.PermCMMSAssetManage)).Post("/{id}/edit", h.saveAsset)
		r.Get("/{id}/meter-readings", h.listMeterReadings)
		r.With(h.rbac.RequireAny(shared.PermCMMSAssetManage)).Post("/{id}/meter-readings", h.recordMeterReading)
	})

	// Preventive Maintenance Schedules
	r.Route("/pm-schedules", func(r chi.Router) {
		r.Use(h.rbac.RequireAny(shared.PermCMMSPlanView))
		r.Get("/", h.listPMSchedules)
		r.Get("/new", h.newPMScheduleForm)
		r.With(h.rbac.RequireAny(shared.PermCMMSPlanManage)).Post("/", h.createPMSchedule)
		r.With(h.rbac.RequireAny(shared.PermCMMSPlanManage)).Post("/run-due", h.runDuePMSchedules)
		r.Get("/{id}", h.getPMSchedule)
		r.With(h.rbac.RequireAny(shared.PermCMMSPlanManage)).Get("/{id}/edit", h.editPMSchedule)
		r.With(h.rbac.RequireAny(shared.PermCMMSPlanManage)).Post("/{id}/edit", h.savePMSchedule)
		r.With(h.rbac.RequireAny(shared.PermCMMSPlanManage)).Post("/{id}/status", h.pausePMSchedule())
	})

	// Spare Parts
	r.Route("/spare-parts", func(r chi.Router) {
		r.Use(h.rbac.RequireAny(shared.PermCMMSAssetView))
		r.Get("/", h.listSpareParts)
		r.Get("/new", h.newSparePartForm)
		r.With(h.rbac.RequireAny(shared.PermCMMSAssetManage)).Post("/", h.createSparePart)
		r.With(h.rbac.RequireAny(shared.PermCMMSAssetManage)).Get("/{id}/edit", h.editSparePart)
		r.With(h.rbac.RequireAny(shared.PermCMMSAssetManage)).Post("/{id}/edit", h.saveSparePart)
	})

	h.mountWorkshop(r)

	// IoT and Predictive Maintenance: write-only groups, so the manage
	// permission gates the whole prefix.
	r.Route("/iot", func(r chi.Router) {
		r.Use(h.rbac.RequireAny(shared.PermCMMSAssetManage))
		r.Post("/sensors", h.registerIoTSensor)
		r.Post("/readings", h.recordIoTReading)
	})
	r.Route("/predictive", func(r chi.Router) {
		r.Use(h.rbac.RequireAny(shared.PermCMMSPlanManage))
		r.Post("/models", h.createPredictiveModel)
		r.Post("/evaluate", h.evaluatePredictiveAlerts)
	})
}

// ============================================================================
// Work Orders
// ============================================================================

type workOrderListData struct {
	WorkOrders []cmms.WorkOrder
	Filter     cmms.ListWorkOrdersFilter
	Statuses   []cmms.Status
	Priorities []cmms.Priority
}

func (h *Handler) listWorkOrders(w http.ResponseWriter, r *http.Request) {
	companyID := currentCompany(r)
	filter := cmms.ListWorkOrdersFilter{
		CompanyID: companyID,
		Limit:     50,
		Offset:    0,
	}
	if s := r.URL.Query().Get("status"); s != "" {
		status := cmms.NormaliseStatus(s)
		filter.Status = &status
	}
	if cat := r.URL.Query().Get("category"); cat != "" {
		filter.Category = strings.ToUpper(cat)
	}

	orders, err := h.service.ListWorkOrders(r.Context(), filter)
	if err != nil {
		h.logger.Error("list work orders", slog.Any("error", err))
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}
	data := workOrderListData{
		WorkOrders: orders,
		Filter:     filter,
		Statuses: []cmms.Status{
			cmms.WorkOrderStatusDraft, cmms.WorkOrderStatusPlanned, cmms.WorkOrderStatusScheduled,
			cmms.WorkOrderStatusInProgress, cmms.WorkOrderStatusOnHold,
			cmms.WorkOrderStatusCompleted, cmms.WorkOrderStatusClosed,
		},
		Priorities: []cmms.Priority{cmms.PriorityLow, cmms.PriorityMedium, cmms.PriorityHigh, cmms.PriorityCritical},
	}
	h.render(w, r, "pages/cmms/work_orders.html", "Work Orders", data)
}

func (h *Handler) newWorkOrderForm(w http.ResponseWriter, r *http.Request) {
	companyID := currentCompany(r)
	assets, _ := h.service.ListAssets(r.Context(), cmms.ListAssetsFilter{CompanyID: companyID, Limit: 200})
	locations, _ := h.service.ListLocations(r.Context(), companyID)
	colleagues, err := choices.NewService(h.pool).Colleagues(r.Context(), companyID)
	if err != nil {
		h.failed(w, r, err)
		return
	}
	h.render(w, r, "pages/cmms/work_order_new.html", "New Work Order", map[string]any{
		"Colleagues": colleagues,
		"Assets":     assets,
		"Locations":  locations,
		"Categories": []string{"CORRECTIVE", "PREVENTIVE", "INSPECTION", "EMERGENCY", "CALIBRATION"},
		"Priorities": []cmms.Priority{cmms.PriorityLow, cmms.PriorityMedium, cmms.PriorityHigh, cmms.PriorityCritical},
	})
}

func (h *Handler) createWorkOrder(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
		return
	}
	actorID := currentUser(r)
	companyID := currentCompany(r)
	estimatedHours, err := parseFloatField(r, "estimated_hours")
	if err != nil {
		h.redirectWithFlash(w, r, "/cmms/work-orders/new", "danger", "Estimated hours must be a finite number.")
		return
	}

	req := cmms.CreateWorkOrderRequest{
		CompanyID:      companyID,
		Title:          strings.TrimSpace(r.PostFormValue("title")),
		Description:    strings.TrimSpace(r.PostFormValue("description")),
		Priority:       cmms.NormalisePriority(r.PostFormValue("priority")),
		Category:       strings.ToUpper(strings.TrimSpace(r.PostFormValue("category"))),
		RequesterID:    actorID,
		EstimatedHours: estimatedHours,
		ActorID:        actorID,
	}
	if assetID := parseInt64(r.PostFormValue("asset_id")); assetID > 0 {
		req.AssetID = &assetID
	}
	if locationID := parseInt64(r.PostFormValue("location_id")); locationID > 0 {
		req.LocationID = &locationID
	}
	if assigneeID := parseInt64(r.PostFormValue("assignee_id")); assigneeID > 0 {
		req.AssigneeID = &assigneeID
	}
	var starts, ends error
	req.PlannedStart, starts = optionalDate(r.PostFormValue("planned_start"))
	req.PlannedEnd, ends = optionalDate(r.PostFormValue("planned_end"))
	if err := errors.Join(starts, ends); err != nil {
		h.redirectWithFlash(w, r, "/cmms/work-orders/new", "danger", errDate.Error())
		return
	}

	if err := choices.NewService(h.pool).CheckColleague(r.Context(), companyID, req.AssigneeID); err != nil {
		h.redirectWithFlash(w, r, "/cmms/work-orders/new", "danger", cmmsErrorMessage(err))
		return
	}

	wo, err := h.service.CreateWorkOrder(r.Context(), req)
	if err != nil {
		h.logger.Warn("create work order", slog.Any("error", err))
		h.redirectWithFlash(w, r, "/cmms/work-orders/new", "danger", shared.UserSafeMessage(err))
		return
	}
	h.redirectWithFlash(w, r, "/cmms/work-orders/"+strconv.FormatInt(wo.ID, 10), "success", "Work order created successfully")
}

func (h *Handler) getWorkOrder(w http.ResponseWriter, r *http.Request) {
	id := parseInt64(chi.URLParam(r, "id"))
	companyID := currentCompany(r)
	// Another company's work order (or no active company) is not found.
	if companyID <= 0 {
		http.NotFound(w, r)
		return
	}
	wo, err := h.service.GetWorkOrder(r.Context(), id, companyID)
	if err != nil {
		if errors.Is(err, cmms.ErrWorkOrderNotFound) {
			http.NotFound(w, r)
			return
		}
		h.logger.Error("get work order", slog.Any("error", err))
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}
	usages, err := h.service.ListWorkOrderSpareParts(r.Context(), companyID, wo.ID)
	if err != nil {
		h.logger.Error("list work order spare parts", slog.Any("error", err))
	}
	parts, err := h.service.ListSpareParts(r.Context(), wo.CompanyID)
	if err != nil {
		h.logger.Error("list spare parts", slog.Any("error", err))
	}
	steps, err := h.service.Steps(r.Context(), companyID, wo.ID)
	if err != nil {
		h.failed(w, r, err)
		return
	}
	h.render(w, r, "pages/cmms/work_order_detail.html", "Work Order "+wo.Number, map[string]any{
		"Steps":           steps,
		"Works":           wo.IsOpen() && h.may(r, shared.PermCMMSWorkOrderExecute),
		"WorkOrder":       wo,
		"SparePartUsages": usages,
		"SpareParts":      parts,
		"Issues":          h.may(r, shared.PermCMMSWorkOrderExecute),
		// COMPLETED and CLOSED have their own actions (complete, close).
		"Statuses": []cmms.Status{
			cmms.WorkOrderStatusPlanned, cmms.WorkOrderStatusScheduled, cmms.WorkOrderStatusInProgress,
			cmms.WorkOrderStatusOnHold, cmms.WorkOrderStatusCancelled,
		},
	})
}

func (h *Handler) updateWorkOrderStatus(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
		return
	}
	id := parseInt64(chi.URLParam(r, "id"))
	status := cmms.Status(strings.ToUpper(strings.TrimSpace(r.PostFormValue("status"))))
	actorID := currentUser(r)
	path := "/cmms/work-orders/" + strconv.FormatInt(id, 10)

	if _, err := h.service.UpdateWorkOrderStatus(r.Context(), id, currentCompany(r), status, actorID); err != nil {
		h.logger.Warn("update work order status", slog.Int64("work_order_id", id), slog.Any("error", err))
		h.redirectWithFlash(w, r, path, "danger", cmmsErrorMessage(err))
		return
	}
	h.redirectWithFlash(w, r, path, "success", "Status updated")
}

func (h *Handler) completeWorkOrder(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
		return
	}
	id := parseInt64(chi.URLParam(r, "id"))
	path := "/cmms/work-orders/" + strconv.FormatInt(id, 10)
	var actualHours *float64
	if raw := strings.TrimSpace(r.PostFormValue("actual_hours")); raw != "" {
		v, err := shared.ParseAmount(raw)
		if err != nil {
			h.redirectWithFlash(w, r, path, "danger", "Actual hours must be a number.")
			return
		}
		actualHours = &v
	}
	if _, err := h.service.CompleteWorkOrder(r.Context(), id, currentCompany(r), currentUser(r), actualHours); err != nil {
		h.logger.Warn("complete work order", slog.Int64("work_order_id", id), slog.Any("error", err))
		h.redirectWithFlash(w, r, path, "danger", cmmsErrorMessage(err))
		return
	}
	h.redirectWithFlash(w, r, path, "success", "Work order completed")
}

func (h *Handler) closeWorkOrder(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
		return
	}
	id := parseInt64(chi.URLParam(r, "id"))
	path := "/cmms/work-orders/" + strconv.FormatInt(id, 10)
	if _, err := h.service.CloseWorkOrder(r.Context(), id, currentCompany(r), currentUser(r)); err != nil {
		h.logger.Warn("close work order", slog.Int64("work_order_id", id), slog.Any("error", err))
		h.redirectWithFlash(w, r, path, "danger", cmmsErrorMessage(err))
		return
	}
	h.redirectWithFlash(w, r, path, "success", "Work order closed")
}

func (h *Handler) addWorkOrderSparePart(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
		return
	}
	id := parseInt64(chi.URLParam(r, "id"))
	path := "/cmms/work-orders/" + strconv.FormatInt(id, 10)
	quantity, qErr := shared.ParseAmount(r.PostFormValue("quantity"))
	unitCost := 0.0
	var cErr error
	if raw := strings.TrimSpace(r.PostFormValue("unit_cost")); raw != "" {
		unitCost, cErr = shared.ParseMoney(raw)
	}
	if errors.Is(cErr, shared.ErrUnclearAmount) {
		h.redirectWithFlash(w, r, path, "danger", shared.UserSafeMessage(cErr))
		return
	}
	if qErr != nil || cErr != nil {
		h.redirectWithFlash(w, r, path, "danger", "Quantity and unit cost must be numbers.")
		return
	}
	req := cmms.AddSparePartRequest{
		CompanyID:   currentCompany(r),
		WorkOrderID: id,
		SparePartID: parseInt64(r.PostFormValue("spare_part_id")),
		Quantity:    quantity,
		UnitCost:    unitCost,
		ActorID:     currentUser(r),
	}
	if _, err := h.service.AddSparePartToWorkOrder(r.Context(), req); err != nil {
		h.logger.Warn("add work order spare part", slog.Int64("work_order_id", id), slog.Any("error", err))
		h.redirectWithFlash(w, r, path, "danger", cmmsErrorMessage(err))
		return
	}
	h.redirectWithFlash(w, r, path, "success", "Spare part added")
}

func (h *Handler) issueWorkOrderSparePart(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
		return
	}
	id := parseInt64(chi.URLParam(r, "id"))
	usage, err := h.service.IssueSparePart(r.Context(), id, currentCompany(r), currentUser(r))
	path := "/cmms/work-orders"
	if usage.WorkOrderID > 0 {
		path += "/" + strconv.FormatInt(usage.WorkOrderID, 10)
	}
	switch {
	case errors.Is(err, cmms.ErrSparePartAlreadyIssued):
		h.redirectWithFlash(w, r, path, "info", "Spare part was already issued")
	case err != nil:
		h.logger.Warn("issue work order spare part", slog.Int64("usage_id", id), slog.Any("error", err))
		h.redirectWithFlash(w, r, path, "danger", cmmsErrorMessage(err))
	default:
		h.redirectWithFlash(w, r, path, "success", "Spare part issued")
	}
}

func (h *Handler) returnWorkOrderSparePart(w http.ResponseWriter, r *http.Request) {
	id := parseInt64(chi.URLParam(r, "id"))
	quantity, err := shared.ParseAmount(r.PostFormValue("quantity"))
	if err != nil {
		quantity = 0 // refused by the service, which knows the way back to the page
	}
	usage, err := h.service.ReturnSparePart(shared.OnceOnly(r, "cmms.part.return"), id, currentCompany(r), currentUser(r), quantity)
	path := "/cmms/work-orders"
	if usage.WorkOrderID > 0 {
		path += "/" + strconv.FormatInt(usage.WorkOrderID, 10)
	}
	if err != nil {
		h.logger.Warn("return work order spare part", slog.Int64("usage_id", id), slog.Any("error", err))
		h.redirectWithFlash(w, r, path, "danger", cmmsErrorMessage(err))
		return
	}
	h.redirectWithFlash(w, r, path, "success", "Pengembalian dicatat / The return was recorded")
}

// cmmsErrorMessage maps CMMS sentinel errors to flash messages.
func cmmsErrorMessage(err error) string {
	if hold, held := inventory.QualityHoldMessage(err); held {
		return hold
	}
	switch {
	case errors.Is(err, cmms.ErrInvalidStatus):
		return "That status change is not allowed for this work order."
	case errors.Is(err, cmms.ErrWorkOrderNotFound):
		return "Work order not found."
	case errors.Is(err, cmms.ErrAssetNotFound):
		return "Asset not found."
	case errors.Is(err, cmms.ErrPMScheduleNotFound):
		return "PM schedule not found."
	case errors.Is(err, cmms.ErrSparePartNotFound):
		return "Spare part not found."
	case errors.Is(err, cmms.ErrSparePartUsageNotFound):
		return "Work-order spare part not found."
	case errors.Is(err, cmms.ErrWorkOrderNotOpen):
		return "The work order is completed, closed or cancelled."
	case errors.Is(err, cmms.ErrLocationNotFound):
		return "Lokasi tidak ditemukan / The location was not found"
	case errors.Is(err, cmms.ErrProductNotFound):
		return "The selected product was not found for this company."
	case errors.Is(err, cmms.ErrWarehouseNotFound):
		return "The selected warehouse was not found for this company."
	}
	return shared.UserMessage(err)
}

// ============================================================================
// Assets
// ============================================================================

func (h *Handler) listAssets(w http.ResponseWriter, r *http.Request) {
	companyID := currentCompany(r)
	filter := cmms.ListAssetsFilter{
		CompanyID: companyID,
		Search:    r.URL.Query().Get("q"),
		AssetType: r.URL.Query().Get("type"),
		Status:    r.URL.Query().Get("status"),
		Limit:     50,
	}
	assets, err := h.service.ListAssets(r.Context(), filter)
	if err != nil {
		h.logger.Error("list assets", slog.Any("error", err))
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}
	h.render(w, r, "pages/cmms/assets.html", "Assets", map[string]any{
		"Assets":     assets,
		"Filter":     filter,
		"AssetTypes": assetTypes,
		"Statuses":   cmms.AssetStatuses,
	})
}

func (h *Handler) newAssetForm(w http.ResponseWriter, r *http.Request) {
	companyID := currentCompany(r)
	locations, _ := h.service.ListLocations(r.Context(), companyID)
	assets, _ := h.service.ListAssets(r.Context(), cmms.ListAssetsFilter{CompanyID: companyID, Limit: 200})
	h.render(w, r, "pages/cmms/asset_new.html", "New Asset", map[string]any{
		"Locations":     locations,
		"Assets":        assets,
		"AssetTypes":    assetTypes,
		"Criticalities": []string{"A", "B", "C", "D"},
	})
}

func (h *Handler) createAsset(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
		return
	}
	asset, err := h.service.CreateAsset(r.Context(), assetForm(r))
	if err != nil {
		h.logger.Warn("create asset", slog.Any("error", err))
		h.redirectWithFlash(w, r, "/cmms/assets/new", "danger", shared.UserSafeMessage(err))
		return
	}
	h.redirectWithFlash(w, r, "/cmms/assets/"+strconv.FormatInt(asset.ID, 10), "success", "Asset created successfully")
}

// assetForm reads what the page of a new asset sends.
func assetForm(r *http.Request) cmms.CreateAssetRequest {
	req := cmms.CreateAssetRequest{
		CompanyID:    currentCompany(r),
		Code:         strings.TrimSpace(r.PostFormValue("code")),
		Name:         strings.TrimSpace(r.PostFormValue("name")),
		Description:  strings.TrimSpace(r.PostFormValue("description")),
		AssetType:    strings.ToUpper(strings.TrimSpace(r.PostFormValue("asset_type"))),
		Manufacturer: strings.TrimSpace(r.PostFormValue("manufacturer")),
		Model:        strings.TrimSpace(r.PostFormValue("model")),
		SerialNumber: strings.TrimSpace(r.PostFormValue("serial_number")),
		Criticality:  strings.ToUpper(strings.TrimSpace(r.PostFormValue("criticality"))),
		ActorID:      currentUser(r),
	}
	if locationID := parseInt64(r.PostFormValue("location_id")); locationID > 0 {
		req.LocationID = &locationID
	}
	if parentID := parseInt64(r.PostFormValue("parent_id")); parentID > 0 {
		req.ParentID = &parentID
	}
	return req
}

func (h *Handler) getAsset(w http.ResponseWriter, r *http.Request) {
	id := parseInt64(chi.URLParam(r, "id"))
	companyID := currentCompany(r)
	if companyID <= 0 {
		http.NotFound(w, r)
		return
	}
	asset, err := h.service.GetAsset(r.Context(), id, companyID)
	if err != nil {
		if errors.Is(err, cmms.ErrAssetNotFound) {
			http.NotFound(w, r)
			return
		}
		h.logger.Error("get asset", slog.Any("error", err))
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}
	// Load recent work orders for this asset
	assetID := asset.ID
	wos, _ := h.service.ListWorkOrders(r.Context(), cmms.ListWorkOrdersFilter{
		CompanyID: asset.CompanyID,
		AssetID:   &assetID,
		Limit:     10,
	})
	// Load PM schedules for this asset
	schedules, err := h.service.ListPMSchedules(r.Context(), companyID, asset.ID)
	if err != nil {
		h.logger.Error("list asset pm schedules", slog.Int64("asset_id", asset.ID), slog.Any("error", err))
	}
	h.render(w, r, "pages/cmms/asset_detail.html", "Asset "+asset.Code, map[string]any{
		"Asset":      asset,
		"WorkOrders": wos,
		"Schedules":  schedules,
		"Manages":    h.may(r, shared.PermCMMSAssetManage),
	})
}

// What the forms offer.
var (
	assetTypes        = []string{"EQUIPMENT", "FACILITY", "VEHICLE", "TOOL", "INFRASTRUCTURE"}
	unitsOfMeasure    = []string{"EA", "PCS", "KG", "M", "L", "BOX", "SET"}
	meterTypes        = []string{"HOURS", "CYCLES", "DISTANCE"} // that a schedule can go by
	meterReadingTypes = []string{"HOURS", "CYCLES", "DISTANCE", "TEMPERATURE", "PRESSURE", "VOLTAGE"}
)

func (h *Handler) listMeterReadings(w http.ResponseWriter, r *http.Request) {
	id := parseInt64(chi.URLParam(r, "id"))
	companyID := currentCompany(r)
	if companyID <= 0 {
		http.NotFound(w, r)
		return
	}
	asset, err := h.service.AssetForCompany(r.Context(), id, companyID)
	if err != nil {
		if errors.Is(err, cmms.ErrAssetNotFound) {
			http.NotFound(w, r)
			return
		}
		h.logger.Error("get asset for meter readings", slog.Any("error", err))
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}
	readings, err := h.service.GetMeterReadings(r.Context(), companyID, asset.ID, "", 100)
	if err != nil {
		h.logger.Error("list meter readings", slog.Any("error", err))
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}
	h.render(w, r, "pages/cmms/meter_readings.html", "Meter Readings "+asset.Code, map[string]any{
		"Asset":        asset,
		"Readings":     readings,
		"ReadingTypes": meterReadingTypes,
		"Today":        shared.BusinessToday().Format("2006-01-02"),
	})
}

func (h *Handler) recordMeterReading(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
		return
	}
	id := parseInt64(chi.URLParam(r, "id"))
	path := "/cmms/assets/" + strconv.FormatInt(id, 10) + "/meter-readings"
	actorID := currentUser(r)

	value, err := shared.ParseAmount(r.PostFormValue("value"))
	if err != nil {
		h.redirectWithFlash(w, r, path, "danger", "Reading value must be a number.")
		return
	}
	readingDate, err := parseReadingDate(r.PostFormValue("reading_date"))
	if err != nil {
		h.redirectWithFlash(w, r, path, "danger", "Reading date must be YYYY-MM-DD or RFC3339.")
		return
	}
	req := cmms.CreateMeterReadingRequest{
		CompanyID:   currentCompany(r),
		AssetID:     id,
		ReadingType: strings.ToUpper(strings.TrimSpace(r.PostFormValue("reading_type"))),
		Value:       value,
		ReadingDate: readingDate,
		EnteredBy:   actorID,
		Notes:       strings.TrimSpace(r.PostFormValue("notes")),
		ActorID:     actorID,
	}
	if _, err := h.service.RecordMeterReading(r.Context(), req); err != nil {
		h.logger.Warn("record meter reading", slog.Int64("asset_id", id), slog.Any("error", err))
		h.redirectWithFlash(w, r, path, "danger", cmmsErrorMessage(err))
		return
	}
	h.redirectWithFlash(w, r, path, "success", "Meter reading recorded")
}

// parseReadingDate accepts 2006-01-02 or RFC3339 and defaults to the zero
// time (the service then uses today) when empty.
func parseReadingDate(raw string) (time.Time, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, nil
	}
	if t, err := time.Parse("2006-01-02", raw); err == nil {
		return t, nil
	}
	t, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return time.Time{}, err
	}
	return t.In(time.Local), nil
}

// ============================================================================
// PM Schedules
// ============================================================================

func (h *Handler) listPMSchedules(w http.ResponseWriter, r *http.Request) {
	companyID := currentCompany(r)
	assets, err := h.service.ListAssets(r.Context(), cmms.ListAssetsFilter{CompanyID: companyID, Limit: 200})
	if err != nil {
		h.logger.Error("list assets for pm", slog.Any("error", err))
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}

	// Build list across all assets
	var schedules []cmms.PreventiveMaintenanceSchedule
	for _, a := range assets {
		sched, err := h.service.ListPMSchedules(r.Context(), companyID, a.ID)
		if err != nil {
			continue
		}
		schedules = append(schedules, sched...)
	}

	h.render(w, r, "pages/cmms/pm_schedules.html", "PM Schedules", map[string]any{
		"Schedules": schedules,
		"Assets":    assets,
	})
}

func (h *Handler) newPMScheduleForm(w http.ResponseWriter, r *http.Request) {
	companyID := currentCompany(r)
	assets, _ := h.service.ListAssets(r.Context(), cmms.ListAssetsFilter{CompanyID: companyID, Limit: 200})
	h.render(w, r, "pages/cmms/pm_schedule_new.html", "New PM Schedule", map[string]any{
		"Assets":         assets,
		"FrequencyTypes": cmms.FrequencyTypes,
		"MeterTypes":     meterTypes,
	})
}

func (h *Handler) createPMSchedule(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
		return
	}
	req := scheduleForm(r)
	if raw := strings.TrimSpace(r.PostFormValue("next_due_date")); raw != "" {
		due, err := time.Parse("2006-01-02", raw)
		if err != nil {
			h.redirectWithFlash(w, r, "/cmms/pm-schedules/new", "danger", "Next due date must be YYYY-MM-DD.")
			return
		}
		req.NextDueDate = &due
	}

	sched, err := h.service.CreatePMSchedule(r.Context(), req)
	if err != nil {
		h.logger.Warn("create pm schedule", slog.Any("error", err))
		h.redirectWithFlash(w, r, "/cmms/pm-schedules/new", "danger", cmmsErrorMessage(err))
		return
	}
	h.redirectWithFlash(w, r, "/cmms/pm-schedules/"+strconv.FormatInt(sched.ID, 10), "success", "PM schedule created")
}

// scheduleForm reads what the page of a new schedule sends, but for its date.
func scheduleForm(r *http.Request) cmms.CreatePMScheduleRequest {
	return cmms.CreatePMScheduleRequest{
		CompanyID:        currentCompany(r),
		AssetID:          parseInt64(r.PostFormValue("asset_id")),
		Name:             strings.TrimSpace(r.PostFormValue("name")),
		Description:      strings.TrimSpace(r.PostFormValue("description")),
		FrequencyType:    strings.ToUpper(strings.TrimSpace(r.PostFormValue("frequency_type"))),
		FrequencyValue:   int(parseInt64(r.PostFormValue("frequency_value"))),
		MeterReadingType: strings.ToUpper(strings.TrimSpace(r.PostFormValue("meter_reading_type"))),
		Active:           r.PostFormValue("active") == "true",
		Steps:            strings.FieldsFunc(r.PostFormValue("steps"), func(c rune) bool { return c == '\n' || c == '\r' }),
		ActorID:          currentUser(r),
	}
}

// runDuePMSchedules generates the preventive work orders of every schedule of
// the active company that is due today or earlier.
func (h *Handler) runDuePMSchedules(w http.ResponseWriter, r *http.Request) {
	const path = "/cmms/pm-schedules"
	orders, err := h.service.GenerateDuePMWorkOrders(r.Context(), currentCompany(r), currentUser(r))
	if err != nil {
		h.logger.Warn("run due pm schedules", slog.Int("generated", len(orders)), slog.Any("error", err))
		h.redirectWithFlash(w, r, path, "danger", fmt.Sprintf("Generated %d preventive work order(s); some due schedules failed and stay due.", len(orders)))
		return
	}
	h.redirectWithFlash(w, r, path, "success", fmt.Sprintf("Generated %d preventive work order(s)", len(orders)))
}

func (h *Handler) getPMSchedule(w http.ResponseWriter, r *http.Request) {
	id := parseInt64(chi.URLParam(r, "id"))
	companyID := currentCompany(r)
	if companyID <= 0 {
		http.NotFound(w, r)
		return
	}
	sched, err := h.service.GetPMSchedule(r.Context(), id, companyID)
	if err != nil {
		if errors.Is(err, cmms.ErrPMScheduleNotFound) {
			http.NotFound(w, r)
			return
		}
		h.logger.Error("get pm schedule", slog.Int64("pm_schedule_id", id), slog.Any("error", err))
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}
	asset, err := h.service.AssetForCompany(r.Context(), sched.AssetID, companyID)
	if err != nil {
		h.failed(w, r, err)
		return
	}
	h.render(w, r, "pages/cmms/pm_schedule_detail.html", "PM Schedule", map[string]any{
		"Schedule": sched,
		"Asset":    asset,
		"Manages":  h.may(r, shared.PermCMMSPlanManage),
	})
}

// ============================================================================
// Spare Parts
// ============================================================================

func (h *Handler) listSpareParts(w http.ResponseWriter, r *http.Request) {
	companyID := currentCompany(r)
	parts, err := h.service.ListSpareParts(r.Context(), companyID)
	if err != nil {
		h.logger.Error("list spare parts", slog.Any("error", err))
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}
	stock, err := h.service.SparePartStock(r.Context(), companyID)
	if err != nil {
		h.failed(w, r, err)
		return
	}
	h.render(w, r, "pages/cmms/spare_parts.html", "Spare Parts", map[string]any{
		"Parts":   parts,
		"Stock":   stock,
		"Manages": h.may(r, shared.PermCMMSAssetManage),
	})
}

func (h *Handler) newSparePartForm(w http.ResponseWriter, r *http.Request) {
	products, warehouses, err := h.service.SparePartFormOptions(r.Context(), currentCompany(r), nil)
	if err != nil {
		h.logger.Error("spare part form options", slog.Any("error", err))
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}
	h.render(w, r, "pages/cmms/spare_part_new.html", "New Spare Part", map[string]any{
		"UOMs":       unitsOfMeasure,
		"Products":   products,
		"Warehouses": warehouses,
	})
}

func (h *Handler) createSparePart(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
		return
	}
	req, err := sparePartForm(r)
	if err != nil {
		h.redirectWithFlash(w, r, "/cmms/spare-parts/new", "danger", "Unit cost, minimum quantity and reorder point must be finite numbers.")
		return
	}

	part, err := h.service.CreateSparePart(r.Context(), req)
	if err != nil {
		h.logger.Warn("create spare part", slog.Any("error", err))
		h.redirectWithFlash(w, r, "/cmms/spare-parts/new", "danger", cmmsErrorMessage(err))
		return
	}
	h.redirectWithFlash(w, r, "/cmms/spare-parts#part-"+strconv.FormatInt(part.ID, 10), "success", "Spare part created")
}

// sparePartForm reads what the page of a new spare part sends.
func sparePartForm(r *http.Request) (cmms.CreateSparePartRequest, error) {
	req := cmms.CreateSparePartRequest{
		CompanyID:     currentCompany(r),
		Code:          strings.TrimSpace(r.PostFormValue("code")),
		Name:          strings.TrimSpace(r.PostFormValue("name")),
		Description:   strings.TrimSpace(r.PostFormValue("description")),
		Category:      strings.TrimSpace(r.PostFormValue("category")),
		UnitOfMeasure: strings.TrimSpace(r.PostFormValue("unit_of_measure")),
		CriticalSpare: r.PostFormValue("critical_spare") == "true",
		ProductID:     optionalIDField(r, "product_id"),
		WarehouseID:   optionalIDField(r, "warehouse_id"),
		ActorID:       currentUser(r),
	}
	var err error
	for name, field := range map[string]*float64{"unit_cost": &req.UnitCost, "min_quantity": &req.MinQuantity, "reorder_point": &req.ReorderPoint} {
		if *field, err = parseFloatField(r, name); err != nil {
			return req, err
		}
	}
	return req, nil
}

// ============================================================================
// Helpers
// ============================================================================

func (h *Handler) render(w http.ResponseWriter, r *http.Request, tpl, title string, data any) {
	h.renderStatus(w, r, tpl, title, data, http.StatusOK)
}

func (h *Handler) renderStatus(w http.ResponseWriter, r *http.Request, tpl, title string, data any, status int) {
	sess := shared.SessionFromContext(r.Context())
	csrfToken, _ := h.csrf.EnsureToken(r.Context(), sess)
	var flash *shared.FlashMessage
	if sess != nil {
		flash = sess.PopFlash()
	}
	viewData := view.TemplateData{
		Title:       title,
		CSRFToken:   csrfToken,
		Flash:       flash,
		CurrentPath: r.URL.Path,
		Data:        data,
	}
	if err := h.templates.RenderStatus(w, tpl, viewData, status); err != nil && h.logger != nil {
		h.logger.Error("render cmms template", slog.Any("error", err))
	}
}

func (h *Handler) redirectWithFlash(w http.ResponseWriter, r *http.Request, location, kind, message string) {
	if sess := shared.SessionFromContext(r.Context()); sess != nil {
		sess.AddFlash(shared.FlashMessage{Kind: kind, Message: message})
	}
	http.Redirect(w, r, location, http.StatusSeeOther)
}

func currentUser(r *http.Request) int64 {
	sess := shared.SessionFromContext(r.Context())
	if sess == nil {
		return 0
	}
	id, _ := strconv.ParseInt(sess.User(), 10, 64)
	return id
}

func currentCompany(r *http.Request) int64 {
	sess := shared.SessionFromContext(r.Context())
	if sess == nil {
		return 0
	}
	id, _ := strconv.ParseInt(sess.Get("company_id"), 10, 64)
	return id
}

func parseInt64(value string) int64 {
	v, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
	if err != nil {
		return 0
	}
	return v
}

// optionalIDField reads an optional id form field: empty means nil; any other
// value is returned as parsed, with unparsable input as 0 so the request's
// Validate rejects it.
func optionalIDField(r *http.Request, name string) *int64 {
	raw := strings.TrimSpace(r.PostFormValue(name))
	if raw == "" {
		return nil
	}
	v := parseInt64(raw)
	return &v
}

// parseFloatField reads an optional numeric form field: empty means 0, while
// unparsable or non-finite input (NaN, Inf) is an error rather than a silent 0.
func parseFloatField(r *http.Request, name string) (float64, error) {
	raw := strings.TrimSpace(r.PostFormValue(name))
	if raw == "" {
		return 0, nil
	}
	v, err := shared.ParseAmount(raw)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", name, err)
	}
	return v, nil
}

// ============================================================================
// IoT and Predictive Maintenance
// ============================================================================

func (h *Handler) registerIoTSensor(w http.ResponseWriter, r *http.Request) {
	var in cmms.IoTSensor
	if err := shared.DecodeJSON(r, &in); err != nil {
		shared.JSONErrorFrom(w, http.StatusBadRequest, err)
		return
	}
	in.CompanyID = currentCompany(r)
	created, err := h.service.RegisterIoTSensor(r.Context(), in, currentUser(r))
	if err != nil {
		shared.JSONErrorFrom(w, http.StatusInternalServerError, err)
		return
	}
	shared.JSONResponse(w, http.StatusCreated, created)
}

func (h *Handler) recordIoTReading(w http.ResponseWriter, r *http.Request) {
	var in cmms.IoTReading
	if err := shared.DecodeJSON(r, &in); err != nil {
		shared.JSONErrorFrom(w, http.StatusBadRequest, err)
		return
	}
	in.CompanyID = currentCompany(r)
	created, err := h.service.RecordIoTReading(r.Context(), in, currentUser(r))
	if err != nil {
		shared.JSONError(w, shared.HTTPStatus(err), shared.UserMessage(err)) // says what is wrong with its time
		return
	}
	shared.JSONResponse(w, http.StatusCreated, created)
}

func (h *Handler) createPredictiveModel(w http.ResponseWriter, r *http.Request) {
	var in cmms.PredictiveModel
	if err := shared.DecodeJSON(r, &in); err != nil {
		shared.JSONErrorFrom(w, http.StatusBadRequest, err)
		return
	}
	in.CompanyID = currentCompany(r)
	created, err := h.service.CreatePredictiveModel(r.Context(), in, currentUser(r))
	if err != nil {
		shared.JSONErrorFrom(w, http.StatusInternalServerError, err)
		return
	}
	shared.JSONResponse(w, http.StatusCreated, created)
}

func (h *Handler) evaluatePredictiveAlerts(w http.ResponseWriter, r *http.Request) {
	companyID := currentCompany(r)
	alerts, err := h.service.EvaluatePredictiveAlertsBatch(r.Context(), companyID, currentUser(r))
	if err != nil {
		shared.JSONErrorFrom(w, http.StatusInternalServerError, err)
		return
	}
	shared.JSONResponse(w, http.StatusOK, alerts)
}
