//go:build integration

package main

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// julyBill is an invoice with VAT that was posted on 15 July, and waits for its tax record.
func (v *vatSuite) julyBill(s side) string {
	v.t.Helper()
	invoice := v.taxedBill(s, "1000000", "110000", "1110000")
	party := map[string]string{"ar": "customers", "ap": "suppliers"}[s.name]
	v.exec(`UPDATE `+party+` SET tax_id='' WHERE company_id=$1`, v.company)
	last := v.id(`SELECT COALESCE(MAX(id),0) FROM journal_entries`)
	v.carla.do(http.MethodPost, invoice+"/post", nil, nil)
	require.Equal(v.t, "POSTED", v.status(invoice))
	v.exec(`UPDATE journal_entries SET date='2025-07-15',period_id=ledger_period_of($1,'2025-07-15') WHERE company_id=$1 AND id>$2`, v.company, last)
	v.exec(`UPDATE `+s.name+`_invoices SET posted_at='2025-07-15 12:00' WHERE id=$1::bigint`, idOf(invoice))
	return invoice
}

// hasTaxNumbers lets the worker record what has waited for the number of the other party.
func (v *vatSuite) hasTaxNumbers(s side) {
	v.t.Helper()
	v.exec(`UPDATE `+map[string]string{"ar": "customers", "ap": "suppliers"}[s.name]+` SET tax_id='0123456789012345' WHERE company_id=$1`, v.company)
	v.exec(`UPDATE tax_capture_outbox SET available_at=NOW() WHERE completed_at IS NULL`)
	v.recorded(s)
}

func (v *vatSuite) taxOf(s side, invoice string) int64 {
	v.t.Helper()
	return v.id(`SELECT id FROM tax_documents WHERE source_type=$1 AND source_id=$2::bigint`, strings.ToUpper(s.name)+"_INVOICE", idOf(invoice))
}

// cancelledByHand does what releases before this one did when somebody cancelled the tax record of an invoice that stands.
func (v *vatSuite) cancelledByHand(document int64, day string) {
	v.t.Helper()
	day = "'" + day + "'::date"
	v.exec(`INSERT INTO tax_periods(company_id,accounting_period_id) SELECT $1,p.id FROM accounting_periods p WHERE `+day+` BETWEEN p.start_date AND p.end_date AND NOT EXISTS
		(SELECT 1 FROM tax_periods t JOIN accounting_periods a ON a.id=t.accounting_period_id WHERE t.company_id=$1 AND `+day+` BETWEEN a.start_date AND a.end_date) ORDER BY (p.company_id IS NOT DISTINCT FROM $1) DESC,p.id LIMIT 1`, v.company)
	v.exec(`INSERT INTO tax_document_events(tax_document_id,event_type,reason,actor_id) VALUES($1,'CANCELLED','x',$2)`, document, v.user)
	v.exec(`INSERT INTO tax_ledger_entries(company_id,tax_period_id,category,tax_document_id,account_id,source_type,source_id,source_date,taxable_base,tax_amount,sign)
		SELECT l.company_id,t.id,l.category,l.tax_document_id,l.account_id,l.source_type||'_CANCEL',l.tax_document_id,`+day+`,l.taxable_base,l.tax_amount,-l.sign
		FROM tax_ledger_entries l JOIN tax_documents d ON d.id=l.tax_document_id AND d.source_type=l.source_type JOIN tax_periods t ON t.company_id=l.company_id JOIN accounting_periods a ON a.id=t.accounting_period_id AND `+day+` BETWEEN a.start_date AND a.end_date
		WHERE d.id=$1`, document)
	require.EqualValues(v.t, 1, v.id(`SELECT COUNT(*) FROM tax_ledger_entries WHERE tax_document_id=$1 AND source_type LIKE '%_CANCEL'`, document))
}

func (v *vatSuite) month(first string) int64 {
	v.t.Helper()
	return v.id(`SELECT t.id FROM tax_periods t JOIN accounting_periods p ON p.id=t.accounting_period_id WHERE t.company_id=$1 AND p.start_date=$2::date`, v.company, first)
}

// TestTaxGoesWithItsDocument: what the ledger keeps, the tax keeps too, month by month, on both sides.
func TestTaxGoesWithItsDocument(t *testing.T) {
	v := newVATSuite(newHTTPSuite(t))
	lastYear := fmt.Sprintf("%d-", time.Now().Year()-1)
	september, november := lastYear+"09-10", lastYear+"11-05"
	told := func(path string, form url.Values, reason string) {
		t.Helper()
		_, said := v.carla.tell(path, form)
		require.Contains(t, messages(said), reason)
	}
	void := func(invoice string) { v.carla.do(http.MethodPost, invoice+"/void", url.Values{"reason": {"x"}}, nil) }
	for _, s := range bothSides {
		// Nobody takes back the tax of an invoice that stands.
		standing, another := v.julyBill(s), v.julyBill(s)
		v.hasTaxNumbers(s)
		document := fmt.Sprint(v.taxOf(s, standing))
		july := fmt.Sprint(v.july())
		v.read(v.carla)
		require.NotContains(t, v.page(v.carla, "/tax?period_id="+july, http.StatusOK), "/tax/documents/"+document+"/cancel")
		for path, form := range map[string]url.Values{"cancel": {"reason": {"x"}}, "replace": {"reason": {"x"}, "replacement_id": {fmt.Sprint(v.taxOf(s, another))}}} {
			told("/tax/documents/"+document+"/"+path, form, "The document itself is not voided")
		}
		void(standing)
		require.Equal(t, "VOID", v.status(standing))
		void(another)
		v.recorded(s)

		// One that somebody cancelled in September with an earlier release, and that is voided today.
		early := v.julyBill(s)
		v.hasTaxNumbers(s)
		v.cancelledByHand(v.taxOf(s, early), september)
		void(early)
		require.Equal(t, "VOID", v.status(early))
		v.recorded(s)
		require.Equal(t, "-1 +1 -1", v.text(`SELECT STRING_AGG(TO_CHAR(sign,'SG9'),' ' ORDER BY id) FROM tax_ledger_entries WHERE tax_document_id=$1 AND source_type NOT LIKE '%INVOICE'`, v.taxOf(s, early)))

		// One that an earlier release has voided in November as well: rebuilding any month puts it right, once.
		both := v.julyBill(s)
		v.hasTaxNumbers(s)
		v.cancelledByHand(v.taxOf(s, both), september)
		v.exec(`WITH e AS (INSERT INTO journal_entries(company_id,period_id,date,source_module,source_id,memo,status) SELECT company_id,ledger_period_of($1,$2::date),$2::date,source_module||':REVERSAL',gen_random_uuid(),'x',status
				FROM journal_entries WHERE company_id=$1 AND date='2025-07-15' ORDER BY id DESC LIMIT 1 RETURNING id)
			INSERT INTO journal_lines(je_id,account_id,debit,credit) SELECT e.id,l.account_id,l.credit,l.debit FROM e, journal_lines l WHERE l.je_id=(SELECT MAX(id) FROM journal_entries WHERE company_id=$1 AND date='2025-07-15')`, v.company, november)
		v.exec(`UPDATE `+s.name+`_invoices SET status='VOID',voided_at=$2::date+INTERVAL '12 hours' WHERE id=$1::bigint`, idOf(both), november)
		for range 2 {
			require.NoError(t, v.taxes.BuildPeriod(t.Context(), v.company, v.july(), v.user))
			v.recorded(s)
		}

		// One of July whose tax nobody could record is not voided before it is.
		waiting := v.julyBill(s)
		void(waiting)
		require.Equal(t, "POSTED", v.status(waiting))
		v.read(v.carla)
		told(waiting+"/void", url.Values{"reason": {"x"}}, "its tax is not recorded yet")
		v.hasTaxNumbers(s)
		void(waiting)
		require.Equal(t, "VOID", v.status(waiting))
		v.recorded(s)

		// What can never be recorded is voided as before: in dollars only, or from before the accounts for tax were chosen.
		dollars, untimely := v.julyBill(s), v.julyBill(s)
		v.exec(`UPDATE `+s.name+`_invoices SET currency='USD',base_currency='USD' WHERE id=$1::bigint`, idOf(dollars))
		void(dollars)
		require.Equal(t, "VOID", v.status(dollars))
		v.exec(`UPDATE tax_account_mappings SET effective_from='2025-08-01' WHERE company_id=$1`, v.company)
		void(untimely)
		v.exec(`UPDATE tax_account_mappings SET effective_from='2020-01-01' WHERE company_id=$1`, v.company)
		require.Equal(t, "VOID", v.status(untimely))
		v.exec(`UPDATE journal_entries SET date='2025-07-15',period_id=ledger_period_of($1,'2025-07-15') WHERE company_id=$1 AND source_module LIKE '%:REVERSAL' AND id>(SELECT MAX(id)-2 FROM journal_entries WHERE company_id=$1)`, v.company) // so that July can be locked below
		v.hasTaxNumbers(s)
	}
	for _, month := range []string{"2025-07-01", lastYear + "09-01", lastYear + "11-01"} {
		require.NoError(t, v.taxes.Lock(t.Context(), v.company, v.month(month), v.user), month)
	}
}
