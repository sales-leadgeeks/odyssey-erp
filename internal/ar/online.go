package ar

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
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
}

// OnlinePayments lets customers pay invoices with a provider.
type OnlinePayments interface {
	Ways(ctx context.Context, companyID int64) ([]PaymentWay, error)
	Of(ctx context.Context, companyID, invoiceID int64) ([]OnlinePayment, error)
	// Start returns the page on which the customer pays what is open.
	Start(ctx context.Context, companyID, wayID int64, invoice *ARInvoiceWithDetails) (string, error)
	// Refund asks the provider to give money back; no amount means all that is left.
	Refund(ctx context.Context, companyID, invoiceID, paymentID, actorID int64, amount, reason string) error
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
		return h.online.Refund(r.Context(), companyID, invoice.ID, payment, userID, amount, reason)
	})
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
