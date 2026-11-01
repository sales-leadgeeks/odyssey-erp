package ar

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/outbox"
)

// paymentEventFixture is a POSTED invoice (id 1, total 1000) of customer 5 in
// company 1 and a payment.captured event naming it.
func paymentEventFixture() *memoryARRepo {
	repo := newMemoryARRepo()
	repo.customerCompany = map[int64]int64{5: 1}
	repo.invoices[1] = &ARInvoice{ID: 1, Number: "INV-1", CustomerID: 5, Currency: "IDR", Total: 1000, Status: ARStatusPosted}
	return repo
}

func paymentEvent(companyID int64, orderID string) outbox.Event {
	return outbox.Event{ID: 11, CompanyID: companyID, EventType: "payment.captured", Payload: []byte(`{"order_id":"` + orderID + `"}`)}
}

func TestProcessPaymentCapturedPermanentFailures(t *testing.T) {
	tests := []struct {
		name         string
		systemUserID int64
		event        outbox.Event
	}{
		{name: "invoice of another company", systemUserID: 42, event: paymentEvent(2, "inv-1-1700000000")},
		{name: "unknown invoice", systemUserID: 42, event: paymentEvent(1, "inv-999-1700000000")},
		{name: "system user not configured", systemUserID: 0, event: paymentEvent(1, "inv-1-1700000000")},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			repo := paymentEventFixture()
			err := processPaymentCaptured(context.Background(), NewService(repo), tc.systemUserID, slog.New(slog.NewTextHandler(io.Discard, nil)), tc.event)
			require.Error(t, err, "a failed payment event must never be acknowledged")
			require.ErrorIs(t, err, outbox.ErrPermanent)
			require.Empty(t, repo.payments, "no payment may be recorded")
		})
	}
}

func TestProcessPaymentCapturedTransientErrorIsRetryable(t *testing.T) {
	repo := paymentEventFixture()
	dbErr := errors.New("connection reset by peer")
	repo.failWith = dbErr

	err := processPaymentCaptured(context.Background(), NewService(repo), 42, slog.New(slog.NewTextHandler(io.Discard, nil)), paymentEvent(1, "inv-1-1700000000"))
	require.ErrorIs(t, err, dbErr, "the database error must reach the dispatcher")
	require.NotErrorIs(t, err, outbox.ErrPermanent, "a transient error must stay retryable")
	require.Empty(t, repo.payments)
}

func TestProcessPaymentCapturedRecordsPaymentAsSystemUser(t *testing.T) {
	repo := paymentEventFixture()

	err := processPaymentCaptured(context.Background(), NewService(repo), 42, slog.New(slog.NewTextHandler(io.Discard, nil)), paymentEvent(1, "inv-1-1700000000"))
	require.NoError(t, err)
	require.Len(t, repo.payments, 1)
	for _, p := range repo.payments {
		require.Equal(t, int64(42), p.CreatedBy, "the payment is recorded as the worker system user")
		require.Equal(t, 1000.0, p.Amount)
	}
}
