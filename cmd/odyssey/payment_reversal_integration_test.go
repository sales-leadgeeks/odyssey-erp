//go:build integration

package main

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/aging"
	"github.com/odyssey-erp/odyssey-erp/internal/finance/forecasting"
	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/tax"
)

// TestAPaymentIsTakenBack: on both sides of the ledger, in a foreign currency, with what was
// withheld for tax.
func TestAPaymentIsTakenBack(t *testing.T) {
	f := newHTTPSuiteFor(t, "full")
	company, customer, supplier := f.company("A")
	stranger, _, _ := f.company("B")
	user, c := f.everything("clerk", company)
	ledger := f.controlAccounts()
	gain := f.id(`INSERT INTO accounts(code,name,type) VALUES($1,'Suite','REVENUE') RETURNING id`, "GAIN"+f.suffix[8:])
	f.mapping("FX", "fx.realized.gain", gain)
	f.mapping("FX", "fx.realized.loss", gain)
	now := time.Now()
	today := now.Format(time.DateOnly)
	f.exec(`DELETE FROM fx_daily_rates WHERE quote_currency='USD'`)
	f.exec(`INSERT INTO fx_daily_rates(base_currency,quote_currency,rate_date,rate,source) VALUES('IDR','USD',$1::date,0.337,'MANUAL')`, today)
	rate := func(value string) {
		f.exec(`UPDATE fx_daily_rates SET rate=$1::numeric WHERE quote_currency='USD'`, value)
	}
	cents := func(account int64) string {
		return f.text(`SELECT COALESCE(SUM(l.debit-l.credit),0)::numeric(18,2)::text FROM journal_lines l JOIN journal_entries e ON e.id=l.je_id WHERE l.account_id=$1 AND e.status='POSTED'`, account)
	}

	// Withheld when it is paid, two percent of what is not tax.
	version := f.id(`INSERT INTO tax_rule_versions(rule_kind,version_code,effective_from,effective_to,source_url,source_checksum,reviewed_by,reviewed_at,created_by) VALUES('WITHHOLDING',$1,'1990-01-01','1990-01-02','test','x',$2,NOW(),$2) RETURNING id`, "R"+f.suffix, user)
	withheld := f.id(`INSERT INTO tax_withholding_types(rule_version_id,code,article,recognition_event,rate_bps,name) VALUES($1,'W','PPh23','PAYMENT',5000,'x') RETURNING id`, version)
	f.exec(`INSERT INTO tax_codes(rule_version_id,code,name,tax_kind,withholding_type_id) VALUES($1,'W','x','PPh23',$2)`, version, withheld)
	f.exec(`INSERT INTO tax_account_mappings(company_id,category,account_id,effective_from,created_by) VALUES($1,'PPh23',$2,'2010-01-01',$3)`, company, gain, user)
	f.exec(`UPDATE suppliers SET tax_id='0123456789012345' WHERE id=$1`, supplier)

	type side struct {
		name, control, column string
		sign                  string // of what is owed on the control account
		open                  func(total string) int64
	}
	for _, s := range []side{
		{"ar", "AR", "ar_invoice_id", "", func(total string) int64 {
			return f.id(`INSERT INTO ar_invoices(number,customer_id,currency,subtotal,total,status,due_at,created_by) VALUES('INV-'||nextval('ar_invoices_id_seq')||$1,$2,'USD',$3::numeric,$3::numeric,'DRAFT',NOW(),$4) RETURNING id`, f.suffix, customer, total, user)
		}},
		{"ap", "AP", "ap_invoice_id", "-", func(total string) int64 {
			id := f.id(`INSERT INTO ap_invoices(number,supplier_id,company_id,currency,subtotal,total,status,due_at,withholding_type_id) VALUES('BILL-'||nextval('ap_invoices_id_seq')||$1,$2,$3,'USD',$4::numeric,$4::numeric,'DRAFT',NOW(),$5) RETURNING id`, f.suffix, supplier, company, total, withheld)
			f.exec(`INSERT INTO ap_matching_runs(ap_invoice_id,status,invoice_total,action_recommended) VALUES($1,'MATCHED',$2::numeric,'POST')`, id, total)
			return id
		}},
	} {
		t.Run(s.name, func(t *testing.T) {
			table, control := s.name+"_payments", ledger[s.control]
			post := func(total string) int64 {
				id := s.open(total)
				c.do(http.MethodPost, fmt.Sprintf("/finance/%s/invoices/%d/post", s.name, id), nil, nil)
				require.Equal(t, "POSTED", f.text(`SELECT status::text FROM `+s.name+`_invoices WHERE id=$1`, id), c.do(http.MethodGet, fmt.Sprintf("/finance/%s/invoices/%d", s.name, id), nil, nil).Body.String())
				return id
			}
			pay := func(invoice int64, amount string) int64 {
				form := url.Values{"supplier_id": {fmt.Sprint(supplier)}, "amount": {amount}, "paid_at": {today}, "method": {"TRANSFER"}, s.column: {fmt.Sprint(invoice)}, "allocation_amount": {amount}, "currency": {"USD"}}
				w := c.do(http.MethodPost, "/finance/"+s.name+"/payments", form, nil)
				require.Equal(t, http.StatusSeeOther, w.Code, w.Body.String())
				return f.id(`SELECT MAX(id) FROM ` + table)
			}
			status := func(invoice int64) string {
				return f.text(`SELECT status::text FROM `+s.name+`_invoices WHERE id=$1`, invoice)
			}
			reversal := func(payment int64) string {
				return fmt.Sprintf("/finance/%s/payment-reversals/%d", s.name, payment)
			}

			// 1.00 is worth 0.34; parts of it are 0.11, 0.11 and 0.11, so one cent was left.
			rate("0.337")
			invoice := post("1.00")
			require.Equal(t, s.sign+"0.34", cents(control))
			rate("2")
			first := pay(invoice, "0.33")
			require.Equal(t, s.sign+"0.23", cents(control))
			second := pay(invoice, "0.33")
			last := pay(invoice, "0.34")
			require.Equal(t, "PAID", status(invoice))
			require.Equal(t, "0.00", cents(control), "a cent stayed on the control account")

			// Only on an open day, not before it was paid, with a reason, and by its company.
			page := c.do(http.MethodGet, reversal(second), nil, nil)
			require.Equal(t, http.StatusOK, page.Code)
			require.Contains(t, page.Body.String(), "Reverse the payment")
			require.Contains(t, c.do(http.MethodGet, "/finance/"+s.name+"/payments", nil, nil).Body.String(), map[string]string{"ar": reversal(second), "ap": fmt.Sprintf("/finance/ap/payments/%d", second)}[s.name])
			for text, form := range map[string]url.Values{
				"Give a reason":              {"day": {today}, "reason": {" "}},
				"cannot be before the pay":   {"day": {now.AddDate(0, 0, -1).Format(time.DateOnly)}, "reason": {"bounced"}},
				"date as 2026-12-31":         {"day": {"tomorrow"}, "reason": {"bounced"}},
				"No accounting period is op": {"day": {now.AddDate(60, 0, 0).Format(time.DateOnly)}, "reason": {"bounced"}},
			} {
				w := c.do(http.MethodPost, reversal(second), form, nil)
				require.Equal(t, http.StatusBadRequest, w.Code, text)
				require.Contains(t, w.Body.String(), text)
			}
			f.user("stranger"+s.name, stranger, "finance.ar.edit", "finance.ap.payment", "finance.ar.view", "finance.ap.view")
			f.user("reader"+s.name, company, "finance.ar.view", "finance.ap.view")
			form := url.Values{"day": {today}, "reason": {"bounced"}}
			require.Equal(t, http.StatusNotFound, f.signIn("stranger"+s.name).do(http.MethodPost, reversal(second), form, nil).Code)
			require.Equal(t, http.StatusForbidden, f.signIn("reader"+s.name).do(http.MethodPost, reversal(second), form, nil).Code)
			require.Equal(t, "PAID", status(invoice), "nothing was taken back so far")

			require.Equal(t, 1, f.atOnce("clerk", reversal(second), form), "once")
			require.Equal(t, "POSTED", status(invoice))
			require.Equal(t, s.sign+"0.11", cents(control), "what it had taken off")
			require.Equal(t, "0.67/0.00", f.text(`SELECT SUM(amount)::numeric(18,2)::text||'/'||(SUM(base_amount) FILTER (WHERE id=$1 OR reverses_id=$1))::numeric(18,2)::text FROM `+table+` WHERE id>=$2`, second, first))
			back := f.id(`SELECT id FROM `+table+` WHERE reverses_id=$1`, second)
			require.Equal(t, f.text(`SELECT number||'-R' FROM `+table+` WHERE id=$1`, second), f.text(`SELECT number FROM `+table+` WHERE id=$1`, back))
			for _, id := range []int64{second, back} {
				require.Contains(t, c.do(http.MethodPost, reversal(id), form, nil).Body.String(), "has been reversed, or is a reversal")
				require.NotContains(t, c.do(http.MethodGet, reversal(id), nil, nil).Body.String(), "Reverse the payment")
			}
			require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM audit_logs WHERE entity=$1 AND action='reverse' AND entity_id=$2 AND company_id=$3 AND actor_id=$4`, s.name+"_payment", fmt.Sprint(second), company, user))

			// Every journal of the payment has its opposite, on the ledger of its company.
			require.EqualValues(t, 0, f.id(`SELECT COUNT(*) FROM journal_entries e WHERE company_id IS DISTINCT FROM $1 AND EXISTS (SELECT 1 FROM journal_lines l WHERE l.je_id=e.id AND l.account_id=$2)`, company, control))
			want := aging.Buckets{NotDue: 0.11}
			got, err := map[string]func() (aging.Buckets, error){
				"ar": func() (aging.Buckets, error) { return aging.Receivables(t.Context(), f.pool, company, nil, now) },
				"ap": func() (aging.Buckets, error) { return aging.Payables(t.Context(), f.pool, company, nil, now) },
			}[s.name]()
			require.NoError(t, err)
			require.Equal(t, want, got)

			// It can be paid again, and the cent goes with whatever settles the invoice.
			pay(invoice, "0.33")
			require.Equal(t, "PAID", status(invoice))
			require.Equal(t, "0.00", cents(control))
			require.Equal(t, http.StatusSeeOther, c.do(http.MethodPost, reversal(last), form, nil).Code)
			require.Equal(t, "POSTED", status(invoice))
			require.Equal(t, s.sign+"0.12", cents(control), "with the cent that it had taken")
			pay(invoice, "0.34")
			require.Equal(t, "0.00", cents(control))

			// What is left when a note settles the invoice goes with the note. Whichever of the
			// two comes last, the invoice is settled, and nobody waits for money any more.
			rate("0.337")
			credit := func(invoice int64) {
				path, id := "credit-notes", int64(0)
				if s.name == "ar" {
					id = f.id(`INSERT INTO ar_credit_notes(number,customer_id,ar_invoice_id,currency,subtotal,total,status,created_by) VALUES('CN-'||nextval('ar_credit_notes_id_seq')||$1,$2,$3,'USD',0.30,0.30,'DRAFT',$4) RETURNING id`, f.suffix, customer, invoice, user)
				} else {
					path = "debit-notes"
					id = f.id(`INSERT INTO ap_debit_notes(number,supplier_id,ap_invoice_id,currency,subtotal,total,status,created_by) VALUES('DN-'||nextval('ap_debit_notes_id_seq')||$1,$2,$3,'USD',0.30,0.30,'DRAFT',$4) RETURNING id`, f.suffix, supplier, invoice, user)
				}
				c.do(http.MethodPost, fmt.Sprintf("/finance/%s/%s/%d/post", s.name, path, id), nil, nil)
			}
			expected := func(invoice int64) string {
				revalued, err := fx.NewSQLRevaluationRepository(f.pool).ListOutstandingBalances(t.Context(), now)
				require.NoError(t, err)
				answer := "no revaluation"
				for _, b := range revalued {
					if b.DocumentID == invoice && string(b.DocumentType) == strings.ToUpper(s.name)+"_INVOICE" {
						answer = fmt.Sprintf("%.2f", b.OriginalBalance.Float64())
					}
				}
				for _, reader := range forecasting.NewDatabaseReaders(f.pool) {
					if reader.Name() == "forecast-adjustments" {
						continue // it belongs to a scenario
					}
					flows, err := reader.ReadExpectedFlows(t.Context(), company, now.AddDate(0, 0, -1), now.AddDate(0, 1, 0))
					require.NoError(t, err)
					for _, flow := range flows {
						if flow.SourceRef == fmt.Sprintf("%s-invoice:%d", s.name, invoice) {
							return answer + ", expected " + strings.TrimSuffix(strings.TrimPrefix(flow.Amount.Amount.String(), "-"), "00")
						}
					}
				}
				return answer
			}
			noted := post("1.00")
			for _, amount := range []string{"0.33", "0.33", "0.04"} {
				pay(noted, amount)
			}
			require.Equal(t, s.sign+"0.11", cents(control))
			credit(noted)
			require.Equal(t, "0.00", cents(control))
			require.Equal(t, "PAID", status(noted))
			noted = post("1.00")
			credit(noted)
			require.Equal(t, "0.70, expected 0.70", expected(noted))
			settling := pay(noted, "0.70")
			require.Equal(t, "0.00", cents(control))
			require.Equal(t, "PAID no revaluation", status(noted)+" "+expected(noted))
			require.Equal(t, http.StatusSeeOther, c.do(http.MethodPost, reversal(settling), form, nil).Code)
			require.Equal(t, "POSTED 0.70, expected 0.70", status(noted)+" "+expected(noted))
			pay(noted, "0.70")
			require.Equal(t, "0.00", cents(control))

			// What was withheld is given back with the payment, on the day of the reversal.
			if s.name == "ap" {
				large := pay(post("1000"), "1000")
				tax := func() string {
					return f.text(`SELECT COALESCE(STRING_AGG(l.source_type||' '||ROUND(l.tax_amount*l.sign), ', ' ORDER BY l.id),'') FROM tax_ledger_entries l JOIN tax_withholding_records w ON w.id=l.withholding_record_id WHERE w.ap_payment_id=$1 AND l.company_id=$2`, large, company)
				}
				require.Equal(t, "AP_PAYMENT_WITHHOLDING 500", tax())
				period := f.id(`SELECT tax_period_id FROM tax_withholding_records WHERE ap_payment_id=$1`, large)
				f.exec(`UPDATE tax_periods SET status='LOCKED',locked_at=NOW() WHERE id=$1`, period)
				w := c.do(http.MethodPost, reversal(large), form, nil)
				require.Equal(t, http.StatusBadRequest, w.Code)
				require.Contains(t, w.Body.String(), "tax period")
				f.exec(`UPDATE tax_periods SET status='OPEN',locked_at=NULL WHERE id=$1`, period)
				require.Equal(t, http.StatusSeeOther, c.do(http.MethodPost, reversal(large), form, nil).Code)
				require.Equal(t, "AP_PAYMENT_WITHHOLDING 500, AP_PAYMENT_WITHHOLDING_CANCEL -500", tax())
				require.EqualValues(t, 0, f.id(`SELECT COUNT(*) FROM tax_capture_outbox WHERE source_type='AP_PAYMENT' AND source_id IN (SELECT id FROM ap_payments WHERE reverses_id IS NOT NULL)`))
			}

			// The worker records the tax of a payment while somebody reverses it.
			if s.name == "ap" {
				f.exec(`UPDATE suppliers SET tax_id='' WHERE id=$1`, supplier)
				bill := post("1000")
				late := pay(bill, "400") // the tax is outstanding
				f.exec(`UPDATE suppliers SET tax_id='0123456789012345' WHERE id=$1`, supplier)
				busy, err := f.pool.Begin(t.Context())
				require.NoError(t, err)
				defer func() { _ = busy.Rollback(context.Background()) }()
				_, err = busy.Exec(t.Context(), `SELECT 1 FROM tax_capture_outbox WHERE source_type='AP_PAYMENT' AND source_id=$1 FOR UPDATE`, late)
				require.NoError(t, err)
				reversed, recorded := make(chan int, 1), make(chan error, 1)
				go func() { reversed <- c.do(http.MethodPost, reversal(late), form, nil).Code }()
				f.waitForLock() // it has changed the payment, and now waits for the outbox
				taxes := tax.NewService(tax.NewRepository(f.pool), nil)
				go func() { recorded <- taxes.RecordAPPayment(context.Background(), late, user) }()
				time.Sleep(200 * time.Millisecond)
				require.NoError(t, busy.Rollback(t.Context()))
				require.Equal(t, http.StatusSeeOther, <-reversed)
				if err := <-recorded; err != nil {
					require.NoError(t, taxes.RecordAPPayment(t.Context(), late, user), "after %v", err)
				}
				require.EqualValues(t, 0, f.id(`SELECT COUNT(*) FROM tax_withholding_records WHERE ap_payment_id=$1`, late), "nothing is withheld with a payment that was taken back")
				pay(bill, "1000")
			}

			// A payment that a provider settled goes back through the provider.
			settled := pay(post("5.00"), "5.00")
			f.exec(`INSERT INTO payment_settlement_effects(company_id,effect_key,result_id,state,fingerprint,payload) VALUES($1,$2,'x','SETTLED','x','{}')`, company, s.name)
			f.exec(`INSERT INTO payment_settlement_effect_links(company_id,effect_key,result_id,link_type,entity_type,entity_id) VALUES($1,$2,'x','x',$3,$4)`, company, s.name, s.name+"_payment", fmt.Sprint(settled))
			require.Contains(t, c.do(http.MethodPost, reversal(settled), form, nil).Body.String(), "come back through it")
		})
	}
}
