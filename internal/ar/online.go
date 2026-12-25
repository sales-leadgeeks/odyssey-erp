package ar

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// What the actions on online payments refuse.
var (
	errNoProvider   = errors.New("ar: no payment provider chosen")
	errNothingOwed  = errors.New("ar: nothing is owed")
	errRefundReason = errors.New("ar: refund without a reason")
	errRefundAmount = errors.New("ar: refund amount is not positive")
)

func init() {
	for err, message := range map[error]string{
		errNoProvider:   "Pilih penyedia pembayaran / Choose a payment provider",
		errNothingOwed:  "Tidak ada yang harus dibayar untuk faktur ini / Nothing is owed on this invoice",
		errRefundReason: "Tulis alasannya / Give a reason",
		errRefundAmount: "Jumlah harus lebih dari nol / The amount has to be more than zero",
	} {
		shared.RegisterUserSafeMessage(err, message)
	}
}

// PaymentWay is a connection to a provider with which customers can pay.
type PaymentWay struct {
	ID   int64
	Name string
}

// OnlinePayment is a payment that was started with a provider for an invoice.
type OnlinePayment struct {
	ID         int64
	Provider   string
	Reference  string
	Status     string
	URL        string // while it can still be paid
	Currency   string
	Amount     float64
	Refunded   float64 // or on its way back
	StartedAt  time.Time
	Refundable bool
	Left       string // what can be refunded, as somebody would type it
	RefundKey  string // of the form that refunds it
}

// OnlineIssue is something about an online payment that waits for a person.
type OnlineIssue struct {
	ID        int64
	Kind      string
	Provider  string
	Reference string
	InvoiceID int64 // zero for a payment that was not started here
	Details   string
	Lines     []string // of the details
	Since     time.Time
	Again     bool // booking it can be tried again
}

// OnlinePayments lets customers pay invoices with a provider.
type OnlinePayments interface {
	Ways(ctx context.Context, companyID int64) ([]PaymentWay, error)
	Of(ctx context.Context, companyID, invoiceID int64) ([]OnlinePayment, error)
	// Start returns the page on which the customer pays what is open.
	Start(ctx context.Context, companyID, wayID int64, invoice *ARInvoiceWithDetails) (string, error)
	// Refund asks the provider to give money back, once for each key; no amount means all that is left.
	Refund(ctx context.Context, companyID, invoiceID, paymentID, actorID int64, key, amount, reason string) error
	// Issues are those that are open.
	Issues(ctx context.Context, companyID int64) (issues []OnlineIssue, more bool, err error)
	// Settle closes an issue that a person has dealt with, and Again books what could not be booked. seen is what the
	// person has read about it.
	Settle(ctx context.Context, companyID, issueID, actorID int64, seen, note string) error
	Again(ctx context.Context, companyID, issueID, actorID int64, seen string) error
}

// onlineData returns what the page of an invoice says about payments with a provider.
func (h *Handler) onlineData(ctx context.Context, companyID int64, invoice *ARInvoiceWithDetails) map[string]any {
	if h.online == nil {
		return nil
	}
	payments, err := h.online.Of(ctx, companyID, invoice.ID)
	if err != nil {
		h.logger.Error("list online payments", slog.Int64("invoice_id", invoice.ID), slog.Any("error", err))
		return nil
	}
	var ways []PaymentWay
	if invoice.Status == ARStatusPosted && invoice.Balance > 0 {
		if ways, err = h.online.Ways(ctx, companyID); err != nil {
			h.logger.Error("list payment connections", slog.Any("error", err))
		}
	}
	if len(payments)+len(ways) == 0 {
		return nil
	}
	return map[string]any{"Payments": payments, "Ways": ways}
}

// initiateOnlinePayment makes the page on which a customer pays an invoice. The link is on
// the invoice, to be sent to the customer.
func (h *Handler) initiateOnlinePayment(w http.ResponseWriter, r *http.Request) {
	h.withInvoice(w, r, "Tautan pembayaran sudah siap di bagian Pembayaran online / The payment link is ready under Online payments", func(invoice *ARInvoiceWithDetails, companyID, _ int64) error {
		way, _ := strconv.ParseInt(r.PostFormValue("connection_id"), 10, 64)
		if way <= 0 {
			return errNoProvider
		}
		if invoice.Status != ARStatusPosted || invoice.Balance <= 0 {
			return errNothingOwed
		}
		_, err := h.online.Start(r.Context(), companyID, way, invoice)
		return err
	})
}

func (h *Handler) refundOnlinePayment(w http.ResponseWriter, r *http.Request) {
	h.withInvoice(w, r, "Pengembalian dana diminta; faktur berubah setelah penyedia mengonfirmasi / Refund requested; the invoice changes when the provider confirms it", func(invoice *ARInvoiceWithDetails, companyID, userID int64) error {
		payment, _ := strconv.ParseInt(chi.URLParam(r, "paymentID"), 10, 64)
		reason := strings.TrimSpace(r.PostFormValue("reason"))
		if reason == "" {
			return errRefundReason
		}
		amount := strings.TrimSpace(r.PostFormValue("amount"))
		if amount != "" {
			value, err := shared.ParseMoney(amount)
			if errors.Is(err, shared.ErrUnclearAmount) {
				return err
			}
			if err != nil || value <= 0 {
				return errRefundAmount
			}
			amount = strconv.FormatFloat(value, 'f', 2, 64)
		}
		return h.online.Refund(r.Context(), companyID, invoice.ID, payment, userID, r.PostFormValue("refund_key"), amount, reason)
	})
}

// showOnlineIssues lists what waits for a person.
func (h *Handler) showOnlineIssues(w http.ResponseWriter, r *http.Request) {
	ident, ok := identity(r)
	if !ok {
		unauthorized(w)
		return
	}
	if h.online == nil {
		shared.WriteHTTPError(w, http.StatusNotFound, "")
		return
	}
	issues, more, err := h.online.Issues(r.Context(), ident.CompanyID)
	if err != nil {
		h.logger.Error("list issues of online payments", slog.Any("error", err))
		shared.WriteHTTPError(w, http.StatusInternalServerError, "")
		return
	}
	granted, err := h.rbac.Granted(r)
	if err != nil {
		h.logger.Error("permissions for online payments", slog.Any("error", err))
	}
	h.render(w, r, "pages/ar/online_payments.html", map[string]any{"Issues": issues, "More": more, "Edits": slices.Contains(granted, shared.PermFinanceAREdit)}, http.StatusOK)
}

// onIssue runs an action on an issue of the company and returns to the list.
func (h *Handler) onIssue(done string, act func(r *http.Request, companyID, issueID, userID int64) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ident, ok := identity(r)
		if !ok {
			unauthorized(w)
			return
		}
		id, _ := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
		if h.online == nil {
			shared.WriteHTTPError(w, http.StatusNotFound, "")
			return
		}
		err := act(r, ident.CompanyID, id, ident.UserID)
		if errors.Is(err, ErrNotFound) {
			shared.WriteHTTPError(w, http.StatusNotFound, "")
			return
		}
		if err != nil {
			h.logger.Warn("issue of an online payment", slog.Int64("issue_id", id), slog.Any("error", err))
			h.redirectWithFlash(w, r, "/finance/ar/online-payments", "error", shared.UserSafeMessage(err))
			return
		}
		h.redirectWithFlash(w, r, "/finance/ar/online-payments", "success", done)
	}
}

// withInvoice runs an action on an invoice of the company and returns to its page.
func (h *Handler) withInvoice(w http.ResponseWriter, r *http.Request, done string, act func(invoice *ARInvoiceWithDetails, companyID, userID int64) error) {
	ident, ok := identity(r)
	if !ok {
		unauthorized(w)
		return
	}
	id, _ := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	invoice, err := h.service.GetARInvoiceWithDetails(r.Context(), ident.CompanyID, id)
	if err != nil || invoice == nil || h.online == nil {
		shared.WriteHTTPError(w, http.StatusNotFound, "")
		return
	}
	page := fmt.Sprintf("/finance/ar/invoices/%d", id)
	if err := act(invoice, ident.CompanyID, ident.UserID); err != nil {
		h.logger.Warn("online payment", slog.Int64("invoice_id", id), slog.Any("error", err))
		h.redirectWithFlash(w, r, page, "error", shared.UserSafeMessage(err))
		return
	}
	h.redirectWithFlash(w, r, page, "success", done)
}
