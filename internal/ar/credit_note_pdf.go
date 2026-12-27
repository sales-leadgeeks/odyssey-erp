package ar

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"html/template"

	"github.com/odyssey-erp/odyssey-erp/internal/letterhead"
)

type CreditNotePDFClient interface {
	RenderHTML(ctx context.Context, html string) ([]byte, error)
}

type CreditNotePDFRenderer interface {
	Render(ctx context.Context, companyID int64, note ARCreditNoteWithDetails) ([]byte, error)
}

type creditNotePDFRenderer struct {
	template *template.Template
	client   CreditNotePDFClient
	heads    letterhead.Source
}

func NewCreditNotePDFRenderer(client CreditNotePDFClient, heads letterhead.Source) (CreditNotePDFRenderer, error) {
	if client == nil || heads == nil {
		return nil, errors.New("ar: PDF client and letterheads required")
	}
	tpl, err := letterhead.Parse("ar_credit_note_pdf.html")
	if err != nil {
		return nil, err
	}
	return &creditNotePDFRenderer{template: tpl, client: client, heads: heads}, nil
}

func (r *creditNotePDFRenderer) Render(ctx context.Context, companyID int64, note ARCreditNoteWithDetails) ([]byte, error) {
	head, err := r.heads.Of(ctx, companyID)
	if err != nil {
		return nil, err
	}
	var html bytes.Buffer
	if err := r.template.ExecuteTemplate(&html, "ar_credit_note_pdf.html", struct {
		ARCreditNoteWithDetails
		Head letterhead.Head
	}{note, head}); err != nil {
		return nil, fmt.Errorf("ar: render credit note HTML: %w", err)
	}
	return r.client.RenderHTML(ctx, html.String())
}

func (h *Handler) SetCreditNotePDFRenderer(renderer CreditNotePDFRenderer) {
	h.creditNotePDF = renderer
}
