package quotations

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

// customerListRepo answers the customer list the quotation forms render.
type customerListRepo struct{ mockCustomerRepo }

func (customerListRepo) List(context.Context, customers.ListCustomersRequest) ([]customers.Customer, int, error) {
	return nil, 0, nil
}

// quotationRouter mounts every quotation action without RBAC (the handler,
// not the permission middleware, is under test).
func quotationRouter(t *testing.T, repo *memoryRepo) http.Handler {
	t.Helper()
	templates, err := testTemplates()
	require.NoError(t, err)
	custRepo := &customerListRepo{}
	h := NewHandler(slog.New(slog.NewTextHandler(io.Discard, nil)), NewService(repo, custRepo), customers.NewService(custRepo), nil, templates, shared.NewCSRFManager("secret"), rbac.Middleware{})
	r := chi.NewRouter()
	r.Use(middleware.Recoverer)
	r.Get("/quotations", h.List)
	r.Get("/quotations/{id}", h.Show)
	r.Get("/quotations/new", h.ShowForm)
	r.Post("/quotations", h.Create)
	r.Get("/quotations/{id}/edit", h.ShowEditForm)
	r.Post("/quotations/{id}/edit", h.Update)
	r.Post("/quotations/{id}/submit", h.Submit)
	r.Post("/quotations/{id}/approve", h.Approve)
	r.Post("/quotations/{id}/reject", h.Reject)
	return r
}

// TestQuotationHandlersRequireSessionIdentity: without a session user and
// active company every quotation action answers 401 and writes nothing;
// there is no fallback company or user.
func TestQuotationHandlersRequireSessionIdentity(t *testing.T) {
	form := url.Values{
		"customer_id": {"5"}, "quote_date": {"2100-01-01"}, "valid_until": {"2100-02-01"}, "currency": {"IDR"},
		"product_id": {"1"}, "quantity": {"1"}, "uom": {"PCS"}, "unit_price": {"10"}, "discount_percent": {"0"}, "tax_percent": {"0"},
		"notes": {"changed"}, "reason": {"no"},
	}.Encode()
	routes := []struct{ method, target string }{
		{http.MethodGet, "/quotations"},
		{http.MethodGet, "/quotations/1"},
		{http.MethodGet, "/quotations/new"},
		{http.MethodPost, "/quotations"},
		{http.MethodGet, "/quotations/1/edit"},
		{http.MethodPost, "/quotations/1/edit"},
		{http.MethodPost, "/quotations/1/submit"},
		{http.MethodPost, "/quotations/2/approve"},
		{http.MethodPost, "/quotations/2/reject"},
	}
	identities := map[string][2]string{"no session values": {"", ""}, "no company": {"7", ""}, "no user": {"", "1"}, "company 0": {"7", "0"}}
	for _, rt := range routes {
		for name, id := range identities {
			repo := newMemoryRepo()
			repo.quotations[1] = &Quotation{ID: 1, CompanyID: 1, CustomerID: 5, Status: QuotationStatusDraft}
			repo.quotations[2] = &Quotation{ID: 2, CompanyID: 1, CustomerID: 5, Status: QuotationStatusSubmitted}
			repo.nextID = 3
			rec := httptest.NewRecorder()
			quotationRouter(t, repo).ServeHTTP(rec, sessionRequest(t, rt.method, rt.target, strings.NewReader(form), id[0], id[1]))
			require.Equal(t, http.StatusUnauthorized, rec.Code, "%s %s with %s", rt.method, rt.target, name)
			require.Len(t, repo.quotations, 2, "%s %s with %s created a quotation", rt.method, rt.target, name)
			require.Zero(t, repo.writes, "%s %s with %s wrote a quotation", rt.method, rt.target, name)
		}
	}
	rec := httptest.NewRecorder()
	quotationRouter(t, newMemoryRepo()).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/quotations", nil))
	require.Equal(t, http.StatusUnauthorized, rec.Code, "request without any session")
}

// TestQuotationActionsUseSessionCompany: a company 1 session cannot submit
// company 2's quotation, and the repository is asked with company 1.
func TestQuotationActionsUseSessionCompany(t *testing.T) {
	repo := newMemoryRepo()
	repo.quotations[1] = &Quotation{ID: 1, CompanyID: 2, CustomerID: 5, Status: QuotationStatusDraft}
	rec := httptest.NewRecorder()
	quotationRouter(t, repo).ServeHTTP(rec, sessionRequest(t, http.MethodPost, "/quotations/1/submit", nil, "7", "1"))
	require.Equal(t, QuotationStatusDraft, repo.quotations[1].Status)
	require.Zero(t, repo.writes)
	require.NotEmpty(t, repo.companies)
	for _, c := range repo.companies {
		require.Equal(t, int64(1), c)
	}
}
