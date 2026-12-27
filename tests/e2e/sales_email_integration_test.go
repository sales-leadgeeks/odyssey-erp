//go:build integration

package e2e

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/hibiken/asynq"
	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/letterhead"
	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	"github.com/odyssey-erp/odyssey-erp/internal/sales"
	"github.com/odyssey-erp/odyssey-erp/internal/sales/orders"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
	"github.com/odyssey-erp/odyssey-erp/jobs"
)

// The TestSalesScopeEmail suites check the sales:order_email path against
// the real SQL: the worker reader is company scoped and the web handler built
// without a queue client refuses instead of reporting success.

type salesEmailPerms struct{ userID int64 }

func (p salesEmailPerms) EffectivePermissions(_ context.Context, userID int64) ([]string, error) {
	if userID != p.userID {
		return nil, nil
	}
	return []string{shared.PermSalesOrderView, shared.PermSalesOrderEdit}, nil
}

type salesEmailPDFClient struct{ html string }

func (c *salesEmailPDFClient) RenderHTML(_ context.Context, html string) ([]byte, error) {
	c.html = html
	return []byte("%PDF-sales-order"), nil
}

type salesEmailMailer struct {
	to, subject, filename string
	pdf                   []byte
}

func (m *salesEmailMailer) SendEmailWithPDF(_ context.Context, to, subject, _ string, pdf []byte, filename string) error {
	m.to, m.subject, m.pdf, m.filename = to, subject, pdf, filename
	return nil
}

func TestSalesScopeEmailOrderReader(t *testing.T) {
	p, f := newO2CFixture(t)
	ctx := context.Background()
	so := salesScopeDraftOrder(t, f, f.A, f.A.ProductID)
	_, err := p.Exec(ctx, `UPDATE customers SET email='buyer-a@example.test' WHERE id=$1`, f.A.CustomerID)
	require.NoError(t, err)

	reader := orders.NewEmailOrderReader(p)
	doc, err := reader.LoadSalesOrderEmail(ctx, f.A.ID, so.ID)
	require.NoError(t, err)
	require.Equal(t, so.DocNumber, doc.DocNumber)
	require.Equal(t, "buyer-a@example.test", doc.CustomerEmail)
	require.Len(t, doc.Lines, 1)

	_, err = reader.LoadSalesOrderEmail(ctx, f.B.ID, so.ID)
	require.ErrorIs(t, err, jobs.ErrSalesOrderEmailNotFound, "company B reads company A's order")

	client := &salesEmailPDFClient{}
	renderer, err := orders.NewSalesOrderPDFRenderer(client, letterhead.Head{Name: "PT Contoh"})
	require.NoError(t, err)
	mailer := &salesEmailMailer{}
	task, err := jobs.NewSalesOrderEmailTask(jobs.SalesOrderEmailPayload{CompanyID: f.A.ID, OrderID: so.ID, RequestedBy: f.A.UserID})
	require.NoError(t, err)
	handle := jobs.HandleSalesOrderEmailTask(slog.New(slog.NewTextHandler(io.Discard, nil)), reader, renderer, mailer)
	require.NoError(t, handle(ctx, task))
	require.Equal(t, "buyer-a@example.test", mailer.to)
	require.Equal(t, "Sales Order "+so.DocNumber, mailer.subject)
	require.Equal(t, so.DocNumber+".pdf", mailer.filename)
	require.Equal(t, []byte("%PDF-sales-order"), mailer.pdf)
	require.Contains(t, client.html, so.DocNumber)

	wrong, err := jobs.NewSalesOrderEmailTask(jobs.SalesOrderEmailPayload{CompanyID: f.B.ID, OrderID: so.ID})
	require.NoError(t, err)
	err = handle(ctx, wrong)
	require.ErrorIs(t, err, asynq.SkipRetry, "an order of another company is not retried")
}

// TestSalesScopeEmailHandlerWithoutQueue: sales.NewHandler with a nil
// *asynq.Client must not hand the order handler a typed-nil enqueuer.
func TestSalesScopeEmailHandlerWithoutQueue(t *testing.T) {
	p, f := newO2CFixture(t)
	ctx := context.Background()
	so := salesScopeDraftOrder(t, f, f.A, f.A.ProductID)
	_, err := p.Exec(ctx, `UPDATE customers SET email='buyer-a@example.test' WHERE id=$1`, f.A.CustomerID)
	require.NoError(t, err)

	templates, err := view.NewEngine()
	require.NoError(t, err)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	var noClient *asynq.Client
	h := sales.NewHandler(logger, sales.NewService(p), templates, shared.NewCSRFManager("o2c-secret"), nil,
		rbac.Middleware{Service: salesEmailPerms{userID: f.A.UserID}, Logger: logger}, noClient)
	sess := f.A.Session(t)
	r := chi.NewRouter()
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			next.ServeHTTP(w, req.WithContext(shared.ContextWithSession(req.Context(), sess)))
		})
	})
	r.Route("/sales", h.MountRoutes)

	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/sales/orders/"+strconv.FormatInt(so.ID, 10)+"/email", nil))
	require.Equal(t, http.StatusSeeOther, rec.Code, rec.Body.String())
	flash := sess.PopFlash()
	require.NotNil(t, flash)
	require.Equal(t, "error", flash.Kind, flash.Message)
	require.Equal(t, "Email delivery is not configured", flash.Message)
}
