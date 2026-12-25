package tax

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// Why a payment with a tax to withhold is refused.
var (
	ErrWithholdingSetup  = errors.New("tax: settings for withholding are incomplete")
	ErrWithholdingLocked = errors.New("tax: period of the payment is locked")
	ErrWithholdingRule   = errors.New("tax: withholding rule does not hold on that day")
	ErrPaysWithheld      = errors.New("tax: payment contains what has to be withheld")
)

func init() {
	for err, message := range map[error]string{
		ErrWithholdingSetup:  "Pajak yang dipotong dari pembayaran ini belum dapat dicatat: lengkapi NPWP pemasok, akun untuk pajak itu, dan periodenya; pembukuan perusahaan harus dalam rupiah / The tax to withhold from this payment cannot be recorded yet: complete the tax number of the supplier, the account for this tax and its period; the books of the company have to be in rupiah",
		ErrWithholdingLocked: "Periode pajak pada tanggal bayar sudah dikunci; pilih tanggal lain / The tax period of the payment date is locked; choose another date",
		ErrWithholdingRule:   "Jenis pemotongan pada faktur ini tidak berlaku pada tanggal bayar; pilih lagi pada fakturnya / The withholding type of this invoice does not hold on the payment date; choose it again on the invoice",
		ErrPaysWithheld:      "Jumlah ini termasuk pajak yang harus dipotong; bayar paling banyak sisa faktur setelah potongan / This amount contains tax that has to be withheld; pay at most what is left of the invoice after it",
	} {
		shared.RegisterUserSafeMessage(err, message)
	}
}

// SupplierPayment is money that goes to a supplier for an invoice.
type SupplierPayment struct {
	InvoiceID int64
	PaidAt    time.Time
	Cash      fx.Decimal // in the currency of the invoice
	Rate      fx.Decimal // of that currency on the day
	Left      bool       // the money has left: how much cannot be refused any more
}

// Deduction is what is withheld from a payment for an invoice. It settles the invoice like the
// money, and is owed to the tax office.
type Deduction struct {
	Amount    fx.Decimal // in the currency of the invoice
	Rupiah    fx.Decimal // whole
	AccountID int64
	Short     fx.Decimal // of what was due, because the money had left already

	base                                              Money
	companyID, invoiceID, typeID, taxCodeID, periodID int64
	article, taxID                                    string
}

// IsZero reports whether nothing is withheld.
func (d Deduction) IsZero() bool { return d.Rupiah.IsZero() }

// Deduct implements the port of payables: it says what is withheld from a payment. The caller
// holds the lock on the invoice.
func (s *Service) Deduct(ctx context.Context, tx pgx.Tx, p SupplierPayment) (Deduction, error) {
	return Deduct(ctx, tx, p)
}

// RecordDeduction implements the port of payables.
func (s *Service) RecordDeduction(ctx context.Context, tx pgx.Tx, d Deduction, paymentID, actorID int64, paidAt time.Time) (int64, error) {
	return RecordDeduction(ctx, tx, d, paymentID, actorID, paidAt)
}

// Deduct is Service.Deduct for those who have no service. Everything that recording it needs is
// looked up here, so that a payment is refused before it is made.
func Deduct(ctx context.Context, tx pgx.Tx, p SupplierPayment) (Deduction, error) {
	d := Deduction{invoiceID: p.InvoiceID, Amount: fx.MustDecimal("0"), Rupiah: fx.MustDecimal("0")}
	var currency, subtotal, total, balance, due, base string
	var rate int64
	var holds bool
	err := tx.QueryRow(ctx, `SELECT w.company_id,w.withholding_type_id,w.article,w.rate_bps,w.currency,w.subtotal::text,w.total::text,w.balance::text,w.due::text,c.base_currency::text,
			$2::date>=w.effective_from AND (w.effective_to IS NULL OR $2::date<=w.effective_to)
		FROM ap_invoice_withholding w JOIN companies c ON c.id=w.company_id WHERE w.ap_invoice_id=$1 AND w.due>0`, p.InvoiceID, p.PaidAt).
		Scan(&d.companyID, &d.typeID, &d.article, &rate, &currency, &subtotal, &total, &balance, &due, &base, &holds)
	if errors.Is(err, pgx.ErrNoRows) {
		return d, nil
	}
	if err != nil {
		return d, err
	}
	if base != "IDR" {
		return d, ErrWithholdingSetup
	}
	if !holds && !p.Left {
		return d, ErrWithholdingRule
	}
	amounts := make([]fx.Decimal, 4)
	for i, text := range []string{subtotal, total, balance, due} {
		if amounts[i], err = fx.ParseDecimal(text); err != nil {
			return d, err
		}
	}
	gross, err := d.share(p, rate, currency == "IDR", amounts[0], amounts[1], amounts[2], amounts[3])
	if err != nil || d.IsZero() {
		return d, err
	}
	d.base = whole(gross.Mul(amounts[0]).Div(amounts[1]).Mul(p.Rate).Round(0))
	err = d.setUp(ctx, tx, p.PaidAt)
	return d, err
}

// CheckWithholding reports why what has to be withheld from an invoice could not be recorded on
// a day, before anything is paid.
func CheckWithholding(ctx context.Context, tx pgx.Tx, invoiceID int64, day time.Time) error {
	d := Deduction{invoiceID: invoiceID}
	var holds bool
	err := tx.QueryRow(ctx, `SELECT company_id,withholding_type_id,article,$2::date>=effective_from AND (effective_to IS NULL OR $2::date<=effective_to) FROM ap_invoice_withholding WHERE ap_invoice_id=$1 AND due>0`, invoiceID, day).Scan(&d.companyID, &d.typeID, &d.article, &holds)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if !holds {
		return ErrWithholdingRule
	}
	return d.setUp(ctx, tx, day)
}

// setUp finds what recording a deduction needs.
func (d *Deduction) setUp(ctx context.Context, tx pgx.Tx, day time.Time) error {
	if err := tx.QueryRow(ctx, `SELECT COALESCE(s.tax_id,'') FROM ap_invoices i JOIN suppliers s ON s.id=i.supplier_id WHERE i.id=$1`, d.invoiceID).Scan(&d.taxID); err != nil {
		return err
	}
	err := tx.QueryRow(ctx, `SELECT m.account_id,(SELECT t.id FROM tax_codes t WHERE t.withholding_type_id=$4 ORDER BY t.id LIMIT 1) FROM tax_account_mappings m
		WHERE m.company_id=$1 AND m.category=$2 AND m.effective_from<=$3::date AND (m.effective_to IS NULL OR m.effective_to>=$3::date)
		  AND EXISTS (SELECT 1 FROM tax_codes t WHERE t.withholding_type_id=$4)`, d.companyID, d.article, day, d.typeID).Scan(&d.AccountID, &d.taxCodeID)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && d.taxID == "" {
		return ErrWithholdingSetup
	}
	if err != nil {
		return err
	}
	if d.periodID, err = ensurePeriod(ctx, tx, d.companyID, day); errors.Is(err, ErrConfiguration) {
		return ErrWithholdingSetup
	} else if err != nil {
		return err
	}
	var locked bool
	if err := tx.QueryRow(ctx, `SELECT status='LOCKED' FROM tax_periods WHERE id=$1 FOR SHARE`, d.periodID).Scan(&locked); err != nil {
		return err
	}
	if locked {
		return ErrWithholdingLocked
	}
	return nil
}

// share works out what is withheld from the cash of p, and returns what of the invoice both
// settle, before rounding. The tax is a part of the whole: with a share of k of the invoice, x of
// cash settles x/(1-k). Money that settles the rest to the last unit takes what is due of it, so
// that rounding leaves nothing open.
func (d *Deduction) share(p SupplierPayment, rate int64, rupiah bool, subtotal, total, balance, due fx.Decimal) (fx.Decimal, error) {
	places, unit := 2, fx.MustDecimal("0.01")
	if rupiah {
		places, unit = 0, fx.MustDecimal("1")
	}
	k := fx.MustDecimal(strconv.FormatInt(rate, 10)).Mul(subtotal).Div(fx.MustDecimal("10000").Mul(total))
	one := fx.MustDecimal("1")
	if k.Cmp(one) >= 0 {
		return k, ErrWithholdingSetup // nothing would be left to pay
	}
	excess := p.Cash.Sub(balance.Sub(due))
	if excess.Cmp(unit) > 0 && !p.Left {
		return k, ErrPaysWithheld
	}
	var gross, exact fx.Decimal
	if excess.Add(unit).Cmp(fx.MustDecimal("0")) >= 0 {
		d.Amount = balance.Sub(p.Cash).Round(places)
		if d.Amount.Cmp(balance.Sub(p.Cash)) > 0 { // rounded up beyond the invoice
			d.Amount = d.Amount.Sub(unit)
		}
		if d.Amount.Cmp(fx.MustDecimal("0")) < 0 {
			d.Amount = fx.MustDecimal("0")
		}
		gross, exact = p.Cash.Add(d.Amount), d.Amount
		if excess.Cmp(unit) > 0 {
			d.Short = due.Sub(d.Amount)
		}
	} else {
		gross = p.Cash.Div(one.Sub(k))
		exact = gross.Mul(k)
		d.Amount = exact.Round(places)
	}
	if d.Rupiah = exact.Mul(p.Rate).Round(0); d.Rupiah.IsZero() {
		d.Amount = d.Rupiah // less than a rupiah is nothing
	}
	return gross, nil
}

// whole returns a number without a fraction.
func whole(d fx.Decimal) Money { return Money(math.Round(d.Float64())) }

// RecordDeduction writes the record of a deduction and its entry in the tax ledger, and returns
// the id of the record: zero if nothing is withheld.
func RecordDeduction(ctx context.Context, tx pgx.Tx, d Deduction, paymentID, actorID int64, paidAt time.Time) (int64, error) {
	if d.IsZero() {
		return 0, nil
	}
	amount := whole(d.Rupiah)
	digest := sha256.Sum256([]byte(fmt.Sprintf("AP_PAYMENT|%d|%d|%d|%d", paymentID, d.invoiceID, d.base, amount)))
	var id int64
	if err := tx.QueryRow(ctx, `INSERT INTO tax_withholding_records(company_id,tax_period_id,ap_invoice_id,ap_payment_id,source_event,withholding_type_id,tax_code_id,recognition_date,taxable_base,withheld_amount,supplier_tax_id,source_hash,created_by)
		VALUES($1,$2,$3,$4,'PAYMENT',$5,$6,$7,$8,$9,$10,$11,$12) RETURNING id`, d.companyID, d.periodID, d.invoiceID, paymentID, d.typeID, d.taxCodeID, paidAt, d.base, amount, d.taxID, hex.EncodeToString(digest[:]), actorID).Scan(&id); err != nil {
		return 0, err
	}
	_, err := tx.Exec(ctx, `INSERT INTO tax_ledger_entries(company_id,tax_period_id,category,withholding_record_id,account_id,source_type,source_id,source_date,taxable_base,tax_amount,sign) VALUES($1,$2,$3,$4,$5,'AP_PAYMENT_WITHHOLDING',$4,$6,$7,$8,1)`, d.companyID, d.periodID, d.article, id, d.AccountID, paidAt, d.base, amount)
	return id, err
}
