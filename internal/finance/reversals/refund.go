package reversals

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/accounting/periods"
	"github.com/odyssey-erp/odyssey-erp/internal/finance/credits"
	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// ErrMoreThanLeft is returned for a refund of more than is left of a payment.
var ErrMoreThanLeft = errors.New("reversals: more was refunded than is left of the payment")

// Refund is money of a customer's payment that the provider has given back.
type Refund struct {
	CompanyID, UserID, PaymentID int64
	Name                         string // what the provider calls it; it is booked once
	Amount                       string // in the currency of the payment, or empty for all that is left
	Day                          time.Time
	Note                         string
}

// Refund books money that a provider has given back to a customer: first what settles no invoice, and then
// what settles the latest ones, which are owed again. A credit note may settle them afterwards. The rates are
// those of the payment and of the invoices, as for a reversal: it is the same money that goes back.
func (s *Service) Refund(ctx context.Context, in Refund) (err error) {
	for range 5 {
		if err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error { return s.refund(ctx, tx, in) }); !errors.Is(err, errMoved) {
			break
		}
	}
	if err != nil {
		return fmt.Errorf("refund payment %d: %w", in.PaymentID, err)
	}
	return nil
}

func (s *Service) refund(ctx context.Context, tx pgx.Tx, in Refund) error {
	if _, err := lock(ctx, tx, Receivable, in.PaymentID); err != nil {
		return err
	}
	var number, left, used, rate string
	var known, over bool
	var paid time.Time
	err := tx.QueryRow(ctx, `SELECT p.number,(p.amount+k.amount)::text,
			COALESCE((SELECT SUM(a.amount) FROM ar_payment_allocations a WHERE a.ar_payment_id=p.id),0)::text,COALESCE(NULLIF(p.fx_rate,0),1)::text,k.known,
			p.reverses_id IS NOT NULL OR p.refunds_id IS NOT NULL OR EXISTS (SELECT 1 FROM ar_payments r WHERE r.reverses_id=p.id) OR p.amount+k.amount<=0,p.paid_at::date
		FROM ar_payments p JOIN ar_invoices i ON i.id=p.ar_invoice_id JOIN customers c ON c.id=i.customer_id
		CROSS JOIN LATERAL (SELECT COALESCE(SUM(r.amount),0) AS amount,COALESCE(BOOL_OR(r.provider_refund=$3),FALSE) AS known FROM ar_payments r WHERE r.refunds_id=p.id) k
		WHERE p.id=$1 AND c.company_id=$2`, in.PaymentID, in.CompanyID, in.Name).Scan(&number, &left, &used, &rate, &known, &over, &paid)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil || known {
		return err
	}
	if over { // somebody has to look at it
		return ErrMoreThanLeft
	}
	if in.Amount == "" {
		in.Amount = left
	}
	var parse error
	decimal := func(text string) fx.Decimal {
		value, err := fx.ParseDecimal(text)
		parse = errors.Join(parse, err)
		return value
	}
	amount, rest, payRate := decimal(in.Amount), decimal(left), decimal(rate)
	free := rest.Sub(decimal(used))
	if parse != nil {
		return parse
	}
	if amount.Cmp(fx.Decimal{}) <= 0 || amount.Cmp(rest) > 0 {
		return ErrMoreThanLeft
	}
	if in.Day.Format(time.DateOnly) < paid.Format(time.DateOnly) {
		in.Day = paid // the clocks differ
	}
	if missing := amount.Sub(free); missing.Cmp(fx.Decimal{}) > 0 {
		var last time.Time // it may have been moved on a later day than that of the refund
		if err := tx.QueryRow(ctx, `SELECT GREATEST($2::date,MAX(applied_on)) FROM ar_payment_allocations WHERE ar_payment_id=$1`, in.PaymentID, in.Day.Format(time.DateOnly)).Scan(&last); err != nil {
			return err
		}
		if err := periods.Hold(ctx, tx, in.CompanyID, in.Day, last); err != nil {
			return err
		}
		if err := (credits.Mover{Side: credits.Receivable, Ledger: s.ledger, Day: in.Day}).TakeOff(ctx, tx, in.PaymentID, missing, in.UserID); err != nil {
			return err
		}
		free = amount
	}
	base := free.Mul(payRate).Round(2).Sub(free.Sub(amount).Mul(payRate).Round(2)) // what the ledger has for it
	var refund int64
	var refundNumber string
	if err := tx.QueryRow(ctx, `INSERT INTO ar_payments(number,amount,original_currency_amount,base_amount,paid_at,method,note,created_by,refunds_id,provider_refund,ar_invoice_id,currency,base_currency,fx_rate,fx_rate_date,fx_rate_source,fx_rate_locked_at)
		SELECT p.number||'-K'||(SELECT COUNT(*)+1 FROM ar_payments r WHERE r.refunds_id=p.id),-$2::numeric,-$2::numeric,-$3::numeric,$4::date,p.method,$5,$6,p.id,$7,p.ar_invoice_id,p.currency,p.base_currency,p.fx_rate,p.fx_rate_date,p.fx_rate_source,p.fx_rate_locked_at
		FROM ar_payments p WHERE p.id=$1 RETURNING id,number`, in.PaymentID, amount.String(), base.String(), in.Day.Format(time.DateOnly), in.Note, in.UserID, in.Name).Scan(&refund, &refundNumber); err != nil {
		return err
	}
	if err := s.ledger.PostRefundTx(ctx, tx, string(Receivable), refund, refundNumber, base, base, in.Day, in.UserID); err != nil {
		return err
	}
	return shared.RecordAudit(ctx, tx, shared.AuditLog{CompanyID: in.CompanyID, ActorID: in.UserID, Action: "refund", Entity: "ar_payment", EntityID: strconv.FormatInt(in.PaymentID, 10),
		Meta: map[string]any{"payment": number, "refund": refundNumber, "provider_refund": in.Name, "amount": amount.Round(2).String(), "day": in.Day.Format(time.DateOnly), "note": in.Note}})
}
