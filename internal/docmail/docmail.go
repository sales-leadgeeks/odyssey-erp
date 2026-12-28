// Package docmail mails business documents to the customer or supplier they
// are for: it finds the recipient, refuses what must not be sent, queues the
// work, and gives the worker the document and its PDF.
package docmail

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"html/template"
	"net/mail"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/hibiken/asynq"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/letterhead"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/jobs"
)

// Reasons a document is not sent. Each wraps jobs.ErrDocumentNotMailable.
var (
	ErrNotFound    = fmt.Errorf("document not found: %w", jobs.ErrDocumentNotMailable)
	ErrNotReleased = fmt.Errorf("document is not released: %w", jobs.ErrDocumentNotMailable)
	ErrNoRecipient = fmt.Errorf("recipient has no email address: %w", jobs.ErrDocumentNotMailable)
	// ErrQueueUnavailable means nothing was sent or queued.
	ErrQueueUnavailable = errors.New("email queue is not configured")
)

func init() {
	shared.RegisterUserSafeMessage(ErrNotFound, "Dokumen tidak ditemukan / Document not found.")
	shared.RegisterUserSafeMessage(ErrNotReleased, "Dokumen belum disetujui atau diposting, jadi belum dapat dikirim / Only approved or posted documents can be sent.")
	shared.RegisterUserSafeMessage(ErrNoRecipient, "Penerima belum memiliki alamat email / The recipient has no email address.")
	shared.RegisterUserSafeMessage(ErrQueueUnavailable, "Pengiriman email belum dikonfigurasi / Email delivery is not configured.")
}

// Reader loads documents from the database.
type Reader struct{ pool *pgxpool.Pool }

// NewReader builds a Reader.
func NewReader(pool *pgxpool.Pool) *Reader { return &Reader{pool: pool} }

type source struct {
	header, lines string
	title, party  string
	released      []string
}

// Every header query returns: number, status, currency, company name and
// address, party name, email and address lines, two dates, subtotal, tax,
// total, open balance, notes. Every amount is text, exactly as stored.
var sources = map[jobs.DocumentKind]source{
	jobs.DocumentARInvoice: {
		title: "Invoice", party: "Pelanggan / Customer", released: []string{"POSTED", "PAID"},
		header: `SELECT i.number, i.status, i.currency, co.name, COALESCE(co.address,''), c.name, TRIM(COALESCE(c.email,'')),
			ARRAY[COALESCE(c.address_line1,''), COALESCE(c.address_line2,''), CONCAT_WS(' ', c.city, c.state, c.postal_code), COALESCE(c.country,'')],
			i.created_at::date, i.due_at::date,
			ROUND(i.subtotal,2)::text, ROUND(i.tax_amount,2)::text, ROUND(i.total,2)::text, ROUND(b.balance,2)::text, ''
			FROM ar_invoices i JOIN v_ar_invoice_balance b ON b.id=i.id JOIN customers c ON c.id=i.customer_id JOIN companies co ON co.id=c.company_id
			WHERE i.id=$1 AND c.company_id=$2 AND i.opening_id IS NULL`,
		lines: `SELECT COALESCE(NULLIF(TRIM(l.description),''), p.name, 'Product #'||l.product_id), TRIM_SCALE(COALESCE(l.written_qty,l.quantity))::text || CASE WHEN BOOL_OR(l.written_unit_id IS NOT NULL OR ROUND(l.unit_price,2)<>l.unit_price) OVER () THEN ' ' || COALESCE(l.written_unit,u.code) ELSE '' END, CASE WHEN SCALE(TRIM_SCALE(COALESCE(l.written_price,l.unit_price)))>2 THEN TRIM_SCALE(COALESCE(l.written_price,l.unit_price)) ELSE ROUND(COALESCE(l.written_price,l.unit_price),2) END::text, ROUND(l.tax_amount,2)::text, ROUND(l.total,2)::text
			FROM ar_invoice_lines l LEFT JOIN products p ON p.id=l.product_id LEFT JOIN units u ON u.id=p.unit_id WHERE l.ar_invoice_id=$1 ORDER BY l.id`,
	},
	jobs.DocumentPurchaseOrder: {
		title: "Purchase Order", party: "Pemasok / Supplier", released: []string{"APPROVED", "CLOSED"},
		header: `SELECT o.number, o.status, o.currency, co.name, COALESCE(co.address,''), s.name, TRIM(COALESCE(s.email,'')), ARRAY[COALESCE(s.address,'')],
			o.created_at::date, o.expected_date,
			ROUND(t.subtotal,2)::text, ROUND(t.tax,2)::text, ROUND(t.subtotal+t.tax,2)::text, '', o.note
			FROM pos o JOIN suppliers s ON s.id=o.supplier_id JOIN companies co ON co.id=o.company_id
			CROSS JOIN LATERAL (SELECT COALESCE(SUM(COALESCE(l.written_qty*l.written_price,l.qty*l.price)),0) AS subtotal, COALESCE(SUM(COALESCE(l.written_qty*l.written_price,l.qty*l.price)*COALESCE(l.tax_rate,0)/100),0) AS tax
				FROM po_lines l WHERE l.po_id=o.id) t
			WHERE o.id=$1 AND o.company_id=$2 AND (s.company_id=o.company_id OR s.company_id IS NULL)
			AND NOT EXISTS (SELECT 1 FROM po_lines l JOIN products p ON p.id=l.product_id WHERE l.po_id=o.id AND p.company_id<>o.company_id)`,
		lines: `SELECT CONCAT_WS(' — ', p.name, NULLIF(TRIM(l.note),'')), TRIM_SCALE(COALESCE(l.written_qty,l.qty))::text || CASE WHEN COUNT(l.written_unit_id) OVER () > 0 THEN ' ' || COALESCE(l.written_unit,u.code) ELSE '' END, ROUND(COALESCE(l.written_price,l.price),2)::text, ROUND(COALESCE(l.written_qty*l.written_price,l.qty*l.price)*COALESCE(l.tax_rate,0)/100,2)::text, ROUND(COALESCE(l.written_qty*l.written_price,l.qty*l.price)*(1+COALESCE(l.tax_rate,0)/100),2)::text
			FROM po_lines l JOIN products p ON p.id=l.product_id JOIN units u ON u.id=p.unit_id WHERE l.po_id=$1 ORDER BY l.id`,
	},
	// The supplier fills in the prices.
	jobs.DocumentQuotationRequest: {
		title: "Request for Quotation", party: "Pemasok / Supplier", released: []string{"ISSUED"},
		header: `SELECT r.number, r.status, r.currency, co.name, COALESCE(co.address,''), s.name, TRIM(COALESCE(s.email,'')), ARRAY[COALESCE(s.address,'')],
			(r.issued_at AT TIME ZONE 'Asia/Jakarta')::date, (r.response_due_at AT TIME ZONE 'Asia/Jakarta')::date, '', '', '', '', r.commercial_terms
			FROM rfq_suppliers a JOIN rfqs r ON r.id=a.rfq_id JOIN suppliers s ON s.id=a.supplier_id JOIN companies co ON co.id=r.company_id
			WHERE a.id=$1 AND r.company_id=$2 AND (s.company_id=r.company_id OR s.company_id IS NULL)`,
		lines: `SELECT CONCAT_WS(' — ', p.name, NULLIF(TRIM(l.note),'')), TRIM_SCALE(COALESCE(l.written_qty,l.quantity))::text || ' ' || COALESCE(l.written_unit,u.code), '', '', ''
			FROM rfq_lines l JOIN products p ON p.id=l.product_id JOIN units u ON u.id=p.unit_id WHERE l.rfq_id=(SELECT rfq_id FROM rfq_suppliers WHERE id=$1) ORDER BY l.line_order, l.id`,
	},
}

// LoadDocumentEmail implements jobs.DocumentEmailReader.
func (r *Reader) LoadDocumentEmail(ctx context.Context, kind jobs.DocumentKind, companyID, documentID int64) (jobs.DocumentEmail, error) {
	src, ok := sources[kind]
	if !ok || companyID <= 0 || documentID <= 0 {
		return jobs.DocumentEmail{}, ErrNotFound
	}
	doc := jobs.DocumentEmail{CompanyID: companyID, Title: src.title, PartyLabel: src.party}
	var status, subtotal, tax, total, balance string
	var address []string
	var issued time.Time
	var due *time.Time
	err := r.pool.QueryRow(ctx, src.header, documentID, companyID).Scan(&doc.Number, &status, &doc.Currency, &doc.Issuer, &doc.IssuerAddress,
		&doc.Party, &doc.Email, &address, &issued, &due, &subtotal, &tax, &total, &balance, &doc.Notes)
	if errors.Is(err, pgx.ErrNoRows) {
		return jobs.DocumentEmail{}, ErrNotFound
	}
	if err != nil {
		return jobs.DocumentEmail{}, fmt.Errorf("load %s %d: %w", kind, documentID, err)
	}
	released := false
	for _, s := range src.released {
		released = released || s == status
	}
	if !released {
		return jobs.DocumentEmail{}, ErrNotReleased
	}
	if address, err := mail.ParseAddress(doc.Email); err != nil || address.Address != doc.Email {
		return jobs.DocumentEmail{}, ErrNoRecipient
	}
	for _, line := range address {
		if line = strings.TrimSpace(line); line != "" {
			doc.PartyAddress = append(doc.PartyAddress, line)
		}
	}
	doc.Fields = []jobs.DocumentField{{Label: "Tanggal / Date", Value: issued.Format("2006-01-02")}}
	if due != nil {
		label := "Jatuh tempo / Due"
		switch kind {
		case jobs.DocumentPurchaseOrder:
			label = "Diharapkan / Expected"
		case jobs.DocumentQuotationRequest:
			label = "Jawab paling lambat / Answer by"
		}
		doc.Fields = append(doc.Fields, jobs.DocumentField{Label: label, Value: due.Format("2006-01-02")})
	}
	rows, err := r.pool.Query(ctx, src.lines, documentID)
	if err != nil {
		return jobs.DocumentEmail{}, fmt.Errorf("load lines of %s %d: %w", kind, documentID, err)
	}
	if doc.Lines, err = pgx.CollectRows(rows, pgx.RowToStructByPos[jobs.DocumentEmailLine]); err != nil {
		return jobs.DocumentEmail{}, fmt.Errorf("load lines of %s %d: %w", kind, documentID, err)
	}
	if total == "" {
		return doc, nil
	}
	doc.Totals = []jobs.DocumentField{{Label: "Subtotal", Value: subtotal}, {Label: "Pajak / Tax", Value: tax}, {Label: "Total", Value: total}}
	if balance != "" && balance != total {
		doc.Totals = append(doc.Totals, jobs.DocumentField{Label: "Sisa tagihan / Balance due", Value: balance})
	}
	return doc, nil
}

type enqueuer interface {
	EnqueueContext(ctx context.Context, task *asynq.Task, opts ...asynq.Option) (*asynq.TaskInfo, error)
}

// Sender queues documents for mailing.
type Sender struct {
	reader *Reader
	queue  enqueuer
}

// NewSender builds a Sender. A nil client makes every Send fail.
func NewSender(pool *pgxpool.Pool, client *asynq.Client) *Sender {
	s := &Sender{reader: NewReader(pool)}
	if client != nil {
		s.queue = client
	}
	return s
}

// Send queues a document and returns the address it will go to. It checks the
// document first, so the user learns of a problem now and not from an email
// that never arrives.
func (s *Sender) Send(ctx context.Context, kind jobs.DocumentKind, companyID, documentID, userID int64, once string) (string, error) {
	if s == nil || s.queue == nil {
		return "", ErrQueueUnavailable
	}
	doc, err := s.reader.LoadDocumentEmail(ctx, kind, companyID, documentID)
	if err != nil {
		return "", err
	}
	task, err := jobs.NewDocumentEmailTask(jobs.DocumentEmailPayload{Kind: kind, CompanyID: companyID, DocumentID: documentID, RequestedBy: userID})
	if err != nil {
		return "", err
	}
	// A double click sends one mail: once is the key of the page that asked. The page has another one when it
	// is opened again, as a mail that failed for good keeps its own for months, and sending again after
	// correcting the address has to work. A program without a key gets one for some moments.
	if key, err := uuid.Parse(once); err == nil {
		once = key.String()
	} else {
		once = strconv.FormatInt(time.Now().Unix()/10, 10)
	}
	_, err = s.queue.EnqueueContext(ctx, task, asynq.TaskID(fmt.Sprintf("document-email:%s:%d:%s", kind, documentID, once)))
	if err != nil && !errors.Is(err, asynq.ErrTaskIDConflict) {
		return "", fmt.Errorf("queue %s %d: %w", kind, documentID, err)
	}
	return doc.Email, nil
}

// PDFClient converts HTML to PDF (report.Client).
type PDFClient interface {
	RenderHTML(ctx context.Context, html string) ([]byte, error)
}

// Renderer renders documents with templates/reports/business_document_pdf.html.
type Renderer struct {
	template *template.Template
	client   PDFClient
	heads    letterhead.Source
}

// NewRenderer parses the document template.
func NewRenderer(client PDFClient, heads letterhead.Source) (*Renderer, error) {
	if client == nil || heads == nil {
		return nil, errors.New("docmail: PDF client and letterheads required")
	}
	tpl, err := letterhead.Parse("business_document_pdf.html")
	if err != nil {
		return nil, err
	}
	return &Renderer{template: tpl, client: client, heads: heads}, nil
}

// RenderDocumentPDF implements jobs.DocumentEmailRenderer.
func (r *Renderer) RenderDocumentPDF(ctx context.Context, doc jobs.DocumentEmail) ([]byte, error) {
	head, err := r.heads.Of(ctx, doc.CompanyID)
	if err != nil {
		return nil, err
	}
	var html bytes.Buffer
	if err := r.template.ExecuteTemplate(&html, "business_document_pdf.html", struct {
		jobs.DocumentEmail
		Head letterhead.Head
	}{doc, head}); err != nil {
		return nil, fmt.Errorf("docmail: render HTML: %w", err)
	}
	return r.client.RenderHTML(ctx, html.String())
}
