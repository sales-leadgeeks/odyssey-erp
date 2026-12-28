// Package credits keeps money of payments that settles no invoice: what a customer or the company
// paid too much, or got back an invoice for. It is used for another invoice, or paid back.
package credits

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/finance/banking"
	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/masterdata/choices"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
)

// Errors of the service.
var (
	ErrNotFound   = errors.New("credits: payment has no free money")
	ErrTooMuch    = errors.New("credits: more than is free or open")
	ErrAmount     = errors.New("credits: amount required")
	ErrInvoice    = errors.New("credits: invoice cannot be settled with the credit")
	ErrWithhold   = errors.New("credits: tax has to be withheld from the invoice")
	ErrWithheld   = errors.New("credits: tax was withheld with the payment")
	ErrUnrated    = errors.New("credits: exchange rate of an earlier release is not known")
	ErrByProvider = errors.New("credits: payment was settled by a provider")
	ErrDay        = errors.New("credits: day of the refund")
	ErrReason     = errors.New("credits: reason required")
	ErrOtherOrder = errors.New("credits: advance is for another order")
	ErrLessVAT    = errors.New("credits: invoice has less VAT than the part of the advance")
	ErrNumbered   = errors.New("credits: tax invoice was written without the advance")
	ErrWritten    = errors.New("credits: tax invoice was written with the advance")
	ErrUnrecorded = errors.New("credits: tax record of the invoice was cancelled")
	ErrTooLarge   = errors.New("credits: amount is too large for the books")
)

func init() {
	for err, message := range map[error]string{
		ErrNotFound:   "Pembayaran ini tidak memiliki sisa dana / This payment has no money left",
		ErrTooMuch:    "Lebih banyak daripada sisa dana atau sisa faktur / More than is left of the money or open on the invoice",
		ErrAmount:     "Isi jumlah lebih dari nol, dengan paling banyak dua desimal / Enter an amount above zero with at most two decimals",
		ErrTooLarge:   "Jumlahnya terlalu besar; paling banyak 999.999.999.999,99, juga dalam mata uang pembukuan / The amount is too large; at most 999,999,999,999.99, also in the currency of the books",
		ErrInvoice:    "Pilih faktur terbuka dari pihak dan mata uang yang sama, yang tidak ada dalam batch pembayaran / Choose an open invoice of the same party and currency that is in no payment batch",
		ErrWithhold:   "Dari faktur ini pajak harus dipotong; bayarlah dengan uang / Tax has to be withheld from this invoice; pay it with money",
		ErrWithheld:   "Dengan pembayaran faktur ini pajak dicatat oleh versi terdahulu tanpa jurnal, sehingga dananya tidak dapat dilepas; balik pembayaran itu dahulu / An earlier release recorded tax with the payment of this invoice without a journal, so its money cannot be freed; reverse that payment first",
		ErrUnrated:    "Versi terdahulu tidak mencatat kurs pembayaran atau faktur ini; balik pembayarannya dan catat lagi / An earlier release did not record the exchange rate of this payment or its invoice; reverse the payment and record it again",
		ErrByProvider: "Pembayaran ini diselesaikan oleh penyedia pembayaran; dananya harus kembali melalui penyedia itu / This payment was settled by a payment provider; the money has to go back through it",
		ErrDay:        "Tanggal pengembalian ada di antara pembayaran dan hari ini / The money went back between the payment and today",
		ErrReason:     "Tulis alasannya / Give a reason",
		ErrLessVAT:    "PPN faktur ini lebih kecil daripada PPN bagian uang muka itu; pakai lebih sedikit, atau catat pengembaliannya / This invoice has less VAT than that part of the advance; use less of it, or record that it was paid back",
		ErrNumbered:   "Faktur pajak dari faktur ini sudah bernomor atau ada di berkas untuk Coretax, tanpa uang muka ini. Uang muka dengan PPN direncanakan pada draf faktur; untuk yang ini tarik dahulu berkasnya / The tax invoice of this invoice has its number, or is in a file for Coretax, without this advance. Advances with VAT are planned on the draft of an invoice; for this one withdraw the file first",
		ErrWritten:    "Faktur pajak dari faktur ini sudah bernomor atau ada di berkas untuk Coretax, dan memuat uang muka ini. Batalkan fakturnya, dan uang mukanya kembali; bila masa pajaknya sudah dikunci, buat nota kredit. Berkas yang belum bernomor dapat ditarik dahulu / The tax invoice of this invoice has its number, or is in a file for Coretax, and has this advance. Void the invoice, and the advance is free again; if its tax period is locked, write a credit note. A file without numbers can be withdrawn first",
		ErrUnrecorded: "Catatan pajak dari faktur ini sudah dibatalkan atau diganti, jadi PPN uang muka tidak dapat berubah dengannya. Batalkan fakturnya / The tax record of this invoice was cancelled or replaced, so VAT of an advance cannot change with it. Void the invoice",
		ErrOtherOrder: "Uang muka ini untuk pesanan lain; tulis alasannya bila tetap dipakai untuk faktur ini / This advance is for another order; give a reason to use it for this invoice nevertheless",
	} {
		shared.RegisterUserSafeMessage(err, message)
	}
}

// Side is the money of customers or that of suppliers.
type Side string

// The sides. They are parts of table names.
const (
	Receivable Side = "ar"
	Payable    Side = "ap"
)

// Ledger posts money that is paid back, and moves of money.
type Ledger interface {
	MoveLedger
	// PostAdvanceTx posts money that came or went without an invoice, worth paid in the currency of the company.
	PostAdvanceTx(ctx context.Context, tx pgx.Tx, side string, paymentID int64, number string, paid fx.Decimal, day time.Time, actorID int64) error
	// PostRefundTx posts what was paid in the currency of the company, for money that the ledger carries at carried.
	PostRefundTx(ctx context.Context, tx pgx.Tx, side string, refundID int64, number string, paid, carried fx.Decimal, day time.Time, actorID int64) error
	// ReverseRefundTx takes the journal of a refund back, for payment backID. The ledger has to have more for the free money
	// than it had for the refund, or less: that is an exchange difference.
	ReverseRefundTx(ctx context.Context, tx pgx.Tx, side string, refundID, backID int64, more fx.Decimal, day time.Time, actorID int64) error
}

// Service uses free money.
type Service struct {
	pool   *pgxpool.Pool
	ledger Ledger
	rates  fx.FXRateResolver
	tax    Withholder
	banks  *banking.Service
}

// KeepBack lets advances to suppliers be used for invoices of which tax has to be withheld.
func (s *Service) KeepBack(tax Withholder) { s.tax = tax }

// TakeFrom lets rows of statements become advances.
func (s *Service) TakeFrom(banks *banking.Service) { s.banks = banks }

// NewService returns a service. Without rates, money in a foreign currency cannot be paid back by hand.
func NewService(pool *pgxpool.Pool, ledger Ledger, rates fx.FXRateResolver) *Service {
	return &Service{pool: pool, ledger: ledger, rates: rates}
}

// Credit is a payment with free money.
type Credit struct {
	ID       int64
	Number   string
	Party    string
	PartyID  int64
	Currency string
	PaidAt   time.Time
	Open     string
	Foreign  bool   // not in the currency of the company
	Provider bool   // settled by a payment provider
	Base     string // the currency of the company
	Advance  bool   // on an account of its own, and not with receivables or payables
	OrderID  int64  // that an advance is for, or zero
	Order    string
	VAT      string // what is left of the VAT of an advance, in its currency
	vatBase  string // and in rupiah
}

// Taxed reports whether an advance has VAT left.
func (c Credit) Taxed() bool { return strings.Trim(c.VAT, "0.-") != "" }

// Left reports whether any of the money is unused.
func (c Credit) Left() bool { return strings.Trim(c.Open, "0.-") != "" }

func scan(row pgx.CollectableRow) (c Credit, err error) {
	err = row.Scan(&c.ID, &c.Number, &c.Party, &c.PartyID, &c.Currency, &c.PaidAt, &c.Open, &c.Foreign, &c.Provider, &c.Base, &c.Advance, &c.OrderID, &c.Order, &c.VAT, &c.vatBase)
	return c, err
}

// creditColumns are the columns of a Credit k of a company co.
const creditColumns = `k.id,k.number,k.party,k.party_id,k.currency,k.paid_at,k.open::numeric(18,2)::text,k.currency<>COALESCE(UPPER(co.base_currency),'IDR'),k.by_provider,COALESCE(UPPER(co.base_currency),'IDR'),k.advance_account_id IS NOT NULL,COALESCE(k.order_id,0),
	COALESCE(CASE k.side WHEN 'ar' THEN (SELECT o.doc_number FROM sales_orders o WHERE o.id=k.order_id AND o.company_id=k.company_id) ELSE (SELECT o.number FROM pos o WHERE o.id=k.order_id AND o.company_id=k.company_id) END,''),k.vat::text,k.vat_base::text`

// List returns the payments of a company with free money that are no advances, at most 500.
func (s *Service) List(ctx context.Context, side Side, companyID int64) ([]Credit, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+creditColumns+`
		FROM payment_credits k JOIN companies co ON co.id=k.company_id WHERE k.side=$1 AND k.company_id=$2 AND k.open>0 AND k.advance_account_id IS NULL ORDER BY k.party,k.paid_at,k.id LIMIT 500`, side, companyID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, scan)
}

type querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// find returns a payment of a company that may have free money.
func find(ctx context.Context, db querier, side Side, companyID, id int64) (Credit, error) {
	rows, err := db.Query(ctx, `SELECT `+creditColumns+`
		FROM payment_credits k JOIN companies co ON co.id=k.company_id WHERE k.side=$1 AND k.company_id=$2 AND k.id=$3`, side, companyID, id)
	if err != nil {
		return Credit{}, err
	}
	credit, err := pgx.CollectExactlyOneRow(rows, scan)
	if errors.Is(err, pgx.ErrNoRows) {
		err = ErrNotFound
	}
	return credit, err
}

// Invoice is one that a credit can settle.
type Invoice struct {
	ID           int64
	Number, Open string // what the money can pay of it
	Same         bool   // it is of the order that an advance is for
}

// Settled is what the money pays of an invoice in all.
type Settled struct {
	InvoiceID      int64
	Number, Amount string
}

// Use is something that happened with the money of a payment.
type Use struct {
	ID      int64  // of the refund
	Invoice string // or empty for a refund
	Amount  string
	Day     time.Time
	Note    string
	Back    bool // a refund that can still be taken back
}

// Detail is a credit with what can be done with it, and what was.
type Detail struct {
	Credit
	Invoices []Invoice
	Uses     []Use
	Settled  []Settled                    // of an advance, to be taken back
	Banks    []sqlc.ActiveBankAccountsRow // through which a refund can go
	Bank     int64                        // through which the payment went
}

// Detail returns a payment that has or had free money.
func (s *Service) Detail(ctx context.Context, side Side, companyID, id int64) (d Detail, err error) {
	if d.Credit, err = find(ctx, s.pool, side, companyID, id); err != nil {
		return d, err
	}
	rows, err := s.pool.Query(ctx, `SELECT i.id,i.number,(i.balance-COALESCE(w.due,0))::numeric(18,2)::text,$5::bigint<>0 AND invoice_of_order(i.side,i.id,$5) AS same FROM invoice_balances i LEFT JOIN ap_invoice_withholding w ON i.side='ap' AND i.tax_due AND w.ap_invoice_id=i.id
		WHERE i.side=$1 AND i.party_id=$2 AND i.company_id=$3 AND i.currency=$4 AND i.status='POSTED' AND i.balance>0 AND NOT i.in_batch AND ($6 OR NOT i.tax_due) ORDER BY same DESC,i.due_at,i.id LIMIT 500`, side, d.PartyID, companyID, d.Currency, d.OrderID, d.Advance && s.tax != nil)
	if err != nil {
		return d, err
	}
	if d.Invoices, err = pgx.CollectRows(rows, pgx.RowToStructByPos[Invoice]); err != nil {
		return d, err
	}
	if d.Banks, err = choices.NewService(s.pool).BankAccounts(ctx, companyID, d.Currency); err != nil {
		return d, err
	}
	if err := s.pool.QueryRow(ctx, `SELECT COALESCE((SELECT bank_account_id FROM ar_payments WHERE $2='ar' AND id=$1 AND company_id=$3),(SELECT bank_account_id FROM ap_payments WHERE $2='ap' AND id=$1 AND company_id=$3),0)`, id, side, companyID).Scan(&d.Bank); err != nil {
		return d, err
	}
	if side == Receivable {
		rows, err = s.pool.Query(ctx, `SELECT 0::bigint AS id,i.number,a.amount::numeric(18,2)::text,COALESCE(a.applied_on,p.paid_at::date) AS day,'' AS note,FALSE FROM ar_payment_allocations a JOIN ar_payments p ON p.id=a.ar_payment_id JOIN ar_invoices i ON i.id=a.ar_invoice_id WHERE p.id=$1 AND p.company_id=$2
			UNION ALL SELECT r.id,'',(-r.amount)::numeric(18,2)::text,r.paid_at::date,r.note,r.amount<0 AND r.provider_refund IS NULL AND NOT EXISTS (SELECT 1 FROM ar_payments b WHERE b.reverses_id=r.id) FROM ar_payments r WHERE r.refunds_id=$1 AND r.company_id=$2 ORDER BY day,id`, id, companyID)
	} else {
		rows, err = s.pool.Query(ctx, `SELECT 0::bigint AS id,i.number,(a.amount-a.withheld)::numeric(18,2)::text,COALESCE(a.applied_on,p.paid_at) AS day,'' AS note,FALSE FROM ap_payment_allocations a JOIN ap_payments p ON p.id=a.ap_payment_id JOIN ap_invoices i ON i.id=a.ap_invoice_id WHERE p.id=$1 AND p.company_id=$2
			UNION ALL SELECT r.id,'',(-r.amount)::numeric(18,2)::text,r.paid_at,r.note,r.amount<0 AND NOT EXISTS (SELECT 1 FROM ap_payments b WHERE b.reverses_id=r.id) FROM ap_payments r WHERE r.refunds_id=$1 AND r.company_id=$2 ORDER BY day,id`, id, companyID)
	}
	if err != nil {
		return d, err
	}
	if d.Uses, err = pgx.CollectRows(rows, pgx.RowToStructByPos[Use]); err != nil || !d.Advance {
		return d, err
	}
	rows, err = s.pool.Query(ctx, Mover{Side: side}.sql(`SELECT i.id,i.number,SUM(a.amount)::numeric(18,2)::text FROM {ar}_payment_allocations a JOIN {ar}_invoices i ON i.id=a.{ar}_invoice_id JOIN {ar}_payments p ON p.id=a.{ar}_payment_id WHERE p.id=$1 AND p.company_id=$2 GROUP BY i.id HAVING SUM(a.amount)>0 ORDER BY i.id`), id, companyID)
	if err != nil {
		return d, err
	}
	d.Settled, err = pgx.CollectRows(rows, pgx.RowToStructByPos[Settled])
	return d, err
}

// lock lets nobody else use money of a payment until the transaction ends.
func lock(ctx context.Context, tx pgx.Tx, side Side, companyID, id int64) error {
	query := `UPDATE ar_payments SET updated_at=NOW() WHERE id=$1 AND company_id=$2`
	if side == Payable {
		query = `UPDATE ap_payments SET updated_at=NOW() WHERE id=$1 AND company_id=$2`
	}
	return shared.ChangedBy(tx.Exec(ctx, query, id, companyID))
}

// lockInvoice locks the invoice that a refund of a payment names, before the payment as everywhere:
// storing the refund would lock it afterwards.
func lockInvoice(ctx context.Context, tx pgx.Tx, side Side, companyID, id int64) error {
	query := `SELECT 1 FROM ar_invoices WHERE id=(SELECT COALESCE(p.ar_invoice_id,(SELECT MIN(a.ar_invoice_id) FROM ar_payment_allocations a WHERE a.ar_payment_id=p.id)) FROM ar_payments p WHERE p.id=$1 AND p.company_id=$2) FOR KEY SHARE`
	if side == Payable {
		query = `SELECT 1 FROM ap_invoices WHERE id=(SELECT COALESCE(p.ap_invoice_id,(SELECT MIN(a.ap_invoice_id) FROM ap_payment_allocations a WHERE a.ap_payment_id=p.id)) FROM ap_payments p WHERE p.id=$1 AND p.company_id=$2) FOR KEY SHARE`
	}
	_, err := tx.Exec(ctx, query, id, companyID)
	return err
}

// free locks a payment and returns what is free of it.
func free(ctx context.Context, tx pgx.Tx, side Side, companyID, id int64) (Credit, fx.Decimal, error) {
	if err := lock(ctx, tx, side, companyID, id); errors.Is(err, shared.ErrNotFound) {
		return Credit{}, fx.Decimal{}, ErrNotFound
	} else if err != nil {
		return Credit{}, fx.Decimal{}, err
	}
	credit, err := find(ctx, tx, side, companyID, id)
	if err != nil {
		return Credit{}, fx.Decimal{}, err
	}
	open, err := fx.ParseDecimal(credit.Open)
	return credit, open, err
}

// tooLarge is what neither the ledger nor a payment can have.
var tooLarge = fx.MustDecimal("999999999999.995")

// money reads a positive amount with at most two decimals.
func money(text string) (fx.Decimal, error) {
	amount, err := shared.ParseMoneyText(text)
	if errors.Is(err, shared.ErrUnclearAmount) {
		return fx.Decimal{}, err
	}
	value, parseErr := fx.ParseDecimal(amount)
	if err != nil || parseErr != nil || value.Cmp(value.Round(2)) != 0 || value.Cmp(fx.MustDecimal("0")) <= 0 {
		return fx.Decimal{}, ErrAmount
	}
	return value, nil
}

// Settle uses free money for an open invoice of the same party. A journal is only needed in a foreign currency, if the
// rates of the two differ: both are in the same control account. An advance always needs one, and a reason if it is for
// another order; of an invoice of a supplier, tax is withheld with it as with a payment.
func (s *Service) Settle(ctx context.Context, side Side, companyID, actorID, id, invoiceID int64, text, note string) error {
	note = strings.TrimSpace(note)
	amount, err := money(text)
	if err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		return s.settle(ctx, tx, side, companyID, actorID, id, invoiceID, amount, note, false)
	})
}

// unwritten refuses to change what an invoice has used of advances with VAT: with already, if it is one of a customer whose tax
// invoice has its number or is in a file for Coretax, and if its tax record was cancelled by hand, as the ledger would change
// without it. Nobody can do either until the transaction ends. The invoice has to be locked.
func unwritten(ctx context.Context, tx pgx.Tx, side Side, companyID, invoiceID int64, already error) error {
	source := strings.ToUpper(string(side)) + "_INVOICE"
	// A file is written with the tax period locked, and may have this invoice in a moment.
	if _, err := tx.Exec(ctx, `SELECT 1 FROM tax_periods WHERE id=(SELECT d.tax_period_id FROM tax_documents d WHERE d.company_id=$2 AND d.source_type=$3 AND d.source_id=$1) FOR SHARE`, invoiceID, companyID, source); err != nil {
		return err
	}
	var issued, written bool
	err := tx.QueryRow(ctx, `SELECT d.status='ISSUED',d.source_type='AR_INVOICE' AND (d.tax_number IS NOT NULL OR EXISTS (SELECT 1 FROM tax_invoice_file_documents x JOIN tax_invoice_files f ON f.id=x.file_id AND f.withdrawn_at IS NULL WHERE x.tax_document_id=d.id))
		FROM v_tax_document_status d WHERE d.company_id=$2 AND d.source_type=$3 AND d.source_id=$1`, invoiceID, companyID, source).Scan(&issued, &written)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return nil // not recorded yet
	case err != nil:
		return err
	case !issued:
		return ErrUnrecorded
	case written:
		return already
	}
	return nil
}

// settle is Settle in a transaction. planned says that the invoice is posted by it, so that nobody has written a tax invoice
// for it yet.
func (s *Service) settle(ctx context.Context, tx pgx.Tx, side Side, companyID, actorID, id, invoiceID int64, amount fx.Decimal, note string, planned bool) error {
	// The invoice first, as a new payment does.
	query := `SELECT 1 FROM ar_invoices WHERE id=$1 AND company_id=$2 FOR UPDATE`
	if side == Payable {
		query = `SELECT 1 FROM ap_invoices WHERE id=$1 AND company_id=$2 FOR UPDATE`
	}
	if _, err := tx.Exec(ctx, query, invoiceID, companyID); err != nil {
		return err
	}
	credit, open, err := free(ctx, tx, side, companyID, id)
	if err != nil {
		return err
	}
	var usable, taxed, same bool
	var number, left string
	err = tx.QueryRow(ctx, `SELECT i.status='POSTED' AND i.party_id=$4 AND i.currency=$5 AND NOT i.in_batch,i.tax_due,i.number,i.balance::text,invoice_of_order(i.side,i.id,$6) FROM invoice_balances i WHERE i.side=$1 AND i.company_id=$2 AND i.id=$3`, side, companyID, invoiceID, credit.PartyID, credit.Currency, credit.OrderID).Scan(&usable, &taxed, &number, &left, &same)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && !usable {
		return ErrInvoice
	}
	if err != nil {
		return err
	}
	if taxed && (!credit.Advance || s.tax == nil) {
		return ErrWithhold
	}
	if credit.OrderID != 0 && !same && note == "" {
		return ErrOtherOrder
	}
	if !planned && credit.Taxed() {
		if err := unwritten(ctx, tx, side, companyID, invoiceID, ErrNumbered); err != nil {
			return err
		}
	}

	due, err := fx.ParseDecimal(left)
	if err != nil {
		return err
	}
	if amount.Cmp(open) > 0 || amount.Cmp(due) > 0 {
		return ErrTooMuch
	}
	if err := (Mover{Side: side, Ledger: s.ledger, Withhold: s.tax}).on(ctx, tx, id, invoiceID, amount, open, due, actorID); err != nil {
		return err
	}
	if side == Payable { // receivables have a trigger for it
		if _, err := tx.Exec(ctx, `UPDATE ap_invoices i SET status='PAID',updated_at=NOW() WHERE i.id=$1 AND i.status='POSTED' AND (SELECT b.balance FROM invoice_balances b WHERE b.side='ap' AND b.id=i.id)<=0`, invoiceID); err != nil {
			return err
		}
	}
	meta := map[string]any{"payment": credit.Number, "invoice": number, "amount": amount.Round(2).String()}
	if note != "" {
		meta["order"], meta["note"] = credit.Order, note
	}
	return audit(ctx, tx, side, companyID, actorID, "settle", id, meta)
}

// Refund records that free money was paid back on a day, through a bank account or, without one, that of all payments.
func (s *Service) Refund(ctx context.Context, side Side, companyID, actorID, id int64, text string, day time.Time, note string, bankAccount int64) error {
	amount, err := money(text)
	if err != nil {
		return err
	}
	if note = strings.TrimSpace(note); note == "" {
		return ErrReason
	}
	// Before the transaction: it reads on a connection of its own, and those who wait for locks may have all of them.
	rate, err := s.rateOf(ctx, side, companyID, id, day)
	if err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := lockInvoice(ctx, tx, side, companyID, id); err != nil {
			return err
		}
		credit, open, err := free(ctx, tx, side, companyID, id)
		if err != nil {
			return err
		}
		if amount.Cmp(open) > 0 {
			return ErrTooMuch
		}
		if on := day.Format(time.DateOnly); on < credit.PaidAt.Format(time.DateOnly) || on > shared.BusinessToday().Format(time.DateOnly) {
			return ErrDay
		}
		if credit.Provider {
			return ErrByProvider
		}
		paid, carried, err := worth(ctx, tx, side, credit, amount, open, rate)
		if err != nil {
			return err
		}
		left, err := vatOf(credit.VAT, credit.vatBase)
		if err != nil {
			return err
		}
		taxed := left.share(amount, open, placesOf(credit.Currency)).negative()
		if err := s.taxMonth(ctx, tx, companyID, day, taxed); err != nil {
			return err
		}
		query := `INSERT INTO ar_payments(number,amount,original_currency_amount,base_amount,paid_at,method,note,created_by,refunds_id,ar_invoice_id,currency,base_currency,fx_rate,fx_rate_date,fx_rate_source,fx_rate_locked_at,bank_account_id,customer_id,advance_account_id,sales_order_id,vat,vat_base,vat_account_id)
			SELECT p.number||'-K'||(SELECT COUNT(*)+1 FROM ar_payments r WHERE r.refunds_id=p.id),-$2::numeric,-$2::numeric,-$6::numeric,$3::date,'TRANSFER',$4,$5,p.id,CASE WHEN p.advance_account_id IS NULL THEN COALESCE(p.ar_invoice_id,(SELECT MIN(a.ar_invoice_id) FROM ar_payment_allocations a WHERE a.ar_payment_id=p.id)) END,p.currency,p.base_currency,p.fx_rate,p.fx_rate_date,p.fx_rate_source,p.fx_rate_locked_at,NULLIF($8::bigint,0),p.customer_id,p.advance_account_id,p.sales_order_id,$9::numeric,$10::numeric,p.vat_account_id
			FROM ar_payments p WHERE p.id=$1 AND p.company_id=$7 RETURNING id,number`
		if side == Payable {
			query = `INSERT INTO ap_payments(number,amount,original_currency_amount,base_amount,paid_at,method,note,created_by,refunds_id,ap_invoice_id,supplier_id,currency,base_currency,fx_rate,fx_rate_date,fx_rate_source,fx_rate_locked_at,bank_account_id,company_id,advance_account_id,purchase_order_id,vat,vat_base,vat_account_id,tax_number)
			SELECT p.number||'-K'||(SELECT COUNT(*)+1 FROM ap_payments r WHERE r.refunds_id=p.id),-$2::numeric,-$2::numeric,-$6::numeric,$3::date,'TRANSFER',$4,$5,p.id,CASE WHEN p.advance_account_id IS NULL THEN COALESCE(p.ap_invoice_id,(SELECT MIN(a.ap_invoice_id) FROM ap_payment_allocations a WHERE a.ap_payment_id=p.id)) END,p.supplier_id,p.currency,p.base_currency,p.fx_rate,p.fx_rate_date,p.fx_rate_source,p.fx_rate_locked_at,NULLIF($8::bigint,0),p.company_id,p.advance_account_id,p.purchase_order_id,$9::numeric,$10::numeric,p.vat_account_id,p.tax_number
			FROM ap_payments p WHERE p.id=$1 AND p.company_id=$7 RETURNING id,number`
		}
		var refund int64
		var number string
		if err := tx.QueryRow(ctx, query, id, amount.String(), day.Format(time.DateOnly), note, actorID, carried.String(), companyID, bankAccount, taxed.Amount.String(), taxed.Base.String()).Scan(&refund, &number); err != nil {
			return err
		}
		if err := s.ledger.PostRefundTx(ctx, tx, string(side), refund, number, paid, carried, day, actorID); err != nil {
			return err
		}
		return audit(ctx, tx, side, companyID, actorID, "refund", id, map[string]any{"payment": credit.Number, "refund": number, "amount": amount.Round(2).String(), "day": day.Format(time.DateOnly), "rate": rate.String(), "note": note})
	})
}

// taxMonth refuses to move VAT in a month whose tax is locked, and holds the month otherwise.
func (s *Service) taxMonth(ctx context.Context, tx pgx.Tx, companyID int64, day time.Time, moved vat) error {
	if s.tax == nil || moved.Base.IsZero() {
		return nil
	}
	return s.tax.HoldMonth(ctx, tx, companyID, day)
}

// rateOf returns what the currency of a payment is worth on a day.
func (s *Service) rateOf(ctx context.Context, side Side, companyID, id int64, day time.Time) (fx.Decimal, error) {
	credit, err := find(ctx, s.pool, side, companyID, id)
	if err != nil {
		return fx.Decimal{}, err
	}
	if !credit.Foreign {
		return fx.MustDecimal("1"), nil
	}
	if s.rates == nil {
		return fx.Decimal{}, errors.New("credits: nobody says the exchange rate")
	}
	quote, err := s.rates.Resolve(ctx, credit.Base, credit.Currency, day)
	return quote.Rate, err
}

// worth returns what a refund is in the currency of the company: at rate, which is that of its day and what the bank
// books, and at that of the payment, which is what the ledger has.
func worth(ctx context.Context, tx pgx.Tx, side Side, credit Credit, amount, open, rate fx.Decimal) (paid, carried fx.Decimal, err error) {
	if !credit.Foreign {
		return amount, amount, nil
	}
	mover := Mover{Side: side}
	var invoice int64
	var text string
	if err = tx.QueryRow(ctx, mover.sql(`SELECT COALESCE(NULLIF(p.fx_rate,0),1)::text,COALESCE((SELECT MIN(a.{ar}_invoice_id) FROM {ar}_payment_allocations a WHERE a.{ar}_payment_id=p.id),p.{ar}_invoice_id,0) FROM {ar}_payments p WHERE p.id=$1`), credit.ID).Scan(&text, &invoice); err != nil {
		return
	}
	if err = mover.rated(ctx, tx, credit.ID, invoice); err != nil {
		return
	}
	was, err := fx.ParseDecimal(text)
	if amount.Mul(rate).Cmp(tooLarge) >= 0 {
		err = ErrTooLarge
	}
	return amount.Mul(rate).Round(2), open.Mul(was).Round(2).Sub(open.Sub(amount).Mul(was).Round(2)), err
}

// TakeBack corrects a refund that did not happen, today: its own month may be closed. That of a provider is
// taken back by RefundFailed.
func (s *Service) TakeBack(ctx context.Context, side Side, companyID, actorID, id, refundID int64, note string) error {
	if note = strings.TrimSpace(note); note == "" {
		return ErrReason
	}
	return s.takeBack(ctx, side, companyID, actorID, id, refundID, note, false)
}

// RefundFailed takes back the refund of a provider that did not reach the customer: the money is there again, and
// settles nothing. It accepts one that was taken back already.
func (s *Service) RefundFailed(ctx context.Context, companyID, actorID, id int64, name, note string) error {
	var refund int64
	var done bool
	err := s.pool.QueryRow(ctx, `SELECT r.id,EXISTS (SELECT 1 FROM ar_payments b WHERE b.reverses_id=r.id) FROM ar_payments r WHERE r.refunds_id=$1 AND r.provider_refund=$2 AND r.company_id=$3`, id, name, companyID).Scan(&refund, &done)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil || done {
		return err
	}
	return s.takeBack(ctx, Receivable, companyID, actorID, id, refund, note, true)
}

func (s *Service) takeBack(ctx context.Context, side Side, companyID, actorID, id, refundID int64, note string, provider bool) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := lockInvoice(ctx, tx, side, companyID, id); err != nil {
			return err
		}
		credit, open, err := free(ctx, tx, side, companyID, id)
		if err != nil {
			return err
		}
		gained, more, err := regained(ctx, tx, side, companyID, id, refundID, open)
		if err != nil {
			return err
		}
		today := shared.BusinessToday()
		var vatted bool
		if err := tx.QueryRow(ctx, Mover{Side: side}.sql(`SELECT vat_account_id IS NOT NULL FROM {ar}_payments WHERE id=$1 AND company_id=$2`), id, companyID).Scan(&vatted); err != nil {
			return err
		}
		if vatted {
			if err := s.taxMonth(ctx, tx, companyID, today, vat{Base: fx.MustDecimal("1")}); err != nil {
				return err
			}
		}
		query := `INSERT INTO ar_payments(number,amount,original_currency_amount,base_amount,paid_at,method,note,created_by,refunds_id,reverses_id,ar_invoice_id,currency,base_currency,fx_rate,fx_rate_date,fx_rate_source,fx_rate_locked_at,bank_account_id,customer_id,advance_account_id,sales_order_id,vat,vat_base,vat_account_id)
			SELECT r.number||'-R',-r.amount,-r.original_currency_amount,$8::numeric,$5::date,r.method,$3,$4,r.refunds_id,r.id,r.ar_invoice_id,r.currency,r.base_currency,r.fx_rate,r.fx_rate_date,r.fx_rate_source,r.fx_rate_locked_at,r.bank_account_id,r.customer_id,r.advance_account_id,r.sales_order_id,-r.vat,-r.vat_base,r.vat_account_id
			FROM ar_payments r WHERE r.id=$1 AND r.company_id=$7 AND r.refunds_id=$2 AND r.amount<0 AND (r.provider_refund IS NOT NULL)=$6 AND NOT EXISTS (SELECT 1 FROM ar_payments b WHERE b.reverses_id=r.id)`
		if side == Payable {
			query = `INSERT INTO ap_payments(number,amount,original_currency_amount,base_amount,paid_at,method,note,created_by,refunds_id,reverses_id,ap_invoice_id,supplier_id,currency,base_currency,fx_rate,fx_rate_date,fx_rate_source,fx_rate_locked_at,bank_account_id,company_id,advance_account_id,purchase_order_id,vat,vat_base,vat_account_id,tax_number)
			SELECT r.number||'-R',-r.amount,-r.original_currency_amount,$8::numeric,$5::date,r.method,$3,$4,r.refunds_id,r.id,r.ap_invoice_id,r.supplier_id,r.currency,r.base_currency,r.fx_rate,r.fx_rate_date,r.fx_rate_source,r.fx_rate_locked_at,r.bank_account_id,r.company_id,r.advance_account_id,r.purchase_order_id,-r.vat,-r.vat_base,r.vat_account_id,r.tax_number
			FROM ap_payments r WHERE r.id=$1 AND r.company_id=$7 AND r.refunds_id=$2 AND r.amount<0 AND NOT $6 AND NOT EXISTS (SELECT 1 FROM ap_payments b WHERE b.reverses_id=r.id)`
		}
		var back int64
		err = tx.QueryRow(ctx, query+` RETURNING id`, refundID, id, note, actorID, today.Format(time.DateOnly), provider, companyID, gained.String()).Scan(&back)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if err := s.ledger.ReverseRefundTx(ctx, tx, string(side), refundID, back, more, today, actorID); err != nil {
			return err
		}
		if err := banking.Moved(ctx, tx, string(side), back); err != nil {
			return err
		}
		return audit(ctx, tx, side, companyID, actorID, "refund-reversed", id, map[string]any{"payment": credit.Number, "refund_id": refundID, "note": note})
	})
}

// regained returns what the ledger has more for the free money of a payment, of which open is there, once a refund is taken
// back, and how much that is beyond what it had for the refund. An invoice may have used some in between, and then the
// cents round another way.
func regained(ctx context.Context, tx pgx.Tx, side Side, companyID, id, refundID int64, open fx.Decimal) (gained, more fx.Decimal, err error) {
	var texts [3]string
	err = tx.QueryRow(ctx, Mover{Side: side}.sql(`SELECT (-r.amount)::text,COALESCE(-r.base_amount,-r.amount)::text,COALESCE(NULLIF(p.fx_rate,0),1)::text FROM {ar}_payments r JOIN {ar}_payments p ON p.id=r.refunds_id WHERE r.id=$1 AND r.refunds_id=$2 AND r.company_id=$3 AND r.amount<0`), refundID, id, companyID).Scan(&texts[0], &texts[1], &texts[2])
	if errors.Is(err, pgx.ErrNoRows) {
		err = ErrNotFound
	}
	if err != nil {
		return
	}
	v, err := numbers(texts[:]...)
	if err != nil {
		return
	}
	gained = open.Add(v[0]).Mul(v[2]).Round(2).Sub(open.Mul(v[2]).Round(2))
	return gained, gained.Sub(v[1]), nil
}

func audit(ctx context.Context, tx pgx.Tx, side Side, companyID, actorID int64, action string, id int64, meta map[string]any) error {
	return shared.RecordAudit(ctx, tx, shared.AuditLog{CompanyID: companyID, ActorID: actorID, Action: action, Entity: string(side) + "_payment", EntityID: strconv.FormatInt(id, 10), Meta: meta})
}

// Refunded reports whether money of a payment was paid back, so that it cannot be reversed whole.
func Refunded(ctx context.Context, tx pgx.Tx, side Side, id int64) (refunded bool, err error) {
	if err := tx.QueryRow(ctx, `SELECT COALESCE((SELECT SUM(amount) FROM ar_payments WHERE refunds_id=$1 AND $2='ar'),0)+COALESCE((SELECT SUM(amount) FROM ap_payments WHERE refunds_id=$1 AND $2='ap'),0)<>0`, id, side).Scan(&refunded); err != nil {
		return false, fmt.Errorf("credits: refunds of payment %d: %w", id, err)
	}
	return refunded, nil
}
