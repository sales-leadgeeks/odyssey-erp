package ar

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/odyssey-erp/odyssey-erp/internal/outbox"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// ReversePayment takes a payment back on a day. It accepts one that is reversed already.
type ReversePayment func(ctx context.Context, companyID, paymentID int64, day time.Time, reason string) error

// RegisterOutboxHandlers connects AR logic to shared outbox events.
// systemUserID is the worker system user (WORKER_SYSTEM_USER_ID) recorded as
// the creator of payments the worker registers.
func RegisterOutboxHandlers(dispatcher *outbox.Dispatcher, service *Service, systemUserID int64, reverse ReversePayment, logger *slog.Logger) {
	captured := func(ctx context.Context, event outbox.Event) error {
		return processPaymentCaptured(ctx, service, systemUserID, logger, event)
	}
	dispatcher.Register("payment.captured", captured)
	dispatcher.Register("payment.settled", captured)
	dispatcher.Register("payment.refunded", func(ctx context.Context, event outbox.Event) error {
		return processPaymentRefunded(ctx, service, reverse, event)
	})
	// What it means for the invoice is not in the event: a price reduction, a return, or a
	// part of the money that the customer paid twice.
	person := func(_ context.Context, event outbox.Event) error {
		return fmt.Errorf("ar: %s has to be entered by hand, as a credit note or a new payment: %w", event.EventType, outbox.ErrPermanent)
	}
	dispatcher.Register("payment.partially_refunded", person)
	dispatcher.Register("payment.disputed", person)
	// The state of the payment says it all.
	dispatcher.Ignore("payment.created", "payment.pending", "payment.authorized", "payment.expired", "payment.failed", "payment.cancelled", "payment.canceled")
}

// onlineNews is what an event says about a payment that a customer made with a provider.
type onlineNews struct {
	invoiceID        int64
	reference        string // the same for all events of one payment
	amount, currency string
	at               time.Time
	returns          int // how often the provider had taken money of this page back
}

// number is that of the payment in the books, one for each payment page: capture and
// settlement of the same one are one payment, a second page for the rest is another. So is a
// second attempt on the same page after the first was taken back.
func (n onlineNews) number() string {
	number := "PAY-ONL-" + n.reference
	if n.returns > 0 {
		number += "-" + strconv.Itoa(n.returns+1)
	}
	return number
}

// readOnlineNews reads the event of a payment. The first form names the invoice; events of
// earlier releases that are still waiting are the raw notice of the provider, whose order
// number, "inv-{invoice}-{time}", does.
func readOnlineNews(payload []byte) (onlineNews, error) {
	var event struct {
		Payment *struct {
			SourceType string    `json:"source_type"`
			SourceID   int64     `json:"source_id"`
			Reference  string    `json:"reference"`
			Amount     string    `json:"amount"`
			Currency   string    `json:"currency"`
			OccurredAt time.Time `json:"occurred_at"`
			Returns    int       `json:"returns"`
		} `json:"payment"`
		OrderID     string `json:"order_id"`
		GrossAmount any    `json:"gross_amount"`
		Currency    string `json:"currency"`
	}
	if err := json.Unmarshal(payload, &event); err != nil {
		return onlineNews{}, fmt.Errorf("ar: read payment event: %w: %w", err, outbox.ErrPermanent)
	}
	if p := event.Payment; p != nil {
		if p.SourceType != OnlineSource {
			return onlineNews{}, fmt.Errorf("ar: payment for a %q: %w", p.SourceType, outbox.ErrPermanent)
		}
		return onlineNews{invoiceID: p.SourceID, reference: p.Reference, amount: p.Amount, currency: p.Currency, at: p.OccurredAt, returns: p.Returns}, nil
	}
	parts := strings.Split(event.OrderID, "-")
	if len(parts) < 2 {
		return onlineNews{}, fmt.Errorf("ar: payment event names no invoice, order %q: %w", event.OrderID, outbox.ErrPermanent)
	}
	id, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil {
		return onlineNews{}, fmt.Errorf("ar: payment event names no invoice, order %q: %w", event.OrderID, outbox.ErrPermanent)
	}
	return onlineNews{invoiceID: id, reference: event.OrderID, amount: fmt.Sprint(event.GrossAmount), currency: event.Currency}, nil
}

// OnlineSource is what payment intents of the connectors call an invoice.
const OnlineSource = "ar_invoice"

// processPaymentRefunded takes back the payment whose money the customer has got back. What
// it settled is open again.
func processPaymentRefunded(ctx context.Context, service *Service, reverse ReversePayment, event outbox.Event) error {
	news, err := readOnlineNews(event.Payload)
	if err != nil {
		return err
	}
	if err := service.invoiceForCompany(ctx, event.CompanyID, news.invoiceID); errors.Is(err, ErrInvoiceNotFound) {
		return fmt.Errorf("ar: refund for invoice %d, not of company %d: %w", news.invoiceID, event.CompanyID, outbox.ErrPermanent)
	} else if err != nil {
		return err
	}
	id, err := service.repo.PaymentByNumber(ctx, news.number())
	if err != nil {
		return fmt.Errorf("ar: look for payment %s: %w", news.number(), err)
	}
	if id == 0 { // an earlier release numbered it after the invoice
		if id, err = service.repo.PaymentByNumber(ctx, fmt.Sprintf("PAY-ONL-%d", news.invoiceID)); err != nil {
			return fmt.Errorf("ar: look for an earlier payment of invoice %d: %w", news.invoiceID, err)
		}
	}
	if id == 0 {
		return fmt.Errorf("ar: refund of payment %s, which is not booked yet", news.number())
	}
	day := news.at
	if day.IsZero() {
		day = time.Now()
	}
	return reverse(ctx, event.CompanyID, id, day.In(time.Local), "Dana dikembalikan / Refunded: "+news.reference)
}

// processPaymentCaptured registers the payment an online payment event
// reports. It never acknowledges a failure: an event that can never succeed
// (invoice unknown or of another company than the event, no system user) is
// returned wrapped with outbox.ErrPermanent so the dispatcher parks it with
// its error; any other failure is returned as it is and retried.
func processPaymentCaptured(ctx context.Context, service *Service, systemUserID int64, logger *slog.Logger, event outbox.Event) error {
	if systemUserID <= 0 {
		return fmt.Errorf("ar: worker system user is not configured (WORKER_SYSTEM_USER_ID): %w", outbox.ErrPermanent)
	}
	news, err := readOnlineNews(event.Payload)
	if err != nil {
		return err
	}
	invoiceID, orderID := news.invoiceID, news.reference
	invoice, err := service.GetARInvoiceWithDetails(ctx, event.CompanyID, invoiceID)
	if errors.Is(err, ErrInvoiceNotFound) || (err == nil && invoice == nil) {
		return fmt.Errorf("ar: invoice %d not found for company %d: %w", invoiceID, event.CompanyID, outbox.ErrPermanent)
	}
	if err != nil {
		return fmt.Errorf("ar: load invoice %d: %w", invoiceID, err)
	}

	captured, err := news.captured(invoice.Currency)
	if err != nil {
		return fmt.Errorf("ar: payment %s: %w: %w", orderID, err, outbox.ErrPermanent)
	}
	number := news.number()
	recorded, err := service.repo.PaymentByNumber(ctx, number)
	if err != nil {
		return fmt.Errorf("ar: look for payment %s: %w", number, err)
	}
	if recorded != 0 {
		logger.Info("payment already registered", slog.String("number", number))
		return nil
	}
	if invoice.Balance <= 0 {
		// An earlier release booked the capture under the number of the invoice,
		// and for its whole balance. This is the settlement of the same money.
		earlier, err := service.repo.PaymentByNumber(ctx, fmt.Sprintf("PAY-ONL-%d", invoiceID))
		if err != nil {
			return fmt.Errorf("ar: look for an earlier payment of invoice %d: %w", invoiceID, err)
		}
		if earlier != 0 {
			logger.Info("payment already registered by an earlier release", slog.Int64("invoice_id", invoiceID))
			return nil
		}
		// Money has come in that no invoice waits for. Somebody has to decide
		// about it, so the event is kept with its error.
		return fmt.Errorf("ar: payment %s of %v for invoice %d, which has nothing open: %w", orderID, captured, invoiceID, outbox.ErrPermanent)
	}

	paidAt := news.at.In(time.Local)
	if news.at.IsZero() {
		paidAt = time.Now()
	}
	// What was paid beyond the balance stays on the customer's account.
	input := CreateARPaymentInput{
		Number:      number,
		Currency:    invoice.Currency,
		Amount:      captured,
		PaidAt:      paidAt,
		Method:      "online",
		Note:        fmt.Sprintf("Payment via Provider Ref: %s", orderID),
		CreatedBy:   systemUserID,
		Allocations: []PaymentAllocationInput{{ARInvoiceID: invoiceID, Amount: min(captured, invoice.Balance)}},
	}

	payment, err := service.RegisterARPayment(ctx, event.CompanyID, input)
	if errors.Is(err, ErrInvoiceNotFound) {
		return fmt.Errorf("ar: register payment for invoice %d of company %d: %v: %w", invoiceID, event.CompanyID, err, outbox.ErrPermanent)
	}
	if err != nil {
		return fmt.Errorf("failed to register AR payment: %w", err)
	}

	logger.Info("successfully registered AR payment", slog.Int64("payment_id", payment.ID))

	return nil
}

// captured returns the money the provider reports. An event without it, or in another
// currency than the invoice, is not guessed at.
func (n onlineNews) captured(currency string) (float64, error) {
	if n.currency != "" && currency != "" && !strings.EqualFold(n.currency, currency) {
		return 0, fmt.Errorf("paid in %s, the invoice is in %s", n.currency, currency)
	}
	amount, err := shared.ParseAmount(n.amount)
	if err != nil || amount <= 0 {
		return 0, errors.New("no captured amount in the event")
	}
	return amount, nil
}
