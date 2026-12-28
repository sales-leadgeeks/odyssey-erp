package products

import "github.com/go-chi/chi/v5"

func (h *Handler) MountRoutes(r chi.Router) {
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAny("master.view"))
		r.Get("/", h.List)
		r.Get("/{id}", h.Show)
	})
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAll("master.edit"))
		r.Get("/new", h.Form)
		r.Post("/", h.Create)
		r.Get("/{id}/edit", h.EditForm)
		r.Post("/{id}/edit", h.Update)
		r.Post("/{id}/delete", h.Delete)
		if h.pool != nil {
			r.Post("/{id}/units", h.changeUnits("Satuan ditambahkan / The unit was added", false, addUnit))
			r.Post("/{id}/units/{unit}", h.changeUnits("Perubahan disimpan / The change was saved", false, saveUnit))
			r.Post("/{id}/units/{unit}/barcode", h.changeUnits("Barcode disimpan / The barcode was saved", true, saveBarcode))
			r.Post("/{id}/units/{unit}/remove", h.changeUnits("Satuan dihapus / The unit was removed", false, removeUnit))
		}
	})
}
