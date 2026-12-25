//go:build integration

package main

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// purchasing fills in the forms of purchasing.
type purchasing struct {
	*httpSuite
	company, supplier, warehouse int64
	buyer                        *sweepClient
}

func newPurchasing(t *testing.T, profile string) *purchasing {
	p := &purchasing{httpSuite: newHTTPSuiteFor(t, profile)}
	p.company, _, p.supplier = p.httpSuite.company("A")
	_, p.buyer = p.everything("buyer", p.company)
	p.warehouse = p.httpSuite.warehouse(p.company, "W")
	return p
}

// goods makes a product with a code.
func (p *purchasing) goods(company any, code, columns string) string {
	id := p.product(p.company, code)
	p.exec(`UPDATE products SET name='Kabel / Wire',company_id=$2 WHERE id=$1`, id, company)
	if columns != "" {
		p.exec(`UPDATE products SET `+columns+` WHERE id=$1`, id)
	}
	return code + p.suffix
}

func (p *purchasing) request(form url.Values) (string, int64) {
	_, page := p.buyer.tell("/procurement/prs", form)
	return page, p.id(`SELECT COALESCE(MAX(id),0) FROM prs WHERE company_id=$1`, p.company)
}

// TestARequestBecomesAnOrder goes from what somebody needs to the invoice, by code and name and
// without knowing a single number of a row.
func TestARequestBecomesAnOrder(t *testing.T) {
	p := newPurchasing(t, "full")
	c := p.buyer
	other, _, _ := p.httpSuite.company("B")
	_, stranger := p.everything("stranger", other)
	tax := p.id(`INSERT INTO taxes(code,name,rate) VALUES($1,'PPN',11) RETURNING id`, "V"+p.suffix)
	wire, bolt := p.goods(p.company, "WIRE", fmt.Sprintf("tax_id=%d", tax)), p.goods(nil, "BOLT", "track_batch=TRUE")
	theirs := p.goods(other, "THEIR", "")

	// A mistake keeps what was typed.
	for name, wrong := range map[string]struct {
		form url.Values
		says string
	}{
		"nothing":              {url.Values{}, "Fill in at least one line"},
		"an unknown product":   {url.Values{"product": {wire, "NO-SUCH"}, "qty": {"1", "2"}}, "Line 2: there is no product"},
		"one of another firm":  {url.Values{"product": {theirs}, "qty": {"1"}}, "Line 1: there is no product"},
		"no quantity":          {url.Values{"product": {wire}, "qty": {""}}, "Line 1: enter a quantity above zero"},
		"a quantity of words":  {url.Values{"product": {wire}, "qty": {"ten"}}, "Line 1: Enter a plain number"},
		"a negative quantity":  {url.Values{"product": {wire}, "qty": {"-1"}}, "Line 1: enter a quantity above zero"},
		"a supplier elsewhere": {url.Values{"product": {wire}, "qty": {"1"}, "supplier_id": {p.text(`SELECT MAX(id)::text FROM suppliers WHERE company_id=$1`, other)}}, ""},
	} {
		wrong.form.Set("note", "for the <workshop>")
		code, page := c.tell("/procurement/prs", wrong.form)
		require.Equal(t, http.StatusBadRequest, code, name)
		if wrong.says == "" { // refused before the form is read
			continue
		}
		require.Contains(t, page, wrong.says, name)
		require.Contains(t, page, "for the &lt;workshop&gt;", name)
	}
	require.Zero(t, p.id(`SELECT COUNT(*) FROM prs WHERE company_id=$1`, p.company))

	page, request := p.request(url.Values{"product": {wire + " — Kabel / Wire", bolt}, "qty": {"10", "4.5"}, "line_note": {"", "zinc"}, "note": {"workshop"}})
	require.Contains(t, page, wire+" × 10, "+bolt+" × 4.5")
	require.Contains(t, page, "buyer")
	make := fmt.Sprintf("/procurement/pos/new?pr_id=%d", request)
	require.NotContains(t, page, make, "a draft is not ordered")
	_, page = c.tell(fmt.Sprintf("/procurement/prs/%d/submit", request), nil)
	require.Contains(t, page, make)
	require.Equal(t, http.StatusNotFound, stranger.do(http.MethodGet, make, nil, nil).Code)
	require.Equal(t, http.StatusNotFound, stranger.do(http.MethodPost, fmt.Sprintf("/procurement/prs/%d/submit", request), nil, nil).Code)

	// Prices and taxes belong to the order.
	page = c.do(http.MethodGet, make, nil, nil).Body.String()
	require.Contains(t, page, wire+" — Kabel / Wire")
	require.Contains(t, page, `value="4.5"`)
	order := url.Values{"pr_id": {fmt.Sprint(request)}, "supplier_id": {fmt.Sprint(p.supplier)}, "expected_warehouse_id": {fmt.Sprint(p.warehouse)}, "expected_date": {"2027-02-01"}, "currency": {"IDR"},
		"product": {wire, bolt}, "qty": {"10", "4.5"}, "price": {"0", ""}, "tax_id": {"product", "0"}}
	missing := url.Values{}
	for k, v := range order {
		missing[k] = v
	}
	missing.Del("supplier_id")
	_, page = c.tell("/procurement/pos", missing)
	require.Contains(t, page, "Check the supplier, the warehouse")
	missing.Set("supplier_id", fmt.Sprint(p.supplier))
	missing["price"] = []string{"1.250", "1"}
	_, page = c.tell("/procurement/pos", missing)
	require.Contains(t, page, "Line 1: An amount such as 30.000 is unclear")

	code, page := c.tell("/procurement/pos", order)
	require.Equal(t, http.StatusSeeOther, code)
	id := p.id(`SELECT MAX(id) FROM pos WHERE company_id=$1`, p.company)
	mine := fmt.Sprintf("/procurement/pos/%d", id)
	_, page = c.tell("/procurement/pos", order)
	require.Contains(t, page, "somebody else may have dealt with it", "one order for a request")
	require.Equal(t, "CLOSED", p.text(`SELECT status FROM prs WHERE id=$1`, request))

	_, page = c.tell(mine+"/submit", nil)
	require.Contains(t, page, "Enter the prices of this order")
	page = c.do(http.MethodGet, mine+"/edit", nil, nil).Body.String()
	require.Contains(t, page, `value="2027-02-01"`)
	order["price"] = []string{"1250.50", "200"}
	_, page = c.tell(mine+"/edit", order)
	require.Contains(t, page, "The order was saved")
	require.Contains(t, page, "IDR 13.405,00")
	require.Contains(t, page, "IDR 1.375,55", "11% of the wire only")
	for _, path := range []string{mine, mine + "/edit"} {
		require.Equal(t, http.StatusNotFound, stranger.do(http.MethodGet, path, nil, nil).Code)
	}
	for _, action := range []string{"edit", "submit", "approve", "reject", "cancel", "close"} {
		require.Equal(t, http.StatusNotFound, stranger.do(http.MethodPost, mine+"/"+action, order, nil).Code, action)
	}

	// A second person decides, and the limit is an amount in rupiah: 14 dollars are more than
	// 100,000 of them.
	boss, decider := p.everything("boss", p.company)
	policy := p.id(`INSERT INTO approval_policies(name,module,company_id,min_amount,created_by) VALUES('dear','PO',$1,100000,$2) RETURNING id`, p.company, boss)
	p.exec(`INSERT INTO approval_policy_steps(policy_id,step_order,name,approver_user_id) VALUES($1,1,'one',$2)`, policy, boss)
	p.exec(`DELETE FROM fx_daily_rates WHERE quote_currency='USD'`) // other tests leave theirs
	p.exec(`INSERT INTO fx_daily_rates(base_currency,quote_currency,rate_date,rate,source) VALUES('IDR','USD',CURRENT_DATE,10000,'MANUAL')`)
	order["currency"], order["price"] = []string{"usd"}, []string{"1", "1"}
	c.do(http.MethodPost, mine+"/edit", order, nil)
	c.do(http.MethodGet, mine, nil, nil)
	_, page = c.tell(mine+"/submit", nil)
	require.Contains(t, page, "The order was submitted")
	require.Equal(t, "APPROVAL 145000.00", p.text(`SELECT o.status||' '||r.amount FROM pos o JOIN approval_requests r ON r.document_id=o.id AND r.module='PO' WHERE o.id=$1`, id))
	_, page = c.tell(mine+"/edit", order)
	require.Contains(t, page, "somebody else may have dealt with it")
	_, page = decider.tell(mine+"/reject", url.Values{"note": {"too dear"}})
	require.Contains(t, page, "The order was rejected")
	require.Equal(t, "CANCELLED", p.text(`SELECT status FROM pos WHERE id=$1`, id))

	// The next one needs no request. It is approved, and arrives in two lots.
	order.Del("pr_id")
	order["currency"], order["price"] = []string{"IDR"}, []string{"30000", "1000"}
	_, page = c.tell("/procurement/pos", order)
	require.Contains(t, page, "was made")
	id = p.id(`SELECT MAX(id) FROM pos WHERE company_id=$1`, p.company)
	mine = fmt.Sprintf("/procurement/pos/%d", id)
	c.do(http.MethodPost, mine+"/submit", nil, nil)
	_, page = decider.tell(mine+"/approve", nil)
	require.Contains(t, page, "The order was approved")
	receive := fmt.Sprintf("/procurement/grns/new?po_id=%d", id)
	require.Contains(t, c.do(http.MethodGet, mine, nil, nil).Body.String(), receive)
	require.Equal(t, http.StatusNotFound, stranger.do(http.MethodGet, receive, nil, nil).Code)
	page = c.do(http.MethodGet, receive, nil, nil).Body.String()
	require.Contains(t, page, `value="30000.0000"`)
	require.NotContains(t, page, theirs)
	arrived := url.Values{"po_id": {fmt.Sprint(id)}, "warehouse_id": {fmt.Sprint(p.warehouse)}, "received_at": {time.Now().Format(time.DateOnly)}, "product": {wire, bolt, bolt}, "qty": {"0", "2", "2.5"}, "unit_cost": {"30000", "1000", "1000"}, "lot_number": {"", "L1", ""}, "expiry_date": {"", "2028-01-31", ""}}
	_, page = c.tell("/procurement/grns", arrived)
	require.Contains(t, page, "enter the lot number")
	require.Contains(t, page, `value="L1"`)
	arrived["lot_number"] = []string{"", "L1", "L2"}
	_, page = c.tell("/procurement/grns", arrived)
	require.Contains(t, page, "post it to add the stock")
	page = c.do(http.MethodGet, receive, nil, nil).Body.String()
	require.Contains(t, page, `value="10.0000"`, "the wire has not come")
	require.NotContains(t, page, `value="4.5000"`)
	p.controlAccounts()
	receipt := p.id(`SELECT MAX(id) FROM grns WHERE po_id=$1`, id)
	c.do(http.MethodPost, fmt.Sprintf("/procurement/grns/%d/post", receipt), nil, nil)
	require.Equal(t, "L1 2.0000 2028-01-31,L2 2.5000", p.text(`SELECT STRING_AGG(CONCAT_WS(' ',lot_number,qty_on_hand,expiry_date),',' ORDER BY lot_number) FROM inventory_lots l JOIN products x ON x.id=l.product_id WHERE x.sku=$1`, bolt))

	// The invoice has the prices and taxes of the order, and agrees.
	p.exec(`INSERT INTO ap_matching_policies(name,company_id,effective_from,auto_post) VALUES('exact',$1,CURRENT_DATE,FALSE)`, p.company)
	arrived["product"], arrived["qty"], arrived["unit_cost"], arrived["lot_number"], arrived["expiry_date"] = []string{wire}, []string{"10"}, []string{"30000"}, nil, nil
	c.do(http.MethodPost, "/procurement/grns", arrived, nil)
	c.do(http.MethodPost, fmt.Sprintf("/procurement/grns/%d/post", p.id(`SELECT MAX(id) FROM grns WHERE po_id=$1`, id)), nil, nil)
	for range 6 {
		c.do(http.MethodGet, "/procurement/pos", nil, nil)
	}
	_, page = c.tell("/finance/ap/invoices", url.Values{"source_type": {"po"}, "source_id": {fmt.Sprint(id)}, "due_date": {"2027-03-31"}})
	require.Contains(t, page, "It agrees with the order and the receipts")
	require.Equal(t, "304500.00 33000.00 337500.00", p.text(`SELECT subtotal||' '||tax_amount||' '||total FROM ap_invoices WHERE po_id=$1`, id))

	// Its last prices are proposed the next time.
	_, request = p.request(url.Values{"product": {wire}, "qty": {"3"}, "supplier_id": {fmt.Sprint(p.supplier)}})
	page = c.do(http.MethodGet, fmt.Sprintf("/procurement/pos/new?pr_id=%d", request), nil, nil).Body.String()
	require.Contains(t, page, `value="30000.0000"`)
	_, page = c.tell(mine+"/close", nil)
	require.Contains(t, page, "The order was closed")

	// Somebody who may only look sees no way to change anything.
	p.user("reader", p.company, "procurement.view")
	reader := p.signIn("reader")
	page = reader.do(http.MethodGet, "/procurement/prs", nil, nil).Body.String()
	require.NotContains(t, page, `method="post" action="/procurement/`)
	require.Equal(t, http.StatusForbidden, reader.do(http.MethodPost, "/procurement/prs", url.Values{"product": {wire}, "qty": {"1"}}, nil).Code)
	require.Equal(t, http.StatusForbidden, reader.do(http.MethodGet, mine+"/edit", nil, nil).Code)
}

// TestPurchasingInTheSmallestProfile: the same forms, and no page for a single order.
func TestPurchasingInTheSmallestProfile(t *testing.T) {
	p := newPurchasing(t, "v0.10-core")
	wire := p.goods(p.company, "WIRE", "")
	_, page := p.buyer.tell("/procurement/pos", url.Values{"supplier_id": {fmt.Sprint(p.supplier)}, "expected_warehouse_id": {fmt.Sprint(p.warehouse)}, "product": {wire}, "qty": {"2"}, "price": {"500"}})
	require.Contains(t, page, "was made")
	order := fmt.Sprintf("/procurement/pos/%d", p.id(`SELECT MAX(id) FROM pos WHERE company_id=$1`, p.company))
	_, free := p.buyer.tell("/procurement/pos", url.Values{"supplier_id": {fmt.Sprint(p.supplier)}, "expected_warehouse_id": {fmt.Sprint(p.warehouse)}, "product": {wire}, "qty": {"2"}, "price": {""}})
	require.Contains(t, free, "Enter the prices", "nobody could enter them later")
	require.NotContains(t, page, order+`"`)
	require.Contains(t, page, order+`/submit"`)
	for _, path := range []string{order, order + "/edit"} {
		require.Equal(t, http.StatusNotFound, p.buyer.do(http.MethodGet, path, nil, nil).Code)
	}
	for _, path := range []string{order + "/edit", order + "/reject", order + "/cancel", order + "/close", "/procurement/grns/1/cancel"} {
		require.Contains(t, []int{http.StatusNotFound, http.StatusMethodNotAllowed}, p.buyer.do(http.MethodPost, path, nil, nil).Code, path)
	}
}

// TestStockThatRunsShortIsRequestedOnce: pressing the button again asks for nothing more.
func TestStockThatRunsShortIsRequestedOnce(t *testing.T) {
	p := newPurchasing(t, "full")
	short, enough := p.goods(p.company, "SHORT", ""), p.goods(p.company, "ENOUGH", "")
	p.exec(`UPDATE products SET min_stock=10,reorder_target=25,preferred_supplier_id=$2 WHERE sku=ANY($1)`, []string{short, enough}, p.supplier)
	p.exec(`INSERT INTO inventory_balances(warehouse_id,product_id,qty,avg_cost) SELECT $2,id,CASE sku WHEN $1 THEN 4 ELSE 10 END,1 FROM products WHERE sku=ANY($3)`, short, p.warehouse, []string{short, enough})
	press := func() { p.buyer.do(http.MethodPost, "/inventory/reorder-requests", nil, nil) }
	requested := func() string {
		return p.text(`SELECT COALESCE(STRING_AGG(x.sku||' '||TRIM_SCALE(l.qty),',' ORDER BY l.id),'') FROM prs r JOIN pr_lines l ON l.pr_id=r.id JOIN products x ON x.id=l.product_id WHERE r.company_id=$1`, p.company)
	}
	require.Equal(t, 2, p.atOnce("buyer", "/inventory/reorder-requests", url.Values{}))
	require.Equal(t, short+" 21", requested(), "up to the target, once")
	press()
	require.Equal(t, short+" 21", requested())

	// It is ordered, and part of it comes: that is in stock now and not on its way any more.
	request := p.id(`SELECT MAX(id) FROM prs WHERE company_id=$1`, p.company)
	p.buyer.do(http.MethodPost, fmt.Sprintf("/procurement/prs/%d/submit", request), nil, nil)
	require.Equal(t, http.StatusSeeOther, p.buyer.do(http.MethodPost, "/procurement/pos", url.Values{"pr_id": {fmt.Sprint(request)}, "expected_warehouse_id": {fmt.Sprint(p.warehouse)}, "product": {short}, "qty": {"21"}, "price": {"5"}}, nil).Code)
	press()
	require.Equal(t, short+" 21", requested())
	p.exec(`UPDATE pos SET status='CANCELLED' WHERE company_id=$1`, p.company)
	press()
	require.Equal(t, short+" 21,"+short+" 21", requested(), "nothing is on its way")

	// Nor are orders for services, and old drafts without prices that nobody can submit. A
	// product whose supplier belongs to another company does not stop the others.
	p.exec(`UPDATE prs SET status='CLOSED' WHERE company_id=$1`, p.company)
	order := func(status, price string, service bool) {
		id := p.id(`INSERT INTO pos(number,supplier_id,status,company_id,is_service) VALUES('OLD'||nextval('pos_id_seq')||$1,$2,$3,$4,$5) RETURNING id`, p.suffix, p.supplier, status, p.company, service)
		p.exec(`INSERT INTO po_lines(po_id,product_id,qty,price) SELECT $1,id,100,$3::numeric FROM products WHERE sku=$2`, id, short, price)
	}
	order("DRAFT", "0", false)
	order("APPROVED", "5", true)
	_, _, elsewhere := p.httpSuite.company("B")
	p.goods(nil, "SHARED", fmt.Sprintf("min_stock=10,preferred_supplier_id=%d", elsewhere))
	p.exec(`INSERT INTO inventory_balances(warehouse_id,product_id,qty,avg_cost) SELECT $1,id,0,1 FROM products WHERE sku=$2`, p.warehouse, "SHARED"+p.suffix)
	press()
	require.Equal(t, short+" 21,"+short+" 21,"+short+" 21", requested())
	order("DRAFT", "5", false)
	p.exec(`UPDATE prs SET status='CLOSED' WHERE company_id=$1`, p.company)
	press()
	require.Equal(t, short+" 21,"+short+" 21,"+short+" 21", requested(), "that draft counts")
}

// TestAnOrderIsApprovedAsItWasSubmitted: somebody who changes it in that moment does not get
// another amount past the limit; and what refers to its lines survives a change.
func TestAnOrderIsApprovedAsItWasSubmitted(t *testing.T) {
	p := newPurchasing(t, "full")
	wire, bolt := p.goods(p.company, "WIRE", ""), p.goods(p.company, "BOLT", "")
	form := url.Values{"supplier_id": {fmt.Sprint(p.supplier)}, "expected_warehouse_id": {fmt.Sprint(p.warehouse)}, "product": {wire, bolt}, "qty": {"1", "1"}, "price": {"100", "100"}}
	p.buyer.tell("/procurement/pos", form)
	id := p.id(`SELECT MAX(id) FROM pos WHERE company_id=$1`, p.company)
	order := fmt.Sprintf("/procurement/pos/%d", id)

	busy, err := p.pool.Begin(t.Context())
	require.NoError(t, err)
	defer func() { _ = busy.Rollback(context.Background()) }()
	_, err = busy.Exec(t.Context(), `UPDATE pos SET note='x' WHERE id=$1`, id)
	require.NoError(t, err)
	_, err = busy.Exec(t.Context(), `UPDATE po_lines SET price=50000000 WHERE po_id=$1`, id)
	require.NoError(t, err)
	page := make(chan string)
	go func() {
		_, body := p.buyer.tell(order+"/submit", nil)
		page <- body
	}()
	p.waitForLock()
	require.NoError(t, busy.Commit(t.Context()))
	require.Contains(t, <-page, "somebody else may have dealt with it")
	require.Equal(t, "DRAFT", p.text(`SELECT status FROM pos WHERE id=$1`, id))

	line := p.id(`SELECT MIN(id) FROM po_lines WHERE po_id=$1`, id)
	accepted := p.id(`INSERT INTO po_contract_variances(company_id,po_id,po_line_id,variance_type,approval_status) VALUES($1,$2,$3,'PRICE_VARIANCE','APPROVED') RETURNING id`, p.company, id, line)
	state := func() string {
		return p.text(`SELECT v.approval_status||' '||TRIM_SCALE(l.qty)||' x '||TRIM_SCALE(l.price)||' of '||(SELECT COUNT(*) FROM po_lines WHERE po_id=l.po_id) FROM po_contract_variances v JOIN po_lines l ON l.id=v.po_line_id WHERE v.id=$1`, accepted)
	}
	form["product"], form["qty"], form["price"] = []string{bolt, wire, bolt}, []string{"3", "2", "1"}, []string{"100", "50000000", "90"}
	p.buyer.tell(order+"/edit", form)
	require.Equal(t, "APPROVED 2 x 50000000 of 3", state(), "at the price that was accepted")
	form["product"], form["qty"], form["price"] = []string{wire}, []string{"2"}, []string{"60000000"}
	p.buyer.tell(order+"/edit", form)
	require.Equal(t, "PENDING 2 x 60000000 of 1", state())
	p.exec(`UPDATE po_contract_variances SET approval_status='APPROVED' WHERE id=$1`, accepted)
	p.exec(`DELETE FROM fx_daily_rates WHERE quote_currency='USD'`) // other tests leave theirs
	p.exec(`INSERT INTO fx_daily_rates(base_currency,quote_currency,rate_date,rate,source) VALUES('IDR','USD',CURRENT_DATE,10000,'MANUAL')`)
	form["currency"] = []string{"USD"}
	p.buyer.tell(order+"/edit", form)
	require.Equal(t, "PENDING 2 x 60000000 of 1", state(), "dollars are another price")

	for says, wrong := range map[string]url.Values{
		"no exchange rate":       {"currency": {"XXX"}},
		"above zero":             {"qty": {"0.00001"}},
		"too large":              {"price": {"99999999999"}},
		"unknown tax":            {"tax_id": {"999999"}},
		"is not active any more": {"product": {p.goods(p.company, "GONE", "is_active=FALSE")}},
	} {
		tried := url.Values{}
		for name, values := range form {
			tried[name] = values
		}
		for name, values := range wrong {
			tried[name] = values
		}
		_, body := p.buyer.tell(order+"/edit", tried)
		require.Contains(t, body, says)
	}
	require.Equal(t, http.StatusOK, p.buyer.do(http.MethodGet, "/procurement/prs?page=9223372036854775807", nil, nil).Code)
}

// TestAMistakeInAReceiptCanBeUndone: its cost is that of the order unless another is given, a
// serial number is a piece, and a draft can be dropped.
func TestAMistakeInAReceiptCanBeUndone(t *testing.T) {
	p := newPurchasing(t, "v0.11-finance")
	c := p.buyer
	phone := p.goods(p.company, "PHONE", "track_serial=TRUE")
	order := p.id(`INSERT INTO pos(number,supplier_id,status,company_id,expected_warehouse_id,currency) VALUES('PO'||$1,$2,'APPROVED',$3,$4,'IDR') RETURNING id`, p.suffix, p.supplier, p.company, p.warehouse)
	p.exec(`INSERT INTO po_lines(po_id,product_id,qty,price) SELECT $1,id,q,v FROM products,(VALUES(1,1000),(3,2000)) x(q,v) WHERE sku=$2`, order, phone)
	form := url.Values{"po_id": {fmt.Sprint(order)}, "warehouse_id": {fmt.Sprint(p.warehouse)}, "product": {phone, phone}, "qty": {"2", "1"}, "serial_numbers": {"A, B", "A"}}
	_, page := c.tell("/procurement/grns", form)
	require.Contains(t, page, "Line 2: the serial number &#34;A&#34; is written twice")
	form["serial_numbers"] = []string{"A, B", "C"}
	_, page = c.tell("/procurement/grns", form)
	require.Contains(t, page, "was made")
	receipt := p.id(`SELECT MAX(id) FROM grns WHERE po_id=$1`, order)
	require.Equal(t, "1750.0000 1750.0000", p.text(`SELECT STRING_AGG(unit_cost::text,' ') FROM grn_lines WHERE grn_id=$1`, receipt), "4 cost 7000")

	other, _, _ := p.httpSuite.company("B")
	_, stranger := p.everything("stranger", other)
	cancel := fmt.Sprintf("/procurement/grns/%d/cancel", receipt)
	require.Equal(t, http.StatusNotFound, stranger.do(http.MethodPost, cancel, nil, nil).Code)
	_, page = c.tell(cancel, nil)
	require.Contains(t, page, "can be received again")
	_, page = c.tell(cancel, nil)
	require.Contains(t, page, "somebody else may have dealt with it")
	form["unit_cost"] = []string{"0", ""} // one was a gift
	c.tell("/procurement/grns", form)
	receipt = p.id(`SELECT MAX(id) FROM grns WHERE po_id=$1`, order)
	require.Equal(t, "0.0000 1750.0000", p.text(`SELECT STRING_AGG(unit_cost::text,' ' ORDER BY id) FROM grn_lines WHERE grn_id=$1`, receipt))
	p.controlAccounts()
	c.do(http.MethodPost, fmt.Sprintf("/procurement/grns/%d/post", receipt), nil, nil)
	require.Equal(t, "POSTED 3", p.text(`SELECT g.status||' '||(SELECT COUNT(*) FROM inventory_serials s JOIN products x ON x.id=s.product_id WHERE x.sku=$2) FROM grns g WHERE g.id=$1`, receipt, phone))
	require.Equal(t, http.StatusSeeOther, c.do(http.MethodPost, fmt.Sprintf("/procurement/grns/%d/cancel", receipt), nil, nil).Code)
	require.Equal(t, "POSTED", p.text(`SELECT status FROM grns WHERE id=$1`, receipt), "it is in stock")

	// An order of an earlier release has no price, and nobody gets goods for nothing by accident.
	wire := p.goods(p.company, "WIRE", "")
	free := p.id(`INSERT INTO pos(number,supplier_id,status,company_id,expected_warehouse_id,currency) VALUES('FREE'||$1,$2,'APPROVED',$3,$4,'IDR') RETURNING id`, p.suffix, p.supplier, p.company, p.warehouse)
	p.exec(`INSERT INTO po_lines(po_id,product_id,qty,price) SELECT $1,id,10,0 FROM products WHERE sku=$2`, free, wire)
	page = c.do(http.MethodGet, fmt.Sprintf("/procurement/grns/new?po_id=%d", free), nil, nil).Body.String()
	require.Contains(t, page, `value="10.0000"`)
	require.NotContains(t, page, `value="0.0000"`)
	unpriced := url.Values{"po_id": {fmt.Sprint(free)}, "warehouse_id": {fmt.Sprint(p.warehouse)}, "product": {wire}, "qty": {"10"}, "unit_cost": {""}}
	_, page = c.tell("/procurement/grns", unpriced)
	require.Contains(t, page, "This order has no prices")
	unpriced["unit_cost"] = []string{"0"}
	c.tell("/procurement/grns", unpriced)
	require.Equal(t, "0.0000", p.text(`SELECT unit_cost::text FROM grn_lines l JOIN grns g ON g.id=l.grn_id WHERE g.po_id=$1`, free))

	form["product"], form["qty"], form["serial_numbers"], form["unit_cost"] = []string{phone, phone}, []string{"0", "1"}, []string{"", "C"}, nil
	for range 4 {
		c.do(http.MethodGet, "/procurement/pos", nil, nil)
	}
	_, page = c.tell("/procurement/grns", form)
	require.Contains(t, page, "These serial numbers exist already: C")
	form["serial_numbers"] = []string{"", ""}
	_, page = c.tell("/procurement/grns", form)
	require.Contains(t, page, "Line 2: enter one serial number")
}
