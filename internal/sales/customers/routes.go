package customers

import (
	"github.com/go-chi/chi/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

func (h *Handler) MountRoutes(r chi.Router) {
	// Customer routes
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAny(shared.PermCustomerView))
		r.Get("/customers", h.List)
		r.Get("/customers/{id}", h.Show)
	})
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAll(shared.PermCustomerCreate))
		r.Get("/customers/new", h.ShowForm)
		r.Post("/customers", h.Create)
	})
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAll(shared.PermCustomerEdit))
		r.Get("/customers/{id}/edit", h.ShowEditForm)
		r.Post("/customers/{id}/edit", h.Update)
	})
	// Customers are deactivated, never deleted (orders and invoices keep
	// referencing them); deactivation is what sales.customer.delete guards.
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAll(shared.PermCustomerDelete))
		r.Post("/customers/{id}/deactivate", h.Deactivate)
		r.Post("/customers/{id}/reactivate", h.Reactivate)
	})
}
