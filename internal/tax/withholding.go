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
	ErrInvoiceLocked     = errors.New("tax: period of the invoice is locked")
	// ErrTwoTypes keeps one kind of tax for all uses of an advance on an invoice.
	ErrTwoTypes = errors.New("tax: advance was used for the invoice with another withholding type")
)

func init() {
	for err, message := range map[error]string{
		ErrWithholdingSetup:  "Pajak yang harus dipotong belum dapat dicatat: lengkapi NPWP pemasok (enam belas nol bila tidak ada, dan tarif untuk itu pada aturannya), akun untuk pajak itu, dan periodenya; pembukuan perusahaan harus dalam rupiah / The tax to withhold cannot be recorded yet: complete the tax number of the supplier (sixteen zeros if there is none, and the rate for that in the rule), the account for this tax and its period; the books of the company have to be in rupiah",
		ErrWithholdingLocked: "Periode pajak pada tanggal bayar sudah dikunci; pilih tanggal lain / The tax period of the payment date is locked; choose another date",
		ErrWithholdingRule:   "Jenis pemotongan pada faktur ini tidak berlaku pada tanggal itu; pilih lagi pada fakturnya / The withholding type of this invoice does not hold on that day; choose it again on the invoice",
		ErrInvoiceLocked:     "Periode pajak pada tanggal faktur ini sudah dikunci, sehingga pajak tidak dapat lagi dipotong bersamanya; pilih jenis yang dipotong saat dibayar, atau batalkan faktur ini dan catat lagi / The tax period of this invoice is locked, so nothing can be withheld with it any more; choose a type that is withheld with the payment, or void the invoice and enter it again",
		ErrTwoTypes:          "Uang muka ini sudah dipakai untuk faktur ini dengan jenis pemotongan lain; batalkan dahulu pemakaian itu / This advance was used for this invoice with another withholding type; take that use back first",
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
	Day       time.Time  // of the invoice, for what is withheld with it

	event                                             string // PAYMENT, or INVOICE for what is withheld with it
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
	d := Deduction{invoiceID: p.InvoiceID, Amount: fx.MustDecimal("0"), Rupiah: fx.MustDecimal("0"), event: "PAYMENT"}
	if err := holdSupplier(ctx, tx, p.InvoiceID); err != nil {
		return d, err
	}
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

// holdSupplier keeps the tax number of the supplier of an invoice as it is, which decides the rate.
func holdSupplier(ctx context.Context, tx pgx.Tx, invoiceID int64) error {
	_, err := tx.Exec(ctx, `SELECT 1 FROM suppliers WHERE id=(SELECT supplier_id FROM ap_invoices WHERE id=$1) FOR SHARE`, invoiceID)
	return err
}

// DeductWithInvoice says what is withheld from a posted invoice with a type that is withheld with it: on the day of the
// invoice (Day), at its rate, and for what is left of it after notes. The caller holds the lock on the invoice.
func (s *Service) DeductWithInvoice(ctx context.Context, tx pgx.Tx, invoiceID int64) (Deduction, error) {
	d := Deduction{invoiceID: invoiceID, Amount: fx.MustDecimal("0"), Rupiah: fx.MustDecimal("0"), event: "INVOICE"}
	if err := holdSupplier(ctx, tx, invoiceID); err != nil {
		return d, err
	}
	var amount, rupiah, base, books string
	var holds, all bool
	err := tx.QueryRow(ctx, `SELECT b.company_id,w.id,w.article,i.posted_at::date,c.base_currency::text,i.posted_at::date>=v.effective_from AND (v.effective_to IS NULL OR i.posted_at::date<=v.effective_to),
			t.amount::text,ROUND(t.amount*e.rate)::text,ROUND(n.net*e.rate)::text,t.amount>=b.balance
		FROM ap_invoices i JOIN suppliers s ON s.id=i.supplier_id JOIN invoice_balances b ON b.side='ap' AND b.id=i.id JOIN companies c ON c.id=b.company_id
		JOIN tax_withholding_types w ON w.id=i.withholding_type_id AND w.recognition_event='INVOICE' JOIN tax_rule_versions v ON v.id=w.rule_version_id AND v.reviewed_at IS NOT NULL
		CROSS JOIN LATERAL (SELECT COALESCE(NULLIF(i.fx_rate,0),1) AS rate) e
		CROSS JOIN LATERAL (SELECT GREATEST(i.subtotal-COALESCE((SELECT SUM(x.subtotal) FROM ap_debit_notes x WHERE x.ap_invoice_id=i.id AND x.status='POSTED'),0),0) AS net) n
		CROSS JOIN LATERAL (SELECT ROUND(n.net*withholding_rate_bps(s.tax_id,w.rate_bps,w.no_tax_id_rate_bps)/10000::numeric,CASE WHEN i.currency='IDR' THEN 0 ELSE 2 END) AS amount) t
		WHERE i.id=$1 AND i.status='POSTED'`, invoiceID).
		Scan(&d.companyID, &d.typeID, &d.article, &d.Day, &books, &holds, &amount, &rupiah, &base, &all)
	if errors.Is(err, pgx.ErrNoRows) {
		return d, nil
	}
	if err != nil {
		return d, err
	}
	if books != "IDR" || all { // nothing would be left to pay
		return d, ErrWithholdingSetup
	}
	if !holds {
		return d, ErrWithholdingRule
	}
	var exact fx.Decimal
	if exact, err = fx.ParseDecimal(base); err != nil {
		return d, err
	}
	if d.Rupiah, err = fx.ParseDecimal(rupiah); err != nil || d.Rupiah.IsZero() {
		return d, err // less than a rupiah is nothing
	}
	if d.Amount, err = fx.ParseDecimal(amount); err != nil {
		return d, err
	}
	d.base = whole(exact)
	if err = d.setUp(ctx, tx, d.Day); errors.Is(err, ErrWithholdingLocked) {
		err = ErrInvoiceLocked
	}
	return d, err
}

// RecordUse records what was withheld when an advance was used for an invoice. An advance can be used for the same invoice
// more than once: its record stays as it was made, and the tax ledger has the rest.
func (s *Service) RecordUse(ctx context.Context, tx pgx.Tx, d Deduction, paymentID, allocationID, actorID int64, day time.Time) error {
	if d.IsZero() {
		return nil
	}
	var other bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM tax_ledger_entries l JOIN tax_withholding_records w ON w.id=l.withholding_record_id WHERE w.ap_payment_id=$1 AND w.ap_invoice_id=$2 AND w.withholding_type_id<>$3 GROUP BY w.id HAVING SUM(l.tax_amount*l.sign)<>0)`, paymentID, d.invoiceID, d.typeID).Scan(&other); err != nil {
		return err
	}
	if other { // what is given back later could not say of which
		return ErrTwoTypes
	}
	var record int64
	err := tx.QueryRow(ctx, `SELECT id FROM tax_withholding_records WHERE ap_payment_id=$1 AND ap_invoice_id=$2 AND withholding_type_id=$3 AND source_event=$4`, paymentID, d.invoiceID, d.typeID, d.event).Scan(&record)
	if errors.Is(err, pgx.ErrNoRows) {
		_, err = RecordDeduction(ctx, tx, d, paymentID, actorID, day)
		return err
	}
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO tax_ledger_entries(company_id,tax_period_id,category,withholding_record_id,account_id,source_type,source_id,source_date,taxable_base,tax_amount,sign) VALUES($1,$2,$3,$4,$5,'AP_WITHHOLDING_AGAIN',$6,$7,$8,$9,1)`, d.companyID, d.periodID, d.article, record, d.AccountID, allocationID, day, d.base, whole(d.Rupiah))
	return err
}

// GiveBack takes back what was withheld with a payment from an invoice, for num/den of it, on a day and in its tax
// period: the invoice is worth less, or the type was wrong. correctionID is the allocation that does so. It returns the
// account and the rupiah for the ledger.
func (s *Service) GiveBack(ctx context.Context, tx pgx.Tx, paymentID, invoiceID, correctionID int64, num, den fx.Decimal, day time.Time) (accountID int64, rupiah fx.Decimal, err error) {
	if den.Cmp(fx.MustDecimal("0")) <= 0 || num.Cmp(den) > 0 {
		return 0, rupiah, ErrInvalidInput
	}
	var companyID, recordID int64
	var category, amount string
	err = tx.QueryRow(ctx, `SELECT l.company_id,l.withholding_record_id,l.category,l.account_id,ROUND(SUM(l.tax_amount*l.sign)*$3::numeric/$4::numeric)::text
		FROM tax_ledger_entries l JOIN tax_withholding_records w ON w.id=l.withholding_record_id WHERE w.ap_payment_id=$1 AND w.ap_invoice_id=$2 GROUP BY 1,2,3,4 HAVING SUM(l.tax_amount*l.sign)>0`,
		paymentID, invoiceID, num.String(), den.String()).Scan(&companyID, &recordID, &category, &accountID, &amount)
	if err != nil {
		return 0, rupiah, fmt.Errorf("tax: what was withheld with payment %d: %w", paymentID, err)
	}
	period, err := heldPeriod(ctx, tx, companyID, day)
	if err != nil {
		return 0, rupiah, err
	}
	if _, err = tx.Exec(ctx, `INSERT INTO tax_ledger_entries(company_id,tax_period_id,category,withholding_record_id,account_id,source_type,source_id,source_date,taxable_base,tax_amount,sign)
		SELECT company_id,$2,category,withholding_record_id,account_id,'AP_WITHHOLDING_BACK',$3,$4::date,ROUND(SUM(taxable_base*sign)*$5::numeric/$6::numeric),$7::numeric,-1 FROM tax_ledger_entries WHERE withholding_record_id=$1 GROUP BY company_id,category,withholding_record_id,account_id`,
		recordID, period, correctionID, day, num.String(), den.String(), amount); err != nil {
		return 0, rupiah, err
	}
	rupiah, err = fx.ParseDecimal(amount)
	return accountID, rupiah, err
}

// HoldMonth refuses a day in a month whose tax is locked, and keeps others from locking it until the transaction ends.
func (s *Service) HoldMonth(ctx context.Context, tx pgx.Tx, companyID int64, day time.Time) error {
	_, err := heldPeriod(ctx, tx, companyID, day)
	return err
}

// heldPeriod returns the tax period of a day, held open until the transaction ends.
func heldPeriod(ctx context.Context, tx pgx.Tx, companyID int64, day time.Time) (int64, error) {
	period, err := ensurePeriod(ctx, tx, companyID, day)
	if err != nil {
		return 0, err
	}
	var locked bool
	if err := tx.QueryRow(ctx, `SELECT status='LOCKED' FROM tax_periods WHERE id=$1 FOR SHARE`, period).Scan(&locked); err != nil {
		return 0, err
	}
	if locked {
		return 0, ErrPeriodLocked
	}
	return period, nil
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
	var rated bool // one without a tax number, which is written with zeros, needs a rate of its own
	if err := tx.QueryRow(ctx, `SELECT COALESCE(s.tax_id,''),s.tax_id ~ '[1-9]' OR s.tax_id ~ '^0+$' AND w.no_tax_id_rate_bps IS NOT NULL FROM ap_invoices i JOIN suppliers s ON s.id=i.supplier_id JOIN tax_withholding_types w ON w.id=$2 WHERE i.id=$1`, d.invoiceID, d.typeID).Scan(&d.taxID, &rated); err != nil {
		return err
	}
	err := tx.QueryRow(ctx, `SELECT m.account_id,(SELECT t.id FROM tax_codes t WHERE t.withholding_type_id=$4 ORDER BY t.id LIMIT 1) FROM tax_account_mappings m
		WHERE m.company_id=$1 AND m.category=$2 AND m.effective_from<=$3::date AND (m.effective_to IS NULL OR m.effective_to>=$3::date)
		  AND EXISTS (SELECT 1 FROM tax_codes t WHERE t.withholding_type_id=$4)`, d.companyID, d.article, day, d.typeID).Scan(&d.AccountID, &d.taxCodeID)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && !rated {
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
		VALUES($1,$2,$3,$4,$13,$5,$6,$7,$8,$9,$10,$11,$12) RETURNING id`, d.companyID, d.periodID, d.invoiceID, paymentID, d.typeID, d.taxCodeID, paidAt, d.base, amount, d.taxID, hex.EncodeToString(digest[:]), actorID, d.event).Scan(&id); err != nil {
		return 0, err
	}
	_, err := tx.Exec(ctx, `INSERT INTO tax_ledger_entries(company_id,tax_period_id,category,withholding_record_id,account_id,source_type,source_id,source_date,taxable_base,tax_amount,sign) VALUES($1,$2,$3,$4,$5,'AP_PAYMENT_WITHHOLDING',$4,$6,$7,$8,1)`, d.companyID, d.periodID, d.article, id, d.AccountID, paidAt, d.base, amount)
	return id, err
}
