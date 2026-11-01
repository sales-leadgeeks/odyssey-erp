package orders

import (
	"context"
	"errors"
	"math"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

func requireValidation(t *testing.T, err error, want string) {
	t.Helper()
	require.Error(t, err)
	require.ErrorIs(t, err, shared.ErrValidation)
	var ve *shared.ValidationError
	require.True(t, errors.As(err, &ve), "%v is not a *shared.ValidationError", err)
	require.Contains(t, err.Error(), want)
}

func TestCreateSalesOrderValidatesFields(t *testing.T) {
	cases := map[string]struct {
		mutate func(*CreateSalesOrderRequest)
		want   string
	}{
		"currency length":   {func(r *CreateSalesOrderRequest) { r.Currency = "US" }, "currency must be exactly 3 characters"},
		"zero lines":        {func(r *CreateSalesOrderRequest) { r.Lines = nil }, "lines is required"},
		"empty lines":       {func(r *CreateSalesOrderRequest) { r.Lines = []CreateSalesOrderLineReq{} }, "lines must have at least 1 item"},
		"negative quantity": {func(r *CreateSalesOrderRequest) { r.Lines[0].Quantity = -1 }, "lines[0].quantity must be greater than 0"},
		"negative price":    {func(r *CreateSalesOrderRequest) { r.Lines[0].UnitPrice = -1 }, "lines[0].unit_price must be at least 0"},
		"infinite quantity": {func(r *CreateSalesOrderRequest) { r.Lines[0].Quantity = math.Inf(1) }, "lines[0].quantity must be a finite number"},
		"nan quantity":      {func(r *CreateSalesOrderRequest) { r.Lines[0].Quantity = math.NaN() }, "lines[0].quantity must be greater than 0"},
		"infinite price":    {func(r *CreateSalesOrderRequest) { r.Lines[0].UnitPrice = math.Inf(1) }, "lines[0].unit_price must be a finite number"},
		"minus inf price":   {func(r *CreateSalesOrderRequest) { r.Lines[0].UnitPrice = math.Inf(-1) }, "lines[0].unit_price must be at least 0"},
		"nan price":         {func(r *CreateSalesOrderRequest) { r.Lines[0].UnitPrice = math.NaN() }, "lines[0].unit_price must be at least 0"},
		"huge quantity":     {func(r *CreateSalesOrderRequest) { r.Lines[0].Quantity = 1e10 }, "lines[0].quantity must be at most 9999999999.9999"},
		"huge price":        {func(r *CreateSalesOrderRequest) { r.Lines[0].UnitPrice = 1e16 }, "lines[0].unit_price must be at most 999999999999999"},
		"missing warehouse": {func(r *CreateSalesOrderRequest) { r.Lines[0].FulfillmentWarehouseID = 0 }, "lines[0].fulfillment_warehouse_id is required"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			repo := newMemoryRepo()
			req := validOrderRequest(1, 1, orderLine(1, 2))
			tc.mutate(&req)
			_, err := NewService(repo, &mockCustomerRepo{}, &mockQuoteRepo{}).Create(context.Background(), req, 1)
			requireValidation(t, err, tc.want)
			require.Empty(t, repo.orders)
		})
	}

	free := orderLine(1, 2)
	free.UnitPrice = 0
	_, err := NewService(newMemoryRepo(), &mockCustomerRepo{}, &mockQuoteRepo{}).Create(context.Background(), validOrderRequest(1, 1, free), 1)
	require.NoError(t, err, "a zero price is a valid line")
}

// TestUpdateSalesOrderWithEmptyLinesIsRefused: an empty line set used to
// delete every line and keep the old totals (L3).
func TestUpdateSalesOrderWithEmptyLinesIsRefused(t *testing.T) {
	repo := newMemoryRepo()
	draftOrder(repo, SalesOrderStatusDraft)
	empty := []CreateSalesOrderLineReq{}
	_, err := NewService(repo, &mockCustomerRepo{}, &mockQuoteRepo{}).Update(context.Background(), 1, 1, UpdateSalesOrderRequest{Lines: &empty})
	requireValidation(t, err, "at least one line is required")
	require.Zero(t, repo.deleteLines)
	require.Zero(t, repo.writes)
}
