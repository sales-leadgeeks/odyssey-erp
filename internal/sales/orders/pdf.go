package orders

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"html/template"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/letterhead"
	"github.com/odyssey-erp/odyssey-erp/internal/sales/customers"
	"github.com/odyssey-erp/odyssey-erp/jobs"
)

// EmailOrderReader loads a sales order and its customer for the
// sales:order_email worker task, scoped to the task's company.
type EmailOrderReader struct {
	orders    Repository
	customers customers.Repository
}

// NewEmailOrderReader builds a reader over the company-scoped order and
// customer repositories.
func NewEmailOrderReader(pool *pgxpool.Pool) *EmailOrderReader {
	return newEmailOrderReader(NewRepository(pool), customers.NewRepository(pool))
}

func newEmailOrderReader(orderRepo Repository, customerRepo customers.Repository) *EmailOrderReader {
	return &EmailOrderReader{orders: orderRepo, customers: customerRepo}
}

// LoadSalesOrderEmail returns the order of companyID. An order or customer of
// another company (or an unknown id) answers jobs.ErrSalesOrderEmailNotFound.
func (r *EmailOrderReader) LoadSalesOrderEmail(ctx context.Context, companyID, orderID int64) (jobs.SalesOrderEmailDocument, error) {
	if companyID <= 0 {
		return jobs.SalesOrderEmailDocument{}, fmt.Errorf("%w: company %d", jobs.ErrSalesOrderEmailNotFound, companyID)
	}
	order, err := r.orders.Get(ctx, companyID, orderID)
	if errors.Is(err, ErrNotFound) || (err == nil && order.CompanyID != companyID) {
		return jobs.SalesOrderEmailDocument{}, fmt.Errorf("%w: order %d", jobs.ErrSalesOrderEmailNotFound, orderID)
	}
	if err != nil {
		return jobs.SalesOrderEmailDocument{}, fmt.Errorf("load sales order %d: %w", orderID, err)
	}
	customer, err := customers.ForCompany(ctx, r.customers, companyID, order.CustomerID)
	if errors.Is(err, customers.ErrNotFound) {
		return jobs.SalesOrderEmailDocument{}, fmt.Errorf("%w: customer %d of order %d", jobs.ErrSalesOrderEmailNotFound, order.CustomerID, orderID)
	}
	if err != nil {
		return jobs.SalesOrderEmailDocument{}, fmt.Errorf("load customer %d of sales order %d: %w", order.CustomerID, orderID, err)
	}
	return emailDocument(*order, *customer), nil
}

func emailDocument(order SalesOrder, customer customers.Customer) jobs.SalesOrderEmailDocument {
	doc := jobs.SalesOrderEmailDocument{
		CompanyID:            order.CompanyID,
		OrderID:              order.ID,
		DocNumber:            order.DocNumber,
		Status:               string(order.Status),
		OrderDate:            order.OrderDate,
		ExpectedDeliveryDate: order.ExpectedDeliveryDate,
		Currency:             order.Currency,
		Subtotal:             order.Subtotal,
		TaxAmount:            order.TaxAmount,
		TotalAmount:          order.TotalAmount,
		Notes:                deref(order.Notes),
		CustomerCode:         customer.Code,
		CustomerName:         customer.Name,
		CustomerEmail:        strings.TrimSpace(deref(customer.Email)),
	}
	cityLine := strings.TrimSpace(strings.Join(nonEmpty(deref(customer.City), deref(customer.State), deref(customer.PostalCode)), " "))
	doc.CustomerAddress = nonEmpty(deref(customer.AddressLine1), deref(customer.AddressLine2), cityLine, customer.Country)
	for _, line := range order.Lines {
		description := strings.TrimSpace(deref(line.Description))
		if description == "" {
			description = strings.TrimSpace(line.ProductName + " (" + line.ProductSKU + ")")
		}
		doc.Lines = append(doc.Lines, jobs.SalesOrderEmailLine{
			Description:     description,
			Quantity:        line.Sold().Quantity,
			UOM:             line.SoldBy(),
			UnitPrice:       line.Sold().Price,
			DiscountPercent: line.DiscountPercent,
			TaxPercent:      line.TaxPercent,
			TaxAmount:       line.TaxAmount,
			LineTotal:       line.LineTotal,
		})
	}
	return doc
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func nonEmpty(values ...string) []string {
	out := make([]string, 0, len(values))
	for _, v := range values {
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, v)
		}
	}
	return out
}

// SalesOrderPDFClient converts HTML to PDF (report.Client).
type SalesOrderPDFClient interface {
	RenderHTML(ctx context.Context, html string) ([]byte, error)
}

// SalesOrderPDFRenderer renders a sales order with
// templates/reports/sales_order_pdf.html through the PDF client.
type SalesOrderPDFRenderer struct {
	template *template.Template
	client   SalesOrderPDFClient
	heads    letterhead.Source
}

// NewSalesOrderPDFRenderer parses the sales order PDF template.
func NewSalesOrderPDFRenderer(client SalesOrderPDFClient, heads letterhead.Source) (*SalesOrderPDFRenderer, error) {
	if client == nil || heads == nil {
		return nil, errors.New("sales orders: PDF client and letterheads required")
	}
	tpl, err := letterhead.Parse("sales_order_pdf.html")
	if err != nil {
		return nil, err
	}
	return &SalesOrderPDFRenderer{template: tpl, client: client, heads: heads}, nil
}

// RenderSalesOrderPDF renders doc as a PDF.
func (r *SalesOrderPDFRenderer) RenderSalesOrderPDF(ctx context.Context, doc jobs.SalesOrderEmailDocument) ([]byte, error) {
	head, err := r.heads.Of(ctx, doc.CompanyID)
	if err != nil {
		return nil, err
	}
	var html bytes.Buffer
	if err := r.template.ExecuteTemplate(&html, "sales_order_pdf.html", struct {
		jobs.SalesOrderEmailDocument
		Head letterhead.Head
	}{doc, head}); err != nil {
		return nil, fmt.Errorf("sales orders: render order HTML: %w", err)
	}
	return r.client.RenderHTML(ctx, html.String())
}
