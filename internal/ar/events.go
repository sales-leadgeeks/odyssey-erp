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

	if invoice.Balance <= 0 {
		logger.Info("invoice already paid", slog.Int64("invoice_id", invoiceID))
		return nil
	}

	input := CreateARPaymentInput{
		// The provider reference is stable for a retry. A deterministic number
		// gives the database unique constraint a second line of defence after
		// inbox/outbox deduplication and avoids time-based duplicate payments.
		Number:    fmt.Sprintf("PAY-ONL-%d", invoiceID),
		Currency:  invoice.Currency,
		Amount:    invoice.Balance,
		PaidAt:    time.Now(),
		Method:    "online",
		Note:      fmt.Sprintf("Payment via Provider Ref: %s", orderID),
		CreatedBy: systemUserID,
		Allocations: []PaymentAllocationInput{
			{
				ARInvoiceID: invoiceID,
				Amount:      invoice.Balance,
			},
		},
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
