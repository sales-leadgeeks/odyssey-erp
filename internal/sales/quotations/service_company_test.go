package quotations

import (
	"context"
	"testing"
	"time"

	"github.com/odyssey-erp/odyssey-erp/internal/sales/customers"
	"github.com/stretchr/testify/require"
)

// TestQuotationOfAnotherCompanyIsNotFound: a quotation of company 2 answers
// ErrNotFound to company 1 (and to a missing company) on every verb, and no
// verb writes to it.
func TestQuotationOfAnotherCompanyIsNotFound(t *testing.T) {
	ctx := context.Background()
	notes := "changed"
	verbs := map[string]func(*Service, int64) error{
		"get": func(s *Service, c int64) error { _, err := s.Get(ctx, c, 1); return err },
		"get by crm opportunity": func(s *Service, c int64) error {
			_, err := s.GetByCRMOpportunity(ctx, c, 42)
			return err
		},
		"update": func(s *Service, c int64) error {
			_, err := s.Update(ctx, c, 1, UpdateQuotationRequest{Notes: &notes})
			return err
		},
		"submit":  func(s *Service, c int64) error { _, err := s.Submit(ctx, c, 1, 9); return err },
		"approve": func(s *Service, c int64) error { _, err := s.Approve(ctx, c, 1, 9); return err },
		"reject":  func(s *Service, c int64) error { _, err := s.Reject(ctx, c, 1, 9, "no"); return err },
	}
	statusFor := map[string]QuotationStatus{"approve": QuotationStatusSubmitted, "reject": QuotationStatusSubmitted}
	for verb, call := range verbs {
		for _, company := range []int64{1, 0, -1} {
			repo := newMemoryRepo()
			opportunity := int64(42)
			status := QuotationStatusDraft
			if s, ok := statusFor[verb]; ok {
				status = s
			}
			repo.quotations[1] = &Quotation{ID: 1, CompanyID: 2, CustomerID: 5, Status: status, CRMOpportunityID: &opportunity}
			err := call(NewService(repo, &mockCustomerRepo{}), company)
			require.ErrorIs(t, err, ErrNotFound, "%s for company %d", verb, company)
			require.Zero(t, repo.writes, "%s for company %d wrote to the quotation", verb, company)
			require.Equal(t, status, repo.quotations[1].Status)
		}
	}
}

// TestCreateQuotationIgnoresAnotherCompanysCRMQuotation: the CRM dedupe
// lookup is scoped by the request company, so company 1 never receives the
// quotation company 2 made for the same opportunity id.
func TestCreateQuotationIgnoresAnotherCompanysCRMQuotation(t *testing.T) {
	repo := newMemoryRepo()
	opportunity := int64(42)
	repo.quotations[1] = &Quotation{ID: 1, CompanyID: 2, CRMOpportunityID: &opportunity}
	repo.nextID = 2
	q, err := NewService(repo, &mockCustomerRepo{}).Create(context.Background(), CreateQuotationRequest{
		CompanyID: 1, CustomerID: 3, CRMOpportunityID: &opportunity,
		QuoteDate: time.Now(), ValidUntil: time.Now().AddDate(0, 1, 0), Currency: "IDR",
		Lines: []CreateQuotationLineReq{{ProductID: 1, Quantity: 1, UnitPrice: 10, UOM: "PCS"}},
	}, 7)
	require.NoError(t, err)
	require.Equal(t, int64(1), q.CompanyID)
	require.NotEqual(t, int64(1), q.ID)
	require.Contains(t, repo.companies, int64(1))
	require.NotContains(t, repo.companies, int64(2))
}

func validQuotationRequest(company, customer int64, productIDs ...int64) CreateQuotationRequest {
	req := CreateQuotationRequest{
		CompanyID: company, CustomerID: customer, Currency: "IDR",
		QuoteDate: time.Now(), ValidUntil: time.Now().AddDate(0, 1, 0),
	}
	for _, p := range productIDs {
		req.Lines = append(req.Lines, CreateQuotationLineReq{ProductID: p, Quantity: 1, UnitPrice: 10, UOM: "PCS"})
	}
	return req
}

// TestCreateQuotationRejectsCustomerOfAnotherCompany: nothing is created.
func TestCreateQuotationRejectsCustomerOfAnotherCompany(t *testing.T) {
	repo := newMemoryRepo()
	custRepo := &mockCustomerRepo{owner: map[int64]int64{5: 2}}
	_, err := NewService(repo, custRepo).Create(context.Background(), validQuotationRequest(1, 5, 1), 7)
	require.ErrorIs(t, err, customers.ErrNotFound)
	require.Empty(t, repo.quotations)
}

// TestCreateQuotationProductTenancy: a product of another company is
// rejected with ErrProductNotAvailable; a shared (NULL-company) product and
// a product of the quotation's company are accepted.
func TestCreateQuotationProductTenancy(t *testing.T) {
	one, two := int64(1), int64(2)
	repo := newMemoryRepo()
	repo.productCompany[10] = &one
	repo.productCompany[20] = &two
	repo.productCompany[30] = nil
	svc := NewService(repo, &mockCustomerRepo{})

	_, err := svc.Create(context.Background(), validQuotationRequest(1, 5, 20), 7)
	require.ErrorIs(t, err, ErrProductNotAvailable)

	q, err := svc.Create(context.Background(), validQuotationRequest(1, 5, 10, 30), 7)
	require.NoError(t, err)
	require.Equal(t, int64(1), q.CompanyID)
	require.Len(t, repo.lines, 2)
}
