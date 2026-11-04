package orders

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/hibiken/asynq"
	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	"github.com/odyssey-erp/odyssey-erp/internal/sales/customers"
	"github.com/odyssey-erp/odyssey-erp/internal/sales/quotations"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// emailCustomerRepo serves customer 5 of company 1 with the given email.
type emailCustomerRepo struct {
	customers.Repository
	email *string
}

func (m *emailCustomerRepo) Get(_ context.Context, companyID, id int64) (*customers.Customer, error) {
	if id != 5 {
		return nil, customers.ErrNotFound
	}
	return &customers.Customer{ID: id, CompanyID: 1, Name: "Acme", Email: m.email}, nil
}

type recordingEnqueuer struct {
	tasks []*asynq.Task
	err   error
}

func (r *recordingEnqueuer) EnqueueContext(_ context.Context, task *asynq.Task, _ ...asynq.Option) (*asynq.TaskInfo, error) {
	r.tasks = append(r.tasks, task)
	if r.err != nil {
		return nil, r.err
	}
	return &asynq.TaskInfo{ID: "t1"}, nil
}

func strPtr(s string) *string { return &s }

// emailOrder posts /orders/1/email as user 7 of company 1 and returns the
// response and the flash it left.
func emailOrder(t *testing.T, order *SalesOrder, email *string, enq TaskEnqueuer) (*httptest.ResponseRecorder, *shared.FlashMessage) {
	t.Helper()
	repo := newMemoryRepo()
	repo.orders[order.ID] = order
	custRepo := &emailCustomerRepo{email: email}
	quoteRepo := &mockQuoteRepo{}
	templates, err := testTemplates()
	require.NoError(t, err)
	h := NewHandler(slog.New(slog.NewTextHandler(io.Discard, nil)),
		NewService(repo, custRepo, quoteRepo), customers.NewService(custRepo), quotations.NewService(quoteRepo, custRepo), nil,
		templates, shared.NewCSRFManager("secret"), rbac.Middleware{}, enq)
	r := chi.NewRouter()
	r.Post("/orders/{id}/email", h.EmailOrder)

	req := sessionRequest(t, http.MethodPost, "/orders/1/email", nil, "7", "1")
	sess := shared.SessionFromContext(req.Context())
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec, sess.PopFlash()
}

func TestEmailOrderEnqueuesCompanyScopedTask(t *testing.T) {
	enq := &recordingEnqueuer{}
	rec, flash := emailOrder(t, &SalesOrder{ID: 1, CompanyID: 1, CustomerID: 5, DocNumber: "SO-1", Status: SalesOrderStatusConfirmed}, strPtr("buyer@acme.test"), enq)
	require.Equal(t, http.StatusSeeOther, rec.Code)
	require.Equal(t, "/sales/orders/1", rec.Header().Get("Location"))
	require.NotNil(t, flash)
	require.Equal(t, "success", flash.Kind)

	require.Len(t, enq.tasks, 1)
	require.Equal(t, "sales:order_email", enq.tasks[0].Type())
	var payload map[string]any
	require.NoError(t, json.Unmarshal(enq.tasks[0].Payload(), &payload))
	require.Equal(t, map[string]any{"company_id": float64(1), "order_id": float64(1), "requested_by": float64(7)}, payload)
}

func TestEmailOrderRefusesWithoutEnqueue(t *testing.T) {
	cases := []struct {
		name    string
		order   *SalesOrder
		email   *string
		enqErr  error
		nilEnq  bool
		message string
	}{
		{name: "nil customer email", order: &SalesOrder{ID: 1, CompanyID: 1, CustomerID: 5, DocNumber: "SO-1"}, email: nil, message: "Customer has no email address"},
		{name: "blank customer email", order: &SalesOrder{ID: 1, CompanyID: 1, CustomerID: 5, DocNumber: "SO-1"}, email: strPtr("   "), message: "Customer has no email address"},
		{name: "order of another company", order: &SalesOrder{ID: 1, CompanyID: 2, CustomerID: 5, DocNumber: "SO-1"}, email: strPtr("buyer@acme.test")},
		{name: "customer not found", order: &SalesOrder{ID: 1, CompanyID: 1, CustomerID: 6, DocNumber: "SO-1"}, email: strPtr("buyer@acme.test")},
		{name: "queue not configured", order: &SalesOrder{ID: 1, CompanyID: 1, CustomerID: 5, DocNumber: "SO-1"}, email: strPtr("buyer@acme.test"), nilEnq: true},
		{name: "enqueue fails", order: &SalesOrder{ID: 1, CompanyID: 1, CustomerID: 5, DocNumber: "SO-1"}, email: strPtr("buyer@acme.test"), enqErr: errors.New("redis down"), message: "Failed to queue email"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			enq := &recordingEnqueuer{err: tc.enqErr}
			var e TaskEnqueuer = enq
			if tc.nilEnq {
				e = nil
			}
			rec, flash := emailOrder(t, tc.order, tc.email, e)
			require.Equal(t, http.StatusSeeOther, rec.Code)
			require.NotNil(t, flash)
			require.Equal(t, "error", flash.Kind, "flash %q", flash.Message)
			if tc.message != "" {
				require.Equal(t, tc.message, flash.Message)
			}
			if tc.enqErr == nil {
				require.Empty(t, enq.tasks)
			}
		})
	}
}
