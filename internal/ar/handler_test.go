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
	"github.com/odyssey-erp/odyssey-erp/internal/letterhead"
	"github.com/odyssey-erp/odyssey-erp/internal/notifications"
	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

type arPermissionReader struct{ permissions []string }

func (p arPermissionReader) EffectivePermissions(context.Context, int64) ([]string, error) {
	return p.permissions, nil
}

func arRequest(t *testing.T, method, path string) *http.Request {
	t.Helper()
	manager := shared.NewSessionManager(nil, "session", "secret", time.Hour, false)
	req := httptest.NewRequest(method, path, strings.NewReader(""))
	session, err := manager.Load(req.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	session.SetUser("7")
	session.Set("company_id", "1")
	return req.WithContext(shared.ContextWithSession(req.Context(), session))
}

func TestCreditNoteRouteRequiresPermission(t *testing.T) {
	router := chi.NewRouter()
	handler := NewHandler(slog.Default(), &Service{}, nil, nil, nil, rbac.Middleware{Service: arPermissionReader{}}, nil)
	router.Route("/finance/ar", handler.MountRoutes)

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, arRequest(t, http.MethodGet, "/finance/ar/credit-notes/1"))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
}

// withCompanySession attaches a session of user 7 with company 1 active.
func withCompanySession(t *testing.T, req *http.Request) *http.Request {
	t.Helper()
	sess, err := shared.NewSessionManager(nil, "session", "secret", time.Hour, false).Load(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	sess.SetUser("7")
	sess.Set("company_id", "1")
	return req.WithContext(shared.ContextWithSession(req.Context(), sess))
}

func TestShowCreditNoteRendersSSR(t *testing.T) {
	templates, err := view.NewEngine()
	if err != nil {
		t.Fatal(err)
	}
	repo := newCreditNoteMemoryRepo()
	repo.notes[1] = &ARCreditNote{ID: 1, Number: "CN-1", CustomerID: 5, ARInvoiceID: 9, Currency: "IDR", Reason: "Damaged", Status: ARCreditNoteStatusDraft}
	repo.lines[1] = []ARCreditNoteLine{{ID: 11, ARCreditNoteID: 1, ProductID: 7, Description: "Returned part", Quantity: 2, UnitPrice: 15, Total: 30}}
	handler := NewHandler(slog.Default(), &Service{creditNotes: repo}, templates, shared.NewCSRFManager("secret"), nil, rbac.Middleware{Service: arPermissionReader{permissions: []string{"finance.ar.credit_note.view"}}}, nil)

	req := withCompanySession(t, httptest.NewRequest(http.MethodGet, "/finance/ar/credit-notes/1", nil))
	route := chi.NewRouteContext()
	route.URLParams.Add("id", "1")
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, route))

	rec := httptest.NewRecorder()
	handler.showCreditNote(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "CN-1") {
		t.Fatalf("rendered body did not include credit note number: %s", rec.Body.String())
	}
}

type creditNotePDFFake struct{}

func (creditNotePDFFake) RenderHTML(context.Context, string) ([]byte, error) {
	return []byte("pdf-bytes"), nil
}

func TestCreditNotePDFDownloadReturnsPDF(t *testing.T) {
	repo := newCreditNoteMemoryRepo()
	repo.notes[1] = &ARCreditNote{ID: 1, Number: "CN-2", CustomerID: 5, ARInvoiceID: 9, Currency: "IDR", Reason: "Damaged", Status: ARCreditNoteStatusDraft}
	repo.lines[1] = []ARCreditNoteLine{{ID: 11, ARCreditNoteID: 1, ProductID: 7, Description: "Returned part", Quantity: 2, UnitPrice: 15, Total: 30}}
	handler := NewHandler(slog.Default(), &Service{creditNotes: repo}, nil, nil, nil, rbac.Middleware{}, nil)
	renderer, err := NewCreditNotePDFRenderer(creditNotePDFFake{}, letterhead.Head{Name: "PT Contoh"})
	if err != nil {
		t.Fatal(err)
	}
	handler.SetCreditNotePDFRenderer(renderer)

	req := withCompanySession(t, httptest.NewRequest(http.MethodGet, "/finance/ar/credit-notes/1/pdf", nil))
	route := chi.NewRouteContext()
	route.URLParams.Add("id", "1")
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, route))
	rec := httptest.NewRecorder()

	handler.creditNotePDFDownload(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Content-Type"); got != "application/pdf" {
		t.Fatalf("content-type=%q", got)
	}
	if got := rec.Header().Get("Content-Disposition"); got != `attachment; filename="CN-2.pdf"` {
		t.Fatalf("content-disposition=%q", got)
	}
	if body := rec.Body.String(); body != "pdf-bytes" {
		t.Fatalf("pdf body=%q", body)
	}
}

func TestPostInvoiceDispatchesNotification(t *testing.T) {
	repo := newMemoryARRepo()
	repo.invoices[1] = &ARInvoice{ID: 1, Number: "INV-1", CustomerID: 5, Currency: "IDR", Status: ARStatusDraft}
	store := &arNotificationsStore{}
	dispatcher := notifications.NewDispatcher(notifications.NewService(store), arNotificationPrefs{channels: notifications.Channels{InApp: true, Email: false}}, nil, nil)
	handler := &Handler{service: &Service{repo: repo}, notifications: dispatcher}

	manager := shared.NewSessionManager(nil, "session", "secret", time.Hour, false)
	req := httptest.NewRequest(http.MethodPost, "/finance/ar/invoices/1/post", nil)
	sess, err := manager.Load(context.Background(), req)
	if err != nil {
		t.Fatalf("load session: %v", err)
	}
	sess.SetUser("7")
	sess.Set("company_id", "1")
	req = req.WithContext(shared.ContextWithSession(req.Context(), sess))
	route := chi.NewRouteContext()
	route.URLParams.Add("id", "1")
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, route))

	rec := httptest.NewRecorder()
	handler.postInvoice(rec, req)

	if rec.Code != http.StatusSeeOther {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if len(store.items) != 1 {
		t.Fatalf("notifications=%d", len(store.items))
	}
	if store.items[0].Type != notifications.TypeInvoiceIssued {
		t.Fatalf("type=%s", store.items[0].Type)
	}
}

type arNotificationPrefs struct {
	channels notifications.Channels
}

func (p arNotificationPrefs) Channels(context.Context, int64, string) (notifications.Channels, error) {
	return p.channels, nil
}

func (arNotificationPrefs) UserEmail(context.Context, int64) (string, error) { return "", nil }
func (arNotificationPrefs) UserPhone(context.Context, int64) (string, error) { return "", nil }

type arNotificationsStore struct {
	items []notifications.Notification
}

func (s *arNotificationsStore) Create(_ context.Context, n notifications.Notification) (notifications.Notification, error) {
	n.ID = int64(len(s.items) + 1)
	s.items = append(s.items, n)
	return n, nil
}

func (s *arNotificationsStore) ListRecent(context.Context, int64, int) ([]notifications.Notification, error) {
	return nil, nil
}

func (s *arNotificationsStore) ListUnread(context.Context, int64, int) ([]notifications.Notification, error) {
	return nil, nil
}

func (s *arNotificationsStore) UnreadCount(context.Context, int64) (int64, error) {
	return 0, nil
}

func (s *arNotificationsStore) MarkRead(context.Context, int64, int64, time.Time) (bool, error) {
	return false, nil
}

func (s *arNotificationsStore) MarkAllRead(context.Context, int64, time.Time) (int64, error) {
	return 0, nil
}

// TestCreateARInvoiceFormPassesNumber: the invoice form's number, subtotal and
// tax_amount fields reach the service (J-AR-001 posts number=CERT-AR-<nanos>).
func TestCreateARInvoiceFormPassesNumber(t *testing.T) {
	tests := []struct {
		name         string
		form         url.Values
		wantNumber   string
		wantSubtotal float64
		wantTax      float64
	}{
		{
			name:         "number and total only",
			form:         url.Values{"number": {" CERT-AR-1 "}, "customer_id": {"5"}, "currency": {"IDR"}, "total": {"1500"}, "due_date": {"2026-12-31"}},
			wantNumber:   "CERT-AR-1",
			wantSubtotal: 1500,
		},
		{
			name:         "explicit subtotal and tax",
			form:         url.Values{"number": {"CERT-AR-2"}, "customer_id": {"5"}, "currency": {"IDR"}, "subtotal": {"1000"}, "tax_amount": {"110"}, "total": {"1110"}, "due_date": {"2026-12-31"}},
			wantNumber:   "CERT-AR-2",
			wantSubtotal: 1000,
			wantTax:      110,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			repo := newMemoryARRepo()
			handler := &Handler{service: &Service{repo: repo}, logger: slog.Default()}

			req := arRequest(t, http.MethodPost, "/finance/ar/invoices")
			req.Body = io.NopCloser(strings.NewReader(tc.form.Encode()))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			rec := httptest.NewRecorder()
			handler.createARInvoice(rec, req)

			if rec.Code != http.StatusSeeOther {
				t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
			}
			inv := repo.invoices[1]
			if inv == nil {
				t.Fatal("no invoice created")
			}
			if inv.Number != tc.wantNumber {
				t.Fatalf("number=%q want %q", inv.Number, tc.wantNumber)
			}
			if inv.Subtotal != tc.wantSubtotal || inv.TaxAmount != tc.wantTax {
				t.Fatalf("subtotal=%v tax=%v want %v/%v", inv.Subtotal, inv.TaxAmount, tc.wantSubtotal, tc.wantTax)
			}
		})
	}
}
