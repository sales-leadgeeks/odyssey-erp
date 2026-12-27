package ap

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"

	accountingmoney "github.com/odyssey-erp/odyssey-erp/internal/accounting/money"
	"github.com/odyssey-erp/odyssey-erp/internal/accounting/periods"
	"github.com/odyssey-erp/odyssey-erp/internal/finance/credits"
	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/procurement"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
	"github.com/odyssey-erp/odyssey-erp/internal/tax"
)

// ErrWithholdingChoice refuses to change what is withheld from an invoice.
var ErrWithholdingChoice = errors.New("ap: withholding cannot be changed")

// ErrWithholdingPosts refuses a change that posts, to somebody who may not post invoices.
var ErrWithholdingPosts = errors.New("ap: withholding with a posted invoice needs the right to post")

// ErrInPaymentBatch keeps an invoice as it was approved for a payment batch: whatever else
// settled or voided it meanwhile would be paid twice, or for nothing.
var ErrInPaymentBatch = errors.New("ap: invoice is in a payment batch")

func init() {
	shared.RegisterUserSafeMessage(ErrWithholdingPosts, "Pajak yang dipotong bersama faktur yang sudah diposting mengubah jurnal; mintalah kepada yang boleh memposting faktur / Tax that is withheld with a posted invoice changes the ledger; ask somebody who may post invoices")
	shared.RegisterUserSafeMessage(ErrInPaymentBatch, "Faktur ini ada dalam batch pembayaran; keluarkan dahulu dari batch itu / This invoice is in a payment batch; take it out of the batch first")
	shared.RegisterUserSafeMessage(ErrWithholdingChoice, "Pemotongan tidak dapat diubah: faktur sudah lunas atau batal, ada dalam batch pembayaran, jenisnya tidak berlaku pada harinya, faktur tidak memiliki nilai tanpa pajak, atau sudah dibayar sebagian sehingga pajak tidak dapat lagi dipotong bersamanya / The withholding cannot be changed: the invoice is settled or void, a payment batch has it, the type does not hold on its day, the invoice has no amount without tax, or part of it is paid and tax cannot be withheld with it any more")
}

// OpenPayable is an invoice that can be paid.
type OpenPayable = sqlc.InvoicesToPayRow

// WithholdingType is what can be withheld from a supplier for tax.
type WithholdingType struct {
	ID          int64
	Code, Name  string
	Percent     string
	WithInvoice bool // and not with its payments
}

func percent(bps int32) string { return strconv.FormatFloat(float64(bps)/100, 'f', -1, 64) }

// InvoiceWithholding is what has to be withheld of the rest of an invoice, or what was withheld with it.
type InvoiceWithholding struct {
	WithholdingType
	Due, ToPay string
}

type withholdingRepository interface {
	OpenPayables(ctx context.Context, companyID, first int64) ([]OpenPayable, error)
	WithholdingTypes(ctx context.Context, companyID, invoiceID int64) ([]WithholdingType, error)
	InvoiceWithholding(ctx context.Context, companyID, invoiceID int64) (*InvoiceWithholding, error)
}

func (r *pgRepository) OpenPayables(ctx context.Context, companyID, first int64) ([]OpenPayable, error) {
	return r.q.InvoicesToPay(ctx, sqlc.InvoicesToPayParams{CompanyID: companyID, First: first})
}

func (r *pgRepository) WithholdingTypes(ctx context.Context, companyID, invoiceID int64) ([]WithholdingType, error) {
	rows, err := r.q.WithholdingTypes(ctx, sqlc.WithholdingTypesParams{InvoiceID: invoiceID, CompanyID: companyID})
	types := make([]WithholdingType, len(rows))
	for i, row := range rows {
		types[i] = WithholdingType{ID: row.ID, Code: row.Code, Name: row.Name, Percent: percent(row.RateBps), WithInvoice: row.WithInvoice}
	}
	return types, err
}

// InvoiceWithholding returns nil if nothing is withheld from the invoice.
func (r *pgRepository) InvoiceWithholding(ctx context.Context, companyID, invoiceID int64) (*InvoiceWithholding, error) {
	row, err := r.q.InvoiceWithholding(ctx, sqlc.InvoiceWithholdingParams{InvoiceID: invoiceID, CompanyID: companyID})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return &InvoiceWithholding{WithholdingType{ID: row.WithholdingTypeID, Code: row.Code, Name: row.Name, Percent: percent(row.RateBps), WithInvoice: row.WithInvoice}, row.Due, row.ToPay}, err
}

// SetWithholding chooses what is withheld from an invoice, or nothing with zero. What was withheld with the invoice is
// given back first; the new tax is withheld at once if it goes with the invoice, and that is posted.
//
// Without mayPost only what changes no journal can be chosen: what goes with a posted invoice does.
func (s *Service) SetWithholding(ctx context.Context, companyID, invoiceID, typeID, actorID int64, mayPost bool) error {
	ctx = shared.WithAuditCompany(ctx, companyID)
	if inv, err := s.repo.GetAPInvoice(ctx, companyID, invoiceID); err != nil {
		return err
	} else if inv.OpeningID != 0 {
		return ErrOfOpening
	}
	return s.repo.WithTx(ctx, func(ctx context.Context, tx TxRepository) error {
		db := tx.PGXTx()
		// First the lock, and in the next statement what was committed while waiting for it.
		locked, err := tx.LockInvoices(ctx, []int64{invoiceID})
		if err != nil {
			return err
		}
		if locked[invoiceID].InBatch {
			return ErrInPaymentBatch
		}
		var before int64
		var with, held bool // the old or the new type goes with the invoice; and something was withheld with it
		if err := db.QueryRow(ctx, `SELECT COALESCE(i.withholding_type_id,0),EXISTS (SELECT 1 FROM tax_withholding_types w WHERE w.id IN (i.withholding_type_id,$2) AND w.recognition_event='INVOICE'),
				EXISTS (SELECT 1 FROM tax_withholding_records r LEFT JOIN ap_payments p ON p.id=r.ap_payment_id WHERE r.ap_invoice_id=i.id AND COALESCE(p.amount,0)=0)
			FROM ap_invoices i JOIN suppliers s ON s.id=i.supplier_id WHERE i.id=$1 AND COALESCE(i.company_id,s.company_id)=$3`, invoiceID, typeID, companyID).Scan(&before, &with, &held); err != nil {
			return err
		}
		status := locked[invoiceID].Status
		if before == typeID && (!with || held || status != APStatusPosted) {
			return nil
		}
		if status != APStatusDraft && status != APStatusPosted {
			return ErrWithholdingChoice
		}
		if with && status == APStatusPosted {
			if !mayPost {
				return ErrWithholdingPosts
			}
			// What was withheld goes back today, and the new tax is of the day of the invoice.
			var posted time.Time
			if err := db.QueryRow(ctx, `SELECT COALESCE(i.posted_at,NOW())::date FROM ap_invoices i JOIN suppliers s ON s.id=i.supplier_id WHERE i.id=$1 AND COALESCE(i.company_id,s.company_id)=$2`, invoiceID, companyID).Scan(&posted); err != nil {
				return err
			}
			if err := periods.Hold(ctx, db, companyID, posted, shared.BusinessToday()); err != nil {
				return err
			}
		}
		if err := s.untax(ctx, db, invoiceID, nil, actorID); err != nil {
			return err
		}
		n, err := sqlc.New(db).SetInvoiceWithholding(ctx, sqlc.SetInvoiceWithholdingParams{InvoiceID: invoiceID, CompanyID: companyID, TypeID: typeID})
		if err != nil {
			return err
		}
		if n == 0 {
			return ErrWithholdingChoice
		}
		withheld, err := s.deductWithInvoice(ctx, tx, invoiceID)
		if err != nil {
			return err
		}
		if err := s.withholdWithInvoice(ctx, tx, companyID, invoiceID, withheld, actorID); err != nil {
			return err
		}
		return shared.RecordAudit(ctx, db, shared.AuditLog{CompanyID: companyID, ActorID: actorID, Action: "set_withholding", Entity: "ap_invoice", EntityID: strconv.FormatInt(invoiceID, 10), Meta: map[string]any{"withholding_type_id": typeID, "before": before}})
	})
}

// untax gives back what was withheld together with an invoice: all, or for what a note takes off it without VAT.
func (s *Service) untax(ctx context.Context, tx pgx.Tx, invoiceID int64, net *fx.Decimal, actorID int64) error {
	ledger, ok := s.integration.(credits.MoveLedger)
	if s.tax == nil || !ok {
		return nil // nothing can have been withheld
	}
	return credits.Mover{Side: credits.Payable, Tax: s.tax, Ledger: ledger}.Untax(ctx, tx, invoiceID, net, actorID)
}

// deductWithInvoice says what is withheld with a posted invoice.
func (s *Service) deductWithInvoice(ctx context.Context, tx TxRepository, invoiceID int64) (tax.Deduction, error) {
	if s.tax == nil {
		return tax.Deduction{}, nil
	}
	return s.tax.DeductWithInvoice(ctx, tx.PGXTx(), invoiceID)
}

// withholdWithInvoice settles a part of a posted invoice with the tax that is withheld with it: a payment without money.
// Its number comes from that of the invoice, so that nobody waits for it. The caller holds the lock on the invoice.
func (s *Service) withholdWithInvoice(ctx context.Context, tx TxRepository, companyID, invoiceID int64, d tax.Deduction, actorID int64) error {
	if d.IsZero() {
		return nil
	}
	if s.integration == nil {
		return errors.New("ap: tax cannot be withheld without the ledger")
	}
	db, day := tx.PGXTx(), d.Day
	var number string
	var id int64
	var currency, base, rateText string
	if err := db.QueryRow(ctx, `WITH paid AS (INSERT INTO ap_payments(number,ap_invoice_id,supplier_id,amount,paid_at,method,note,created_by,currency,original_currency_amount,base_currency,base_amount,fx_rate,fx_rate_date,fx_rate_source,fx_rate_locked_at)
			SELECT i.number||'-T'||(SELECT COUNT(*)+1 FROM ap_payments p WHERE p.ap_invoice_id=i.id AND p.amount=0),i.id,i.supplier_id,0,$2::date,'WITHHOLDING',i.number,$3,i.currency,0,i.base_currency,0,i.fx_rate,i.fx_rate_date,i.fx_rate_source,i.fx_rate_locked_at FROM ap_invoices i JOIN suppliers s ON s.id=i.supplier_id WHERE i.id=$1 AND COALESCE(i.company_id,s.company_id)=$6 RETURNING *)
		INSERT INTO ap_payment_allocations(ap_payment_id,ap_invoice_id,amount,withheld,original_currency_amount,base_amount,currency,base_currency,fx_rate,fx_rate_date,fx_rate_source,fx_rate_locked_at)
			SELECT p.id,$1,$4::numeric,$4::numeric,$4::numeric,$5::numeric,p.currency,p.base_currency,p.fx_rate,p.fx_rate_date,p.fx_rate_source,p.fx_rate_locked_at FROM paid p RETURNING ap_payment_id,(SELECT p.number FROM paid p),COALESCE(currency,''),COALESCE(base_currency,''),COALESCE(fx_rate,1)::text`,
		invoiceID, day, actorID, d.Amount.String(), d.Rupiah.String(), companyID).Scan(&id, &number, &currency, &base, &rateText); err != nil {
		return err
	}
	if _, err := s.tax.RecordDeduction(ctx, db, d, id, actorID, day); err != nil {
		return err
	}
	if err := s.integration.HandleAPPaymentPosted(ctx, db, procurement.APPaymentPostedEvent{ID: id, Number: number, APInvoiceID: invoiceID, BaseAmount: d.Rupiah.Float64(), CashAccountID: d.AccountID, PaidAt: day, PostedBy: actorID}); err != nil {
		return err
	}
	// Tax is in whole rupiah: what that makes of an invoice in a foreign currency is an exchange difference.
	journal, ok := s.integration.(TransactionalAPPaymentFXJournalPort)
	if !ok || currency == base {
		return nil
	}
	rate, err := fx.ParseDecimal(rateText)
	if err != nil {
		return err
	}
	amount, err := accountingmoney.Parse(d.Amount.String(), 2)
	if err != nil {
		return err
	}
	rupiah, err := accountingmoney.Parse(d.Rupiah.String(), 2)
	if err != nil {
		return err
	}
	return journal.CreateAPRealizedFXJournalTx(ctx, db, &APPayment{ID: id, Number: number, Currency: currency, BaseCurrency: base, FXRate: rate, PaidAt: day, CreatedBy: actorID}, &APInvoice{ID: invoiceID, Currency: currency, BaseCurrency: base, FXRate: rate},
		APAllocationValuation{InvoiceID: invoiceID, Currency: currency, BaseCurrency: base, OriginalAmount: amount, BaseAmount: rupiah, Rate: rate})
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
	granted, err := h.rbac.Granted(r)
	if err != nil {
		h.logger.Error("permissions for withholding", slog.Any("error", err))
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}
	if err := h.service.SetWithholding(r.Context(), sessionCompany(r), id, max(kind, 0), getUserID(shared.SessionFromContext(r.Context())), slices.Contains(granted, "finance.ap.post")); err != nil {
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
	types, err := repo.WithholdingTypes(r.Context(), sessionCompany(r), invoice.ID)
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
		data["Form"] = map[string]string{"amount": r.PostFormValue("amount"), "paid_at": r.PostFormValue("paid_at"), "method": r.PostFormValue("method"), "note": r.PostFormValue("note"), "bank_account_id": r.PostFormValue("bank_account_id")}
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
	if h.choices != nil {
		if data["Banks"], err = h.choices.BankAccounts(r.Context(), sessionCompany(r), ""); err != nil {
			h.logger.Error("bank accounts for a payment", slog.Any("error", err))
		}
	}
	h.render(w, r, "pages/ap/ap_payment_form.html", data, status)
}

// paymentRow is what a payment form says about an invoice.
type paymentRow struct {
	InvoiceID int64
	Amount    string
}
