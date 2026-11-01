package quotations

import (
	"context"
	"errors"
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

func validCreateRequest() CreateQuotationRequest {
	return CreateQuotationRequest{
		CompanyID: 1, CustomerID: 1, Currency: "IDR",
		QuoteDate: time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC), ValidUntil: time.Date(2100, 2, 1, 0, 0, 0, 0, time.UTC),
		Lines: []CreateQuotationLineReq{{ProductID: 1, Quantity: 1, UOM: "PCS", UnitPrice: 0}},
	}
}

// requireValidation asserts err is a user-facing validation error whose
// message contains want.
func requireValidation(t *testing.T, err error, want string) {
	t.Helper()
	require.Error(t, err)
	require.ErrorIs(t, err, shared.ErrValidation)
	var ve *shared.ValidationError
	require.True(t, errors.As(err, &ve), "%v is not a *shared.ValidationError", err)
	require.Contains(t, err.Error(), want)
}

func TestCreateQuotationValidatesFields(t *testing.T) {
	cases := map[string]struct {
		mutate func(*CreateQuotationRequest)
		want   string
	}{
		"currency length":   {func(r *CreateQuotationRequest) { r.Currency = "RUPIAH" }, "currency must be exactly 3 characters"},
		"currency missing":  {func(r *CreateQuotationRequest) { r.Currency = "" }, "currency is required"},
		"zero quantity":     {func(r *CreateQuotationRequest) { r.Lines[0].Quantity = 0 }, "lines[0].quantity"},
		"negative quantity": {func(r *CreateQuotationRequest) { r.Lines[0].Quantity = -2 }, "lines[0].quantity must be greater than 0"},
		"negative price":    {func(r *CreateQuotationRequest) { r.Lines[0].UnitPrice = -1 }, "lines[0].unit_price must be at least 0"},
		"infinite quantity": {func(r *CreateQuotationRequest) { r.Lines[0].Quantity = math.Inf(1) }, "lines[0].quantity must be a finite number"},
		"infinite price":    {func(r *CreateQuotationRequest) { r.Lines[0].UnitPrice = math.Inf(1) }, "lines[0].unit_price must be a finite number"},
		"nan price":         {func(r *CreateQuotationRequest) { r.Lines[0].UnitPrice = math.NaN() }, "lines[0].unit_price must be at least 0"},
		"huge quantity":     {func(r *CreateQuotationRequest) { r.Lines[0].Quantity = 1e10 }, "lines[0].quantity must be at most 9999999999.9999"},
		"huge price":        {func(r *CreateQuotationRequest) { r.Lines[0].UnitPrice = 1e16 }, "lines[0].unit_price must be at most 999999999999999"},
		"discount over 100": {func(r *CreateQuotationRequest) { r.Lines[0].DiscountPercent = 101 }, "lines[0].discount_percent must be at most 100"},
		"manual zero lines": {func(r *CreateQuotationRequest) { r.Lines = nil }, "at least one line is required"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			repo := newMemoryRepo()
			req := validCreateRequest()
			tc.mutate(&req)
			_, err := NewService(repo, &mockCustomerRepo{}).Create(context.Background(), req, 1)
			requireValidation(t, err, tc.want)
			require.Empty(t, repo.quotations)
		})
	}

	// A zero price is a valid (free) line.
	q, err := NewService(newMemoryRepo(), &mockCustomerRepo{}).Create(context.Background(), validCreateRequest(), 1)
	require.NoError(t, err)
	require.Equal(t, QuotationStatusDraft, q.Status)
}

// TestCreateCRMQuotationWithoutLinesIsDraft: the CRM conversion path may
// create a zero-line DRAFT quotation (lines are added before submit).
func TestCreateCRMQuotationWithoutLinesIsDraft(t *testing.T) {
	repo := newMemoryRepo()
	opp := int64(42)
	req := validCreateRequest()
	req.CRMOpportunityID = &opp
	req.Lines = nil
	q, err := NewService(repo, &mockCustomerRepo{}).Create(context.Background(), req, 1)
	require.NoError(t, err)
	require.Equal(t, QuotationStatusDraft, q.Status)
	require.Empty(t, repo.lines)
	require.Zero(t, q.TotalAmount)
}

func TestSubmitQuotationWithoutLinesIsRefused(t *testing.T) {
	repo := newMemoryRepo()
	repo.quotations[1] = &Quotation{ID: 1, CompanyID: 1, DocNumber: "QT-001", Status: QuotationStatusDraft}
	_, err := NewService(repo, &mockCustomerRepo{}).Submit(context.Background(), 1, 1, 1)
	requireValidation(t, err, "quotation has no lines")
	require.Equal(t, QuotationStatusDraft, repo.quotations[1].Status)
	require.Zero(t, repo.writes)
}

// TestUpdateQuotationWithEmptyLinesIsRefused: an empty line set used to
// delete every line and keep the old totals (L3).
func TestUpdateQuotationWithEmptyLinesIsRefused(t *testing.T) {
	repo := newMemoryRepo()
	seedQuotation(repo, QuotationStatusDraft)
	empty := []CreateQuotationLineReq{}
	_, err := NewService(repo, &mockCustomerRepo{}).Update(context.Background(), 1, 1, UpdateQuotationRequest{Lines: &empty})
	requireValidation(t, err, "at least one line is required")
	require.Zero(t, repo.deleteLines)
	require.Zero(t, repo.writes)

	bad := []CreateQuotationLineReq{{ProductID: 1, Quantity: -1, UOM: "PCS"}}
	_, err = NewService(repo, &mockCustomerRepo{}).Update(context.Background(), 1, 1, UpdateQuotationRequest{Lines: &bad})
	requireValidation(t, err, "lines[0].quantity must be greater than 0")
	require.Zero(t, repo.deleteLines)
}
