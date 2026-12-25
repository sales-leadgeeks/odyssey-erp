// Package delivery provides delivery management functionality.
package delivery

import (
	"log/slog"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/delivery/orders"
	"github.com/odyssey-erp/odyssey-erp/internal/inventory"
	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

// MountRoutes wires all delivery domain routes.
func MountRoutes(
	r chi.Router,
	pool *pgxpool.Pool,
	logger *slog.Logger,
	templates *view.Engine,
	csrf *shared.CSRFManager,
	rbacMW rbac.Middleware,
	inventorySvc *inventory.Service,
	lots *inventory.Repository, // nil where the page of lots is not served
) {
	if inventorySvc == nil {
		if logger != nil {
			logger.Error("delivery routes not mounted: InventoryService is nil")
		}
		return
	}

	// Orders entity
	ordersRepo := orders.NewRepository(pool)
	ordersSvc := orders.NewService(ordersRepo)
	ordersSvc.SetInventory(orders.NewInventoryAdapter(inventorySvc))
	ordersHandler := orders.NewHandler(logger, ordersSvc, templates, csrf, rbacMW)
	ordersHandler.SetForms(orders.NewForms(pool))
	ordersHandler.ShowLots(lots)

	r.Route("/orders", func(r chi.Router) {
		ordersHandler.MountRoutes(r)
	})
}
