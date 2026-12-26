package portal

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strconv"

	"github.com/go-chi/chi/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// PaymentWay is a provider with which a customer can pay.
type PaymentWay struct {
	ID   int64
	Name string
}

// Payments lets customers pay their invoices with a provider.
type Payments interface {
	Ways(ctx context.Context, companyID int64) ([]PaymentWay, error)
	// Start returns the page of the provider on which the customer pays what is open. It is ErrNotTheirs when the
	// invoice is not one that the customer has been sent.
	Start(ctx context.Context, companyID, customerID, wayID, invoiceID int64) (string, error)
}

// ErrNotTheirs reports an invoice that the customer does not have.
var ErrNotTheirs = errors.New("portal: not an invoice of this customer")

// SetPayments connects the providers. Without them the portal shows invoices and no way to pay.
func (h *Handler) SetPayments(payments Payments) { h.payments = payments }

// payInvoice sends a customer to the page of the provider. While that page is open, asking again leads to the same one.
func (h *Handler) payInvoice(w http.ResponseWriter, r *http.Request) {
	const back = "/portal/app?view=invoices"
	user, company, customer, err := h.access(r, "CUSTOMER")
	if err != nil {
		shared.WriteError(w, err)
		return
	}
	id, _ := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	way, _ := strconv.ParseInt(r.PostFormValue("way"), 10, 64)
	page := ""
	if h.payments == nil {
		err = ErrNotTheirs
	} else {
		var ways []PaymentWay
		if ways, err = h.payments.Ways(r.Context(), company); err == nil {
			if !slices.ContainsFunc(ways, func(w PaymentWay) bool { return w.ID == way }) {
				err = shared.NewValidationError("", "Cara pembayaran ini tidak tersedia lagi; pilih yang lain / This way to pay is no longer available; choose another one")
			} else {
				page, err = h.payments.Start(r.Context(), company, customer, way, id)
			}
		}
	}
	switch {
	case errors.Is(err, ErrNotTheirs):
		shared.WriteHTTPError(w, http.StatusNotFound, "")
	case err != nil:
		slog.Error("start a payment from the portal", "company_id", company, "user_id", user, "invoice_id", id, "error", err)
		if sess := shared.SessionFromContext(r.Context()); sess != nil {
			sess.AddFlash(shared.FlashMessage{Kind: "error", Message: shared.UserMessage(err)})
		}
		http.Redirect(w, r, back, http.StatusSeeOther)
	default:
		http.Redirect(w, r, page, http.StatusSeeOther)
	}
}
