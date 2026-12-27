// Package notes makes credit and debit notes on invoices that came with the opening balances. Others come of goods that
// go back, line by line; such an invoice has no lines, only an amount that was open.
package notes

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// Side is receivables or payables.
type Side struct {
	series         shared.DocumentSeries
	entity         string
	first          string // the type of account that is offered first
	lock, standing string
	insert         string
}

// The sides.
var (
	Receivable = Side{series: shared.CreditNoteNumbers, entity: "ar_credit_note", first: "EXPENSE",
		lock:     `SELECT 1 FROM ar_invoices WHERE id=$1 AND company_id=$2 FOR UPDATE`,
		standing: `SELECT i.status,COALESCE(i.opening_id,0),(i.total-COALESCE((SELECT SUM(n.total) FROM ar_credit_notes n WHERE n.ar_invoice_id=i.id AND n.status<>'VOID'),0))::numeric(18,2)::text FROM ar_invoices i WHERE i.id=$1 AND i.company_id=$2`,
		insert:   `INSERT INTO ar_credit_notes(number,customer_id,ar_invoice_id,currency,reason,subtotal,tax_amount,total,status,created_by,account_id,company_id) SELECT $3,i.customer_id,i.id,i.currency,$4,$5::numeric,0,$5::numeric,'DRAFT',$6,$7,i.company_id FROM ar_invoices i WHERE i.id=$1 AND i.company_id=$2 RETURNING id`}
	Payable = Side{series: shared.DebitNoteNumbers, entity: "ap_debit_note", first: "REVENUE",
		lock:     `SELECT 1 FROM ap_invoices WHERE id=$1 AND company_id=$2 FOR UPDATE`,
		standing: `SELECT i.status,COALESCE(i.opening_id,0),(i.total-COALESCE((SELECT SUM(n.total) FROM ap_debit_notes n WHERE n.ap_invoice_id=i.id AND n.status<>'VOID'),0))::numeric(18,2)::text FROM ap_invoices i WHERE i.id=$1 AND i.company_id=$2`,
		insert:   `INSERT INTO ap_debit_notes(number,supplier_id,ap_invoice_id,currency,reason,subtotal,tax_amount,total,status,created_by,account_id,company_id) SELECT $3,i.supplier_id,i.id,i.currency,$4,$5::numeric,0,$5::numeric,'DRAFT',$6,$7,i.company_id FROM ap_invoices i WHERE i.id=$1 AND i.company_id=$2 RETURNING id`}
)

// Account is one that a note can go to.
type Account struct {
	ID         int64
	Code, Name string
}

// usable are the accounts of company $1 that a note can go to: not those that have to agree with invoices, stock, banks or
// tax documents, which the note does not touch.
const usable = `a.is_active AND (a.company_id=$1::bigint OR a.company_id IS NULL) AND NOT EXISTS (SELECT 1 FROM bank_accounts b WHERE b.gl_account_id=a.id)
	AND NOT EXISTS (SELECT 1 FROM account_mappings m WHERE m.account_id=a.id AND (m.company_id=$1::bigint OR m.company_id IS NULL)
		AND m.key IN ('ar.invoice.ar','ar.payment.ar','ar.invoice.tax','ap.invoice.ap','ap.payment.ap','ap.debit_note.ap','ap.invoice.tax_input','inventory.adjustment.inventory','grn.inventory','grn.grir','opening.clearing'))`

// Accounts lists them, the likely ones first: expenses for a receivable, income for a payable.
func (s Side) Accounts(ctx context.Context, pool *pgxpool.Pool, company int64) ([]Account, error) {
	rows, err := pool.Query(ctx, `SELECT a.id,a.code,a.name FROM accounts a WHERE `+usable+` ORDER BY (a.type::text=$2) DESC,a.code,a.id`, company, s.first)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Account])
}

// Input is what somebody has typed.
type Input struct {
	CompanyID, InvoiceID, AccountID, ActorID int64
	Amount, Reason                           string
}

func refuse(indonesian, english string) error {
	return shared.NewValidationError("", indonesian+" / "+english)
}

// Draft makes a note that somebody else can post. It is at most what the invoice was, less the notes that there are; what
// has been paid already becomes unused money when it is posted, as with other notes.
func (s Side) Draft(ctx context.Context, pool *pgxpool.Pool, in Input) (id int64, err error) {
	in.Reason = strings.TrimSpace(in.Reason)
	if in.Reason == "" || len(in.Reason) > 500 {
		return 0, refuse("Tulis alasannya, paling panjang 500 karakter", "Give a reason of at most 500 characters")
	}
	text, err := shared.ParseMoneyText(in.Amount)
	if err != nil {
		return 0, refuse("Tulis jumlahnya sebagai angka biasa, misalnya 1250.50", "Write the amount as a plain number, such as 1250.50")
	}
	amount, err := fx.ParseDecimal(text)
	if err != nil || amount.Cmp(fx.Decimal{}) <= 0 || amount.Round(2).Cmp(amount) != 0 {
		return 0, refuse("Jumlah harus lebih dari nol, dengan paling banyak dua desimal", "The amount has to be more than zero, with at most two decimals")
	}
	err = pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if err := shared.FirstTime(ctx, tx); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, s.lock, in.InvoiceID, in.CompanyID); err != nil {
			return err
		}
		// In a second statement, which sees what was committed while the first one waited.
		var status, open string
		var opening int64
		if err := tx.QueryRow(ctx, s.standing, in.InvoiceID, in.CompanyID).Scan(&status, &opening, &open); errors.Is(err, pgx.ErrNoRows) {
			return shared.ErrNotFound
		} else if err != nil {
			return err
		}
		if opening == 0 || status != "POSTED" && status != "PAID" {
			return refuse("Nota dengan jumlah hanya untuk faktur dari saldo awal", "A note by amount is only for invoices from the opening balances")
		}
		left, err := fx.ParseDecimal(open)
		if err != nil {
			return err
		}
		if amount.Cmp(left) > 0 {
			return refuse("Jumlah melebihi faktur dikurangi nota yang sudah ada: "+open, "The amount is more than the invoice less the notes that there are: "+open)
		}
		var may bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM accounts a WHERE a.id=$2 AND `+usable+`)`, in.CompanyID, in.AccountID).Scan(&may); err != nil {
			return err
		}
		if !may {
			return refuse("Pilih akun yang dapat menerima nota ini", "Choose an account that can take this note")
		}
		number, err := shared.NextDocumentNumber(ctx, tx, s.series, in.CompanyID, time.Now())
		if err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, s.insert, in.InvoiceID, in.CompanyID, number, in.Reason, amount.String(), in.ActorID, in.AccountID).Scan(&id); err != nil {
			return err
		}
		return shared.RecordAudit(ctx, tx, shared.AuditLog{ActorID: in.ActorID, CompanyID: in.CompanyID, Action: "create", Entity: s.entity, EntityID: strconv.FormatInt(id, 10), Meta: map[string]any{"invoice_id": in.InvoiceID, "account_id": in.AccountID, "amount": amount.String(), "reason": in.Reason}})
	})
	return id, err
}
