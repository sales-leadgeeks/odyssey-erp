package reversals

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"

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
	var number, left, baseLeft, used, rate string
	var known, over bool
	var paid time.Time
	err := tx.QueryRow(ctx, `SELECT p.number,(p.amount+k.amount)::text,(COALESCE(p.base_amount,p.amount)+k.base)::text,
			COALESCE((SELECT SUM(a.amount) FROM ar_payment_allocations a WHERE a.ar_payment_id=p.id),0)::text,COALESCE(NULLIF(p.fx_rate,0),1)::text,k.known,
			p.reverses_id IS NOT NULL OR p.refunds_id IS NOT NULL OR EXISTS (SELECT 1 FROM ar_payments r WHERE r.reverses_id=p.id) OR p.amount+k.amount<=0,p.paid_at::date
		FROM ar_payments p JOIN ar_invoices i ON i.id=p.ar_invoice_id JOIN customers c ON c.id=i.customer_id
		CROSS JOIN LATERAL (SELECT COALESCE(SUM(r.amount),0) AS amount,COALESCE(SUM(COALESCE(r.base_amount,r.amount)),0) AS base,COALESCE(BOOL_OR(r.provider_refund=$3),FALSE) AS known FROM ar_payments r WHERE r.refunds_id=p.id) k
		WHERE p.id=$1 AND c.company_id=$2`, in.PaymentID, in.CompanyID, in.Name).Scan(&number, &left, &baseLeft, &used, &rate, &known, &over, &paid)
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
	amount, rest, base, payRate := decimal(in.Amount), decimal(left), decimal(baseLeft), decimal(rate)
	missing := amount.Sub(rest.Sub(decimal(used))) // what has to come from the invoices
	switch {
	case parse != nil:
		return parse
	case amount.Cmp(fx.Decimal{}) <= 0 || amount.Cmp(rest) > 0:
		return ErrMoreThanLeft
	case amount.Cmp(rest) < 0:
		if base, err = fx.CalculateBaseAmount(amount, payRate); err != nil {
			return err
		}
	}
	if in.Day.Format(time.DateOnly) < paid.Format(time.DateOnly) {
		in.Day = paid // the clocks differ
	}
	var refund int64
	var refundNumber string
	if err := tx.QueryRow(ctx, `INSERT INTO ar_payments(number,amount,original_currency_amount,base_amount,paid_at,method,note,created_by,refunds_id,provider_refund,ar_invoice_id,currency,base_currency,fx_rate,fx_rate_date,fx_rate_source,fx_rate_locked_at)
		SELECT p.number||'-K'||(SELECT COUNT(*)+1 FROM ar_payments r WHERE r.refunds_id=p.id),-$2::numeric,-$2::numeric,-$3::numeric,$4::date,p.method,$5,$6,p.id,$7,p.ar_invoice_id,p.currency,p.base_currency,p.fx_rate,p.fx_rate_date,p.fx_rate_source,p.fx_rate_locked_at
		FROM ar_payments p WHERE p.id=$1 RETURNING id,number`, in.PaymentID, amount.String(), base.Round(2).String(), in.Day.Format(time.DateOnly), in.Note, in.UserID, in.Name).Scan(&refund, &refundNumber); err != nil {
		return err
	}
	if err := s.takeOff(ctx, tx, in, refund, missing, payRate); err != nil {
		return err
	}
	if err := s.ledger.PostRefundTx(ctx, tx, string(Receivable), refund, refundNumber, base.Round(2), base.Round(2), in.Day, in.UserID); err != nil {
		return err
	}
	return shared.RecordAudit(ctx, tx, shared.AuditLog{CompanyID: in.CompanyID, ActorID: in.UserID, Action: "refund", Entity: "ar_payment", EntityID: strconv.FormatInt(in.PaymentID, 10),
		Meta: map[string]any{"payment": number, "refund": refundNumber, "provider_refund": in.Name, "amount": amount.Round(2).String(), "day": in.Day.Format(time.DateOnly), "note": in.Note}})
}

// takeOff takes money of a payment off its invoices, the latest first, with the exchange difference that it
// brought and the cents that rounding had left to it.
func (s *Service) takeOff(ctx context.Context, tx pgx.Tx, in Refund, refund int64, missing, payRate fx.Decimal) error {
	if missing.Cmp(fx.Decimal{}) <= 0 {
		return nil
	}
	rows, err := tx.Query(ctx, `SELECT i.id,SUM(a.amount)::text AS amount,SUM(COALESCE(a.base_amount,a.amount))::text AS base,SUM(a.rounding)::text AS rounding,SUM(ROUND(a.amount*COALESCE(NULLIF(i.fx_rate,0),1),2))::text AS carried,COALESCE(NULLIF(i.fx_rate,0),1)::text AS rate
		FROM ar_payment_allocations a JOIN ar_invoices i ON i.id=a.ar_invoice_id WHERE a.ar_payment_id=$1 GROUP BY i.id HAVING SUM(a.amount)>0 ORDER BY i.id DESC`, in.PaymentID)
	if err != nil {
		return err
	}
	type settled struct {
		InvoiceID                             int64
		Amount, Base, Rounding, Carried, Rate string // carried is what is left of its value on the invoice
	}
	invoices, err := pgx.CollectRows(rows, pgx.RowToStructByPos[settled])
	if err != nil {
		return err
	}
	for _, invoice := range invoices {
		if missing.IsZero() {
			break
		}
		part, err := fx.ParseDecimal(invoice.Amount)
		if err != nil {
			return err
		}
		base, err := fx.ParseDecimal(invoice.Base)
		if err != nil {
			return err
		}
		carried, err := fx.ParseDecimal(invoice.Carried)
		if err != nil {
			return err
		}
		rate, err := fx.ParseDecimal(invoice.Rate)
		if err != nil {
			return err
		}
		all := part.Cmp(missing) <= 0
		if !all {
			part = missing
			if base, err = fx.CalculateBaseAmount(part, payRate); err != nil {
				return err
			}
		}
		missing = missing.Sub(part)
		value, err := fx.CalculateBaseAmount(part, rate)
		if err != nil {
			return err
		}
		rounding, err := fx.ParseDecimal(invoice.Rounding)
		if err != nil {
			return err
		}
		if all { // the last part takes what rounding the others has left, and its allocation remembers it (fx.TakeLeftover)
			rounding = rounding.Add(carried.Sub(value))
		}
		// Not before the money was put there.
		if _, err := tx.Exec(ctx, `INSERT INTO ar_payment_allocations(ar_payment_id,ar_invoice_id,amount,original_currency_amount,base_amount,rounding,currency,base_currency,fx_rate,fx_rate_date,fx_rate_source,fx_rate_locked_at,applied_on)
			SELECT p.id,$2,-$3::numeric,-$3::numeric,-$4::numeric,-$5::numeric,p.currency,p.base_currency,p.fx_rate,p.fx_rate_date,p.fx_rate_source,p.fx_rate_locked_at,
				GREATEST($6::date,(SELECT MAX(COALESCE(a.applied_on,p.paid_at::date)) FROM ar_payment_allocations a WHERE a.ar_payment_id=p.id AND a.ar_invoice_id=$2))
			FROM ar_payments p WHERE p.id=$1`, in.PaymentID, invoice.InvoiceID, part.String(), base.Round(2).String(), rounding.String(), in.Day.Format(time.DateOnly)); err != nil {
			return err
		}
		if err := s.ledger.ReturnRealizedFXTx(ctx, tx, refund, invoice.InvoiceID, base.Sub(value).Sub(rounding).Round(2), in.Day, in.UserID); err != nil {
			return err
		}
	}
	if !missing.IsZero() {
		return ErrMoreThanLeft
	}
	return nil
}
