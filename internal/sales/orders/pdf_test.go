package orders

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/letterhead"
	"github.com/odyssey-erp/odyssey-erp/internal/sales/customers"
	"github.com/odyssey-erp/odyssey-erp/jobs"
)

type capturePDFClient struct {
	html string
	pdf  []byte
}

func (c *capturePDFClient) RenderHTML(_ context.Context, html string) ([]byte, error) {
	c.html = html
	return c.pdf, nil
}

// TestSalesOrderPDFTemplateRendersSampleOrder parses the embedded template
// and renders a sample order (escaping customer-controlled text).
func TestSalesOrderPDFTemplateRendersSampleOrder(t *testing.T) {
	client := &capturePDFClient{pdf: []byte("%PDF-1.7")}
	renderer, err := NewSalesOrderPDFRenderer(client, letterhead.Head{Name: "PT Contoh"})
	require.NoError(t, err)
	delivery := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	pdf, err := renderer.RenderSalesOrderPDF(context.Background(), jobs.SalesOrderEmailDocument{
		DocNumber: "SO-202611-0001", Status: "CONFIRMED", OrderDate: time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC),
		ExpectedDeliveryDate: &delivery, Currency: "IDR", Subtotal: 200, TaxAmount: 22, TotalAmount: 222, Notes: "Deliver <before> noon",
		CustomerCode: "CUST-0001", CustomerName: "Acme & Co", CustomerAddress: []string{"Jl. Sudirman 1", "Jakarta 10220", "ID"},
		Lines: []jobs.SalesOrderEmailLine{{Description: "Widget", Quantity: 2, UOM: "PCS", UnitPrice: 100, TaxPercent: 11, TaxAmount: 22, LineTotal: 222}},
	})
	require.NoError(t, err)
	require.Equal(t, []byte("%PDF-1.7"), pdf)
	for _, want := range []string{"Sales Order SO-202611-0001", "2026-11-01", "2026-11-20", "Acme &amp; Co", "CUST-0001", "Jakarta 10220", "Widget", "IDR 222.00", "Deliver &lt;before&gt; noon"} {
		require.Contains(t, client.html, want)
	}
}

func TestNewSalesOrderPDFRendererRequiresClient(t *testing.T) {
	_, err := NewSalesOrderPDFRenderer(nil, letterhead.Head{Name: "PT Contoh"})
	require.Error(t, err)
}

// scopedEmailCustomerRepo serves customers by id with their company.
type scopedEmailCustomerRepo struct {
	customers.Repository
	items map[int64]customers.Customer
	err   error
}

func (m *scopedEmailCustomerRepo) Get(_ context.Context, companyID, id int64) (*customers.Customer, error) {
	if m.err != nil {
		return nil, m.err
	}
	c, ok := m.items[id]
	if !ok {
		return nil, customers.ErrNotFound
	}
	return &c, nil
}

func TestEmailOrderReaderScopesToCompany(t *testing.T) {
	email := " buyer@acme.test "
	desc := "Widget"
	repo := newMemoryRepo()
	repo.orders[1] = &SalesOrder{ID: 1, CompanyID: 1, CustomerID: 5, DocNumber: "SO-1", Currency: "IDR", TotalAmount: 10,
		Lines: []SalesOrderLine{{ProductID: 3, Description: &desc, Quantity: 1, UnitPrice: 10, LineTotal: 10}, {ProductID: 4, ProductSKU: "NUT-1", ProductName: "Nut", Quantity: 2}}}
	repo.orders[2] = &SalesOrder{ID: 2, CompanyID: 2, CustomerID: 5, DocNumber: "SO-2"}
	repo.orders[3] = &SalesOrder{ID: 3, CompanyID: 1, CustomerID: 6, DocNumber: "SO-3"}
	custRepo := &scopedEmailCustomerRepo{items: map[int64]customers.Customer{
		5: {ID: 5, CompanyID: 1, Name: "Acme", Email: &email},
		6: {ID: 6, CompanyID: 2, Name: "Other"},
	}}
	reader := newEmailOrderReader(repo, custRepo)

	doc, err := reader.LoadSalesOrderEmail(context.Background(), 1, 1)
	require.NoError(t, err)
	require.Equal(t, "SO-1", doc.DocNumber)
	require.Equal(t, "buyer@acme.test", doc.CustomerEmail)
	require.Equal(t, "Acme", doc.CustomerName)
	require.Len(t, doc.Lines, 2)
	require.Equal(t, "Widget", doc.Lines[0].Description)
	require.Equal(t, "Nut (NUT-1)", doc.Lines[1].Description)

	for name, ids := range map[string][2]int64{"order of another company": {1, 2}, "unknown order": {1, 99}, "customer of another company": {1, 3}, "no company": {0, 1}} {
		_, err := reader.LoadSalesOrderEmail(context.Background(), ids[0], ids[1])
		require.ErrorIs(t, err, jobs.ErrSalesOrderEmailNotFound, name)
	}

	transport := errors.New("conn reset")
	custRepo.err = transport
	_, err = reader.LoadSalesOrderEmail(context.Background(), 1, 1)
	require.ErrorIs(t, err, transport)
	require.NotErrorIs(t, err, jobs.ErrSalesOrderEmailNotFound)
}
