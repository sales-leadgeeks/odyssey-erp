package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"log/slog"
	"strings"
	"time"

	"github.com/hibiken/asynq"
)

// TypeSalesOrderEmail mails one sales order, rendered as a PDF, to its
// customer. The payload carries ids only; the worker reloads the order with
// the company so no document content is stored in Redis.
const TypeSalesOrderEmail = "sales:order_email"

// SalesOrderEmailPayload identifies the order to mail.
type SalesOrderEmailPayload struct {
	CompanyID   int64 `json:"company_id"`
	OrderID     int64 `json:"order_id"`
	RequestedBy int64 `json:"requested_by"`
}

// ErrSalesOrderEmailNotFound marks an order (or its customer) that does not
// exist for the payload company. The task is not retried.
var ErrSalesOrderEmailNotFound = errors.New("sales order email: order not found for company")

// SalesOrderEmailLine is one order line on the emailed PDF.
type SalesOrderEmailLine struct {
	Description     string
	Quantity        float64
	UOM             string
	UnitPrice       float64
	DiscountPercent float64
	TaxPercent      float64
	TaxAmount       float64
	LineTotal       float64
}

// SalesOrderEmailDocument is the order and customer data the worker mails.
type SalesOrderEmailDocument struct {
	CompanyID            int64
	OrderID              int64
	DocNumber            string
	Status               string
	OrderDate            time.Time
	ExpectedDeliveryDate *time.Time
	Currency             string
	Subtotal             float64
	TaxAmount            float64
	TotalAmount          float64
	Notes                string
	CustomerCode         string
	CustomerName         string
	CustomerEmail        string
	CustomerAddress      []string
	Lines                []SalesOrderEmailLine
}

// SalesOrderEmailReader loads an order of a company. An order or customer
// that does not belong to the company answers an error wrapping
// ErrSalesOrderEmailNotFound.
type SalesOrderEmailReader interface {
	LoadSalesOrderEmail(ctx context.Context, companyID, orderID int64) (SalesOrderEmailDocument, error)
}

// SalesOrderEmailRenderer renders the order as a PDF.
type SalesOrderEmailRenderer interface {
	RenderSalesOrderPDF(ctx context.Context, doc SalesOrderEmailDocument) ([]byte, error)
}

// PDFMailer sends an email with one PDF attachment (shared.MailClient).
type PDFMailer interface {
	SendEmailWithPDF(ctx context.Context, to, subject, body string, pdf []byte, filename string) error
}

// NewSalesOrderEmailTask builds a sales:order_email task.
func NewSalesOrderEmailTask(payload SalesOrderEmailPayload) (*asynq.Task, error) {
	b, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	return asynq.NewTask(TypeSalesOrderEmail, b, asynq.Queue(QueueDefault), asynq.MaxRetry(boundedObjectTaskMaxRetry)), nil
}

// HandleSalesOrderEmailTask loads the order for the payload company, renders
// it and mails it to the customer.
func HandleSalesOrderEmailTask(logger *slog.Logger, reader SalesOrderEmailReader, renderer SalesOrderEmailRenderer, mailer PDFMailer) func(context.Context, *asynq.Task) error {
	return func(ctx context.Context, t *asynq.Task) error {
		var p SalesOrderEmailPayload
		if err := json.Unmarshal(t.Payload(), &p); err != nil {
			return fmt.Errorf("sales order email: decode payload: %v: %w", err, asynq.SkipRetry)
		}
		if p.CompanyID <= 0 || p.OrderID <= 0 {
			return fmt.Errorf("sales order email: company_id and order_id are required: %w", asynq.SkipRetry)
		}
		if reader == nil || renderer == nil || mailer == nil {
			return fmt.Errorf("sales order email: worker is not configured: %w", asynq.SkipRetry)
		}

		doc, err := reader.LoadSalesOrderEmail(ctx, p.CompanyID, p.OrderID)
		if errors.Is(err, ErrSalesOrderEmailNotFound) {
			return fmt.Errorf("sales order email: order %d of company %d: %w: %w", p.OrderID, p.CompanyID, err, asynq.SkipRetry)
		}
		if err != nil {
			return fmt.Errorf("sales order email: load order %d: %w", p.OrderID, err)
		}
		to := strings.TrimSpace(doc.CustomerEmail)
		if to == "" {
			return fmt.Errorf("sales order email: order %d: customer has no email address: %w", p.OrderID, asynq.SkipRetry)
		}

		pdf, err := renderer.RenderSalesOrderPDF(ctx, doc)
		if err != nil {
			return fmt.Errorf("sales order email: render order %d: %w", p.OrderID, err)
		}

		subject := "Sales Order " + doc.DocNumber
		if err := mailer.SendEmailWithPDF(ctx, to, subject, salesOrderEmailBody(doc), pdf, doc.DocNumber+".pdf"); err != nil {
			return fmt.Errorf("sales order email: send order %d: %w", p.OrderID, err)
		}
		if logger != nil {
			logger.Info("sales order emailed", slog.Int64("company_id", p.CompanyID), slog.Int64("order_id", p.OrderID), slog.Int64("requested_by", p.RequestedBy))
		}
		return nil
	}
}

func salesOrderEmailBody(doc SalesOrderEmailDocument) string {
	name := strings.TrimSpace(doc.CustomerName)
	if name == "" {
		name = "Customer"
	}
	return "<p>Dear " + html.EscapeString(name) + ",</p>" +
		"<p>Please find attached sales order " + html.EscapeString(doc.DocNumber) + ".</p>"
}
