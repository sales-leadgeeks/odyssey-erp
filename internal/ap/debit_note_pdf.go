package ap

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"html/template"
	"net/http"
	"strconv"

	"github.com/go-chi/chi/v5"
	"github.com/odyssey-erp/odyssey-erp/internal/letterhead"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

type DebitNotePDFClient interface {
	RenderHTML(ctx context.Context, html string) ([]byte, error)
}

type DebitNotePDFRenderer interface {
	Render(ctx context.Context, companyID int64, note APDebitNoteWithDetails) ([]byte, error)
}

type debitNotePDFRenderer struct {
	template *template.Template
	client   DebitNotePDFClient
	heads    letterhead.Source
}

func NewDebitNotePDFRenderer(client DebitNotePDFClient, heads letterhead.Source) (DebitNotePDFRenderer, error) {
	if client == nil || heads == nil {
		return nil, errors.New("ap: PDF client and letterheads required")
	}
	tpl, err := letterhead.Parse("ap_debit_note_pdf.html")
	if err != nil {
		return nil, err
	}
	return &debitNotePDFRenderer{template: tpl, client: client, heads: heads}, nil
}

func (r *debitNotePDFRenderer) Render(ctx context.Context, companyID int64, note APDebitNoteWithDetails) ([]byte, error) {
	head, err := r.heads.Of(ctx, companyID)
	if err != nil {
		return nil, err
	}
	var html bytes.Buffer
	if err := r.template.ExecuteTemplate(&html, "ap_debit_note_pdf.html", struct {
		APDebitNoteWithDetails
		Head letterhead.Head
	}{note, head}); err != nil {
		return nil, fmt.Errorf("ap: render debit note HTML: %w", err)
	}
	return r.client.RenderHTML(ctx, html.String())
}

func (h *Handler) SetDebitNotePDFRenderer(renderer DebitNotePDFRenderer) { h.debitNotePDF = renderer }

func (h *Handler) debitNotePDFDownload(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		http.Error(w, "Invalid debit note ID", http.StatusBadRequest)
		return
	}
	if h.debitNotePDF == nil {
		http.Error(w, "PDF renderer unavailable", http.StatusServiceUnavailable)
		return
	}
	note, err := h.service.GetAPDebitNoteWithDetails(r.Context(), sessionCompany(r), id)
	if err != nil {
		shared.WriteErrorStatus(w, http.StatusNotFound, err)
		return
	}
	pdf, err := h.debitNotePDF.Render(r.Context(), sessionCompany(r), *note)
	if err != nil {
		http.Error(w, "Failed to render PDF", http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", "application/pdf")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s.pdf"`, note.Number))
	_, _ = w.Write(pdf)
}
