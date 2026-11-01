package orders

import (
	"github.com/go-chi/chi/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

func (h *Handler) MountRoutes(r chi.Router) {
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAny(shared.PermSalesOrderView))
		r.Get("/orders", h.List)
		r.Get("/orders/{id}", h.Show)
	})
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAll(shared.PermSalesOrderCreate))
		r.Get("/orders/new", h.ShowForm)
		r.Post("/orders", h.Create)
	})
	// Converting a quotation creates an order, so it needs both permissions.
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAll(shared.PermQuotationConvert, shared.PermSalesOrderCreate))
		r.Post("/quotations/{id}/convert", h.ConvertFromQuotation)
	})
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAll(shared.PermSalesOrderEdit))
		r.Get("/orders/{id}/edit", h.ShowEditForm)
		r.Post("/orders/{id}/edit", h.Update)
		r.Post("/orders/{id}/email", h.EmailOrder)
	})
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAll(shared.PermSalesOrderConfirm))
		r.Post("/orders/{id}/confirm", h.Confirm)
	})
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAll(shared.PermSalesOrderCancel))
		r.Post("/orders/{id}/cancel", h.Cancel)
	})
}
