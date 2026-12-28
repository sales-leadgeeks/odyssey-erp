//go:build integration

package main

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestAnInvoiceAgreesWithWhatArrived enters what a supplier billed, against an order of ten at
// 1000 with 11% tax, of which six have come.
func TestAnInvoiceAgreesWithWhatArrived(t *testing.T) {
	f := newHTTPSuiteFor(t, "full")
	company, _, supplier := f.company("A")
	other, _, _ := f.company("B")
	clerk, c := f.everything("clerk", company)
	_, boss := f.everything("boss", company)
	_, stranger := f.everything("stranger", other)
	ledger := f.controlAccounts()
	input := ledger["VATIN"]
	warehouse, product := f.warehouse(company, "W"), f.product(company, "P")
	rate := f.id(`INSERT INTO taxes(code,name,rate) VALUES($1,'x',11) RETURNING id`, "T"+f.suffix)
	order := func() int64 {
		id := f.id(`INSERT INTO pos(number,supplier_id,status,company_id) VALUES('PO-'||nextval('pos_id_seq')||$1,$2,'APPROVED',$3) RETURNING id`, f.suffix, supplier, company)
		f.exec(`INSERT INTO po_lines(po_id,product_id,qty,price,tax_id) VALUES($1,$2,10,1000,$3)`, id, product, rate)
		return id
	}
	receive := func(order int64, quantity string) int64 {
		id := f.id(`INSERT INTO grns(number,po_id,supplier_id,warehouse_id,status,received_at,note,company_id) VALUES('GRN-'||nextval('grns_id_seq')||$1,$2,$3,$4,'DRAFT',NOW(),'',$5) RETURNING id`, f.suffix, order, supplier, warehouse, company)
		f.exec(`INSERT INTO grn_lines(grn_id,product_id,qty,unit_cost) VALUES($1,$2,$3::numeric,1000)`, id, product, quantity)
		require.Equal(t, http.StatusSeeOther, c.do(http.MethodPost, fmt.Sprintf("/procurement/grns/%d/post", id), nil, nil).Code)
		c.do(http.MethodGet, fmt.Sprintf("/procurement/grns/%d", id), nil, nil)
		return id
	}
	status := func(invoice int64) string {
		return f.text(`SELECT i.status||' '||COALESCE((SELECT r.status FROM ap_matching_runs r WHERE r.ap_invoice_id=i.id ORDER BY r.id DESC LIMIT 1),'-') FROM ap_invoices i WHERE i.id=$1`, invoice)
	}
	create := func(kind string, source int64) (invoice int64, page string) {
		_, page = c.tell("/finance/ap/invoices", url.Values{"source_type": {kind}, "source_id": {fmt.Sprint(source)}, "due_date": {"2027-01-31"}})
		return f.id(`SELECT COALESCE(MAX(id),0) FROM ap_invoices WHERE company_id=$1`, company), page
	}
	bill := func(client *sweepClient, invoice int64, document, quantity, price, tax string) (int, string) {
		line := f.text(`SELECT id::text FROM ap_invoice_lines WHERE ap_invoice_id=$1`, invoice)
		return client.tell(fmt.Sprintf("/finance/ap/matching/%d", invoice), url.Values{"document_number": {document}, "due_date": {"2027-02-28"}, "line_id": {line}, "quantity:" + line: {quantity}, "unit_price:" + line: {price}, "tax_pct:" + line: {tax}})
	}
	post := func(client *sweepClient, invoice int64) string {
		_, page := client.tell(fmt.Sprintf("/finance/ap/invoices/%d/post", invoice), nil)
		return page
	}
	decide := func(client *sweepClient, invoice int64, resolution, comment string) string {
		_, page := client.tell(fmt.Sprintf("/finance/ap/exceptions/%d/resolve", f.id(`SELECT MAX(id) FROM ap_exceptions WHERE ap_invoice_id=$1`, invoice)), url.Values{"resolution": {resolution}, "comment": {comment}, "invoice_id": {fmt.Sprint(invoice)}})
		return page
	}

	// Without a policy nobody knows how exact it has to be.
	po := order()
	first := receive(po, "6")
	invoice, page := create("grn", first)
	require.Contains(t, page, "This invoice has not been matched")
	require.Contains(t, post(c, invoice), "no matching policy for this supplier yet")
	policy := url.Values{"name": {"Exact"}, "from": {time.Now().Format(time.DateOnly)}, "quantity_pct": {"0"}, "price_pct": {"0"}, "tax_pct": {"0"}, "total_amount": {"0"}, "require_receipt": {"1"}}
	f.user("reader", company, "finance.ap.view", "finance.ap.create")
	reader := f.signIn("reader")
	require.Equal(t, http.StatusForbidden, reader.do(http.MethodPost, "/finance/ap/matching-policies", policy, nil).Code)
	for name, value := range map[string]string{"name": " ", "from": "tomorrow", "quantity_pct": "101", "price_pct": "-1", "total_amount": "NaN"} {
		wrong := url.Values{}
		for k, v := range policy {
			wrong[k] = v
		}
		wrong.Set(name, value)
		code, page := c.tell("/finance/ap/matching-policies", wrong)
		require.Equal(t, http.StatusBadRequest, code, name)
		require.Contains(t, page, "Fill in a name")
	}
	_, page = c.tell("/finance/ap/matching-policies", policy)
	require.Contains(t, page, "The policy was saved")
	require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM audit_logs WHERE entity='ap_matching_policy' AND company_id=$1 AND actor_id=$2`, company, clerk))

	// The draft takes what came, at the price and the tax of the order. It waits for somebody.
	require.Equal(t, "P 6.0000 1000.0000 11.00 6660.00", f.text(`SELECT LEFT(l.description,1)||' '||l.quantity||' '||l.unit_price||' '||l.tax_pct||' '||i.total FROM ap_invoices i JOIN ap_invoice_lines l ON l.ap_invoice_id=i.id WHERE i.id=$1`, invoice))
	_, page = bill(c, invoice, "SUP-1", "6", "1000", "11")
	require.Contains(t, page, "It agrees with the order and the receipts")
	require.Equal(t, "DRAFT MATCHED", status(invoice))
	require.Equal(t, http.StatusForbidden, reader.do(http.MethodPost, fmt.Sprintf("/finance/ap/invoices/%d/post", invoice), nil, nil).Code)
	post(boss, invoice)
	require.Equal(t, "POSTED MATCHED", status(invoice))
	require.Equal(t, []int64{6000, 0, 660, -6660}, []int64{f.balance(ledger["INVENTORY"]), f.balance(ledger["GRIR"]), f.balance(input), f.balance(ledger["AP"])})

	// The supplier bills all ten, though four are missing.
	invoice, _ = create("po", po)
	require.Equal(t, "0", f.text(`SELECT COUNT(*)::text FROM ap_invoices WHERE po_id=$1 AND status='DRAFT'`, po), "nothing that came is left to bill")
	second := receive(po, "2.5")
	invoice, _ = create("po", po)
	require.Equal(t, "2.5000", f.text(`SELECT quantity::text FROM ap_invoice_lines WHERE ap_invoice_id=$1`, invoice))
	for name, wrong := range map[string][3]string{"nothing": {"0", "1000", "11"}, "a negative price": {"1", "-1", "11"}, "no number": {"1", "x", "11"}, "a tax of 101%": {"1", "1", "101"}} {
		code, page := bill(c, invoice, "SUP-2", wrong[0], wrong[1], wrong[2])
		require.Equal(t, http.StatusBadRequest, code, name)
		require.Contains(t, page, "at least one line has to be billed")
		require.Contains(t, page, fmt.Sprintf("value=%q", wrong[1]), "it is still on the page")
	}
	code, page := bill(c, invoice, "SUP-2", "99999999999", "1", "11")
	require.Equal(t, http.StatusBadRequest, code)
	require.Contains(t, page, "is too large")
	_, page = bill(c, invoice, "SUP-1", "4", "1000", "11")
	require.Contains(t, page, "was entered before")
	code, _ = bill(stranger, invoice, "SUP-9", "4", "1000", "11")
	require.Equal(t, http.StatusNotFound, code)
	require.Equal(t, http.StatusNotFound, stranger.do(http.MethodGet, fmt.Sprintf("/finance/ap/matching/%d", invoice), nil, nil).Code)
	_, page = bill(c, invoice, "SUP-2", "4", "1005", "11")
	require.Contains(t, page, "More than has arrived")
	require.Contains(t, page, "Another price than ordered")
	require.Contains(t, post(boss, invoice), "have not been accepted")
	require.Contains(t, decide(c, invoice, "RESOLVED", "mine"), "decided by somebody else")
	bill(boss, invoice, "SUP-2", "5", "1005", "11")
	require.Contains(t, decide(boss, invoice, "RESOLVED", "I changed it"), "decided by somebody else")
	bill(c, invoice, "SUP-2", "4", "1005", "11")
	require.Contains(t, decide(boss, invoice, "RESOLVED", "not any more"), "decided by somebody else")
	_, judge := f.everything("judge", company)
	require.Contains(t, decide(judge, invoice, "RESOLVED", " "), "Give a reason")
	decide(judge, invoice, "REJECTED", "wrong price")
	require.Contains(t, post(boss, invoice), "have not been accepted", "it was rejected")
	bill(c, invoice, "SUP-2", "4", "1000", "11") // corrected, but still too many
	require.Contains(t, post(boss, invoice), "have not been accepted", "a new comparison needs a new decision")
	require.Contains(t, decide(judge, invoice, "RESOLVED", "the rest comes tomorrow"), "the differences were accepted")

	// In the meantime another invoice of the order is posted: the decision was about less.
	third, _ := create("grn", second)
	post(boss, third)
	require.Equal(t, "POSTED MATCHED", status(third))
	require.Contains(t, c.do(http.MethodGet, fmt.Sprintf("/finance/ap/matching/%d", invoice), nil, nil).Body.String(), "has changed since this matching")
	require.Contains(t, post(boss, invoice), "have not been accepted", "it was compared again")

	// Two people post two invoices for the same goods at the same time.
	po = order()
	receive(po, "10")
	one, _ := create("po", po)
	two, _ := create("po", po)
	require.NotEqual(t, one, two)
	busy, err := f.pool.Begin(t.Context())
	require.NoError(t, err)
	defer func() { _ = busy.Rollback(context.Background()) }()
	_, err = busy.Exec(t.Context(), `SELECT 1 FROM pos WHERE id=$1 FOR UPDATE`, po)
	require.NoError(t, err)
	var both sync.WaitGroup
	for i, id := range []int64{one, two} {
		client := []*sweepClient{c, boss}[i]
		both.Go(func() { client.do(http.MethodPost, fmt.Sprintf("/finance/ap/invoices/%d/post", id), nil, nil) })
	}
	f.waitForLock()
	require.NoError(t, busy.Rollback(t.Context()))
	both.Wait()
	require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM ap_invoices WHERE po_id=$1 AND status='POSTED'`, po))

	// A policy for the supplier comes first, and may post by itself. It ends with today.
	policy.Set("supplier_id", fmt.Sprint(supplier))
	policy.Set("auto_post", "1")
	policy.Set("price_pct", "1")
	policy.Set("total_amount", "100")
	for range 3 {
		c.do(http.MethodGet, "/finance/ap/matching-policies", nil, nil)
	}
	_, page = c.tell("/finance/ap/matching-policies", policy)
	require.Contains(t, page, "The policy was saved")
	po = order()
	invoice, _ = create("grn", receive(po, "10"))
	require.Equal(t, "POSTED MATCHED", status(invoice))
	mine := f.id(`SELECT MAX(id) FROM ap_matching_policies WHERE company_id=$1`, company)
	require.Equal(t, http.StatusNotFound, stranger.do(http.MethodPost, fmt.Sprintf("/finance/ap/matching-policies/%d/end", mine), nil, nil).Code)
	c.do(http.MethodPost, fmt.Sprintf("/finance/ap/matching-policies/%d/end", mine), nil, nil)
	require.Equal(t, "t", f.text(`SELECT (effective_to<CURRENT_DATE)::text::char FROM ap_matching_policies WHERE id=$1`, mine))
	require.Contains(t, c.do(http.MethodGet, "/finance/ap/matching-policies", nil, nil).Body.String(), "Withdrawn")
	invoice, _ = create("grn", receive(order(), "10"))
	require.Equal(t, "DRAFT MATCHED", status(invoice), "the exact policy counts again, and leaves the posting to a person")
}

// matchingSuite has a company with a clerk, somebody who decides, and an exact policy.
type matchingSuite struct {
	*httpSuite
	company, supplier, warehouse int64
	clerk, boss                  *sweepClient
	ledger                       map[string]int64
}

func newMatchingSuite(t *testing.T) *matchingSuite { return newMatchingSuiteFor(t, "full") }

func newMatchingSuiteFor(t *testing.T, profile string) *matchingSuite {
	m := &matchingSuite{httpSuite: newHTTPSuiteFor(t, profile)}
	m.company, _, m.supplier = m.httpSuite.company("A")
	_, m.clerk = m.everything("clerk", m.company)
	_, m.boss = m.everything("boss", m.company)
	m.ledger, m.warehouse = m.controlAccounts(), m.httpSuite.warehouse(m.company, "W")
	m.policy("0", "")
	return m
}

func (m *matchingSuite) policy(price, automatic string) int64 {
	m.clerk.tell("/finance/ap/matching-policies", url.Values{"name": {"P"}, "from": {time.Now().Format(time.DateOnly)}, "quantity_pct": {"0"}, "price_pct": {price}, "tax_pct": {"0"}, "total_amount": {map[bool]string{true: "0", false: "1000000"}[price == "0"]}, "require_receipt": {"1"}, "auto_post": {automatic}})
	return m.id(`SELECT MAX(id) FROM ap_matching_policies WHERE company_id=$1`, m.company)
}

// order makes an approved order of lines such as "2x1000" of one product each time, and lets
// all of it arrive.
func (m *matchingSuite) order(product int64, arrived string, lines ...string) int64 {
	order := m.id(`INSERT INTO pos(number,supplier_id,status,company_id) VALUES('PO-'||nextval('pos_id_seq')||$1,$2,'APPROVED',$3) RETURNING id`, m.suffix, m.supplier, m.company)
	for _, line := range lines {
		quantity, price, _ := strings.Cut(line, "x")
		m.exec(`INSERT INTO po_lines(po_id,product_id,qty,price) VALUES($1,$2,$3::numeric,$4::numeric)`, order, product, quantity, price)
	}
	if arrived != "" {
		m.receive(order, product, arrived)
	}
	return order
}

func (m *matchingSuite) receive(order, product int64, quantity string) int64 {
	receipt := m.id(`INSERT INTO grns(number,po_id,supplier_id,warehouse_id,status,received_at,note,company_id) VALUES('GRN-'||nextval('grns_id_seq')||$1,$2,$3,$4,'DRAFT',NOW(),'',$5) RETURNING id`, m.suffix, order, m.supplier, m.warehouse, m.company)
	m.exec(`INSERT INTO grn_lines(grn_id,product_id,qty,unit_cost) VALUES($1,$2,$3::numeric,1000)`, receipt, product, quantity)
	m.clerk.tell(fmt.Sprintf("/procurement/grns/%d/post", receipt), nil)
	require.Equal(m.t, "POSTED", m.text(`SELECT status FROM grns WHERE id=$1`, receipt))
	return receipt
}

func (m *matchingSuite) draft(kind string, source int64) int64 {
	m.clerk.tell("/finance/ap/invoices", url.Values{"source_type": {kind}, "source_id": {fmt.Sprint(source)}, "due_date": {"2027-01-31"}})
	return m.id(`SELECT COALESCE(MAX(id),0) FROM ap_invoices WHERE company_id=$1`, m.company)
}

// bill enters lines such as "2x1000", in their order.
func (m *matchingSuite) bill(c *sweepClient, invoice int64, lines ...string) (int, string) {
	form := url.Values{"document_number": {fmt.Sprintf("S%d%s", invoice, m.suffix)}, "due_date": {"2027-01-31"}}
	for i, line := range lines {
		id := m.text(`SELECT l.id::text FROM ap_invoice_lines l WHERE l.ap_invoice_id=$1 ORDER BY l.id OFFSET $2 LIMIT 1`, invoice, i)
		quantity, price, _ := strings.Cut(line, "x")
		form.Add("line_id", id)
		form.Set("quantity:"+id, quantity)
		form.Set("unit_price:"+id, price)
		form.Set("tax_pct:"+id, "0")
	}
	return c.tell(fmt.Sprintf("/finance/ap/matching/%d", invoice), form)
}

func (m *matchingSuite) post(c *sweepClient, invoice int64) string {
	_, page := c.tell(fmt.Sprintf("/finance/ap/invoices/%d/post", invoice), nil)
	return page
}

func (m *matchingSuite) accept(c *sweepClient, invoice int64) string {
	_, page := c.tell(fmt.Sprintf("/finance/ap/exceptions/%d/resolve", m.id(`SELECT MAX(id) FROM ap_exceptions WHERE ap_invoice_id=$1`, invoice)), url.Values{"resolution": {"RESOLVED"}, "comment": {"agreed"}, "invoice_id": {fmt.Sprint(invoice)}})
	return page
}

func (m *matchingSuite) status(invoice int64) string {
	return m.text(`SELECT status||' '||total FROM ap_invoices WHERE id=$1`, invoice)
}

// TestOnlyWhatWasMatchedIsPosted: the draft may change after the comparison, and the policy.
func TestOnlyWhatWasMatchedIsPosted(t *testing.T) {
	m := newMatchingSuite(t)
	product := m.product(m.company, "P")
	_, third := m.everything("third", m.company)

	// Nothing says any more how exact it has to be: neither the earlier comparison counts for
	// other amounts, nor what somebody accepted.
	matched, accepted := m.draft("po", m.order(product, "10", "10x1000")), m.draft("po", m.order(product, "10", "10x1000"))
	m.bill(m.clerk, accepted, "10x1005")
	require.Contains(t, m.accept(m.boss, accepted), "the differences were accepted")
	m.exec(`UPDATE ap_matching_policies SET effective_to=CURRENT_DATE-1 WHERE company_id=$1`, m.company)
	for _, invoice := range []int64{matched, accepted} {
		_, page := m.bill(m.clerk, invoice, "100x99000")
		require.Contains(t, page, "no matching policy")
		require.Contains(t, page, "does not count any more")
		require.Contains(t, m.post(m.clerk, invoice), "no matching policy")
		require.Equal(t, "DRAFT 9900000.00", m.status(invoice))
	}
	policy := m.policy("0", "")

	// Somebody saves another bill while the posting waits for the order.
	source := m.order(product, "10", "10x1000")
	invoice := m.draft("po", source)
	busy, err := m.pool.Begin(t.Context())
	require.NoError(t, err)
	defer func() { _ = busy.Rollback(context.Background()) }()
	_, err = busy.Exec(t.Context(), `SELECT 1 FROM pos WHERE id=$1 FOR UPDATE`, source)
	require.NoError(t, err)
	var both sync.WaitGroup
	both.Go(func() { m.boss.do(http.MethodPost, fmt.Sprintf("/finance/ap/invoices/%d/post", invoice), nil, nil) })
	m.waitForLock()
	both.Go(func() { m.bill(m.clerk, invoice, "10x9000") })
	time.Sleep(200 * time.Millisecond)
	require.NoError(t, busy.Rollback(t.Context()))
	both.Wait()
	m.boss.do(http.MethodGet, "/finance/ap/matching-policies", nil, nil) // the message about it
	require.Equal(t, "POSTED 10000.00", m.status(invoice), "the posting had it first")
	require.EqualValues(t, -10000, m.balance(m.ledger["AP"]))

	// Whoever has filled it in does not decide, whatever others do afterwards.
	invoice = m.draft("po", m.order(product, "10", "10x1000"))
	m.bill(m.boss, invoice, "10x5000")
	m.bill(third, invoice, "10x5000")
	require.Contains(t, m.accept(m.boss, invoice), "decided by somebody else")
	require.Contains(t, m.accept(third, invoice), "the differences were accepted", "to look again is not to fill in")

	// What was closed under the rules of an earlier release does not count.
	invoice = m.draft("po", m.order(product, "10", "10x1000"))
	m.bill(m.clerk, invoice, "90x1000")
	m.exec(`UPDATE ap_exceptions SET status='RESOLVED' WHERE ap_invoice_id=$1`, invoice)
	m.exec(`UPDATE ap_matching_run_lines SET invoice_tax_pct=NULL,prior_qty=NULL WHERE ap_matching_run_id IN (SELECT id FROM ap_matching_runs WHERE ap_invoice_id=$1)`, invoice)
	require.Contains(t, m.post(m.clerk, invoice), "have not been accepted")

	// A wrong policy is withdrawn on the day it was made, and a better one replaces it.
	m.clerk.tell(fmt.Sprintf("/finance/ap/matching-policies/%d/end", policy), nil)
	wrong := m.policy("100", "1")
	m.clerk.tell(fmt.Sprintf("/finance/ap/matching-policies/%d/end", wrong), nil)
	m.policy("0", "")
	invoice = m.draft("po", m.order(product, "10", "10x1000"))
	_, page := m.bill(m.clerk, invoice, "10x1900")
	require.Contains(t, page, "Another price than ordered")
	// One of an earlier release that would not be accepted today can be ended.
	m.exec(`ALTER TABLE ap_matching_policies DISABLE TRIGGER ALL`)
	old := m.id(`INSERT INTO ap_matching_policies(name,company_id,price_tolerance_pct,effective_from,effective_to) VALUES('old',$1,150,'2020-01-01',CURRENT_DATE+30) RETURNING id`, m.company)
	m.exec(`ALTER TABLE ap_matching_policies ENABLE TRIGGER ALL`)
	_, page = m.clerk.tell(fmt.Sprintf("/finance/ap/matching-policies/%d/end", old), nil)
	require.Contains(t, page, "does not count any more")
}

// TestEachLineOfAnOrderHasItsPrice: also when one product is on two of them.
func TestEachLineOfAnOrderHasItsPrice(t *testing.T) {
	m := newMatchingSuite(t)
	product, other := m.product(m.company, "P"), m.product(m.company, "Q")
	m.policy("0", "1") // posts what agrees

	// An order that was made without prices has none to agree with.
	invoice := m.draft("po", m.order(product, "10", "10x0"))
	require.Equal(t, "DRAFT 0.00", m.status(invoice))
	require.Contains(t, m.clerk.do(http.MethodGet, fmt.Sprintf("/finance/ap/matching/%d", invoice), nil, nil).Body.String(), "The order has no price")
	m.accept(m.boss, invoice)
	require.Contains(t, m.post(m.clerk, invoice), "worth nothing")

	// One dear and 99 cheap ones, billed the other way round.
	invoice = m.draft("po", m.order(product, "", "1x1000000", "99x10"))
	require.Equal(t, "DRAFT 1000990.00", m.status(invoice), "nothing has come")
	m.receive(m.id(`SELECT po_id FROM ap_invoices WHERE id=$1`, invoice), product, "100")
	_, page := m.bill(m.clerk, invoice, "99x1000000", "1x10")
	require.Contains(t, page, "More than was ordered", m.text(`SELECT STRING_AGG(l.status||' '||l.reasons::text||' '||l.invoice_qty||'x'||l.invoice_price, '; ') FROM ap_matching_run_lines l WHERE l.ap_matching_run_id=(SELECT MAX(id) FROM ap_matching_runs WHERE ap_invoice_id=$1)`, invoice))

	// Two halves are about both prices, and the second receipt is not billed at the first.
	order := m.order(product, "", "5x2000", "5x1000")
	for i, want := range []string{"POSTED 10000.00", "POSTED 5000.00"} {
		require.Equal(t, want, m.status(m.draft("grn", m.receive(order, product, "5"))), i)
	}

	// The supplier bills one of two products, and the other one later.
	order = m.order(product, "10", "10x1000")
	m.exec(`INSERT INTO po_lines(po_id,product_id,qty,price) VALUES($1,$2,4,500)`, order, other)
	m.exec(`UPDATE ap_matching_policies SET auto_post=FALSE WHERE company_id=$1`, m.company)
	m.receive(order, other, "4")
	invoice = m.draft("po", order)
	_, page = m.bill(m.clerk, invoice, "10x1000", "0x500")
	require.Contains(t, page, "It agrees with the order and the receipts")
	m.post(m.clerk, invoice)
	require.Equal(t, "POSTED 10000.00", m.status(invoice))
	require.Equal(t, "DRAFT 2000.00", m.status(m.draft("po", order)))

	// Goods that were missing arrive: posting looks again.
	order = m.order(product, "", "10x1000")
	invoice = m.draft("po", order)
	require.Contains(t, m.post(m.clerk, invoice), "have not been accepted")
	m.receive(order, product, "10")
	m.post(m.clerk, invoice)
	require.Equal(t, "POSTED 10000.00", m.status(invoice))
	require.Zero(t, m.id(`SELECT COUNT(*) FROM ap_exceptions WHERE ap_invoice_id=$1 AND status='OPEN'`, invoice), "nobody has to decide any more")

	// After a void the same receipt can be billed again.
	order = m.order(product, "", "10x1000")
	receipt := m.receive(order, product, "10")
	invoice = m.draft("grn", receipt)
	m.clerk.tell(fmt.Sprintf("/finance/ap/invoices/%d/void", invoice), url.Values{"reason": {"wrong"}, "void_reason": {"wrong"}})
	require.Equal(t, "VOID 10000.00", m.status(invoice))
	require.NotEqual(t, invoice, m.draft("grn", receipt))
}

// goBack records that goods of a receipt went back to the supplier, and asks for the note.
func (m *matchingSuite) goBack(receipt int64, quantity string) (note int64, page string) {
	back := m.id(`INSERT INTO goods_return_grns(number,company_id,supplier_id,grn_id,warehouse_id,return_date,status,reason,created_by) SELECT 'R'||nextval('goods_return_grns_id_seq')||$2,g.company_id,g.supplier_id,g.id,g.warehouse_id,CURRENT_DATE,'CONFIRMED','x',(SELECT MIN(id) FROM users) FROM grns g WHERE g.id=$1 RETURNING id`, receipt, m.suffix)
	m.exec(`INSERT INTO goods_return_grn_lines(goods_return_grn_id,grn_line_id,product_id,quantity_returned) SELECT $1,l.id,l.product_id,$3::numeric FROM grn_lines l WHERE l.grn_id=$2`, back, receipt, quantity)
	_, page = m.clerk.tell(fmt.Sprintf("/finance/ap/debit-notes/from-return/%d", back), url.Values{"reason": {"broken"}})
	return m.id(`SELECT COALESCE(MAX(id),0) FROM ap_debit_notes WHERE goods_return_grn_id=$1`, back), page
}

func (m *matchingSuite) postNote(note int64) string {
	m.clerk.do(http.MethodPost, fmt.Sprintf("/finance/ap/debit-notes/%d/post", note), nil, nil)
	m.clerk.do(http.MethodGet, "/finance/ap/invoices", nil, nil)
	return m.text(`SELECT status||' '||total::numeric(18,2) FROM ap_debit_notes WHERE id=$1`, note)
}

// TestReturnedGoodsAreCreditedOnce: for each line of a receipt, what was billed beyond what was
// kept.
func TestReturnedGoodsAreCreditedOnce(t *testing.T) {
	m := newMatchingSuite(t)
	product := m.product(m.company, "P")

	// Two deliveries, of which only the first is billed yet.
	order := m.order(product, "", "20x1000")
	first, second := m.receive(order, product, "10"), m.receive(order, product, "10")
	invoice := m.draft("grn", first)
	m.post(m.clerk, invoice)
	note, _ := m.goBack(first, "4")
	require.Equal(t, "POSTED 4000.00", m.postNote(note))
	next := m.draft("grn", second)
	m.post(m.clerk, next)
	require.Equal(t, "POSTED 10000.00", m.status(next), "the other delivery agrees")

	// Two of ten go back before the bill, which is about eight; then two more.
	order = m.order(product, "", "10x1000")
	receipt := m.receive(order, product, "10")
	early := m.id(`INSERT INTO goods_return_grns(number,company_id,supplier_id,grn_id,warehouse_id,return_date,status,reason,created_by) SELECT 'E'||$2,g.company_id,g.supplier_id,g.id,g.warehouse_id,CURRENT_DATE,'CONFIRMED','x',(SELECT MIN(id) FROM users) FROM grns g WHERE g.id=$1 RETURNING id`, receipt, m.suffix)
	m.exec(`INSERT INTO goods_return_grn_lines(goods_return_grn_id,grn_line_id,product_id,quantity_returned) SELECT $1,l.id,l.product_id,2 FROM grn_lines l WHERE l.grn_id=$2`, early, receipt)
	invoice = m.draft("grn", receipt)
	m.bill(m.clerk, invoice, "8x1000")
	m.post(m.clerk, invoice)
	require.Equal(t, "POSTED 8000.00", m.status(invoice))
	_, page := m.clerk.tell(fmt.Sprintf("/finance/ap/debit-notes/from-return/%d", early), url.Values{"reason": {"x"}})
	require.NotContains(t, page, "Debit note created")
	note, _ = m.goBack(receipt, "2")
	require.Equal(t, "POSTED 2000.00", m.postNote(note))
	m.clerk.do(http.MethodPost, fmt.Sprintf("/finance/ap/debit-notes/from-return/%d", early), nil, nil)
	require.Zero(t, m.id(`SELECT COUNT(*) FROM ap_debit_notes WHERE goods_return_grn_id=$1`, early), "six are kept, and six are billed")

	// One receipt at two prices goes back, one part after the other, and one note is voided.
	order = m.order(product, "", "5x2000", "5x1000")
	receipt = m.receive(order, product, "10")
	invoice = m.draft("grn", receipt)
	m.post(m.clerk, invoice)
	require.Equal(t, "POSTED 15000.00", m.status(invoice))
	note, _ = m.goBack(receipt, "6")
	m.clerk.do(http.MethodPost, fmt.Sprintf("/finance/ap/debit-notes/%d/void", note), url.Values{"void_reason": {"typo"}, "reason": {"typo"}}, nil)
	require.Equal(t, "VOID", m.text(`SELECT status::text FROM ap_debit_notes WHERE id=$1`, note))
	back := m.id(`SELECT goods_return_grn_id FROM ap_debit_notes WHERE id=$1`, note)
	m.clerk.do(http.MethodPost, fmt.Sprintf("/finance/ap/debit-notes/from-return/%d", back), nil, nil)
	require.Equal(t, "POSTED 7000.00", m.postNote(m.id(`SELECT MAX(id) FROM ap_debit_notes WHERE goods_return_grn_id=$1`, back)), "five at 1000 and one at 2000")
	note, _ = m.goBack(receipt, "4")
	require.Equal(t, "POSTED 8000.00", m.postNote(note))
	require.EqualValues(t, 0, m.id(`SELECT (i.total-COALESCE((SELECT SUM(amount) FROM ap_debit_note_allocations WHERE ap_invoice_id=i.id),0))::bigint FROM ap_invoices i WHERE i.id=$1`, invoice))
	require.EqualValues(t, -(6000 + 10000 + 6000), m.balance(m.ledger["AP"]))

	// Six of ten were billed for the receipt, and the other four from the order.
	order = m.order(product, "", "10x1000")
	receipt = m.receive(order, product, "10")
	byReceipt := m.draft("grn", receipt)
	m.bill(m.clerk, byReceipt, "6x1000")
	m.post(m.clerk, byReceipt)
	byOrder := m.draft("po", order)
	m.bill(m.clerk, byOrder, "4x1000")
	m.post(m.clerk, byOrder)
	require.Equal(t, "POSTED 6000.00 POSTED 4000.00", m.status(byReceipt)+" "+m.status(byOrder))
	note, _ = m.goBack(receipt, "3")
	require.Equal(t, "POSTED 3000.00", m.postNote(note))
	m.goBack(receipt, "5")
	require.Equal(t, fmt.Sprintf("%d 4000.00,%d 1000.00", byReceipt, byOrder), m.text(`SELECT STRING_AGG(ap_invoice_id||' '||total::numeric(18,2),',' ORDER BY ap_invoice_id) FROM ap_debit_notes WHERE goods_return_grn_id=(SELECT MAX(id) FROM goods_return_grns)`))
	back = m.id(`SELECT MAX(id) FROM goods_return_grns`)
	m.clerk.do(http.MethodPost, fmt.Sprintf("/finance/ap/debit-notes/from-return/%d", back), nil, nil)
	require.EqualValues(t, 2, m.id(`SELECT COUNT(*) FROM ap_debit_notes WHERE goods_return_grn_id=$1`, back), "nothing is left to credit")
}

// TestWhatElseCannotSlipThrough: prices within an order, tolerances of a line, and policies.
func TestWhatElseCannotSlipThrough(t *testing.T) {
	m := newMatchingSuite(t)
	product := m.product(m.company, "P")

	// The cheap line is billed and the invoice voided, the dear one is billed twice.
	order := m.order(product, "10", "5x1000", "5x9000")
	cheap, dear := m.draft("po", order), m.draft("po", order)
	m.bill(m.clerk, cheap, "5x1000", "0x9000")
	m.post(m.clerk, cheap)
	require.Equal(t, "POSTED 5000.00", m.status(cheap))
	m.bill(m.clerk, dear, "0x1000", "5x9000")
	m.clerk.tell(fmt.Sprintf("/finance/ap/invoices/%d/void", cheap), url.Values{"reason": {"x"}, "void_reason": {"x"}})
	again := m.draft("po", order)
	m.bill(m.clerk, again, "0x1000", "5x9000")
	m.post(m.clerk, again)
	require.Equal(t, "POSTED 45000.00", m.status(again))
	m.post(m.clerk, dear)
	require.Equal(t, "DRAFT 45000.00", m.status(dear))

	// 5% of a hundred pieces are not five dear ones more.
	m.exec(`UPDATE ap_matching_policies SET qty_tolerance_pct=5 WHERE company_id=$1`, m.company)
	order = m.order(product, "100", "1x1000000", "99x10")
	invoice := m.draft("po", order)
	_, page := m.bill(m.clerk, invoice, "6x1000000", "94x10")
	require.Contains(t, page, "More than was ordered")

	// What a policy allowed does not count when it has been withdrawn.
	loose := m.policy("100", "")
	invoice = m.draft("po", m.order(product, "10", "10x1000"))
	_, page = m.bill(m.clerk, invoice, "10x1900")
	require.Contains(t, page, "within the tolerance")
	m.clerk.tell(fmt.Sprintf("/finance/ap/matching-policies/%d/end", loose), nil)
	require.Contains(t, m.clerk.do(http.MethodGet, fmt.Sprintf("/finance/ap/matching/%d", invoice), nil, nil).Body.String(), "does not count any more")
	m.post(m.clerk, invoice)
	require.Equal(t, "DRAFT 19000.00", m.status(invoice))

	// Twelve billion rupiah are a large purchase, and no mistake.
	invoice = m.draft("po", m.order(product, "4", "4x3000000000"))
	_, page = m.bill(m.clerk, invoice, "4x3000000000")
	require.Contains(t, page, "It agrees with the order and the receipts")
	m.post(m.clerk, invoice)
	require.Equal(t, "POSTED 12000000000.00", m.status(invoice))
	require.EqualValues(t, 0, m.id(`SELECT COUNT(*) FROM ap_exceptions e WHERE e.status='REJECTED' AND NOT EXISTS (SELECT 1 FROM ap_exception_resolution_events v WHERE v.ap_exception_id=e.id AND v.to_status='REJECTED')`), "every closing leaves a trace")
}
