package ar

import (
	"context"
	"errors"
	"fmt"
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
	return capturedEvent(companyID, orderID, `"1000.00"`)
}

func capturedEvent(companyID int64, orderID, amount string) outbox.Event {
	return outbox.Event{ID: 11, CompanyID: companyID, EventType: "payment.captured", Payload: []byte(`{"order_id":"` + orderID + `","gross_amount":` + amount + `,"currency":"IDR"}`)}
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
			err := processPaymentCaptured(context.Background(), NewService(repo), tc.systemUserID, OnlineBooks{}, slog.New(slog.NewTextHandler(io.Discard, nil)), tc.event)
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

	err := processPaymentCaptured(context.Background(), NewService(repo), 42, OnlineBooks{}, slog.New(slog.NewTextHandler(io.Discard, nil)), paymentEvent(1, "inv-1-1700000000"))
	require.ErrorIs(t, err, dbErr, "the database error must reach the dispatcher")
	require.NotErrorIs(t, err, outbox.ErrPermanent, "a transient error must stay retryable")
	require.Empty(t, repo.payments)
}

func TestProcessPaymentCapturedRecordsPaymentAsSystemUser(t *testing.T) {
	repo := paymentEventFixture()

	err := processPaymentCaptured(context.Background(), NewService(repo), 42, OnlineBooks{}, slog.New(slog.NewTextHandler(io.Discard, nil)), paymentEvent(1, "inv-1-1700000000"))
	require.NoError(t, err)
	require.Len(t, repo.payments, 1)
	for _, p := range repo.payments {
		require.Equal(t, int64(42), p.CreatedBy, "the payment is recorded as the worker system user")
		require.Equal(t, 1000.0, p.Amount)
	}
}

// TestOnlinePaymentsRecordWhatWasCaptured: the provider's amount counts, not the
// balance, and each checkout counts once.
func TestOnlinePaymentsRecordWhatWasCaptured(t *testing.T) {
	repo := paymentEventFixture()
	service, logger := NewService(repo), slog.New(slog.DiscardHandler)
	var told []string
	books := OnlineBooks{Tell: func(_ context.Context, companyID, startedID int64, kind, details string) error {
		told = append(told, fmt.Sprint(companyID, " ", startedID, " ", kind, " ", details))
		return nil
	}}
	process := func(event outbox.Event) error {
		return processPaymentCaptured(context.Background(), service, 42, books, logger, event)
	}
	require.NoError(t, process(capturedEvent(1, "inv-1-1", `"400.00"`)))
	require.NoError(t, process(capturedEvent(1, "inv-1-1", `"400.00"`)), "captured and settled")
	require.Len(t, repo.payments, 1)
	require.NoError(t, process(capturedEvent(1, "inv-1-2", `700`)), "the rest, and 100 too much")
	require.Len(t, repo.payments, 2)
	require.Equal(t, 700.0, repo.payments[2].Amount)
	require.Equal(t, 600.0, repo.allocations[2][0].Amount)

	for name, event := range map[string]outbox.Event{
		"no amount":        capturedEvent(1, "inv-1-4", `null`),
		"no number":        capturedEvent(1, "inv-1-4", `"NaN"`),
		"another currency": {CompanyID: 1, Payload: []byte(`{"order_id":"inv-1-4","gross_amount":"5","currency":"USD"}`)},
	} {
		require.ErrorIs(t, process(event), outbox.ErrPermanent, name)
	}
	require.Len(t, repo.payments, 2)

	// Nothing is open any more: the money goes to the customer's account, and somebody is told.
	event := capturedEvent(1, "inv-1-3", `"5.00"`)
	event.AggregateType, event.AggregateID = "PaymentIntent", 77
	require.NoError(t, process(event))
	require.Len(t, repo.payments, 3)
	require.Empty(t, repo.allocations[3])
	require.Len(t, told, 1)
	require.Contains(t, told[0], "1 77 NOTHING_OWED 5.00")
	require.NoError(t, process(event))
	require.Len(t, repo.payments, 3)
}
