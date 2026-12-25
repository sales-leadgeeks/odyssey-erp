package ap

import (
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

func (h *Handler) showMatching(w http.ResponseWriter, r *http.Request) {
	h.matchingPage(w, r, nil, http.StatusOK)
}

// matchingPage shows what an invoice bills next to what was ordered and has come. After a
// problem it keeps what was typed.
func (h *Handler) matchingPage(w http.ResponseWriter, r *http.Request, problem error, status int) {
	id, _ := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	matching, err := h.service.Matching(r.Context(), sessionCompany(r), id)
	if errors.Is(err, ErrInvoiceNotFound) {
		shared.WriteHTTPError(w, http.StatusNotFound, "")
		return
	}
	if err != nil {
		h.logger.Error("load AP matching", slog.Int64("invoice_id", id), slog.Any("error", err))
		shared.WriteHTTPError(w, http.StatusInternalServerError, "")
		return
	}
	data := map[string]any{"Matching": matching, "Typed": r.PostForm, "Resolves": h.may(r, shared.PermProcurementP2PExceptionResolve), "Edits": h.may(r, "finance.ap.create"), "Posts": h.may(r, "finance.ap.post")}
	if problem != nil {
		data["Problem"] = shared.UserSafeMessage(problem)
	}
	h.render(w, r, "pages/ap/ap_matching.html", data, status)
}

// may reports whether the user has a permission, for what a page offers. The routes check
// again.
func (h *Handler) may(r *http.Request, permission string) bool {
	granted, err := h.rbac.Granted(r)
	if err != nil {
		return false
	}
	for _, p := range granted {
		if strings.EqualFold(p, permission) {
			return true
		}
	}
	return false
}

func (h *Handler) enterBill(w http.ResponseWriter, r *http.Request) {
	identity, ok := shared.IdentityFromContext(r.Context())
	if !ok {
		shared.WriteHTTPError(w, http.StatusForbidden, "")
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
		return
	}
	id, _ := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	in := BilledInvoice{CompanyID: identity.CompanyID, InvoiceID: id, UserID: identity.UserID, DocumentNumber: r.PostFormValue("document_number")}
	err := func() (err error) {
		if in.DueDate, err = shared.DayOr(r.PostFormValue("due_date"), time.Now().AddDate(0, 0, 30)); err != nil {
			return err
		}
		for _, text := range r.PostForm["line_id"] {
			line := BilledLine{}
			if line.ID, err = strconv.ParseInt(text, 10, 64); err != nil {
				return ErrBilledAmounts
			}
			for name, value := range map[string]*float64{"quantity": &line.Quantity, "unit_price": &line.UnitPrice, "tax_pct": &line.TaxPct} {
				read := shared.ParseAmount
				if name == "unit_price" {
					read = shared.ParseMoney
				}
				if *value, err = read(r.PostFormValue(name + ":" + text)); errors.Is(err, shared.ErrUnclearAmount) {
					return err
				} else if err != nil {
					return ErrBilledAmounts
				}
			}
			in.Lines = append(in.Lines, line)
		}
		_, err = h.service.EnterBill(r.Context(), in)
		return err
	}()
	page := "/finance/ap/matching/" + strconv.FormatInt(id, 10)
	if errors.Is(err, ErrMatchingPolicyNotFound) { // it is saved all the same
		h.redirectWithFlash(w, r, page, "warning", shared.UserSafeMessage(err))
		return
	}
	if err != nil {
		h.logger.Warn("enter AP bill", slog.Int64("invoice_id", id), slog.Any("error", err))
		h.matchingPage(w, r, err, http.StatusBadRequest)
		return
	}
	h.redirectWithFlash(w, r, page, "success", "Faktur disimpan dan dicocokkan / The invoice was saved and matched")
}

func (h *Handler) listMatchingPolicies(w http.ResponseWriter, r *http.Request) {
	h.policyPage(w, r, nil, http.StatusOK)
}

func (h *Handler) policyPage(w http.ResponseWriter, r *http.Request, problem error, status int) {
	policies, err := h.service.MatchingPolicies(r.Context(), sessionCompany(r))
	if err != nil {
		h.logger.Error("list AP matching policies", slog.Any("error", err))
		shared.WriteHTTPError(w, http.StatusInternalServerError, "")
		return
	}
	suppliers, err := h.service.Suppliers(r.Context(), sessionCompany(r))
	if err != nil {
		h.logger.Error("list suppliers for AP matching policies", slog.Any("error", err))
	}
	data := map[string]any{"Policies": policies, "Suppliers": suppliers, "Typed": r.PostForm, "Today": time.Now().Format(time.DateOnly), "Edits": h.may(r, shared.PermApprovalsPolicyAdmin)}
	if problem != nil {
		data["Problem"] = shared.UserSafeMessage(problem)
	}
	h.render(w, r, "pages/ap/ap_matching_policies.html", data, status)
}

func (h *Handler) addMatchingPolicy(w http.ResponseWriter, r *http.Request) {
	identity, ok := shared.IdentityFromContext(r.Context())
	if !ok {
		shared.WriteHTTPError(w, http.StatusForbidden, "")
		return
	}
	in := PolicyInput{CompanyID: identity.CompanyID, UserID: identity.UserID, Name: r.PostFormValue("name"), RequireReceipt: r.PostFormValue("require_receipt") != "", AutoPost: r.PostFormValue("auto_post") != ""}
	err := func() (err error) {
		if supplier, _ := strconv.ParseInt(r.PostFormValue("supplier_id"), 10, 64); supplier > 0 {
			in.SupplierID = &supplier
		}
		for name, value := range map[string]*float64{"quantity_pct": &in.QtyTolerancePct, "price_pct": &in.PriceTolerancePct, "tax_pct": &in.TaxTolerancePct} {
			if *value, err = shared.ParseAmount(r.PostFormValue(name)); err != nil {
				return ErrPolicyInput
			}
		}
		if in.TotalToleranceAmt, err = shared.ParseMoney(r.PostFormValue("total_amount")); errors.Is(err, shared.ErrUnclearAmount) {
			return err
		} else if err != nil {
			return ErrPolicyInput
		}
		if in.From, err = time.Parse(time.DateOnly, r.PostFormValue("from")); err != nil {
			return ErrPolicyInput
		}
		return h.service.AddMatchingPolicy(r.Context(), in)
	}()
	if err != nil {
		h.logger.Warn("add AP matching policy", slog.Any("error", err))
		h.policyPage(w, r, err, http.StatusBadRequest)
		return
	}
	h.redirectWithFlash(w, r, "/finance/ap/matching-policies", "success", "Kebijakan disimpan / The policy was saved")
}

func (h *Handler) endMatchingPolicy(w http.ResponseWriter, r *http.Request) {
	identity, ok := shared.IdentityFromContext(r.Context())
	if !ok {
		shared.WriteHTTPError(w, http.StatusForbidden, "")
		return
	}
	id, _ := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	// It still counts today: invoices of today have been matched by it.
	if err := h.service.EndMatchingPolicy(r.Context(), identity.CompanyID, identity.UserID, id, time.Now()); err != nil {
		h.logger.Warn("end AP matching policy", slog.Int64("id", id), slog.Any("error", err))
		h.redirectWithFlash(w, r, "/finance/ap/matching-policies", "error", shared.UserSafeMessage(err))
		return
	}
	h.redirectWithFlash(w, r, "/finance/ap/matching-policies", "success", "Kebijakan ini berlaku sampai hari ini / The policy counts until today")
}
