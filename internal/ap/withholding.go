package ap

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
)

// ErrWithholdingChoice refuses to change what is withheld from an invoice.
var ErrWithholdingChoice = errors.New("ap: withholding cannot be changed")

// ErrInPaymentBatch keeps an invoice as it was approved for a payment batch: whatever else
// settled or voided it meanwhile would be paid twice, or for nothing.
var ErrInPaymentBatch = errors.New("ap: invoice is in a payment batch")

func init() {
	shared.RegisterUserSafeMessage(ErrInPaymentBatch, "Faktur ini ada dalam batch pembayaran; keluarkan dahulu dari batch itu / This invoice is in a payment batch; take it out of the batch first")
	shared.RegisterUserSafeMessage(ErrWithholdingChoice, "Pemotongan tidak dapat diubah: faktur sudah lunas atau batal, ada dalam batch pembayaran, jenisnya tidak berlaku hari ini, atau faktur tidak memiliki nilai tanpa pajak / The withholding cannot be changed: the invoice is settled or void, a payment batch has it, the type does not hold today, or the invoice has no amount without tax")
}

// OpenPayable is an invoice that can be paid.
type OpenPayable = sqlc.InvoicesToPayRow

// WithholdingType is what can be withheld from a payment for tax.
type WithholdingType struct {
	ID         int64
	Code, Name string
	Percent    string
}

func percent(bps int32) string { return strconv.FormatFloat(float64(bps)/100, 'f', -1, 64) }

// InvoiceWithholding is what has to be withheld of the rest of an invoice.
type InvoiceWithholding struct {
	WithholdingType
	Due, ToPay string
}

type withholdingRepository interface {
	OpenPayables(ctx context.Context, companyID, first int64) ([]OpenPayable, error)
	WithholdingTypes(ctx context.Context) ([]WithholdingType, error)
	InvoiceWithholding(ctx context.Context, companyID, invoiceID int64) (*InvoiceWithholding, error)
	SetInvoiceWithholding(ctx context.Context, companyID, invoiceID, typeID, actorID int64) error
}

func (r *pgRepository) OpenPayables(ctx context.Context, companyID, first int64) ([]OpenPayable, error) {
	return r.q.InvoicesToPay(ctx, sqlc.InvoicesToPayParams{CompanyID: companyID, First: first})
}

func (r *pgRepository) WithholdingTypes(ctx context.Context) ([]WithholdingType, error) {
	rows, err := r.q.WithholdingTypes(ctx)
	types := make([]WithholdingType, len(rows))
	for i, row := range rows {
		types[i] = WithholdingType{ID: row.ID, Code: row.Code, Name: row.Name, Percent: percent(row.RateBps)}
	}
	return types, err
}

// InvoiceWithholding returns nil if nothing is withheld from the invoice.
func (r *pgRepository) InvoiceWithholding(ctx context.Context, companyID, invoiceID int64) (*InvoiceWithholding, error) {
	row, err := r.q.InvoiceWithholding(ctx, sqlc.InvoiceWithholdingParams{InvoiceID: invoiceID, CompanyID: companyID})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return &InvoiceWithholding{WithholdingType{ID: row.WithholdingTypeID, Code: row.Code, Name: row.Name, Percent: percent(row.RateBps)}, row.Due, row.ToPay}, err
}

func (r *pgRepository) SetInvoiceWithholding(ctx context.Context, companyID, invoiceID, typeID, actorID int64) error {
	return pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		// First the lock, and in the next statement what was committed while waiting for it.
		var before int64
		err := tx.QueryRow(ctx, `SELECT COALESCE(withholding_type_id,0) FROM ap_invoices WHERE id=$1 AND COALESCE(company_id,(SELECT s.company_id FROM suppliers s WHERE s.id=supplier_id))=$2 FOR UPDATE`, invoiceID, companyID).Scan(&before)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrInvoiceNotFound
		}
		if err != nil {
			return err
		}
		n, err := r.q.WithTx(tx).SetInvoiceWithholding(ctx, sqlc.SetInvoiceWithholdingParams{InvoiceID: invoiceID, CompanyID: companyID, TypeID: typeID})
		if err != nil {
			return err
		}
		if n == 0 {
			return ErrWithholdingChoice
		}
		return shared.RecordAudit(ctx, tx, shared.AuditLog{CompanyID: companyID, ActorID: actorID, Action: "set_withholding", Entity: "ap_invoice", EntityID: strconv.FormatInt(invoiceID, 10), Meta: map[string]any{"withholding_type_id": typeID, "before": before}})
	})
}

// withholdings returns the repository of a service that has a database.
func (s *Service) withholdings() (withholdingRepository, error) {
	repo, ok := s.repo.(withholdingRepository)
	if !ok {
		return nil, errors.New("ap: repository cannot read withholdings")
	}
	return repo, nil
}

// OfferWithholding adds the choice of what is withheld from an invoice.
func (h *Handler) OfferWithholding() { h.withholding = true }

func (h *Handler) setWithholding(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		http.Error(w, "Invalid invoice ID", http.StatusBadRequest)
		return
	}
	page := fmt.Sprintf("/finance/ap/invoices/%d", id)
	kind, _ := strconv.ParseInt(r.PostFormValue("withholding_type_id"), 10, 64)
	repo, err := h.service.withholdings()
	if err == nil {
		err = repo.SetInvoiceWithholding(r.Context(), sessionCompany(r), id, max(kind, 0), getUserID(shared.SessionFromContext(r.Context())))
	}
	if err != nil {
		h.logger.Warn("choose withholding", slog.Any("error", err), slog.Int64("invoice", id))
		h.redirectWithFlash(w, r, page, "error", shared.UserSafeMessage(err))
		return
	}
	h.redirectWithFlash(w, r, page, "success", "Pemotongan pajak disimpan / The withholding was saved")
}

// addWithholding gives the page of an invoice what is withheld and what can be.
func (h *Handler) addWithholding(r *http.Request, invoice APInvoice, data map[string]any) {
	repo, err := h.service.withholdings()
	if err != nil || invoice.Status != APStatusDraft && invoice.Status != APStatusPosted {
		return
	}
	held, err := repo.InvoiceWithholding(r.Context(), sessionCompany(r), invoice.ID)
	if err != nil {
		h.logger.Error("what is withheld", slog.Any("error", err), slog.Int64("invoice", invoice.ID))
		return
	}
	data["Withholding"] = held
	if !h.withholding {
		return
	}
	types, err := repo.WithholdingTypes(r.Context())
	if err != nil {
		h.logger.Error("types of withholding", slog.Any("error", err))
	}
	data["WithholdingTypes"] = types
}

// paymentForm shows the form for a payment. After a mistake it has what was typed.
func (h *Handler) paymentForm(w http.ResponseWriter, r *http.Request, rows []paymentRow, status int, problem error) {
	data := map[string]any{"Errors": formErrors{}, "Rows": rows, "Form": map[string]string{"method": "TRANSFER"}, "Today": time.Now().Format(time.DateOnly)}
	if problem != nil {
		data["Errors"] = formErrors{"general": shared.UserSafeMessage(problem)}
		data["Form"] = map[string]string{"amount": r.PostFormValue("amount"), "paid_at": r.PostFormValue("paid_at"), "method": r.PostFormValue("method"), "note": r.PostFormValue("note")}
	}
	repo, err := h.service.withholdings()
	var open []OpenPayable
	if err == nil {
		var first int64
		if len(rows) > 0 {
			first = rows[0].InvoiceID
		}
		open, err = repo.OpenPayables(r.Context(), sessionCompany(r), first)
	}
	if err != nil {
		h.logger.Error("invoices to pay", slog.Any("error", err))
	}
	if problem == nil && len(rows) == 1 {
		for _, invoice := range open {
			if invoice.ID == rows[0].InvoiceID {
				rows[0].Amount = invoice.ToPay
				data["Form"] = map[string]string{"amount": invoice.ToPay, "method": "TRANSFER"}
			}
		}
	}
	if len(rows) == 0 {
		data["Rows"] = []paymentRow{{}}
	}
	data["Invoices"] = open
	h.render(w, r, "pages/ap/ap_payment_form.html", data, status)
}

// paymentRow is what a payment form says about an invoice.
type paymentRow struct {
	InvoiceID int64
	Amount    string
}
