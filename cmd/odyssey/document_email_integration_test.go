//go:build integration

package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"testing"
	"time"

	"github.com/hibiken/asynq"
	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/docmail"
	"github.com/odyssey-erp/odyssey-erp/internal/letterhead"
	"github.com/odyssey-erp/odyssey-erp/internal/procurement"
	"github.com/odyssey-erp/odyssey-erp/jobs"
)

type htmlPDF struct{ html string }

func (p *htmlPDF) RenderHTML(_ context.Context, html string) ([]byte, error) {
	p.html = html
	return []byte("%PDF-1.4 " + html), nil
}

type mailbox struct{ to, subject, body, filename string }

func (m *mailbox) SendEmailWithPDF(_ context.Context, to, subject, body string, _ []byte, filename string) error {
	*m = mailbox{to, subject, body, filename}
	return nil
}

// TestDocumentEmailReachesTheRightParty presses the Email button, takes the
// task the server queued and runs the worker's handler on it.
func TestDocumentEmailReachesTheRightParty(t *testing.T) {
	f := newHTTPSuite(t)
	company, customer, supplier := f.company("A")
	other, _, foreignSupplier := f.company("B")
	f.user("clerk", company, "finance.ar.edit", "finance.ar.view", "procurement.edit", "procurement.view")
	f.user("outsider", other, "finance.ar.edit", "finance.ar.view", "procurement.edit", "procurement.view")
	f.user("reader", company, "finance.ar.view", "procurement.view")
	unit := f.id(`INSERT INTO units(code,name) VALUES($1,'Unit') RETURNING id`, "U"+f.suffix)
	category := f.id(`INSERT INTO categories(code,name) VALUES($1,'x') RETURNING id`, "C"+f.suffix)
	product := f.id(`INSERT INTO products(sku,name,category_id,unit_id,price,company_id) VALUES($1,'Baut <M8>',$2,$3,1,$4) RETURNING id`, "P"+f.suffix, category, unit, company)
	tax := f.id(`INSERT INTO taxes(code,name,rate) VALUES($1,'suite',10) RETURNING id`, "T"+f.suffix)

	invoice := f.id(`INSERT INTO ar_invoices(number,customer_id,subtotal,tax_amount,total,status,due_at) VALUES($1,$2,1000,110,1110,'DRAFT','2095-02-03') RETURNING id`, "INV/"+f.suffix+"/1", customer)
	f.exec(`INSERT INTO ar_invoice_lines(ar_invoice_id,product_id,description,quantity,unit_price,discount_pct,tax_pct,subtotal,tax_amount,total) VALUES($1,$2,'',2,500,0,11,1000,110,1110)`, invoice, product)
	order := f.id(`INSERT INTO pos(number,supplier_id,status,company_id,expected_date,note) VALUES($1,$2,'APPROVED',$3,'2095-03-04','Kirim pagi') RETURNING id`, "PO/"+f.suffix, supplier, company)
	f.exec(`INSERT INTO po_lines(po_id,product_id,qty,price,tax_id) VALUES($1,$2,3,100,$3)`, order, product, tax)

	inspector := asynq.NewInspector(asynq.RedisClientOpt{Addr: f.redis})
	t.Cleanup(func() { _ = inspector.Close() })
	queued := func() []*asynq.TaskInfo {
		tasks, err := inspector.ListPendingTasks(jobs.QueueDefault)
		if err != nil {
			return nil
		}
		return tasks
	}
	clerk, outsider, reader := f.signIn("clerk"), f.signIn("outsider"), f.signIn("reader")
	invoicePath, orderPath := fmt.Sprintf("/finance/ar/invoices/%d/email", invoice), fmt.Sprintf("/procurement/pos/%d/email", order)
	send := func(c *sweepClient, path string) int { return c.do(http.MethodPost, path, nil, nil).Code }

	send(clerk, invoicePath)
	require.Empty(t, queued(), "a draft is not sent")
	f.exec(`UPDATE ar_invoices SET status='POSTED' WHERE id=$1`, invoice)
	send(clerk, invoicePath)
	require.Empty(t, queued(), "the customer has no address")
	f.exec(`UPDATE customers SET email='Billing@Example.test', city='Kediri' WHERE id=$1`, customer)
	f.exec(`UPDATE suppliers SET email='orders@example.test' WHERE id=$1`, supplier)
	for _, path := range []string{invoicePath, orderPath} {
		require.Equal(t, http.StatusForbidden, send(reader, path))
		send(outsider, path)
	}
	require.Empty(t, queued(), "neither a reader nor another company sends anything")

	page := clerk.do(http.MethodGet, fmt.Sprintf("/finance/ar/invoices/%d", invoice), nil, nil).Body.String()
	require.Contains(t, page, `action="`+invoicePath+`"`)
	key := regexp.MustCompile(`name="once" value="([0-9a-f-]{36})"`).FindStringSubmatch(page)
	require.NotNil(t, key, "the page has a key of its own")
	for range 2 {
		require.Equal(t, http.StatusSeeOther, clerk.do(http.MethodPost, invoicePath, url.Values{"once": {key[1]}}, nil).Code)
	}
	require.Len(t, queued(), 1, "however long the second click takes")
	require.Contains(t, queued()[0].ID, key[1])
	require.Equal(t, http.StatusSeeOther, send(clerk, orderPath))
	send(clerk, orderPath)
	tasks := queued()
	require.Len(t, tasks, 2, "a second click while the first mail waits adds none")

	// An order that names another company's supplier goes to nobody, and neither
	// does one whose supplier has no usable address.
	f.exec(`UPDATE suppliers SET email='foreign@example.test' WHERE id=$1`, foreignSupplier)
	stray := f.id(`INSERT INTO pos(number,supplier_id,status,company_id,note) VALUES($1,$2,'APPROVED',$3,'') RETURNING id`, "PO2/"+f.suffix, foreignSupplier, company)
	broken := f.id(`INSERT INTO suppliers(code,name,company_id,email) VALUES($1,$1,$2,'not an address') RETURNING id`, "BR"+f.suffix, company)
	unreachable := f.id(`INSERT INTO pos(number,supplier_id,status,company_id,note) VALUES($1,$2,'APPROVED',$3,'') RETURNING id`, "PO3/"+f.suffix, broken, company)
	for _, id := range []int64{stray, unreachable} {
		send(clerk, fmt.Sprintf("/procurement/pos/%d/email", id))
	}
	require.Len(t, queued(), 2)

	pdf := &htmlPDF{}
	renderer, err := docmail.NewRenderer(pdf, letterhead.NewReader(f.pool))
	require.NoError(t, err)
	box := &mailbox{}
	handle := jobs.HandleDocumentEmailTask(slog.New(slog.NewTextHandler(io.Discard, nil)), docmail.NewReader(f.pool), renderer, box)
	got := map[string]string{}
	for _, task := range tasks {
		require.Equal(t, jobs.TypeDocumentEmail, task.Type)
		require.NotContains(t, string(task.Payload), "example.test", "the queue holds ids, not addresses")
		require.NoError(t, handle(t.Context(), asynq.NewTask(task.Type, task.Payload)))
		got[box.to] = box.filename + "|" + pdf.html
	}
	bill := got["Billing@Example.test"]
	require.Contains(t, bill, "INV-"+f.suffix+"-1.pdf|")
	for _, want := range []string{"Baut &lt;M8&gt;", "500.00", "110.00", "IDR 1110.00", "2095-02-03", "Kediri"} {
		require.Contains(t, bill, want)
	}
	po := got["orders@example.test"]
	for _, want := range []string{"IDR 300.00", "IDR 30.00", "IDR 330.00", "2095-03-04", "Kirim pagi"} {
		require.Contains(t, po, want)
	}

	// A mail that failed for good does not stop the next attempt.
	for _, task := range tasks {
		require.NoError(t, inspector.ArchiveTask(jobs.QueueDefault, task.ID))
	}
	require.Eventually(t, func() bool { send(clerk, orderPath); return len(queued()) == 1 }, 15*time.Second, 2*time.Second)

	// Voided between the click and the delivery.
	f.exec(`UPDATE ar_invoices SET status='VOID' WHERE id=$1`, invoice)
	*box = mailbox{}
	err = handle(t.Context(), asynq.NewTask(tasks[0].Type, []byte(fmt.Sprintf(`{"kind":"ar_invoice","company_id":%d,"document_id":%d}`, company, invoice))))
	require.ErrorIs(t, err, asynq.SkipRetry)
	require.Empty(t, box.to)
}

// TestARInvoiceFormCreatesAnInvoice submits the form exactly where the page
// says it goes.
func TestARInvoiceFormCreatesAnInvoice(t *testing.T) {
	f := newHTTPSuite(t)
	company, _, _ := f.company("A")
	f.user("clerk", company, "finance.ar.edit", "finance.ar.view")
	c := f.signIn("clerk")
	for page, action := range map[string]string{"/finance/ar/invoices/new": "/finance/ar/invoices", "/finance/ar/payments/new": "/finance/ar/payments"} {
		w := c.do(http.MethodGet, page, nil, nil)
		require.Equal(t, http.StatusOK, w.Code)
		require.Contains(t, w.Body.String(), `action="`+action+`"`)
		require.NotEqual(t, http.StatusMethodNotAllowed, c.do(http.MethodPost, action, nil, nil).Code)
	}
}

func TestPurchaseRequestsUseTheCompanysSuppliersAndProducts(t *testing.T) {
	f := newHTTPSuite(t)
	company, _, supplier := f.company("A")
	other, _, foreignSupplier := f.company("B")
	clerk := f.user("clerk", company, "procurement.edit", "procurement.view")
	unit := f.id(`INSERT INTO units(code,name) VALUES($1,'Unit') RETURNING id`, "U"+f.suffix)
	category := f.id(`INSERT INTO categories(code,name) VALUES($1,'x') RETURNING id`, "C"+f.suffix)
	product := func(name string, owner any) int64 {
		return f.id(`INSERT INTO products(sku,name,category_id,unit_id,price,company_id) VALUES($1,$1,$2,$3,1,$4) RETURNING id`, name+f.suffix, category, unit, owner)
	}
	ours, shared, theirs := product("O", company), product("S", nil), product("T", other)
	service := procurement.NewService(slog.New(slog.NewTextHandler(io.Discard, nil)), procurement.NewRepository(f.pool), nil, nil, nil, nil, nil)
	create := func(supplier, product int64) error {
		_, err := service.CreatePurchaseRequest(t.Context(), procurement.CreatePRInput{CompanyID: company, SupplierID: supplier, RequestBy: clerk, Lines: []procurement.PRLineInput{{ProductID: product, Qty: 1}}})
		return err
	}
	require.NoError(t, create(supplier, ours))
	require.NoError(t, create(supplier, shared))
	require.ErrorIs(t, create(foreignSupplier, ours), procurement.ErrValidation)
	require.ErrorIs(t, create(supplier, theirs), procurement.ErrValidation)
	require.EqualValues(t, 2, f.id(`SELECT COUNT(*) FROM prs WHERE company_id=$1`, company))

	// The same holds for requests for quotation and for a request made before.
	sharedSupplier := f.id(`INSERT INTO suppliers(code,name) VALUES($1,'Shared') RETURNING id`, "SH"+f.suffix)
	sourcing := procurement.NewSourcingRepository(f.pool)
	quote := func(number string, supplier, product int64) error {
		_, err := sourcing.CreateRFQ(t.Context(), procurement.RFQ{CompanyID: company, Number: number + f.suffix, Currency: "IDR", ResponseDueAt: time.Now().Add(time.Hour), CreatedBy: clerk,
			Weights: procurement.DefaultRFQWeights(), Lines: []procurement.RFQLine{{ProductID: product, Quantity: "1", LineOrder: 1}}, Suppliers: []int64{supplier}})
		return err
	}
	require.NoError(t, quote("Q1", sharedSupplier, ours))
	require.ErrorIs(t, quote("Q2", supplier, theirs), procurement.ErrValidation)
	require.ErrorIs(t, quote("Q3", foreignSupplier, ours), procurement.ErrValidation)
	warehouse := f.warehouse(company, "W")
	old := f.id(`INSERT INTO prs(number,supplier_id,request_by,status,company_id) VALUES($1,$2,$3,'SUBMITTED',$4) RETURNING id`, "OLD"+f.suffix, supplier, clerk, company)
	f.exec(`INSERT INTO pr_lines(pr_id,product_id,qty,note) VALUES($1,$2,1,'')`, old, theirs)
	_, err := service.CreatePurchaseOrder(t.Context(), procurement.CreatePOInput{CompanyID: company, PRID: old, ExpectedWarehouseID: warehouse})
	require.ErrorIs(t, err, procurement.ErrValidation)
	require.Zero(t, f.id(`SELECT COUNT(*) FROM pos WHERE company_id=$1`, company))
}
