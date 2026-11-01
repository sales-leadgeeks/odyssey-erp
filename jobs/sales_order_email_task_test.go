package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"testing"

	"github.com/hibiken/asynq"
	"github.com/stretchr/testify/require"
)

type fakeSalesOrderReader struct {
	doc   SalesOrderEmailDocument
	err   error
	calls [][2]int64
}

func (f *fakeSalesOrderReader) LoadSalesOrderEmail(_ context.Context, companyID, orderID int64) (SalesOrderEmailDocument, error) {
	f.calls = append(f.calls, [2]int64{companyID, orderID})
	return f.doc, f.err
}

type fakeSalesOrderRenderer struct {
	pdf  []byte
	err  error
	docs []SalesOrderEmailDocument
}

func (f *fakeSalesOrderRenderer) RenderSalesOrderPDF(_ context.Context, doc SalesOrderEmailDocument) ([]byte, error) {
	f.docs = append(f.docs, doc)
	return f.pdf, f.err
}

type sentPDF struct {
	to, subject, body, filename string
	pdf                         []byte
}

type fakePDFMailer struct {
	err  error
	sent []sentPDF
}

func (f *fakePDFMailer) SendEmailWithPDF(_ context.Context, to, subject, body string, pdf []byte, filename string) error {
	f.sent = append(f.sent, sentPDF{to: to, subject: subject, body: body, pdf: pdf, filename: filename})
	return f.err
}

func salesOrderEmailTask(t *testing.T, p SalesOrderEmailPayload) *asynq.Task {
	t.Helper()
	task, err := NewSalesOrderEmailTask(p)
	require.NoError(t, err)
	return task
}

func TestNewSalesOrderEmailTaskCarriesIDsOnly(t *testing.T) {
	task := salesOrderEmailTask(t, SalesOrderEmailPayload{CompanyID: 3, OrderID: 9, RequestedBy: 7})
	require.Equal(t, "sales:order_email", task.Type())
	var raw map[string]any
	require.NoError(t, json.Unmarshal(task.Payload(), &raw))
	require.Equal(t, map[string]any{"company_id": float64(3), "order_id": float64(9), "requested_by": float64(7)}, raw)
}

func TestHandleSalesOrderEmailTaskSendsPDFToCustomer(t *testing.T) {
	reader := &fakeSalesOrderReader{doc: SalesOrderEmailDocument{CompanyID: 3, OrderID: 9, DocNumber: "SO-202611-0001", CustomerName: "Acme <Co>", CustomerEmail: " buyer@acme.test "}}
	pdf := []byte("%PDF-1.7 sales order bytes")
	renderer := &fakeSalesOrderRenderer{pdf: pdf}
	mailer := &fakePDFMailer{}
	h := HandleSalesOrderEmailTask(slog.New(slog.NewTextHandler(io.Discard, nil)), reader, renderer, mailer)

	err := h(context.Background(), salesOrderEmailTask(t, SalesOrderEmailPayload{CompanyID: 3, OrderID: 9, RequestedBy: 7}))
	require.NoError(t, err)
	require.Equal(t, [][2]int64{{3, 9}}, reader.calls)
	require.Len(t, renderer.docs, 1)
	require.Equal(t, "SO-202611-0001", renderer.docs[0].DocNumber)
	require.Len(t, mailer.sent, 1)
	sent := mailer.sent[0]
	require.Equal(t, "buyer@acme.test", sent.to)
	require.Equal(t, "Sales Order SO-202611-0001", sent.subject)
	require.Equal(t, "SO-202611-0001.pdf", sent.filename)
	require.Equal(t, pdf, sent.pdf)
	require.Contains(t, sent.body, "SO-202611-0001")
	require.Contains(t, sent.body, "Acme &lt;Co&gt;")
	require.NotContains(t, sent.body, "<Co>")
}

func TestHandleSalesOrderEmailTaskRetryClassification(t *testing.T) {
	valid := SalesOrderEmailDocument{CompanyID: 3, OrderID: 9, DocNumber: "SO-1", CustomerEmail: "buyer@acme.test"}
	transport := errors.New("dial tcp: connection refused")
	cases := []struct {
		name      string
		payload   []byte
		reader    *fakeSalesOrderReader
		renderer  *fakeSalesOrderRenderer
		mailer    *fakePDFMailer
		nilMailer bool
		skipRetry bool
		wantErrIs error
		wantSends int
	}{
		{name: "malformed payload", payload: []byte("{"), skipRetry: true},
		{name: "missing company", payload: []byte(`{"order_id":9}`), skipRetry: true},
		{name: "missing order", payload: []byte(`{"company_id":3}`), skipRetry: true},
		{name: "order not found for company", reader: &fakeSalesOrderReader{err: fmt.Errorf("%w: order 9", ErrSalesOrderEmailNotFound)}, skipRetry: true},
		{name: "blank customer email", reader: &fakeSalesOrderReader{doc: SalesOrderEmailDocument{DocNumber: "SO-1", CustomerEmail: "  "}}, skipRetry: true},
		{name: "mailer not configured", nilMailer: true, skipRetry: true},
		{name: "database error retries", reader: &fakeSalesOrderReader{err: transport}, wantErrIs: transport},
		{name: "gotenberg error retries", renderer: &fakeSalesOrderRenderer{err: transport}, wantErrIs: transport},
		{name: "smtp error retries", mailer: &fakePDFMailer{err: transport}, wantErrIs: transport, wantSends: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.reader == nil {
				tc.reader = &fakeSalesOrderReader{doc: valid}
			}
			if tc.renderer == nil {
				tc.renderer = &fakeSalesOrderRenderer{pdf: []byte("%PDF")}
			}
			if tc.mailer == nil {
				tc.mailer = &fakePDFMailer{}
			}
			var mailer PDFMailer = tc.mailer
			if tc.nilMailer {
				mailer = nil
			}
			payload := tc.payload
			if payload == nil {
				payload = []byte(`{"company_id":3,"order_id":9,"requested_by":7}`)
			}
			h := HandleSalesOrderEmailTask(slog.New(slog.NewTextHandler(io.Discard, nil)), tc.reader, tc.renderer, mailer)
			err := h(context.Background(), asynq.NewTask(TypeSalesOrderEmail, payload))
			require.Error(t, err)
			require.Equal(t, tc.skipRetry, errors.Is(err, asynq.SkipRetry), "SkipRetry for %v", err)
			if tc.wantErrIs != nil {
				require.ErrorIs(t, err, tc.wantErrIs)
			}
			require.Len(t, tc.mailer.sent, tc.wantSends)
		})
	}
}

func TestNewWorkerRegistersSalesOrderEmail(t *testing.T) {
	reader := &fakeSalesOrderReader{doc: SalesOrderEmailDocument{DocNumber: "SO-1", CustomerEmail: "buyer@acme.test"}}
	mailer := &fakePDFMailer{}
	w, err := NewWorker(WorkerConfig{
		RedisOpts:       asynq.RedisClientOpt{Addr: "127.0.0.1:0"},
		SalesOrderEmail: SalesOrderEmailConfig{Reader: reader, Renderer: &fakeSalesOrderRenderer{pdf: []byte("%PDF")}, Mailer: mailer},
	})
	require.NoError(t, err)
	require.NoError(t, w.mux.ProcessTask(context.Background(), salesOrderEmailTask(t, SalesOrderEmailPayload{CompanyID: 3, OrderID: 9})))
	require.Len(t, mailer.sent, 1)

	unwired, err := NewWorker(WorkerConfig{RedisOpts: asynq.RedisClientOpt{Addr: "127.0.0.1:0"}})
	require.NoError(t, err)
	require.Error(t, unwired.mux.ProcessTask(context.Background(), salesOrderEmailTask(t, SalesOrderEmailPayload{CompanyID: 3, OrderID: 9})))
}
