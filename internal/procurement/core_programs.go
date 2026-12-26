package procurement

import (
	"github.com/go-chi/chi/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// ServePrograms sets what answers programs in v0.10-core.
func (h *Handler) ServePrograms(sourcing *SourcingService, contracts *ContractService, scorecards *ScorecardService) {
	h.sourcing, h.contracts, h.scorecards = sourcing, contracts, scorecards
}

// mountForPrograms serves requests for quotation, contracts and scorecards as v0.10-core was released with them: forms
// in, JSON out, and no page. Together with contracts_*.go, scorecards_service.go, sourcing_handler.go and
// sourcing_compare.go it goes when that release does.
func (h *Handler) mountForPrograms(r chi.Router) {
	r.Group(func(r chi.Router) { // it is kept, for whoever awards later
		r.Use(h.rbac.RequireAny(shared.PermProcurementRFQManage, shared.PermProcurementRFQAward))
		r.Post("/rfqs/{id}/comparison", h.compareRFQ)
	})
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAll(shared.PermProcurementRFQManage))
		r.Post("/rfqs", h.createRFQ)
		r.Post("/rfqs/{id}/issue", h.issueRFQ)
		r.Post("/rfqs/{id}/close", h.closeRFQ)
		r.Post("/rfq-bids", h.createBid)
		r.Post("/rfq-bids/{id}/submit", h.submitBid)
	})
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAll(shared.PermProcurementRFQAward))
		r.Post("/rfq-awards", h.createAward)
		r.Post("/rfq-awards/{id}/submit", h.submitAward)
	})

	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAny(shared.PermProcurementContractView))
		r.Get("/contracts", h.listContracts)
		r.Get("/contracts/{id}", h.getContract)
	})
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAll("procurement.contract.create"))
		r.Post("/contracts", h.createContract)
	})
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAll("procurement.contract.approve"))
		r.Post("/contracts/{id}/approve", h.approveContract)
		r.Post("/contracts/{id}/reject", h.rejectContract)
		r.Post("/contracts/{id}/terminate", h.terminateContract)
	})

	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAny("procurement.supplier_rating.view"))
		r.Get("/scorecards/{id}", h.getScorecard)
	})
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAll("procurement.supplier_rating.create"))
		r.Post("/scorecards", h.createScorecard)
	})
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAll("procurement.supplier_rating.publish"))
		r.Post("/scorecards/{id}/publish", h.publishScorecard)
	})

	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAny("procurement.variance.view"))
		r.Get("/variances", h.listPendingVariances)
	})
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAll("procurement.variance.approve"))
		r.Post("/variances", h.createPOVariance)
		r.Post("/variances/{id}/approve", h.approvePOVariance)
	})
}
