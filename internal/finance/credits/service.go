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

	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// Errors of the service.
var (
	ErrNotFound   = errors.New("credits: payment has no free money")
	ErrTooMuch    = errors.New("credits: more than is free or open")
	ErrAmount     = errors.New("credits: amount required")
	ErrInvoice    = errors.New("credits: invoice cannot be settled with the credit")
	ErrWithhold   = errors.New("credits: tax has to be withheld from the invoice")
	ErrWithheld   = errors.New("credits: tax was withheld with the payment")
	ErrCurrency   = errors.New("credits: invoice in a foreign currency")
	ErrForeign    = errors.New("credits: money in a foreign currency")
	ErrByProvider = errors.New("credits: payment was settled by a provider")
	ErrDay        = errors.New("credits: day of the refund")
	ErrReason     = errors.New("credits: reason required")
)

func init() {
	for err, message := range map[error]string{
		ErrNotFound:   "Pembayaran ini tidak memiliki sisa dana / This payment has no money left",
		ErrTooMuch:    "Lebih banyak daripada sisa dana atau sisa faktur / More than is left of the money or open on the invoice",
		ErrAmount:     "Isi jumlah lebih dari nol, dengan paling banyak dua desimal / Enter an amount above zero with at most two decimals",
		ErrInvoice:    "Pilih faktur terbuka dari pihak dan mata uang yang sama, yang tidak ada dalam batch pembayaran / Choose an open invoice of the same party and currency that is in no payment batch",
		ErrWithhold:   "Dari faktur ini pajak harus dipotong; bayarlah dengan uang / Tax has to be withheld from this invoice; pay it with money",
		ErrWithheld:   "Dengan pembayaran faktur ini pajak dicatat oleh versi terdahulu tanpa jurnal, sehingga dananya tidak dapat dilepas; balik pembayaran itu dahulu / An earlier release recorded tax with the payment of this invoice without a journal, so its money cannot be freed; reverse that payment first",
		ErrCurrency:   "Faktur valuta asing sudah dibayar; balik pembayarannya dahulu, lalu posting nota ini / The invoice in a foreign currency has been paid; reverse its payment first, then post this note",
		ErrForeign:    "Dana dalam valuta asing belum dapat dipakai atau dikembalikan di sini; balik pembayarannya dan catat lagi / Money in a foreign currency cannot be used or paid back here yet; reverse the payment and record it again",
		ErrByProvider: "Pembayaran ini diselesaikan oleh penyedia pembayaran; dananya harus kembali melalui penyedia itu / This payment was settled by a payment provider; the money has to go back through it",
		ErrDay:        "Tanggal pengembalian ada di antara pembayaran dan hari ini / The money went back between the payment and today",
		ErrReason:     "Tulis alasannya / Give a reason",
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

// Ledger posts money that is paid back.
type Ledger interface {
	PostRefundTx(ctx context.Context, tx pgx.Tx, side string, refundID int64, number string, amount float64, day time.Time, actorID int64) error
	ReverseRefundTx(ctx context.Context, tx pgx.Tx, side string, refundID int64, day time.Time, actorID int64) error
}

// Service uses free money.
type Service struct {
	pool   *pgxpool.Pool
	ledger Ledger
}

// NewService returns a service.
func NewService(pool *pgxpool.Pool, ledger Ledger) *Service {
	return &Service{pool: pool, ledger: ledger}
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
	Foreign  bool // not in the currency of the company
	Provider bool // settled by a payment provider
}

// Left reports whether any of the money is unused.
func (c Credit) Left() bool { return strings.Trim(c.Open, "0.-") != "" }

func scan(row pgx.CollectableRow) (c Credit, err error) {
	err = row.Scan(&c.ID, &c.Number, &c.Party, &c.PartyID, &c.Currency, &c.PaidAt, &c.Open, &c.Foreign, &c.Provider)
	return c, err
}

// List returns the payments of a company with free money, at most 500.
func (s *Service) List(ctx context.Context, side Side, companyID int64) ([]Credit, error) {
	rows, err := s.pool.Query(ctx, `SELECT k.id,k.number,k.party,k.party_id,k.currency,k.paid_at,k.open::numeric(18,2)::text,k.currency<>COALESCE(UPPER(co.base_currency),'IDR'),k.by_provider
		FROM payment_credits k JOIN companies co ON co.id=k.company_id WHERE k.side=$1 AND k.company_id=$2 AND k.open>0 ORDER BY k.party,k.paid_at,k.id LIMIT 500`, side, companyID)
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
	rows, err := db.Query(ctx, `SELECT k.id,k.number,k.party,k.party_id,k.currency,k.paid_at,k.open::numeric(18,2)::text,k.currency<>COALESCE(UPPER(co.base_currency),'IDR'),k.by_provider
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
	Number, Open string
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
}

// Detail returns a payment that has or had free money.
func (s *Service) Detail(ctx context.Context, side Side, companyID, id int64) (d Detail, err error) {
	if d.Credit, err = find(ctx, s.pool, side, companyID, id); err != nil {
		return d, err
	}
	rows, err := s.pool.Query(ctx, `SELECT i.id,i.number,i.balance::numeric(18,2)::text FROM invoice_balances i
		WHERE i.side=$1 AND i.party_id=$2 AND i.company_id=$3 AND i.currency=$4 AND i.status='POSTED' AND i.balance>0 AND NOT i.in_batch AND NOT i.tax_due ORDER BY i.due_at,i.id LIMIT 500`, side, d.PartyID, companyID, d.Currency)
	if err != nil {
		return d, err
	}
	if d.Invoices, err = pgx.CollectRows(rows, pgx.RowToStructByPos[Invoice]); err != nil {
		return d, err
	}
	if side == Receivable {
		rows, err = s.pool.Query(ctx, `SELECT 0::bigint AS id,i.number,a.amount::numeric(18,2)::text,COALESCE(a.applied_on,p.paid_at::date) AS day,'' AS note,FALSE FROM ar_payment_allocations a JOIN ar_payments p ON p.id=a.ar_payment_id JOIN ar_invoices i ON i.id=a.ar_invoice_id WHERE p.id=$1
			UNION ALL SELECT r.id,'',(-r.amount)::numeric(18,2)::text,r.paid_at::date,r.note,r.amount<0 AND r.provider_refund IS NULL AND NOT EXISTS (SELECT 1 FROM ar_payments b WHERE b.reverses_id=r.id) FROM ar_payments r WHERE r.refunds_id=$1 ORDER BY day,id`, id)
	} else {
		rows, err = s.pool.Query(ctx, `SELECT 0::bigint AS id,i.number,(a.amount-a.withheld)::numeric(18,2)::text,COALESCE(a.applied_on,p.paid_at) AS day,'' AS note,FALSE FROM ap_payment_allocations a JOIN ap_payments p ON p.id=a.ap_payment_id JOIN ap_invoices i ON i.id=a.ap_invoice_id WHERE p.id=$1
			UNION ALL SELECT r.id,'',(-r.amount)::numeric(18,2)::text,r.paid_at,r.note,r.amount<0 AND NOT EXISTS (SELECT 1 FROM ap_payments b WHERE b.reverses_id=r.id) FROM ap_payments r WHERE r.refunds_id=$1 ORDER BY day,id`, id)
	}
	if err != nil {
		return d, err
	}
	d.Uses, err = pgx.CollectRows(rows, pgx.RowToStructByPos[Use])
	return d, err
}

// lock lets nobody else use money of a payment until the transaction ends.
func lock(ctx context.Context, tx pgx.Tx, side Side, id int64) error {
	query := `UPDATE ar_payments SET updated_at=NOW() WHERE id=$1`
	if side == Payable {
		query = `UPDATE ap_payments SET updated_at=NOW() WHERE id=$1`
	}
	_, err := tx.Exec(ctx, query, id)
	return err
}

// lockInvoice locks the invoice that a refund of a payment names, before the payment as everywhere:
// storing the refund would lock it afterwards.
func lockInvoice(ctx context.Context, tx pgx.Tx, side Side, id int64) error {
	query := `SELECT 1 FROM ar_invoices WHERE id=(SELECT COALESCE(p.ar_invoice_id,(SELECT MIN(a.ar_invoice_id) FROM ar_payment_allocations a WHERE a.ar_payment_id=p.id)) FROM ar_payments p WHERE p.id=$1) FOR KEY SHARE`
	if side == Payable {
		query = `SELECT 1 FROM ap_invoices WHERE id=(SELECT COALESCE(p.ap_invoice_id,(SELECT MIN(a.ap_invoice_id) FROM ap_payment_allocations a WHERE a.ap_payment_id=p.id)) FROM ap_payments p WHERE p.id=$1) FOR KEY SHARE`
	}
	_, err := tx.Exec(ctx, query, id)
	return err
}

// free locks a payment and returns what is free of it.
func free(ctx context.Context, tx pgx.Tx, side Side, companyID, id int64) (Credit, fx.Decimal, error) {
	if err := lock(ctx, tx, side, id); err != nil {
		return Credit{}, fx.Decimal{}, err
	}
	credit, err := find(ctx, tx, side, companyID, id)
	if err != nil {
		return Credit{}, fx.Decimal{}, err
	}
	open, err := fx.ParseDecimal(credit.Open)
	return credit, open, err
}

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

// Settle uses free money for an open invoice of the same party. No journal is needed: both are in
// the same control account.
func (s *Service) Settle(ctx context.Context, side Side, companyID, actorID, id, invoiceID int64, text string) error {
	amount, err := money(text)
	if err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		// The invoice first, as a new payment does.
		query := `SELECT 1 FROM ar_invoices WHERE id=$1 FOR UPDATE`
		if side == Payable {
			query = `SELECT 1 FROM ap_invoices WHERE id=$1 FOR UPDATE`
		}
		if _, err := tx.Exec(ctx, query, invoiceID); err != nil {
			return err
		}
		credit, open, err := free(ctx, tx, side, companyID, id)
		if err != nil {
			return err
		}
		if credit.Foreign {
			return ErrForeign
		}
		var usable, taxed bool
		var number, left string
		err = tx.QueryRow(ctx, `SELECT i.status='POSTED' AND i.party_id=$4 AND i.currency=$5 AND NOT i.is_foreign AND NOT i.in_batch,i.tax_due,i.number,i.balance::text FROM invoice_balances i WHERE i.side=$1 AND i.company_id=$2 AND i.id=$3`, side, companyID, invoiceID, credit.PartyID, credit.Currency).Scan(&usable, &taxed, &number, &left)
		if errors.Is(err, pgx.ErrNoRows) || err == nil && !usable {
			return ErrInvoice
		}
		if err != nil {
			return err
		}
		if taxed {
			return ErrWithhold
		}
		due, err := fx.ParseDecimal(left)
		if err != nil {
			return err
		}
		if amount.Cmp(open) > 0 || amount.Cmp(due) > 0 {
			return ErrTooMuch
		}
		if err := move(ctx, tx, side, id, invoiceID, amount); err != nil {
			return err
		}
		if side == Payable { // receivables have a trigger for it
			if _, err := tx.Exec(ctx, `UPDATE ap_invoices i SET status='PAID',updated_at=NOW() WHERE i.id=$1 AND i.status='POSTED' AND (SELECT b.balance FROM invoice_balances b WHERE b.side='ap' AND b.id=i.id)<=0`, invoiceID); err != nil {
				return err
			}
		}
		return audit(ctx, tx, side, companyID, actorID, "settle", id, map[string]any{"payment": credit.Number, "invoice": number, "amount": amount.Round(2).String()})
	})
}

// move puts money of a payment on an invoice today, or with a negative amount takes it off. The day
// is that of the database, as for the note that takes its place, but not before the payment.
func move(ctx context.Context, tx pgx.Tx, side Side, id, invoiceID int64, amount fx.Decimal) error {
	query := `INSERT INTO ar_payment_allocations(ar_payment_id,ar_invoice_id,amount,original_currency_amount,base_amount,currency,base_currency,fx_rate,fx_rate_date,fx_rate_source,fx_rate_locked_at,applied_on)
		SELECT p.id,$2,$3::numeric,$3::numeric,$3::numeric,p.currency,p.base_currency,p.fx_rate,p.fx_rate_date,p.fx_rate_source,p.fx_rate_locked_at,GREATEST(CURRENT_DATE,p.paid_at::date) FROM ar_payments p WHERE p.id=$1`
	if side == Payable {
		query = `INSERT INTO ap_payment_allocations(ap_payment_id,ap_invoice_id,amount,original_currency_amount,base_amount,currency,base_currency,fx_rate,fx_rate_date,fx_rate_source,fx_rate_locked_at,applied_on)
		SELECT p.id,$2,$3::numeric,$3::numeric,$3::numeric,p.currency,p.base_currency,p.fx_rate,p.fx_rate_date,p.fx_rate_source,p.fx_rate_locked_at,GREATEST(CURRENT_DATE,p.paid_at::date) FROM ap_payments p WHERE p.id=$1`
	}
	_, err := tx.Exec(ctx, query, id, invoiceID, amount.String())
	return err
}

// Free takes money of customers off an invoice, that of the latest payment first, so that a note can
// settle that part of it. The invoice has to be locked.
func Free(ctx context.Context, tx pgx.Tx, invoiceID int64, amount fx.Decimal) error {
	return takeOff(ctx, tx, Receivable, invoiceID, amount, func(paymentID int64, part, _ fx.Decimal) error {
		if err := lock(ctx, tx, Receivable, paymentID); err != nil {
			return err
		}
		return move(ctx, tx, Receivable, paymentID, invoiceID, fx.MustDecimal("0").Sub(part))
	})
}

// takeOff calls off for as many payments as it needs, each with its part and all that it settles.
func takeOff(ctx context.Context, tx pgx.Tx, side Side, invoiceID int64, amount fx.Decimal, off func(paymentID int64, part, settled fx.Decimal) error) error {
	var foreign bool
	if err := tx.QueryRow(ctx, `SELECT is_foreign FROM invoice_balances WHERE side=$1 AND id=$2`, side, invoiceID).Scan(&foreign); err != nil {
		return err
	}
	if foreign {
		return ErrCurrency
	}
	query := `SELECT p.id,SUM(a.amount)::text FROM ar_payments p JOIN ar_payment_allocations a ON a.ar_payment_id=p.id
		WHERE a.ar_invoice_id=$1 AND p.reverses_id IS NULL AND NOT EXISTS (SELECT 1 FROM ar_payments r WHERE r.reverses_id=p.id)
		GROUP BY p.id HAVING SUM(a.amount)>0 ORDER BY p.paid_at DESC,p.id DESC`
	if side == Payable {
		query = `SELECT p.id,SUM(a.amount)::text FROM ap_payments p JOIN ap_payment_allocations a ON a.ap_payment_id=p.id
		WHERE a.ap_invoice_id=$1 AND p.amount>0 AND p.reverses_id IS NULL AND NOT EXISTS (SELECT 1 FROM ap_payments r WHERE r.reverses_id=p.id)
		GROUP BY p.id HAVING SUM(a.amount)>0 ORDER BY p.paid_at DESC,p.id DESC`
	}
	rows, err := tx.Query(ctx, query, invoiceID)
	if err != nil {
		return err
	}
	type paid struct {
		ID     int64
		Amount string
	}
	payments, err := pgx.CollectRows(rows, pgx.RowToStructByPos[paid])
	if err != nil {
		return err
	}
	for _, p := range payments {
		if amount.Cmp(fx.MustDecimal("0")) <= 0 {
			return nil
		}
		settled, err := fx.ParseDecimal(p.Amount)
		if err != nil {
			return err
		}
		part := settled
		if part.Cmp(amount) > 0 {
			part = amount
		}
		if err := off(p.ID, part, settled); err != nil {
			return err
		}
		amount = amount.Sub(part)
	}
	if amount.Cmp(fx.MustDecimal("0")) > 0 {
		return ErrTooMuch
	}
	return nil
}

// Refund records that free money was paid back on a day.
func (s *Service) Refund(ctx context.Context, side Side, companyID, actorID, id int64, text string, day time.Time, note string) error {
	amount, err := money(text)
	if err != nil {
		return err
	}
	if note = strings.TrimSpace(note); note == "" {
		return ErrReason
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := lockInvoice(ctx, tx, side, id); err != nil {
			return err
		}
		credit, open, err := free(ctx, tx, side, companyID, id)
		if err != nil {
			return err
		}
		if credit.Foreign {
			return ErrForeign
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
		query := `INSERT INTO ar_payments(number,amount,original_currency_amount,base_amount,paid_at,method,note,created_by,refunds_id,ar_invoice_id,currency,base_currency,fx_rate,fx_rate_date,fx_rate_source,fx_rate_locked_at)
			SELECT p.number||'-K'||(SELECT COUNT(*)+1 FROM ar_payments r WHERE r.refunds_id=p.id),-$2::numeric,-$2::numeric,-$2::numeric,$3::date,'TRANSFER',$4,$5,p.id,COALESCE(p.ar_invoice_id,(SELECT MIN(a.ar_invoice_id) FROM ar_payment_allocations a WHERE a.ar_payment_id=p.id)),p.currency,p.base_currency,p.fx_rate,p.fx_rate_date,p.fx_rate_source,p.fx_rate_locked_at
			FROM ar_payments p WHERE p.id=$1 RETURNING id,number`
		if side == Payable {
			query = `INSERT INTO ap_payments(number,amount,original_currency_amount,base_amount,paid_at,method,note,created_by,refunds_id,ap_invoice_id,supplier_id,currency,base_currency,fx_rate,fx_rate_date,fx_rate_source,fx_rate_locked_at)
			SELECT p.number||'-K'||(SELECT COUNT(*)+1 FROM ap_payments r WHERE r.refunds_id=p.id),-$2::numeric,-$2::numeric,-$2::numeric,$3::date,'TRANSFER',$4,$5,p.id,COALESCE(p.ap_invoice_id,(SELECT MIN(a.ap_invoice_id) FROM ap_payment_allocations a WHERE a.ap_payment_id=p.id)),p.supplier_id,p.currency,p.base_currency,p.fx_rate,p.fx_rate_date,p.fx_rate_source,p.fx_rate_locked_at
			FROM ap_payments p WHERE p.id=$1 RETURNING id,number`
		}
		var refund int64
		var number string
		if err := tx.QueryRow(ctx, query, id, amount.String(), day.Format(time.DateOnly), note, actorID).Scan(&refund, &number); err != nil {
			return err
		}
		if err := s.ledger.PostRefundTx(ctx, tx, string(side), refund, number, amount.Float64(), day, actorID); err != nil {
			return err
		}
		return audit(ctx, tx, side, companyID, actorID, "refund", id, map[string]any{"payment": credit.Number, "refund": number, "amount": amount.Round(2).String(), "day": day.Format(time.DateOnly), "note": note})
	})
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
	err := s.pool.QueryRow(ctx, `SELECT r.id,EXISTS (SELECT 1 FROM ar_payments b WHERE b.reverses_id=r.id) FROM ar_payments r WHERE r.refunds_id=$1 AND r.provider_refund=$2`, id, name).Scan(&refund, &done)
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
		if err := lockInvoice(ctx, tx, side, id); err != nil {
			return err
		}
		credit, _, err := free(ctx, tx, side, companyID, id)
		if err != nil {
			return err
		}
		today := shared.BusinessToday()
		query := `INSERT INTO ar_payments(number,amount,original_currency_amount,base_amount,paid_at,method,note,created_by,refunds_id,reverses_id,ar_invoice_id,currency,base_currency,fx_rate,fx_rate_date,fx_rate_source,fx_rate_locked_at)
			SELECT r.number||'-R',-r.amount,-r.original_currency_amount,-r.base_amount,$5::date,r.method,$3,$4,r.refunds_id,r.id,r.ar_invoice_id,r.currency,r.base_currency,r.fx_rate,r.fx_rate_date,r.fx_rate_source,r.fx_rate_locked_at
			FROM ar_payments r WHERE r.id=$1 AND r.refunds_id=$2 AND r.amount<0 AND (r.provider_refund IS NOT NULL)=$6 AND NOT EXISTS (SELECT 1 FROM ar_payments b WHERE b.reverses_id=r.id)`
		if side == Payable {
			query = `INSERT INTO ap_payments(number,amount,original_currency_amount,base_amount,paid_at,method,note,created_by,refunds_id,reverses_id,ap_invoice_id,supplier_id,currency,base_currency,fx_rate,fx_rate_date,fx_rate_source,fx_rate_locked_at)
			SELECT r.number||'-R',-r.amount,-r.original_currency_amount,-r.base_amount,$5::date,r.method,$3,$4,r.refunds_id,r.id,r.ap_invoice_id,r.supplier_id,r.currency,r.base_currency,r.fx_rate,r.fx_rate_date,r.fx_rate_source,r.fx_rate_locked_at
			FROM ap_payments r WHERE r.id=$1 AND r.refunds_id=$2 AND r.amount<0 AND NOT $6 AND NOT EXISTS (SELECT 1 FROM ap_payments b WHERE b.reverses_id=r.id)`
		}
		tag, err := tx.Exec(ctx, query, refundID, id, note, actorID, today.Format(time.DateOnly), provider)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		if err := s.ledger.ReverseRefundTx(ctx, tx, string(side), refundID, today, actorID); err != nil {
			return err
		}
		return audit(ctx, tx, side, companyID, actorID, "refund-reversed", id, map[string]any{"payment": credit.Number, "refund_id": refundID, "note": note})
	})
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
