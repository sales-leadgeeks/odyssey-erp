package orders

import (
	"context"
	"testing"
	"time"

	"github.com/odyssey-erp/odyssey-erp/internal/sales/customers"
	"github.com/odyssey-erp/odyssey-erp/internal/sales/quotations"
	"github.com/stretchr/testify/require"
)

// TestOrderOfAnotherCompanyIsNotFound: an order of company 2 answers
// ErrNotFound to company 1 (and to a missing company) on every verb, and no
// verb writes to it.
func TestOrderOfAnotherCompanyIsNotFound(t *testing.T) {
	ctx := context.Background()
	notes := "changed"
	verbs := map[string]func(*Service, int64) error{
		"get": func(s *Service, c int64) error { _, err := s.Get(ctx, c, 1); return err },
		"update": func(s *Service, c int64) error {
			_, err := s.Update(ctx, c, 1, UpdateSalesOrderRequest{Notes: &notes})
			return err
		},
		"confirm": func(s *Service, c int64) error { _, err := s.Confirm(ctx, c, 1, 9); return err },
		"cancel":  func(s *Service, c int64) error { _, err := s.Cancel(ctx, c, 1, 9, "no"); return err },
	}
	for verb, call := range verbs {
		for _, company := range []int64{1, 0, -1} {
			repo := newMemoryRepo()
			repo.orders[1] = &SalesOrder{ID: 1, CompanyID: 2, CustomerID: 5, Status: SalesOrderStatusDraft}
			err := call(NewService(repo, &mockCustomerRepo{}, &mockQuoteRepo{}), company)
			require.ErrorIs(t, err, ErrNotFound, "%s for company %d", verb, company)
			require.Zero(t, repo.writes, "%s for company %d wrote to the order", verb, company)
			require.Equal(t, SalesOrderStatusDraft, repo.orders[1].Status)
		}
	}
}

func validOrderRequest(company, customer int64, lines ...CreateSalesOrderLineReq) CreateSalesOrderRequest {
	return CreateSalesOrderRequest{
		CompanyID: company, CustomerID: customer, OrderDate: time.Now(), Currency: "IDR", Lines: lines,
	}
}

func orderLine(product, warehouse int64) CreateSalesOrderLineReq {
	return CreateSalesOrderLineReq{ProductID: product, FulfillmentWarehouseID: warehouse, Quantity: 1, UnitPrice: 10, UOM: "PCS"}
}

// TestCreateOrderRejectsCustomerOfAnotherCompany: nothing is created.
func TestCreateOrderRejectsCustomerOfAnotherCompany(t *testing.T) {
	repo := newMemoryRepo()
	custRepo := &mockCustomerRepo{owner: map[int64]int64{5: 2}}
	_, err := NewService(repo, custRepo, &mockQuoteRepo{}).Create(context.Background(), validOrderRequest(1, 5, orderLine(1, 3)), 7)
	require.ErrorIs(t, err, customers.ErrNotFound)
	require.Empty(t, repo.orders)
}

// TestCreateOrderProductTenancy: a product of another company is rejected
// with ErrProductNotAvailable; a shared (NULL-company) product and a product
// of the order's company are accepted.
func TestCreateOrderProductTenancy(t *testing.T) {
	one, two := int64(1), int64(2)
	repo := newMemoryRepo()
	repo.productCompany[10] = &one
	repo.productCompany[20] = &two
	repo.productCompany[30] = nil
	svc := NewService(repo, &mockCustomerRepo{}, &mockQuoteRepo{})

	_, err := svc.Create(context.Background(), validOrderRequest(1, 5, orderLine(20, 3)), 7)
	require.ErrorIs(t, err, ErrProductNotAvailable)

	o, err := svc.Create(context.Background(), validOrderRequest(1, 5, orderLine(10, 3), orderLine(30, 3)), 7)
	require.NoError(t, err)
	require.Equal(t, int64(1), o.CompanyID)
	require.Len(t, repo.lines, 2)
}

// TestCreateOrderRejectsWarehouseOfAnotherCompany: the fulfillment warehouse
// is checked before anything is written.
func TestCreateOrderRejectsWarehouseOfAnotherCompany(t *testing.T) {
	repo := newMemoryRepo()
	repo.warehouseCompany[3] = 1
	repo.warehouseCompany[4] = 2
	_, err := NewService(repo, &mockCustomerRepo{}, &mockQuoteRepo{}).Create(context.Background(),
		validOrderRequest(1, 5, orderLine(1, 3), orderLine(1, 4)), 7)
	require.ErrorIs(t, err, ErrWarehouseNotAvailable)
	require.Empty(t, repo.orders)
	require.Empty(t, repo.lines)
}

// TestCreateOrderFromQuotationRequiresSameCompanyAndCustomer: the quotation
// is loaded with the request company (a quotation of another company is not
// found) and must belong to the order's customer; neither failure creates
// an order or converts the quotation.
func TestCreateOrderFromQuotationRequiresSameCompanyAndCustomer(t *testing.T) {
	quoteID := int64(8)
	cases := map[string]struct {
		quote   quotations.Quotation
		wantErr error
	}{
		"quotation of another company":  {quotations.Quotation{ID: quoteID, CompanyID: 2, CustomerID: 5, Status: quotations.QuotationStatusApproved}, quotations.ErrNotFound},
		"quotation of another customer": {quotations.Quotation{ID: quoteID, CompanyID: 1, CustomerID: 6, Currency: "IDR", Status: quotations.QuotationStatusApproved}, ErrQuotationCustomerMismatch},
		"quotation in another currency": {quotations.Quotation{ID: quoteID, CompanyID: 1, CustomerID: 5, Currency: "USD", Status: quotations.QuotationStatusApproved}, ErrQuotationCurrency},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			repo := newMemoryRepo()
			q := tc.quote
			quoteRepo := &mockQuoteRepo{items: map[int64]*quotations.Quotation{quoteID: &q}}
			req := validOrderRequest(1, 5, orderLine(1, 3))
			req.QuotationID = &quoteID
			_, err := NewService(repo, &mockCustomerRepo{}, quoteRepo).Create(context.Background(), req, 7)
			require.ErrorIs(t, err, tc.wantErr)
			require.Empty(t, repo.orders)
			require.Empty(t, repo.convertedQuotes)
			require.Equal(t, []int64{1}, quoteRepo.companies)
		})
	}

	repo := newMemoryRepo()
	q := quotations.Quotation{ID: quoteID, CompanyID: 1, CustomerID: 5, Currency: "IDR", Status: quotations.QuotationStatusApproved, ValidUntil: time.Now()}
	req := validOrderRequest(1, 5, orderLine(1, 3))
	req.QuotationID = &quoteID
	o, err := NewService(repo, &mockCustomerRepo{}, &mockQuoteRepo{items: map[int64]*quotations.Quotation{quoteID: &q}}).Create(context.Background(), req, 7)
	require.NoError(t, err)
	require.Equal(t, int64(1), o.CompanyID)
	require.Equal(t, []int64{quoteID}, repo.convertedQuotes)
}
