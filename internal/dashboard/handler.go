package dashboard

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"slices"

	"github.com/go-chi/chi/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

type dashboardService interface {
	GetKPIs(ctx context.Context, companyID int64, access Access) (*KPIData, error)
	GetRecentActivity(ctx context.Context, userID int64, limit int) ([]RecentActivity, error)
}

// permissionReader resolves the permissions of the request's user.
type permissionReader interface {
	Granted(r *http.Request) ([]string, error)
}

// Handler serves the figures on the home page.
type Handler struct {
	logger      *slog.Logger
	service     dashboardService
	permissions permissionReader
}

// NewHandler creates a dashboard handler.
func NewHandler(logger *slog.Logger, service dashboardService, permissions permissionReader) *Handler {
	return &Handler{logger: logger, service: service, permissions: permissions}
}

// MountRoutes mounts dashboard API routes. They answer any signed-in user of
// a company, but only with the figures that user's permissions cover.
func (h *Handler) MountRoutes(r chi.Router) {
	r.Get("/api/dashboard/kpis", h.handleGetKPIs)
	r.Get("/api/dashboard/activity", h.handleGetActivity)
}

func accessFor(granted []string) Access {
	any := func(permissions ...string) bool {
		return slices.ContainsFunc(permissions, func(p string) bool { return slices.Contains(granted, p) })
	}
	return Access{
		SalesOrders: any(shared.PermSalesOrderView),
		Deliveries:  any(shared.PermDeliveryOrderView),
		Receivables: any(shared.PermFinanceARView),
		Payables:    any(shared.PermFinanceAPView),
		Inventory:   any(shared.PermInventoryView),
		Purchasing:  any(shared.PermProcurementView),
		Results:     any(shared.PermFinanceAnalyticsView, shared.PermFinanceGLView),
	}
}

func (h *Handler) handleGetKPIs(w http.ResponseWriter, r *http.Request) {
	identity, ok := shared.IdentityFromContext(r.Context())
	if !ok {
		shared.WriteHTTPError(w, http.StatusForbidden, "")
		return
	}
	granted, err := h.permissions.Granted(r)
	if err != nil {
		h.fail(w, "dashboard permissions", err)
		return
	}
	kpis, err := h.service.GetKPIs(r.Context(), identity.CompanyID, accessFor(granted))
	if err != nil {
		h.fail(w, "dashboard kpis", err)
		return
	}
	h.respond(w, kpis)
}

func (h *Handler) handleGetActivity(w http.ResponseWriter, r *http.Request) {
	identity, ok := shared.IdentityFromContext(r.Context())
	if !ok {
		shared.WriteHTTPError(w, http.StatusForbidden, "")
		return
	}
	activities, err := h.service.GetRecentActivity(r.Context(), identity.UserID, 10)
	if err != nil {
		h.fail(w, "dashboard activity", err)
		return
	}
	h.respond(w, activities)
}

func (h *Handler) fail(w http.ResponseWriter, what string, err error) {
	h.logger.Error(what, slog.Any("error", err))
	shared.WriteHTTPError(w, http.StatusInternalServerError, "")
}

func (h *Handler) respond(w http.ResponseWriter, value any) {
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(value); err != nil {
		h.logger.Error("encode dashboard response", slog.Any("error", err))
	}
}
