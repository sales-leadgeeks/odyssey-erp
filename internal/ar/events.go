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

// RegisterOutboxHandlers connects AR logic to shared outbox events.
// systemUserID is the worker system user (WORKER_SYSTEM_USER_ID) recorded as
// the creator of payments the worker registers.
func RegisterOutboxHandlers(dispatcher *outbox.Dispatcher, service *Service, systemUserID int64, logger *slog.Logger) {
	handler := func(ctx context.Context, event outbox.Event) error {
		return processPaymentCaptured(ctx, service, systemUserID, logger, event)
	}

	dispatcher.Register("payment.captured", handler)
	dispatcher.Register("payment.settled", handler)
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
	logger.Info("processing payment confirmation event",
		slog.String("event_type", event.EventType),
		slog.String("correlation_id", event.CorrelationID.String()),
	)

	// Since the original CorrelationID (OrderID) might not be a valid UUID, the inbox processor
	// generated a random UUID for event.CorrelationID and stored the raw payload in event.Payload.
	// In the real system we need the PaymentIntent ProviderReference which matches the webhook OrderID.

	var payloadMap map[string]any
	if err := json.Unmarshal([]byte(event.Payload), &payloadMap); err != nil {
		return fmt.Errorf("failed to unmarshal payment payload: %w", err)
	}

	// Midtrans webhook contains "order_id"
	var orderID string
	if oid, ok := payloadMap["order_id"].(string); ok {
		orderID = oid
	} else {
		// Stripe webhook contains "id" or inside data.object
		return fmt.Errorf("could not extract order_id from payload")
	}

	// The orderID in Midtrans is formatted as "inv-{invoiceID}-{timestamp}"
	parts := strings.Split(orderID, "-")
	if len(parts) < 2 {
		return fmt.Errorf("invalid order_id format: %s", orderID)
	}

	invoiceID, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil {
		return fmt.Errorf("failed to parse invoice ID from order_id: %w", err)
	}

	invoice, err := service.GetARInvoiceWithDetails(ctx, event.CompanyID, invoiceID)
	if errors.Is(err, ErrInvoiceNotFound) || (err == nil && invoice == nil) {
		return fmt.Errorf("ar: invoice %d not found for company %d: %w", invoiceID, event.CompanyID, outbox.ErrPermanent)
	}
	if err != nil {
		return fmt.Errorf("ar: load invoice %d: %w", invoiceID, err)
	}

	captured, err := capturedAmount(payloadMap, invoice.Currency)
	if err != nil {
		return fmt.Errorf("ar: payment %s: %w: %w", orderID, err, outbox.ErrPermanent)
	}
	// One number for each checkout: capture and settlement of the same one are
	// one payment, a second checkout for the rest of the invoice is another.
	number := "PAY-ONL-" + orderID
	recorded, err := service.repo.PaymentExists(ctx, number)
	if err != nil {
		return fmt.Errorf("ar: look for payment %s: %w", number, err)
	}
	if recorded {
		logger.Info("payment already registered", slog.String("number", number))
		return nil
	}
	if invoice.Balance <= 0 {
		// An earlier release booked the capture under the number of the invoice,
		// and for its whole balance. This is the settlement of the same money.
		earlier, err := service.repo.PaymentExists(ctx, fmt.Sprintf("PAY-ONL-%d", invoiceID))
		if err != nil {
			return fmt.Errorf("ar: look for an earlier payment of invoice %d: %w", invoiceID, err)
		}
		if earlier {
			logger.Info("payment already registered by an earlier release", slog.Int64("invoice_id", invoiceID))
			return nil
		}
		// Money has come in that no invoice waits for. Somebody has to decide
		// about it, so the event is kept with its error.
		return fmt.Errorf("ar: payment %s of %v for invoice %d, which has nothing open: %w", orderID, captured, invoiceID, outbox.ErrPermanent)
	}

	// What was paid beyond the balance stays on the customer's account.
	input := CreateARPaymentInput{
		Number:      number,
		Currency:    invoice.Currency,
		Amount:      captured,
		PaidAt:      time.Now(),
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

// capturedAmount returns the money the provider reports. An event without it,
// or in another currency than the invoice, is not guessed at.
func capturedAmount(payload map[string]any, currency string) (float64, error) {
	if paid, ok := payload["currency"].(string); ok && paid != "" && currency != "" && !strings.EqualFold(paid, currency) {
		return 0, fmt.Errorf("paid in %s, the invoice is in %s", paid, currency)
	}
	var amount float64
	var err error
	switch value := payload["gross_amount"].(type) {
	case string:
		amount, err = shared.ParseAmount(value)
	case float64:
		amount = value
	}
	if err != nil || amount <= 0 {
		return 0, errors.New("no captured amount in the event")
	}
	return amount, nil
}
