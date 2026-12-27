package payroll

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"

	"github.com/odyssey-erp/odyssey-erp/internal/letterhead"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

type PDFRenderer interface {
	RenderHTML(context.Context, string) ([]byte, error)
}
type PayslipMailer interface {
	SendEmail(context.Context, string, string, string, *shared.Attachment) error
}

type PayslipProcessor struct {
	store    PayslipStore
	renderer PDFRenderer
	mailer   PayslipMailer
	heads    letterhead.Source
}

func NewPayslipProcessor(store PayslipStore, renderer PDFRenderer, mailer PayslipMailer, heads letterhead.Source) *PayslipProcessor {
	return &PayslipProcessor{store: store, renderer: renderer, mailer: mailer, heads: heads}
}

func (p *PayslipProcessor) Render(ctx context.Context, companyID int64, record PayslipRecord) ([]byte, error) {
	if p.renderer == nil || p.heads == nil {
		return nil, ErrConfiguration
	}
	head, err := p.heads.Of(ctx, companyID)
	if err != nil {
		return nil, err
	}
	tpl, err := letterhead.Parse("payroll_payslip_pdf.html")
	if err != nil {
		return nil, err
	}
	var html bytes.Buffer
	if err = tpl.ExecuteTemplate(&html, "payroll_payslip_pdf.html", struct {
		PayslipRecord
		Head letterhead.Head
	}{record, head}); err != nil {
		return nil, err
	}
	return p.renderer.RenderHTML(ctx, html.String())
}

// DeliverPayslip renders and emails a payslip exactly once per successful
// commit. A redelivered task for a payslip that is already delivered, or that
// another worker is delivering right now, returns nil without rendering or
// sending. Delivery is at-least-once: a crash or database failure after the
// SMTP server accepted the message and before the delivery commit re-sends the
// payslip on retry (see Repository.DeliverPayslipOnce). companyID is 0 in tasks of a
// release that did not name it.
func (p *PayslipProcessor) DeliverPayslip(ctx context.Context, companyID, payslipID int64) error {
	if p.store == nil || p.mailer == nil {
		return ErrConfiguration
	}
	if companyID == 0 {
		var err error
		if companyID, err = p.store.CompanyOfPayslip(ctx, payslipID); err != nil {
			return err
		}
	}
	delivered, err := p.store.DeliverPayslipOnce(ctx, companyID, payslipID, func(ctx context.Context, record PayslipRecord) error {
		pdf, err := p.Render(ctx, companyID, record)
		if err != nil {
			return err
		}
		attachment := &shared.Attachment{Filename: fmt.Sprintf("payslip-%s.pdf", record.PeriodCode), ContentType: "application/pdf", Data: pdf}
		return p.mailer.SendEmail(ctx, record.Line.Email, "Payslip "+record.PeriodCode, "<p>Your payslip is attached. It is confidential.</p>", attachment)
	})
	if err != nil {
		return err
	}
	if !delivered {
		slog.InfoContext(ctx, "payslip already delivered or in flight", slog.Int64("payslip_id", payslipID))
	}
	return nil
}
