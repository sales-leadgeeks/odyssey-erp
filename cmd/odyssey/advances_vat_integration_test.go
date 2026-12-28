//go:build integration

package main

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/tax"
)

// vatRulesOfToday is the version that a rate for today has to be of. Another suite may have written a newer one for another day.
const vatRulesOfToday = `SELECT id FROM tax_rule_versions WHERE rule_kind='VAT' AND reviewed_at IS NOT NULL AND effective_from<=CURRENT_DATE AND (effective_to IS NULL OR effective_to>=CURRENT_DATE) ORDER BY effective_from,id LIMIT 1`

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
	v.rate = f.id(`INSERT INTO tax_vat_rates(rule_version_id,code,name,rate_bps,dpp_numerator,dpp_denominator) SELECT id,$1,'Umum',1200,11,12 FROM (`+vatRulesOfToday+`) r RETURNING id`, "R"+f.suffix)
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
	rows, err := v.pool.Query(v.t.Context(), `SELECT id FROM tax_periods WHERE company_id=$1`, v.company) // they come with the first record
	require.NoError(v.t, err)
	periods, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	require.NoError(v.t, err)
	for _, period := range periods {
		lines, err := v.taxes.Recap(v.t.Context(), v.company, period)
		require.NoError(v.t, err)
		for _, line := range lines {
			require.Zero(v.t, line.Difference, "%+v", line)
		}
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
			// A plan goes with its draft.
			gone, spare := v.taxedBill(s, "1000", "110", "1110"), v.records(s, v.advance(s, "1000", "", "vat_rate", "0"))
			plan(spare, gone, "1000")
			planned := func() int64 { return v.id(`SELECT COUNT(*) FROM advance_plans WHERE company_id=$1`, v.company) }
			before := planned()
			v.carla.do(http.MethodPost, gone+"/void", url.Values{"reason": {"x"}}, nil)
			require.Equal(t, "VOID", v.status(gone))
			require.Equal(t, before-1, planned())
			v.does(v.carla, "/finance/"+s.name+"/payment-reversals/"+idOf(spare), url.Values{"day": {v.today}, "reason": {"x"}})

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
			was := on()

			// A third of it, rounded, and what is left; taken back; and an invoice without VAT gives none back.
			v.does(v.carla, second+"/settle", use(invoice, "74000"))
			v.does(v.carla, second+"/settle", use(invoice, "100000"))
			v.does(v.carla, second+"/settle", use(invoice, "48000"))
			require.Equal(t, "0", v.free(second))
			v.recorded(s)
			require.Equal(t, "7333 9910 4757", v.text(`SELECT STRING_AGG(TRIM_SCALE(vat_base)::text,' ' ORDER BY id) FROM `+s.name+`_payment_allocations WHERE `+s.name+`_payment_id=$1::bigint`, idOf(second)))
			v.does(v.carla, second+"/invoices/"+idOf(invoice)+"/release", url.Values{"note": {"x"}})
			require.Equal(t, was, on())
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
			require.Equal(t, was, on())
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

// TestLockedTaxMonthsStayAsTheyAre: a use goes back on its own day if that is after the day of the reversal, and nothing
// goes into a month whose tax is locked.
func TestLockedTaxMonthsStayAsTheyAre(t *testing.T) {
	v := newVATSuite(newHTTPSuite(t))
	v.exec(`UPDATE company_tax_identities SET coretax_numbers=TRUE WHERE company_id=$1`, v.company)
	v.does(v.anna, "/accounting/advances", url.Values{"revalued": {"no"}, "customer_vat_from": {"2025-01-01"}, "supplier_vat_from": {"2025-01-01"}})
	for _, s := range bothSides {
		advance := v.records(s, v.advance(s, "1110000", "", "vat_rate", fmt.Sprint(v.rate), "tax_number", "010.1", "day", "2025-07-10"))
		invoice := v.taxedBill(s, "1000000", "110000", "1110000")
		v.does(v.carla, advance+"/plans", url.Values{"invoice_id": {idOf(invoice)}, "amount": {"1110000"}})
		v.carla.do(http.MethodPost, invoice+"/post", nil, nil)
		require.Equal(t, "PAID", v.status(invoice))
		before := v.recorded(s)
		lock := func(status string) {
			v.exec(`UPDATE tax_periods SET status=$2,locked_at=CASE $2 WHEN 'LOCKED' THEN NOW() END WHERE company_id=$1 AND id=(SELECT tax_period_id FROM tax_documents WHERE company_id=$1 AND source_type=$3 LIMIT 1)`, v.company, status, strings.ToUpper(s.name)+"_ADVANCE_USE")
		}
		lock("LOCKED")
		back := url.Values{"day": {"2025-07-20"}, "reason": {"x"}}
		v.refuses(v.carla, "/finance/"+s.name+"/payment-reversals/"+idOf(advance), back, shared.UserMessage(tax.ErrPeriodLocked))
		require.Equal(t, before, v.recorded(s))
		require.Equal(t, "PAID", v.status(invoice))
		lock("OPEN")
		v.does(v.carla, "/finance/"+s.name+"/payment-reversals/"+idOf(advance), back)
		require.Contains(t, v.recorded(s), "ADVANCE_USE 1000000 110000")
		v.agrees(s)
	}
}

// TestAMistakeNeedsNoTaxInvoice: an advance that was reversed in its month does not keep that from being locked. One that was
// reversed later does, as there was money at the end of the month.
func TestAMistakeNeedsNoTaxInvoice(t *testing.T) {
	v := newVATSuite(newHTTPSuite(t))
	ar := bothSides[0]
	v.exec(`UPDATE company_tax_identities SET coretax_numbers=TRUE WHERE company_id=$1`, v.company)
	v.does(v.anna, "/accounting/advances", url.Values{"revalued": {"no"}, "customer_vat_from": {"2025-01-01"}, "supplier_vat_from": {""}})
	// A page from before the update has only the first choice, and changes no other.
	v.does(v.anna, "/accounting/advances", url.Values{"revalued": {"yes"}})
	require.Equal(t, "true 2025-01-01 never", v.text(`SELECT CONCAT_WS(' ',revalued::text,customer_vat_from,COALESCE(supplier_vat_from::text,'never')) FROM company_advance_settings WHERE company_id=$1`, v.company))

	number := func(advance string) string {
		return v.text(`SELECT number FROM ar_payments WHERE id=$1::bigint`, idOf(advance))
	}
	reversed := func(day string) string {
		advance := v.records(ar, v.advance(ar, "111000", "", "vat_rate", fmt.Sprint(v.rate), "day", "2025-07-10"))
		v.does(v.carla, "/finance/ar/payment-reversals/"+idOf(advance), url.Values{"day": {day}, "reason": {"x"}})
		v.recorded(ar)
		return number(advance)
	}
	mistake, later := reversed("2025-07-20"), reversed("2025-08-01")
	july := v.id(`SELECT t.id FROM tax_periods t JOIN accounting_periods p ON p.id=t.accounting_period_id WHERE t.company_id=$1 AND p.start_date='2025-07-01'`, v.company)
	v.read(v.carla)
	page := v.page(v.carla, fmt.Sprintf("/tax/coretax?period_id=%d", july), http.StatusOK)
	require.Contains(t, page, later)
	require.NotContains(t, page, mistake)
	require.ErrorIs(t, v.taxes.Lock(t.Context(), v.company, july, v.user), tax.ErrNoNumber)
	v.does(v.carla, "/tax/coretax/numbers", url.Values{"period_id": {fmt.Sprint(july)}, "numbers": {later + " 04002500000000001"}})
	require.NoError(t, v.taxes.Lock(t.Context(), v.company, july, v.user))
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

// inJuly posts an invoice of a million and its VAT, which uses an advance of July whole, as if that had been in July: the
// records are those of the program, and only their days are others. It returns both.
func (v *vatSuite) inJuly(s side) (advance, invoice string) {
	v.t.Helper()
	advance = v.records(s, v.advance(s, "1110000", "", "vat_rate", fmt.Sprint(v.rate), "tax_number", "010.7", "day", "2025-07-10"))
	invoice = v.taxedBill(s, "1000000", "110000", "1110000")
	v.does(v.carla, advance+"/plans", url.Values{"invoice_id": {idOf(invoice)}, "amount": {"1110000"}})
	party := map[string]string{"ar": "customers", "ap": "suppliers"}[s.name]
	v.exec(`UPDATE `+party+` SET tax_id='' WHERE company_id=$1`, v.company) // so that its tax waits
	last := v.id(`SELECT COALESCE(MAX(id),0) FROM journal_entries`)
	v.carla.do(http.MethodPost, invoice+"/post", nil, nil)
	require.Equal(v.t, "PAID", v.status(invoice))
	v.exec(`UPDATE journal_entries SET date='2025-07-15',period_id=ledger_period_of($1,'2025-07-15') WHERE company_id=$1 AND id>$2`, v.company, last)
	v.exec(`UPDATE `+s.name+`_invoices SET posted_at='2025-07-15 12:00' WHERE id=$1::bigint`, idOf(invoice))
	v.exec(`UPDATE `+s.name+`_payment_allocations SET applied_on='2025-07-15' WHERE `+s.name+`_invoice_id=$1::bigint`, idOf(invoice))
	v.exec(`UPDATE `+party+` SET tax_id='0123456789012345' WHERE company_id=$1`, v.company)
	v.exec(`UPDATE tax_capture_outbox SET available_at=NOW() WHERE completed_at IS NULL`)
	v.recorded(s)
	require.Equal(v.t, "2025-07-15", v.text(`SELECT issue_date::text FROM tax_documents WHERE source_type=$1 AND source_id=$2::bigint`, strings.ToUpper(s.name)+"_INVOICE", idOf(invoice)))
	return advance, invoice
}

func (v *vatSuite) july() int64 {
	return v.id(`SELECT t.id FROM tax_periods t JOIN accounting_periods p ON p.id=t.accounting_period_id WHERE t.company_id=$1 AND p.start_date='2025-07-01'`, v.company)
}

// numbers enters those of the tax invoices of July.
func (v *vatSuite) numbers(advance, invoice string) {
	v.t.Helper()
	theirs := "04" + v.suffix[len(v.suffix)-14:] // no other company has it
	v.does(v.carla, "/tax/coretax/numbers", url.Values{"period_id": {fmt.Sprint(v.july())}, "numbers": {v.text(`SELECT number FROM ar_payments WHERE id=$1::bigint`, idOf(advance)) + " " + theirs + "1\n" + v.text(`SELECT number FROM ar_invoices WHERE id=$1::bigint`, idOf(invoice)) + " " + theirs + "2"}})
}

// TestAVoidFreesTheAdvances: an invoice that was posted in July and is voided today gives back what it has used, today, with
// its own tax; both months agree with the ledger, and July can be locked. By itself the use stays once there is a number.
func TestAVoidFreesTheAdvances(t *testing.T) {
	v := newVATSuite(newHTTPSuite(t))
	v.exec(`UPDATE company_tax_identities SET coretax_numbers=TRUE WHERE company_id=$1`, v.company)
	v.does(v.anna, "/accounting/advances", url.Values{"revalued": {"no"}, "customer_vat_from": {"2025-01-01"}, "supplier_vat_from": {"2025-01-01"}})
	void := func(invoice string) {
		v.carla.do(http.MethodPost, invoice+"/void", url.Values{"reason": {"x"}}, nil)
	}
	for _, s := range bothSides {
		button := func(invoice string) string {
			return map[string]string{"ar": invoice + "/void", "ap": `data-dialog-open="void-modal"`}[s.name]
		}
		advance, invoice := v.inJuly(s)
		if s.name == "ar" {
			v.numbers(advance, invoice)
			v.refuses(v.carla, advance+"/invoices/"+idOf(invoice)+"/release", url.Values{"note": {"x"}}, "if its tax period is locked, write a credit note")
		}
		v.read(v.carla)
		require.Contains(t, v.page(v.carla, invoice, http.StatusOK), button(invoice), "although it is paid")
		void(invoice)
		require.Equal(t, "VOID", v.status(invoice))
		require.Equal(t, "1110000", v.free(advance))
		require.Contains(t, v.recorded(s), "ADVANCE_USE 1000000 110000")
		require.Equal(t, "0 open, 1000000 in advance", v.agrees(s))

		// Money of a payment is no advance, and has to be reversed first.
		paid := v.taxedBill(s, "1000000", "110000", "1110000")
		v.does(v.carla, advance+"/plans", url.Values{"invoice_id": {idOf(paid)}, "amount": {"555000"}})
		v.carla.do(http.MethodPost, paid+"/post", nil, nil)
		v.does(v.carla, "/finance/"+s.name+"/payments", url.Values{"supplier_id": {v.supplier}, s.name + "_invoice_id": {idOf(paid)}, "amount": {"555000"}, "allocation_amount": {"555000"}, "currency": {"IDR"}, "paid_at": {v.today}, "method": {"TRANSFER"}})
		require.Equal(t, "PAID", v.status(paid))
		v.read(v.carla)
		require.NotContains(t, v.page(v.carla, paid, http.StatusOK), button(paid))
		void(paid)
		require.Equal(t, "PAID", v.status(paid))
		require.Equal(t, "555000", v.free(advance), "nothing was taken back")
		v.recorded(s)
	}
	require.NoError(t, v.taxes.Lock(t.Context(), v.company, v.july(), v.user))

	// Without its tax record, an invoice neither gives an advance back nor takes another one, unless it is voided.
	for _, s := range bothSides {
		advance := v.records(s, v.advance(s, "222000", "", "vat_rate", fmt.Sprint(v.rate), "tax_number", "010.8"))
		invoice := v.taxedBill(s, "200000", "22000", "222000")
		v.does(v.carla, advance+"/plans", url.Values{"invoice_id": {idOf(invoice)}, "amount": {"111000"}})
		v.carla.do(http.MethodPost, invoice+"/post", nil, nil)
		v.recorded(s)
		document := v.id(`SELECT id FROM tax_documents WHERE source_type=$1 AND source_id=$2::bigint`, strings.ToUpper(s.name)+"_INVOICE", idOf(invoice))
		require.NoError(t, v.taxes.Cancel(t.Context(), v.company, document, v.user, "x"))
		v.refuses(v.carla, advance+"/invoices/"+idOf(invoice)+"/release", url.Values{"note": {"x"}}, "was cancelled or replaced")
		v.refuses(v.carla, advance+"/settle", url.Values{"invoice_id": {idOf(invoice)}, "amount": {"111000"}}, "was cancelled or replaced")
		void(invoice)
		require.Equal(t, "VOID", v.status(invoice))
		require.Equal(t, "222000", v.free(advance))
		v.recorded(s) // the ledger and the tax agree again
	}
}

// TestATaxInvoiceIsMarkedAsReplaced: a credit note of today changes what the tax invoice of a locked July says, whoever gives
// the numbers. The mark ends that and changes nothing else, and the next change asks for it again.
func TestATaxInvoiceIsMarkedAsReplaced(t *testing.T) {
	for name, coretax := range map[string]bool{"Coretax gives the numbers": true, "a range of our own": false} {
		t.Run(name, func(t *testing.T) {
			v := newVATSuite(newHTTPSuite(t))
			ar := bothSides[0]
			v.exec(`UPDATE company_tax_identities SET coretax_numbers=$2 WHERE company_id=$1`, v.company, coretax)
			v.does(v.anna, "/accounting/advances", url.Values{"revalued": {"no"}, "customer_vat_from": {"2025-01-01"}, "supplier_vat_from": {""}})
			advance, invoice := v.inJuly(ar)
			if coretax {
				v.numbers(advance, invoice)
			}
			july := v.july()
			require.NoError(t, v.taxes.Lock(t.Context(), v.company, july, v.user))
			const outdated = "Tax invoices to be replaced"
			listed := func(period string) string {
				v.read(v.carla)
				_, page, _ := strings.Cut(v.page(v.carla, "/tax/coretax?period_id="+period, http.StatusOK), outdated)
				return page
			}
			require.Empty(t, listed(fmt.Sprint(july)))

			note := v.id(`INSERT INTO ar_credit_notes(number,customer_id,ar_invoice_id,reason,currency,subtotal,tax_amount,total,created_by) VALUES('CN'||$1,$2::bigint,$3::bigint,'x','IDR',500000,55000,555000,$4) RETURNING id`, v.x, v.customer, idOf(invoice), v.user)
			v.carla.do(http.MethodPost, fmt.Sprintf("/finance/ar/credit-notes/%d/post", note), nil, nil)
			require.Equal(t, "555000", v.free(advance))
			v.recorded(ar)
			today := v.text(`SELECT t.id::text FROM tax_periods t JOIN accounting_periods p ON p.id=t.accounting_period_id WHERE t.company_id=$1 AND p.end_date>=CURRENT_DATE`, v.company)
			for _, period := range []string{today, fmt.Sprint(july)} {
				require.Contains(t, listed(period), `name="now" value="55000"`)
			}
			document := func(source, of string) string {
				return v.text(`SELECT id::text FROM tax_documents WHERE company_id=$1 AND source_type=$2 AND source_id=$3::bigint`, v.company, source, idOf(of))
			}
			records := v.text(`SELECT STRING_AGG(CONCAT_WS(' ',id,tax_number,vat_amount,status),', ' ORDER BY id) FROM v_tax_document_status WHERE company_id=$1`, v.company)
			mark := "/tax/coretax/documents/" + document("AR_INVOICE", invoice) + "/replaced"
			v.refuses(v.carla, mark, url.Values{"now": {"44000"}}, "have changed again")
			v.does(v.carla, mark, url.Values{"now": {"55000"}})
			require.Empty(t, listed(fmt.Sprint(july)))
			require.Empty(t, listed(today))
			require.Equal(t, records, v.text(`SELECT STRING_AGG(CONCAT_WS(' ',id,tax_number,vat_amount,status),', ' ORDER BY id) FROM v_tax_document_status WHERE company_id=$1`, v.company))
			require.Equal(t, "55000 true", v.text(`SELECT r.vat||' '||(r.replaced_by=$2) FROM tax_invoice_replacements r JOIN tax_documents d ON d.id=r.tax_document_id WHERE d.company_id=$1`, v.company, v.user))

			// The advance is reversed: both tax invoices say too much, and that of the advance is cancelled.
			v.does(v.carla, "/finance/ar/payment-reversals/"+idOf(advance), url.Values{"day": {v.today}, "reason": {"x"}})
			v.recorded(ar)
			page := listed(today)
			require.Contains(t, page, mark)
			require.Contains(t, page, "Has been cancelled")
			for _, one := range []string{mark, "/tax/coretax/documents/" + document("AR_ADVANCE", advance) + "/replaced"} {
				require.Contains(t, page, one)
				v.does(v.carla, one, url.Values{"now": {"0"}})
			}
			require.Empty(t, listed(today))
		})
	}
}

// TestTheTaxInvoiceOfAnAdvanceSaysAllOfIt: it is asked for with the whole advance, so what was paid back or reversed before it
// had its number makes it say too much.
func TestTheTaxInvoiceOfAnAdvanceSaysAllOfIt(t *testing.T) {
	for name, coretax := range map[string]bool{"Coretax gives the numbers": true, "a range of our own": false} {
		t.Run(name, func(t *testing.T) {
			v := newVATSuite(newHTTPSuite(t))
			ar := bothSides[0]
			v.exec(`UPDATE company_tax_identities SET coretax_numbers=$2 WHERE company_id=$1`, v.company, coretax)
			v.does(v.anna, "/accounting/advances", url.Values{"revalued": {"no"}, "customer_vat_from": {"2025-01-01"}, "supplier_vat_from": {""}})
			v.exec(`UPDATE customers SET tax_id='' WHERE company_id=$1`, v.company) // the tax records are written last
			half := v.records(ar, v.advance(ar, "2220000", "", "vat_rate", fmt.Sprint(v.rate)))
			v.does(v.carla, half+"/refund", url.Values{"amount": {"1110000"}, "day": {v.today}, "note": {"x"}})
			gone := v.records(ar, v.advance(ar, "3330000", "", "vat_rate", fmt.Sprint(v.rate), "day", "2025-07-10"))
			v.does(v.carla, "/finance/ar/payment-reversals/"+idOf(gone), url.Values{"day": {v.today}, "reason": {"x"}})
			v.exec(`UPDATE customers SET tax_id='0123456789012345' WHERE company_id=$1`, v.company)
			v.exec(`UPDATE tax_capture_outbox SET available_at=NOW() WHERE completed_at IS NULL`)
			v.recorded(ar)
			today := v.id(`SELECT t.id FROM tax_periods t JOIN accounting_periods p ON p.id=t.accounting_period_id WHERE t.company_id=$1 AND p.end_date>=CURRENT_DATE`, v.company)
			if coretax {
				theirs := "04" + v.suffix[len(v.suffix)-14:]
				for i, one := range []struct {
					advance string
					period  int64
				}{{half, today}, {gone, v.july()}} {
					v.does(v.carla, "/tax/coretax/numbers", url.Values{"period_id": {fmt.Sprint(one.period)}, "numbers": {fmt.Sprintf("%s %s%d", v.text(`SELECT number FROM ar_payments WHERE id=$1::bigint`, idOf(one.advance)), theirs, i)}})
				}
			}
			row := func(period int64, advance string) string {
				v.read(v.carla)
				page := v.page(v.carla, fmt.Sprintf("/tax/coretax?period_id=%d", period), http.StatusOK)
				_, page, _ = strings.Cut(page, "Tax invoices to be replaced")
				_, page, _ = strings.Cut(page, `<a href="`+advance+`">`)
				page, _, _ = strings.Cut(page, "</tr>")
				return page
			}
			for _, c := range []struct {
				advance, said, now string
				periods            []int64
			}{{half, "Rp 220.000,00", "110000", []int64{today}}, {gone, "Rp 330.000,00", "0", []int64{today, v.july()}}} {
				for _, period := range c.periods {
					require.Contains(t, row(period, c.advance), c.said)
					require.Contains(t, row(period, c.advance), `name="now" value="`+c.now+`"`)
				}
				v.does(v.carla, "/tax/coretax/documents/"+v.text(`SELECT id::text FROM tax_documents WHERE source_type='AR_ADVANCE' AND source_id=$1::bigint`, idOf(c.advance))+"/replaced", url.Values{"now": {c.now}})
				require.Empty(t, row(c.periods[0], c.advance))
			}
		})
	}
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
