package orders

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	"github.com/odyssey-erp/odyssey-erp/internal/sales/customers"
	"github.com/odyssey-erp/odyssey-erp/internal/sales/quotations"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

// sessionRequest builds a request carrying a session with the given user and
// company (empty = not set), as internal/delivery/orders/handler_company_test.go
// does.
func sessionRequest(t *testing.T, method, target string, body io.Reader, user, company string) *http.Request {
	t.Helper()
	req := httptest.NewRequest(method, target, body)
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	sessions := shared.NewSessionManager(nil, "s", "secret", time.Hour, false)
	sess, err := sessions.Load(context.Background(), req)
	require.NoError(t, err)
	if user != "" {
		sess.SetUser(user)
	}
	if company != "" {
		sess.Set("company_id", company)
	}
	return req.WithContext(shared.ContextWithSession(req.Context(), sess))
}

var testTemplates = sync.OnceValues(func() (*view.Engine, error) { return view.NewEngine() })

// customerListRepo answers the customer list the order forms render.
type customerListRepo struct{ mockCustomerRepo }

func (customerListRepo) List(context.Context, customers.ListCustomersRequest) ([]customers.Customer, int, error) {
	return nil, 0, nil
}

// orderRouter mounts every order action without RBAC (the handler, not the
// permission middleware, is under test).
func orderRouter(t *testing.T, repo *memoryRepo, quoteRepo *mockQuoteRepo) http.Handler {
	t.Helper()
	templates, err := testTemplates()
	require.NoError(t, err)
	custRepo := &customerListRepo{}
	h := NewHandler(slog.New(slog.NewTextHandler(io.Discard, nil)),
		NewService(repo, custRepo, quoteRepo), customers.NewService(custRepo), quotations.NewService(quoteRepo, custRepo), nil,
		templates, shared.NewCSRFManager("secret"), rbac.Middleware{}, nil)
	r := chi.NewRouter()
	r.Use(middleware.Recoverer)
	r.Get("/orders", h.List)
	r.Get("/orders/{id}", h.Show)
	r.Get("/orders/new", h.ShowForm)
	r.Post("/orders", h.Create)
	r.Post("/quotations/{id}/convert", h.ConvertFromQuotation)
	r.Get("/orders/{id}/edit", h.ShowEditForm)
	r.Post("/orders/{id}/edit", h.Update)
	r.Post("/orders/{id}/confirm", h.Confirm)
	r.Post("/orders/{id}/cancel", h.Cancel)
	r.Post("/orders/{id}/email", h.EmailOrder)
	return r
}

func approvedQuotation(id, company int64) *quotations.Quotation {
	return &quotations.Quotation{
		ID: id, CompanyID: company, CustomerID: 5, Status: quotations.QuotationStatusApproved, Currency: "IDR", ValidUntil: time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC),
		Lines: []quotations.QuotationLine{{ProductID: 1, Quantity: 2, UOM: "PCS", UnitPrice: 10, LineOrder: 1}},
	}
}

// TestOrderHandlersRequireSessionIdentity: without a session user and active
// company every order action answers 401 and writes nothing; there is no
// fallback company or user.
func TestOrderHandlersRequireSessionIdentity(t *testing.T) {
	form := url.Values{
		"customer_id": {"5"}, "order_date": {"2100-01-01"}, "currency": {"IDR"},
		"product_id": {"1"}, "fulfillment_warehouse_id": {"3"}, "quantity": {"1"}, "uom": {"PCS"}, "unit_price": {"10"}, "discount_percent": {"0"}, "tax_percent": {"0"},
		"notes": {"changed"}, "reason": {"no"},
	}.Encode()
	routes := []struct{ method, target string }{
		{http.MethodGet, "/orders"},
		{http.MethodGet, "/orders/1"},
		{http.MethodGet, "/orders/new"},
		{http.MethodPost, "/orders"},
		{http.MethodPost, "/quotations/8/convert"},
		{http.MethodGet, "/orders/1/edit"},
		{http.MethodPost, "/orders/1/edit"},
		{http.MethodPost, "/orders/1/confirm"},
		{http.MethodPost, "/orders/1/cancel"},
		{http.MethodPost, "/orders/1/email"},
	}
	identities := map[string][2]string{"no session values": {"", ""}, "no company": {"7", ""}, "no user": {"", "1"}, "company 0": {"7", "0"}}
	for _, rt := range routes {
		for name, id := range identities {
			repo := newMemoryRepo()
			repo.orders[1] = &SalesOrder{ID: 1, CompanyID: 1, CustomerID: 5, Status: SalesOrderStatusDraft}
			repo.nextID = 2
			quoteRepo := &mockQuoteRepo{items: map[int64]*quotations.Quotation{8: approvedQuotation(8, 1)}}
			rec := httptest.NewRecorder()
			orderRouter(t, repo, quoteRepo).ServeHTTP(rec, sessionRequest(t, rt.method, rt.target, strings.NewReader(form), id[0], id[1]))
			require.Equal(t, http.StatusUnauthorized, rec.Code, "%s %s with %s", rt.method, rt.target, name)
			require.Len(t, repo.orders, 1, "%s %s with %s created an order", rt.method, rt.target, name)
			require.Zero(t, repo.writes, "%s %s with %s wrote an order", rt.method, rt.target, name)
			require.Empty(t, repo.convertedQuotes, "%s %s with %s converted a quotation", rt.method, rt.target, name)
		}
	}
	rec := httptest.NewRecorder()
	orderRouter(t, newMemoryRepo(), &mockQuoteRepo{}).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/orders", nil))
	require.Equal(t, http.StatusUnauthorized, rec.Code, "request without any session")
}

// TestConvertFromQuotationUsesSessionCompany: the quotation is loaded with the
// session company, so a company 1 session cannot convert company 2's
// quotation (nothing is created), and its own quotation becomes an order of
// company 1. The counting fakes record every company the repositories saw.
func TestConvertFromQuotationUsesSessionCompany(t *testing.T) {
	form := url.Values{"fulfillment_warehouse_id": {"3"}, "order_date": {"2100-01-01"}}.Encode()

	repo := newMemoryRepo()
	quoteRepo := &mockQuoteRepo{items: map[int64]*quotations.Quotation{8: approvedQuotation(8, 2)}}
	rec := httptest.NewRecorder()
	orderRouter(t, repo, quoteRepo).ServeHTTP(rec, sessionRequest(t, http.MethodPost, "/quotations/8/convert", strings.NewReader(form), "7", "1"))
	require.Equal(t, http.StatusSeeOther, rec.Code)
	require.Equal(t, "/sales/quotations/8", rec.Header().Get("Location"))
	require.Empty(t, repo.orders, "company 2's quotation must not become an order")
	require.Empty(t, repo.convertedQuotes)
	require.Equal(t, []int64{1}, quoteRepo.companies)

	repo = newMemoryRepo()
	quoteRepo = &mockQuoteRepo{items: map[int64]*quotations.Quotation{8: approvedQuotation(8, 1)}}
	rec = httptest.NewRecorder()
	orderRouter(t, repo, quoteRepo).ServeHTTP(rec, sessionRequest(t, http.MethodPost, "/quotations/8/convert", strings.NewReader(form), "7", "1"))
	require.Equal(t, http.StatusSeeOther, rec.Code)
	require.Equal(t, "/sales/orders/1", rec.Header().Get("Location"))
	require.Len(t, repo.orders, 1)
	require.Equal(t, int64(1), repo.orders[1].CompanyID)
	require.Equal(t, int64(7), repo.orders[1].CreatedBy)
	require.Equal(t, []int64{8}, repo.convertedQuotes)
	require.NotEmpty(t, quoteRepo.companies)
	for _, c := range append(append([]int64{}, quoteRepo.companies...), repo.companies...) {
		require.Equal(t, int64(1), c)
	}
}
