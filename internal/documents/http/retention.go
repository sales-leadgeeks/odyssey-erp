package documentshttp

import (
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/documents"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

const governancePath = "/documents/control/retention"

// governance shows what waits for a decision, the legal holds and the policies.
func (h *Handler) governance(w http.ResponseWriter, r *http.Request) {
	company := currentCompany(r)
	found, err := h.service.Governance(r.Context(), company, currentUser(r))
	if err != nil {
		h.refuse(w, r, err)
		return
	}
	classifications, err := h.service.ListClassifications(r.Context(), company)
	if err != nil {
		h.refuse(w, r, err)
		return
	}
	categories, err := h.service.ListCategories(r.Context(), company)
	if err != nil {
		h.refuse(w, r, err)
		return
	}
	h.render(w, r, "pages/documents/retention.html", "Retensi dan pemusnahan / Retention and disposal", map[string]any{
		"Governance": found, "Classifications": classifications, "Categories": categories, "Triggers": documents.Triggers, "NextYear": shared.BusinessToday().AddDate(1, 0, 0),
	})
}

func (h *Handler) governed(w http.ResponseWriter, r *http.Request, success string, err error) {
	if err != nil {
		h.redirectWithFlash(w, r, governancePath, "danger", shared.UserSafeMessage(err))
		return
	}
	h.redirectWithFlash(w, r, governancePath, "success", success)
}

func pathNumber(r *http.Request, name string) int64 { return parseInt64(chi.URLParam(r, name)) }

func (h *Handler) addPolicy(w http.ResponseWriter, r *http.Request) {
	days, _ := strconv.Atoi(r.PostFormValue("days"))
	err := h.service.AddPolicy(r.Context(), currentCompany(r), currentUser(r), documents.Policy{
		Code: r.PostFormValue("code"), Name: r.PostFormValue("name"), Description: r.PostFormValue("description"), From: r.PostFormValue("trigger"), Days: days,
		ClassificationID: parseInt64(r.PostFormValue("classification_id")), CategoryID: parseInt64(r.PostFormValue("category_id")),
	})
	h.governed(w, r, "Kebijakan ditambahkan / The policy was added", err)
}

func (h *Handler) stopPolicy(w http.ResponseWriter, r *http.Request) {
	h.governed(w, r, "Kebijakan dihentikan / The policy was stopped", h.service.StopPolicy(r.Context(), currentCompany(r), currentUser(r), pathNumber(r, "policyID")))
}

func (h *Handler) placeHold(w http.ResponseWriter, r *http.Request) {
	h.governed(w, r, "Penahanan berlaku / The hold is in force", h.service.PlaceHold(r.Context(), currentCompany(r), currentUser(r), r.PostFormValue("name"), r.PostFormValue("reason"), r.PostFormValue("scope"), r.PostFormValue("document_number")))
}

func (h *Handler) releaseHold(w http.ResponseWriter, r *http.Request) {
	h.governed(w, r, "Penahanan dilepas / The hold was released", h.service.ReleaseHold(r.Context(), currentCompany(r), currentUser(r), pathNumber(r, "holdID"), r.PostFormValue("reason")))
}

func (h *Handler) decideDisposal(w http.ResponseWriter, r *http.Request) {
	approve := r.PostFormValue("decision") == "approve"
	until, _ := time.Parse(time.DateOnly, r.PostFormValue("until"))
	success := "Versi tetap disimpan / The version is kept"
	if approve {
		success = "Pemusnahan disetujui; berkasnya dihapus malam ini / Disposal approved; the file is deleted tonight"
	}
	h.governed(w, r, success, h.service.Decide(r.Context(), currentCompany(r), currentUser(r), pathNumber(r, "requestID"), approve, r.PostFormValue("note"), until))
}

func (h *Handler) proposeDisposal(w http.ResponseWriter, r *http.Request) {
	path := "/documents/library/" + chi.URLParam(r, "id") + "/versions"
	version, ok := h.versionOfDocument(r)
	if !ok {
		http.NotFound(w, r)
		return
	}
	if err := h.service.Propose(r.Context(), currentCompany(r), currentUser(r), version.ID, r.PostFormValue("reason")); err != nil {
		h.redirectWithFlash(w, r, path, "danger", shared.UserSafeMessage(err))
		return
	}
	h.redirectWithFlash(w, r, path, "success", "Pemusnahan diusulkan; orang lain yang memutuskan / Disposal proposed; somebody else decides")
}
