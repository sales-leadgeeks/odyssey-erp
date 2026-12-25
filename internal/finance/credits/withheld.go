package credits

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/fx"
)

// Tax takes back what was withheld with a payment from an invoice, for num/den of it.
type Tax interface {
	GiveBack(ctx context.Context, tx pgx.Tx, paymentID, invoiceID, correctionID int64, num, den fx.Decimal, day time.Time) (accountID int64, rupiah fx.Decimal, err error)
}

// TaxLedger posts what is taken back: owed is what the supplier is owed again at the rate of the invoice, and rupiah
// what the tax office is owed less.
type TaxLedger interface {
	PostTaxBackTx(ctx context.Context, tx pgx.Tx, paymentID, correctionID, accountID int64, owed, rupiah fx.Decimal, day time.Time, actorID int64) error
}

// Payables takes money of payments to suppliers off their invoices, and with it the tax that was withheld.
type Payables struct {
	Tax    Tax
	Ledger TaxLedger
}

// Free is what Freer is for receivables.
func (p Payables) Free(ctx context.Context, tx pgx.Tx, invoiceID int64, amount fx.Decimal, actorID int64) error {
	return takeOff(ctx, tx, Payable, invoiceID, amount, func(paymentID int64, part, settled fx.Decimal) error {
		return p.off(ctx, tx, paymentID, invoiceID, part, settled, actorID)
	})
}

// Untax gives back what was withheld together with an invoice: the share of a note that takes note off it, or without
// one all. The invoice has to be locked.
func (p Payables) Untax(ctx context.Context, tx pgx.Tx, invoiceID int64, note *fx.Decimal, actorID int64) error {
	var paymentID int64
	var rest string
	err := tx.QueryRow(ctx, `SELECT p.id,(i.total-COALESCE((SELECT SUM(n.amount) FROM ap_debit_note_allocations n WHERE n.ap_invoice_id=i.id),0))::text
		FROM ap_payments p JOIN ap_payment_allocations a ON a.ap_payment_id=p.id JOIN ap_invoices i ON i.id=a.ap_invoice_id WHERE i.id=$1 AND p.amount=0 GROUP BY p.id,i.id,i.total HAVING SUM(a.amount)>0`, invoiceID).Scan(&paymentID, &rest)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	of, err := fx.ParseDecimal(rest)
	if err != nil {
		return err
	}
	part := of
	if note != nil && note.Cmp(of) < 0 {
		part = *note
	}
	return p.off(ctx, tx, paymentID, invoiceID, part, of, actorID)
}

// off takes num/den of what a payment settles off an invoice, on the day of today or, if that is later, of the payment.
func (p Payables) off(ctx context.Context, tx pgx.Tx, paymentID, invoiceID int64, num, den fx.Decimal, actorID int64) error {
	if err := lock(ctx, tx, Payable, paymentID); err != nil {
		return err
	}
	var id int64
	var day time.Time
	var held, owed string
	var recorded bool
	// Money goes by cents, and tax in rupiah by whole ones.
	err := tx.QueryRow(ctx, `WITH now AS (SELECT SUM(a.amount) AS amount,SUM(a.withheld) AS withheld FROM ap_payment_allocations a WHERE a.ap_payment_id=$1 AND a.ap_invoice_id=$2),
		part AS (SELECT ROUND(withheld*$3::numeric/$4::numeric,CASE WHEN i.currency='IDR' THEN 0 ELSE 2 END) AS withheld,CASE WHEN p.amount<>0 THEN ROUND(now.amount*$3::numeric/$4::numeric,2) END AS amount,COALESCE(NULLIF(i.fx_rate,0),1) AS rate
			FROM now,ap_payments p,ap_invoices i WHERE p.id=$1 AND i.id=$2),
		done AS (INSERT INTO ap_payment_allocations(ap_payment_id,ap_invoice_id,amount,withheld,original_currency_amount,base_amount,currency,base_currency,fx_rate,fx_rate_date,fx_rate_source,fx_rate_locked_at,applied_on)
			SELECT p.id,$2,-COALESCE(part.amount,part.withheld),-part.withheld,-COALESCE(part.amount,part.withheld),-ROUND(COALESCE(part.amount,part.withheld)*part.rate,2),p.currency,p.base_currency,p.fx_rate,p.fx_rate_date,p.fx_rate_source,p.fx_rate_locked_at,GREATEST(CURRENT_DATE,p.paid_at)
			FROM ap_payments p,part WHERE p.id=$1 AND COALESCE(part.amount,part.withheld)>0 RETURNING id,applied_on)
		SELECT done.id,done.applied_on::date,part.withheld::text,ROUND(part.withheld*part.rate,2)::text,EXISTS (SELECT 1 FROM tax_withholding_records w WHERE w.ap_payment_id=$1 AND w.ap_invoice_id=$2) FROM done,part`,
		paymentID, invoiceID, num.String(), den.String()).Scan(&id, &day, &held, &owed, &recorded)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil // less than a rupiah
	}
	if err != nil {
		return err
	}
	withheld, err := fx.ParseDecimal(held)
	if err != nil {
		return err
	}
	if withheld.IsZero() {
		if recorded {
			return ErrWithheld // by an earlier release, without a journal
		}
		return nil
	}
	account, rupiah, err := p.Tax.GiveBack(ctx, tx, paymentID, invoiceID, id, num, den, day)
	if err != nil {
		return err
	}
	base, err := fx.ParseDecimal(owed)
	if err != nil {
		return err
	}
	return p.Ledger.PostTaxBackTx(ctx, tx, paymentID, id, account, base, rupiah, day, actorID)
}
