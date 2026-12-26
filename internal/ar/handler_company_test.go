package ar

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
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

// Company scoping of the invoice and payment routes. Company 1 owns customer
// 5 and its invoices (1 DRAFT "INV-A1", 3 POSTED "INV-A3"); company 2 owns
// customer 6 and invoice 2 (POSTED "INV-B2"). Every request runs as user 7
// with company 2 active unless a test says otherwise.

var arTestTemplates = sync.OnceValues(func() (*view.Engine, error) { return view.NewEngine() })

// arCheckoutFake records the companies for which payment pages are made.
type arCheckoutFake struct{ companies []int64 }

func (c *arCheckoutFake) Ways(context.Context, int64) ([]PaymentWay, error) {
	return []PaymentWay{{ID: 4, Name: "Gateway"}}, nil
}
func (c *arCheckoutFake) Of(context.Context, int64, int64) ([]OnlinePayment, error) { return nil, nil }
func (c *arCheckoutFake) Start(_ context.Context, companyID, _ int64, _ *ARInvoiceWithDetails) (string, error) {
	c.companies = append(c.companies, companyID)
	return "https://checkout.example.test/session", nil
}
func (c *arCheckoutFake) Issues(context.Context, int64) ([]OnlineIssue, bool, error) {
	return nil, false, nil
}
func (c *arCheckoutFake) Settle(context.Context, int64, int64, int64, string, string) error {
	return nil
}
func (c *arCheckoutFake) Again(context.Context, int64, int64, int64, string) error { return nil }
func (c *arCheckoutFake) Refund(_ context.Context, companyID, _, _, _ int64, _, _, _ string) error {
	c.companies = append(c.companies, companyID)
	return nil
}

// arDeliveryFake answers GetDeliveryOrderForInvoicing with a DELIVERED order
// of company 1 (customer 5).
type arDeliveryFake struct{ calls int }

func (d *arDeliveryFake) GetDeliveryOrderForInvoicing(_ context.Context, companyID, id int64) (*DeliveryOrderInfo, error) {
	d.calls++
	if companyID != 1 {
		return nil, ErrDeliveryOrderNotFound
	}
	return &DeliveryOrderInfo{
		ID: id, CompanyID: 1, DocNumber: "DO-A", CustomerID: 5, CustomerName: "Company 1 customer", SalesOrderID: 70, Currency: "IDR",
		Lines: []DeliveryLineInfo{{ID: 1, ProductID: 9, ProductName: "Widget", Quantity: 1, UnitPrice: 100}},
	}, nil
}

type arCompanyEnv struct {
	repo     *memoryARRepo
	checkout *arCheckoutFake
	delivery *arDeliveryFake
	router   http.Handler
}

func newARCompanyEnv(t *testing.T) *arCompanyEnv {
	t.Helper()
	templates, err := arTestTemplates()
	require.NoError(t, err)
	repo := newMemoryARRepo()
	repo.customerCompany = map[int64]int64{5: 1, 6: 2}
	repo.invoices[1] = &ARInvoice{ID: 1, Number: "INV-A1", CustomerID: 5, Currency: "IDR", Total: 7777, Status: ARStatusDraft}
	repo.invoices[2] = &ARInvoice{ID: 2, Number: "INV-B2", CustomerID: 6, Currency: "IDR", Total: 3333, Status: ARStatusPosted}
	repo.invoices[3] = &ARInvoice{ID: 3, Number: "INV-A3", CustomerID: 5, Currency: "IDR", Total: 7777, Status: ARStatusPosted}
	repo.nextInvoiceID = 3
	repo.payments[1] = &ARPayment{ID: 1, Number: "PAY-A1", ARInvoiceID: 3, Amount: 10, InvoiceNumber: "INV-A3"}
	repo.payments[2] = &ARPayment{ID: 2, Number: "PAY-B2", ARInvoiceID: 2, Amount: 20, InvoiceNumber: "INV-B2"}
	repo.nextPaymentID = 2

	svc := NewService(repo)
	delivery := &arDeliveryFake{}
	svc.SetDeliveryService(delivery)
	checkout := &arCheckoutFake{}
	h := NewHandler(slog.New(slog.NewTextHandler(io.Discard, nil)), svc, templates, shared.NewCSRFManager("secret"), nil, rbac.Middleware{}, nil)
	h.TakeOnlinePayments(checkout)

	r := chi.NewRouter()
	r.Use(middleware.Recoverer)
	r.Get("/finance/ar/invoices", h.listInvoices)
	r.Get("/finance/ar/invoices/{id}", h.showInvoiceDetail)
	r.Post("/finance/ar/invoices", h.createARInvoice)
	r.Post("/finance/ar/invoices/from-delivery/{doID}", h.createInvoiceFromDelivery)
	r.Post("/finance/ar/invoices/{id}/post", h.postInvoice)
	r.Post("/finance/ar/invoices/{id}/void", h.voidInvoice)
	r.Post("/finance/ar/invoices/{id}/email", h.emailInvoice)
	r.Post("/finance/ar/invoices/{id}/pay-online", h.initiateOnlinePayment)
	r.Get("/finance/ar/payments", h.listPayments)
	r.Get("/finance/ar/payments/new", h.showCreatePaymentForm)
	r.Post("/finance/ar/payments", h.createARPayment)
	r.Get("/finance/ar/aging", h.showARAgingReport)
	r.Get("/finance/ar/customer-statement", h.showCustomerStatement)
	return &arCompanyEnv{repo: repo, checkout: checkout, delivery: delivery, router: r}
}

// do runs one request with a session for user (and company, when not
// empty) and returns the response and the session, whose flash the handler
// may have set.
func (e *arCompanyEnv) do(t *testing.T, method, target string, form url.Values, user, company string) (*httptest.ResponseRecorder, *shared.Session) {
	t.Helper()
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req := httptest.NewRequest(method, target, body)
	if form != nil {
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
	rec := httptest.NewRecorder()
	e.router.ServeHTTP(rec, req.WithContext(shared.ContextWithSession(req.Context(), sess)))
	return rec, sess
}

// requireErrorFlash asserts a redirect carrying an error flash.
func requireErrorFlash(t *testing.T, rec *httptest.ResponseRecorder, sess *shared.Session) {
	t.Helper()
	require.Equal(t, http.StatusSeeOther, rec.Code, rec.Body.String())
	flash := sess.PopFlash()
	require.NotNil(t, flash, "an error flash is expected")
	require.Equal(t, "error", flash.Kind, flash.Message)
}

func TestARHandlersRefuseOtherCompanyInvoices(t *testing.T) {
	t.Run("show", func(t *testing.T) {
		e := newARCompanyEnv(t)
		rec, _ := e.do(t, http.MethodGet, "/finance/ar/invoices/1", nil, "7", "2")
		require.Equal(t, http.StatusNotFound, rec.Code)
		require.NotContains(t, rec.Body.String(), "INV-A1")
	})
	t.Run("post", func(t *testing.T) {
		e := newARCompanyEnv(t)
		rec, sess := e.do(t, http.MethodPost, "/finance/ar/invoices/1/post", url.Values{}, "7", "2")
		requireErrorFlash(t, rec, sess)
		require.Equal(t, ARStatusDraft, e.repo.invoices[1].Status, "the foreign invoice must stay DRAFT")
	})
	t.Run("void", func(t *testing.T) {
		e := newARCompanyEnv(t)
		rec, sess := e.do(t, http.MethodPost, "/finance/ar/invoices/1/void", url.Values{"reason": {"wrong customer"}}, "7", "2")
		requireErrorFlash(t, rec, sess)
		require.Equal(t, ARStatusDraft, e.repo.invoices[1].Status, "the foreign invoice must not be voided")
		require.Empty(t, e.repo.invoices[1].VoidReason)
	})
	t.Run("email", func(t *testing.T) {
		e := newARCompanyEnv(t)
		rec, sess := e.do(t, http.MethodPost, "/finance/ar/invoices/3/email", url.Values{}, "7", "2")
		requireErrorFlash(t, rec, sess)
	})
	t.Run("pay-online", func(t *testing.T) {
		e := newARCompanyEnv(t)
		rec, sess := e.do(t, http.MethodPost, "/finance/ar/invoices/3/pay-online", url.Values{"connection_id": {"4"}}, "7", "2")
		require.Equal(t, http.StatusNotFound, rec.Code)
		require.Nil(t, sess.PopFlash())
		require.Empty(t, e.checkout.companies, "no checkout may be started for a foreign invoice")
	})
	t.Run("payment allocated to a foreign invoice", func(t *testing.T) {
		e := newARCompanyEnv(t)
		rec, _ := e.do(t, http.MethodPost, "/finance/ar/payments", url.Values{"ar_invoice_id": {"3"}, "amount": {"10"}, "paid_at": {"2026-10-01"}, "method": {"transfer"}}, "7", "2")
		require.Equal(t, http.StatusBadRequest, rec.Code)
		require.Len(t, e.repo.payments, 2, "no payment may be recorded")
		require.Empty(t, e.repo.allocations)
	})
	t.Run("invoice from a foreign delivery order", func(t *testing.T) {
		e := newARCompanyEnv(t)
		rec, sess := e.do(t, http.MethodPost, "/finance/ar/invoices/from-delivery/40", url.Values{}, "7", "2")
		requireErrorFlash(t, rec, sess)
		require.Len(t, e.repo.invoices, 3, "no invoice may be created")
	})
	t.Run("invoice for a foreign customer", func(t *testing.T) {
		e := newARCompanyEnv(t)
		rec, _ := e.do(t, http.MethodPost, "/finance/ar/invoices", url.Values{"customer_id": {"5"}, "currency": {"IDR"}, "total": {"100"}, "due_date": {"2026-12-31"}}, "7", "2")
		require.Equal(t, http.StatusBadRequest, rec.Code)
		require.Len(t, e.repo.invoices, 3, "no invoice may be created")
	})
}

// TestARHandlersActOnOwnCompanyInvoices: the same verbs succeed for the
// session company's own invoice, so the refusals above are about the company.
func TestARHandlersActOnOwnCompanyInvoices(t *testing.T) {
	e := newARCompanyEnv(t)
	rec, _ := e.do(t, http.MethodGet, "/finance/ar/invoices/2", nil, "7", "2")
	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, rec.Body.String(), "INV-B2")

	rec, sess := e.do(t, http.MethodPost, "/finance/ar/invoices/2/pay-online", url.Values{"connection_id": {"4"}}, "7", "2")
	require.Equal(t, http.StatusSeeOther, rec.Code)
	require.Equal(t, "success", sess.PopFlash().Kind)
	require.Equal(t, []int64{2}, e.checkout.companies, "the checkout runs for the session company")

	rec, _ = e.do(t, http.MethodPost, "/finance/ar/payments", url.Values{"ar_invoice_id": {"2"}, "amount": {"20"}, "paid_at": {"2026-10-01"}, "method": {"transfer"}}, "7", "2")
	require.Equal(t, http.StatusSeeOther, rec.Code, rec.Body.String())
	require.Len(t, e.repo.payments, 3)

	rec, _ = e.do(t, http.MethodPost, "/finance/ar/invoices", url.Values{"customer_id": {"6"}, "currency": {"IDR"}, "total": {"100"}, "due_date": {"2026-12-31"}}, "7", "2")
	require.Equal(t, http.StatusSeeOther, rec.Code, rec.Body.String())
	require.Len(t, e.repo.invoices, 4)
}

func TestARListHandlersShowOnlySessionCompany(t *testing.T) {
	t.Run("invoices", func(t *testing.T) {
		e := newARCompanyEnv(t)
		rec, _ := e.do(t, http.MethodGet, "/finance/ar/invoices", nil, "7", "2")
		require.Equal(t, http.StatusOK, rec.Code)
		require.Contains(t, rec.Body.String(), "INV-B2")
		require.NotContains(t, rec.Body.String(), "INV-A1")
		require.NotContains(t, rec.Body.String(), "INV-A3")
		require.Equal(t, []int64{2}, e.repo.listCompanies)
	})
	t.Run("payments", func(t *testing.T) {
		e := newARCompanyEnv(t)
		rec, _ := e.do(t, http.MethodGet, "/finance/ar/payments", nil, "7", "2")
		require.Equal(t, http.StatusOK, rec.Code)
		require.Contains(t, rec.Body.String(), "PAY-B2")
		require.NotContains(t, rec.Body.String(), "PAY-A1")
		require.Equal(t, []int64{2}, e.repo.listCompanies)
	})
	t.Run("payment form invoices", func(t *testing.T) {
		e := newARCompanyEnv(t)
		rec, _ := e.do(t, http.MethodGet, "/finance/ar/payments/new", nil, "7", "2")
		require.Equal(t, http.StatusOK, rec.Code)
		require.Equal(t, []int64{2}, e.repo.listCompanies)
	})
	t.Run("aging", func(t *testing.T) {
		e := newARCompanyEnv(t)
		rec, _ := e.do(t, http.MethodGet, "/finance/ar/aging", nil, "7", "2")
		require.Equal(t, http.StatusOK, rec.Code)
		// formatDecimal uses the id locale (3.333,00); match either separator.
		require.Regexp(t, `3[.,]333[.,]00`, rec.Body.String())
		require.NotRegexp(t, `7[.,]777[.,]00`, rec.Body.String())
		require.NotRegexp(t, `11[.,]110[.,]00`, rec.Body.String())
		require.Equal(t, []int64{2}, e.repo.listCompanies)
	})
	t.Run("customer statement", func(t *testing.T) {
		e := newARCompanyEnv(t)
		rec, _ := e.do(t, http.MethodGet, "/finance/ar/customer-statement?customer=6", nil, "7", "2")
		require.Equal(t, http.StatusOK, rec.Code)
		require.Contains(t, rec.Body.String(), "INV-B2")
		require.Equal(t, []int64{2}, e.repo.listCompanies)
		rec, _ = e.do(t, http.MethodGet, "/finance/ar/customer-statement?customer=5", nil, "7", "2")
		require.Equal(t, http.StatusNotFound, rec.Code)
		require.NotContains(t, rec.Body.String(), "INV-A3")
	})
}

func TestARHandlersRequireSessionCompany(t *testing.T) {
	routes := []struct{ method, target string }{
		{http.MethodGet, "/finance/ar/invoices"},
		{http.MethodGet, "/finance/ar/invoices/2"},
		{http.MethodPost, "/finance/ar/invoices"},
		{http.MethodPost, "/finance/ar/invoices/from-delivery/40"},
		{http.MethodPost, "/finance/ar/invoices/2/post"},
		{http.MethodPost, "/finance/ar/invoices/2/void"},
		{http.MethodPost, "/finance/ar/invoices/2/email"},
		{http.MethodPost, "/finance/ar/invoices/2/pay-online"},
		{http.MethodGet, "/finance/ar/payments"},
		{http.MethodGet, "/finance/ar/payments/new"},
		{http.MethodPost, "/finance/ar/payments"},
		{http.MethodGet, "/finance/ar/aging"},
		{http.MethodGet, "/finance/ar/customer-statement"},
	}
	for _, rt := range routes {
		t.Run(rt.method+" "+rt.target, func(t *testing.T) {
			e := newARCompanyEnv(t)
			var form url.Values
			if rt.method == http.MethodPost {
				form = url.Values{}
			}
			rec, _ := e.do(t, rt.method, rt.target, form, "7", "")
			require.Equal(t, http.StatusUnauthorized, rec.Code)
			require.Empty(t, e.checkout.companies)
			require.Zero(t, e.delivery.calls)
			require.Len(t, e.repo.invoices, 3)
		})
	}
}
