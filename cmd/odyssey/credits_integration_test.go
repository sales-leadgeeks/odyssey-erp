//go:build integration

package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/aging"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
)

// TestMoneyThatSettlesNoInvoice: a note for an invoice that was paid already leaves money of its
// payment over, which is used for another invoice or paid back. The ageing shows the same as the
// control account on every day.
func TestMoneyThatSettlesNoInvoice(t *testing.T) {
	f := newHTTPSuiteFor(t, "v0.11-finance")
	company, customer, supplier := f.company("A")
	stranger, _, _ := f.company("B")
	user, c := f.everything("clerk", company)
	ledger := f.controlAccounts()
	today := shared.BusinessToday()
	day := func(back int) string { return today.AddDate(0, 0, -back).Format(time.DateOnly) }

	for _, side := range []struct{ name, control, notes, party string }{{"ar", "AR", "credit-notes", "customer"}, {"ap", "AP", "debit-notes", "supplier"}} {
		t.Run(side.name, func(t *testing.T) {
			ar := side.name == "ar"
			party, sign := supplier, -1.0
			if ar {
				party, sign = customer, 1
			}
			post := func(total string) int64 {
				var id int64
				if ar {
					id = f.id(`INSERT INTO ar_invoices(number,customer_id,currency,subtotal,total,status,due_at,created_by) VALUES('INV-'||nextval('ar_invoices_id_seq')||$1,$2,'IDR',$3::numeric,$3::numeric,'DRAFT',NOW(),$4) RETURNING id`, f.suffix, party, total, user)
				} else {
					id = f.id(`INSERT INTO ap_invoices(number,supplier_id,company_id,currency,subtotal,total,status,due_at) VALUES('BILL-'||nextval('ap_invoices_id_seq')||$1,$2,$3,'IDR',$4::numeric,$4::numeric,'DRAFT',NOW()) RETURNING id`, f.suffix, party, company, total)
					f.exec(`INSERT INTO ap_matching_runs(ap_invoice_id,status,invoice_total,action_recommended) VALUES($1,'MATCHED',$2::numeric,'POST')`, id, total)
				}
				c.do(http.MethodPost, fmt.Sprintf("/finance/%s/invoices/%d/post", side.name, id), nil, nil)
				return id
			}
			pay := func(invoice int64, amount, allocated string) int64 {
				form := url.Values{"supplier_id": {fmt.Sprint(supplier)}, "amount": {amount}, "paid_at": {day(0)}, "method": {"TRANSFER"}, side.name + "_invoice_id": {fmt.Sprint(invoice)}, "allocation_amount": {allocated}, "currency": {"IDR"}}
				require.Equal(t, http.StatusSeeOther, c.do(http.MethodPost, "/finance/"+side.name+"/payments", form, nil).Code)
				return f.id(`SELECT MAX(id) FROM ` + side.name + `_payments`)
			}
			payOn := func(invoice int64, amount, allocated string, back int) int64 {
				id := pay(invoice, amount, allocated)
				f.exec(`UPDATE `+side.name+`_payments SET paid_at=$2::date WHERE id=$1`, id, day(back))
				f.exec(`UPDATE journal_entries SET date=$1::date WHERE id=(SELECT MAX(l.je_id) FROM journal_lines l WHERE l.account_id=$2)`, day(back), ledger[side.control])
				return id
			}
			note := func(invoice int64, amount string) string {
				table, columns := "ar_credit_notes", "customer_id,ar_invoice_id"
				if !ar {
					table, columns = "ap_debit_notes", "supplier_id,ap_invoice_id"
				}
				id := f.id(`INSERT INTO `+table+`(number,`+columns+`,currency,subtotal,total,status,created_by) VALUES('N-'||nextval('`+table+`_id_seq')||$1,$2,$3,'IDR',$4::numeric,$4::numeric,'DRAFT',$5) RETURNING id`, f.suffix, party, invoice, amount, user)
				require.Contains(t, c.do(http.MethodGet, fmt.Sprintf("/finance/%s/%s/%d", side.name, side.notes, id), nil, nil).Body.String(), "/finance/"+side.name+"/credits")
				c.do(http.MethodPost, fmt.Sprintf("/finance/%s/%s/%d/post", side.name, side.notes, id), nil, nil)
				return f.text(`SELECT status::text FROM `+table+` WHERE id=$1`, id)
			}
			status := func(invoice int64) string {
				return f.text(`SELECT status::text FROM `+side.name+`_invoices WHERE id=$1`, invoice)
			}
			free := func(payment int64) string {
				return f.text(`SELECT open::numeric(18,2)::text FROM payment_credits WHERE side=$2 AND id=$1`, payment, side.name)
			}
			// agrees compares the ageing of today with the ledger, and returns both parts of it.
			agrees := func() string {
				t.Helper()
				of := aging.Receivables
				if !ar {
					of = aging.Payables
				}
				open, err := of(t.Context(), f.pool, company, nil, today)
				require.NoError(t, err)
				require.InDelta(t, sign*float64(f.balance(ledger[side.control])), open.Total(), 0.005, "the control account shows something else")
				return fmt.Sprintf("%.0f open, %.0f unused", open.NotDue+open.Days30, open.Unused)
			}
			base := "/finance/" + side.name + "/credits"
			do := func(who *sweepClient, payment int64, action string, form url.Values) (int, string) {
				answer := who.do(http.MethodPost, fmt.Sprintf("%s/%d/%s", base, payment, action), form, nil)
				return answer.Code, answer.Body.String()
			}
			refused := func(payment int64, action, text string, form url.Values) {
				t.Helper()
				code, page := do(c, payment, action, form)
				require.Equal(t, http.StatusBadRequest, code, page)
				require.Contains(t, page, text)
			}

			// Two payments of 600 and 400; then goods for 500 go back.
			first := post("1000")
			early, late := pay(first, "600", "600"), pay(first, "400", "400")
			f.exec(`UPDATE `+side.name+`_payments SET paid_at=$2::date WHERE id=$1`, early, day(3))
			require.Equal(t, "PAID 0 open, 0 unused", status(first)+" "+agrees())
			require.Equal(t, http.StatusNotFound, c.do(http.MethodGet, base+"/0", nil, nil).Code)
			require.Equal(t, "POSTED", note(first, "500"))
			require.Equal(t, "PAID 0 open, 500 unused", status(first)+" "+agrees())
			require.Equal(t, "100.00 400.00", free(early)+" "+free(late), "the latest payment first")
			// Yesterday the invoice was paid, and nothing was unused.
			f.exec(`UPDATE `+side.name+`_invoices SET posted_at=$2::date WHERE id=$1`, first, day(5))
			f.exec(`UPDATE `+side.name+`_payments SET paid_at=$2::date WHERE id=$1`, late, day(3))
			yesterday, err := map[string]func(context.Context, sqlc.DBTX, int64, *int64, time.Time) (aging.Buckets, error){"ar": aging.Receivables, "ap": aging.Payables}[side.name](t.Context(), f.pool, company, nil, today.AddDate(0, 0, -1))
			require.NoError(t, err)
			require.Equal(t, aging.Buckets{}, yesterday)
			require.Equal(t, "DRAFT", note(first, "500.01"), "more than was paid")
			require.Contains(t, c.do(http.MethodGet, base, nil, nil).Body.String(), fmt.Sprintf("%s/%d", base, late))

			// A payment of too much is the same.
			second := post("700")
			over := pay(second, "150", "50")
			require.Equal(t, "650 open, 600 unused", agrees())
			require.Equal(t, "100.00", free(over))

			// It is used for an open invoice of the same party.
			form := func(invoice int64, amount string) url.Values {
				return url.Values{"invoice_id": {fmt.Sprint(invoice)}, "amount": {amount}}
			}
			refused(late, "settle", "More than is left", form(second, "400.01"))
			refused(late, "settle", "above zero", form(second, "0"))
			refused(late, "settle", "above zero", form(second, "5.5555"))
			refused(late, "settle", "unclear", form(second, "1.000"))
			refused(late, "settle", "open invoice of the same party", form(first, "10"))
			refused(late, "settle", "open invoice of the same party", form(0, "10"))
			require.EqualValues(t, 1, f.atOnce("clerk", fmt.Sprintf("%s/%d/settle", base, late), form(second, "300")), "a double click uses it once")
			require.Equal(t, "POSTED 350 open, 300 unused", status(second)+" "+agrees())
			code, page := do(c, over, "settle", form(second, "100"))
			require.Equal(t, http.StatusSeeOther, code, page)
			code, page = do(c, early, "settle", form(second, "100"))
			require.Equal(t, http.StatusSeeOther, code, page)
			require.Equal(t, "POSTED 150 open, 100 unused", status(second)+" "+agrees())
			third := post("60")
			do(c, late, "settle", form(third, "60"))
			require.Equal(t, "PAID 150 open, 40 unused", status(third)+" "+agrees())

			// The rest is paid back, which is recorded with a journal; a mistake is taken back.
			paidBack := func(amount, on, why string) url.Values {
				return url.Values{"amount": {amount}, "day": {on}, "note": {why}}
			}
			refused(late, "refund", "More than is left", paidBack("41", day(0), "asked"))
			refused(late, "refund", "Give a reason", paidBack("40", day(0), " "))
			refused(late, "refund", "between the payment and today", paidBack("40", day(-1), "asked"))
			refused(late, "refund", "between the payment and today", paidBack("40", day(4), "asked"))
			cash := f.balance(ledger["CASH"])
			require.EqualValues(t, 1, f.atOnce("clerk", fmt.Sprintf("%s/%d/refund", base, late), paidBack("30", day(0), "asked")))
			require.Equal(t, "150 open, 10 unused", agrees())
			require.InDelta(t, -30*sign, f.balance(ledger["CASH"])-cash, 0.001)
			refund := f.id(`SELECT id FROM `+side.name+`_payments WHERE refunds_id=$1`, late)
			require.Equal(t, http.StatusOK, c.do(http.MethodGet, "/finance/"+side.name+"/payments", nil, nil).Code)
			reversal := func(payment int64) string {
				return c.do(http.MethodPost, fmt.Sprintf("/finance/%s/payment-reversals/%d", side.name, payment), url.Values{"day": {day(0)}, "reason": {"bounced"}}, nil).Body.String()
			}
			require.Contains(t, reversal(late), "take that back first")
			require.NotContains(t, c.do(http.MethodGet, "/finance/"+side.name+"/payments", nil, nil).Body.String(), fmt.Sprintf("payment-reversals/%d\"", refund))
			undo := fmt.Sprintf("refunds/%d/reverse", refund)
			refused(late, undo, "Give a reason", nil)
			require.Contains(t, c.do(http.MethodGet, fmt.Sprintf("%s/%d", base, late), nil, nil).Body.String(), undo)
			require.EqualValues(t, 1, f.atOnce("clerk", fmt.Sprintf("%s/%d/%s", base, late, undo), url.Values{"note": {"typo"}}))
			require.Equal(t, "150 open, 40 unused", agrees())
			require.InDelta(t, 0, f.balance(ledger["CASH"])-cash, 0.001)
			require.NotContains(t, c.do(http.MethodGet, fmt.Sprintf("%s/%d", base, late), nil, nil).Body.String(), undo)

			// The payment bounces after all: what its money settled is open again, and only that.
			require.Empty(t, reversal(late))
			require.Equal(t, "PAID POSTED POSTED", status(first)+" "+status(second)+" "+status(third))
			require.Equal(t, "510 open, 0 unused", agrees())
			require.Equal(t, http.StatusNotFound, c.do(http.MethodGet, fmt.Sprintf("%s/%d", base, late), nil, nil).Code)

			require.EqualValues(t, 6, f.id(`SELECT COUNT(*) FROM audit_logs WHERE entity=$1 AND action IN ('settle','refund','refund-reversed') AND company_id=$2 AND actor_id=$3`, side.name+"_payment", company, user))

			// On every day the ageing shows what the ledger does, also when the bank says today that a
			// payment bounced before its money was moved.
			dated := func(invoice int64, back int) {
				f.exec(`UPDATE `+side.name+`_invoices SET posted_at=$2::date WHERE id=$1`, invoice, day(back))
				f.exec(`UPDATE journal_entries SET date=$1::date WHERE id=(SELECT MAX(l.je_id) FROM journal_lines l WHERE l.account_id=$2)`, day(back), ledger[side.control])
			}
			of := map[string]func(context.Context, sqlc.DBTX, int64, *int64, time.Time) (aging.Buckets, error){"ar": aging.Receivables, "ap": aging.Payables}[side.name]
			var before [13]float64
			for back := range before { // earlier parts of this test moved days without their journals
				open, err := of(t.Context(), f.pool, company, nil, today.AddDate(0, 0, -back))
				require.NoError(t, err)
				before[back] = open.Total() - sign*float64(f.id(`SELECT COALESCE(SUM(l.debit-l.credit),0)::bigint FROM journal_lines l JOIN journal_entries e ON e.id=l.je_id WHERE l.account_id=$1 AND e.date<=$2::date AND e.status='POSTED'`, ledger[side.control], day(back)))
			}
			everyDay := func(when string) {
				t.Helper()
				for back := range before {
					open, err := of(t.Context(), f.pool, company, nil, today.AddDate(0, 0, -back))
					require.NoError(t, err)
					books := sign * float64(f.id(`SELECT COALESCE(SUM(l.debit-l.credit),0)::bigint FROM journal_lines l JOIN journal_entries e ON e.id=l.je_id WHERE l.account_id=$1 AND e.date<=$2::date AND e.status='POSTED'`, ledger[side.control], day(back)))
					require.InDelta(t, books+before[back], open.Total(), 0.005, "%s, %d days ago", when, back)
				}
			}
			old := post("100")
			dated(old, 10)
			bounced := payOn(old, "100", "100", 9)
			everyDay("paid")
			require.Equal(t, "POSTED", note(old, "100"))
			fresh, further := post("60"), post("40")
			do(c, bounced, "settle", form(fresh, "60"))
			everyDay("moved")
			w := c.do(http.MethodPost, fmt.Sprintf("/finance/%s/payment-reversals/%d", side.name, bounced), url.Values{"day": {day(5)}, "reason": {"bounced"}}, nil)
			require.Equal(t, http.StatusSeeOther, w.Code, w.Body.String())
			require.Equal(t, "PAID POSTED", status(old)+" "+status(fresh))
			everyDay("reversed")

			// The money of a payment goes to an invoice while somebody takes the payment back, who knows
			// only the invoices that it had.
			again := pay(post("50"), "100", "50")
			first50 := f.id(`SELECT `+side.name+`_invoice_id FROM `+side.name+`_payment_allocations WHERE `+side.name+`_payment_id=$1`, again)
			hold, err := f.pool.Begin(t.Context())
			require.NoError(t, err)
			defer func() { _ = hold.Rollback(t.Context()) }()
			_, err = hold.Exec(t.Context(), `SELECT 1 FROM `+side.name+`_invoices WHERE id=$1 FOR UPDATE`, first50)
			require.NoError(t, err)
			done := make(chan int, 1)
			go func() {
				done <- c.do(http.MethodPost, fmt.Sprintf("/finance/%s/payment-reversals/%d", side.name, again), url.Values{"day": {day(0)}, "reason": {"bounced"}}, nil).Code
			}()
			f.waitForLock()
			clerk2 := f.signIn("clerk")
			code, page = do(clerk2, again, "settle", form(further, "40"))
			require.Equal(t, http.StatusSeeOther, code, page)
			require.Equal(t, "PAID", status(further))
			require.NoError(t, hold.Commit(t.Context()))
			require.Equal(t, http.StatusSeeOther, <-done)
			require.Equal(t, "POSTED", status(further), "nothing pays it any more")
			agrees()
			everyDay("reversed while it was used")

			// Money of a payment that is dated ahead is not moved before it was there.
			ahead := pay(post("50"), "100", "50")
			f.exec(`UPDATE `+side.name+`_payments SET paid_at=NOW()+INTERVAL '2 days' WHERE id=$1`, ahead)
			do(c, ahead, "settle", form(post("30"), "30"))
			require.Equal(t, "0", f.text(`SELECT COUNT(*)::text FROM `+side.name+`_payment_allocations a JOIN `+side.name+`_payments p ON p.id=a.`+side.name+`_payment_id WHERE p.id=$1 AND a.applied_on<p.paid_at::date`, ahead))
			require.Equal(t, "1", f.text(`SELECT COUNT(applied_on)::text FROM `+side.name+`_payment_allocations WHERE `+side.name+`_payment_id=$1`, ahead))
			f.exec(`UPDATE `+side.name+`_payments SET paid_at=NOW() WHERE id=$1`, ahead) // as its journal, which stayed
			f.exec(`UPDATE `+side.name+`_payment_allocations SET applied_on=CURRENT_DATE WHERE `+side.name+`_payment_id=$1 AND applied_on IS NOT NULL`, ahead)

			// Somebody records a refund while somebody else takes the payment back: one of the two is
			// told why not, and neither waits for the other for ever.
			for range 12 {
				both := pay(post("50"), "100", "50")
				var people sync.WaitGroup
				for who, call := range map[*sweepClient]func(who *sweepClient) *httptest.ResponseRecorder{
					c: func(who *sweepClient) *httptest.ResponseRecorder {
						return who.do(http.MethodPost, fmt.Sprintf("/finance/%s/payment-reversals/%d", side.name, both), url.Values{"day": {day(0)}, "reason": {"bounced"}}, nil)
					},
					clerk2: func(who *sweepClient) *httptest.ResponseRecorder {
						return who.do(http.MethodPost, fmt.Sprintf("%s/%d/refund", base, both), paidBack("50", day(0), "asked"), nil)
					},
				} {
					people.Go(func() { assert.NotContains(t, call(who).Body.String(), "unexpected error") })
				}
				people.Wait()
			}
			agrees()

			// Others see and change nothing.
			extra := pay(second, "15", "5")
			names := "finance." + side.name + ".view"
			f.user("reader"+side.name, company, names)
			f.user("stranger"+side.name, stranger, names, "finance.ar.edit", "finance.ap.payment")
			reader, foreign := f.signIn("reader"+side.name), f.signIn("stranger"+side.name)
			require.NotContains(t, reader.do(http.MethodGet, fmt.Sprintf("%s/%d", base, extra), nil, nil).Body.String(), "/settle")
			require.Equal(t, http.StatusNotFound, foreign.do(http.MethodGet, fmt.Sprintf("%s/%d", base, extra), nil, nil).Code)
			require.NotContains(t, foreign.do(http.MethodGet, base, nil, nil).Body.String(), fmt.Sprintf("%s/%d", base, extra))
			for who, code := range map[*sweepClient]int{reader: http.StatusForbidden, foreign: http.StatusNotFound} {
				for action, form := range map[string]url.Values{"settle": form(second, "1"), "refund": paidBack("1", day(0), "x")} {
					got, _ := do(who, extra, action, form)
					require.Equal(t, code, got, action)
				}
			}
			require.Equal(t, "10.00", free(extra))
		})
	}

	require.Contains(t, c.do(http.MethodGet, fmt.Sprintf("/finance/ar/customer-statement?customer=%d", customer), nil, nil).Body.String(), "Money paid back")

	core := newHTTPSuiteFor(t, "v0.10-core")
	other, _, _ := core.company("C")
	_, clerk := core.everything("clerk", other)
	require.Equal(t, http.StatusNotFound, clerk.do(http.MethodGet, "/finance/ar/credits", nil, nil).Code)
}
