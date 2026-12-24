package pos

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

type memoryRepo struct {
	hardwareCompany int64
	hardwareErr     error
}

func (r *memoryRepo) CreatePOSHardware(_ context.Context, companyID int64, h POSHardware) (POSHardware, error) {
	r.hardwareCompany = companyID
	return h, r.hardwareErr
}
func (r *memoryRepo) CreateLoyaltyMember(_ context.Context, m LoyaltyMember) (LoyaltyMember, error) {
	return m, nil
}
func (r *memoryRepo) CreateGiftCard(_ context.Context, g GiftCard) (GiftCard, error) { return g, nil }

func TestLineTaxRoundsHalfUp(t *testing.T) {
	for _, tc := range []struct{ net, rate, want int64 }{{10000, 1100, 1100}, {5, 1000, 1}, {4, 1000, 0}, {333, 1150, 38}, {100, 0, 0}} {
		require.Equal(t, tc.want, lineTax(tc.net, tc.rate), "%d at %d", tc.net, tc.rate)
	}
}

func TestTicketJSONSerialization(t *testing.T) {
	// Test snake_case parsing
	snakeJSON := `{"session_id": 42, "currency": "IDR", "lines": [{"product_id": 10, "quantity": 2, "unit_price_cents": 5000, "discount_cents": 500, "tax_cents": 100}]}`
	var tkt1 Ticket
	err := json.Unmarshal([]byte(snakeJSON), &tkt1)
	require.NoError(t, err)
	require.Equal(t, int64(42), tkt1.SessionID)
	require.Equal(t, "IDR", tkt1.Currency)
	require.Len(t, tkt1.Lines, 1)
	require.Equal(t, int64(10), tkt1.Lines[0].ProductID)
	require.Equal(t, int64(2), tkt1.Lines[0].Quantity)
	require.Equal(t, int64(5000), tkt1.Lines[0].UnitPriceCents)
	require.Equal(t, int64(500), tkt1.Lines[0].DiscountCents)
	require.Equal(t, int64(100), tkt1.Lines[0].TaxCents)

	// Test Payment snake_case parsing
	payJSON := `{"amount_cents": 9600, "method": "CASH", "idempotency_key": "k-123", "reference": "REF-01"}`
	var p1 Payment
	err = json.Unmarshal([]byte(payJSON), &p1)
	require.NoError(t, err)
	require.Equal(t, int64(9600), p1.AmountCents)
	require.Equal(t, "CASH", p1.Method)
	require.Equal(t, "k-123", p1.IdempotencyKey)
	require.Equal(t, "REF-01", p1.Reference)
}

func TestCreatePOSHardwarePassesCompany(t *testing.T) {
	r := &memoryRepo{}
	s := NewService(r)
	_, err := s.CreatePOSHardware(context.Background(), 42, POSHardware{TerminalID: 5, DeviceType: "PRINTER"})
	require.NoError(t, err)
	require.Equal(t, int64(42), r.hardwareCompany)
}
