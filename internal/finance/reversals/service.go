// Package reversals takes back payments that bounced or were entered wrongly. A reversal is
// a payment of the same amount with the opposite sign, so whatever adds up payments stays
// right, on every day in between as well.
package reversals

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/accounting/journals"
	"github.com/odyssey-erp/odyssey-erp/internal/finance/credits"
	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// Errors of the service.
var (
	ErrNotFound   = errors.New("reversals: payment not found")
	ErrReversed   = errors.New("reversals: payment is reversed or a reversal")
	ErrReason     = errors.New("reversals: reason required")
	ErrTooEarly   = errors.New("reversals: day before the payment")
	ErrByProvider = errors.New("reversals: payment was settled by a provider")
	ErrRefunded   = errors.New("reversals: money of the payment was paid back")
)

func init() {
	for err, message := range map[error]string{
		ErrNotFound:   "Pembayaran ini tidak ditemukan / This payment was not found",
		ErrReversed:   "Pembayaran ini sudah dibalik, atau merupakan pembalikan, atau pajak yang dipotong bersama faktur, yang diubah pada fakturnya / This payment has been reversed, or is a reversal, or is tax withheld with an invoice, which is changed on the invoice",
		ErrReason:     "Tulis alasannya / Give a reason",
		ErrTooEarly:   "Tanggal pembalikan tidak boleh sebelum pembayarannya / The day of the reversal cannot be before the payment",
		ErrRefunded:   "Sebagian dana pembayaran ini sudah dikembalikan; batalkan pengembalian itu dahulu pada halaman sisa dana / Money of this payment was paid back; take that back first on the page of unused money",
		ErrByProvider: "Pembayaran ini diselesaikan oleh penyedia pembayaran; dananya harus kembali melalui penyedia itu / This payment was settled by a payment provider; the money has to come back through it",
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

// owner is the company of an invoice i of the side.
func (s Side) owner() string {
	if s == Receivable {
		return `(SELECT c.company_id FROM customers c WHERE c.id=i.customer_id)`
	}
	return `COALESCE(i.company_id,(SELECT v.company_id FROM suppliers v WHERE v.id=i.supplier_id))`
}

// sql fills in the tables of the side.
func (s Side) sql(query string) string {
	onAccount := "FALSE"
	if s == Receivable {
		onAccount = "p.on_account"
	}
	return strings.NewReplacer("{ar}", string(s), "{owner}", s.owner(), "{on_account}", onAccount).Replace(query)
}

// Ledger takes back the journal of a payment and of its exchange differences.
type Ledger interface {
	ReversePaymentTx(ctx context.Context, tx pgx.Tx, side string, paymentID int64, invoices []int64, day time.Time, actorID int64) error
	PostRefundTx(ctx context.Context, tx pgx.Tx, side string, refundID int64, number string, paid, carried fx.Decimal, day time.Time, actorID int64) error
	credits.MoveLedger
}

// Tax takes back what was withheld with a payment to a supplier.
type Tax interface {
	CancelAPPayment(ctx context.Context, tx pgx.Tx, paymentID, actorID int64, day time.Time, reason string) error
}

// Service reverses payments.
type Service struct {
	pool   *pgxpool.Pool
	ledger Ledger
	tax    Tax
}

// NewService returns a service. Payments are never reversed without the ledger.
func NewService(pool *pgxpool.Pool, ledger Ledger, tax Tax) *Service {
	return &Service{pool: pool, ledger: ledger, tax: tax}
}

// Allocation is what a payment settles of an invoice.
type Allocation struct {
	InvoiceID int64
	Number    string
	Amount    string
}

// Payment is one to look at before it is reversed.
type Payment struct {
	ID          int64
	Number      string
	Currency    string
	Amount      string
	PaidAt      time.Time
	Method      string
	Note        string
	Party       string
	Reversed    bool // or a reversal itself
	Provider    bool // made through a provider, whose money has to come back first
	Allocations []Allocation
}

// Payment returns a payment of a company.
func (s *Service) Payment(ctx context.Context, side Side, companyID, id int64) (Payment, error) {
	p := Payment{ID: id}
	party := `(SELECT c.name FROM customers c WHERE c.id=i.customer_id)`
	if side == Payable {
		party = `(SELECT v.name FROM suppliers v WHERE v.id=i.supplier_id)`
	}
	rows, err := s.pool.Query(ctx, side.sql(`SELECT p.number,COALESCE(p.currency,i.currency)::text,p.amount::text,p.paid_at::date,p.method,p.note,`+party+`,
			p.reverses_id IS NOT NULL OR p.refunds_id IS NOT NULL OR p.amount=0 OR EXISTS (SELECT 1 FROM {ar}_payments r WHERE r.reverses_id=p.id),EXISTS (SELECT 1 FROM payment_settlement_effect_links l WHERE l.entity_type='{ar}_payment' AND l.entity_id=p.id::text),i.id,i.number,COALESCE(a.amount::text,'')
		FROM {ar}_payments p LEFT JOIN {ar}_payment_allocations a ON a.{ar}_payment_id=p.id JOIN {ar}_invoices i ON i.id=COALESCE(a.{ar}_invoice_id,p.{ar}_invoice_id)
		WHERE p.id=$1 AND {owner}=$2 AND (a.id IS NOT NULL OR {on_account}) ORDER BY i.id`), id, companyID)
	if err != nil {
		return p, err
	}
	p.Allocations, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (a Allocation, err error) {
		err = row.Scan(&p.Number, &p.Currency, &p.Amount, &p.PaidAt, &p.Method, &p.Note, &p.Party, &p.Reversed, &p.Provider, &a.InvoiceID, &a.Number, &a.Amount)
		return a, err
	})
	if err == nil && len(p.Allocations) == 0 {
		err = ErrNotFound
	}
	p.Allocations = slices.DeleteFunc(p.Allocations, func(a Allocation) bool { return a.Amount == "" }) // on account
	return p, err
}

// Input says which payment to take back, and why.
type Input struct {
	CompanyID, UserID, PaymentID int64
	Day                          time.Time
	Reason                       string
	Refunded                     bool // the provider has given the money back
	Returned                     bool // so say people about a payment to a supplier that a provider made
}

// Reverse takes a payment back on a day: its invoices are open again, and the ledger, the
// exchange differences and the tax withheld are corrected on that day. It returns the
// payment that does so.
func (s *Service) Reverse(ctx context.Context, side Side, in Input) (reversal int64, err error) {
	if in.Reason = strings.TrimSpace(in.Reason); in.Reason == "" {
		return 0, ErrReason
	}
	if _, err := s.Payment(ctx, side, in.CompanyID, in.PaymentID); err != nil {
		return 0, err
	}
	for range 5 {
		if reversal, err = s.reverse(ctx, side, in); !errors.Is(err, errMoved) {
			break
		}
	}
	if err != nil {
		return 0, fmt.Errorf("reverse payment %d: %w", in.PaymentID, err)
	}
	return reversal, nil
}

// errMoved says that money of the payment went to another invoice while the reversal waited for it.
var errMoved = errors.New("reversals: money of the payment was moved")

// lock locks the invoices of a payment, and then the payment. It returns the invoices.
func lock(ctx context.Context, tx pgx.Tx, side Side, paymentID int64) ([]int64, error) {
	// Invoices first, as a new payment does, and with them the one that it names.
	rows, err := tx.Query(ctx, side.sql(`SELECT i.id FROM {ar}_invoices i WHERE i.id IN (SELECT a.{ar}_invoice_id FROM {ar}_payment_allocations a WHERE a.{ar}_payment_id=$1 UNION SELECT p.{ar}_invoice_id FROM {ar}_payments p WHERE p.id=$1) ORDER BY i.id FOR UPDATE`), paymentID)
	if err != nil {
		return nil, err
	}
	invoices, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return nil, err
	}
	// Changed and not only locked: whoever records tax for it at the same time has to
	// look again, and finds the reversal.
	if _, err := tx.Exec(ctx, side.sql(`UPDATE {ar}_payments SET updated_at=NOW() WHERE id=$1`), paymentID); err != nil {
		return nil, err
	}
	var moved bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM ar_payment_allocations WHERE $3='ar' AND ar_payment_id=$1 AND ar_invoice_id<>ALL($2))
		OR EXISTS (SELECT 1 FROM ap_payment_allocations WHERE $3='ap' AND ap_payment_id=$1 AND ap_invoice_id<>ALL($2))`, paymentID, invoices, string(side)).Scan(&moved); err != nil {
		return nil, err
	}
	if moved {
		return nil, errMoved
	}
	return invoices, nil
}

func (s *Service) reverse(ctx context.Context, side Side, in Input) (reversal int64, err error) {
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		invoices, err := lock(ctx, tx, side, in.PaymentID)
		if err != nil {
			return err
		}
		var number string
		var reversed, early, provider bool
		var paid time.Time
		if err := tx.QueryRow(ctx, side.sql(`SELECT p.number,p.reverses_id IS NOT NULL OR p.refunds_id IS NOT NULL OR p.amount=0 OR EXISTS (SELECT 1 FROM {ar}_payments r WHERE r.reverses_id=p.id),p.paid_at::date>$2::date,p.paid_at::date,
			EXISTS (SELECT 1 FROM payment_settlement_effect_links l WHERE l.entity_type='{ar}_payment' AND l.entity_id=p.id::text) OR ('{ar}'='ar' AND p.number LIKE 'PAY-ONL-%' AND NOT EXISTS (
				SELECT 1 FROM payment_intents o WHERE o.company_id=$3 AND starts_with(p.number,'PAY-ONL-'||o.provider_reference) AND o.status IN ('REFUNDED','CANCELLED')))
			FROM {ar}_payments p WHERE p.id=$1`), in.PaymentID, in.Day.Format(time.DateOnly), in.CompanyID).Scan(&number, &reversed, &early, &paid, &provider); err != nil {
			return err
		}
		switch {
		case reversed:
			return ErrReversed
		case provider && !in.Refunded && (side != Payable || !in.Returned):
			return ErrByProvider
		case early && in.Refunded:
			in.Day = paid // the provider did not say when the payment was made
		case early:
			return ErrTooEarly
		}
		refunded, err := credits.Refunded(ctx, tx, credits.Side(side), in.PaymentID)
		if err != nil {
			return err
		}
		if refunded {
			return ErrRefunded
		}
		columns := `{ar}_invoice_id,currency,base_currency,fx_rate,fx_rate_date,fx_rate_source,fx_rate_locked_at`
		header, party := columns+`,method`, ""
		if party = `,on_account`; side == Payable {
			party = `,supplier_id`
		}
		if err := tx.QueryRow(ctx, side.sql(`INSERT INTO {ar}_payments(number,amount,original_currency_amount,base_amount,paid_at,note,created_by,reverses_id,`+header+party+`)
			SELECT number||'-R',-amount,-original_currency_amount,-base_amount,$2::date,$3,$4,id,`+header+party+` FROM {ar}_payments WHERE id=$1 RETURNING id`), in.PaymentID, in.Day.Format(time.DateOnly), in.Reason, in.UserID).Scan(&reversal); err != nil {
			return err
		}
		// Money that was moved after the day of the reversal was still where it was until then.
		into, from := `{ar}_payment_id,amount,original_currency_amount,base_amount,rounding,applied_on`, `$2,-amount,-original_currency_amount,-base_amount,-rounding,CASE WHEN applied_on>$3::date THEN applied_on END`
		if side == Payable {
			into, from = into+`,withheld`, from+`,-withheld`
		}
		if _, err := tx.Exec(ctx, side.sql(`INSERT INTO {ar}_payment_allocations(`+into+`,`+columns+`)
			SELECT `+from+`,`+columns+` FROM {ar}_payment_allocations WHERE {ar}_payment_id=$1 ORDER BY id`), in.PaymentID, reversal, in.Day.Format(time.DateOnly)); err != nil {
			return err
		}
		if err := s.ledger.ReversePaymentTx(ctx, tx, string(side), in.PaymentID, invoices, in.Day, in.UserID); err != nil {
			return err
		}
		if side == Payable { // receivables have a trigger for it
			if _, err := tx.Exec(ctx, `UPDATE ap_invoices i SET status='POSTED',updated_at=NOW() WHERE i.id=ANY($1) AND i.status='PAID'
				AND i.total>COALESCE((SELECT SUM(a.amount) FROM ap_payment_allocations a WHERE a.ap_invoice_id=i.id),0)+COALESCE((SELECT SUM(n.amount) FROM ap_debit_note_allocations n WHERE n.ap_invoice_id=i.id),0)`, invoices); err != nil {
				return err
			}
			if err := s.tax.CancelAPPayment(ctx, tx, in.PaymentID, in.UserID, in.Day, in.Reason); err != nil {
				return err
			}
			if provider {
				// What the statement of the bank will show, as for the money that left.
				var original int64
				if err := tx.QueryRow(ctx, `SELECT entity_id::bigint FROM payment_settlement_effect_links WHERE company_id=$1 AND link_type='settlement.gl_journal' AND effect_key IN (SELECT effect_key FROM payment_settlement_effect_links WHERE company_id=$1 AND entity_type='ap_payment' AND entity_id=$2::bigint::text)`, in.CompanyID, in.PaymentID).Scan(&original); err != nil {
					return err
				}
				if _, err := tx.Exec(ctx, `INSERT INTO bank_transactions(bank_account_id,date,amount,description,reference,status,gl_journal_id,external_reference,fingerprint,created_at,updated_at)
					SELECT t.bank_account_id,$2::date,p.amount,'Returned payment '||p.number,'returned:'||l.result_id,'PENDING',(SELECT r.je_id FROM source_links r WHERE r.module='FINANCE.MIDTRANS_IRIS:REVERSAL' AND r.ref_id=$4),'returned:'||l.result_id,'returned:'||l.result_id,NOW(),NOW()
					FROM ap_payments p JOIN payment_settlement_effect_links l ON l.company_id=$3 AND l.entity_type='ap_payment' AND l.entity_id=p.id::text
						JOIN payment_settlement_effect_links b ON b.company_id=l.company_id AND b.effect_key=l.effect_key AND b.entity_type='bank_transaction' JOIN bank_transactions t ON t.id::text=b.entity_id WHERE p.id=$1`,
					in.PaymentID, in.Day.Format(time.DateOnly), in.CompanyID, journals.ReversalSourceID(original)); err != nil {
					return err
				}
			}
		}
		return shared.RecordAudit(ctx, tx, shared.AuditLog{CompanyID: in.CompanyID, ActorID: in.UserID, Action: "reverse", Entity: string(side) + "_payment", EntityID: strconv.FormatInt(in.PaymentID, 10),
			Meta: map[string]any{"number": number, "reversal_id": reversal, "day": in.Day.Format(time.DateOnly), "reason": in.Reason}})
	})
	return reversal, err
}
