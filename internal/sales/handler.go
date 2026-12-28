package sales

import (
	"log/slog"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/hibiken/asynq"
	"github.com/odyssey-erp/odyssey-erp/internal/masterdata/choices"
	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	"github.com/odyssey-erp/odyssey-erp/internal/sales/customers"
	"github.com/odyssey-erp/odyssey-erp/internal/sales/orders"
	"github.com/odyssey-erp/odyssey-erp/internal/sales/prices"
	"github.com/odyssey-erp/odyssey-erp/internal/sales/quotations"
	salesshared "github.com/odyssey-erp/odyssey-erp/internal/sales/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

type Handler struct {
	customers  *customers.Handler
	quotations *quotations.Handler
	orders     *orders.Handler
	prices     *prices.Handler // nil where there are no price lists
}

func NewHandler(
	logger *slog.Logger,
	service *Service,
	templates *view.Engine,
	csrf *shared.CSRFManager,
	sessions *shared.SessionManager,
	rbac rbac.Middleware,
	asynqClient *asynq.Client,
) *Handler {
	// Initializing sub-handlers
	// Note: sessions manager is not passed to sub-handlers as they use request context,
	// but kept in signature to match main.go

	// Wrap the client only when it is set: a nil *asynq.Client stored in the
	// interface would be a non-nil TaskEnqueuer.
	var enq orders.TaskEnqueuer
	if asynqClient != nil {
		enq = asynqClient
	}

	h := &Handler{
		customers: customers.NewHandler(
			logger,
			service.Customers,
			templates,
			csrf,
			rbac,
		),
		quotations: quotations.NewHandler(
			logger,
			service.Quotations,
			service.Customers,
			service.Products,
			templates,
			csrf,
			rbac,
		),
		orders: orders.NewHandler(
			logger,
			service.Orders,
			service.Customers,
			service.Quotations,
			service.Products,
			templates,
			csrf,
			rbac,
			enq,
		),
	}
	if service.pool != nil {
		forms := salesshared.Forms{Choices: choices.NewService(service.pool), Lists: service.lists != nil}
		if service.lists != nil {
			h.prices = prices.NewHandler(logger, service.lists, templates, csrf, rbac)
			h.customers.ShowPriceList(service.lists.OfCustomer)
		}
		h.quotations.SetForms(forms)
		h.orders.SetForms(forms)
		h.customers.SetForms(forms)
	}
	return h
}

// ShowAdvances puts the advances for an order on its page.
func (h *Handler) ShowAdvances(of func(r *http.Request, id, party int64, fresh bool) any) {
	h.orders.ShowAdvances(of)
}

func (h *Handler) MountRoutes(r chi.Router) {
	// Mount sub-routes
	h.customers.MountRoutes(r)
	h.quotations.MountRoutes(r)
	h.orders.MountRoutes(r)
	if h.prices != nil {
		h.prices.MountRoutes(r)
	}
}
