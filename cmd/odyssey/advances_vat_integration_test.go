//go:build integration

package main

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/tax"
)

// vatSuite is an advanceSuite with VAT: accounts of its own for it, and a rate of eleven percent.
type vatSuite struct {
	*advanceSuite
	user, rate int64
	taxes      *tax.Service
}

func newVATSuite(f *httpSuite) *vatSuite {
	v := &vatSuite{advanceSuite: newAdvanceSuite(f)}
	for _, one := range []string{"1601,PPN masukan,Asset", "2301,PPN keluaran,Liability"} {
		v.bring(v.anna, "accounts", "1 0 0 0", "Code,Name,Type", one[:4]+v.x+one[4:])
		v.account[one[:4]] = f.text(`SELECT id::text FROM accounts WHERE company_id=$1 AND code=$2`, v.company, one[:4]+v.x)
	}
	v.maps(map[string]string{"AR:ar.advance": "2201", "AP:ap.advance": "1401", "AR:ar.invoice.tax": "2301", "AP:ap.invoice.tax_input": "1601"})
	v.user = f.id(`SELECT id FROM users WHERE email=$1`, f.email("carla"))
	f.taxed(v.company, v.user)
	f.exec(`UPDATE tax_account_mappings SET account_id=CASE category WHEN 'VAT_OUTPUT' THEN $2::bigint ELSE $3::bigint END WHERE company_id=$1`, v.company, v.account["2301"], v.account["1601"])
	v.rate = f.id(`INSERT INTO tax_vat_rates(rule_version_id,code,name,rate_bps,dpp_numerator,dpp_denominator) SELECT MAX(id),$1,'Umum',1200,11,12 FROM tax_rule_versions WHERE rule_kind='VAT' RETURNING id`, "R"+f.suffix)
	v.taxes = tax.NewService(tax.NewRepository(f.pool), nil)
	return v
}

// recorded are the tax documents of advances and of the invoices of a side, as base, VAT and sign; and it asks that the
// ledger has the same tax as the records.
func (v *vatSuite) recorded(s side) string {
	v.t.Helper()
	_ = v.taxes.ProcessPending(v.t.Context(), 1000) // the companies of other suites cannot record theirs
	missing, err := v.taxes.Outstanding(v.t.Context(), v.company)
	require.NoError(v.t, err)
	require.Empty(v.t, missing)
	period := v.id(`SELECT COALESCE(MAX(t.id),0) FROM tax_periods t JOIN accounting_periods p ON p.id=t.accounting_period_id WHERE t.company_id=$1 AND p.end_date>=CURRENT_DATE`, v.company)
	if period == 0 {
		return "" // it comes with the first record
	}
	lines, err := v.taxes.Recap(v.t.Context(), v.company, period)
	require.NoError(v.t, err)
	for _, line := range lines {
		require.Zero(v.t, line.Difference, "%+v", line)
	}
	return v.text(`SELECT COALESCE(STRING_AGG(SUBSTRING(source_type FROM 4)||' '||ROUND(taxable_base*sign)||' '||ROUND(vat_amount*sign),', ' ORDER BY id),'') FROM tax_documents WHERE company_id=$1 AND source_type LIKE $2`, v.company, strings.ToUpper(s.name)+"\\_%")
}

// taxedBill is a draft with eleven percent.
func (v *vatSuite) taxedBill(s side, net, vat, total string) string {
	v.t.Helper()
	if s.name == "ar" {
		v.does(v.carla, "/finance/ar/invoices", url.Values{"customer_id": {v.customer}, "number": {v.text(`SELECT 'P-'||COUNT(*)||$2 FROM ar_invoices WHERE company_id=$1`, v.company, v.x)}, "subtotal": {net}, "tax_amount": {vat}, "total": {total}, "due_date": {v.today}, "currency": {"IDR"}})
		return "/finance/ar/invoices/" + v.text(`SELECT MAX(id)::text FROM ar_invoices WHERE company_id=$1`, v.company)
	}
	id := v.id(`INSERT INTO ap_invoices(number,supplier_id,company_id,currency,subtotal,tax_amount,total,status,due_at) VALUES('BILL-'||nextval('ap_invoices_id_seq')||$1,$2::bigint,$3,'IDR',$4::numeric,$5::numeric,$6::numeric,'DRAFT',NOW()) RETURNING id`, v.x, v.supplier, v.company, net, vat, total)
	v.exec(`INSERT INTO ap_matching_runs(ap_invoice_id,status,invoice_total,action_recommended) SELECT id,'MATCHED',total,'POST' FROM ap_invoices WHERE id=$1`, id)
	return fmt.Sprintf("/finance/ap/invoices/%d", id)
}

// TestVATOfAdvances: an advance has VAT from the day that the company says, invoices give it back as they use it, and what is
// paid back or reversed takes it along. The recap of the tax agrees with the ledger throughout.
func TestVATOfAdvances(t *testing.T) {
	v := newVATSuite(newHTTPSuite(t))
	rate := fmt.Sprint(v.rate)
	for _, s := range bothSides {
		t.Run(s.name, func(t *testing.T) {
			list, vatAccount := "/finance/"+s.name+"/advances", map[string]string{"ar": "2301", "ap": "1601"}[s.name]
			// on is the account of VAT and that of advances, as they grow on this side.
			on := func() string {
				sign := map[string]string{"ar": "-1", "ap": "1"}[s.name]
				return v.text(`SELECT TRIM_SCALE($1::numeric*$3::numeric)||' '||TRIM_SCALE($2::numeric*$3::numeric)`, v.on(vatAccount), v.on(s.advances), sign)
			}

			// Off, nobody is asked, and nobody can.
			require.NotContains(t, v.page(v.carla, list+"/new", http.StatusOK), "vat_rate")
			v.refuses(v.carla, list, v.advance(s, "1110000", "", "vat_rate", rate), "records no VAT on advances of that day")
			from := url.Values{"revalued": {"no"}, "customer_vat_from": {""}, "supplier_vat_from": {""}}
			from.Set(map[string]string{"ar": "customer_vat_from", "ap": "supplier_vat_from"}[s.name], v.today)
			v.does(v.anna, "/accounting/advances", from)
			require.Contains(t, v.page(v.carla, list+"/new", http.StatusOK), "Umum (11%)")
			v.refuses(v.carla, list, v.advance(s, "1110000", ""), "Choose the VAT rate")
			v.refuses(v.carla, list, v.advance(s, "1110000", "", "vat_rate", "999999"), "Choose the VAT rate")
			if s.name == "ap" {
				v.refuses(v.carla, list, v.advance(s, "1110000", "", "vat_rate", rate), "Enter the number of the tax invoice")
			}
			advance := v.records(s, v.advance(s, "1110000", "", "vat_rate", rate, "tax_number", "010.1"))
			require.Equal(t, "110000 1000000", on())
			require.Equal(t, "ADVANCE 1000000 110000", v.recorded(s))
			require.Contains(t, v.page(v.carla, advance, http.StatusOK), "110.000")
			require.Equal(t, "0 open, 1000000 in advance", v.agrees(s))

			// The invoice uses it as it is posted, because somebody has said so on the draft.
			invoice := v.taxedBill(s, "3000000", "330000", "3330000")
			plan := func(advance, invoice, amount string) string {
				v.read(v.carla)
				_, page := v.carla.tell(advance+"/plans", url.Values{"invoice_id": {idOf(invoice)}, "amount": {amount}})
				return page
			}
			require.Contains(t, plan(advance, invoice, "1110000.01"), "More than is left")
			require.Contains(t, plan(advance, invoice, "555000"), "The advance is used when this invoice is posted")
			require.Contains(t, plan(advance, invoice, "1110000"), advance+"/plans/"+idOf(invoice)+"/remove", "in the place of the first plan")
			require.Equal(t, "110000 1000000", on(), "nothing has happened yet")

			// Another draft wants the same money: whoever is posted second stays in draft.
			late := v.taxedBill(s, "1000000", "110000", "1110000")
			plan(advance, late, "600000")
			v.read(v.carla)
			v.carla.do(http.MethodPost, invoice+"/post", nil, nil)
			require.Equal(t, "POSTED 2220000", v.text(`SELECT status||' '||TRIM_SCALE(balance) FROM invoice_balances WHERE side=$1 AND id=$2::bigint`, s.name, idOf(invoice)))
			require.Equal(t, "330000 0", on(), "330,000 of the invoice, and 110,000 of the advance went back")
			require.ElementsMatch(t, []string{"ADVANCE 1000000 110000", "INVOICE 3000000 330000", "ADVANCE_USE -1000000 -110000"}, strings.Split(v.recorded(s), ", "))
			v.read(v.carla)
			_, said := v.carla.tell(late+"/post", nil)
			require.Contains(t, said, "An advance that was planned for this invoice cannot be used like that any more")
			require.Equal(t, "DRAFT", v.status(late))
			require.Equal(t, "2220000 open, 0 in advance", v.agrees(s))
			v.does(v.carla, advance+"/plans/"+idOf(late)+"/remove", nil)

			// Its tax invoice has a number by now, so a taxed advance comes too late; one without VAT does not.
			second, plain := v.records(s, v.advance(s, "222000", "", "vat_rate", rate, "tax_number", "010.2")), v.records(s, v.advance(s, "20000", "", "vat_rate", "0"))
			use := func(invoice, amount string) url.Values {
				return url.Values{"invoice_id": {idOf(invoice)}, "amount": {amount}}
			}
			v.does(v.carla, plain+"/settle", use(invoice, "20000"))
			if s.name == "ar" {
				v.refuses(v.carla, second+"/settle", use(invoice, "111000"), "Advances with VAT are planned on the draft")
				v.exec(`UPDATE company_tax_identities SET coretax_numbers=TRUE WHERE company_id=$1`, v.company)
				invoice = v.taxedBill(s, "1000000", "110000", "1110000")
				v.carla.do(http.MethodPost, invoice+"/post", nil, nil)
				v.recorded(s)
			}
			before := on()

			// A third of it, rounded, and what is left; taken back; and an invoice without VAT gives none back.
			v.does(v.carla, second+"/settle", use(invoice, "74000"))
			v.does(v.carla, second+"/settle", use(invoice, "100000"))
			v.does(v.carla, second+"/settle", use(invoice, "48000"))
			require.Equal(t, "0", v.free(second))
			v.recorded(s)
			require.Equal(t, "7333 9910 4757", v.text(`SELECT STRING_AGG(TRIM_SCALE(vat_base)::text,' ' ORDER BY id) FROM `+s.name+`_payment_allocations WHERE `+s.name+`_payment_id=$1::bigint`, idOf(second)))
			v.does(v.carla, second+"/invoices/"+idOf(invoice)+"/release", url.Values{"note": {"x"}})
			require.Equal(t, before, on())
			v.recorded(s)
			v.agrees(s)
			untaxed := v.billed(s, "100000", "")
			v.refuses(v.carla, second+"/settle", use(untaxed, "10000"), "less VAT than that part of the advance")

			// Half of it is paid back, that was a mistake, and the payment is reversed.
			v.does(v.carla, second+"/refund", url.Values{"amount": {"111000"}, "day": {v.today}, "note": {"x"}})
			require.Equal(t, "11000", v.text(`SELECT TRIM_SCALE(vat)::text FROM payment_credits WHERE side=$1 AND id=$2::bigint`, s.name, idOf(second)))
			require.Contains(t, v.recorded(s), "ADVANCE -100000 -11000")
			refund := v.text(`SELECT id::text FROM `+s.name+`_payments WHERE refunds_id=$1::bigint`, idOf(second))
			v.does(v.carla, second+"/refunds/"+refund+"/reverse", url.Values{"note": {"x"}})
			require.Equal(t, before, on())
			v.does(v.carla, "/finance/"+s.name+"/payment-reversals/"+idOf(second), url.Values{"day": {v.today}, "reason": {"x"}})
			require.Contains(t, v.recorded(s), "ADVANCE -200000 -22000", "all of it went back")
			require.Equal(t, "0", v.on(s.advances))
			v.agrees(s)
			// The tax page cannot cancel a record that the ledger would keep.
			document := v.id(`SELECT id FROM tax_documents WHERE company_id=$1 AND source_type=$2 LIMIT 1`, v.company, strings.ToUpper(s.name)+"_ADVANCE")
			require.ErrorIs(t, v.taxes.Cancel(t.Context(), v.company, document, v.user, "x"), tax.ErrOfAdvance)
			other := v.id(`SELECT MIN(id) FROM tax_documents WHERE company_id=$1 AND source_type=$2`, v.company, strings.ToUpper(s.name)+"_INVOICE")
			require.ErrorIs(t, v.taxes.Replace(t.Context(), v.company, document, other, v.user, "x"), tax.ErrOfAdvance)
			require.ErrorIs(t, v.taxes.Replace(t.Context(), v.company, other, document, v.user, "x"), tax.ErrOfAdvance)
			require.Contains(t, v.page(v.carla, "/tax", http.StatusOK), "Change it at the advance")
		})
	}

	// A month whose tax is locked takes no VAT.
	july := v.id(`INSERT INTO tax_periods(company_id,accounting_period_id,status,locked_at) SELECT $1,id,'LOCKED',NOW() FROM accounting_periods WHERE company_id=$1 AND start_date='2025-07-01' RETURNING id`, v.company)
	v.does(v.anna, "/accounting/advances", url.Values{"revalued": {"no"}, "customer_vat_from": {"2025-01-01"}, "supplier_vat_from": {""}})
	v.refuses(v.carla, "/finance/ar/advances", v.advance(bothSides[0], "111000", "", "vat_rate", rate, "day", "2025-07-10"), "")
	v.exec(`UPDATE tax_periods SET status='OPEN',locked_at=NULL WHERE id=$1`, july)
	v.records(bothSides[0], v.advance(bothSides[0], "111000", "", "vat_rate", rate, "day", "2025-07-10"))
	require.Contains(t, v.books("2025-07-31"), "2301 -11000")
	paid := "/finance/ar/advances/" + v.text(`SELECT MAX(id)::text FROM ar_payments WHERE company_id=$1`, v.company)
	v.exec(`UPDATE tax_periods SET status='LOCKED',locked_at=NOW() WHERE id=$1`, july)
	back := url.Values{"amount": {"111000"}, "day": {"2025-07-20"}, "note": {"x"}, "reason": {"x"}}
	v.refuses(v.carla, paid+"/refund", back, "")
	v.refuses(v.carla, "/finance/ar/payment-reversals/"+idOf(paid), back, "")
	require.Equal(t, "111000", v.free(paid))
	v.exec(`UPDATE tax_periods SET status='OPEN',locked_at=NULL WHERE id=$1`, july)
	v.does(v.carla, "/finance/ar/payment-reversals/"+idOf(paid), back)
	require.NotContains(t, v.books("2025-07-31"), "2301")
}

// TestVATOfAdvancesElsewhere: a customer owes less by all that was paid, with VAT; and VAT is worth in rupiah what it was
// when the money came, whatever the rest is worth now.
func TestVATOfAdvancesElsewhere(t *testing.T) {
	v := newVATSuite(newHTTPSuite(t))
	ar := bothSides[0]
	v.does(v.anna, "/accounting/advances", url.Values{"revalued": {"yes"}, "customer_vat_from": {"2025-01-01"}, "supplier_vat_from": {""}})
	v.exec(`UPDATE customers SET credit_limit=1456000 WHERE id=$1::bigint`, v.customer)
	v.billed(ar, "900000", "")
	advance := v.records(ar, v.advance(ar, "444000", "", "vat_rate", fmt.Sprint(v.rate)))
	require.True(t, v.fits(), "900,000 less 444,000 and a million")
	v.does(v.carla, advance+"/refund", url.Values{"amount": {"1"}, "day": {v.today}, "note": {"x"}})
	require.False(t, v.fits(), "one rupiah was paid back")

	v.exec(`INSERT INTO fx_daily_rates(base_currency,quote_currency,rate_date,rate,source,fetched_at) VALUES('IDR','USD','2025-07-10',16500,'MANUAL',NOW()),('IDR','USD','2025-07-31',16400,'MANUAL',NOW()) ON CONFLICT DO NOTHING`)
	t.Cleanup(func() { // other suites use the rates, and step back over the migrations of revaluations
		v.exec(`DELETE FROM fx_daily_rates WHERE rate_date IN ('2025-07-10','2025-07-31')`)
		v.exec(`DELETE FROM fx_revaluation_lines WHERE kind IN ('AR_ADVANCE','AP_ADVANCE') AND run_id IN (SELECT id FROM fx_revaluation_runs WHERE company_id=$1)`, v.company)
	})
	v.records(ar, v.advance(ar, "111", "", "currency", "USD", "day", "2025-07-10", "vat_rate", fmt.Sprint(v.rate)))
	require.Contains(t, v.books("2025-07-31"), "2201 -1650000, 2301 -181500")
	v.does(v.anna, "/accounting/revaluations", url.Values{"period_id": {v.text(`SELECT ledger_period_of($1,'2025-07-31')::text`, v.company)}})
	require.Contains(t, v.books("2025-07-31"), "2201 -1640000, 2301 -181500")
}

// TestVATAndTaxWithheldWithOneUse: the invoice is settled with the money and with what is withheld, and only the money was in
// the advance and gives VAT back.
func TestVATAndTaxWithheldWithOneUse(t *testing.T) {
	m := newMoneyAround(t, "ap", "IDR")
	m.advances()
	m.vatOnAdvances()
	payment := m.advance("1110000")
	invoice := m.post("500000", m.kind) // and 55,000 of VAT, less 10,000 that is withheld
	require.True(t, m.does(m.where(payment)+"/settle", url.Values{"invoice_id": {fmt.Sprint(invoice)}, "amount": {"545000"}}))
	require.Equal(t, "PAID", m.text(`SELECT status::text FROM ap_invoices WHERE id=$1`, invoice))
	require.Equal(t, "565000.00", m.open(payment))
	m.exact("used")
	m.taxAgrees()
	require.Equal(t, "490991 54009 545000", m.text(`SELECT CONCAT_WS(' ',ROUND(taxable_base),ROUND(vat_amount),ROUND(gross_amount)) FROM tax_documents WHERE company_id=$1 AND source_type='AP_ADVANCE_USE'`, m.company))
}

// TestCoretaxHasAdvancesByHand: an advance waits for a number of its own, and an invoice that has used one with VAT is in no
// file; both are entered in Coretax itself, and their numbers come back like others.
func TestCoretaxHasAdvancesByHand(t *testing.T) {
	v := newVATSuite(newHTTPSuite(t))
	ar := bothSides[0]
	v.exec(`UPDATE company_tax_identities SET npwp='9876543210987654',nitku='9876543210987654000000',coretax_numbers=TRUE WHERE company_id=$1`, v.company)
	v.does(v.anna, "/accounting/advances", url.Values{"revalued": {"no"}, "customer_vat_from": {v.today}, "supplier_vat_from": {""}})
	advance := v.records(ar, v.advance(ar, "1110000", "", "vat_rate", fmt.Sprint(v.rate)))
	invoice := v.taxedBill(ar, "3000000", "330000", "3330000")
	v.does(v.carla, advance+"/plans", url.Values{"invoice_id": {idOf(invoice)}, "amount": {"1110000"}})
	v.carla.do(http.MethodPost, invoice+"/post", nil, nil)
	v.recorded(ar)
	v.read(v.carla)
	page := v.page(v.carla, "/tax/coretax", http.StatusOK)
	number := v.text(`SELECT number FROM ar_payments WHERE id=$1::bigint`, idOf(advance))
	require.Contains(t, page, "Advances of customers")
	require.Contains(t, page, number)
	require.Contains(t, page, "It uses advances with VAT of 110000; enter its tax invoice for the rest in Coretax itself")
	period := v.text(`SELECT t.id::text FROM tax_periods t JOIN accounting_periods p ON p.id=t.accounting_period_id WHERE t.company_id=$1 AND p.end_date>=CURRENT_DATE`, v.company)
	_, said := v.carla.tell("/tax/coretax/numbers", url.Values{"period_id": {period}, "numbers": {number + " 04002600000000001\n" + v.text(`SELECT number FROM ar_invoices WHERE id=$1::bigint`, idOf(invoice)) + " 04002600000000002"}})
	require.NotContains(t, said, "Line 1")
	require.Equal(t, "04002600000000001 04002600000000002", v.text(`SELECT STRING_AGG(tax_number,' ' ORDER BY tax_number) FROM v_tax_document_status WHERE company_id=$1 AND tax_number IS NOT NULL`, v.company))
	require.Equal(t, "04002600000000002", v.text(`SELECT faktur_number FROM ar_invoices WHERE id=$1::bigint`, idOf(invoice)))
	require.NotContains(t, v.page(v.carla, "/tax/coretax", http.StatusOK), number)

	// Whoever uses an advance while the tax invoice is written waits, and is told that it is too late.
	second, late := v.records(ar, v.advance(ar, "111000", "", "vat_rate", fmt.Sprint(v.rate))), v.taxedBill(ar, "1000000", "110000", "1110000")
	v.carla.do(http.MethodPost, late+"/post", nil, nil)
	v.recorded(ar)
	v.read(v.carla)
	written := v.hold(`WITH held AS (SELECT id FROM tax_periods WHERE id=$1::bigint FOR UPDATE) INSERT INTO tax_document_numbers(tax_document_id,number,entered_by)
		SELECT d.id,'04002600000000003',$3 FROM tax_documents d JOIN held h ON h.id=d.tax_period_id WHERE d.source_type='AR_INVOICE' AND d.source_id=$2::bigint`, period, idOf(late), v.user)
	answer := ask(v.carla, second+"/settle", url.Values{"invoice_id": {idOf(late)}, "amount": {"111000"}})
	v.waitForLocks(1)
	written()
	require.Contains(t, <-answer, "Advances with VAT are planned on the draft")
}
