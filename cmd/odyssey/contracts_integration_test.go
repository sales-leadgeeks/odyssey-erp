//go:build integration

package main

import (
	"encoding/json"
	"fmt"
	"maps"
	"math/rand"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// contracting writes contracts and orders on the pages: somebody who buys, and somebody who decides.
type contracting struct {
	*purchasing
	boss  *sweepClient
	wire  string
	today time.Time
}

func newContracting(t *testing.T) *contracting { return newContractingFor(t, "full") }

func newContractingFor(t *testing.T, profile string) *contracting {
	c := &contracting{purchasing: newPurchasing(t, profile), today: shared.BusinessToday()}
	bossID, boss := c.everything("boss", c.company)
	c.boss, c.wire = boss, c.goods(c.company, "WIRE", "")
	policy := c.id(`INSERT INTO approval_policies(name,module,company_id,min_amount,created_by) VALUES('any','PO',$1,0,$2) RETURNING id`, c.company, bossID)
	c.exec(`INSERT INTO approval_policy_steps(policy_id,step_order,name,approver_user_id) VALUES($1,1,'one',$2)`, policy, bossID)
	return c
}

func (c *contracting) day(days int) string { return c.today.AddDate(0, 0, days).Format(time.DateOnly) }

// contract is the form of a contract for wire at 1000, with changes.
func (c *contracting) contract(changes url.Values) url.Values {
	form := url.Values{"supplier_id": {fmt.Sprint(c.supplier)}, "currency": {"IDR"}, "effective_from": {c.day(0)}, "effective_to": {c.day(100)}, "notice_days": {"30"}, "once": {fmt.Sprint(rand.Int63())},
		"product": {c.wire}, "price": {"1000"}, "from_quantity": {""}, "days": {"7"}, "agreed_quantity": {"100"}, "agreed_amount": {""}, "tolerance": {""}}
	maps.Copy(form, changes)
	return form
}

// step takes a step of a contract as the page offers it.
func (c *contracting) step(by *sweepClient, id int64, name string, more url.Values) string {
	form := url.Values{"was": {c.text(`SELECT (EXTRACT(EPOCH FROM updated_at)*1000000)::bigint::text FROM supplier_contracts WHERE id=$1`, id)}}
	maps.Copy(form, more)
	_, page := by.tell(fmt.Sprintf("/procurement/contracts/%d/%s", id, name), form)
	return page
}

// active makes a contract that counts.
func (c *contracting) active(changes url.Values) int64 {
	c.t.Helper()
	code, page := c.buyer.tell("/procurement/contracts", c.contract(changes))
	require.Equal(c.t, http.StatusSeeOther, code, page)
	id := c.id(`SELECT MAX(id) FROM supplier_contracts WHERE company_id=$1`, c.company)
	c.step(c.buyer, id, "submit", nil)
	c.step(c.boss, id, "approve", nil)
	require.Equal(c.t, "ACTIVE", c.text(`SELECT status FROM supplier_contracts WHERE id=$1`, id))
	return id
}

// order writes an order for wire, and returns its address.
func (c *contracting) order(quantity, price string, changes url.Values) (int64, string) {
	c.t.Helper()
	form := url.Values{"supplier_id": {fmt.Sprint(c.supplier)}, "expected_warehouse_id": {fmt.Sprint(c.warehouse)}, "currency": {"IDR"}, "product": {c.wire}, "qty": {quantity}, "price": {price}}
	maps.Copy(form, changes)
	code, page := c.buyer.tell("/procurement/pos", form)
	require.Equal(c.t, http.StatusSeeOther, code, page)
	id := c.id(`SELECT MAX(id) FROM pos WHERE company_id=$1`, c.company)
	return id, fmt.Sprintf("/procurement/pos/%d", id)
}

func (c *contracting) shows(path string) string {
	return c.buyer.do(http.MethodGet, path, nil, nil).Body.String()
}

// TestAContractFromDraftToItsNextVersion goes the way of a contract with every step, right and wrong.
func TestAContractFromDraftToItsNextVersion(t *testing.T) {
	c := newContracting(t)
	const list = "/procurement/contracts"
	elsewhere, _, foreign := c.httpSuite.company("B")
	_, stranger := c.everything("stranger", elsewhere)
	c.user("viewer", c.company, "procurement.contract.view")
	viewer := c.signIn("viewer")
	author := c.user("author", c.company, "procurement.contract.manage", "procurement.contract.approve")
	writer := c.signIn("author")

	// What is wrong is said, and what was typed stays.
	for says, wrong := range map[string]url.Values{
		"Choose the supplier":                                      {"supplier_id": {""}},
		"The last day cannot be before the first":                  {"effective_to": {c.day(-1)}},
		"A currency has three letters":                             {"currency": {"RP"}},
		"between 0 and 730 days":                                   {"notice_days": {"-3"}},
		"Fill in at least one line":                                {"product": {""}, "price": {""}, "days": {""}, "agreed_quantity": {""}},
		"Line 1: there is no product":                              {"product": {"NO-SUCH"}},
		"Line 1: price: Enter a plain number":                      {"price": {"cheap"}},
		"Line 1: price: it cannot be negative":                     {"price": {"-1"}},
		"Line 1: enter the agreed quantity or the agreed value":    {"agreed_amount": {"5000"}},
		"Line 1: a tolerance is 100% at most":                      {"tolerance": {"101"}},
		"Line 2: the product and its smallest quantity are those":  {"product": {c.wire, c.wire}, "price": {"1000", "900"}, "from_quantity": {"", "0"}},
		"Line 2: write what was agreed for a product on one of it": {"product": {c.wire, c.wire}, "price": {"1000", "900"}, "from_quantity": {"", "50"}, "agreed_quantity": {"100", "100"}},
		"There is no document with this number":                    {"document": {"NO-SUCH"}},
	} {
		wrong.Set("note", "for the <workshop>")
		code, page := writer.tell(list, c.contract(wrong))
		require.Equal(t, http.StatusBadRequest, code, says)
		require.Contains(t, page, says)
		require.Contains(t, page, "for the &lt;workshop&gt;", says)
	}
	require.Equal(t, http.StatusBadRequest, writer.do(http.MethodPost, list, c.contract(url.Values{"supplier_id": {fmt.Sprint(foreign)}}), nil).Code)
	require.Zero(t, c.id(`SELECT COUNT(*) FROM supplier_contracts WHERE company_id=$1`, c.company))

	// The form is carried out once.
	form := c.contract(url.Values{"payment_terms": {"30 days"}})
	require.Equal(t, 2, c.atOnce("author", list, form), "the second is told that it was sent already")
	id := c.id(`SELECT id FROM supplier_contracts WHERE company_id=$1`, c.company)
	path, state := fmt.Sprintf("%s/%d", list, id), func() string { return c.text(`SELECT status FROM supplier_contracts WHERE id=$1`, id) }
	number := c.text(`SELECT number FROM supplier_contracts WHERE id=$1`, id)
	require.Equal(t, "1000.0000 0.0000 7 100.0000 0.00", c.text(`SELECT CONCAT_WS(' ',unit_price,min_quantity,lead_time_days,agreed_quantity,agreed_value,tolerance_percent) FROM contract_price_lines WHERE contract_id=$1`, id))

	// Whoever may only look sees it without a form; nobody else sees it at all.
	page := viewer.do(http.MethodGet, path, nil, nil).Body.String()
	require.Contains(t, page, number)
	require.NotContains(t, page, path+"/")
	require.Contains(t, viewer.do(http.MethodGet, list+"?q="+c.wire, nil, nil).Body.String(), number)
	require.NotContains(t, viewer.do(http.MethodGet, list+"?state=ACTIVE", nil, nil).Body.String(), number)
	for _, action := range []string{"edit", "submit", "approve", "reject", "cancel", "terminate", "versions"} {
		require.Equal(t, http.StatusForbidden, viewer.do(http.MethodPost, path+"/"+action, form, nil).Code, action)
		require.Equal(t, http.StatusNotFound, stranger.do(http.MethodPost, path+"/"+action, form, nil).Code, action)
	}
	require.Equal(t, http.StatusNotFound, stranger.do(http.MethodGet, path, nil, nil).Code)
	require.NotContains(t, stranger.do(http.MethodGet, list, nil, nil).Body.String(), number)

	// Whoever wrote it does not decide, whatever else they may do, and neither does whoever changed it last.
	require.Contains(t, c.step(writer, id, "approve", nil), "Somebody else has changed or decided this meanwhile", "it is a draft")
	require.Contains(t, c.step(writer, id, "submit", nil), "The contract was submitted")
	require.Contains(t, c.step(writer, id, "approve", nil), "Somebody else has to decide")
	require.Contains(t, c.step(writer, id, "reject", url.Values{"reason": {"x"}}), "Somebody else has to decide")
	require.NotContains(t, writer.do(http.MethodGet, path, nil, nil).Body.String(), path+"/approve")
	require.Contains(t, c.step(c.boss, id, "reject", nil), "Enter the reason")
	require.Contains(t, c.step(c.boss, id, "reject", url.Values{"reason": {"too <dear>"}}), "too &lt;dear&gt;")
	require.Equal(t, "DRAFT", state())
	code, page := c.boss.tell(path+"/edit", c.contract(url.Values{"price": {"950", "900"}, "product": {c.wire, c.wire}, "from_quantity": {"", "50"}, "days": {"7", "9"}, "agreed_quantity": {"", "100"}}))
	require.Equal(t, http.StatusSeeOther, code, page)
	c.step(writer, id, "submit", nil)
	require.Contains(t, c.step(c.boss, id, "approve", nil), "Somebody else has to decide", "the boss changed it last")
	require.Contains(t, c.step(writer, id, "approve", nil), "Somebody else has to decide", "and the author made it")
	require.Contains(t, c.step(c.buyer, id, "approve", url.Values{"was": {"1"}}), "Somebody else has changed or decided this meanwhile", "that is not what the page showed")
	require.Equal(t, "APPROVAL", state())
	require.Contains(t, c.step(c.buyer, id, "approve", nil), "The contract was approved")
	require.Equal(t, "ACTIVE", state())
	require.Equal(t, "create,submit,reject,change,submit,approve", c.text(`SELECT STRING_AGG(action,',' ORDER BY id) FROM audit_logs WHERE entity='supplier_contract' AND entity_id=$1::text AND company_id=$2`, fmt.Sprint(id), c.company))
	code, _ = c.boss.tell(path+"/edit", c.contract(nil))
	require.Equal(t, http.StatusSeeOther, code)
	require.Equal(t, "950.0000", c.text(`SELECT MAX(unit_price)::text FROM contract_price_lines WHERE contract_id=$1`, id), "nothing changes in one that counts")

	// Two people who edit do not overwrite each other. The first version counts until the second one begins.
	_, page = writer.tell(path+"/versions", nil)
	require.Contains(t, page, "The new version was made as a draft")
	next := c.id(`SELECT id FROM supplier_contracts WHERE replaces_id=$1`, id)
	require.Equal(t, number+" 2 2", c.text(`SELECT number||' '||version||' '||(SELECT COUNT(*) FROM contract_price_lines WHERE contract_id=c.id) FROM supplier_contracts c WHERE id=$1`, next))
	writer.tell(path+"/versions", nil)
	require.EqualValues(t, 1, c.id(`SELECT COUNT(*) FROM supplier_contracts WHERE replaces_id=$1`, id), "it is there already")
	newer := fmt.Sprintf("%s/%d", list, next)
	opened := writer.do(http.MethodGet, newer+"/edit", nil, nil).Body.String()
	_, after, _ := strings.Cut(opened, `name="seen" value="`)
	stale, _, _ := strings.Cut(after, `"`)
	later := c.contract(url.Values{"effective_from": {c.day(10)}, "effective_to": {c.day(200)}, "price": {"1100"}})
	c.boss.tell(newer+"/edit", later)
	later.Set("seen", stale)
	code, page = writer.tell(newer+"/edit", later)
	require.Equal(t, http.StatusBadRequest, code, page)
	c.step(writer, next, "submit", nil)
	c.step(c.buyer, next, "approve", nil)
	require.Equal(t, "ACTIVE until "+c.day(9), c.text(`SELECT status||' until '||effective_to FROM supplier_contracts WHERE id=$1`, id))
	require.Equal(t, "ACTIVE", c.text(`SELECT status FROM supplier_contracts WHERE id=$1`, next))
	require.Contains(t, c.shows(newer), "Version 1 still ends on the day before this one begins", "should somebody end this one")
	require.NotContains(t, c.shows(path), "still ends on the day before")
	terms := func(quantity string) string {
		var answer struct {
			Price, Text string
			Days        int
		}
		w := writer.do(http.MethodGet, "/procurement/pos/terms", nil, nil)
		require.Equal(t, http.StatusForbidden, w.Code, "it is for those who write orders")
		w = c.buyer.do(http.MethodGet, fmt.Sprintf("/procurement/pos/terms?supplier_id=%d&currency=idr&product=%s&qty=%s", c.supplier, c.wire, quantity), nil, nil)
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &answer), w.Body.String())
		return fmt.Sprintf("%s in %d", answer.Price, answer.Days)
	}
	require.Equal(t, "950 in 7", terms("10"))
	require.Equal(t, "900 in 9", terms("50"))
	c.exec(`UPDATE supplier_contracts SET effective_from=CURRENT_DATE-30,effective_to=CURRENT_DATE-2 WHERE id=$1`, id)
	c.exec(`UPDATE supplier_contracts SET effective_from=CURRENT_DATE-1 WHERE id=$1`, next)
	require.Equal(t, "1100 in 7", terms("10"))

	// A version that begins at once replaces the one before.
	c.buyer.tell(newer+"/versions", nil)
	third := c.id(`SELECT id FROM supplier_contracts WHERE replaces_id=$1`, next)
	c.step(c.buyer, third, "submit", nil)
	c.step(c.boss, third, "approve", nil)
	require.Equal(t, "REPLACED until "+c.day(-1), c.text(`SELECT status||' until '||effective_to FROM supplier_contracts WHERE id=$1`, next))
	require.Contains(t, c.step(c.buyer, third, "terminate", nil), "Enter the reason")
	require.Contains(t, c.step(c.buyer, third, "terminate", url.Values{"reason": {"went bankrupt"}}), "went bankrupt")
	require.Equal(t, " in 0", terms("10"), "nothing counts any more")
	require.NotZero(t, author)

	// A draft that nobody wants, and one whose last day is over.
	c.buyer.tell(list, c.contract(nil))
	last := c.id(`SELECT MAX(id) FROM supplier_contracts WHERE company_id=$1`, c.company)
	c.exec(`UPDATE supplier_contracts SET effective_from=CURRENT_DATE-9,effective_to=CURRENT_DATE-3 WHERE id=$1`, last)
	require.Contains(t, c.step(c.buyer, last, "submit", nil), "Its last day is over")
	require.Contains(t, c.step(c.buyer, last, "cancel", nil), "The draft was cancelled")
}

// TestAnOrderKeepsToItsContract: an order takes price and days from the contract, says how it differs, and is approved
// after somebody else has accepted that.
func TestAnOrderKeepsToItsContract(t *testing.T) {
	c := newContracting(t)
	rule := func(rule string) {
		_, page := c.boss.tell("/procurement/settings", url.Values{"contract_rule": {rule}, "delivery": {"35"}, "quality": {"25"}, "price": {"20"}, "answers": {"10"}, "judgement": {"10"}})
		require.Contains(t, page, "The rules were saved")
	}
	status := func(id int64) string { return c.text(`SELECT status FROM pos WHERE id=$1`, id) }
	contract := c.active(url.Values{"tolerance": {"5"}})
	number := c.text(`SELECT number FROM supplier_contracts WHERE id=$1`, contract)
	other := c.id(`INSERT INTO suppliers(code,name,company_id) VALUES('OTHER','Other / Lain',$1) RETURNING id`, c.company)
	outsider, _, _ := c.httpSuite.company("B")
	_, stranger := c.everything("stranger", outsider)
	c.user("nobody", c.company, "procurement.view", "procurement.edit", "procurement.variance.view")
	nobody := c.signIn("nobody")

	// The price and the day come from the contract, and the page shows it.
	id, order := c.order("40", "", nil)
	require.Equal(t, "1000.0000 "+c.day(7), c.text(`SELECT l.price||' '||o.expected_date FROM pos o JOIN po_lines l ON l.po_id=o.id WHERE o.id=$1`, id))
	page := c.shows(order)
	require.Contains(t, page, number)
	require.NotContains(t, page, "Differs from a contract")
	require.Contains(t, c.shows(fmt.Sprintf("/procurement/contracts/%d", contract)), `<td class="numeric-right">0%</td>`, "a draft takes nothing")
	c.buyer.tell(order+"/submit", nil)
	_, page = c.boss.tell(order+"/approve", nil)
	require.Equal(t, "APPROVED", status(id), page)
	page = c.shows(fmt.Sprintf("/procurement/contracts/%d", contract))
	require.Contains(t, page, "40%")
	require.Contains(t, page, c.text(`SELECT number FROM pos WHERE id=$1`, id))
	// Within the tolerance nothing is said. A request proposes the price of the contract, too.
	_, order = c.order("1", "1050", nil)
	require.NotContains(t, c.shows(order), "Differs from a contract")
	_, request := c.request(url.Values{"product": {c.wire}, "qty": {"3"}, "supplier_id": {fmt.Sprint(c.supplier)}})
	c.buyer.tell(fmt.Sprintf("/procurement/prs/%d/submit", request), nil)
	require.Contains(t, c.shows(fmt.Sprintf("/procurement/pos/new?pr_id=%d", request)), `name="price" inputmode="decimal" aria-label="Harga satuan / Unit price" value="1000.0000"`)

	// A dearer one says so, and waits for somebody else.
	id, order = c.order("70", "1050.01", nil)
	page = c.shows(order)
	require.Contains(t, page, "IDR 1050.01 is 5% dearer than contract "+number+" (IDR 1000)")
	c.buyer.tell(order+"/submit", nil)
	require.Contains(t, c.shows("/procurement/differences"), order+`"`)
	_, page = c.boss.tell(order+"/approve", nil)
	require.Contains(t, page, "somebody with the right has to accept the difference first")
	asked := c.id(`SELECT id FROM approval_requests WHERE module='PO' AND document_id=$1`, id)
	_, page = c.boss.tell(fmt.Sprintf("/approvals/%d/approve", asked), nil)
	require.Contains(t, page, "somebody with the right has to accept the difference first")
	require.Equal(t, "APPROVAL PENDING", c.text(`SELECT o.status||' '||r.status FROM pos o JOIN approval_requests r ON r.module='PO' AND r.document_id=o.id WHERE o.id=$1`, id))
	accept := func(by *sweepClient, reason string) (int, string) {
		return by.tell(order+"/differences/accept", url.Values{"reason": {reason}})
	}
	code, _ := accept(nobody, "x")
	require.Equal(t, http.StatusForbidden, code)
	require.Equal(t, http.StatusNotFound, stranger.do(http.MethodPost, order+"/differences/accept", url.Values{"reason": {"x"}}, nil).Code)
	_, page = accept(c.buyer, "I need it")
	require.Contains(t, page, "Somebody else has to decide", "whoever asks does not accept")
	require.NotContains(t, page, order+"/differences/accept", "and is not offered to")
	_, page = accept(c.boss, " ")
	require.Contains(t, page, "Enter the reason")
	_, page = accept(c.boss, "copper got dearer")
	require.Contains(t, page, "copper got dearer")
	require.Equal(t, "APPROVED copper got dearer", c.text(`SELECT approval_status||' '||note FROM po_contract_variances WHERE po_id=$1`, id))
	c.boss.tell(order+"/approve", nil)
	require.Equal(t, "APPROVED", status(id))
	require.Contains(t, c.shows("/procurement/differences?state=accepted"), "copper got dearer")
	page = c.shows(fmt.Sprintf("/procurement/contracts/%d", contract))
	require.Contains(t, page, "110%", "40 and 70 of 100")
	require.Contains(t, page, "Melebihi / Over")
	// Closed after half of it has arrived it counts for that.
	c.exec(`WITH g AS (INSERT INTO grns(number,po_id,supplier_id,warehouse_id,status,received_at,note,company_id) SELECT 'G'||$2,id,supplier_id,$3,'POSTED',NOW(),'',company_id FROM pos WHERE id=$1 RETURNING id) INSERT INTO grn_lines(grn_id,product_id,qty,unit_cost) SELECT g.id,l.product_id,35,1050 FROM g,po_lines l WHERE l.po_id=$1`, id, c.suffix, c.warehouse)
	c.buyer.tell(order+"/close", nil)
	require.Contains(t, c.shows(fmt.Sprintf("/procurement/contracts/%d", contract)), "75%")

	// Bought from somebody else although there is a contract. Below its smallest quantity there is none.
	elsewhere := url.Values{"supplier_id": {fmt.Sprint(other)}}
	_, order = c.order("1", "10", elsewhere)
	require.Contains(t, c.shows(order), "names this product")
	rule("STOP")
	require.Contains(t, c.shows(order), "Such an order cannot be submitted")
	_, page = c.buyer.tell(order+"/submit", nil)
	require.Contains(t, page, "This company allows no order that differs from a contract")
	rule("OFF")
	require.NotContains(t, c.shows(order), "names this product")
	c.buyer.tell(order+"/submit", nil)
	_, page = c.boss.tell(order+"/approve", nil)
	require.Contains(t, page, "The order was approved")
	rule("WARN")
	code, _ = c.boss.tell("/procurement/settings", url.Values{"contract_rule": {"MAYBE"}})
	require.Equal(t, http.StatusBadRequest, code)
	require.Equal(t, http.StatusForbidden, nobody.do(http.MethodPost, "/procurement/settings", url.Values{"contract_rule": {"OFF"}}, nil).Code)
	require.NotContains(t, c.shows("/procurement/pos/new"), "FAILED")
	c.exec(`UPDATE contract_price_lines SET min_quantity=20 WHERE contract_id=$1`, contract)
	_, order = c.order("19", "10", elsewhere)
	require.NotContains(t, c.shows(order), "names this product")
	_, order = c.order("19", "9999", nil)
	require.NotContains(t, c.shows(order), "Differs from a contract")
	_, order = c.order("19", "9999", url.Values{"product": {c.wire, c.wire}, "qty": {"19", "1"}, "price": {"9999", "1000"}})
	require.Contains(t, c.shows(order), "dearer than contract", "both lines together reach it")

	// In another currency both prices are compared in that of the company.
	c.exec(`DELETE FROM fx_daily_rates WHERE quote_currency='USD'`)
	_, page = c.buyer.tell("/procurement/pos", url.Values{"supplier_id": {fmt.Sprint(c.supplier)}, "expected_warehouse_id": {fmt.Sprint(c.warehouse)}, "currency": {"USD"}, "product": {c.wire}, "qty": {"20"}, "price": {"0.12"}})
	require.Contains(t, page, "no exchange rate")
	c.exec(`INSERT INTO fx_daily_rates(base_currency,quote_currency,rate_date,rate,source) VALUES('IDR','USD',CURRENT_DATE,10000,'MANUAL')`)
	_, order = c.order("20", "0.1", url.Values{"currency": {"USD"}})
	require.NotContains(t, c.shows(order), "Differs from a contract", "a thousand rupiah")
	_, order = c.order("20", "0.12", url.Values{"currency": {"USD"}})
	require.Contains(t, c.shows(order), "20% dearer")
	id, order = c.order("20", "", url.Values{"currency": {"USD"}})
	require.Equal(t, "0.0000", c.text(`SELECT price::text FROM po_lines WHERE po_id=$1`, id), "rupiah are no price in dollars")
	require.Contains(t, c.shows(order), number)
	c.exec(`DELETE FROM fx_daily_rates WHERE quote_currency='USD'`)
}

// TestWhoeverWroteDoesNotDecide: neither about a contract nor about how an order differs from one, also after somebody
// else has written into it last.
func TestWhoeverWroteDoesNotDecide(t *testing.T) {
	c := newContracting(t)
	_, third := c.everything("third", c.company)

	// The buyer makes a contract, the third person enters the price, and the boss corrects the note.
	c.buyer.tell("/procurement/contracts", c.contract(nil))
	contract := c.id(`SELECT MAX(id) FROM supplier_contracts WHERE company_id=$1`, c.company)
	path := fmt.Sprintf("/procurement/contracts/%d", contract)
	for _, by := range []struct {
		who  *sweepClient
		note string
	}{{third, "dear"}, {c.boss, "corrected"}, {third, "and again"}, {c.boss, "corrected twice"}} {
		code, page := by.who.tell(path+"/edit", c.contract(url.Values{"price": {"2000"}, "note": {by.note}}))
		require.Equal(t, http.StatusSeeOther, code, page)
	}
	c.step(c.buyer, contract, "submit", nil)
	require.NotContains(t, third.do(http.MethodGet, path, nil, nil).Body.String(), path+"/approve")
	for name, by := range map[string]*sweepClient{"maker": c.buyer, "writer": third, "last": c.boss} {
		require.Contains(t, c.step(by, contract, "approve", nil), "Somebody else has to decide", name)
		require.Contains(t, c.step(by, contract, "reject", url.Values{"reason": {"x"}}), "Somebody else has to decide", name)
	}
	require.EqualValues(t, 3, c.id(`SELECT CARDINALITY(written_by) FROM supplier_contracts WHERE id=$1`, contract), "each once")
	// In a company of three nobody is left. It is taken back and cancelled, and one person writes another.
	require.Contains(t, c.step(c.boss, contract, "withdraw", nil), "The contract is a draft again")
	require.Contains(t, c.step(c.buyer, contract, "cancel", nil), "cancelled")
	c.buyer.tell("/procurement/contracts", c.contract(nil))
	contract = c.id(`SELECT MAX(id) FROM supplier_contracts WHERE company_id=$1`, c.company)
	c.step(c.buyer, contract, "submit", nil)
	require.Contains(t, c.step(c.boss, contract, "approve", nil), "The contract was approved")
	version := func() string {
		_, page := c.buyer.tell(fmt.Sprintf("/procurement/contracts/%d/versions", contract), nil)
		return page
	}
	require.Contains(t, version(), "The new version was made as a draft")
	require.Contains(t, version(), "There is a next version already")
	contract = c.id(`SELECT MAX(id) FROM supplier_contracts WHERE company_id=$1`, c.company)
	c.step(c.buyer, contract, "submit", nil)
	_, fourth := c.everything("fourth", c.company)
	require.Contains(t, c.step(fourth, contract, "approve", nil), "The contract was approved")

	// The third person writes an order that is too dear, and the buyer corrects its note and submits it.
	form := func(note string) url.Values {
		return url.Values{"supplier_id": {fmt.Sprint(c.supplier)}, "expected_warehouse_id": {fmt.Sprint(c.warehouse)}, "currency": {"IDR"}, "product": {c.wire}, "qty": {"1"}, "price": {"3000"}, "note": {note}}
	}
	third.tell("/procurement/pos", form("x"))
	id := c.id(`SELECT MAX(id) FROM pos WHERE company_id=$1`, c.company)
	order := fmt.Sprintf("/procurement/pos/%d", id)
	code, page := c.buyer.tell(order+"/edit", form("y"))
	require.Equal(t, http.StatusSeeOther, code, page)
	c.buyer.tell(order+"/submit", nil)
	require.NotContains(t, third.do(http.MethodGet, order, nil, nil).Body.String(), order+"/differences/accept")
	for name, by := range map[string]*sweepClient{"writer": third, "last": c.buyer} {
		_, page = by.tell(order+"/differences/accept", url.Values{"reason": {"mine"}})
		require.Contains(t, page, "Somebody else has to decide", name)
	}
	require.Contains(t, c.boss.do(http.MethodGet, order, nil, nil).Body.String(), order+"/differences/accept")
	c.boss.tell(order+"/differences/accept", url.Values{"reason": {"fine"}})
	require.Equal(t, "APPROVED fine", c.text(`SELECT approval_status||' '||note FROM po_contract_variances WHERE po_id=$1`, id))
}

// TestCoreStillAnswersPrograms: v0.10-core has the answers in JSON that it was released with, no page of contracts, and
// orders that nothing is compared with.
func TestCoreStillAnswersPrograms(t *testing.T) {
	p := newPurchasing(t, "v0.10-core")
	wire := p.id(`SELECT id FROM products WHERE sku=$1`, p.goods(p.company, "WIRE", ""))
	today := time.Now().Format(time.RFC3339)
	made := p.buyer.do(http.MethodPost, "/procurement/contracts", url.Values{"supplier_id": {fmt.Sprint(p.supplier)}, "currency": {"IDR"}, "effective_from": {today}, "product_id": {fmt.Sprint(wire)}, "min_quantity": {"1"}, "unit_price": {"10"}, "tax_rate": {"0"}, "moq": {"0"}}, nil)
	require.Equal(t, http.StatusCreated, made.Code, made.Body.String())
	var contract map[string]any
	require.NoError(t, json.Unmarshal(made.Body.Bytes(), &contract))
	require.Equal(t, "ID,CompanyID,SupplierID,Version,Status,Currency,EffectiveFrom,EffectiveTo,PaymentTerms,Incoterms,RenewalNoticeDays,ExpiryNotificationSent,CreatedBy,ApprovedBy,ApprovedAt,TerminatedAt,Note,CreatedAt,UpdatedAt,PriceLines", keysOf(t, made.Body.Bytes()))
	require.Equal(t, "DRAFT", contract["Status"])
	require.InDelta(t, 1, contract["Version"], 0)
	require.Contains(t, p.buyer.do(http.MethodGet, "/procurement/contracts", nil, nil).Body.String(), `"Status":"DRAFT"`)
	require.Equal(t, http.StatusOK, p.buyer.do(http.MethodGet, "/procurement/variances", nil, nil).Code)
	for _, path := range []string{"/procurement/settings", "/procurement/differences", "/procurement/pos/terms"} {
		require.Equal(t, http.StatusNotFound, p.buyer.do(http.MethodGet, path, nil, nil).Code, path)
	}
	page := p.buyer.do(http.MethodGet, "/procurement/pos/new", nil, nil).Body.String()
	require.NotContains(t, page, "/procurement/contracts")
	require.NotContains(t, page, "data-order-terms=")

	// An order that is dearer than an active contract is submitted as it always was.
	p.exec(`UPDATE supplier_contracts SET status='ACTIVE' WHERE company_id=$1`, p.company)
	boss, _ := p.everything("boss", p.company)
	policy := p.id(`INSERT INTO approval_policies(name,module,company_id,min_amount,created_by) VALUES('any','PO',$1,0,$2) RETURNING id`, p.company, boss)
	p.exec(`INSERT INTO approval_policy_steps(policy_id,step_order,name,approver_user_id) VALUES($1,1,'one',$2)`, policy, boss)
	p.buyer.tell("/procurement/pos", url.Values{"supplier_id": {fmt.Sprint(p.supplier)}, "expected_warehouse_id": {fmt.Sprint(p.warehouse)}, "currency": {"IDR"}, "product_id": {fmt.Sprint(wire)}, "qty": {"1"}, "price": {"99"}})
	order := p.id(`SELECT MAX(id) FROM pos WHERE company_id=$1`, p.company)
	p.buyer.tell(fmt.Sprintf("/procurement/pos/%d/submit", order), nil)
	p.signIn("boss").tell(fmt.Sprintf("/procurement/pos/%d/approve", order), nil)
	require.Equal(t, "APPROVED 0", p.text(`SELECT status||' '||(SELECT COUNT(*) FROM po_contract_variances WHERE po_id=pos.id) FROM pos WHERE id=$1`, order))
}

// keysOf lists the names of a JSON object in their order.
func keysOf(t *testing.T, body []byte) string {
	t.Helper()
	decoder := json.NewDecoder(strings.NewReader(string(body)))
	_, err := decoder.Token()
	require.NoError(t, err)
	var names []string
	for decoder.More() {
		name, err := decoder.Token()
		require.NoError(t, err)
		names = append(names, name.(string))
		var value json.RawMessage
		require.NoError(t, decoder.Decode(&value))
	}
	return strings.Join(names, ",")
}
