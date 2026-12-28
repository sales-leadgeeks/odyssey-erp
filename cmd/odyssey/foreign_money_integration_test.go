//go:build integration

package main

import (
	"context"
	"fmt"
	"math/rand"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/accounting/journals"
	"github.com/odyssey-erp/odyssey-erp/internal/accounting/mappings"
	"github.com/odyssey-erp/odyssey-erp/internal/accounting/periods"
	"github.com/odyssey-erp/odyssey-erp/internal/aging"
	"github.com/odyssey-erp/odyssey-erp/internal/finance/credits"
	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/integration"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/tax"
)

// moneyAround does things with money of a customer or a supplier over HTTP, each on a rate of its own.
type moneyAround struct {
	*withheld
	side     string
	currency string
	customer int64
	rate     float64
	bank     int64 // a bank account in the currency, which every second payment and refund names
	ledgered int64 // its account in the ledger
	named    int
	advanced int64 // the account of advances, once there is one
	vat      int64 // the rate that invoices and advances can have, once there is one
	turn     int   // every second advance has it
}

// vatOnAdvances gives invoices eleven percent, and lets advances have it. The tax office gives the numbers.
func (m *moneyAround) vatOnAdvances() {
	m.taxed(m.company, m.user)
	m.exec(`UPDATE suppliers SET tax_id='0123456789012345' WHERE id=$1`, m.supplier)
	m.exec(`UPDATE company_tax_identities SET coretax_numbers=TRUE WHERE company_id=$1`, m.company)
	m.exec(`UPDATE tax_account_mappings SET account_id=CASE category WHEN 'VAT_OUTPUT' THEN $2::bigint ELSE $3::bigint END WHERE company_id=$1 AND category IN ('VAT_OUTPUT','VAT_INPUT')`, m.company, m.ledger["TAX"], m.ledger["VATIN"])
	m.vat = m.id(`INSERT INTO tax_vat_rates(rule_version_id,code,name,rate_bps,dpp_numerator,dpp_denominator) SELECT MAX(id),$1,'Eleven of twelve',1200,11,12 FROM tax_rule_versions WHERE rule_kind='VAT' RETURNING id`, "R"+m.suffix)
	require.True(m.t, m.does("/accounting/advances", url.Values{"revalued": {"no"}, "customer_vat_from": {"2020-01-01"}, "supplier_vat_from": {"2020-01-01"}}))
}

// taxAgrees records what is left to record, and compares the recap of the month with the ledger. Tax is in whole rupiah.
func (m *moneyAround) taxAgrees() {
	m.t.Helper()
	service := tax.NewService(tax.NewRepository(m.pool), nil)
	_ = service.ProcessPending(m.t.Context(), 1000) // the companies of other suites cannot record theirs
	missing, err := service.Outstanding(m.t.Context(), m.company)
	require.NoError(m.t, err)
	require.Empty(m.t, missing)
	period := m.id(`SELECT t.id FROM tax_periods t JOIN accounting_periods p ON p.id=t.accounting_period_id WHERE t.company_id=$1 AND p.end_date>=CURRENT_DATE`, m.company)
	require.NoError(m.t, service.BuildPeriod(m.t.Context(), m.company, period, m.user))
	lines, err := service.Recap(m.t.Context(), m.company, period)
	require.NoError(m.t, err)
	require.NotEmpty(m.t, lines)
	for _, line := range lines {
		require.Zero(m.t, line.Difference, "%+v", line)
		require.Zero(m.t, line.Other, "%+v", line)
	}
	if m.currency != "IDR" { // cents, and rates of other days
		return
	}
	// The records of an advance, with VAT, are together what nobody has used of it.
	require.Equal(m.t, "", m.text(`SELECT COALESCE(STRING_AGG(u.payment_id||': '||u.amount||' and '||d.recorded,', '),'') FROM unused_money(CURRENT_DATE) u
		JOIN `+m.side+`_payments p ON p.id=u.payment_id AND p.vat_base<>0
		CROSS JOIN LATERAL (SELECT COALESCE(SUM(d.gross_amount*d.sign),0) AS recorded FROM `+m.side+`_payments r LEFT JOIN `+m.side+`_payment_allocations a ON a.`+m.side+`_payment_id=r.id
			JOIN tax_documents d ON d.source_type=UPPER($2)||'_ADVANCE_USE' AND d.source_id=a.id WHERE COALESCE(r.refunds_id,r.reverses_id,r.id)=p.id) x
		CROSS JOIN LATERAL (SELECT x.recorded+COALESCE(SUM(d.gross_amount*d.sign),0) AS recorded FROM `+m.side+`_payments r JOIN tax_documents d ON d.source_type=UPPER($2)||'_ADVANCE' AND d.source_id=r.id WHERE COALESCE(r.refunds_id,r.reverses_id,r.id)=p.id) d
		WHERE u.side=$2 AND u.company_id=$1 AND u.amount<>d.recorded`, m.company, m.side))
}

// advances chooses an account for advances.
func (m *moneyAround) advances() {
	module, kind := "AR", "LIABILITY"
	if m.side == "ap" {
		module, kind = "AP", "ASSET"
	}
	m.advanced = m.id(`INSERT INTO accounts(code,name,type,company_id) VALUES($1,'Advances',$2::account_type,$3) RETURNING id`, "A"+m.side+m.suffix[8:], kind, m.company)
	m.exec(`INSERT INTO account_mappings(module,key,account_id,company_id) VALUES($1,$2,$3,$4)`, module, m.side+".advance", m.advanced, m.company)
	m.t.Cleanup(func() { m.exec(`DELETE FROM account_mappings WHERE company_id=$1`, m.company) })
}

// advance records money without an invoice.
func (m *moneyAround) advance(amount string) int64 {
	m.t.Helper()
	before := m.id(`SELECT COALESCE(MAX(id),0) FROM ` + m.side + `_payments`)
	form := url.Values{"customer_id": {fmt.Sprint(m.customer)}, "supplier_id": {fmt.Sprint(m.supplier)}, "amount": {amount}, "currency": {m.currency}, "method": {"TRANSFER"}}
	if m.vat != 0 {
		form.Set("vat_rate", "0")
		if m.turn++; m.turn%2 == 1 {
			form.Set("vat_rate", fmt.Sprint(m.vat))
			form.Set("tax_number", fmt.Sprint("010.", before))
		}
	}
	m.does("/finance/"+m.side+"/advances", form)
	if id := m.id(`SELECT COALESCE(MAX(id),0) FROM ` + m.side + `_payments`); id != before {
		return id
	}
	return 0
}

// where is the page of the money of a payment.
func (m *moneyAround) where(payment int64) string {
	kind := m.text(`SELECT CASE WHEN advance_account_id IS NULL THEN 'credits' ELSE 'advances' END FROM payment_credits WHERE side=$1 AND id=$2`, m.side, payment)
	return fmt.Sprintf("/finance/%s/%s/%d", m.side, kind, payment)
}

// banks opens a bank account.
func (m *moneyAround) banks() {
	m.ledgered = m.id(`INSERT INTO accounts(code,name,type) VALUES($1,'Suite','ASSET') RETURNING id`, "B"+m.currency+m.suffix[8:])
	m.bank = m.id(`INSERT INTO bank_accounts(company_id,name,account_number,currency,gl_account_id) VALUES($1,'Suite',$2,$3,$4) RETURNING id`, m.company, m.suffix, m.currency, m.ledgered)
}

func (m *moneyAround) rated(rate float64) {
	m.t.Helper()
	m.rate = rate
	m.exec(`DELETE FROM fx_daily_rates WHERE quote_currency='USD'`)
	m.exec(`INSERT INTO fx_daily_rates(base_currency,quote_currency,rate_date,rate,source,fetched_at) VALUES('IDR','USD',CURRENT_DATE,$1::numeric,'MANUAL',NOW())`, fmt.Sprintf("%.2f", rate))
}

// does reports whether the program did it, by the page after it.
func (m *moneyAround) does(path string, form url.Values) bool {
	m.t.Helper()
	if m.bank != 0 && (strings.HasSuffix(path, "/payments") || strings.HasSuffix(path, "/advances") || strings.HasSuffix(path, "/refund")) {
		if m.named++; m.named%2 == 0 {
			form.Set("bank_account_id", fmt.Sprint(m.bank))
		}
	}
	w := m.clerk.do(http.MethodPost, path, form, nil)
	require.Less(m.t, w.Code, 500, path)
	return w.Code == http.StatusSeeOther
}

func (m *moneyAround) post(net string, kind int64) int64 {
	m.t.Helper()
	vat := "0"
	if m.vat != 0 {
		vat = m.text(`SELECT ROUND($1::numeric*0.11,CASE $2 WHEN 'IDR' THEN 0 ELSE 2 END)::text`, net, m.currency)
	}
	if m.side == "ap" {
		id := m.draft(m.currency, net, vat, kind)
		m.does(fmt.Sprintf("/finance/ap/invoices/%d/post", id), nil)
		return id
	}
	id := m.id(`INSERT INTO ar_invoices(number,customer_id,currency,subtotal,tax_amount,total,status,due_at,created_by) VALUES('INV-'||nextval('ar_invoices_id_seq')||$1,$2,$3,$4::numeric,$6::numeric,$4::numeric+$6::numeric,'DRAFT',NOW(),$5) RETURNING id`, m.suffix, m.customer, m.currency, net, m.user, vat)
	m.does(fmt.Sprintf("/finance/ar/invoices/%d/post", id), nil)
	return id
}

func (m *moneyAround) paid(invoice int64, amount, allocated string) int64 {
	m.t.Helper()
	before := m.id(`SELECT COALESCE(MAX(id),0) FROM ` + m.side + `_payments`)
	m.does("/finance/"+m.side+"/payments", url.Values{"supplier_id": {fmt.Sprint(m.supplier)}, "amount": {amount}, "paid_at": {time.Now().Format(time.DateOnly)}, "method": {"TRANSFER"}, m.side + "_invoice_id": {fmt.Sprint(invoice)}, "allocation_amount": {allocated}, "currency": {m.currency}})
	if id := m.id(`SELECT COALESCE(MAX(id),0) FROM ` + m.side + `_payments`); id != before {
		return id
	}
	return 0
}

func (m *moneyAround) credited(invoice int64, amount string) bool {
	m.t.Helper()
	table, columns, page := "ar_credit_notes", "customer_id,ar_invoice_id", "credit-notes"
	party := m.customer
	if m.side == "ap" {
		table, columns, page, party = "ap_debit_notes", "supplier_id,ap_invoice_id", "debit-notes", m.supplier
	}
	id := m.id(`INSERT INTO `+table+`(number,`+columns+`,currency,reason,subtotal,total,status,created_by) VALUES('N-'||nextval('`+table+`_id_seq')||$1,$2,$3,$4,'x',$5::numeric,$5::numeric,'DRAFT',$6) RETURNING id`, m.suffix, party, invoice, m.currency, amount, m.user)
	m.does(fmt.Sprintf("/finance/%s/%s/%d/post", m.side, page, id), nil)
	return m.text(`SELECT status::text FROM `+table+` WHERE id=$1`, id) == "POSTED"
}

func (m *moneyAround) open(payment int64) string {
	return m.text(`SELECT COALESCE((SELECT open::numeric(18,2)::text FROM payment_credits WHERE side=$2 AND id=$1),'-')`, payment, m.side)
}

// exact compares the ledger with the invoices, each at its rate, less the unused money, each payment at its own; and the
// account of the tax with the tax ledger.
func (m *moneyAround) exact(step string) {
	m.t.Helper()
	company, notes, control := `(SELECT c.company_id FROM customers c WHERE c.id=i.customer_id)`, "ar_credit_note", "AR"
	if m.side == "ap" {
		company, notes, control = "i.company_id", "ap_debit_note", "AP"
	}
	got := m.text(`SELECT CONCAT_WS(' | ',
		(SELECT ABS(COALESCE(SUM(l.debit-l.credit),0))::numeric(18,2)||CASE WHEN COALESCE(SUM(l.debit-l.credit),0)*$4<0 THEN ' the other way' ELSE '' END FROM journal_lines l JOIN journal_entries e ON e.id=l.je_id WHERE e.company_id=$1 AND l.account_id=$2),
		(SELECT COALESCE(SUM(l.credit-l.debit),0)::numeric(18,2) FROM journal_lines l JOIN journal_entries e ON e.id=l.je_id WHERE e.company_id=$1 AND l.account_id=$3))`, m.company, m.ledger[control], m.tax, map[string]int{"ar": 1, "ap": -1}[m.side])
	want := m.text(`SELECT CONCAT_WS(' | ',(SELECT ABS(o.owed-o.unused)::numeric(18,2)||CASE WHEN o.owed<o.unused THEN ' the other way' ELSE '' END FROM (SELECT
			(SELECT COALESCE(SUM(COALESCE(i.base_amount,i.total)-COALESCE((SELECT SUM(ROUND(a.amount*COALESCE(i.fx_rate,1),2)+a.rounding) FROM `+m.side+`_payment_allocations a WHERE a.`+m.side+`_invoice_id=i.id),0)
				-COALESCE((SELECT SUM(ROUND(a.amount*i.base_amount/i.total,2)+a.rounding) FROM `+notes+`_allocations a WHERE a.`+m.side+`_invoice_id=i.id),0)),0) FROM `+m.side+`_invoices i WHERE `+company+`=$1 AND i.status IN ('POSTED','PAID')) AS owed,
			(SELECT COALESCE(SUM(ROUND(u.amount*u.rate,2)),0) FROM unused_money(CURRENT_DATE) u WHERE u.side=$2 AND u.company_id=$1 AND u.advance_account_id IS NULL) AS unused) o),
		(SELECT COALESCE(SUM(tax_amount*sign),0)::numeric(18,2) FROM tax_ledger_entries WHERE company_id=$1 AND category='PPh23'))`, m.company, m.side)
	require.Equal(m.t, want, got, step)
	require.Equal(m.t, "0", m.text(`SELECT COUNT(*)::text FROM `+m.side+`_invoices i WHERE `+company+`=$1 AND i.status='PAID' AND (SELECT b.balance FROM invoice_balances b WHERE b.side=$2 AND b.id=i.id)<>0`, m.company, m.side), step+": a settled invoice is open")
	require.Equal(m.t, "0", m.text(`SELECT COUNT(*)::text FROM `+m.side+`_invoices i WHERE `+company+`=$1 AND i.status='PAID' AND i.base_amount<>COALESCE((SELECT SUM(ROUND(a.amount*COALESCE(i.fx_rate,1),2)+a.rounding) FROM `+m.side+`_payment_allocations a WHERE a.`+m.side+`_invoice_id=i.id),0)
		+COALESCE((SELECT SUM(ROUND(a.amount*i.base_amount/i.total,2)+a.rounding) FROM `+notes+`_allocations a WHERE a.`+m.side+`_invoice_id=i.id),0)`, m.company), step+": cents of a settled invoice stay in the ledger")
	require.Equal(m.t, "0", m.text(`SELECT COUNT(*)::text FROM unused_money(CURRENT_DATE) u WHERE u.side=$2 AND u.company_id=$1 AND (u.amount<0 OR u.amount<>COALESCE((SELECT k.open FROM payment_credits k WHERE k.side=u.side AND k.id=u.payment_id),0))`, m.company, m.side), step+": unused money differs")
	require.Equal(m.t, m.text(`SELECT COALESCE(SUM(ROUND(u.amount*u.rate,2)-u.vat_base),0)::numeric(18,2)::text FROM unused_money(CURRENT_DATE) u WHERE u.side=$2 AND u.company_id=$1 AND u.advance_account_id IS NOT NULL`, m.company, m.side),
		m.text(`SELECT (COALESCE(SUM(debit-credit),0)*$2)::numeric(18,2)::text FROM journal_lines WHERE account_id=$1`, m.advanced, map[string]int{"ar": -1, "ap": 1}[m.side]), step+": advances in the ledger")
	if m.bank == 0 {
		return
	}
	require.Equal(m.t, "0.00 0", m.text(`SELECT (COALESCE((SELECT SUM(CASE $2 WHEN 'ar' THEN p.amount ELSE -p.amount END) FROM `+m.side+`_payments p WHERE p.bank_account_id=$1),0)-COALESCE((SELECT SUM(amount) FROM bank_transactions WHERE bank_account_id=$1),0))::numeric(18,2)||' '||
		(SELECT COUNT(*) FROM bank_transactions WHERE bank_account_id=$1 AND (gl_journal_id IS NULL OR status<>'CLEARED'))`, m.bank, m.side), step+": movements of the bank account")
	if m.currency == "IDR" {
		require.Equal(m.t, m.text(`SELECT COALESCE(SUM(amount),0)::numeric(18,2)::text FROM bank_transactions WHERE bank_account_id=$1`, m.bank), m.text(`SELECT COALESCE(SUM(debit-credit),0)::numeric(18,2)::text FROM journal_lines WHERE account_id=$1`, m.ledgered), step+": the bank account in the ledger")
	}
}

func newMoneyAround(t *testing.T, side, currency string) *moneyAround {
	w := newWithheld(t)
	return &moneyAround{withheld: w, side: side, currency: currency, customer: w.id(`INSERT INTO customers(code,name,company_id,created_by) VALUES('FM-'||$1,'Pelanggan FM',$2,$3) RETURNING id`, w.suffix, w.company, w.user)}
}

// TestARefundIsTakenBackAfterAUse: the cents of what is free round another way once an invoice has used some of it, and
// nothing stays on the account, also not when the payment is reversed afterwards.
func TestARefundIsTakenBackAfterAUse(t *testing.T) {
	for _, side := range []string{"ar", "ap"} {
		for _, kind := range []string{"credits", "advances"} {
			t.Run(side+" "+kind, func(t *testing.T) {
				m := newMoneyAround(t, side, "USD")
				m.advances()
				m.rated(15873.21)
				for _, c := range [][2]string{{"5.17", "20.90"}, {"7.69", "39.97"}} {
					payment := int64(0)
					if kind == "advances" {
						payment = m.advance("100")
					} else {
						payment = m.paid(m.post("50", 0), "150", "50")
					}
					where := m.where(payment)
					require.Contains(t, where, kind)
					require.Equal(t, "100.00", m.open(payment))
					require.True(t, m.does(where+"/refund", url.Values{"amount": {c[0]}, "day": {time.Now().Format(time.DateOnly)}, "note": {"x"}}))
					invoice := m.post("50", 0)
					require.True(t, m.does(where+"/settle", url.Values{"invoice_id": {fmt.Sprint(invoice)}, "amount": {c[1]}}))
					m.exact("used " + c[1])
					refund := m.id(`SELECT id FROM `+side+`_payments WHERE refunds_id=$1`, payment)
					require.True(t, m.does(fmt.Sprintf("%s/refunds/%d/reverse", where, refund), url.Values{"note": {"x"}}))
					m.exact("refund of " + c[0] + " taken back")
					require.EqualValues(t, 1, m.id(`SELECT ABS(SUM(ROUND(base_amount*100)))::bigint FROM `+side+`_payments WHERE refunds_id=$1`, payment), "a cent")
					require.True(t, m.does(fmt.Sprintf("/finance/%s/payment-reversals/%d", side, payment), url.Values{"day": {time.Now().Format(time.DateOnly)}, "reason": {"x"}}))
					m.exact("reversed")
				}
			})
		}
	}
}

// TestMoneyMovesInAnyOrder: whatever is done with payments, notes and unused money, at whatever rates, the ledger has
// what the documents say.
func TestMoneyMovesInAnyOrder(t *testing.T) {
	for _, c := range []struct {
		side, currency string
		advances, vat  bool
	}{{"ar", "USD", false, false}, {"ap", "USD", false, false}, {"ap", "IDR", false, false}, {"ar", "USD", true, false}, {"ap", "USD", true, false}, {"ap", "IDR", true, false}, {"ar", "USD", true, true}, {"ap", "USD", true, true}, {"ar", "IDR", true, true}, {"ap", "IDR", true, true}} {
		name, actions := c.side+" "+c.currency, 12
		if c.advances {
			name, actions = name+" with advances", 17
		}
		if c.vat {
			name += " and VAT"
		}
		t.Run(name, func(t *testing.T) {
			m := newMoneyAround(t, c.side, c.currency)
			m.banks()
			if c.advances {
				m.advances()
			}
			if c.vat {
				m.vatOnAdvances()
			}
			kinds := []int64{0}
			if c.side == "ap" {
				kinds = []int64{0, m.kind, m.withInvoice()}
			}
			random := rand.New(rand.NewSource(7))
			amount := func(most float64) string {
				if c.currency == "IDR" {
					return fmt.Sprintf("%.0f", 1+random.Float64()*(most-1))
				}
				return fmt.Sprintf("%.2f", 0.01+random.Float64()*(most-0.01))
			}
			unit := map[string]float64{"IDR": 100000, "USD": 100}[c.currency]
			cents := func(n int) float64 {
				if c.currency == "IDR" {
					return 0
				}
				return float64(n) / 100
			}
			var invoices, payments []int64
			some := func(of []int64) int64 { return of[random.Intn(len(of))] }
			number := func(query string, args ...any) (value float64) {
				require.NoError(t, m.pool.QueryRow(t.Context(), `SELECT COALESCE((`+query+`),0)::float8`, args...).Scan(&value))
				return value
			}
			// one of what a query finds, or zero
			one := func(query string, args ...any) int64 {
				rows, err := m.pool.Query(t.Context(), query, args...)
				require.NoError(t, err)
				found, err := pgx.CollectRows(rows, pgx.RowTo[int64])
				require.NoError(t, err)
				if len(found) == 0 {
					return 0
				}
				return some(found)
			}
			done := map[string]int{}
			for i := range 170 {
				m.rated(15000 + float64(random.Intn(200000))/100)
				var what string
				var ok bool
				action := random.Intn(actions + 1)
				if len(invoices) < 2 {
					action = 0
				} else if len(payments) == 0 {
					action = 2
				}
				switch {
				case action < 2:
					what = "invoice"
					invoices, ok = append(invoices, m.post(amount(unit*3), some(kinds))), true
				case action < 6:
					what = "pay"
					invoice := some(invoices)
					due := number(`SELECT balance-COALESCE((SELECT due FROM ap_invoice_withholding w WHERE $1='ap' AND w.ap_invoice_id=$2),0) FROM invoice_balances WHERE side=$1 AND id=$2`, c.side, invoice)
					if due < 1 {
						continue
					}
					part := amount(due)
					if random.Intn(3) == 0 {
						part = fmt.Sprintf("%.2f", due) // all of it
					}
					total := part
					if random.Intn(3) == 0 { // and too much
						what = "pay too much"
						var value float64
						_, err := fmt.Sscan(part, &value)
						require.NoError(t, err)
						total = fmt.Sprintf("%.2f", value+float64(1+random.Intn(int(unit)))+cents(random.Intn(100)))
					}
					if id := m.paid(invoice, total, part); id != 0 {
						payments, ok = append(payments, id), true
					}
				case action < 8:
					what = "note"
					ok = m.credited(some(invoices), amount(unit*2))
				case action == 8:
					what = "use"
					payment := one(`SELECT id FROM payment_credits WHERE side=$1 AND company_id=$2 AND open>0 ORDER BY id`, c.side, m.company)
					invoice := one(`SELECT id FROM invoice_balances WHERE side=$1 AND company_id=$2 AND balance>=1 AND NOT tax_due AND status='POSTED' ORDER BY id`, c.side, m.company)
					most := number(`SELECT LEAST((SELECT open FROM payment_credits WHERE side=$1 AND id=$2),(SELECT balance FROM invoice_balances WHERE side=$1 AND id=$3))`, c.side, payment, invoice)
					if payment == 0 || invoice == 0 || most < 1 {
						continue
					}
					part := amount(most)
					if random.Intn(2) == 0 {
						part = fmt.Sprintf("%.2f", most)
					}
					ok = m.does(m.where(payment)+"/settle", url.Values{"invoice_id": {fmt.Sprint(invoice)}, "amount": {part}})
				case action == 9:
					what = "refund"
					payment := one(`SELECT id FROM payment_credits WHERE side=$1 AND company_id=$2 AND open>1 ORDER BY id`, c.side, m.company)
					if payment == 0 {
						continue
					}
					ok = m.does(m.where(payment)+"/refund", url.Values{"amount": {amount(number(`SELECT open FROM payment_credits WHERE side=$1 AND id=$2`, c.side, payment))}, "day": {time.Now().Format(time.DateOnly)}, "note": {"x"}})
				case action == actions: // whatever has happened to its payment since then
					what = "refund taken back"
					refund := one(`SELECT r.id FROM `+c.side+`_payments r JOIN payment_credits k ON k.side=$1 AND k.id=r.refunds_id WHERE k.company_id=$2 AND r.amount<0 AND NOT EXISTS (SELECT 1 FROM `+c.side+`_payments b WHERE b.reverses_id=r.id) ORDER BY 1`, c.side, m.company)
					if refund == 0 {
						continue
					}
					ok = m.does(fmt.Sprintf("%s/refunds/%d/reverse", m.where(m.id(`SELECT refunds_id FROM `+c.side+`_payments WHERE id=$1`, refund)), refund), url.Values{"note": {"x"}})
				case action == 10:
					what = "reverse"
					before := m.id(`SELECT COUNT(*) FROM ` + c.side + `_payments`)
					m.does(fmt.Sprintf("/finance/%s/payment-reversals/%d", c.side, one(`SELECT p.id FROM `+c.side+`_payments p WHERE p.amount>0 AND p.id=ANY($1) AND NOT EXISTS (SELECT 1 FROM `+c.side+`_payments r WHERE r.reverses_id=p.id OR r.refunds_id=p.id AND r.amount<0 AND NOT EXISTS (SELECT 1 FROM `+c.side+`_payments b WHERE b.reverses_id=r.id)) ORDER BY 1`, payments)), url.Values{"day": {time.Now().Format(time.DateOnly)}, "reason": {"x"}})
					ok = m.id(`SELECT COUNT(*) FROM `+c.side+`_payments`) > before
				case action == 12 || action == 13:
					what = "advance"
					if id := m.advance(amount(unit * 2)); id != 0 {
						payments, ok = append(payments, id), true
					}
				case action == 14 || action == 15:
					what = "use an advance"
					payment := one(`SELECT id FROM payment_credits WHERE side=$1 AND company_id=$2 AND open>0 AND advance_account_id IS NOT NULL ORDER BY id`, c.side, m.company)
					invoice := one(`SELECT id FROM invoice_balances WHERE side=$1 AND company_id=$2 AND balance>=1 AND status='POSTED' ORDER BY id`, c.side, m.company)
					most := number(`SELECT LEAST((SELECT open FROM payment_credits WHERE side=$1 AND id=$2),(SELECT b.balance-COALESCE(w.due,0) FROM invoice_balances b LEFT JOIN ap_invoice_withholding w ON b.side='ap' AND w.ap_invoice_id=b.id WHERE b.side=$1 AND b.id=$3))`, c.side, payment, invoice)
					if payment == 0 || invoice == 0 || most < 1 {
						continue
					}
					part := amount(most)
					if random.Intn(2) == 0 {
						part = fmt.Sprintf("%.2f", most)
					}
					if ok = m.does(m.where(payment)+"/settle", url.Values{"invoice_id": {fmt.Sprint(invoice)}, "amount": {part}}); ok && c.side == "ap" && m.id(`SELECT COUNT(*) FROM ap_payment_allocations WHERE ap_payment_id=$1 AND ap_invoice_id=$2 AND withheld>0`, payment, invoice) > 0 {
						done["with tax"]++
					}
				case action == 16:
					what = "take a use back"
					payment := one(`SELECT p.id FROM `+c.side+`_payments p JOIN `+c.side+`_payment_allocations a ON a.`+c.side+`_payment_id=p.id WHERE p.company_id=$1 AND p.advance_account_id IS NOT NULL AND p.reverses_id IS NULL AND NOT EXISTS (SELECT 1 FROM `+c.side+`_payments r WHERE r.reverses_id=p.id) GROUP BY p.id,a.`+c.side+`_invoice_id HAVING SUM(a.amount)>0 ORDER BY 1`, m.company)
					if payment == 0 {
						continue
					}
					invoice := one(`SELECT `+c.side+`_invoice_id FROM `+c.side+`_payment_allocations WHERE `+c.side+`_payment_id=$1 GROUP BY 1 HAVING SUM(amount)>0 ORDER BY 1`, payment)
					ok = m.does(fmt.Sprintf("%s/invoices/%d/release", m.where(payment), invoice), url.Values{"note": {"x"}})
				default:
					what = "void"
					invoice := some(invoices)
					m.does(fmt.Sprintf("/finance/%s/invoices/%d/void", c.side, invoice), url.Values{"reason": {"x"}})
					ok = m.text(`SELECT status::text FROM `+c.side+`_invoices WHERE id=$1`, invoice) == "VOID"
				}
				if ok {
					done[what]++
				}
				m.exact(fmt.Sprintf("step %d: %s %v", i, what, ok))
			}
			t.Log(done)
			whats := []string{"invoice", "pay", "pay too much", "note", "use", "refund", "refund taken back", "reverse", "void"}
			if c.advances {
				if whats = append(whats, "advance", "use an advance", "take a use back"); c.side == "ap" {
					whats = append(whats, "with tax")
				}
			}
			if c.vat {
				require.GreaterOrEqual(t, m.id(`SELECT COUNT(DISTINCT SIGN(a.vat_base)) FROM `+c.side+`_payment_allocations a JOIN `+c.side+`_payments p ON p.id=a.`+c.side+`_payment_id WHERE p.company_id=$1 AND a.vat_base<>0`, m.company), int64(2), "VAT is used and taken back")
				if c.side == "ap" {
					require.Positive(t, m.id(`SELECT COUNT(*) FROM ap_payment_allocations a JOIN ap_payments p ON p.id=a.ap_payment_id WHERE p.company_id=$1 AND a.vat_base>0 AND a.withheld>0`, m.company), "VAT is given back and tax withheld with one use")
				}
				m.taxAgrees()
			}
			for _, what := range whats {
				require.GreaterOrEqual(t, done[what], 2, "%s: %v", what, done)
			}
		})
	}
}

// TestUnusedForeignMoney: with numbers that can be followed.
func TestUnusedForeignMoney(t *testing.T) {
	for _, side := range []string{"ar", "ap"} {
		t.Run(side, func(t *testing.T) {
			m := newMoneyAround(t, side, "USD")
			control, sign := m.ledger["AR"], int64(1)
			if side == "ap" {
				control, sign = m.ledger["AP"], -1
			}
			// books are the control account, money and exchange differences, as for a customer.
			books := func() string {
				return fmt.Sprint(sign*m.balance(control), " ", sign*m.balance(m.ledger["CASH"]), " ", m.text(`SELECT COALESCE(SUM(l.debit-l.credit),0)::bigint::text FROM journal_lines l JOIN journal_entries e ON e.id=l.je_id WHERE e.company_id=$1 AND l.account_id IN (SELECT account_id FROM account_mappings WHERE module='FX' AND key LIKE 'fx.realized.%')`, m.company))
			}
			m.rated(10000)
			first := m.post("100", 0)
			m.rated(11000)
			payment := m.paid(first, "100", "100")
			require.Equal(t, fmt.Sprint("0 1100000 ", -100000*sign), books(), "a gain with a customer, a loss with a supplier")
			require.True(t, m.credited(first, "40"), "goods go back")
			require.Equal(t, "40.00", m.open(payment))
			require.Equal(t, fmt.Sprint("-440000 1100000 ", -60000*sign), books(), "at the rate at which the money came; the difference of 60 stays")

			// It is used for another invoice, and the rest goes back at the rate of that day.
			m.rated(12000)
			second := m.post("25", 0)
			require.True(t, m.does(fmt.Sprintf("/finance/%s/credits/%d/settle", side, payment), url.Values{"invoice_id": {fmt.Sprint(second)}, "amount": {"25"}}))
			require.Equal(t, "PAID", m.text(`SELECT status::text FROM `+side+`_invoices WHERE id=$1`, second))
			require.Equal(t, fmt.Sprint("-165000 1100000 ", -35000*sign), books(), "an invoice of 300,000 for 275,000")
			m.rated(13000)
			page := m.clerk.do(http.MethodGet, fmt.Sprintf("/finance/%s/credits/%d", side, payment), nil, nil).Body.String()
			require.Contains(t, page, "It is booked at the rate of its day")
			require.True(t, m.does(fmt.Sprintf("/finance/%s/credits/%d/refund", side, payment), url.Values{"amount": {"15"}, "day": {time.Now().Format(time.DateOnly)}, "note": {"x"}}))
			require.Equal(t, fmt.Sprint("0 905000 ", -5000*sign), books(), "195,000 for what was 165,000")
			m.exact("refund")
			of := aging.Receivables
			if side == "ap" {
				of = aging.Payables
			}
			open, err := of(t.Context(), m.pool, m.company, nil, shared.BusinessToday())
			require.NoError(t, err)
			require.Equal(t, aging.Buckets{}, open)

			require.Equal(t, fmt.Sprint(m.user), m.text(`SELECT string_agg(DISTINCT COALESCE(posted_by,0)::text,',') FROM journal_entries WHERE company_id=$1`, m.company), "every journal says whose it is")

			// Without a rate nothing is paid back.
			third := m.post("10", 0)
			more := m.paid(third, "20", "10")
			m.exec(`DELETE FROM fx_daily_rates WHERE quote_currency='USD'`)
			answer := m.clerk.do(http.MethodPost, fmt.Sprintf("/finance/%s/credits/%d/refund", side, more), url.Values{"amount": {"5"}, "day": {time.Now().Format(time.DateOnly)}, "note": {"x"}}, nil)
			require.Equal(t, http.StatusBadRequest, answer.Code)
			require.Contains(t, answer.Body.String(), "There is no exchange rate for this currency yet")
			m.exact("refused")
		})
	}
}

// TestRefundsWaitForNobody: with few connections, refunds in a foreign currency must not hold one while they ask for
// another. An earlier release did not record rates: such money is not used.
func TestRefundsWaitForNobody(t *testing.T) {
	m := newMoneyAround(t, "ar", "USD")
	m.rated(15000)
	config := m.pool.Config().Copy()
	config.MaxConns = 2
	pool, err := pgxpool.NewWithConfig(t.Context(), config)
	require.NoError(t, err)
	defer pool.Close()
	hooks := integration.NewHooks(journals.NewService(journals.NewRepository(pool), nil, nil), periods.NewRepository(pool), mappings.NewRepository(pool))
	service := credits.NewService(pool, hooks, fx.Resolver{Repo: fx.NewRepository(pool)})
	var money []int64
	for range 8 {
		money = append(money, m.paid(m.post("10", 0), "30", "10"))
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	for _, payment := range money {
		wg.Go(func() {
			assert.NoError(t, service.Refund(ctx, credits.Receivable, m.company, m.user, payment, "5.55", shared.BusinessToday(), "x", 0))
		})
	}
	wg.Wait()
	m.exact("refunds")
	m.exec(`UPDATE ar_payments SET fx_rate=NULL WHERE id=$1`, money[0])
	require.ErrorIs(t, service.Refund(t.Context(), credits.Receivable, m.company, m.user, money[0], "1", shared.BusinessToday(), "x", 0), credits.ErrUnrated)
	require.ErrorIs(t, service.Settle(t.Context(), credits.Receivable, m.company, m.user, money[0], m.post("10", 0), "1", ""), credits.ErrUnrated)
}
