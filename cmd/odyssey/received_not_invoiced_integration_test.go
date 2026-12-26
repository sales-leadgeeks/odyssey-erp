//go:build integration

package main

import (
	"cmp"
	"fmt"
	"math/rand"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/finance/received"
)

// received returns the row of an order on the page: received, returned, invoiced, cleared, left, and whether it waits.
func (m *matchingSuite) received(order, receipt int64) (row string, key string) {
	m.t.Helper()
	overview, err := received.NewService(m.pool, nil).Overview(m.t.Context(), m.company, "")
	require.NoError(m.t, err)
	for _, o := range overview.Orders {
		if o.OrderID == order && o.ReceiptID == receipt {
			row, key = strings.Join([]string{o.Received, o.Returned, o.Invoiced, o.Cleared, o.Left, cmp.Or(o.WaitsFor, "-")}, " "), o.Key()
		}
	}
	// The page shows the ledger, whatever it finds by order.
	require.EqualValues(m.t, overview.Account, m.text(`SELECT COALESCE(SUM(l.credit-l.debit),0)::numeric(18,2)::text FROM journal_lines l WHERE l.account_id=$1 AND l.dim_company_id=$2`, m.ledger["GRIR"], m.company))
	return row, key
}

// sendBack returns goods of a receipt to the supplier, on the pages.
func (m *matchingSuite) sendBack(receipt int64, quantity string) int64 {
	m.t.Helper()
	line := m.text(`SELECT MIN(id)::text FROM grn_lines WHERE grn_id=$1`, receipt)
	m.clerk.tell(fmt.Sprintf("/procurement/grns/%d/return", receipt), url.Values{"reason": {"broken"}, "quantity_" + line: {quantity}})
	back := m.id(`SELECT COALESCE(MAX(id),0) FROM goods_return_grns WHERE grn_id=$1`, receipt)
	_, page := m.clerk.tell(fmt.Sprintf("/procurement/returns/%d/confirm", back), nil)
	require.Equal(m.t, "CONFIRMED", m.text(`SELECT status::text FROM goods_return_grns WHERE id=$1`, back), page)
	return back
}

// TestGoodsReceivedAndNotInvoiced: what each order has left, and clearing it.
func TestGoodsReceivedAndNotInvoiced(t *testing.T) {
	const page = received.Path
	m := newMatchingSuite(t)
	m.policy("100", "")
	product := m.product(m.company, "P")
	elsewhere, _, _ := m.httpSuite.company("B")
	_, stranger := m.everything("stranger", elsewhere)
	m.user("viewer", m.company, "finance.ap.view")
	viewer := m.signIn("viewer")
	show := func(c *sweepClient) string { return c.do(http.MethodGet, page, nil, nil).Body.String() }
	today := time.Now().Format(time.DateOnly)
	clearing := func(c *sweepClient, more url.Values, keys ...string) (int, string) {
		form := url.Values{"order": keys, "day": {today}, "reason": {"Harga lain"}, "once": {fmt.Sprint(rand.Int63())}}
		for k, v := range more {
			form[k] = v
		}
		return c.tell(page+"/clear", form)
	}
	number := func(order int64) string { return m.text(`SELECT number FROM pos WHERE id=$1`, order) }

	// Ten at 1000 arrive. The supplier bills 990 each: that is all there will be, and 100 are left.
	cheap := m.order(product, "10", "10x1000")
	row, _ := m.received(cheap, 0)
	require.Equal(t, "10000.00 0.00 0.00 0.00 10000.00 INVOICE", row)
	invoice := m.draft("po", cheap)
	m.bill(m.clerk, invoice, "10x990")
	require.Contains(t, m.status(invoice), "DRAFT")
	m.post(m.boss, invoice)
	row, key := m.received(cheap, 0)
	require.Equal(t, "10000.00 0.00 -9900.00 0.00 100.00 -", row)
	// Of another one 4 of 10 went back; six are billed, two of them too dear.
	partly := m.order(product, "", "10x1000")
	receipt := m.receive(partly, product, "10")
	m.sendBack(receipt, "4")
	row, _ = m.received(partly, 0)
	require.Equal(t, "10000.00 -4000.00 0.00 0.00 6000.00 INVOICE", row)
	invoice = m.draft("po", partly)
	m.bill(m.clerk, invoice, "6x1050")
	m.post(m.boss, invoice)
	row, dear := m.received(partly, 0)
	require.Equal(t, "10000.00 -4000.00 -6300.00 0.00 -300.00 -", row)
	// A bill that does not come, and a receipt without an order.
	late := m.order(product, "2", "2x1000")
	_, silent := m.received(late, 0)
	alone := m.id(`INSERT INTO grns(number,supplier_id,warehouse_id,status,received_at,note,company_id) VALUES('GRN-A'||$1,$2,$3,'DRAFT',NOW(),'',$4) RETURNING id`, m.suffix, m.supplier, m.warehouse, m.company)
	m.exec(`INSERT INTO grn_lines(grn_id,product_id,qty,unit_cost) VALUES($1,$2,2,1000)`, alone, product)
	m.clerk.tell(fmt.Sprintf("/procurement/grns/%d/post", alone), nil)
	row, free := m.received(0, alone)
	require.Equal(t, "2000.00 0.00 0.00 0.00 2000.00 INVOICE", row)
	// Settled orders are not on the page.
	settled := m.order(product, "3", "3x1000")
	invoice = m.draft("po", settled)
	m.post(m.boss, invoice)
	row, _ = m.received(settled, 0)
	require.Empty(t, row)
	require.NotContains(t, show(m.clerk), number(settled))
	require.Contains(t, show(m.clerk), number(cheap))
	require.Contains(t, show(m.clerk), "3.800,00", "100 less 300 and twice 2000")

	// Who may only look sees it and no form; another company sees nothing.
	require.Contains(t, show(viewer), number(cheap))
	require.NotContains(t, show(viewer), page+"/clear"+`" class`)
	require.NotContains(t, show(viewer), `name="order"`)
	require.Equal(t, http.StatusForbidden, viewer.do(http.MethodPost, page+"/clear", url.Values{"order": {key}, "day": {today}, "reason": {"x"}}, nil).Code)
	require.NotContains(t, show(stranger), number(cheap))
	code, _ := clearing(stranger, nil, key)
	require.Equal(t, http.StatusUnprocessableEntity, code)

	// Until the company has chosen an account nothing can be cleared.
	m.exec(`DELETE FROM account_mappings WHERE key='grn.variance'`) // of another suite
	_, said := clearing(m.clerk, nil, key)
	require.Contains(t, said, "account for this posting is not set up")
	variance := m.id(`INSERT INTO accounts(code,name,type) VALUES($1,'Selisih','EXPENSE') RETURNING id`, "V"+m.suffix[6:])
	m.mapping("GRN", "grn.variance", variance)
	for want, more := range map[string]url.Values{
		"Enter the reason": {"reason": {" "}}, "The day has not come yet": {"day": {time.Now().AddDate(0, 0, 3).Format(time.DateOnly)}}, "choose that day or a later one": {"day": {time.Now().AddDate(0, 0, -3).Format(time.DateOnly)}}, "Enter the day": {"day": {"x"}},
	} {
		code, said = clearing(m.clerk, more, key)
		require.Equal(t, http.StatusUnprocessableEntity, code, want)
		require.Contains(t, said, want)
		require.Contains(t, said, `value="`+key+`" aria-label="`+number(cheap)+`" checked`, "what was chosen stays")
	}
	code, said = clearing(m.clerk, nil)
	require.Equal(t, http.StatusUnprocessableEntity, code)
	require.Contains(t, said, "Choose the orders to clear")
	_, said = clearing(m.clerk, nil, strings.Replace(key, "100.00", "101.00", 1))
	require.Contains(t, said, "It has changed since")
	_, said = clearing(m.clerk, nil, key, free)
	require.Contains(t, said, "still waits for an invoice")
	require.Zero(t, m.balance(variance), "all or none")

	// Less was billed: a gain. More was billed: a loss. Whoever presses twice, or at the same moment, clears once.
	form := url.Values{"order": {key, dear}, "day": {today}, "reason": {"Harga lain"}, "once": {"one"}}
	require.Equal(t, 1, m.atOnce("clerk", page+"/clear", form))
	m.clerk.quiet()
	require.EqualValues(t, 200, m.balance(variance), "300 more less 100 less")
	row, _ = m.received(cheap, 0)
	require.Empty(t, row)
	_, said = clearing(m.clerk, nil, key)
	require.Contains(t, said, "It has changed since")
	_, said = clearing(m.clerk, url.Values{"no_invoice": {"1"}}, free, silent)
	require.Contains(t, said, "2 orders cleared")
	require.EqualValues(t, -3800, m.balance(variance))
	require.Zero(t, m.balance(m.ledger["GRIR"]))
	require.Equal(t, "clear 4", m.text(`SELECT action||' '||COUNT(*) FROM audit_logs WHERE company_id=$1 AND entity='grir_clearing' GROUP BY action`, m.company))

	// The invoice comes after all: the order has something left again, below zero.
	invoice = m.draft("po", late)
	m.post(m.boss, invoice)
	row, _ = m.received(late, 0)
	require.Equal(t, "2000.00 0.00 -2000.00 -2000.00 -2000.00 -", row)
	// So the clearing is taken back.
	last := m.text(`SELECT id::text FROM grir_clearings WHERE po_id=$1`, late)
	require.Contains(t, show(m.clerk), page+"/clearings/"+last+"/undo")
	undo := page + "/clearings/" + last + "/undo"
	require.Equal(t, http.StatusForbidden, viewer.do(http.MethodPost, undo, url.Values{"reason": {"x"}}, nil).Code)
	require.Equal(t, http.StatusNotFound, stranger.do(http.MethodPost, undo, url.Values{"reason": {"x"}}, nil).Code)
	_, said = m.clerk.tell(undo, nil)
	require.Contains(t, said, "Enter the reason")
	require.Equal(t, 1, m.atOnce("clerk", undo, url.Values{"reason": {"Tagihan datang"}}))
	m.clerk.quiet()
	row, _ = m.received(late, 0)
	require.Empty(t, row)
	require.Zero(t, m.balance(m.ledger["GRIR"]))
	require.EqualValues(t, -1800, m.balance(variance))
	require.Contains(t, show(m.clerk), "Tagihan datang")

	// An entry by hand on the account belongs to no order, and is named.
	require.NotContains(t, show(m.clerk), "Entries that belong to no order")
	journal := m.id(`INSERT INTO journal_entries(period_id,date,source_module,source_id,memo,posted_by,status,company_id) SELECT period_id,date,'MANUAL',gen_random_uuid(),'x',posted_by,'POSTED',company_id FROM journal_entries WHERE company_id=$1 ORDER BY id DESC LIMIT 1 RETURNING id`, m.company)
	m.exec(`INSERT INTO journal_lines(je_id,account_id,debit,credit,dim_company_id) VALUES($1,$2,0,55,$4),($1,$3,55,0,$4)`, journal, m.ledger["GRIR"], variance, m.company)
	require.Contains(t, show(m.clerk), "Entries that belong to no order")

	// Clearings have reasons that a step back may not lose.
	down, err := os.ReadFile("../../migrations/000247_received_not_invoiced.down.sql")
	require.NoError(t, err)
	_, err = m.pool.Exec(t.Context(), string(down))
	require.ErrorContains(t, err, "keep a copy")
}

// TestWhatIsLeftIsWhatTheDocumentsSay: receipts, returns, invoices, voids and clearings in any order.
func TestWhatIsLeftIsWhatTheDocumentsSay(t *testing.T) {
	m := newMatchingSuite(t)
	m.policy("100", "")
	m.mapping("GRN", "grn.variance", m.id(`INSERT INTO accounts(code,name,type) VALUES($1,'Selisih','EXPENSE') RETURNING id`, "V"+m.suffix[6:]))
	product, random := m.product(m.company, "P"), rand.New(rand.NewSource(11))
	var orders []int64
	for range 4 {
		orders = append(orders, m.order(product, "", "40x1000"))
	}
	done := map[string]int{}
	for i := range 90 {
		order := orders[random.Intn(len(orders))]
		what := []string{"receive", "receive", "return", "invoice", "invoice", "void", "clear"}[random.Intn(7)]
		switch what {
		case "receive":
			if m.id(`SELECT COALESCE(SUM(l.qty),0)::bigint FROM grns g JOIN grn_lines l ON l.grn_id=g.id WHERE g.po_id=$1`, order) > 34 {
				continue
			}
			m.receive(order, product, fmt.Sprint(1+random.Intn(5)))
		case "return":
			receipt := m.id(`SELECT COALESCE(MAX(g.id),0) FROM grns g JOIN grn_lines l ON l.grn_id=g.id WHERE g.po_id=$1 AND l.qty>1+COALESCE((SELECT SUM(x.quantity_returned) FROM goods_return_grn_lines x WHERE x.grn_line_id=l.id),0)`, order)
			if receipt == 0 {
				continue
			}
			m.sendBack(receipt, "1")
		case "invoice":
			before := m.id(`SELECT COALESCE(MAX(id),0) FROM ap_invoices`)
			invoice := m.draft("po", order)
			if invoice == before {
				continue
			}
			m.bill(m.clerk, invoice, m.text(`SELECT quantity::int::text FROM ap_invoice_lines WHERE ap_invoice_id=$1`, invoice)+"x"+fmt.Sprint(900+random.Intn(200)))
			m.post(m.boss, invoice)
			require.Contains(t, m.status(invoice), "POSTED")
		case "void":
			invoice := m.id(`SELECT COALESCE(MAX(id),0) FROM ap_invoices WHERE po_id=$1 AND status='POSTED'`, order)
			if invoice == 0 {
				continue
			}
			m.clerk.tell(fmt.Sprintf("/finance/ap/invoices/%d/void", invoice), url.Values{"reason": {"x"}, "void_reason": {"x"}})
		case "clear":
			_, key := m.received(order, 0)
			if key == "" {
				continue
			}
			_, said := m.clerk.tell(received.Path+"/clear", url.Values{"order": {key}, "day": {time.Now().Format(time.DateOnly)}, "reason": {"x"}, "no_invoice": {"1"}})
			require.Contains(t, said, "orders cleared")
		}
		done[what]++
		for _, order := range orders {
			want := m.text(`SELECT ROUND(COALESCE((SELECT SUM(l.qty*l.unit_cost) FROM grns g JOIN grn_lines l ON l.grn_id=g.id WHERE g.po_id=$1 AND g.status='POSTED'),0)
				-COALESCE((SELECT SUM(x.quantity_returned*1000) FROM goods_return_grns r JOIN grns g ON g.id=r.grn_id JOIN goods_return_grn_lines x ON x.goods_return_grn_id=r.id WHERE g.po_id=$1 AND r.status='CONFIRMED'),0)
				-COALESCE((SELECT SUM(i.total) FROM ap_invoices i WHERE i.po_id=$1 AND i.status='POSTED'),0)
				-COALESCE((SELECT SUM(c.amount) FROM grir_clearings c WHERE c.po_id=$1 AND c.undone_at IS NULL),0),2)::text`, order)
			row, _ := m.received(order, 0)
			if row == "" {
				row = "0 0 0 0 0.00"
			}
			require.Equal(t, want, strings.Fields(row)[4], "step %d: %s", i, what)
		}
	}
	t.Log(done)
	for _, what := range []string{"receive", "return", "invoice", "void", "clear"} {
		require.GreaterOrEqual(t, done[what], 3, "%s: %v", what, done)
	}
	overview, err := received.NewService(m.pool, nil).Overview(t.Context(), m.company, "")
	require.NoError(t, err)
	require.False(t, overview.Different, "all of it belongs to orders")
}

// TestAnOrderWaitsForGoodsAsWell: what was billed and is not here, or not any more, is no difference.
func TestAnOrderWaitsForGoodsAsWell(t *testing.T) {
	m := newMatchingSuite(t)
	m.billsBeforeGoods(m.company)
	m.mapping("GRN", "grn.variance", m.id(`INSERT INTO accounts(code,name,type) VALUES($1,'Selisih','EXPENSE') RETURNING id`, "V"+m.suffix[6:]))
	product := m.product(m.company, "P")
	bill := func(order int64, quantity int) int64 {
		id := m.id(`INSERT INTO ap_invoices(number,supplier_id,po_id,company_id,currency,subtotal,total,status,due_at) VALUES('EARLY-'||nextval('ap_invoices_id_seq')||$1,$2,$3,$4,'IDR',$5::numeric*1000,$5::numeric*1000,'DRAFT',NOW()) RETURNING id`, m.suffix, m.supplier, order, m.company, quantity)
		m.exec(`INSERT INTO ap_invoice_lines(ap_invoice_id,po_line_id,product_id,description,quantity,unit_price,subtotal,total) SELECT $1,l.id,l.product_id,'x',$3::numeric,1000,$3::numeric*1000,$3::numeric*1000 FROM po_lines l WHERE l.po_id=$2`, id, order, quantity)
		m.clerk.quiet()
		said := m.post(m.boss, id)
		require.Contains(t, m.status(id), "POSTED", said)
		return id
	}
	clearing := func(tick bool, keys ...string) string {
		form := url.Values{"order": keys, "day": {time.Now().Format(time.DateOnly)}, "reason": {"x"}}
		if tick {
			form.Set("no_invoice", "1")
		}
		m.clerk.quiet()
		_, said := m.clerk.tell(received.Path+"/clear", form)
		return said
	}

	early := m.order(product, "4", "10x1000")
	bill(early, 10)
	row, key := m.received(early, 0)
	require.Equal(t, "4000.00 0.00 -10000.00 0.00 -6000.00 GOODS", row)
	require.Contains(t, clearing(false, key), "it waits for goods or a debit note")
	returned := m.order(product, "", "10x1000")
	receipt := m.receive(returned, product, "10")
	bill(returned, 10)
	m.sendBack(receipt, "4")
	row, key = m.received(returned, 0)
	require.Equal(t, "10000.00 -4000.00 -10000.00 0.00 -4000.00 GOODS", row)
	require.Contains(t, clearing(true, key), "1 orders cleared")
	nothing := m.order(product, "", "10x1000")
	bill(nothing, 3)
	row, key = m.received(nothing, 0)
	require.Equal(t, "0.00 0.00 -3000.00 0.00 -3000.00 GOODS", row)
	require.Contains(t, clearing(true, key), "void its invoice if nothing will")

	// Orders of the first releases have no company.
	old := m.order(product, "2", "2x1000")
	m.exec(`UPDATE pos SET company_id=NULL WHERE id=$1`, old)
	_, key = m.received(old, 0)
	require.Contains(t, m.clerk.do(http.MethodGet, received.Path, nil, nil).Body.String(), m.text(`SELECT number FROM pos WHERE id=$1`, old))
	require.Contains(t, m.clerk.do(http.MethodGet, received.Path+"?q=nobody", nil, nil).Body.String(), "Not found")
	require.Contains(t, clearing(true, key), "1 orders cleared")

	// The company names another account between the receipt and the invoice.
	moved := m.order(product, "1", "1x1000")
	before := m.id(`SELECT account_id FROM account_mappings WHERE key='grn.grir'`)
	defer m.exec(`UPDATE account_mappings SET account_id=$1 WHERE key='grn.grir'`, before)
	m.exec(`UPDATE account_mappings SET account_id=$1 WHERE key='grn.grir'`, m.id(`INSERT INTO accounts(code,name,type) VALUES($1,'Baru','LIABILITY') RETURNING id`, "N"+m.suffix[6:]))
	bill(moved, 1)
	overview, err := received.NewService(m.pool, nil).Overview(t.Context(), m.company, "")
	require.NoError(t, err)
	require.Len(t, overview.Orders, 1)
	require.Equal(t, "MOVED", overview.Orders[0].WaitsFor)
	require.Contains(t, clearing(true, overview.Orders[0].Key()), "was received when the mapping named another account")
}

// TestClearingDoesNotStopInvoices: somebody clears two orders while others post the invoice of one of them.
func TestClearingDoesNotStopInvoices(t *testing.T) {
	m := newMatchingSuite(t)
	m.policy("100", "")
	m.mapping("GRN", "grn.variance", m.id(`INSERT INTO accounts(code,name,type) VALUES($1,'Selisih','EXPENSE') RETURNING id`, "V"+m.suffix[6:]))
	product := m.product(m.company, "P")
	for range 12 {
		one, two := m.order(product, "3", "3x1000"), m.order(product, "3", "3x1000")
		invoice := m.draft("po", two)
		m.bill(m.clerk, invoice, "3x990")
		_, first := m.received(one, 0)
		_, second := m.received(two, 0)
		var wg sync.WaitGroup
		wg.Go(func() {
			m.clerk.do(http.MethodPost, received.Path+"/clear", url.Values{"order": {first, second}, "day": {time.Now().Format(time.DateOnly)}, "reason": {"x"}, "no_invoice": {"1"}}, nil)
		})
		wg.Go(func() { m.boss.do(http.MethodPost, fmt.Sprintf("/finance/ap/invoices/%d/post", invoice), nil, nil) })
		wg.Wait()
		require.Contains(t, m.status(invoice), "POSTED", "a deadlock would have ended it")
		m.boss.quiet()
		m.clerk.quiet()
	}
	require.Zero(t, m.id(`SELECT COALESCE(SUM(deadlocks),0)::bigint FROM pg_stat_database WHERE datname=current_database()`))
}
