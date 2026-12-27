package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"log/slog"
	"strings"

	"github.com/hibiken/asynq"
)

// TypeDocumentEmail mails one business document, rendered as a PDF, to the
// customer or supplier it is for. Like sales:order_email, the payload carries
// ids only and the worker reloads the document with its company.
const TypeDocumentEmail = "documents:email"

// DocumentKind names a document that can be mailed.
type DocumentKind string

const (
	DocumentARInvoice     DocumentKind = "ar_invoice"
	DocumentPurchaseOrder DocumentKind = "purchase_order"
	// DocumentQuotationRequest is a request for quotation as one of its suppliers gets it: a row of rfq_suppliers.
	DocumentQuotationRequest DocumentKind = "quotation_request"
)

// DocumentEmailPayload identifies the document to mail.
type DocumentEmailPayload struct {
	Kind        DocumentKind `json:"kind"`
	CompanyID   int64        `json:"company_id"`
	DocumentID  int64        `json:"document_id"`
	RequestedBy int64        `json:"requested_by"`
}

// ErrDocumentNotMailable marks a document that is missing, belongs to another
// company, is in no state to be sent, or whose recipient has no address. The
// task is not retried.
var ErrDocumentNotMailable = errors.New("document cannot be mailed")

// DocumentField is a labelled value; amounts arrive formatted.
type DocumentField struct{ Label, Value string }

// DocumentEmailLine is one line on the PDF.
type DocumentEmailLine struct{ Description, Quantity, UnitPrice, Tax, Total string }

// DocumentEmail is what the PDF shows and who receives it.
type DocumentEmail struct {
	CompanyID     int64
	Title         string
	Number        string
	Currency      string
	Issuer        string
	IssuerAddress string
	PartyLabel    string
	Party         string
	PartyAddress  []string
	Email         string
	Fields        []DocumentField
	Lines         []DocumentEmailLine
	Totals        []DocumentField
	Notes         string
}

// DocumentEmailReader loads a document of a company, or answers an error
// wrapping ErrDocumentNotMailable.
type DocumentEmailReader interface {
	LoadDocumentEmail(ctx context.Context, kind DocumentKind, companyID, documentID int64) (DocumentEmail, error)
}

// DocumentEmailRenderer renders a document as a PDF.
type DocumentEmailRenderer interface {
	RenderDocumentPDF(ctx context.Context, doc DocumentEmail) ([]byte, error)
}

// NewDocumentEmailTask builds a documents:email task.
func NewDocumentEmailTask(payload DocumentEmailPayload) (*asynq.Task, error) {
	b, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	return asynq.NewTask(TypeDocumentEmail, b, asynq.Queue(QueueDefault), asynq.MaxRetry(boundedObjectTaskMaxRetry)), nil
}

// HandleDocumentEmailTask loads, renders and mails one document.
func HandleDocumentEmailTask(logger *slog.Logger, reader DocumentEmailReader, renderer DocumentEmailRenderer, mailer PDFMailer) func(context.Context, *asynq.Task) error {
	return func(ctx context.Context, t *asynq.Task) error {
		var p DocumentEmailPayload
		if err := json.Unmarshal(t.Payload(), &p); err != nil {
			return fmt.Errorf("document email: decode payload: %v: %w", err, asynq.SkipRetry)
		}
		if p.CompanyID <= 0 || p.DocumentID <= 0 || p.Kind == "" {
			return fmt.Errorf("document email: kind, company_id and document_id are required: %w", asynq.SkipRetry)
		}
		if reader == nil || renderer == nil || mailer == nil {
			return fmt.Errorf("document email: worker is not configured: %w", asynq.SkipRetry)
		}
		doc, err := reader.LoadDocumentEmail(ctx, p.Kind, p.CompanyID, p.DocumentID)
		if errors.Is(err, ErrDocumentNotMailable) {
			return fmt.Errorf("document email: %w: %w", err, asynq.SkipRetry)
		}
		if err != nil {
			return fmt.Errorf("document email: load %s %d: %w", p.Kind, p.DocumentID, err)
		}
		pdf, err := renderer.RenderDocumentPDF(ctx, doc)
		if err != nil {
			return fmt.Errorf("document email: render %s %d: %w", p.Kind, p.DocumentID, err)
		}
		body := "<p>Yth. " + html.EscapeString(doc.Party) + ",</p><p>Terlampir " + html.EscapeString(doc.Title+" "+doc.Number) + " dari " + html.EscapeString(doc.Issuer) + ".</p>" +
			"<p>Please find attached " + html.EscapeString(doc.Title+" "+doc.Number) + " from " + html.EscapeString(doc.Issuer) + ".</p>"
		if err := mailer.SendEmailWithPDF(ctx, doc.Email, doc.Title+" "+doc.Number, body, pdf, attachmentName(doc.Number)); err != nil {
			return fmt.Errorf("document email: send %s %d: %w", p.Kind, p.DocumentID, err)
		}
		if logger != nil {
			logger.Info("document emailed", slog.String("kind", string(p.Kind)), slog.Int64("company_id", p.CompanyID), slog.Int64("document_id", p.DocumentID), slog.Int64("requested_by", p.RequestedBy))
		}
		return nil
	}
}

// attachmentName turns a document number, which may contain slashes, into a
// file name.
func attachmentName(number string) string {
	name := strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
			return r
		}
		return '-'
	}, number)
	return strings.Trim(name, "-.") + ".pdf"
}
