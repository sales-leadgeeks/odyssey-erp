package tax

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

type Repository struct{ pool *pgxpool.Pool }

func NewRepository(pool *pgxpool.Pool) *Repository { return &Repository{pool: pool} }

type sourceSnapshot struct {
	companyID, sourceID                 int64
	sourceType, number, kind, direction string
	postedAt                            time.Time
	counterpartyName, counterpartyTaxID string
	base, vat, gross                    Money
	sign                                int
}

func sourceDigest(s sourceSnapshot) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%d|%s|%d|%s|%s|%s|%s|%s|%s|%d|%d|%d|%d", s.companyID, s.sourceType, s.sourceID, s.number, s.kind, s.direction, s.counterpartyName, s.counterpartyTaxID, s.postedAt.UTC().Format(time.RFC3339Nano), s.base, s.vat, s.gross, s.sign)))
	return hex.EncodeToString(sum[:])
}

func prorateBase(allocation, subtotal, gross Money) Money {
	if gross <= 0 {
		return 0
	}
	return Money((int64(allocation)*int64(subtotal) + int64(gross)/2) / int64(gross))
}
func calculateWithholding(base Money, rateBPS int64) Money {
	return Money((int64(base)*rateBPS + 5000) / 10000)
}

// inRupiah says whether the amounts of an invoice i are known in rupiah.
const inRupiah = "(i.currency='IDR' OR (i.base_currency='IDR' AND i.base_amount>0 AND i.total>0))"

// rupiah lists the amounts of a document in whole rupiah, like the ledger at the rate that its
// invoice i was posted with, after whether that is known. Amounts are rounded as the ledger does
// before, so that both agree.
func rupiah(document string) string {
	amounts := inRupiah
	for _, column := range []string{"subtotal", "tax_amount", "total"} {
		amount := document + "." + column
		amounts += ",COALESCE(ROUND(ROUND(CASE WHEN i.currency='IDR' THEN " + amount + " ELSE " + amount + "*i.base_amount/NULLIF(i.total,0) END,2)),0)::bigint"
	}
	return amounts
}

func (r *Repository) CaptureARInvoice(ctx context.Context, companyID, id, actorID int64) (Document, error) {
	return r.capture(ctx, companyID, id, actorID, `SELECT c.company_id,i.id,'AR_INVOICE',i.number,'INVOICE','OUTPUT',COALESCE(i.posted_at,i.created_at),c.name,COALESCE(c.tax_id,''),`+rupiah("i")+`,1 FROM ar_invoices i JOIN customers c ON c.id=i.customer_id WHERE i.id=$1 AND i.company_id=$2 AND i.status IN ('POSTED','PAID') AND i.opening_id IS NULL FOR NO KEY UPDATE OF i`)
}
func (r *Repository) CaptureARCreditNote(ctx context.Context, companyID, id, actorID int64) (Document, error) {
	return r.capture(ctx, companyID, id, actorID, `SELECT c.company_id,n.id,'AR_CREDIT_NOTE',n.number,'CREDIT_NOTE','OUTPUT',COALESCE(n.posted_at,n.created_at),c.name,COALESCE(c.tax_id,''),`+rupiah("n")+`,-1 FROM ar_credit_notes n JOIN ar_invoices i ON i.id=n.ar_invoice_id JOIN customers c ON c.id=n.customer_id WHERE n.id=$1 AND n.company_id=$2 AND n.status='POSTED' AND i.opening_id IS NULL FOR NO KEY UPDATE OF n`)
}
func (r *Repository) CaptureAPInvoice(ctx context.Context, companyID, id, actorID int64) (Document, error) {
	return r.capture(ctx, companyID, id, actorID, `SELECT COALESCE(i.company_id,s.company_id),i.id,'AP_INVOICE',i.number,'INVOICE','INPUT',COALESCE(i.posted_at,i.created_at),s.name,COALESCE(s.tax_id,''),`+rupiah("i")+`,1 FROM ap_invoices i JOIN suppliers s ON s.id=i.supplier_id WHERE i.id=$1 AND COALESCE(i.company_id,s.company_id)=$2 AND i.status IN ('POSTED','PAID') AND i.opening_id IS NULL FOR NO KEY UPDATE OF i`)
}
func (r *Repository) CaptureAPDebitNote(ctx context.Context, companyID, id, actorID int64) (Document, error) {
	return r.capture(ctx, companyID, id, actorID, `SELECT COALESCE(i.company_id,s.company_id),n.id,'AP_DEBIT_NOTE',n.number,'DEBIT_NOTE','INPUT',COALESCE(n.posted_at,n.created_at),s.name,COALESCE(s.tax_id,''),`+rupiah("n")+`,-1 FROM ap_debit_notes n JOIN ap_invoices i ON i.id=n.ap_invoice_id JOIN suppliers s ON s.id=n.supplier_id WHERE n.id=$1 AND COALESCE(i.company_id,s.company_id)=$2 AND n.status='POSTED' AND i.opening_id IS NULL FOR NO KEY UPDATE OF n`)
}

// linesBack are the lines of refund f, and what of them had tax.
const linesBack = ` FROM pos_refund_lines b WHERE b.refund_id=f.id`

// taxedLines is the taxed part of ticket t.
const taxedLines = `COALESCE((SELECT ROUND(SUM(COALESCE(l.written_qty*l.written_price,l.quantity*l.unit_price)-l.discount)) FROM pos_ticket_lines l WHERE l.ticket_id=t.id AND l.tax_amount>0),0)::bigint,ROUND(t.tax_amount)::bigint,ROUND(t.total)::bigint`

// CaptureTicket records the tax of a sale at the till, also of one that has been refunded since:
// the refund has a record of its own. Tickets without completed_at are of releases that booked no
// tax for them, so neither has one.
func (r *Repository) CaptureTicket(ctx context.Context, companyID, id, actorID int64) (Document, error) {
	return r.capture(ctx, companyID, id, actorID, `SELECT t.company_id,t.id,'POS_TICKET',t.number,'INVOICE','OUTPUT',t.completed_at,'Eceran / Retail','',t.currency='IDR',`+taxedLines+`,1
		FROM pos_tickets t WHERE t.id=$1 AND t.company_id=$2 AND t.completed_at IS NOT NULL AND t.status IN ('COMPLETED','REFUNDED')`)
}

// CaptureRefund records the tax that a refund at the till gives back, on the day of the refund. The
// month of the sale may be locked by then, or be before the company used this.
func (r *Repository) CaptureRefund(ctx context.Context, companyID, id, actorID int64) (Document, error) {
	return r.capture(ctx, companyID, id, actorID, `SELECT t.company_id,f.id,'POS_REFUND',t.number,'CREDIT_NOTE','OUTPUT',f.created_at,'Eceran / Retail','',t.currency='IDR',
			COALESCE((SELECT ROUND(SUM(b.amount) FILTER (WHERE b.tax_amount>0))`+linesBack+`),0)::bigint,(SELECT ROUND(SUM(b.tax_amount))`+linesBack+`)::bigint,(SELECT ROUND(SUM(b.amount+b.tax_amount))`+linesBack+`)::bigint,-1
		FROM pos_refunds f JOIN pos_tickets t ON t.id=f.ticket_id WHERE f.id=$1 AND t.company_id=$2 AND t.completed_at IS NOT NULL AND EXISTS (SELECT 1`+linesBack+`)`)
}

// CaptureAdvance records the VAT of an advance on the day when the money came or went; and with the other sign what gives
// it back: money that was paid back, and the reversal of the payment. One from the opening balances has had its tax invoice
// in the old books. side is ar or ap.
func (r *Repository) CaptureAdvance(ctx context.Context, companyID int64, side string, id, actorID int64) (Document, error) {
	if side == "ap" {
		return r.capture(ctx, companyID, id, actorID, `SELECT p.company_id,p.id,'AP_ADVANCE',p.number||COALESCE(' · '||NULLIF(p.tax_number,''),''),CASE WHEN p.vat_base>0 THEN 'INVOICE' ELSE 'DEBIT_NOTE' END,'INPUT',p.paid_at::timestamptz,s.name,COALESCE(s.tax_id,''),`+paidInAdvance+`,SIGN(p.vat_base)::smallint
			FROM ap_payments p JOIN suppliers s ON s.id=p.supplier_id WHERE p.id=$1 AND p.company_id=$2 AND p.vat_base<>0 AND p.opening_id IS NULL FOR NO KEY UPDATE OF p`)
	}
	return r.capture(ctx, companyID, id, actorID, `SELECT p.company_id,p.id,'AR_ADVANCE',p.number,CASE WHEN p.vat_base>0 THEN 'INVOICE' ELSE 'CREDIT_NOTE' END,'OUTPUT',p.paid_at,c.name,COALESCE(c.tax_id,''),`+paidInAdvance+`,SIGN(p.vat_base)::smallint
		FROM ar_payments p JOIN customers c ON c.id=p.customer_id WHERE p.id=$1 AND p.company_id=$2 AND p.vat_base<>0 AND p.opening_id IS NULL FOR NO KEY UPDATE OF p`)
}

// CaptureAdvanceUse records that an invoice has used an advance, whose VAT was recorded when it came: it is less by that, on
// the day of the use. Taking the use back has the other sign.
func (r *Repository) CaptureAdvanceUse(ctx context.Context, companyID int64, side string, id, actorID int64) (Document, error) {
	if side == "ap" {
		return r.capture(ctx, companyID, id, actorID, `SELECT p.company_id,a.id,'AP_ADVANCE_USE',i.number||' < '||p.number,CASE WHEN a.vat_base>0 THEN 'DEBIT_NOTE' ELSE 'INVOICE' END,'INPUT',COALESCE(a.applied_on,p.paid_at)::timestamptz,s.name,COALESCE(s.tax_id,''),`+usedByAP+`,-SIGN(a.vat_base)::smallint
			FROM ap_payment_allocations a JOIN ap_payments p ON p.id=a.ap_payment_id JOIN ap_invoices i ON i.id=a.ap_invoice_id JOIN suppliers s ON s.id=p.supplier_id WHERE a.id=$1 AND p.company_id=$2 AND a.vat_base<>0 FOR NO KEY UPDATE OF p`)
	}
	return r.capture(ctx, companyID, id, actorID, `SELECT p.company_id,a.id,'AR_ADVANCE_USE',i.number||' < '||p.number,CASE WHEN a.vat_base>0 THEN 'CREDIT_NOTE' ELSE 'INVOICE' END,'OUTPUT',COALESCE(a.applied_on,p.paid_at::date)::timestamptz,c.name,COALESCE(c.tax_id,''),`+usedByAR+`,-SIGN(a.vat_base)::smallint
		FROM ar_payment_allocations a JOIN ar_payments p ON p.id=a.ar_payment_id JOIN ar_invoices i ON i.id=a.ar_invoice_id JOIN customers c ON c.id=p.customer_id WHERE a.id=$1 AND p.company_id=$2 AND a.vat_base<>0 FOR NO KEY UPDATE OF p`)
}

// Whether the amounts are in rupiah, and those without VAT, of VAT and together: of a payment p, and of what an allocation a
// of it uses, which is without what was withheld from a supplier.
const (
	paidInAdvance = `p.base_currency='IDR',(ROUND(ABS(p.base_amount))-ABS(p.vat_base))::bigint,ABS(p.vat_base)::bigint,ROUND(ABS(p.base_amount))::bigint`
	usedByAR      = `p.base_currency='IDR',(ROUND(ABS(a.amount*p.fx_rate))-ABS(a.vat_base))::bigint,ABS(a.vat_base)::bigint,ROUND(ABS(a.amount*p.fx_rate))::bigint`
	usedByAP      = `p.base_currency='IDR',(ROUND(ABS((a.amount-a.withheld)*p.fx_rate))-ABS(a.vat_base))::bigint,ABS(a.vat_base)::bigint,ROUND(ABS((a.amount-a.withheld)*p.fx_rate))::bigint`
)

const documentColumns = `id,company_id,tax_period_id,source_id,rule_version_id,source_type,source_number,document_kind,direction,COALESCE(tax_number,''),counterparty_name,counterparty_tax_id,issue_date,ROUND(taxable_base)::bigint,ROUND(vat_amount)::bigint,ROUND(gross_amount)::bigint,sign,status`

func (r *Repository) capture(ctx context.Context, companyID, sourceID, actorID int64, query string) (result Document, err error) {
	for range 5 { // somebody else may be recording it, or its neighbour
		var broken *pgconn.PgError
		if result, err = r.captureOnce(ctx, companyID, sourceID, actorID, query); !errors.As(err, &broken) || broken.Code != "40001" {
			break
		}
	}
	return result, err
}

func (r *Repository) captureOnce(ctx context.Context, companyID, sourceID, actorID int64, query string) (Document, error) {
	var result Document
	err := pgx.BeginTxFunc(ctx, r.pool, pgx.TxOptions{IsoLevel: pgx.Serializable}, func(tx pgx.Tx) error {
		var s sourceSnapshot
		var known bool
		if err := tx.QueryRow(ctx, query, sourceID, companyID).Scan(&s.companyID, &s.sourceID, &s.sourceType, &s.number, &s.kind, &s.direction, &s.postedAt, &s.counterpartyName, &s.counterpartyTaxID, &known, &s.base, &s.vat, &s.gross, &s.sign); errors.Is(err, pgx.ErrNoRows) {
			return ErrNotPosted
		} else if err != nil {
			return err
		}
		if err := scanDocument(tx.QueryRow(ctx, `SELECT `+documentColumns+` FROM v_tax_document_status WHERE source_type=$1 AND source_id=$2`, s.sourceType, sourceID), &result); err == nil {
			return nil
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		retail := strings.HasPrefix(s.sourceType, "POS_")
		if s.companyID <= 0 || s.counterpartyTaxID == "" && !retail || !known {
			return ErrConfiguration
		}
		var coretax bool
		if err := tx.QueryRow(ctx, `SELECT coretax_numbers FROM company_tax_identities WHERE company_id=$1 AND effective_from<=$2::date AND (effective_to IS NULL OR effective_to >= $2::date) AND (retail_in_total OR NOT $3)`, s.companyID, s.postedAt, retail).Scan(&coretax); err != nil {
			return ErrConfiguration
		}
		periodID, err := ensurePeriod(ctx, tx, s.companyID, s.postedAt)
		if err != nil {
			return err
		}
		category := "VAT_OUTPUT"
		if s.direction == "INPUT" {
			category = "VAT_INPUT"
		}
		var taxCodeID, ruleVersionID, accountID int64
		if err = tx.QueryRow(ctx, `SELECT tc.id,rv.id FROM tax_codes tc JOIN tax_rule_versions rv ON rv.id=tc.rule_version_id WHERE tc.tax_kind=$1 AND rv.reviewed_at IS NOT NULL AND rv.effective_from<=$2::date AND (rv.effective_to IS NULL OR rv.effective_to >= $2::date) ORDER BY rv.effective_from DESC,tc.id LIMIT 1`, category, s.postedAt).Scan(&taxCodeID, &ruleVersionID); err != nil {
			return ErrConfiguration
		}
		if err = tx.QueryRow(ctx, `SELECT account_id FROM tax_account_mappings WHERE company_id=$1 AND category=$2 AND effective_from<=$3::date AND (effective_to IS NULL OR effective_to >= $3::date)`, s.companyID, category, s.postedAt).Scan(&accountID); err != nil {
			return ErrConfiguration
		}
		taxNumber := s.number
		if ofAdvance(s.sourceType) && (s.sourceType != "AR_ADVANCE" || s.sign < 0) {
			taxNumber = "" // the tax invoice of an invoice says what an advance has had, and that of a supplier is in the number
		} else if retail || coretax && s.direction == "OUTPUT" {
			taxNumber = "" // Coretax gives it, if it has one
		} else if s.direction == "OUTPUT" {
			err = tx.QueryRow(ctx, `UPDATE tax_invoice_number_ranges SET next_number=next_number+1 WHERE id=(SELECT id FROM tax_invoice_number_ranges WHERE company_id=$1 AND effective_from<=$2::date AND (effective_to IS NULL OR effective_to >= $2::date) AND next_number<=range_end ORDER BY effective_from DESC,id FOR UPDATE LIMIT 1) RETURNING prefix||LPAD((next_number-1)::text,`+writtenDigits+`,'0')`, s.companyID, s.postedAt).Scan(&taxNumber)
			if err != nil {
				return ErrConfiguration
			}
		}
		err = tx.QueryRow(ctx, `INSERT INTO tax_documents(company_id,tax_period_id,source_type,source_id,source_number,source_posted_at,document_kind,direction,tax_number,issue_date,counterparty_name,counterparty_tax_id,taxable_base,vat_amount,gross_amount,sign,tax_code_id,rule_version_id,source_hash,created_by) VALUES($1,$2,$3,$4,$5,$6,$7,$8,NULLIF($9,''),$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20) RETURNING id`, s.companyID, periodID, s.sourceType, s.sourceID, s.number, s.postedAt, s.kind, s.direction, taxNumber, s.postedAt, s.counterpartyName, s.counterpartyTaxID, s.base, s.vat, s.gross, s.sign, taxCodeID, ruleVersionID, sourceDigest(s), actorID).Scan(&result.ID)
		if err != nil {
			return err
		}
		// PostgreSQL refuses several parameterised statements in one Exec
		// (SQLSTATE 42601), so each runs on its own inside this transaction.
		if _, err = tx.Exec(ctx, `INSERT INTO tax_document_events(tax_document_id,event_type,actor_id) VALUES($1,'ISSUED',$2)`, result.ID, actorID); err != nil {
			return err
		}
		if _, err = tx.Exec(ctx, `INSERT INTO tax_ledger_entries(company_id,tax_period_id,category,tax_document_id,account_id,source_type,source_id,source_date,taxable_base,tax_amount,sign) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)`, s.companyID, periodID, category, result.ID, accountID, s.sourceType, s.sourceID, s.postedAt, s.base, s.vat, s.sign); err != nil {
			return err
		}
		if _, err = tx.Exec(ctx, `INSERT INTO tax_audit_events(company_id,entity_type,entity_id,action,actor_id) VALUES($1,'TAX_DOCUMENT',$2,'ISSUED',$3)`, s.companyID, result.ID, actorID); err != nil {
			return err
		}
		if s.sourceType == "AR_INVOICE" {
			_, err = tx.Exec(ctx, `UPDATE ar_invoices SET tax_document_id=$2,faktur_number=NULLIF($3,''),faktur_issue_date=$4,buyer_tax_id=$5,faktur_taxable_base=$6,faktur_vat_amount=$7,faktur_status='ISSUED',tax_code_id=$8 WHERE id=$1`, s.sourceID, result.ID, taxNumber, s.postedAt, s.counterpartyTaxID, s.base, s.vat, taxCodeID)
			if err != nil {
				return err
			}
		}
		result = Document{ID: result.ID, CompanyID: s.companyID, PeriodID: periodID, SourceID: s.sourceID, RuleVersionID: ruleVersionID, SourceType: s.sourceType, SourceNumber: s.number, Kind: s.kind, Direction: s.direction, TaxNumber: taxNumber, CounterpartyName: s.counterpartyName, CounterpartyTaxID: s.counterpartyTaxID, IssueDate: s.postedAt, TaxableBase: s.base, VATAmount: s.vat, GrossAmount: s.gross, Sign: s.sign, Status: "ISSUED"}
		return nil
	})
	return result, err
}

// voidedOn is the day on which the document of d, a tax document, was voided and its journal taken back; NULL while it stands.
const voidedOn = `(CASE d.source_type
	WHEN 'AR_INVOICE' THEN (SELECT COALESCE(i.voided_at,NOW())::date FROM ar_invoices i WHERE i.id=d.source_id AND i.status='VOID')
	WHEN 'AP_INVOICE' THEN (SELECT COALESCE(i.voided_at,NOW())::date FROM ap_invoices i WHERE i.id=d.source_id AND i.status='VOID')
	WHEN 'AR_CREDIT_NOTE' THEN (SELECT COALESCE(n.voided_at,NOW())::date FROM ar_credit_notes n WHERE n.id=d.source_id AND n.status='VOID')
	WHEN 'AP_DEBIT_NOTE' THEN (SELECT COALESCE(n.voided_at,NOW())::date FROM ap_debit_notes n WHERE n.id=d.source_id AND n.status='VOID') END)`

// takenBack returns the tax period in which something is taken back: that of the journal which does
// so in the ledger. original is the period it was recorded in, and has to be open as well: what
// was reported is corrected by a document of its own.
func takenBack(ctx context.Context, tx pgx.Tx, companyID, original int64, day time.Time) (int64, error) {
	period, err := ensurePeriod(ctx, tx, companyID, day)
	if err != nil {
		return 0, err
	}
	var locked bool
	if err := tx.QueryRow(ctx, `SELECT COALESCE(BOOL_OR(status='LOCKED'),FALSE) FROM (SELECT status FROM tax_periods WHERE id=ANY($1) ORDER BY id FOR SHARE) p`, []int64{original, period}).Scan(&locked); err != nil {
		return 0, err
	}
	if locked {
		return 0, ErrPeriodLocked
	}
	return period, nil
}

// ensurePeriod returns the tax period of a company for the month of a date. It hangs on the closing
// row of the company or, where the company has none, on that of another one: the month is the same,
// and what is locked is the tax period. One that exists is only read:
// writing it each time would make payments wait for each other, and for reversals in turn.
func ensurePeriod(ctx context.Context, tx pgx.Tx, companyID int64, date time.Time) (int64, error) {
	var calendar, id int64
	err := tx.QueryRow(ctx, `SELECT p.id,COALESCE((SELECT t.id FROM tax_periods t JOIN accounting_periods a ON a.id=t.accounting_period_id AND a.period_id=p.period_id WHERE t.company_id=$1 ORDER BY t.id LIMIT 1),0) FROM accounting_periods p
		WHERE p.start_date<=$2::date AND p.end_date>=$2::date ORDER BY (p.company_id IS NOT DISTINCT FROM $1) DESC,p.id LIMIT 1`, companyID, date).Scan(&calendar, &id)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, ErrConfiguration
	}
	if err != nil || id != 0 {
		return id, err
	}
	err = tx.QueryRow(ctx, `INSERT INTO tax_periods(company_id,accounting_period_id) VALUES($1,$2) ON CONFLICT(company_id,accounting_period_id) DO UPDATE SET company_id=EXCLUDED.company_id RETURNING id`, companyID, calendar).Scan(&id)
	return id, err
}

func scanDocument(row pgx.Row, d *Document, more ...any) error {
	return row.Scan(append([]any{&d.ID, &d.CompanyID, &d.PeriodID, &d.SourceID, &d.RuleVersionID, &d.SourceType, &d.SourceNumber, &d.Kind, &d.Direction, &d.TaxNumber, &d.CounterpartyName, &d.CounterpartyTaxID, &d.IssueDate, &d.TaxableBase, &d.VATAmount, &d.GrossAmount, &d.Sign, &d.Status}, more...)...)
}

func (r *Repository) CaptureAPPayment(ctx context.Context, companyID, paymentID, actorID int64) ([]Withholding, error) {
	var out []Withholding
	err := pgx.BeginTxFunc(ctx, r.pool, pgx.TxOptions{IsoLevel: pgx.Serializable}, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT COALESCE(i.company_id,s.company_id),i.id,p.id,p.paid_at,ROUND(a.amount)::bigint,ROUND(i.subtotal)::bigint,ROUND(i.total)::bigint,s.tax_id,w.id,w.article,w.code,w.rate_bps FROM ap_payments p JOIN ap_payment_allocations a ON a.ap_payment_id=p.id JOIN ap_invoices i ON i.id=a.ap_invoice_id JOIN suppliers s ON s.id=i.supplier_id JOIN tax_withholding_types w ON w.id=i.withholding_type_id JOIN tax_rule_versions rv ON rv.id=w.rule_version_id WHERE p.id=$1 AND COALESCE(i.company_id,s.company_id)=$2 AND p.reverses_id IS NULL AND p.advance_account_id IS NULL AND NOT EXISTS (SELECT 1 FROM ap_payments r WHERE r.reverses_id=p.id) AND w.recognition_event='PAYMENT' AND rv.reviewed_at IS NOT NULL FOR SHARE OF p`, paymentID, companyID)
		if err != nil {
			return err
		}
		type part struct {
			companyID, invoiceID, payID, typeID int64
			paidAt                              time.Time
			allocation, subtotal, gross         Money
			taxID, article, code                string
			rate                                int
		}
		// All of them first: the connection serves one query at a time.
		parts, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (p part, err error) {
			err = row.Scan(&p.companyID, &p.invoiceID, &p.payID, &p.paidAt, &p.allocation, &p.subtotal, &p.gross, &p.taxID, &p.typeID, &p.article, &p.code, &p.rate)
			return p, err
		})
		if err != nil {
			return err
		}
		for _, p := range parts {
			companyID, invoiceID, payID, typeID, paidAt := p.companyID, p.invoiceID, p.payID, p.typeID, p.paidAt
			taxID, article, code := p.taxID, p.article, p.code
			if companyID <= 0 || taxID == "" {
				return ErrConfiguration
			}
			periodID, err := ensurePeriod(ctx, tx, companyID, paidAt)
			if err != nil {
				return err
			}
			base := prorateBase(p.allocation, p.subtotal, p.gross)
			amount := calculateWithholding(base, int64(p.rate))
			var accountID, taxCodeID int64
			if err = tx.QueryRow(ctx, `SELECT account_id FROM tax_account_mappings WHERE company_id=$1 AND category=$2 AND effective_from<=$3::date AND (effective_to IS NULL OR effective_to >= $3::date)`, companyID, article, paidAt).Scan(&accountID); err != nil {
				return ErrConfiguration
			}
			if err = tx.QueryRow(ctx, `SELECT id FROM tax_codes WHERE withholding_type_id=$1 ORDER BY id LIMIT 1`, typeID).Scan(&taxCodeID); err != nil {
				return ErrConfiguration
			}
			digest := sha256.Sum256([]byte(fmt.Sprintf("AP_PAYMENT|%d|%d|%d|%d", payID, invoiceID, base, amount)))
			var id int64
			err = tx.QueryRow(ctx, `INSERT INTO tax_withholding_records(company_id,tax_period_id,ap_invoice_id,ap_payment_id,source_event,withholding_type_id,tax_code_id,recognition_date,taxable_base,withheld_amount,supplier_tax_id,source_hash,created_by) VALUES($1,$2,$3,$4,'PAYMENT',$5,NULLIF($6,0),$7,$8,$9,$10,$11,$12) ON CONFLICT(withholding_type_id,ap_invoice_id,ap_payment_id,source_event) WHERE ap_payment_id IS NOT NULL DO NOTHING RETURNING id`, companyID, periodID, invoiceID, payID, typeID, taxCodeID, paidAt, base, amount, taxID, hex.EncodeToString(digest[:]), actorID).Scan(&id)
			if errors.Is(err, pgx.ErrNoRows) {
				continue // recorded before, and records do not change
			}
			if err != nil {
				return err
			}
			_, err = tx.Exec(ctx, `INSERT INTO tax_ledger_entries(company_id,tax_period_id,category,withholding_record_id,account_id,source_type,source_id,source_date,taxable_base,tax_amount,sign) VALUES($1,$2,$3,$4,$5,'AP_PAYMENT_WITHHOLDING',$4,$6,$7,$8,1) ON CONFLICT(category,source_type,source_id) DO NOTHING`, companyID, periodID, article, id, accountID, paidAt, base, amount)
			if err != nil {
				return err
			}
			pay := payID
			out = append(out, Withholding{ID: id, CompanyID: companyID, PeriodID: periodID, APInvoiceID: invoiceID, APPaymentID: &pay, Article: article, Code: code, SupplierTaxID: taxID, RecognitionDate: paidAt, TaxableBase: base, Amount: amount})
		}
		return nil
	})
	return out, err
}

func (r *Repository) CancelDocument(ctx context.Context, companyID, documentID, actorID int64, reason string) error {
	return pgx.BeginTxFunc(ctx, r.pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		return cancelDocument(ctx, tx, companyID, documentID, actorID, reason, nil)
	})
}

// lockInvoices locks the invoices that tax documents of a company are of. It comes before the lock of the period, as when an invoice
// is posted or voided.
func lockInvoices(ctx context.Context, tx pgx.Tx, companyID int64, documents ...int64) error {
	if _, err := tx.Exec(ctx, `SELECT 1 FROM ar_invoices WHERE id=ANY(ARRAY(SELECT source_id FROM tax_documents WHERE id=ANY($1) AND company_id=$2 AND source_type='AR_INVOICE')) ORDER BY id FOR NO KEY UPDATE`, documents, companyID); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `SELECT 1 FROM ap_invoices WHERE id=ANY(ARRAY(SELECT source_id FROM tax_documents WHERE id=ANY($1) AND company_id=$2 AND source_type='AP_INVOICE')) ORDER BY id FOR NO KEY UPDATE`, documents, companyID)
	return err
}

// cancelDocument takes back what was recorded of a document that was voided, on the day of the void. While it stands, its journal
// does as well, and the tax could never agree with the ledger again. day is that of a void under way.
func cancelDocument(ctx context.Context, tx pgx.Tx, companyID, documentID, actorID int64, reason string, day *time.Time) error {
	if err := lockInvoices(ctx, tx, companyID, documentID); err != nil {
		return err
	}
	var periodID, sourceID, accountID int64
	var sourceType string
	var category string
	var base, amount Money
	var sign int
	var voided *time.Time
	if err := tx.QueryRow(ctx, `SELECT d.tax_period_id,d.source_type,d.source_id,l.category,l.account_id,ROUND(d.taxable_base)::bigint,ROUND(d.vat_amount)::bigint,d.sign,`+voidedOn+` FROM v_tax_document_status d JOIN tax_ledger_entries l ON l.tax_document_id=d.id AND l.source_type=d.source_type WHERE d.id=$1 AND d.company_id=$2 AND d.status='ISSUED'`, documentID, companyID).Scan(&periodID, &sourceType, &sourceID, &category, &accountID, &base, &amount, &sign, &voided); errors.Is(err, pgx.ErrNoRows) {
		return ErrNotIssued
	} else if err != nil {
		return err
	}
	if ofAdvance(sourceType) {
		return ErrOfAdvance
	}
	if voided == nil {
		return ErrStands
	}
	voided = cmp.Or(day, voided)
	periodID, err := takenBack(ctx, tx, companyID, periodID, *voided)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO tax_document_events(tax_document_id,event_type,reason,actor_id) VALUES($1,'CANCELLED',$2,$3)`, documentID, reason, actorID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO tax_audit_events(company_id,entity_type,entity_id,action,actor_id,details) VALUES($1,'TAX_DOCUMENT',$2,'CANCELLED',$3,jsonb_build_object('reason',$4::text))`, companyID, documentID, actorID, reason); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO tax_ledger_entries(company_id,tax_period_id,category,tax_document_id,account_id,source_type,source_id,source_date,taxable_base,tax_amount,sign) VALUES($1,$2,$3,$4,$5,$6,$4,$10,$7,$8,$9)`, companyID, periodID, category, documentID, accountID, sourceType+"_CANCEL", base, amount, -sign, *voided); err != nil {
		return err
	}
	if sourceType == "AR_INVOICE" {
		_, err := tx.Exec(ctx, `UPDATE ar_invoices SET faktur_status='CANCELLED' WHERE id=$1`, sourceID)
		return err
	}
	return nil
}

// CancelSource implements Store. The caller holds the lock on the document, for
// which capture waits, and has voided it.
func (r *Repository) CancelSource(ctx context.Context, tx pgx.Tx, sourceType string, sourceID, actorID int64, reason string) error {
	day := time.Now() // as the journal; voided_at is when the transaction began
	// Its VAT stays in the ledger of another month. Without a record nothing in the tax of that month would say so. That is only
	// asked for where the company has set up its tax for that day, and the record waits for no more than a number.
	var unrecorded bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM (SELECT 'AR_INVOICE' AS source_type,'VAT_OUTPUT' AS category,i.id,i.company_id,i.tax_amount,COALESCE(i.posted_at,i.created_at)::date AS day,i.opening_id,`+inRupiah+` AS known FROM ar_invoices i
			UNION ALL SELECT 'AP_INVOICE','VAT_INPUT',i.id,COALESCE(i.company_id,s.company_id),i.tax_amount,COALESCE(i.posted_at,i.created_at)::date,i.opening_id,`+inRupiah+` FROM ap_invoices i JOIN suppliers s ON s.id=i.supplier_id) i
		WHERE i.source_type=$1 AND i.id=$2 AND i.tax_amount<>0 AND i.opening_id IS NULL AND i.known AND date_trunc('month',i.day)<>date_trunc('month',$3::date)
			AND EXISTS (SELECT 1 FROM company_tax_identities t WHERE t.company_id=i.company_id AND t.effective_from<=i.day AND (t.effective_to IS NULL OR t.effective_to>=i.day))
			AND EXISTS (SELECT 1 FROM tax_account_mappings m WHERE m.company_id=i.company_id AND m.category=i.category AND m.effective_from<=i.day AND (m.effective_to IS NULL OR m.effective_to>=i.day))
			AND EXISTS (SELECT 1 FROM tax_codes c JOIN tax_rule_versions v ON v.id=c.rule_version_id WHERE c.tax_kind=i.category AND v.reviewed_at IS NOT NULL AND v.effective_from<=i.day AND (v.effective_to IS NULL OR v.effective_to>=i.day))
			AND NOT EXISTS (SELECT 1 FROM tax_documents d WHERE d.source_type=$1 AND d.source_id=$2))`, sourceType, sourceID, day).Scan(&unrecorded); err != nil {
		return err
	}
	if unrecorded {
		return ErrNotRecordedYet
	}
	if _, err := tx.Exec(ctx, `UPDATE tax_capture_outbox SET completed_at=NOW(),updated_at=NOW() WHERE source_type=$1 AND source_id=$2 AND completed_at IS NULL`, sourceType, sourceID); err != nil {
		return err
	}
	var id, companyID int64
	var issued bool
	err := tx.QueryRow(ctx, `SELECT id,company_id,status='ISSUED' FROM v_tax_document_status WHERE source_type=$1 AND source_id=$2`, sourceType, sourceID).Scan(&id, &companyID, &issued)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil // never recorded
	}
	if err != nil {
		return err
	}
	if issued {
		err = cancelDocument(ctx, tx, companyID, id, actorID, reason, &day)
	} else {
		err = correctedLater(ctx, tx, companyID, id, &day)
	}
	if err != nil || sourceType != "AP_INVOICE" {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO tax_ledger_entries(company_id,tax_period_id,category,withholding_record_id,account_id,source_type,source_id,source_date,taxable_base,tax_amount,sign)
		SELECT l.company_id,c.tax_period_id,l.category,l.withholding_record_id,l.account_id,'AP_INVOICE_WITHHOLDING_CANCEL',l.source_id,c.source_date,l.taxable_base,l.tax_amount,-l.sign
		FROM tax_ledger_entries l JOIN tax_withholding_records w ON w.id=l.withholding_record_id JOIN LATERAL (SELECT e.tax_period_id,e.source_date FROM tax_ledger_entries e
			WHERE e.tax_document_id=$2 AND e.source_type IN ('AP_INVOICE_CANCEL','AP_INVOICE_REPLACE','AP_INVOICE_VOID') ORDER BY e.id DESC LIMIT 1) c ON TRUE
		WHERE w.ap_invoice_id=$1 AND l.source_type='AP_INVOICE_WITHHOLDING'`, sourceID, id)
	return err
}

// correctedLater moves what was taken back of a document by hand, as earlier releases allowed while it stood, to the day on which
// the document was voided and the ledger followed. Within one month nothing is out of place.
func correctedLater(ctx context.Context, tx pgx.Tx, companyID, documentID int64, day *time.Time) error {
	var entry, period int64
	var voided time.Time
	err := tx.QueryRow(ctx, `SELECT l.id,l.tax_period_id,`+voidedOn+` FROM v_tax_document_status d JOIN tax_ledger_entries l ON l.tax_document_id=d.id AND l.source_type IN (d.source_type||'_CANCEL',d.source_type||'_REPLACE')
		WHERE d.id=$1 AND d.company_id=$2 AND `+voidedOn+` IS NOT NULL AND NOT EXISTS (SELECT 1 FROM tax_ledger_entries v WHERE v.tax_document_id=d.id AND v.source_type=d.source_type||'_VOID')`, documentID, companyID).Scan(&entry, &period, &voided)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	voided = *cmp.Or(day, &voided)
	later, err := takenBack(ctx, tx, companyID, period, voided)
	if err != nil || later == period {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO tax_ledger_entries(company_id,tax_period_id,category,tax_document_id,account_id,source_type,source_id,source_date,taxable_base,tax_amount,sign)
		SELECT l.company_id,x.period,l.category,l.tax_document_id,l.account_id,d.source_type||x.kind,l.source_id,x.day,l.taxable_base,l.tax_amount,l.sign*x.sign
		FROM tax_ledger_entries l JOIN tax_documents d ON d.id=l.tax_document_id CROSS JOIN LATERAL (VALUES ('_BACK',l.tax_period_id,l.source_date,-1),('_VOID',$2::bigint,$3::date,1)) AS x(kind,period,day,sign)
		WHERE l.id=$1`, entry, later, voided)
	return err
}

// CorrectVoided does for invoices that an earlier release has voided what CancelSource does now.
func (r *Repository) CorrectVoided(ctx context.Context, companyID int64) error {
	rows, err := r.pool.Query(ctx, `SELECT d.id FROM v_tax_document_status d JOIN tax_ledger_entries l ON l.tax_document_id=d.id AND l.source_type IN (d.source_type||'_CANCEL',d.source_type||'_REPLACE') JOIN tax_periods p ON p.id=l.tax_period_id AND p.status='OPEN'
		WHERE d.company_id=$1 AND d.status<>'ISSUED' AND date_trunc('month',l.source_date)<>date_trunc('month',`+voidedOn+`)
			AND NOT EXISTS (SELECT 1 FROM tax_ledger_entries v WHERE v.tax_document_id=d.id AND v.source_type=d.source_type||'_VOID') ORDER BY d.id`, companyID)
	if err != nil {
		return err
	}
	documents, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return err
	}
	for _, id := range documents {
		if err := pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
			if err := lockInvoices(ctx, tx, companyID, id); err != nil {
				return err
			}
			return correctedLater(ctx, tx, companyID, id, nil)
		}); err != nil && !errors.Is(err, ErrPeriodLocked) {
			return err
		}
	}
	return nil
}

// CancelPayment implements Store. The caller holds the lock on the payment.
func (r *Repository) CancelPayment(ctx context.Context, tx pgx.Tx, paymentID int64, day time.Time) error {
	if _, err := tx.Exec(ctx, `UPDATE tax_capture_outbox SET completed_at=NOW(),updated_at=NOW() WHERE source_type='AP_PAYMENT' AND source_id=$1 AND completed_at IS NULL`, paymentID); err != nil {
		return err
	}
	var companyID int64
	err := tx.QueryRow(ctx, `SELECT company_id FROM tax_withholding_records WHERE ap_payment_id=$1 LIMIT 1`, paymentID).Scan(&companyID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil // nothing was withheld
	}
	if err != nil {
		return err
	}
	periodID, err := heldPeriod(ctx, tx, companyID, day)
	if err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `INSERT INTO tax_ledger_entries(company_id,tax_period_id,category,withholding_record_id,account_id,source_type,source_id,source_date,taxable_base,tax_amount,sign)
		SELECT l.company_id,$2,l.category,l.withholding_record_id,l.account_id,'AP_PAYMENT_WITHHOLDING_CANCEL',l.source_id,$3::date,l.taxable_base,l.tax_amount,-l.sign
		FROM tax_ledger_entries l JOIN tax_withholding_records w ON w.id=l.withholding_record_id
		JOIN ap_payments p ON p.id=w.ap_payment_id
		WHERE w.ap_payment_id=$1 AND l.source_type='AP_PAYMENT_WITHHOLDING' AND (p.advance_account_id IS NULL OR l.source_date<=$3::date)`, paymentID, periodID, day); err != nil {
		return err
	}
	// What was given back since then goes on its own day, as in the ledger, if that is later; so does what was withheld when
	// an advance was used.
	rows, err := tx.Query(ctx, `SELECT l.id,GREATEST(l.source_date,$2::date) FROM tax_ledger_entries l JOIN tax_withholding_records w ON w.id=l.withholding_record_id JOIN ap_payments p ON p.id=w.ap_payment_id
		WHERE w.ap_payment_id=$1 AND (l.source_type IN ('AP_WITHHOLDING_BACK','AP_WITHHOLDING_AGAIN') OR l.source_type='AP_PAYMENT_WITHHOLDING' AND p.advance_account_id IS NOT NULL AND l.source_date>$2::date) ORDER BY l.id`, paymentID, day)
	if err != nil {
		return err
	}
	type back struct {
		ID  int64
		Day time.Time
	}
	backs, err := pgx.CollectRows(rows, pgx.RowToStructByPos[back])
	if err != nil {
		return err
	}
	for _, b := range backs {
		if periodID, err = heldPeriod(ctx, tx, companyID, b.Day); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO tax_ledger_entries(company_id,tax_period_id,category,withholding_record_id,account_id,source_type,source_id,source_date,taxable_base,tax_amount,sign)
			SELECT company_id,$2,category,withholding_record_id,account_id,source_type||'_CANCEL',source_id,$3::date,taxable_base,tax_amount,-sign FROM tax_ledger_entries WHERE id=$1`, b.ID, periodID, b.Day); err != nil {
			return err
		}
	}
	return nil
}

// OutstandingCaptures implements Store. A company without a tax identity records
// nothing, and a payment is listed only when recording it has failed.
func (r *Repository) OutstandingCaptures(ctx context.Context, companyID int64) ([]OutstandingCapture, error) {
	rows, err := r.pool.Query(ctx, `SELECT o.source_type, s.number, o.created_at, COALESCE(o.last_error,'')
		FROM tax_capture_outbox o
		JOIN LATERAL (
			SELECT i.number, c.company_id FROM ar_invoices i JOIN customers c ON c.id=i.customer_id WHERE o.source_type='AR_INVOICE' AND i.id=o.source_id
			UNION ALL SELECT n.number, c.company_id FROM ar_credit_notes n JOIN customers c ON c.id=n.customer_id WHERE o.source_type='AR_CREDIT_NOTE' AND n.id=o.source_id
			UNION ALL SELECT i.number, COALESCE(i.company_id,v.company_id) FROM ap_invoices i JOIN suppliers v ON v.id=i.supplier_id WHERE o.source_type='AP_INVOICE' AND i.id=o.source_id
			UNION ALL SELECT n.number, v.company_id FROM ap_debit_notes n JOIN suppliers v ON v.id=n.supplier_id WHERE o.source_type='AP_DEBIT_NOTE' AND n.id=o.source_id
			UNION ALL SELECT t.number, t.company_id FROM pos_tickets t WHERE t.id=CASE o.source_type WHEN 'POS_TICKET' THEN o.source_id WHEN 'POS_REFUND' THEN (SELECT f.ticket_id FROM pos_refunds f WHERE f.id=o.source_id) END AND o.last_error IS NOT NULL
			UNION ALL SELECT p.number, p.company_id FROM ar_payments p WHERE p.id=CASE o.source_type WHEN 'AR_ADVANCE' THEN o.source_id WHEN 'AR_ADVANCE_USE' THEN (SELECT a.ar_payment_id FROM ar_payment_allocations a WHERE a.id=o.source_id) END
			UNION ALL SELECT p.number, p.company_id FROM ap_payments p WHERE p.id=CASE o.source_type WHEN 'AP_ADVANCE' THEN o.source_id WHEN 'AP_ADVANCE_USE' THEN (SELECT a.ap_payment_id FROM ap_payment_allocations a WHERE a.id=o.source_id) END
			UNION ALL SELECT p.number, v.company_id FROM ap_payments p JOIN suppliers v ON v.id=p.supplier_id WHERE o.source_type='AP_PAYMENT' AND p.id=o.source_id AND o.last_error IS NOT NULL
		) s ON s.company_id=$1
		WHERE o.completed_at IS NULL
		  AND NOT EXISTS (SELECT 1 FROM tax_documents d WHERE d.source_type=o.source_type AND d.source_id=o.source_id)
		  AND EXISTS (SELECT 1 FROM company_tax_identities t WHERE t.company_id=$1)
		ORDER BY o.created_at, o.id LIMIT 200`, companyID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[OutstandingCapture])
}

func (r *Repository) ReplaceDocument(ctx context.Context, companyID, originalID, replacementID, actorID int64, reason string) error {
	return pgx.BeginTxFunc(ctx, r.pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		if err := lockInvoices(ctx, tx, companyID, originalID, replacementID); err != nil {
			return err
		}
		var periodID, accountID, sourceID int64
		var category, sourceType string
		var base, amount Money
		var sign int
		var voided *time.Time
		err := tx.QueryRow(ctx, `SELECT d.tax_period_id,d.source_type,d.source_id,l.category,l.account_id,ROUND(d.taxable_base)::bigint,ROUND(d.vat_amount)::bigint,d.sign,`+voidedOn+` FROM v_tax_document_status d JOIN tax_ledger_entries l ON l.tax_document_id=d.id AND l.source_type=d.source_type WHERE d.id=$1 AND d.company_id=$2 AND d.status='ISSUED'`, originalID, companyID).Scan(&periodID, &sourceType, &sourceID, &category, &accountID, &base, &amount, &sign, &voided)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotIssued
		}
		if err != nil {
			return err
		}
		var replacement string
		if err = tx.QueryRow(ctx, `SELECT COALESCE((SELECT source_type FROM tax_documents WHERE id=$1 AND company_id=$2),'')`, replacementID, companyID).Scan(&replacement); err != nil {
			return err
		}
		if ofAdvance(sourceType) || ofAdvance(replacement) {
			return ErrOfAdvance
		}
		if voided == nil {
			return ErrStands
		}
		if replacement == "" {
			return ErrNoReplacement
		}
		periodID, err = takenBack(ctx, tx, companyID, periodID, *voided)
		if err != nil {
			return err
		}
		// PostgreSQL refuses several parameterised statements in one Exec
		// (SQLSTATE 42601), so each runs on its own inside this transaction.
		if _, err = tx.Exec(ctx, `INSERT INTO tax_document_events(tax_document_id,event_type,reason,replacement_document_id,actor_id) VALUES($1,'REPLACED',$2,$3,$4)`, originalID, reason, replacementID, actorID); err != nil {
			return err
		}
		if _, err = tx.Exec(ctx, `INSERT INTO tax_ledger_entries(company_id,tax_period_id,category,tax_document_id,account_id,source_type,source_id,source_date,taxable_base,tax_amount,sign) VALUES($1,$2,$3,$4,$5,$6,$4,$10,$7,$8,$9)`, companyID, periodID, category, originalID, accountID, sourceType+"_REPLACE", base, amount, -sign, *voided); err != nil {
			return err
		}
		if _, err = tx.Exec(ctx, `INSERT INTO tax_audit_events(company_id,entity_type,entity_id,action,actor_id,details) VALUES($1,'TAX_DOCUMENT',$2,'REPLACED',$3,jsonb_build_object('replacement_document_id',$4::bigint,'reason',$5::text))`, companyID, originalID, actorID, replacementID, reason); err != nil {
			return err
		}
		if sourceType == "AR_INVOICE" {
			if _, err = tx.Exec(ctx, `UPDATE ar_invoices SET faktur_status='REPLACED' WHERE id=$1`, sourceID); err != nil {
				return err
			}
			_, err = tx.Exec(ctx, `UPDATE ar_invoices SET replacement_of_tax_document_id=$1 WHERE tax_document_id=$2`, originalID, replacementID)
		}
		return err
	})
}

func (r *Repository) ListDocuments(ctx context.Context, companyID, periodID int64) ([]Document, error) {
	rows, err := r.pool.Query(ctx, `SELECT `+documentColumns+`,`+voidedOn+` IS NOT NULL FROM v_tax_document_status d WHERE company_id=$1 AND ($2=0 OR tax_period_id=$2) AND source_type NOT IN ('POS_TICKET','POS_REFUND') ORDER BY issue_date,id`, companyID, periodID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Document
	for rows.Next() {
		var d Document
		if err = scanDocument(rows, &d, &d.Voided); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// RetailDay is what was sold at the till on a day, less what was refunded on it.
type RetailDay struct {
	Day                    time.Time
	Tickets                int64
	TaxableBase, TaxAmount Money
}

// RetailSales adds up the sales at the till of a tax period, which are reported in total.
func (r *Repository) RetailSales(ctx context.Context, companyID, periodID int64) ([]RetailDay, error) {
	rows, err := r.pool.Query(ctx, `SELECT l.source_date,COUNT(*) FILTER (WHERE l.source_type='POS_TICKET'),ROUND(SUM(l.taxable_base*l.sign))::bigint,ROUND(SUM(l.tax_amount*l.sign))::bigint
		FROM tax_ledger_entries l WHERE l.company_id=$1 AND l.tax_period_id=$2 AND l.category='VAT_OUTPUT' AND l.source_type IN ('POS_TICKET','POS_REFUND') GROUP BY l.source_date ORDER BY l.source_date`, companyID, periodID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[RetailDay])
}

func (r *Repository) ListPeriods(ctx context.Context, companyID int64) ([]Period, error) {
	rows, err := r.pool.Query(ctx, `SELECT tp.id,tp.company_id,tp.accounting_period_id,ap.name,tp.status,ap.start_date,ap.end_date FROM tax_periods tp JOIN accounting_periods ap ON ap.id=tp.accounting_period_id WHERE tp.company_id=$1 ORDER BY ap.start_date DESC`, companyID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Period
	for rows.Next() {
		var p Period
		if err = rows.Scan(&p.ID, &p.CompanyID, &p.AccountingPeriodID, &p.Name, &p.Status, &p.StartDate, &p.EndDate); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// postedSources lists the documents of company $1 that were posted in its tax period $2, but not
// payments: what was withheld with them is recorded for itself. Tickets of releases that booked no tax for them
// are missing. Invoices from before the company kept its books here, and notes on them, are the business of the old books.
const postedSources = `SELECT source_type,source_id,source_date FROM (
		 SELECT 'AR_INVOICE' source_type,i.id source_id,COALESCE(i.posted_at,i.created_at)::date source_date FROM ar_invoices i JOIN customers c ON c.id=i.customer_id WHERE c.company_id=$1 AND i.status IN ('POSTED','PAID') AND i.opening_id IS NULL
		 UNION ALL SELECT 'AR_CREDIT_NOTE',n.id,COALESCE(n.posted_at,n.created_at)::date FROM ar_credit_notes n JOIN ar_invoices i ON i.id=n.ar_invoice_id JOIN customers c ON c.id=n.customer_id WHERE c.company_id=$1 AND n.status='POSTED' AND i.opening_id IS NULL
		 UNION ALL SELECT 'AP_INVOICE',i.id,COALESCE(i.posted_at,i.created_at)::date FROM ap_invoices i JOIN suppliers s ON s.id=i.supplier_id WHERE COALESCE(i.company_id,s.company_id)=$1 AND i.status IN ('POSTED','PAID') AND i.opening_id IS NULL
		 UNION ALL SELECT 'AP_DEBIT_NOTE',n.id,COALESCE(n.posted_at,n.created_at)::date FROM ap_debit_notes n JOIN ap_invoices i ON i.id=n.ap_invoice_id JOIN suppliers s ON s.id=n.supplier_id WHERE COALESCE(i.company_id,s.company_id)=$1 AND n.status='POSTED' AND i.opening_id IS NULL
		 UNION ALL SELECT 'AR_ADVANCE',p.id,p.paid_at::date FROM ar_payments p WHERE p.company_id=$1 AND p.vat_base<>0 AND p.opening_id IS NULL
		 UNION ALL SELECT 'AP_ADVANCE',p.id,p.paid_at FROM ap_payments p WHERE p.company_id=$1 AND p.vat_base<>0 AND p.opening_id IS NULL
		 UNION ALL SELECT 'AR_ADVANCE_USE',a.id,COALESCE(a.applied_on,p.paid_at::date) FROM ar_payment_allocations a JOIN ar_payments p ON p.id=a.ar_payment_id WHERE p.company_id=$1 AND a.vat_base<>0
		 UNION ALL SELECT 'AP_ADVANCE_USE',a.id,COALESCE(a.applied_on,p.paid_at) FROM ap_payment_allocations a JOIN ap_payments p ON p.id=a.ap_payment_id WHERE p.company_id=$1 AND a.vat_base<>0
		 UNION ALL SELECT 'POS_TICKET',t.id,t.completed_at::date FROM pos_tickets t WHERE t.company_id=$1 AND t.tax_amount>0 AND t.completed_at IS NOT NULL AND t.status IN ('COMPLETED','REFUNDED')
		 UNION ALL SELECT 'POS_REFUND',f.id,f.created_at::date FROM pos_tickets t JOIN pos_refunds f ON f.ticket_id=t.id WHERE t.company_id=$1 AND t.completed_at IS NOT NULL AND EXISTS (SELECT 1 FROM pos_refund_lines b WHERE b.refund_id=f.id AND b.tax_amount>0)
		) sources JOIN (SELECT ap.start_date,ap.end_date FROM tax_periods tp JOIN accounting_periods ap ON ap.id=tp.accounting_period_id WHERE tp.id=$2 AND tp.company_id=$1) bounds ON source_date BETWEEN bounds.start_date AND bounds.end_date`

// openTickets says whether p, one of postedSources, is a sale or refund at the till that the company
// reports in total on that day and that has no record yet.
const openTickets = `p.source_type IN ('POS_TICKET','POS_REFUND') AND NOT EXISTS (SELECT 1 FROM tax_documents d WHERE d.source_type=p.source_type AND d.source_id=p.source_id)
	AND EXISTS (SELECT 1 FROM company_tax_identities t WHERE t.company_id=$1 AND t.retail_in_total AND t.effective_from<=p.source_date AND (t.effective_to IS NULL OR t.effective_to>=p.source_date))`

func (r *Repository) ListPostedSources(ctx context.Context, companyID, periodID int64) ([]PostedSource, error) {
	rows, err := r.pool.Query(ctx, `SELECT source_type,source_id FROM (`+postedSources+`) p WHERE source_type NOT IN ('POS_TICKET','POS_REFUND') OR `+openTickets+` ORDER BY source_type IN ('POS_TICKET','POS_REFUND'),source_date,source_type,source_id`, companyID, periodID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[PostedSource])
}

// QueueTickets hands what is missing of the till to the worker.
func (r *Repository) QueueTickets(ctx context.Context, companyID, periodID, actorID int64) error {
	_, err := r.pool.Exec(ctx, `INSERT INTO tax_capture_outbox(source_type,source_id,actor_id) SELECT p.source_type,p.source_id,$3 FROM (`+postedSources+`) p WHERE `+openTickets+`
		ON CONFLICT (source_type,source_id) DO UPDATE SET completed_at=NULL,available_at=NOW(),updated_at=NOW() WHERE tax_capture_outbox.completed_at IS NOT NULL`, companyID, periodID, actorID)
	return err
}

// documentJournals says where the ledger posts the tax of a category. What else moves its
// account, such as paying the tax office, is no tax of a document.
const documentJournals = `(VALUES ('VAT_OUTPUT','AR.INVOICE'),('VAT_OUTPUT','AR.CREDIT_NOTE'),('VAT_OUTPUT','POS.SALE'),('VAT_OUTPUT','POS.REFUND'),('VAT_INPUT','PROCUREMENT.AP_INVOICE'),('VAT_INPUT','PROCUREMENT.AP_DEBIT_NOTE'),
	('VAT_OUTPUT','AR.PAYMENT'),('VAT_OUTPUT','AR.REFUND'),('VAT_INPUT','PROCUREMENT.AP_PAYMENT'),('VAT_INPUT','PROCUREMENT.AP_REFUND'),
	('PPh23','PROCUREMENT.AP_PAYMENT'),('PPh4(2)','PROCUREMENT.AP_PAYMENT'),('PPh23','FINANCE.MIDTRANS_IRIS'),('PPh4(2)','FINANCE.MIDTRANS_IRIS'))`

func (r *Repository) Recap(ctx context.Context, companyID, periodID int64) ([]RecapLine, error) {
	// Liability categories reconcile on their natural credit balance. VAT input
	// is an asset and therefore reconciles on its natural debit balance. The ledger has
	// cents, and tax whole rupiah for each document: journals are rounded one by one.
	rows, err := r.pool.Query(ctx, `WITH period AS (SELECT ap.start_date,ap.end_date FROM tax_periods tp JOIN accounting_periods ap ON ap.id=tp.accounting_period_id WHERE tp.id=$2 AND tp.company_id=$1),
		tax AS (SELECT category,account_id,COUNT(*) FILTER (WHERE source_type NOT LIKE '%\_RATE') AS documents,SUM(taxable_base*sign) AS base,SUM(tax_amount*sign) AS amount FROM tax_ledger_entries WHERE company_id=$1 AND tax_period_id=$2 GROUP BY 1,2),
		places AS (SELECT category,account_id FROM tax UNION SELECT m.category,m.account_id FROM tax_account_mappings m JOIN period p ON m.effective_from<=p.end_date AND (m.effective_to IS NULL OR m.effective_to>=p.start_date) WHERE m.company_id=$1),
		moved AS (SELECT t.category,t.account_id,EXISTS (SELECT 1 FROM `+documentJournals+` AS d(category,module) WHERE d.category=t.category AND je.source_module IN (d.module,d.module||':REVERSAL')) AS document,
				SUM(CASE WHEN t.category='VAT_INPUT' THEN jl.debit-jl.credit ELSE jl.credit-jl.debit END) AS amount
			FROM places t JOIN period p ON TRUE JOIN journal_entries je ON je.company_id=$1 AND je.date BETWEEN p.start_date AND p.end_date AND je.status='POSTED' JOIN journal_lines jl ON jl.je_id=je.id AND jl.account_id=t.account_id
			GROUP BY t.category,t.account_id,je.id),
		gl AS (SELECT category,account_id,SUM(ROUND(amount)) FILTER (WHERE document) AS documents,SUM(amount) FILTER (WHERE NOT document) AS other FROM moved GROUP BY 1,2),
		-- Kinds of withheld tax may share an account, and payments post them alike: the ledger can
		-- only be compared with their sum, and what is off is off for each of them.
		joined AS (SELECT t.category,t.account_id,COALESCE(x.documents,0) AS documents,ROUND(COALESCE(x.base,0)) AS base,ROUND(COALESCE(x.amount,0)) AS amount,
				SUM(ROUND(COALESCE(x.amount,0))) OVER shared-COALESCE(gl.documents,0) AS difference,COALESCE(gl.other,0) AS other
			FROM places t LEFT JOIN tax x USING (category,account_id) LEFT JOIN gl USING (category,account_id) WHERE x.category IS NOT NULL OR gl.category IS NOT NULL
			WINDOW shared AS (PARTITION BY t.account_id,CASE WHEN t.category LIKE 'PPh%' THEN 'PPh' ELSE t.category END))
		SELECT j.category,a.code,a.name,j.documents,j.base::bigint,j.amount::bigint,(j.amount-j.difference)::bigint,j.difference::bigint,ROUND(j.other)::bigint
		FROM joined j JOIN accounts a ON a.id=j.account_id ORDER BY j.category,a.code`, companyID, periodID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RecapLine
	for rows.Next() {
		var x RecapLine
		if err = rows.Scan(&x.Category, &x.AccountCode, &x.AccountName, &x.DocumentCount, &x.TaxableBase, &x.TaxAmount, &x.GLAmount, &x.Difference, &x.Other); err != nil {
			return nil, err
		}
		out = append(out, x)
	}
	return out, rows.Err()
}

// LockPeriod implements Store. Nothing can be recorded for a period that is locked, and it cannot
// be opened again: it has to be over, and every document of it recorded.
func (r *Repository) LockPeriod(ctx context.Context, companyID, periodID, actorID int64) error {
	return pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		var over bool
		// Whoever records a document of the period waits for this, or is waited for.
		err := tx.QueryRow(ctx, `SELECT ap.end_date<CURRENT_DATE FROM tax_periods tp JOIN accounting_periods ap ON ap.id=tp.accounting_period_id WHERE tp.id=$2 AND tp.company_id=$1 AND tp.status='OPEN' FOR UPDATE OF tp`, companyID, periodID).Scan(&over)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrPeriodLocked
		}
		if err != nil {
			return err
		}
		if !over {
			return ErrPeriodNotOver
		}
		var missing bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM (`+postedSources+`) p WHERE NOT EXISTS (SELECT 1 FROM tax_documents d WHERE d.source_type=p.source_type AND d.source_id=p.source_id))`, companyID, periodID).Scan(&missing); err != nil {
			return err
		}
		if missing {
			return ErrUnrecorded
		}
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM v_tax_document_status d WHERE d.company_id=$1 AND d.tax_period_id=$2 AND `+waitsForNumber+`)`, companyID, periodID).Scan(&missing); err != nil {
			return err
		}
		if missing {
			return ErrNoNumber
		}
		// Money that a provider has paid out is booked on the day that it left, with the tax
		// withheld from it.
		var waiting bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM payment_settlement_results WHERE company_id=$1 AND state IN ('SETTLED','PARTIALLY_SETTLED') AND NOT effect_applied
			AND COALESCE((payload->>'settled_at')::timestamptz,recorded_at)::date<=(SELECT ap.end_date FROM tax_periods tp JOIN accounting_periods ap ON ap.id=tp.accounting_period_id WHERE tp.id=$2))`, companyID, periodID).Scan(&waiting); err != nil {
			return err
		}
		if waiting {
			return ErrUnsettled
		}
		_, err = tx.Exec(ctx, `UPDATE tax_periods SET status='LOCKED',locked_by=$2,locked_at=NOW() WHERE id=$1`, periodID, actorID)
		return err
	})
}

func (r *Repository) LoadExport(ctx context.Context, companyID, periodID int64, kind string) (ExportSchema, []ExportRecord, error) {
	var s ExportSchema
	err := r.pool.QueryRow(ctx, `SELECT id,export_kind,version_code,media_type,schema_body,official_source_url,official_checksum,effective_from,xml_declaration,include_sign_element FROM tax_export_schemas WHERE export_kind=$3 AND reviewed_at IS NOT NULL AND effective_from<=(SELECT end_date FROM accounting_periods ap JOIN tax_periods tp ON tp.accounting_period_id=ap.id WHERE tp.id=$2 AND tp.company_id=$1) AND (effective_to IS NULL OR effective_to>=(SELECT end_date FROM accounting_periods ap JOIN tax_periods tp ON tp.accounting_period_id=ap.id WHERE tp.id=$2 AND tp.company_id=$1)) ORDER BY effective_from DESC LIMIT 1`, companyID, periodID, kind).Scan(&s.ID, &s.Kind, &s.Version, &s.MediaType, &s.Body, &s.OfficialSourceURL, &s.OfficialChecksum, &s.EffectiveFrom, &s.XMLDeclaration, &s.IncludeSignElement)
	if errors.Is(err, pgx.ErrNoRows) {
		return s, nil, ErrConfiguration
	}
	if err != nil {
		return s, nil, err
	}
	rows, err := r.pool.Query(ctx, `SELECT COALESCE(tax_number,''),source_number,counterparty_name,counterparty_tax_id,issue_date,ROUND(taxable_base)::bigint,ROUND(vat_amount)::bigint,sign FROM v_tax_document_status WHERE company_id=$1 AND tax_period_id=$2 AND direction='OUTPUT' AND status='ISSUED' AND source_type NOT IN ('POS_TICKET','POS_REFUND') ORDER BY issue_date,id`, companyID, periodID)
	if err != nil {
		return s, nil, err
	}
	defer rows.Close()
	var records []ExportRecord
	for rows.Next() {
		var x ExportRecord
		if err = rows.Scan(&x.TaxNumber, &x.DocumentNumber, &x.CounterpartyName, &x.CounterpartyTaxID, &x.IssueDate, &x.TaxableBase, &x.TaxAmount, &x.Sign); err != nil {
			return s, nil, err
		}
		records = append(records, x)
	}
	return s, records, rows.Err()
}

func (r *Repository) RecordExport(ctx context.Context, companyID, periodID, schemaID int64, hash string, count int, base, amount Money, actorID int64) (int64, error) {
	_, err := r.pool.Exec(ctx, `INSERT INTO tax_exports(company_id,tax_period_id,schema_id,content_hash,record_count,taxable_base,tax_amount,generated_by) VALUES($1,$2,$3,$4,$5,$6,$7,$8) ON CONFLICT(company_id,tax_period_id,schema_id,content_hash) DO NOTHING`, companyID, periodID, schemaID, hash, count, base, amount, actorID)
	if err != nil {
		return 0, err
	}
	var id int64
	err = r.pool.QueryRow(ctx, `SELECT id FROM tax_exports WHERE company_id=$1 AND tax_period_id=$2 AND schema_id=$3 AND content_hash=$4`, companyID, periodID, schemaID, hash).Scan(&id)
	return id, err
}

func (r *Repository) PendingCaptures(ctx context.Context, limit int) ([]PendingCapture, error) {
	rows, err := r.pool.Query(ctx, `WITH claimed AS (SELECT id FROM tax_capture_outbox WHERE completed_at IS NULL AND actor_id IS NOT NULL AND available_at<=NOW() ORDER BY available_at,id FOR UPDATE SKIP LOCKED LIMIT $1) UPDATE tax_capture_outbox o SET attempts=o.attempts+1,available_at=NOW()+INTERVAL '5 minutes',updated_at=NOW() FROM claimed WHERE o.id=claimed.id RETURNING o.id,o.source_type,o.source_id,o.actor_id,COALESCE(CASE o.source_type
		WHEN 'AR_INVOICE' THEN (SELECT i.company_id FROM ar_invoices i WHERE i.id=o.source_id)
		WHEN 'AR_CREDIT_NOTE' THEN (SELECT n.company_id FROM ar_credit_notes n WHERE n.id=o.source_id)
		WHEN 'AP_INVOICE' THEN (SELECT COALESCE(i.company_id,s.company_id) FROM ap_invoices i JOIN suppliers s ON s.id=i.supplier_id WHERE i.id=o.source_id)
		WHEN 'AP_DEBIT_NOTE' THEN (SELECT COALESCE(i.company_id,s.company_id) FROM ap_debit_notes n JOIN ap_invoices i ON i.id=n.ap_invoice_id JOIN suppliers s ON s.id=n.supplier_id WHERE n.id=o.source_id)
		WHEN 'AP_PAYMENT' THEN (SELECT COALESCE(p.company_id,s.company_id) FROM ap_payments p LEFT JOIN suppliers s ON s.id=p.supplier_id WHERE p.id=o.source_id)
		WHEN 'AR_ADVANCE' THEN (SELECT p.company_id FROM ar_payments p WHERE p.id=o.source_id)
		WHEN 'AP_ADVANCE' THEN (SELECT p.company_id FROM ap_payments p WHERE p.id=o.source_id)
		WHEN 'AR_ADVANCE_USE' THEN (SELECT p.company_id FROM ar_payment_allocations a JOIN ar_payments p ON p.id=a.ar_payment_id WHERE a.id=o.source_id)
		WHEN 'AP_ADVANCE_USE' THEN (SELECT p.company_id FROM ap_payment_allocations a JOIN ap_payments p ON p.id=a.ap_payment_id WHERE a.id=o.source_id)
		WHEN 'POS_TICKET' THEN (SELECT t.company_id FROM pos_tickets t WHERE t.id=o.source_id)
		WHEN 'POS_REFUND' THEN (SELECT t.company_id FROM pos_refunds f JOIN pos_tickets t ON t.id=f.ticket_id WHERE f.id=o.source_id) END,0)`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PendingCapture
	for rows.Next() {
		var item PendingCapture
		if err = rows.Scan(&item.ID, &item.SourceType, &item.SourceID, &item.ActorID, &item.CompanyID); err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}
func (r *Repository) CompleteCapture(ctx context.Context, id int64) error {
	_, err := r.pool.Exec(ctx, `UPDATE tax_capture_outbox SET completed_at=NOW(),last_error=NULL,updated_at=NOW() WHERE id=$1`, id)
	return err
}
func (r *Repository) FailCapture(ctx context.Context, id int64, cause error) error {
	_, err := r.pool.Exec(ctx, `UPDATE tax_capture_outbox SET last_error=LEFT($2,2000),available_at=NOW()+make_interval(mins => LEAST(attempts,60)::int),updated_at=NOW() WHERE id=$1`, id, cause.Error())
	return err
}
