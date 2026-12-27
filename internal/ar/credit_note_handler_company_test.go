package ar

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// Company scoping of the credit-note routes. Company 1 owns customer 5 and
// credit note 1 ("CN-A", DRAFT, invoice 1); company 2 owns customer 6 and
// credit note 2 ("CN-B", DRAFT, invoice 2). Every request runs as user 7 with
// company 2 active unless a test says otherwise.

type pdfRendererFake struct{ rendered []string }

func (p *pdfRendererFake) Render(_ context.Context, _ int64, note ARCreditNoteWithDetails) ([]byte, error) {
	p.rendered = append(p.rendered, note.Number)
	return []byte("%PDF-fake"), nil
}

type cnReturnFake struct {
	calls   int
	company int64
}

func (f *cnReturnFake) GetReturnForCreditNote(_ context.Context, companyID, id int64) (*ReturnDeliveryInfo, error) {
	f.calls++
	if companyID != f.company {
		return nil, ErrReturnNotFound
	}
	return &ReturnDeliveryInfo{
		ID: id, CompanyID: f.company, OriginalDeliveryOrderID: 55, CustomerID: 5, Status: "CONFIRMED",
		Lines: []ReturnDeliveryLineInfo{{ID: 8, DeliveryOrderLineID: 77, ProductID: 9, Quantity: 1}},
	}, nil
}

type cnCompanyEnv struct {
	repo    *creditNoteMemoryRepo
	ledger  *accountingFake
	pdf     *pdfRendererFake
	returns *cnReturnFake
	router  http.Handler
}

func newCreditNoteCompanyEnv(t *testing.T) *cnCompanyEnv {
	t.Helper()
	templates, err := arTestTemplates()
	require.NoError(t, err)
	repo, svc, ledger, _ := scopedCreditNoteRepo()
	repo.nextID = 2
	repo.invoices[1].DeliveryOrderID = 55
	repo.invoices[1].Currency = "IDR"
	repo.invoiceLines[1] = []ARInvoiceLine{{ID: 1, ARInvoiceID: 1, DeliveryOrderLineID: 77, ProductID: 9, Quantity: 5, UnitPrice: 10}}
	returns := &cnReturnFake{company: 1}
	svc.SetReturnDeliveryService(returns)

	h := NewHandler(slog.New(slog.NewTextHandler(io.Discard, nil)), svc, templates, shared.NewCSRFManager("secret"), nil, rbac.Middleware{}, nil)
	pdf := &pdfRendererFake{}
	h.SetCreditNotePDFRenderer(pdf)

	r := chi.NewRouter()
	r.Use(middleware.Recoverer)
	r.Get("/finance/ar/credit-notes", h.listCreditNotes)
	r.Get("/finance/ar/credit-notes/{id}", h.showCreditNote)
	r.Get("/finance/ar/credit-notes/{id}/pdf", h.creditNotePDFDownload)
	r.Post("/finance/ar/credit-notes/from-return/{returnID}", h.createCreditNoteFromReturn)
	r.Post("/finance/ar/credit-notes/{id}/post", h.postCreditNote)
	r.Post("/finance/ar/credit-notes/{id}/void", h.voidCreditNote)
	return &cnCompanyEnv{repo: repo, ledger: ledger, pdf: pdf, returns: returns, router: r}
}

func (e *cnCompanyEnv) do(t *testing.T, method, target string, form url.Values, user, company string) (*httptest.ResponseRecorder, *shared.Session) {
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

func TestCreditNoteHandlersRefuseOtherCompanyNotes(t *testing.T) {
	t.Run("show", func(t *testing.T) {
		e := newCreditNoteCompanyEnv(t)
		rec, _ := e.do(t, http.MethodGet, "/finance/ar/credit-notes/1", nil, "7", "2")
		require.Equal(t, http.StatusNotFound, rec.Code)
		require.NotContains(t, rec.Body.String(), "CN-A")
	})
	t.Run("pdf", func(t *testing.T) {
		e := newCreditNoteCompanyEnv(t)
		rec, _ := e.do(t, http.MethodGet, "/finance/ar/credit-notes/1/pdf", nil, "7", "2")
		require.Equal(t, http.StatusNotFound, rec.Code)
		require.Empty(t, e.pdf.rendered, "no PDF may be rendered for a foreign note")
	})
	t.Run("post", func(t *testing.T) {
		e := newCreditNoteCompanyEnv(t)
		rec, sess := e.do(t, http.MethodPost, "/finance/ar/credit-notes/1/post", url.Values{}, "7", "2")
		requireErrorFlash(t, rec, sess)
		require.Equal(t, ARCreditNoteStatusDraft, e.repo.notes[1].Status)
		require.Equal(t, 1000.0, e.repo.available)
		require.Empty(t, e.ledger.creditNotes)
	})
	t.Run("void", func(t *testing.T) {
		e := newCreditNoteCompanyEnv(t)
		rec, sess := e.do(t, http.MethodPost, "/finance/ar/credit-notes/1/void", url.Values{"reason": {"not ours"}}, "7", "2")
		requireErrorFlash(t, rec, sess)
		require.Equal(t, ARCreditNoteStatusDraft, e.repo.notes[1].Status)
		require.Empty(t, e.repo.notes[1].VoidReason)
	})
	t.Run("from a return of another company", func(t *testing.T) {
		e := newCreditNoteCompanyEnv(t) // the fake return belongs to company 1
		rec, sess := e.do(t, http.MethodPost, "/finance/ar/credit-notes/from-return/9", url.Values{"reason": {"damaged"}}, "7", "2")
		requireErrorFlash(t, rec, sess)
		require.Len(t, e.repo.notes, 2, "no credit note may be created")
	})
}

// The same verbs succeed for the session company's own note, so the refusals
// above are about the company.
func TestCreditNoteHandlersActOnOwnCompanyNotes(t *testing.T) {
	e := newCreditNoteCompanyEnv(t)
	rec, _ := e.do(t, http.MethodGet, "/finance/ar/credit-notes/2", nil, "7", "2")
	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, rec.Body.String(), "CN-B")

	rec, _ = e.do(t, http.MethodGet, "/finance/ar/credit-notes/2/pdf", nil, "7", "2")
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, []string{"CN-B"}, e.pdf.rendered)

	rec, sess := e.do(t, http.MethodPost, "/finance/ar/credit-notes/2/post", url.Values{}, "7", "2")
	require.Equal(t, http.StatusSeeOther, rec.Code)
	require.Equal(t, "success", sess.PopFlash().Kind)
	require.Equal(t, ARCreditNoteStatusPosted, e.repo.notes[2].Status)

	rec, sess = e.do(t, http.MethodPost, "/finance/ar/credit-notes/1/void", url.Values{"reason": {"dup"}}, "7", "1")
	require.Equal(t, http.StatusSeeOther, rec.Code)
	require.Equal(t, "success", sess.PopFlash().Kind)
	require.Equal(t, ARCreditNoteStatusVoid, e.repo.notes[1].Status)

	e.returns.company = 2
	e.repo.customerCompany[5] = 2 // the return's customer and invoice are company 2's
	rec, sess = e.do(t, http.MethodPost, "/finance/ar/credit-notes/from-return/9", url.Values{"reason": {"damaged"}}, "7", "2")
	require.Equal(t, http.StatusSeeOther, rec.Code)
	require.Equal(t, "success", sess.PopFlash().Kind)
	require.Len(t, e.repo.notes, 3)
}

func TestCreditNoteListShowsOnlySessionCompany(t *testing.T) {
	e := newCreditNoteCompanyEnv(t)
	rec, _ := e.do(t, http.MethodGet, "/finance/ar/credit-notes", nil, "7", "2")
	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, rec.Body.String(), "CN-B")
	require.NotContains(t, rec.Body.String(), "CN-A")
	require.Equal(t, []int64{2}, e.repo.listCompanies)
}

func TestCreditNoteHandlersRequireSessionCompany(t *testing.T) {
	routes := []struct{ method, target string }{
		{http.MethodGet, "/finance/ar/credit-notes"},
		{http.MethodGet, "/finance/ar/credit-notes/2"},
		{http.MethodGet, "/finance/ar/credit-notes/2/pdf"},
		{http.MethodPost, "/finance/ar/credit-notes/from-return/9"},
		{http.MethodPost, "/finance/ar/credit-notes/2/post"},
		{http.MethodPost, "/finance/ar/credit-notes/2/void"},
	}
	for _, rt := range routes {
		t.Run(rt.method+" "+rt.target, func(t *testing.T) {
			e := newCreditNoteCompanyEnv(t)
			var form url.Values
			if rt.method == http.MethodPost {
				form = url.Values{"reason": {"x"}}
			}
			rec, _ := e.do(t, rt.method, rt.target, form, "7", "")
			require.Equal(t, http.StatusUnauthorized, rec.Code)
			require.Zero(t, e.returns.calls)
			require.Empty(t, e.pdf.rendered)
			require.Empty(t, e.repo.listCompanies)
			require.Len(t, e.repo.notes, 2)
			require.Equal(t, ARCreditNoteStatusDraft, e.repo.notes[2].Status)
		})
	}
}
