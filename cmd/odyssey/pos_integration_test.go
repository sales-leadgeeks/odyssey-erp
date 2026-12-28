//go:build integration

package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

// tillSuite is a company with a terminal at a warehouse, a taxed product A at
// 100.00 and an untaxed B at 5.00, and a cashier, a manager and a viewer.
type tillSuite struct {
	*stockSuite
	terminal, cashierID, managerID int64
	accounts                       []int64 // cash, revenue, tax
	cashier, manager               *sweepClient
}

func newTillSuite(t *testing.T) *tillSuite { return newTillSuiteFor(t, "full") }

func newTillSuiteFor(t *testing.T, profile string) *tillSuite {
	f := &tillSuite{stockSuite: newStockSuiteFor(t, profile)}
	f.cashierID, f.managerID = f.user("cashier", f.company, "pos.sell"), f.user("manager", f.company, "pos.manage")
	f.user("viewer", f.company, "pos.view")
	for product, rate := range map[int64]float64{f.a: 11.5, f.b: 0} {
		f.exec(`UPDATE products SET price=$2, tax_id=(SELECT id FROM taxes WHERE code=$3) WHERE id=$1`, product, map[int64]float64{f.a: 100, f.b: 5}[product],
			f.text(`INSERT INTO taxes(code,name,rate) VALUES($1,'x',$2) RETURNING code`, fmt.Sprintf("T%v-%s", rate, f.suffix), rate))
	}
	f.stock(f.a, 10, 40)
	f.stock(f.b, 10, 2)
	f.terminal = f.id(`INSERT INTO pos_terminals(company_id,code,name,warehouse_id) VALUES($1,'K1','Kasir',$2) RETURNING id`, f.company, f.warehouse)
	for _, m := range []struct{ module, key, kind string }{{"POS", "pos.cash", "ASSET"}, {"POS", "pos.sales", "REVENUE"}, {"AR", "ar.invoice.tax", "LIABILITY"}} {
		account := f.id(`INSERT INTO accounts(code,name,type) VALUES($1,'Suite',$2::account_type) RETURNING id`, m.key[len(m.key)-4:]+f.suffix[8:], m.kind)
		f.exec(`INSERT INTO account_mappings(module,key,account_id) VALUES($1,$2,$3) ON CONFLICT (module, key, company_id) DO UPDATE SET account_id=$3`, m.module, m.key, account)
		f.accounts = append(f.accounts, account)
	}
	// Money of cards stays with the till, unless a test chooses an account for it.
	f.exec(`DELETE FROM account_mappings WHERE key IN ('pos.card','pos.transfer')`)
	f.cashier, f.manager = f.signIn("cashier"), f.signIn("manager")
	return f
}

func (f *tillSuite) call(c *sweepClient, path, body string) *httptest.ResponseRecorder {
	return c.sendJSON(http.MethodPost, "/pos"+path, body)
}

// did calls and returns the id of what was made.
func (f *tillSuite) did(c *sweepClient, path, body string) int64 {
	f.t.Helper()
	w := f.call(c, path, body)
	require.Less(f.t, w.Code, 300, w.Body.String())
	var out struct{ ID int64 }
	require.NoError(f.t, json.Unmarshal(w.Body.Bytes(), &out))
	return out.ID
}

func (f *tillSuite) refused(c *sweepClient, code int, reason, path, body string) {
	f.t.Helper()
	w := f.call(c, path, body)
	require.Equal(f.t, code, w.Code, w.Body.String())
	require.Contains(f.t, w.Body.String(), reason)
}

func (f *tillSuite) open(c *sweepClient, terminal int64, float string) int64 {
	return f.did(c, fmt.Sprintf("/terminals/%d/open", terminal), `{"opening_float":`+float+`}`)
}

func (f *tillSuite) sell(c *sweepClient, session int64, lines string) int64 {
	return f.did(c, "/tickets", fmt.Sprintf(`{"session_id":%d,"lines":[%s]}`, session, lines))
}

func (f *tillSuite) line(product int64, quantity int) string {
	return fmt.Sprintf(`{"product_id":%d,"quantity":%d}`, product, quantity)
}

func pay(method string, cents int64, key string) string {
	return fmt.Sprintf(`{"method":%q,"amount_cents":%d,"idempotency_key":%q}`, method, cents, key)
}

// books is what the till has posted since the suite began: cash, revenue, tax.
func (f *tillSuite) books() string {
	return f.text(`SELECT STRING_AGG(COALESCE((SELECT SUM(l.debit-l.credit) FROM journal_lines l WHERE l.account_id=a.id),0)::float8::text, ' ' ORDER BY a.at) FROM UNNEST($1::bigint[]) WITH ORDINALITY a(id,at)`, f.accounts)
}

func (f *tillSuite) status(ticket int64) string {
	return f.text(`SELECT status||' '||COALESCE((SELECT SUM(amount)::float8 FROM pos_payments WHERE ticket_id=t.id),0) FROM pos_tickets t WHERE id=$1`, ticket)
}

func TestTheTillSellsAndGivesBack(t *testing.T) {
	f := newTillSuite(t)
	sessions := func() int64 { return f.id(`SELECT COUNT(*) FROM pos_sessions WHERE company_id=$1`, f.company) }

	// Looking at the catalog creates nothing.
	for _, name := range []string{"viewer", "cashier", "manager"} {
		w := f.signIn(name).do(http.MethodGet, "/pos/catalog", nil, nil)
		require.Equal(t, http.StatusOK, w.Code)
		require.Contains(t, w.Body.String(), `"tax_basis_points":1150`)
	}
	require.Zero(t, sessions())

	// Who may only look does not sell, and who sells does not refund.
	viewer := f.signIn("viewer")
	require.Equal(t, http.StatusForbidden, f.call(viewer, fmt.Sprintf("/terminals/%d/open", f.terminal), `{}`).Code)
	require.Equal(t, http.StatusForbidden, f.call(f.cashier, "/tickets/999999999/refund", `{"reason":"x"}`).Code)
	require.Equal(t, http.StatusForbidden, f.call(f.cashier, "/terminals", `{"code":"X","name":"X"}`).Code)

	session := f.open(f.cashier, f.terminal, "200.50")
	require.Equal(t, session, f.open(f.cashier, f.terminal, "0"), "the drawer is open already")
	f.refused(f.manager, http.StatusConflict, "Another cashier", fmt.Sprintf("/terminals/%d/open", f.terminal), `{}`)
	require.EqualValues(t, 1, sessions())

	// Price and tax are those of the product data, whatever the till sends.
	f.refused(f.cashier, http.StatusConflict, "price of a product has changed", "/tickets", fmt.Sprintf(`{"session_id":%d,"lines":[{"product_id":%d,"quantity":1,"unit_price_cents":1}]}`, session, f.a))
	f.refused(f.cashier, http.StatusBadRequest, "amount cannot be used", "/tickets", fmt.Sprintf(`{"session_id":%d,"lines":[%s]}`, session, `{"product_id":`+fmt.Sprint(f.a)+`,"quantity":9000000000000000000}`))
	f.refused(f.cashier, http.StatusBadRequest, "Only a manager", "/tickets", fmt.Sprintf(`{"session_id":%d,"lines":[{"product_id":%d,"quantity":1,"discount_cents":9999}]}`, session, f.a))
	sale := f.did(f.cashier, "/tickets", fmt.Sprintf(`{"session_id":%d,"total_cents":1,"tax_cents":0,"lines":[{"product_id":%d,"quantity":2,"unit_price_cents":10000,"tax_cents":0},%s]}`, session, f.a, f.line(f.b, 1)))
	require.Equal(t, "205 23 228 DRAFT", f.text(`SELECT subtotal::float8||' '||tax_amount::float8||' '||total::float8||' '||status FROM pos_tickets WHERE id=$1`, sale))
	payments := fmt.Sprintf("/tickets/%d/payments", sale)

	// Part by card, the rest in cash. Nothing is posted before it is complete.
	f.did(f.cashier, payments, pay("CARD", 10000, "one"))
	f.refused(f.cashier, http.StatusBadRequest, "amount cannot be used", payments, pay("CASH", 12801, "two"))
	require.Equal(t, "DRAFT 100", f.status(sale))
	require.Equal(t, "0 0 0", f.books())
	require.Contains(t, f.call(f.cashier, payments, pay("CARD", 10000, "one")).Body.String(), `"ticket_status":"DRAFT"`)
	paid := f.did(f.cashier, payments, pay("CASH", 12800, "two"))
	require.Equal(t, "COMPLETED 228", f.status(sale))
	require.Equal(t, paid, f.did(f.cashier, payments, pay("CASH", 12800, "two")), "the same key is the same payment")
	require.Contains(t, f.call(f.cashier, payments, pay("CARD", 1, "two")).Body.String(), `"method":"CASH","amount_cents":12800`, "what was recorded, not what is sent now")
	require.Equal(t, "228 -205 -23", f.books())
	require.Equal(t, "8@40", f.have(f.a))
	require.Equal(t, "9@2", f.have(f.b))

	// A refund reverses all of it and says which drawer paid.
	refund := fmt.Sprintf("/tickets/%d/refund", sale)
	f.refused(f.manager, http.StatusBadRequest, "reason for the refund", refund, `{"reason":" "}`)
	f.stock(f.a, 8, 60) // something dearer has arrived
	f.did(f.manager, refund, `{"reason":"broken"}`)
	require.Equal(t, "REFUNDED 228", f.status(sale))
	require.Equal(t, "0 0 0", f.books())
	require.Equal(t, "10@56", f.have(f.a), "8 at 60 and 2 at 40")
	f.refused(f.manager, http.StatusBadRequest, "current status", refund, `{"reason":"again"}`)
	require.Contains(t, f.call(f.cashier, payments, pay("CASH", 12800, "two")).Body.String(), `"ticket_status":"REFUNDED"`, "a till that asks late learns that this is no sale any more")
	require.Equal(t, fmt.Sprintf("%d 128 broken %d", session, f.managerID), f.text(`SELECT session_id||' '||cash_amount::float8||' '||reason||' '||created_by FROM pos_refunds WHERE ticket_id=$1`, sale))

	// Another sale, a ticket nobody pays, and one that is paid in part.
	second := f.sell(f.cashier, session, f.line(f.b, 2))
	f.did(f.cashier, fmt.Sprintf("/tickets/%d/payments", second), pay("CASH", 1000, "k"))
	left := f.sell(f.cashier, session, f.line(f.b, 1))
	part := f.sell(f.cashier, session, f.line(f.b, 3))
	f.did(f.cashier, fmt.Sprintf("/tickets/%d/payments", part), pay("CASH", 500, "k"))
	closing := fmt.Sprintf("/sessions/%d/close", session)
	for range 20 {
		f.sell(f.cashier, session, f.line(f.b, 1))
	}
	number := f.text(`SELECT number FROM pos_tickets WHERE id=$1`, part)
	f.refused(f.cashier, http.StatusBadRequest, "paid in part", closing, `{"closing_amount":215.5}`)
	f.refused(f.cashier, http.StatusBadRequest, "("+number+")", closing, `{"closing_amount":215.5}`)
	recent := func(query string) string {
		return viewer.do(http.MethodGet, "/pos/tickets/recent"+query, nil, nil).Body.String()
	}
	require.Contains(t, recent(""), number, "it is in the way, so it is listed however old it is")
	sold := f.text(`SELECT number FROM pos_tickets WHERE id=$1`, sale)
	require.NotContains(t, recent(""), sold)
	require.Contains(t, recent("?number="+sold), sold)
	f.did(f.manager, fmt.Sprintf("/tickets/%d/refund", part), `{"reason":"left"}`)
	require.Equal(t, "VOID 5", f.status(part))
	require.Equal(t, "10 -10 0", f.books(), "only the second sale")
	f.refused(f.cashier, http.StatusBadRequest, "closing_amount is required", closing, `{}`)
	w := f.call(f.cashier, closing, `{"closing_amount":210}`)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Contains(t, w.Body.String(), `"expected_cents":21050`, "the float and the second sale; both refunds were paid out")
	require.Contains(t, w.Body.String(), `"variance_cents":-50`)
	require.Equal(t, "VOID 0", f.status(left))
	f.refused(f.cashier, http.StatusBadRequest, "Open your till session", closing, `{"closing_amount":1}`)
	f.refused(f.cashier, http.StatusBadRequest, "Open your till session", "/tickets", fmt.Sprintf(`{"session_id":%d,"lines":[%s]}`, session, f.line(f.b, 1)))

	// With the drawer closed there is no cash to give back.
	f.refused(f.manager, http.StatusBadRequest, "Open a session on this terminal", fmt.Sprintf("/tickets/%d/refund", second), `{"reason":"x"}`)
	next := f.open(f.manager, f.terminal, "0")
	f.did(f.manager, fmt.Sprintf("/tickets/%d/refund", second), `{"reason":"x"}`)
	require.Contains(t, f.call(f.manager, fmt.Sprintf("/sessions/%d/close", next), `{"closing_amount":-0.0}`).Body.String(), `"expected_cents":-1000`)
	require.Equal(t, "0 0 0", f.books())
}

// TestARefusedPaymentSavesNothing: stock, account and period are checked while
// the money is taken, not after it.
func TestARefusedPaymentSavesNothing(t *testing.T) {
	f := newTillSuite(t)
	session := f.open(f.cashier, f.terminal, "0")
	untaxed := f.id(`INSERT INTO products(sku,name,category_id,unit_id,price,company_id) SELECT 'N'||$1,'N',category_id,unit_id,5,company_id FROM products WHERE id=$2 RETURNING id`, f.suffix, f.a)
	f.refused(f.cashier, http.StatusBadRequest, "has no tax yet", "/tickets", fmt.Sprintf(`{"session_id":%d,"lines":[%s]}`, session, f.line(untaxed, 1)))
	f.refused(f.cashier, http.StatusBadRequest, "not in the currency", "/tickets", fmt.Sprintf(`{"session_id":%d,"currency":"USD","lines":[%s]}`, session, f.line(f.b, 1)))

	sale := f.sell(f.cashier, session, f.line(f.b, 2))
	payment := func(code int, reason string) {
		t.Helper()
		f.refused(f.cashier, code, reason, fmt.Sprintf("/tickets/%d/payments", sale), pay("CASH", 1000, "k"))
		require.Equal(t, "DRAFT 0", f.status(sale))
		require.Equal(t, "0 0 0", f.books())
	}
	f.stock(f.b, 1, 2)
	payment(http.StatusBadRequest, "not enough stock")
	require.Equal(t, "1@2", f.have(f.b))
	f.stock(f.b, 10, 2)
	cash := f.text(`DELETE FROM account_mappings WHERE key='pos.cash' RETURNING account_id::text`)
	payment(http.StatusBadRequest, "not set up yet")
	require.Equal(t, "10@2", f.have(f.b))
	f.exec(`INSERT INTO account_mappings(module,key,account_id) VALUES('POS','pos.cash',$1::bigint)`, cash)
	f.did(f.cashier, fmt.Sprintf("/tickets/%d/payments", sale), pay("CASH", 1000, "k"))
	require.Equal(t, "COMPLETED 10", f.status(sale))

	// A device needs no settings of its own.
	f.did(f.manager, "/hardware", fmt.Sprintf(`{"TerminalID":%d,"DeviceType":"PRINTER"}`, f.terminal))
	require.Contains(t, f.manager.do(http.MethodGet, "/pos/tickets/recent", nil, nil).Body.String(), `"status":"COMPLETED"`)

	// Nobody of another company gets near it.
	other, _, _ := f.httpSuite.company("B")
	_, stranger := f.everything("stranger", other)
	for path, body := range map[string]string{
		fmt.Sprintf("/terminals/%d/open", f.terminal): `{}`,
		fmt.Sprintf("/sessions/%d/close", session):    `{"closing_amount":0}`,
		fmt.Sprintf("/tickets/%d/payments", sale):     pay("CASH", 1, "z"),
		fmt.Sprintf("/tickets/%d/refund", sale):       `{"reason":"x"}`,
	} {
		require.Equal(t, http.StatusNotFound, f.call(stranger, path, body).Code, path)
	}
	require.Equal(t, "COMPLETED 10", f.status(sale))
}

// TestTwoAtTheSameTill: whatever is pressed twice at once happens once, and a
// drawer is not counted while money goes into it.
func TestTwoAtTheSameTill(t *testing.T) {
	f := newTillSuite(t)
	session := f.open(f.cashier, f.terminal, "0")
	together := func(n int, call func(i int, c *sweepClient) int) (accepted int) {
		codes := make([]int, n)
		var wg sync.WaitGroup
		for i := range codes {
			c := f.signIn("manager")
			wg.Go(func() { codes[i] = call(i, c) })
		}
		wg.Wait()
		for _, code := range codes {
			require.Less(t, code, 500)
			if code < 300 {
				accepted++
			}
		}
		return accepted
	}
	sale := f.sell(f.cashier, session, f.line(f.b, 2))
	require.Equal(t, 1, together(6, func(i int, c *sweepClient) int {
		return f.call(c, fmt.Sprintf("/tickets/%d/payments", sale), pay("CASH", 1000, fmt.Sprint("key", i))).Code
	}))
	require.Equal(t, "COMPLETED 10", f.status(sale))
	require.Equal(t, 1, together(6, func(_ int, c *sweepClient) int {
		return f.call(c, fmt.Sprintf("/tickets/%d/refund", sale), `{"reason":"x"}`).Code
	}))
	require.Equal(t, "10@2", f.have(f.b))
	require.Equal(t, "0 0 0", f.books())

	tickets := make([]int64, 5)
	for i := range tickets {
		tickets[i] = f.sell(f.cashier, session, f.line(f.b, 1))
	}
	taken := together(6, func(i int, c *sweepClient) int {
		if i == 5 {
			return f.call(c, fmt.Sprintf("/sessions/%d/close", session), `{"closing_amount":0}`).Code
		}
		return f.call(c, fmt.Sprintf("/tickets/%d/payments", tickets[i]), pay("CASH", 500, "k")).Code
	})
	require.Equal(t, "CLOSED", f.text(`SELECT status FROM pos_sessions WHERE id=$1`, session))
	require.EqualValues(t, 5*(taken-1), f.id(`SELECT -variance::bigint FROM pos_sessions WHERE id=$1`, session), "every payment that was taken is expected in the drawer")
	require.EqualValues(t, 5*(taken-1), f.id(`SELECT COALESCE(SUM(p.amount),0)::bigint FROM pos_payments p WHERE p.ticket_id=ANY($1)`, tickets))
}

// TestTicketsOfTheEarlierReleaseCanBeRefunded: that one completed a ticket before
// its goods and its journal, and booked the tax as revenue.
func TestTicketsOfTheEarlierReleaseCanBeRefunded(t *testing.T) {
	f := newTillSuite(t)
	session := f.open(f.cashier, f.terminal, "0")
	ticket := func(number string) int64 {
		id := f.id(`INSERT INTO pos_tickets(company_id,session_id,number,currency,subtotal,tax_amount,total,status,created_by) VALUES($1,$2,$3,'IDR',100,11.5,111.5,'COMPLETED',$4) RETURNING id`, f.company, session, number, f.cashierID)
		f.exec(`INSERT INTO pos_ticket_lines(ticket_id,product_id,quantity,unit_price,tax_amount) VALUES($1,$2,1,100,11.5)`, id, f.a)
		f.exec(`INSERT INTO pos_payments(ticket_id,method,amount,idempotency_key) VALUES($1,'CASH',111.5,'k')`, id)
		return id
	}
	bare := ticket("bare")
	f.did(f.manager, fmt.Sprintf("/tickets/%d/refund", bare), `{"reason":"x"}`)
	require.Equal(t, "REFUNDED 111.5", f.status(bare))
	require.Equal(t, "10@40", f.have(f.a), "the goods had never left")
	require.Equal(t, "0 0 0", f.books())

	// Two sessions were open on one terminal. The money goes back to the drawer
	// it came from.
	twin := f.id(`INSERT INTO pos_sessions(company_id,terminal_id,cashier_id,status) VALUES($1,$2,$3,'OPEN') RETURNING id`, f.company, f.terminal, f.managerID)
	require.EqualValues(t, session, f.id(`SELECT session_id FROM pos_refunds WHERE ticket_id=$1`, bare))
	f.did(f.manager, fmt.Sprintf("/tickets/%d/refund", ticket("mine")), `{"reason":"x"}`)
	require.Zero(t, f.id(`SELECT COUNT(*) FROM pos_refunds WHERE session_id=$1`, twin))

	// Refunded by that release, out of the drawer of the sale and without a word.
	f.exec(`UPDATE pos_tickets SET status='REFUNDED' WHERE id=$1`, ticket("silent"))
	require.Contains(t, f.call(f.cashier, fmt.Sprintf("/sessions/%d/close", session), `{"closing_amount":0}`).Body.String(), `"variance_cents":0`)
}
