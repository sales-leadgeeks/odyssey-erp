package credits

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/tax"
)

// Tax takes back what was withheld with a payment from an invoice, for num/den of it.
type Tax interface {
	GiveBack(ctx context.Context, tx pgx.Tx, paymentID, invoiceID, correctionID int64, num, den fx.Decimal, day time.Time) (accountID int64, rupiah fx.Decimal, err error)
}

// Withholder keeps back what is due for tax when an advance to a supplier is used for an invoice.
type Withholder interface {
	Tax
	Deduct(ctx context.Context, tx pgx.Tx, payment tax.SupplierPayment) (tax.Deduction, error)
	RecordUse(ctx context.Context, tx pgx.Tx, d tax.Deduction, paymentID, allocationID, actorID int64, day time.Time) error
	// HoldMonth refuses a day in a month whose tax is locked, and keeps others from locking it.
	HoldMonth(ctx context.Context, tx pgx.Tx, companyID int64, day time.Time) error
}

// Move is money of a payment that goes from an invoice to what is unused, or back. An invoice is carried at its own
// rate and money at that of its payment, so the control account has to change by the difference, in the currency of the
// company; and by the tax that is withheld no more, which the tax office is not owed any longer. An advance is not in the
// control account but on one of its own, which changes the other way round.
type Move struct {
	PaymentID, AllocationID int64
	Control                 fx.Decimal // to debit receivables or payables with; below zero to credit
	Advance                 fx.Decimal // to debit AdvanceAccountID with
	AdvanceAccountID        int64      // of an advance
	VAT                     fx.Decimal // to debit VATAccountID with: the part of an advance that is VAT, which goes back when it is used
	VATAccountID            int64
	Tax                     fx.Decimal // to debit TaxAccountID with
	TaxAccountID            int64
	Day                     time.Time
	ActorID                 int64
}

// MoveLedger posts moves. What a move lacks to balance is an exchange difference.
type MoveLedger interface {
	PostMoveTx(ctx context.Context, tx pgx.Tx, side string, move Move) error
}

// Mover moves money of payments between invoices and what is unused. Tax is only needed for payables.
type Mover struct {
	Side   Side
	Tax    Tax
	Ledger MoveLedger
	Day    time.Time // from which it counts; today without one

	Withhold Withholder // for advances to suppliers
}

// sql fills in the tables of the side. {ar} is the only placeholder, so that the statements are tested for both.
func (m Mover) sql(query string) string { return strings.ReplaceAll(query, "{ar}", string(m.Side)) }

var zero = fx.Decimal{}

// numbers reads what the database wrote as text.
func numbers(texts ...string) ([]fx.Decimal, error) {
	values := make([]fx.Decimal, len(texts))
	for i, text := range texts {
		value, err := fx.ParseDecimal(text)
		if err != nil {
			return nil, err
		}
		values[i] = value
	}
	return values, nil
}

// Free takes amount off an invoice of a customer, that of the latest payment first, so that a note can settle that part
// of it. The invoice has to be locked.
func (m Mover) Free(ctx context.Context, tx pgx.Tx, invoiceID int64, amount fx.Decimal, actorID int64) error {
	return m.FreeTaxed(ctx, tx, invoiceID, amount, zero, fx.MustDecimal("1"), actorID)
}

// FreeTaxed is Free for an invoice of a supplier. net/gross is how much of the note is without VAT: what was withheld
// for that much of it goes back.
func (m Mover) FreeTaxed(ctx context.Context, tx pgx.Tx, invoiceID int64, amount, net, gross fx.Decimal, actorID int64) error {
	if err := m.lockPayments(ctx, tx, invoiceID); err != nil {
		return err
	}
	rows, err := tx.Query(ctx, m.sql(`SELECT p.id,SUM(a.amount)::text FROM {ar}_payments p JOIN {ar}_payment_allocations a ON a.{ar}_payment_id=p.id
		WHERE a.{ar}_invoice_id=$1 AND p.amount>0 AND p.reverses_id IS NULL AND NOT EXISTS (SELECT 1 FROM {ar}_payments r WHERE r.reverses_id=p.id)
		GROUP BY p.id HAVING SUM(a.amount)>0 ORDER BY p.paid_at DESC,p.id DESC`), invoiceID)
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
		if amount.Cmp(zero) <= 0 {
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
		if err := m.off(ctx, tx, p.ID, invoiceID, part, part.Mul(net).Div(gross), actorID); err != nil {
			return err
		}
		amount = amount.Sub(part)
	}
	if amount.Cmp(zero) > 0 {
		return ErrTooMuch
	}
	return nil
}

// TakeOff takes amount of what a payment settles off its invoices, the latest first. The payment and its invoices have to
// be locked.
func (m Mover) TakeOff(ctx context.Context, tx pgx.Tx, paymentID int64, amount fx.Decimal, actorID int64) error {
	rows, err := tx.Query(ctx, m.sql(`SELECT {ar}_invoice_id,SUM(amount)::text FROM {ar}_payment_allocations WHERE {ar}_payment_id=$1 GROUP BY 1 HAVING SUM(amount)>0 ORDER BY 1 DESC`), paymentID)
	if err != nil {
		return err
	}
	type settled struct {
		InvoiceID int64
		Amount    string
	}
	invoices, err := pgx.CollectRows(rows, pgx.RowToStructByPos[settled])
	if err != nil {
		return err
	}
	for _, invoice := range invoices {
		if amount.Cmp(zero) <= 0 {
			return nil
		}
		part, err := fx.ParseDecimal(invoice.Amount)
		if err != nil {
			return err
		}
		if part.Cmp(amount) > 0 {
			part = amount
		}
		if err := m.off(ctx, tx, paymentID, invoice.InvoiceID, part, part, actorID); err != nil {
			return err
		}
		amount = amount.Sub(part)
	}
	if amount.Cmp(zero) > 0 {
		return ErrTooMuch
	}
	return nil
}

// lockPayments locks everything that settles an invoice, in order and before the first journal, which locks the ledger
// for everybody else.
func (m Mover) lockPayments(ctx context.Context, tx pgx.Tx, invoiceID int64) error {
	_, err := tx.Exec(ctx, m.sql(`SELECT 1 FROM {ar}_payments WHERE id IN (SELECT {ar}_payment_id FROM {ar}_payment_allocations WHERE {ar}_invoice_id=$1) ORDER BY id FOR UPDATE`), invoiceID)
	return err
}

// Untax gives back what was withheld together with an invoice of a supplier: for net, which a note takes off it without
// VAT, or without that all. The invoice has to be locked.
func (m Mover) Untax(ctx context.Context, tx pgx.Tx, invoiceID int64, net *fx.Decimal, actorID int64) error {
	if err := m.lockPayments(ctx, tx, invoiceID); err != nil {
		return err
	}
	var paymentID int64
	var held string
	err := tx.QueryRow(ctx, `SELECT p.id,SUM(a.amount)::text FROM ap_payments p JOIN ap_payment_allocations a ON a.ap_payment_id=p.id WHERE a.ap_invoice_id=$1 AND p.amount=0 GROUP BY p.id HAVING SUM(a.amount)>0`, invoiceID).Scan(&paymentID, &held)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	all, err := fx.ParseDecimal(held)
	if err != nil {
		return err
	}
	if net != nil {
		return m.off(ctx, tx, paymentID, invoiceID, zero, *net, actorID)
	}
	return m.off(ctx, tx, paymentID, invoiceID, all, zero, actorID)
}

// off takes amount of what a payment settles off an invoice, together with the tax that was withheld for net of its
// value without VAT, or if it is all of it with all of the tax. A payment that is nothing but tax only has that.
func (m Mover) off(ctx context.Context, tx pgx.Tx, paymentID, invoiceID int64, amount, net fx.Decimal, actorID int64) error {
	if _, err := tx.Exec(ctx, m.sql(`UPDATE {ar}_payments SET updated_at=NOW() WHERE id=$1`), paymentID); err != nil {
		return err
	}
	if err := m.rated(ctx, tx, paymentID, invoiceID); err != nil {
		return err
	}
	var texts [11]string
	var rupiah, taxOnly bool
	move := Move{PaymentID: paymentID, ActorID: actorID}
	err := tx.QueryRow(ctx, m.sql(`SELECT s.amount::text,s.rate::text,COALESCE(NULLIF(p.fx_rate,0),1)::text,COALESCE((SELECT k.open FROM payment_credits k WHERE k.side='{ar}' AND k.id=p.id),0)::text,s.carried::text,s.rounding::text,s.currency='IDR',p.amount=0,COALESCE(p.advance_account_id,0),COALESCE(p.vat_account_id,0),s.vat::text,s.vat_base::text
		FROM {ar}_payments p CROSS JOIN LATERAL (SELECT SUM(a.amount) AS amount,SUM(ROUND(a.amount*COALESCE(NULLIF(i.fx_rate,0),1),2)) AS carried,SUM(a.rounding) AS rounding,SUM(a.vat) AS vat,SUM(a.vat_base) AS vat_base,COALESCE(NULLIF(i.fx_rate,0),1) AS rate,i.currency
			FROM {ar}_payment_allocations a JOIN {ar}_invoices i ON i.id=a.{ar}_invoice_id WHERE a.{ar}_payment_id=p.id AND i.id=$2 GROUP BY i.id) s WHERE p.id=$1`), paymentID, invoiceID).
		Scan(&texts[0], &texts[1], &texts[2], &texts[3], &texts[7], &texts[8], &rupiah, &taxOnly, &move.AdvanceAccountID, &move.VATAccountID, &texts[9], &texts[10])
	if err != nil {
		return err
	}
	texts[4], texts[5], texts[6] = "0", "0", "0"
	if m.Side == Payable {
		if err := tx.QueryRow(ctx, `SELECT (SELECT COALESCE(SUM(a.withheld),0) FROM ap_payment_allocations a WHERE a.ap_payment_id=$1 AND a.ap_invoice_id=$2)::text,COALESCE(SUM(l.taxable_base*l.sign),0)::text,COALESCE(SUM(l.tax_amount*l.sign),0)::text
			FROM tax_ledger_entries l JOIN tax_withholding_records w ON w.id=l.withholding_record_id WHERE w.ap_payment_id=$1 AND w.ap_invoice_id=$2`, paymentID, invoiceID).Scan(&texts[4], &texts[5], &texts[6]); err != nil {
			return err
		}
	}
	v, err := numbers(texts[:]...)
	if err != nil {
		return err
	}
	settled, rate, payRate, open, withheld, taxed := v[0], v[1], v[2], v[3], v[4], v[5] // taxed in rupiah
	if withheld.IsZero() && !v[6].IsZero() {
		return ErrWithheld // by an earlier release, without a journal
	}
	num, den := net.Mul(payRate), taxed
	if amount.Cmp(settled) >= 0 || num.Cmp(den) >= 0 { // all of the tax, or there is none
		num, den = fx.MustDecimal("1"), fx.MustDecimal("1")
	}
	places := 2
	if rupiah { // tax is whole
		places = 0
	}
	if withheld = withheld.Mul(num).Div(den).Round(places); taxOnly || withheld.Cmp(amount) > 0 {
		amount = withheld
	}
	if amount.IsZero() {
		return nil // less than a rupiah
	}
	money := open.Add(amount).Sub(withheld).Mul(payRate).Round(2).Sub(open.Mul(payRate).Round(2))
	value, rounding := amount.Mul(rate).Round(2), zero
	if amount.Cmp(settled) >= 0 { // the last part takes the cents that rounding has left to the others and to the invoice
		rounding = v[7].Add(v[8]).Sub(value)
	}
	back := vat{v[9], v[10]}.share(amount, settled, places)
	if move.AllocationID, move.Day, err = m.allocate(ctx, tx, paymentID, invoiceID, zero.Sub(amount), zero.Sub(money), zero.Sub(rounding), back.negative()); err != nil {
		return err
	}
	if !withheld.IsZero() {
		if move.TaxAccountID, move.Tax, err = m.Tax.GiveBack(ctx, tx, paymentID, invoiceID, move.AllocationID, num, den, move.Day); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE ap_payment_allocations SET withheld=-$2::numeric,base_amount=base_amount-$3::numeric WHERE id=$1`, move.AllocationID, withheld.String(), move.Tax.String()); err != nil {
			return err
		}
	}
	return m.post(ctx, tx, move, value.Add(rounding), money, back.Base)
}

// vat is the part of an advance that is VAT: in its currency, and in the whole rupiah of the tax records and the ledger.
type vat struct{ Amount, Base fx.Decimal }

func vatOf(amount, base string) (vat, error) {
	v, err := numbers(amount, base)
	if err != nil {
		return vat{}, err
	}
	return vat{v[0], v[1]}, nil
}

// share is what of it belongs to part of all. The last part has the rest.
func (v vat) share(part, all fx.Decimal, places int) vat {
	if part.Cmp(all) >= 0 {
		return v
	}
	return vat{v.Amount.Mul(part).Div(all).Round(places), v.Base.Mul(part).Div(all).Round(0)}
}

func (v vat) negative() vat { return vat{zero.Sub(v.Amount), zero.Sub(v.Base)} }

// placesOf are those of a currency: VAT in rupiah is whole.
func placesOf(currency string) int {
	if currency == "IDR" {
		return 0
	}
	return 2
}

// rated refuses money in a foreign currency whose rate an earlier release did not record, or that of its invoice: the
// books have it as if both currencies were worth the same.
func (m Mover) rated(ctx context.Context, tx pgx.Tx, paymentID, invoiceID int64) error {
	var unknown bool
	if err := tx.QueryRow(ctx, m.sql(`SELECT EXISTS (SELECT 1 FROM {ar}_payments p,{ar}_invoices i WHERE p.id=$1 AND i.id=$2 AND i.currency<>COALESCE(i.base_currency,'IDR')
		AND (COALESCE(p.fx_rate,0)=0 OR p.fx_rate=1 AND p.fx_rate_source='INTERNAL' OR COALESCE(i.fx_rate,0)=0 OR i.fx_rate=1 AND i.fx_rate_source='INTERNAL'))`), paymentID, invoiceID).Scan(&unknown); err != nil {
		return err
	}
	if unknown {
		return ErrUnrated
	}
	return nil
}

// on settles an invoice with amount of unused money, and with what tax has to be withheld of an advance. Both have to be
// locked.
func (m Mover) on(ctx context.Context, tx pgx.Tx, paymentID, invoiceID int64, amount, open, balance fx.Decimal, actorID int64) error {
	if err := m.rated(ctx, tx, paymentID, invoiceID); err != nil {
		return err
	}
	var texts [5]string
	var currency string
	move := Move{PaymentID: paymentID, ActorID: actorID}
	if err := tx.QueryRow(ctx, m.sql(`SELECT COALESCE(NULLIF(i.fx_rate,0),1)::text,COALESCE(NULLIF(p.fx_rate,0),1)::text,COALESCE(p.advance_account_id,0),COALESCE(p.vat_account_id,0),COALESCE(k.vat,0)::text,COALESCE(k.vat_base,0)::text,i.currency::text,
			(i.tax_amount-COALESCE((SELECT SUM(n.tax_amount) FROM (SELECT 'ar' AS side,ar_invoice_id AS invoice_id,tax_amount FROM ar_credit_notes WHERE status='POSTED'
				UNION ALL SELECT 'ap',ap_invoice_id,tax_amount FROM ap_debit_notes WHERE status='POSTED') n WHERE n.side='{ar}' AND n.invoice_id=i.id),0)-COALESCE((SELECT SUM(a.vat) FROM {ar}_payment_allocations a WHERE a.{ar}_invoice_id=i.id),0))::text
		FROM {ar}_invoices i,{ar}_payments p LEFT JOIN payment_credits k ON k.side='{ar}' AND k.id=p.id WHERE p.id=$1 AND i.id=$2`), paymentID, invoiceID).Scan(&texts[0], &texts[1], &move.AdvanceAccountID, &move.VATAccountID, &texts[2], &texts[3], &currency, &texts[4]); err != nil {
		return err
	}
	rates, err := numbers(texts[:]...)
	if err != nil {
		return err
	}
	money := open.Mul(rates[1]).Round(2).Sub(open.Sub(amount).Mul(rates[1]).Round(2))
	taxed := vat{rates[2], rates[3]}.share(amount, open, placesOf(currency))
	if taxed.Amount.Cmp(rates[4]) > 0 && !taxed.Amount.IsZero() {
		return ErrLessVAT
	}
	var kept tax.Deduction
	settled := amount
	if m.Withhold != nil && move.AdvanceAccountID != 0 && m.Side == Payable {
		if kept, err = m.Withhold.Deduct(ctx, tx, tax.SupplierPayment{InvoiceID: invoiceID, PaidAt: shared.BusinessToday(), Cash: amount, Rate: rates[1]}); err != nil {
			return err
		}
		settled, move.TaxAccountID, move.Tax = amount.Add(kept.Amount), kept.AccountID, zero.Sub(kept.Rupiah)
	}
	if settled.Cmp(balance) > 0 {
		return ErrTooMuch
	}
	if move.AllocationID, move.Day, err = m.allocate(ctx, tx, paymentID, invoiceID, settled, money.Add(kept.Rupiah), zero, taxed); err != nil {
		return err
	}
	if !kept.IsZero() {
		if _, err := tx.Exec(ctx, `UPDATE ap_payment_allocations SET withheld=$2::numeric WHERE id=$1`, move.AllocationID, kept.Amount.String()); err != nil {
			return err
		}
		if err := m.Withhold.RecordUse(ctx, tx, kept, paymentID, move.AllocationID, actorID, move.Day); err != nil {
			return err
		}
	}
	by := fx.ARPayment
	if m.Side == Payable {
		by = fx.APPayment
	}
	rounding, err := fx.TakeLeftoverRow(ctx, tx, by, move.AllocationID, invoiceID)
	if err != nil {
		return err
	}
	return m.post(ctx, tx, move, zero.Sub(settled.Mul(rates[0]).Round(2)).Sub(rounding), zero.Sub(money), zero.Sub(taxed.Base))
}

// post posts what comes to an invoice again and goes back to unused money, with the VAT in that, all below zero when it is
// used.
func (m Mover) post(ctx context.Context, tx pgx.Tx, move Move, invoice, money, taxed fx.Decimal) error {
	move.Control, move.Advance, move.VAT = invoice, taxed.Sub(money), zero.Sub(taxed)
	if move.AdvanceAccountID == 0 { // both are in the control account
		move.Control, move.Advance = invoice.Sub(money), zero
	}
	if m.Side == Payable {
		move.Control, move.Advance = zero.Sub(move.Control), zero.Sub(move.Advance)
		move.VAT = zero.Sub(move.VAT)
	}
	if move.Control.IsZero() && move.Advance.IsZero() && move.Tax.IsZero() {
		return nil // both are worth the same
	}
	return m.Ledger.PostMoveTx(ctx, tx, string(m.Side), move)
}

// allocate stores what a payment settles of an invoice from a day on, or no longer does; not before the payment, or what
// happened to it on that invoice since.
func (m Mover) allocate(ctx context.Context, tx pgx.Tx, paymentID, invoiceID int64, amount, base, rounding fx.Decimal, taxed vat) (id int64, day time.Time, err error) {
	if day = m.Day; day.IsZero() {
		day = shared.BusinessToday()
	}
	err = tx.QueryRow(ctx, m.sql(`INSERT INTO {ar}_payment_allocations({ar}_payment_id,{ar}_invoice_id,amount,original_currency_amount,base_amount,rounding,currency,base_currency,fx_rate,fx_rate_date,fx_rate_source,fx_rate_locked_at,vat,vat_base,applied_on)
		SELECT p.id,$2,$3::numeric,$3::numeric,$4::numeric,$6::numeric,p.currency,p.base_currency,p.fx_rate,p.fx_rate_date,p.fx_rate_source,p.fx_rate_locked_at,$7::numeric,$8::numeric,GREATEST($5::date,p.paid_at::date,(SELECT MAX(a.applied_on) FROM {ar}_payment_allocations a WHERE a.{ar}_payment_id=p.id AND a.{ar}_invoice_id=$2)) FROM {ar}_payments p WHERE p.id=$1 RETURNING id,applied_on::date`),
		paymentID, invoiceID, amount.String(), base.String(), day.Format(time.DateOnly), rounding.String(), taxed.Amount.String(), taxed.Base.String()).Scan(&id, &day)
	return id, day, err
}
