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

// OnlineBooks does what events say about payments that are in the books already.
type OnlineBooks struct {
	// Reverse takes a payment back on a day: the money never came to stay.
	Reverse func(ctx context.Context, companyID, paymentID int64, day time.Time, reason string) error
	// Refund books money that the provider has given back, once for each name of a refund.
	Refund func(ctx context.Context, companyID, paymentID int64, name, amount string, day time.Time, note string) error
	// RefundFailed takes such a refund back.
	RefundFailed func(ctx context.Context, companyID, paymentID int64, name, note string) error
	// Tell shows people something about a payment that was started here.
	Tell func(ctx context.Context, companyID, startedID int64, kind, details string) error
}

// NothingOwed is what people are told when a customer pays an invoice that has nothing open.
const NothingOwed = "NOTHING_OWED"

// RegisterOutboxHandlers registers receivables event handlers with the dispatcher.
// systemUserID is recorded as the user who registers online payments; a value
// of zero makes the handler refuse the payment.
func RegisterOutboxHandlers(dispatcher *outbox.Dispatcher, service *Service, systemUserID int64, books OnlineBooks, logger *slog.Logger) {
	captured := func(ctx context.Context, event outbox.Event) error {
		return processPaymentCaptured(ctx, service, systemUserID, books, logger, event)
	}
	dispatcher.Register("payment.captured", captured)
	dispatcher.Register("payment.settled", captured)
	refunded := func(ctx context.Context, event outbox.Event) error {
		return processPaymentRefunded(ctx, service, books, event)
	}
	dispatcher.Register("payment.refunded", refunded)
	dispatcher.Register("payment.partially_refunded", refunded)
	dispatcher.Register("payment.refund_failed", refunded)
	// The state of the payment says it all. People are told of a dispute by the connectors.
	dispatcher.Ignore("payment.created", "payment.pending", "payment.authorized", "payment.expired", "payment.failed", "payment.cancelled", "payment.canceled", "payment.disputed", "payment.dispute_closed")
}

// onlineNews is what an event says about a payment that a customer made with a provider.
type onlineNews struct {
	invoiceID        int64
	reference        string // the same for all events of one payment
	refund           string // the name of a refund, if it has one
	raw              bool   // the notice of the provider itself: its amount is that of the payment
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
			RefundID   string    `json:"refund_id"`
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
		return onlineNews{invoiceID: p.SourceID, refund: p.RefundID, reference: p.Reference, amount: p.Amount, currency: p.Currency, at: p.OccurredAt, returns: p.Returns}, nil
	}
	parts := strings.Split(event.OrderID, "-")
	if len(parts) < 2 {
		return onlineNews{}, fmt.Errorf("ar: payment event names no invoice, order %q: %w", event.OrderID, outbox.ErrPermanent)
	}
	id, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil {
		return onlineNews{}, fmt.Errorf("ar: payment event names no invoice, order %q: %w", event.OrderID, outbox.ErrPermanent)
	}
	return onlineNews{invoiceID: id, reference: event.OrderID, amount: fmt.Sprint(event.GrossAmount), currency: event.Currency, raw: true}, nil
}

// OnlineSource is what payment intents of the connectors call an invoice.
const OnlineSource = "ar_invoice"

// processPaymentRefunded books money that the customer has got back, or has not got after all. What it settled is
// open again.
func processPaymentRefunded(ctx context.Context, service *Service, books OnlineBooks, event outbox.Event) error {
	news, err := readOnlineNews(event.Payload)
	if err != nil {
		return err
	}
	invoice, err := service.GetARInvoiceWithDetails(ctx, event.CompanyID, news.invoiceID)
	if errors.Is(err, ErrInvoiceNotFound) || (err == nil && invoice == nil) {
		return fmt.Errorf("ar: refund for invoice %d, not of company %d: %w", news.invoiceID, event.CompanyID, outbox.ErrPermanent)
	} else if err != nil {
		return err
	}
	id, err := service.repo.PaymentByNumber(ctx, event.CompanyID, news.number())
	if err != nil {
		return fmt.Errorf("ar: look for payment %s: %w", news.number(), err)
	}
	if id == 0 { // an earlier release numbered it after the invoice
		if id, err = service.repo.PaymentByNumber(ctx, event.CompanyID, fmt.Sprintf("PAY-ONL-%d", news.invoiceID)); err != nil {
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
	day = day.In(time.Local)
	switch {
	case event.EventType == "payment.refund_failed":
		return books.RefundFailed(ctx, event.CompanyID, id, news.refund, "Pengembalian dana gagal / The refund failed: "+news.refund)
	case news.refund == "" && event.EventType == "payment.refunded":
		return books.Reverse(ctx, event.CompanyID, id, day, "Dana dikembalikan / Refunded: "+news.reference)
	case news.raw:
		return fmt.Errorf("ar: the notice of %s does not say how much was refunded: %w", news.reference, outbox.ErrPermanent)
	case news.refund == "": // of an earlier release
		news.refund = "event-" + strconv.FormatInt(event.ID, 10)
	}
	if _, err := news.captured(invoice.Currency); err != nil && news.amount != "" { // or all that is left
		return fmt.Errorf("ar: refund %s: %w: %w", news.refund, err, outbox.ErrPermanent)
	}
	return books.Refund(ctx, event.CompanyID, id, news.refund, news.amount, day, "Dana dikembalikan / Refunded: "+news.refund)
}

// processPaymentCaptured registers the payment an online payment event
// reports. It never acknowledges a failure: an event that can never succeed
// (invoice unknown or of another company than the event, no system user) is
// returned wrapped with outbox.ErrPermanent so the dispatcher parks it with
// its error; any other failure is returned as it is and retried.
func processPaymentCaptured(ctx context.Context, service *Service, systemUserID int64, books OnlineBooks, logger *slog.Logger, event outbox.Event) error {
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
	recorded, err := service.repo.PaymentByNumber(ctx, event.CompanyID, number)
	if err != nil {
		return fmt.Errorf("ar: look for payment %s: %w", number, err)
	}
	if recorded != 0 {
		logger.Info("payment already registered", slog.String("number", number))
		return nil
	}
	owed := invoice.Status == ARStatusPosted && invoice.Balance > 0
	if !owed {
		// An earlier release booked the capture under the number of the invoice,
		// and for its whole balance. This is the settlement of the same money.
		earlier, err := service.repo.PaymentByNumber(ctx, event.CompanyID, fmt.Sprintf("PAY-ONL-%d", invoiceID))
		if err != nil {
			return fmt.Errorf("ar: look for an earlier payment of invoice %d: %w", invoiceID, err)
		}
		if earlier != 0 {
			logger.Info("payment already registered by an earlier release", slog.Int64("invoice_id", invoiceID))
			return nil
		}
		// Somebody has to decide about it. Told before it is booked: the other way round, they would never
		// hear of it if this stops in between.
		if event.AggregateType == "PaymentIntent" { // or it is of an early release
			if err := books.Tell(ctx, event.CompanyID, event.AggregateID, NothingOwed, fmt.Sprintf("%s %s, invoice %s is %s", news.amount, invoice.Currency, invoice.Number, invoice.Status)); err != nil {
				return fmt.Errorf("ar: tell about payment %s: %w", orderID, err)
			}
		}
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
		OnAccountOf: invoiceID,
	}
	if owed {
		input.OnAccountOf, input.Allocations = 0, []PaymentAllocationInput{{ARInvoiceID: invoiceID, Amount: min(captured, invoice.Balance)}}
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
