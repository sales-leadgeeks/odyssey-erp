//go:build integration

package main

import (
	"encoding/csv"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// withUnits runs a test in the profiles that offer further units.
func withUnits(t *testing.T, test func(t *testing.T, profile string)) {
	for _, profile := range []string{"full", "v0.11-finance"} {
		t.Run(profile, func(t *testing.T) { test(t, profile) })
	}
}

// further gives a product a unit on its page, and returns the name of it.
func (f *httpSuite) further(c *sweepClient, product int64, name, factor, barcode string) string {
	f.t.Helper()
	unit := name + f.suffix[len(f.suffix)-4:]
	id := f.id(`INSERT INTO units(code,name) VALUES($1,$1) ON CONFLICT (code) DO UPDATE SET name=EXCLUDED.name RETURNING id`, unit)
	code, page := c.tell(fmt.Sprintf("/masterdata/products/%d/units", product), url.Values{"unit_id": {fmt.Sprint(id)}, "factor": {factor}, "barcode": {barcode}, "buys": {"1"}, "sells": {"1"}})
	require.Equal(f.t, http.StatusSeeOther, code, page)
	require.EqualValues(f.t, 1, f.id(`SELECT COUNT(*) FROM product_units WHERE product_id=$1 AND unit_id=$2`, product, id), page)
	return unit
}

// takesBack gives the ledger what goods need that go back to a supplier.
func (m *matchingSuite) takesBack() {
	gain := m.id(`INSERT INTO accounts(code,name,type) VALUES($1,'Suite','EXPENSE') RETURNING id`, "GAIN"+m.suffix[8:])
	for key, account := range map[string]int64{"loss": gain, "gain": gain, "inventory": m.ledger["INVENTORY"]} {
		m.exec(`INSERT INTO account_mappings(module,key,account_id) VALUES('INVENTORY',$1,$2) ON CONFLICT (module, key, company_id) DO UPDATE SET account_id=$2`, "inventory.adjustment."+key, account)
	}
}

// TestBoughtByTheCarton: one product from the request to the debit note, in cartons and in pieces. What was written is what
// people read and pay; stock has pieces, and the ledger every cent.
func TestBoughtByTheCarton(t *testing.T) { withUnits(t, boughtByTheCarton) }

func boughtByTheCarton(t *testing.T, profile string) {
	m := newMatchingSuiteFor(t, profile)
	c := m.clerk
	m.takesBack()
	product := m.product(m.company, "TEA")
	base := m.text(`SELECT u.code FROM units u JOIN products p ON p.unit_id=u.id WHERE p.id=$1`, product)
	label := m.text(`SELECT sku FROM products WHERE id=$1`, product)
	carton := m.further(c, product, "CTN", "12", "")
	third := m.further(c, product, "THIRD", "1/3", "")
	page := func(path string, args ...any) string {
		return c.do(http.MethodGet, fmt.Sprintf(path, args...), nil, nil).Body.String()
	}
	last := func(table string) int64 {
		return m.id(`SELECT COALESCE(MAX(id),0) FROM `+table+` WHERE company_id=$1`, m.company)
	}

	// The request, in cartons. What does not come out is refused, with what does.
	line := func(quantity, unit, price string) url.Values {
		return url.Values{"product": {label}, "qty": {quantity}, "unit": {unit}, "price": {price}, "unit_cost": {price}, "supplier_id": {fmt.Sprint(m.supplier)}}
	}
	code, text := c.tell("/procurement/prs", line("1", third, ""))
	require.Equal(t, http.StatusBadRequest, code)
	require.Contains(t, text, "Line 1: This quantity does not come out in "+base+"; the nearest are 0.9999 "+third+" (0.3333 "+base+") or 1.0002 "+third+" (0.3334 "+base+")")
	_, text = c.tell("/procurement/prs", line("1", "BARREL", ""))
	require.Contains(t, text, "is bought by "+base+", "+third+", "+carton+", not BARREL")
	_, text = c.tell("/procurement/prs", line("1000", carton, ""))
	require.Contains(t, text, label+" × 1000 "+carton)
	request := last("prs")
	c.tell(fmt.Sprintf("/procurement/prs/%d/submit", request), nil)

	// The order proposes the same, and is about money in cartons.
	c.quiet()
	form := page("/procurement/pos/new?pr_id=%d", request)
	require.Contains(t, form, `value="1000"`)
	require.Contains(t, form, fmt.Sprintf("value=%q", carton))
	order := line("1000", carton, "100")
	order.Set("pr_id", fmt.Sprint(request))
	order.Set("currency", "IDR")
	order.Set("expected_warehouse_id", fmt.Sprint(m.warehouse))
	code, text = c.tell("/procurement/pos", order)
	require.Equal(t, http.StatusSeeOther, code, text)
	require.Contains(t, text, "1.000 <span>"+carton)
	require.Contains(t, text, "100.000,00")
	po := last("pos")
	require.Equal(t, "12000.0000 8.3333 "+carton+" 12/1 1000.0000 100.0000", m.text(`SELECT qty||' '||price||' '||written_unit||' '||written_num||'/'||written_den||' '||written_qty||' '||written_price FROM po_lines WHERE po_id=$1`, po))
	require.Contains(t, page("/procurement/pos"), "100.000,00")

	// The factor of a unit that was used stays, and so does the base unit; the sentence says why.
	unit := m.id(`SELECT x.id FROM product_units x JOIN units u ON u.id=x.unit_id WHERE x.product_id=$1 AND u.code=$2`, product, carton)
	where := fmt.Sprintf("/masterdata/products/%d", product)
	_, text = c.tell(fmt.Sprintf("%s/units/%d", where, unit), url.Values{"factor": {"10"}, "buys": {"1"}, "active": {"1"}})
	require.Contains(t, text, "This unit was used and stays as it is; switch it off and add another unit")
	_, text = c.tell(fmt.Sprintf("%s/units/%d/remove", where, unit), nil)
	require.Contains(t, text, "Documents or price lists have used this unit; switch it off instead")
	other := m.id(`INSERT INTO units(code,name) VALUES($1,$1) RETURNING id`, "OTHER"+m.suffix)
	edit := url.Values{"code": {label}, "name": {"Tea"}, "unit_id": {fmt.Sprint(other)}, "category_id": {m.text(`SELECT category_id::text FROM products WHERE id=$1`, product)}, "price": {"1"}, "cost_method": {"AVG"}, "is_active": {"on"}}
	code, text = c.tell(where+"/edit", edit)
	require.Equal(t, http.StatusBadRequest, code)
	require.Contains(t, text, "The base unit of "+label+" cannot be changed: it is on purchase documents")

	// The order goes through its approval.
	m.exec(`UPDATE pos SET status='APPROVED', approved_at=NOW() WHERE id=$1`, po)

	// It arrives in three parts: cartons, pieces, and the rest. Together they cost what was ordered.
	form = page("/procurement/grns/new?po_id=%d", po)
	require.Contains(t, form, fmt.Sprintf("value=%q", carton))
	require.Contains(t, form, `value="1000"`)
	receive := func(quantity, unit, cost string) int64 {
		in := line(quantity, unit, cost)
		in.Set("po_id", fmt.Sprint(po))
		in.Set("warehouse_id", fmt.Sprint(m.warehouse))
		in.Set("received_at", time.Now().Format(time.DateOnly))
		code, text := c.tell("/procurement/grns", in)
		require.Equal(t, http.StatusSeeOther, code, text)
		id := last("grns")
		c.tell(fmt.Sprintf("/procurement/grns/%d/post", id), nil)
		require.Equal(t, "POSTED", m.text(`SELECT status FROM grns WHERE id=$1`, id))
		return id
	}
	// Somebody switches the carton off meanwhile: what was ordered in it still arrives in it.
	c.tell(fmt.Sprintf("%s/units/%d", where, unit), url.Values{"buys": {"1"}, "sells": {"1"}})
	first := receive("500", carton, "100.0000")
	second := receive("1000", "", "")
	third3 := receive("5000", base, "8.3333")
	require.Equal(t, "50000.00,8333.33,41666.67", m.text(`SELECT STRING_AGG(l.value::text,',' ORDER BY l.id) FROM grn_lines l JOIN grns g ON g.id=l.grn_id WHERE g.po_id=$1`, po))
	require.EqualValues(t, 100_000, m.balance(m.ledger["INVENTORY"]))
	require.EqualValues(t, -100_000, m.balance(m.ledger["GRIR"]))
	require.Equal(t, "12000.0000 8.3333", m.text(`SELECT qty::numeric(18,4)||' '||avg_cost::numeric(18,4) FROM inventory_balances WHERE product_id=$1`, product))
	require.Contains(t, page("/procurement/grns/%d", first), "500</span> <span data-verbatim class=\"text-muted\">"+carton)
	require.Contains(t, page("/procurement/pos/%d", po), "12.000 <span data-verbatim>"+base)

	// Goods go back in cartons, twice, and what replaces them costs the same again.
	back := func(receipt int64, quantity, unit string) int64 {
		l := m.id(`SELECT id FROM grn_lines WHERE grn_id=$1`, receipt)
		code, text := c.tell(fmt.Sprintf("/procurement/grns/%d/return", receipt), url.Values{fmt.Sprintf("quantity_%d", l): {quantity}, fmt.Sprintf("unit_%d", l): {unit}, "reason": {"wet"}})
		require.Equal(t, http.StatusSeeOther, code, text)
		id := last("goods_return_grns")
		require.Contains(t, page("/procurement/returns/%d", id), quantity)
		c.tell(fmt.Sprintf("/procurement/returns/%d/confirm", id), nil)
		require.Equal(t, "CONFIRMED", m.text(`SELECT status::text FROM goods_return_grns WHERE id=$1`, id))
		return id
	}
	c.tell(fmt.Sprintf("%s/units/%d", where, unit), url.Values{"buys": {"1"}, "sells": {"1"}, "active": {"1"}})
	back(second, "50", carton)
	back(second, "400", "")
	require.Equal(t, "5000.00,3333.33", m.text(`SELECT STRING_AGG(value::text,',' ORDER BY id) FROM goods_return_grn_lines WHERE product_id=$1`, product), "the last part of a receipt that goes back has the rest of it")
	require.Equal(t, "91666.67", m.text(`SELECT (-SUM(l.debit-l.credit))::text FROM journal_lines l WHERE l.account_id=$1`, m.ledger["GRIR"]))
	fourth := receive("1000", "", "")
	require.Equal(t, "8333.33", m.text(`SELECT value::text FROM grn_lines WHERE grn_id=$1`, fourth))
	require.EqualValues(t, -100_000, m.balance(m.ledger["GRIR"]))

	// The bills: the first in cartons, the others in pieces, each its part of the order. The policy allows no difference.
	bill := func(receipt int64) int64 {
		invoice := m.draft("grn", receipt)
		if receipt == fourth {
			c.quiet()
			require.Contains(t, page("/finance/ap/matching/%d", invoice), base)
		}
		id := m.text(`SELECT id::text FROM ap_invoice_lines WHERE ap_invoice_id=$1`, invoice)
		in := url.Values{"document_number": {fmt.Sprintf("S%d%s", invoice, m.suffix)}, "due_date": {"2027-01-31"}, "line_id": {id}, "tax_pct:" + id: {"0"}}
		in.Set("quantity:"+id, m.text(`SELECT TRIM_SCALE(COALESCE(written_qty,quantity))::text FROM ap_invoice_lines WHERE id=$1`, id))
		in.Set("unit_price:"+id, m.text(`SELECT COALESCE(written_price,unit_price)::text FROM ap_invoice_lines WHERE id=$1`, id))
		_, text := c.tell(fmt.Sprintf("/finance/ap/matching/%d", invoice), in)
		require.Equal(t, "MATCHED", m.text(`SELECT status FROM ap_matching_runs WHERE ap_invoice_id=$1 ORDER BY id DESC LIMIT 1`, invoice), text)
		m.post(m.boss, invoice)
		require.Equal(t, "POSTED", m.text(`SELECT status FROM ap_invoices WHERE id=$1`, invoice))
		return invoice
	}
	paid := bill(first)
	bill(third3)
	bill(fourth)
	require.Equal(t, "500.0000 "+carton+" 100.0000 50000.00", m.text(`SELECT written_qty||' '||written_unit||' '||written_price||' '||subtotal::numeric(18,2) FROM ap_invoice_lines WHERE ap_invoice_id=$1`, paid))
	require.Equal(t, "100000.00", m.text(`SELECT SUM(total)::numeric(18,2)::text FROM ap_invoices WHERE po_id=$1`, po), "the bills come to the order")
	require.Zero(t, m.balance(m.ledger["GRIR"]))

	// Two cartons and a half go back after they were billed: the supplier owes their part.
	id := back(first, "2.5", carton)
	c.tell(fmt.Sprintf("/finance/ap/debit-notes/from-return/%d", id), url.Values{"reason": {"wet"}})
	require.Equal(t, "30.0000 2.5000 "+carton+" 100.0000 250.00", m.text(`SELECT quantity||' '||written_qty||' '||written_unit||' '||written_price||' '||subtotal::numeric(18,2) FROM ap_debit_note_lines WHERE product_id=$1`, product))
	require.Contains(t, page("/finance/ap/debit-notes/%d", last("ap_debit_notes")), carton)
}

// TestACartonArrivesByThePiece: each piece has its part of what the carton costs, never less than nothing, on receipts, on
// what goes back, and on bills, which can be in pieces and have VAT.
func TestACartonArrivesByThePiece(t *testing.T) { withUnits(t, aCartonArrivesByThePiece) }

func aCartonArrivesByThePiece(t *testing.T, profile string) {
	m := newMatchingSuiteFor(t, profile)
	c, product := m.clerk, m.product(m.company, "TEA")
	m.takesBack()
	label := m.text(`SELECT sku FROM products WHERE id=$1`, product)
	carton := m.further(c, product, "CTN", "12", "")
	vat := m.id(`INSERT INTO taxes(code,name,rate) VALUES($1,'PPN',11) RETURNING id`, "V"+m.suffix)
	order := func(price string) int64 {
		t.Helper()
		code, page := c.tell("/procurement/pos", url.Values{"product": {label}, "qty": {"1"}, "unit": {carton}, "price": {price}, "tax_id": {fmt.Sprint(vat)}, "supplier_id": {fmt.Sprint(m.supplier)}, "currency": {"IDR"}, "expected_warehouse_id": {fmt.Sprint(m.warehouse)}})
		require.Equal(t, http.StatusSeeOther, code, page)
		id := m.id(`SELECT MAX(id) FROM pos WHERE company_id=$1`, m.company)
		m.exec(`UPDATE pos SET status='APPROVED', approved_at=NOW() WHERE id=$1`, id)
		return id
	}
	receive := func(order int64, quantity, unit string) int64 {
		t.Helper()
		code, page := c.tell("/procurement/grns", url.Values{"po_id": {fmt.Sprint(order)}, "warehouse_id": {fmt.Sprint(m.warehouse)}, "received_at": {time.Now().Format(time.DateOnly)}, "product": {label}, "qty": {quantity}, "unit": {unit}, "unit_cost": {""}})
		require.Equal(t, http.StatusSeeOther, code, page)
		id := m.id(`SELECT MAX(id) FROM grns WHERE company_id=$1`, m.company)
		c.tell(fmt.Sprintf("/procurement/grns/%d/post", id), nil)
		require.Equal(t, "POSTED", m.text(`SELECT status FROM grns WHERE id=$1`, id))
		return id
	}

	// Half a cent a piece: all twelve arrive.
	cheap := order("0.06")
	for range 12 {
		receive(cheap, "1", "")
	}
	require.Equal(t, strings.Repeat("0.01,0.00,", 5)+"0.01,0.00", m.text(`SELECT STRING_AGG(l.value::text,',' ORDER BY l.id) FROM grn_lines l JOIN grns g ON g.id=l.grn_id WHERE g.po_id=$1`, cheap))

	// A carton at 0.18 goes back by the piece.
	receipt := receive(order("0.18"), "1", carton)
	from := m.id(`SELECT id FROM grn_lines WHERE grn_id=$1`, receipt)
	for range 12 {
		code, page := c.tell(fmt.Sprintf("/procurement/grns/%d/return", receipt), url.Values{fmt.Sprintf("quantity_%d", from): {"1"}, "reason": {"wet"}})
		require.Equal(t, http.StatusSeeOther, code, page)
		c.tell(fmt.Sprintf("/procurement/returns/%d/confirm", m.id(`SELECT MAX(id) FROM goods_return_grns WHERE company_id=$1`, m.company)), nil)
	}
	require.Equal(t, strings.Repeat("0.02,0.01,", 5)+"0.02,0.01", m.text(`SELECT STRING_AGG(l.value::text,',' ORDER BY l.id) FROM goods_return_grn_lines l JOIN goods_return_grns r ON r.id=l.goods_return_grn_id AND r.status='CONFIRMED' WHERE l.grn_line_id=$1`, from))

	// A carton at 100.00 with VAT is billed in pieces, by hand: 7, and then 5. The policy allows no difference.
	po := order("100")
	bill := func(quantity string) int64 {
		t.Helper()
		invoice := m.draft("grn", receive(po, quantity, ""))
		line := m.text(`SELECT id::text FROM ap_invoice_lines WHERE ap_invoice_id=$1`, invoice)
		_, page := c.tell(fmt.Sprintf("/finance/ap/matching/%d", invoice), url.Values{"document_number": {fmt.Sprintf("S%d%s", invoice, m.suffix)}, "due_date": {"2027-01-31"}, "line_id": {line}, "unit:" + line: {""}, "quantity:" + line: {quantity}, "unit_price:" + line: {"8.3333"}, "tax_pct:" + line: {"11"}})
		require.Equal(t, "MATCHED", m.text(`SELECT status FROM ap_matching_runs WHERE ap_invoice_id=$1 ORDER BY id DESC LIMIT 1`, invoice), page)
		m.post(m.boss, invoice)
		return invoice
	}
	first, second := bill("7"), bill("5")
	require.Equal(t, "POSTED 58.33 6.42 64.75,POSTED 41.67 4.58 46.25", m.text(`SELECT STRING_AGG(CONCAT_WS(' ',status,subtotal::numeric(18,2),tax_amount::numeric(18,2),total::numeric(18,2)),',' ORDER BY id) FROM ap_invoices WHERE id=ANY($1)`, []int64{first, second}))
	require.EqualValues(t, 11, m.balance(m.ledger["VATIN"]))
	require.Equal(t, "2", m.text(`SELECT COUNT(*)::text FROM ap_invoice_lines WHERE ap_invoice_id=ANY($1) AND written_unit_id IS NULL`, []int64{first, second}), "in pieces")

	// And in cartons where the order is in pieces.
	code, page := c.tell("/procurement/pos", url.Values{"product": {label}, "qty": {"24"}, "unit": {""}, "price": {"8.5"}, "tax_id": {fmt.Sprint(vat)}, "supplier_id": {fmt.Sprint(m.supplier)}, "currency": {"IDR"}, "expected_warehouse_id": {fmt.Sprint(m.warehouse)}})
	require.Equal(t, http.StatusSeeOther, code, page)
	po = m.id(`SELECT MAX(id) FROM pos WHERE company_id=$1`, m.company)
	m.exec(`UPDATE pos SET status='APPROVED', approved_at=NOW() WHERE id=$1`, po)
	invoice := m.draft("grn", receive(po, "24", ""))
	line := m.text(`SELECT id::text FROM ap_invoice_lines WHERE ap_invoice_id=$1`, invoice)
	c.tell(fmt.Sprintf("/finance/ap/matching/%d", invoice), url.Values{"document_number": {fmt.Sprintf("S%d%s", invoice, m.suffix)}, "due_date": {"2027-01-31"}, "line_id": {line}, "unit:" + line: {carton}, "quantity:" + line: {"2"}, "unit_price:" + line: {"102"}, "tax_pct:" + line: {"11"}})
	require.Equal(t, "MATCHED", m.text(`SELECT status FROM ap_matching_runs WHERE ap_invoice_id=$1 ORDER BY id DESC LIMIT 1`, invoice))
	require.Equal(t, "2.0000 "+carton+" 204.00 22.44 226.44", m.text(`SELECT CONCAT_WS(' ',l.written_qty,l.written_unit,i.subtotal::numeric(18,2),i.tax_amount::numeric(18,2),i.total::numeric(18,2)) FROM ap_invoices i JOIN ap_invoice_lines l ON l.ap_invoice_id=i.id WHERE i.id=$1`, invoice))
}

// TestAnotherPriceStaysOnItsBill: ten cartons at 100.00 arrive as 5, 3 and 2. The first bill has another price, within what
// the policy tolerates. The others are at the price of the order, and what goes back is credited as it was billed.
func TestAnotherPriceStaysOnItsBill(t *testing.T) { withUnits(t, anotherPriceStaysOnItsBill) }

func anotherPriceStaysOnItsBill(t *testing.T, profile string) {
	for charged, net := range map[string]string{"110": "550.00", "90": "450.00"} {
		t.Run(charged, func(t *testing.T) {
			m := newMatchingSuiteFor(t, profile)
			m.takesBack()
			m.policy("20", "")
			c, product := m.clerk, m.product(m.company, "TEA")
			label, carton := m.text(`SELECT sku FROM products WHERE id=$1`, product), m.further(c, product, "CTN", "12", "")
			line := url.Values{"product": {label}, "qty": {"10"}, "unit": {carton}, "price": {"100"}, "unit_cost": {""}, "supplier_id": {fmt.Sprint(m.supplier)}, "currency": {"IDR"},
				"warehouse_id": {fmt.Sprint(m.warehouse)}, "expected_warehouse_id": {fmt.Sprint(m.warehouse)}, "received_at": {time.Now().Format(time.DateOnly)}}
			code, page := c.tell("/procurement/pos", line)
			require.Equal(t, http.StatusSeeOther, code, page)
			po := m.id(`SELECT MAX(id) FROM pos WHERE company_id=$1`, m.company)
			m.exec(`UPDATE pos SET status='APPROVED', approved_at=NOW() WHERE id=$1`, po)
			line.Set("po_id", fmt.Sprint(po))
			var receipts []int64
			for _, quantity := range []string{"5", "3", "2"} {
				line.Set("qty", quantity)
				code, page = c.tell("/procurement/grns", line)
				require.Equal(t, http.StatusSeeOther, code, page)
				receipts = append(receipts, m.id(`SELECT MAX(id) FROM grns WHERE company_id=$1`, m.company))
				c.tell(fmt.Sprintf("/procurement/grns/%d/post", receipts[len(receipts)-1]), nil)
			}
			worth := func(invoice int64) string {
				return m.text(`SELECT CONCAT_WS(' ',i.status,l.written_qty,l.written_price,l.subtotal::numeric(18,2),(SELECT r.status FROM ap_matching_runs r WHERE r.ap_invoice_id=i.id ORDER BY r.id DESC LIMIT 1)) FROM ap_invoices i JOIN ap_invoice_lines l ON l.ap_invoice_id=i.id WHERE i.id=$1`, invoice)
			}

			first := m.draft("grn", receipts[0])
			id := m.text(`SELECT id::text FROM ap_invoice_lines WHERE ap_invoice_id=$1`, first)
			c.tell(fmt.Sprintf("/finance/ap/matching/%d", first), url.Values{"document_number": {"S" + m.suffix}, "due_date": {"2027-01-31"}, "line_id": {id}, "quantity:" + id: {"5"}, "unit_price:" + id: {charged}, "tax_pct:" + id: {"0"}})
			m.post(m.boss, first)
			require.Equal(t, fmt.Sprintf("POSTED 5.0000 %s.0000 %s WITHIN_TOLERANCE", charged, net), worth(first))

			// What goes back of a bill is credited at its price, and the next bill is about the order all the same.
			back := func(receipt int64) string {
				from := m.text(`SELECT id::text FROM grn_lines WHERE grn_id=$1`, receipt)
				c.tell(fmt.Sprintf("/procurement/grns/%d/return", receipt), url.Values{"quantity_" + from: {"1"}, "unit_" + from: {carton}, "reason": {"wet"}})
				id := m.id(`SELECT MAX(id) FROM goods_return_grns WHERE company_id=$1`, m.company)
				c.tell(fmt.Sprintf("/procurement/returns/%d/confirm", id), nil)
				_, page := c.tell(fmt.Sprintf("/finance/ap/debit-notes/from-return/%d", id), url.Values{"reason": {"wet"}})
				note := m.id(`SELECT COALESCE(MAX(id),0) FROM ap_debit_notes WHERE goods_return_grn_id=$1`, id)
				require.NotZero(t, note, page)
				m.postNote(note)
				return m.text(`SELECT status||' '||total::numeric(18,2) FROM ap_debit_notes WHERE id=$1`, note)
			}
			bill := func(receipt int64) string {
				invoice := m.draft("grn", receipt)
				id := m.text(`SELECT id::text FROM ap_invoice_lines WHERE ap_invoice_id=$1`, invoice)
				c.tell(fmt.Sprintf("/finance/ap/matching/%d", invoice), url.Values{"document_number": {fmt.Sprintf("S%d%s", invoice, m.suffix)}, "due_date": {"2027-01-31"}, "line_id": {id}, "quantity:" + id: {m.text(`SELECT TRIM_SCALE(written_qty)::text FROM ap_invoice_lines WHERE id=$1`, id)}, "unit_price:" + id: {"100"}, "tax_pct:" + id: {"0"}})
				m.post(m.boss, invoice)
				return worth(invoice)
			}
			require.Equal(t, "POSTED 3.0000 100.0000 300.00 MATCHED", bill(receipts[1]))
			require.Equal(t, "POSTED 100.00", back(receipts[1]))
			require.Equal(t, "POSTED "+charged+".00", back(receipts[0]))
			require.Equal(t, "POSTED 2.0000 100.0000 200.00 MATCHED", bill(receipts[2]))
		})
	}
}

// TestAskedForByTheCarton: suppliers answer with a price for a carton, the order has it, and the contract is about pieces. In
// a foreign currency each receipt has its part of the order at the rate of its day.
func TestAskedForByTheCarton(t *testing.T) { withUnits(t, askedForByTheCarton) }

func askedForByTheCarton(t *testing.T, profile string) {
	q := newQuotingFor(t, profile)
	ledger := q.controlAccounts()
	wire := q.id(`SELECT id FROM products WHERE sku=$1`, q.wire)
	box := q.further(q.buyer, wire, "BOX", "7", "")

	request, _ := q.sent(url.Values{"product": {q.wire}, "qty": {"9"}, "unit": {box}, "line_note": {""}, "pr_line_id": {""}, "supplier_id": {fmt.Sprint(q.near)}})
	require.Equal(t, "63.0000 9.0000", q.text(`SELECT quantity||' '||written_qty FROM rfq_lines WHERE rfq_id=$1`, request))
	q.asker.quiet()
	require.Contains(t, q.asker.do(http.MethodGet, fmt.Sprintf("/procurement/rfqs/%d/suppliers/%d", request, q.near), nil, nil).Body.String(), box)
	code, page := q.answer(q.asker, request, q.near, "USD", nil, "1.55")
	require.Equal(t, http.StatusSeeOther, code, page)
	require.Equal(t, "0.2214 2214.2857 1.5500", q.text(`SELECT l.unit_price::numeric(18,4)||' '||l.unit_price_base::numeric(18,4)||' '||l.written_price FROM rfq_bid_lines l JOIN rfq_bids b ON b.id=l.bid_id WHERE b.rfq_id=$1`, request))
	name, offer := q.offer(request, q.near, 0)
	code, page = q.award(q.chooser, request, url.Values{name: offer})
	require.Equal(t, http.StatusSeeOther, code, page)
	order := q.id(`SELECT MAX(id) FROM pos WHERE company_id=$1`, q.company)
	at := fmt.Sprintf("/procurement/pos/%d", order)
	require.Equal(t, "63.0000 0.2214 9.0000 "+box+" 1.5500", q.text(`SELECT qty||' '||price||' '||written_qty||' '||written_unit||' '||written_price FROM po_lines WHERE po_id=$1`, order))
	q.buyer.quiet()
	shown := q.shows(at)
	require.Contains(t, shown, "USD 13,95")
	require.NotContains(t, shown, "Changed since the award")
	require.Contains(t, q.shows(at+"/edit"), fmt.Sprintf("value=%q", box))

	q.buyer.tell(at+"/submit", nil)
	q.boss.tell(at+"/approve", nil)
	require.Equal(t, "APPROVED", q.text(`SELECT status FROM pos WHERE id=$1`, order))
	for _, quantity := range []string{"2", "3", "4"} {
		q.buyer.tell("/procurement/grns", url.Values{"po_id": {fmt.Sprint(order)}, "warehouse_id": {fmt.Sprint(q.warehouse)}, "received_at": {q.day(0)}, "product": {q.wire}, "qty": {quantity}, "unit": {box}, "unit_cost": {""}})
		_, page = q.buyer.tell(fmt.Sprintf("/procurement/grns/%d/post", q.id(`SELECT MAX(id) FROM grns WHERE company_id=$1`, q.company)), nil)
	}
	require.Equal(t, "3.10,4.65,6.20", q.text(`SELECT STRING_AGG(l.value::text,',' ORDER BY l.id) FROM grn_lines l JOIN grns g ON g.id=l.grn_id WHERE g.po_id=$1 AND g.status='POSTED'`, order), page)
	require.EqualValues(t, 139_500, q.balance(ledger["INVENTORY"]), "13.95 at 10,000")

	// The same request as a contract: 1.55 for a box is 0.2214 for a piece.
	second, _ := q.sent(url.Values{"product": {q.wire}, "qty": {"9"}, "unit": {box}, "line_note": {""}, "pr_line_id": {""}, "supplier_id": {fmt.Sprint(q.near)}})
	q.answer(q.asker, second, q.near, "USD", nil, "1.55")
	name, offer = q.offer(second, q.near, 0)
	code, page = q.award(q.chooser, second, url.Values{"kind": {"contracts"}, name: offer})
	require.Equal(t, http.StatusSeeOther, code, page)
	require.Equal(t, "0.2214 63.0000", q.text(`SELECT unit_price||' '||agreed_quantity FROM contract_price_lines WHERE product_id=$1`, wire))

	// A contract at 1000 a piece: a box without a price has seven times that, and a dearer one is noticed.
	q.active(url.Values{"agreed_quantity": {""}})
	_, path := q.order("2", "", url.Values{"unit": {box}})
	require.Contains(t, q.shows(path), "14.000,00")
	require.NotContains(t, q.shows(path), "Differs from a contract")
	_, path = q.order("2", "7700", url.Values{"unit": {box}})
	require.Contains(t, q.shows(path), "IDR 7700/"+box+" is 10% dearer than")
	require.Contains(t, q.shows(path), "(IDR 7000/"+box+")")
}

// TestWhoseUnits: units belong to the product and barcodes to the company. The certified release has neither, but keeps the
// base unit of a product that is in use, and says why.
func TestWhoseUnits(t *testing.T) {
	t.Run("full", func(t *testing.T) {
		f := newHTTPSuiteFor(t, "full")
		mine, _, _ := f.company("A")
		other, _, _ := f.company("B")
		_, c := f.everything("clerk", mine)
		_, stranger := f.everything("stranger", other)
		f.user("reader", mine, "master.view")
		reader := f.signIn("reader")
		product, shared := f.product(mine, "TEA"), f.product(mine, "SUGAR")
		f.exec(`UPDATE products SET company_id=NULL WHERE id=$1`, shared)
		barcode := "899" + f.suffix
		name := f.further(c, product, "CTN", "12", barcode)
		unit := f.id(`SELECT id FROM product_units WHERE product_id=$1`, product)
		where := fmt.Sprintf("/masterdata/products/%d", product)
		require.Contains(t, reader.do(http.MethodGet, where, nil, nil).Body.String(), name)
		require.NotContains(t, reader.do(http.MethodGet, where, nil, nil).Body.String(), where+"/units")
		require.Equal(t, http.StatusForbidden, reader.do(http.MethodPost, where+"/units", nil, nil).Code)
		for _, path := range []string{where + "/units", fmt.Sprintf("%s/units/%d", where, unit), fmt.Sprintf("%s/units/%d/remove", where, unit)} {
			require.Equal(t, http.StatusNotFound, stranger.do(http.MethodPost, path, url.Values{"factor": {"5"}, "unit_id": {"1"}}, nil).Code, path)
		}
		require.Equal(t, http.StatusNotFound, c.do(http.MethodPost, fmt.Sprintf("/masterdata/products/%d/units/%d", f.product(mine, "SALT"), unit), url.Values{"factor": {"5"}}, nil).Code, "of another product")
		require.Equal(t, "12", f.text(`SELECT num::text FROM product_units WHERE id=$1`, unit))
		_, page := c.tell(fmt.Sprintf("/masterdata/products/%d/units", shared), url.Values{"unit_id": {f.text(`SELECT unit_id::text FROM product_units WHERE id=$1`, unit)}, "factor": {"12"}})
		require.Contains(t, page, "Every company uses this record")
		// Each company has a barcode of its own for the carton of a product that all of them use, and changes nothing else.
		of := f.id(`INSERT INTO product_units(product_id,unit_id,num,created_by) SELECT $1,unit_id,12,created_by FROM product_units WHERE id=$2 RETURNING id`, shared, unit)
		at := fmt.Sprintf("/masterdata/products/%d", shared)
		for who, code := range map[*sweepClient]string{c: "1" + barcode, stranger: "2" + barcode} {
			form := who.do(http.MethodGet, at, nil, nil).Body.String()
			require.Contains(t, form, fmt.Sprintf("%s/units/%d/barcode", at, of))
			require.NotContains(t, form, `name="factor"`)
			_, page = who.tell(fmt.Sprintf("%s/units/%d/barcode", at, of), url.Values{"barcode": {code}, "factor": {"5"}, "active": {""}})
			require.Contains(t, page, "The barcode was saved")
			require.Contains(t, page, code)
			_, page = who.tell(fmt.Sprintf("%s/units/%d", at, of), url.Values{"barcode": {code}, "factor": {"5"}})
			require.Contains(t, page, "Every company uses this record")
		}
		require.Equal(t, "12 true 2", f.text(`SELECT num||' '||active||' '||(SELECT COUNT(DISTINCT company_id) FROM wms_barcode_aliases WHERE product_unit_id=x.id) FROM product_units x WHERE id=$1`, of))
		require.Equal(t, http.StatusNotFound, stranger.do(http.MethodPost, fmt.Sprintf("%s/units/%d/barcode", where, unit), url.Values{"barcode": {"x"}}, nil).Code)
		require.Equal(t, http.StatusNotFound, c.do(http.MethodPost, fmt.Sprintf("%s/units/%d/barcode", at, unit), url.Values{"barcode": {"x"}}, nil).Code, "of another product")
		require.Equal(t, http.StatusForbidden, reader.do(http.MethodPost, fmt.Sprintf("%s/units/%d/barcode", where, unit), nil, nil).Code)
		again := f.text(`SELECT unit_id::text FROM product_units WHERE id=$1`, unit)
		for factor, says := range map[string]string{"12": "The product has this unit already", "0": "a number or a fraction above zero", "1/0": "a number or a fraction above zero", "x": "a number or a fraction above zero", "1/x": "a number or a fraction above zero", "9999999999": "too large or too small"} {
			_, page = c.tell(where+"/units", url.Values{"unit_id": {again}, "factor": {factor}})
			require.Contains(t, page, says, factor)
		}
		_, page = c.tell(where+"/units", url.Values{"unit_id": {f.text(`SELECT unit_id::text FROM products WHERE id=$1`, product)}, "factor": {"2"}})
		require.Contains(t, page, "Choose a unit other than the base unit")
		_, page = c.tell(fmt.Sprintf("%s/units/%d", where, unit), url.Values{"factor": {"1/3"}, "buys": {"1"}, "active": {"1"}, "barcode": {barcode}})
		require.Contains(t, page, "1/3")
		require.Equal(t, "1/3 false "+barcode, f.text(`SELECT num||'/'||den||' '||sells||' '||(SELECT barcode FROM wms_barcode_aliases WHERE product_unit_id=x.id) FROM product_units x WHERE id=$1`, unit))
		c.tell(fmt.Sprintf("%s/units/%d/remove", where, unit), nil)
		require.Zero(t, f.id(`SELECT COUNT(*) FROM product_units WHERE product_id=$1`, product)+f.id(`SELECT COUNT(*) FROM wms_barcode_aliases WHERE barcode=$1`, barcode))
	})
	t.Run("core", func(t *testing.T) {
		f := newHTTPSuiteFor(t, "v0.10-core")
		company, _, _ := f.company("A")
		_, c := f.everything("clerk", company)
		product := f.product(company, "TEA")
		where := fmt.Sprintf("/masterdata/products/%d", product)
		require.NotContains(t, c.do(http.MethodGet, where, nil, nil).Body.String(), "Further units")
		require.Equal(t, http.StatusNotFound, c.do(http.MethodPost, where+"/units", url.Values{"unit_id": {"1"}, "factor": {"2"}}, nil).Code)
		code, page := c.tell("/procurement/prs", url.Values{"product": {f.text(`SELECT sku FROM products WHERE id=$1`, product)}, "qty": {"5"}, "unit": {"CTN"}})
		require.Equal(t, http.StatusBadRequest, code, "there are no other units")
		require.Contains(t, page, "is bought by")
		c.tell("/procurement/prs", url.Values{"product": {f.text(`SELECT sku FROM products WHERE id=$1`, product)}, "qty": {"5.00004"}})
		require.Equal(t, "5.0000", f.text(`SELECT qty::text FROM pr_lines WHERE product_id=$1`, product), "as it was released")
		other := f.id(`INSERT INTO units(code,name) VALUES($1,$1) RETURNING id`, "OTHER"+f.suffix)
		edit := url.Values{"code": {f.text(`SELECT sku FROM products WHERE id=$1`, product)}, "name": {"Tea"}, "unit_id": {fmt.Sprint(other)}, "category_id": {f.text(`SELECT category_id::text FROM products WHERE id=$1`, product)}, "price": {"1"}, "cost_method": {"AVG"}, "is_active": {"on"}}
		_, page = c.tell(where+"/edit", edit)
		require.Contains(t, page, "cannot be changed: it is on purchase documents")
	})
}

// TestACartonIsScanned: the barcode of a carton counts what is in it.
func TestACartonIsScanned(t *testing.T) { withUnits(t, aCartonIsScanned) }

func aCartonIsScanned(t *testing.T, profile string) {
	f := newStockSuiteFor(t, profile)
	f.user("wave", f.company, "wms.manage", "master.view", "master.edit")
	c := f.signIn("wave")
	f.stock(f.a, 100, 100)
	f.further(c, f.a, "CTN", "12", "8991")
	c.tell("/wms/waves", url.Values{"warehouse_id": {fmt.Sprint(f.warehouse)}})
	wave := f.id(`SELECT id FROM wms_pick_waves WHERE company_id=$1`, f.company)
	sku := f.text(`SELECT sku FROM products WHERE id=$1`, f.a)
	c.tell("/wms/pick-tasks", url.Values{"wave_id": {fmt.Sprint(wave)}, "sku": {sku}, "requested_qty": {"41"}})
	c.tell(fmt.Sprintf("/wms/waves/%d/release", wave), nil)
	task := f.id(`SELECT id FROM wms_pick_tasks WHERE wave_id=$1`, wave)
	n := 0
	scan := func(barcode, quantity, picked string) {
		t.Helper()
		n++
		_, page := c.tell(fmt.Sprintf("/wms/pick-tasks/%d/scan", task), url.Values{"barcode": {barcode}, "quantity": {quantity}, "idempotency_key": {fmt.Sprint(n)}})
		require.Equal(t, picked, f.text(`SELECT TRIM_SCALE(picked_qty)::text FROM wms_pick_tasks WHERE id=$1`, task), page)
	}
	scan("8991", "", "12")
	scan("8991", "2", "36")
	scan("8991", "", "36") // a fourth is more than is wanted
	scan("8991", "some", "36")
	scan(sku, "1", "37")
	scan(sku, "", "41")
}

// found adjusts the stock of a product.
func (f *salesSuite) found(product int64, quantity, cost string) {
	f.t.Helper()
	at := f.c.do(http.MethodPost, "/inventory/adjustments", url.Values{"warehouse_id": {fmt.Sprint(f.warehouse)}, "note": {"count"}}, nil).Header().Get("Location")
	require.Regexp(f.t, `/inventory/adjustments/\d+`, at)
	f.c.tell(at+"/lines", url.Values{"product_id": {fmt.Sprint(product)}, "qty": {quantity}, "unit_cost": {cost}})
	_, page := f.c.tell(at+"/post", nil)
	require.EqualValues(f.t, 1, f.id(`SELECT COUNT(*) FROM inventory_balances WHERE product_id=$1`, product), page)
}

// TestSoldByTheCarton: one product from the quotation to the credit note. Boxes are ordered, pieces leave, and the invoices
// come to what was ordered to the cent.
func TestSoldByTheCarton(t *testing.T) { withUnits(t, soldByTheCarton) }

func soldByTheCarton(t *testing.T, profile string) {
	f := newSalesSuite(t, profile)
	ledger := f.controlAccounts()
	cost := f.id(`INSERT INTO accounts(code,name,type) VALUES($1,'Suite','EXPENSE') RETURNING id`, "COST"+f.suffix[8:])
	for _, key := range []string{"INVENTORY inventory.adjustment.inventory", "INVENTORY inventory.adjustment.loss", "INVENTORY inventory.adjustment.gain", "AR ar.return.cogs"} {
		module, name, _ := strings.Cut(key, " ")
		f.exec(`INSERT INTO account_mappings(module,key,account_id,company_id) VALUES($1,$2,$3,$4)`, module, name, cost, f.company)
	}
	base := f.text(`SELECT u.code FROM units u JOIN products p ON p.unit_id=u.id WHERE p.id=$1`, f.bolt)
	carton := f.further(f.c, f.bolt, "CTN", "7", "")
	f.found(f.bolt, "1000", "100")
	last := func(table string) int64 {
		return f.id(`SELECT COALESCE(MAX(id),0) FROM `+table+` WHERE company_id=$1`, f.company)
	}

	// Ten cartons at the price of seven pieces each: 8,753.50. The box has no price of its own.
	form := f.quotation()
	for name, value := range map[string]string{"product": f.skuBolt, "quantity": "10", "unit": carton, "unit_price": "", "discount_percent": "", "tax_percent": "0", "line_note": "", "line_description": ""} {
		form[name] = []string{value}
	}
	wrong := url.Values{}
	for name, value := range form {
		wrong[name] = value
	}
	wrong["unit"] = []string{"BARREL"}
	f.refused("/sales/quotations", wrong, "this product is sold by "+base+", "+carton+", not BARREL")
	wrong["unit"], wrong["quantity"] = []string{carton}, []string{"0.00001"}
	f.refused("/sales/quotations", wrong, "the nearest is 0.0001 "+carton)
	page := f.press("/sales/quotations", form)
	require.Contains(t, page, "8.753,50")
	require.Contains(t, page, "87.535,00")
	require.Contains(t, page, carton)
	quotation := last("quotations")
	require.Equal(t, "70.0000 "+base+" 1250.50 10.0000 "+carton+" 8753.50 87535.00 87535.00", f.text(`SELECT l.quantity||' '||l.uom||' '||l.unit_price||' '||l.written_qty||' '||l.written_unit||' '||TRIM(TO_CHAR(l.written_price,'9999990.00'))||' '||q.subtotal||' '||q.total_amount FROM quotation_lines l JOIN quotations q ON q.id=l.quotation_id WHERE q.id=$1`, quotation))
	require.Contains(t, f.see(fmt.Sprintf("/sales/quotations/%d/edit", quotation)), fmt.Sprintf("value=%q", carton))

	// Ordered as it was quoted, and one more carton with a discount.
	at := fmt.Sprintf("/sales/quotations/%d", quotation)
	f.press(at+"/submit", nil)
	f.press(at+"/approve", nil)
	f.press(at+"/convert", url.Values{"fulfillment_warehouse_id": {fmt.Sprint(f.warehouse)}})
	order := last("sales_orders")
	at = fmt.Sprintf("/sales/orders/%d", order)
	require.Equal(t, "70.0000 10.0000 8753.5000", f.text(`SELECT quantity||' '||written_qty||' '||written_price FROM sales_order_lines WHERE sales_order_id=$1`, order))
	require.Contains(t, f.see(at), "87.535,00")
	f.press(at+"/confirm", nil)

	// 3 cartons leave, then 10 pieces, then the rest; the forms propose cartons while these come out.
	line := f.id(`SELECT id FROM sales_order_lines WHERE sales_order_id=$1`, order)
	new := fmt.Sprintf("/delivery/orders/new?sales_order_id=%d&warehouse_id=%d", order, f.warehouse)
	send := func(quantity, unit string) int64 {
		t.Helper()
		f.press("/delivery/orders", url.Values{"sales_order_id": {fmt.Sprint(order)}, "warehouse_id": {fmt.Sprint(f.warehouse)}, "delivery_date": {f.today}, "so_line_id[]": {fmt.Sprint(line)}, "product_id[]": {fmt.Sprint(f.bolt)}, "quantity[]": {quantity}, "unit[]": {unit}, "line_notes[]": {""}})
		id := last("delivery_orders")
		for _, step := range []string{"confirm", "ship", "complete"} {
			f.press(fmt.Sprintf("/delivery/orders/%d/%s", id, step), url.Values{"delivered_at": {f.today}})
		}
		require.Equal(t, "DELIVERED", f.text(`SELECT status::text FROM delivery_orders WHERE id=$1`, id))
		return id
	}
	require.Regexp(t, `value="10"[^>]*>(<select|\s)`, f.see(new))
	_, page = f.c.tell("/delivery/orders", url.Values{"sales_order_id": {fmt.Sprint(order)}, "warehouse_id": {fmt.Sprint(f.warehouse)}, "delivery_date": {f.today}, "so_line_id[]": {fmt.Sprint(line)}, "product_id[]": {fmt.Sprint(f.bolt)}, "quantity[]": {"1"}, "unit[]": {"BARREL"}, "line_notes[]": {""}})
	require.Contains(t, page, "Line 1: this product is not sold by BARREL")
	first := send("3", carton)
	require.Contains(t, f.see(fmt.Sprintf("/delivery/orders/%d", first)), carton)
	second := send("10", "")
	require.Regexp(t, `value="39"`, f.see(new), "39 pieces are no whole number of cartons")
	third := send("39", base)
	require.Equal(t, "930.0000", f.text(`SELECT qty::numeric(18,4)::text FROM inventory_balances WHERE product_id=$1`, f.bolt))
	require.Equal(t, "21.0000 3.0000 8753.5000", f.text(`SELECT quantity_delivered||' '||written_qty||' '||written_price FROM delivery_order_lines WHERE delivery_order_id=$1`, first))
	require.Equal(t, "COMPLETED", f.text(`SELECT status::text FROM sales_orders WHERE id=$1`, order))

	// The invoices are 26,260.50 for three cartons, 12,505.00 for ten pieces, and the rest. One that is voided makes room.
	bill := func(delivery int64) int64 {
		t.Helper()
		f.press(fmt.Sprintf("/finance/ar/invoices/from-delivery/%d", delivery), url.Values{"due_date": {f.later}})
		return f.id(`SELECT MAX(id) FROM ar_invoices WHERE delivery_order_id=$1`, delivery)
	}
	cartons := bill(first)
	pieces := bill(second)
	require.Equal(t, "3.0000 "+carton+" 8753.5000 26260.50", f.text(`SELECT written_qty||' '||written_unit||' '||written_price||' '||subtotal::numeric(18,2) FROM ar_invoice_lines WHERE ar_invoice_id=$1`, cartons))
	require.Contains(t, f.see(fmt.Sprintf("/finance/ar/invoices/%d", cartons)), carton)
	f.press(fmt.Sprintf("/finance/ar/invoices/%d/post", pieces), nil)
	f.press(fmt.Sprintf("/finance/ar/invoices/%d/void", pieces), url.Values{"reason": {"mistake"}})
	rest := bill(third)
	pieces = bill(second) // completes it now
	require.Equal(t, "87535.00", f.text(`SELECT SUM(total)::numeric(18,2)::text FROM ar_invoices WHERE id=ANY($1)`, []int64{cartons, rest, pieces}))
	for _, id := range []int64{cartons, rest, pieces} {
		f.press(fmt.Sprintf("/finance/ar/invoices/%d/post", id), nil)
	}
	require.EqualValues(t, 87535, f.balance(ledger["AR"]))

	// Half a carton comes back.
	from := f.id(`SELECT id FROM delivery_order_lines WHERE delivery_order_id=$1`, first)
	f.press(fmt.Sprintf("/delivery/orders/%d/returns", first), url.Values{"return_date": {f.today}, "reason": {"broken"}, "delivery_order_line_id[]": {fmt.Sprint(from)}, "product_id[]": {fmt.Sprint(f.bolt)}, "quantity[]": {"0.5"}, "unit[]": {carton}, "unit_price[]": {"1250.5"}, "restock_warehouse_id[]": {fmt.Sprint(f.warehouse)}})
	back := last("return_delivery_orders")
	require.Contains(t, f.see(fmt.Sprintf("/delivery/orders/returns/%d", back)), carton)
	f.press(fmt.Sprintf("/delivery/orders/returns/%d/confirm", back), nil)
	require.Equal(t, "933.5000", f.text(`SELECT qty::numeric(18,4)::text FROM inventory_balances WHERE product_id=$1`, f.bolt))
	f.press(fmt.Sprintf("/finance/ar/credit-notes/from-return/%d", back), url.Values{"reason": {"broken"}})
	require.Equal(t, "3.5000 0.5000 "+carton+" 8753.5000 4376.75", f.text(`SELECT quantity||' '||written_qty||' '||written_unit||' '||written_price||' '||subtotal::numeric(18,2) FROM ar_credit_note_lines WHERE product_id=$1`, f.bolt))
}

// TestPartsOfACartonComeToIt: a carton at 100.00 leaves by the piece. No piece costs a hidden fraction: each invoice has its
// part in cents, and makes up for the rounding of those before it.
func TestPartsOfACartonComeToIt(t *testing.T) { withUnits(t, partsOfACartonComeToIt) }

func partsOfACartonComeToIt(t *testing.T, profile string) {
	f := newSalesSuite(t, profile)
	f.controlAccounts()
	carton := f.further(f.c, f.bolt, "CTN", "3", "")
	f.found(f.bolt, "100", "1")
	form := f.order()
	for name, value := range map[string]string{"product": f.skuBolt, "fulfillment_warehouse_id": fmt.Sprint(f.warehouse), "quantity": "1", "unit": carton, "unit_price": "100", "price_reason": "x", "discount_percent": "", "tax_percent": "0", "line_note": "", "line_description": ""} {
		form[name] = []string{value}
	}
	f.press("/sales/orders", form)
	order := f.id(`SELECT MAX(id) FROM sales_orders WHERE company_id=$1`, f.company)
	sendAndBill := func(order, line int64) string {
		t.Helper()
		f.press("/delivery/orders", url.Values{"sales_order_id": {fmt.Sprint(order)}, "warehouse_id": {fmt.Sprint(f.warehouse)}, "delivery_date": {f.today}, "so_line_id[]": {fmt.Sprint(line)}, "product_id[]": {fmt.Sprint(f.bolt)}, "quantity[]": {"1"}, "unit[]": {""}, "line_notes[]": {""}})
		id := f.id(`SELECT MAX(id) FROM delivery_orders WHERE company_id=$1`, f.company)
		for _, step := range []string{"confirm", "ship", "complete"} {
			f.press(fmt.Sprintf("/delivery/orders/%d/%s", id, step), url.Values{"delivered_at": {f.today}})
		}
		f.c.quiet()
		_, page := f.c.tell(fmt.Sprintf("/finance/ar/invoices/from-delivery/%d", id), url.Values{"due_date": {f.later}})
		return page
	}
	billed := func(order int64) string {
		return f.text(`SELECT STRING_AGG(l.unit_price::numeric(18,4)||' '||l.subtotal::numeric(18,2),',' ORDER BY l.id) FROM ar_invoice_lines l JOIN ar_invoices i ON i.id=l.ar_invoice_id WHERE i.so_id=$1`, order)
	}
	require.Equal(t, "33.33 100.00", f.text(`SELECT l.unit_price||' '||o.total_amount FROM sales_order_lines l JOIN sales_orders o ON o.id=l.sales_order_id WHERE o.id=$1`, order))
	f.press(fmt.Sprintf("/sales/orders/%d/confirm", order), nil)
	line := f.id(`SELECT id FROM sales_order_lines WHERE sales_order_id=$1`, order)
	for range 3 {
		sendAndBill(order, line)
	}
	require.Equal(t, "33.3333 33.33,33.3333 33.34,33.3333 33.33", billed(order))

	// Neither does a dozen of cheap ones: a piece is 0.015, and none of them is billed below zero. The last costs what others do.
	dozen := f.further(f.c, f.bolt, "DOZ", "12", "")
	form["unit"], form["unit_price"] = []string{dozen}, []string{"0.18"}
	f.press("/sales/orders", form)
	order = f.id(`SELECT MAX(id) FROM sales_orders WHERE company_id=$1`, f.company)
	f.press(fmt.Sprintf("/sales/orders/%d/confirm", order), nil)
	line = f.id(`SELECT id FROM sales_order_lines WHERE sales_order_id=$1`, order)
	for range 12 {
		sendAndBill(order, line)
	}
	require.Equal(t, strings.Repeat("0.0150 0.02,0.0150 0.01,", 5)+"0.0150 0.02,0.0150 0.01", billed(order))

	// What is worth less than a cent has no invoice, and the page says why.
	form["unit_price"] = []string{"0.06"}
	f.press("/sales/orders", form)
	order = f.id(`SELECT MAX(id) FROM sales_orders WHERE company_id=$1`, f.company)
	f.press(fmt.Sprintf("/sales/orders/%d/confirm", order), nil)
	line = f.id(`SELECT id FROM sales_order_lines WHERE sales_order_id=$1`, order)
	sendAndBill(order, line)
	require.Contains(t, sendAndBill(order, line), "This invoice is worth nothing")
	require.Equal(t, "0.0050 0.01", billed(order))
}

// TestTheTillSellsCartons: at the price of the list for a carton, or of so many pieces; stock and reports have pieces, and
// a carton comes back whole.
func TestTheTillSellsCartons(t *testing.T) { withUnits(t, theTillSellsCartons) }

func theTillSellsCartons(t *testing.T, profile string) {
	f := newTillSuiteFor(t, profile)
	_, clerk := f.everything("clerk", f.company)
	p := newPricing(f.httpSuite, f.company)
	name, sku := f.further(clerk, f.a, "CTN", "3", "8993"), f.text(`SELECT sku FROM products WHERE id=$1`, f.a)
	six := f.further(clerk, f.a, "SIX", "6", "")
	third := f.further(clerk, f.b, "THIRD", "1/3", "")
	type unit struct {
		Name, Is, Barcode string
		PriceCents        int64 `json:"price_cents"`
		Prices            []struct {
			From, Cents int64
			List        string
		}
	}
	catalog := func(product int64) []unit {
		t.Helper()
		var out struct {
			Products []struct {
				ID    int64
				Units []unit
			}
		}
		require.NoError(t, json.Unmarshal(f.cashier.do(http.MethodGet, "/pos/catalog", nil, http.Header{"Accept": {"application/json"}}).Body.Bytes(), &out))
		for _, p := range out.Products {
			if p.ID == product {
				return p.Units
			}
		}
		return nil
	}
	have := catalog(f.a)
	require.Len(t, have, 2)
	require.Equal(t, name+" 8993 30000", fmt.Sprint(have[0].Name, " ", have[0].Barcode, " ", have[0].PriceCents), "three at 100.00")
	require.Empty(t, catalog(f.b), "a third is no quantity that can be sold")
	require.NotEmpty(t, third)

	// A thousandth of 4.00 is no cent: it is not sold, or five pieces would go with the ticket for nothing.
	f.exec(`UPDATE products SET price=4 WHERE id=$1`, f.b)
	tiny := f.further(clerk, f.b, "GRAIN", "1/1000", "")
	require.Empty(t, catalog(f.b))
	early := f.open(f.cashier, f.terminal, "100000")
	f.refused(f.cashier, http.StatusBadRequest, "Give the unit a price in a price list", "/tickets", fmt.Sprintf(`{"session_id":%d,"lines":[{"product_id":%d,"quantity":1},{"product_id":%d,"unit":%q,"quantity":5000}]}`, early, f.a, f.b, tiny))
	require.Zero(t, f.id(`SELECT COUNT(*) FROM pos_tickets WHERE company_id=$1`, f.company))

	// A list with 90.00 for a piece, 85.00 from six on, and for a carton 240.00, or 230.00 from two on out of a file.
	p.tell("/sales/price-lists", url.Values{"name": {"Umum"}, "currency": {"IDR"}, "valid_from": {f.text(`SELECT CURRENT_DATE::text`)}}, "The list was made")
	list := fmt.Sprintf("/sales/price-lists/%d", f.id(`SELECT MAX(id) FROM price_lists WHERE company_id=$1`, f.company))
	draft := p.newest(list)
	for _, price := range [][3]string{{"", "0", "90"}, {"", "6", "85"}, {name, "0", "240"}} {
		p.tell(draft+"/prices", url.Values{"product": {sku}, "unit": {price[0]}, "min_quantity": {price[1]}, "price": {price[2]}}, "The price was saved")
	}
	p.tell(draft+"/prices", url.Values{"product": {f.text(`SELECT sku FROM products WHERE id=$1`, f.b)}, "min_quantity": {"0"}, "price": {"4"}}, "The price was saved")
	p.tell(draft+"/prices", url.Values{"product": {sku}, "unit": {"BARREL"}, "min_quantity": {"0"}, "price": {"1"}}, "not BARREL")
	require.Contains(t, p.manager.send(t, draft+"/file", "p.csv", "SKU,Unit,From quantity,Price\n"+sku+",BARREL,0,1\n", nil).Body.String(), "is not sold by BARREL")
	p.manager.send(t, draft+"/file", "p.csv", "SKU,Unit,From quantity,Price\n"+sku+","+strings.ToLower(name)+",2,230\n", nil)
	require.Contains(t, p.manager.do(http.MethodGet, draft, nil, nil).Body.String(), name)
	p.tell(draft+"/release", nil, "The prices are released")
	p.tell(list+"/edit", url.Values{"name": {"Umum"}, "is_default": {"1"}}, "was saved")
	// The list has 4.00, of which a thousandth is no cent. The product is dearer, but that is not what the list says.
	f.exec(`UPDATE products SET price=400 WHERE id=$1`, f.b)
	require.Empty(t, catalog(f.b))
	f.refused(f.cashier, http.StatusBadRequest, "Give the unit a price in a price list", "/tickets", fmt.Sprintf(`{"session_id":%d,"lines":[{"product_id":%d,"quantity":1},{"product_id":%d,"unit":%q,"quantity":5000}]}`, early, f.a, f.b, tiny))

	// The price is for a carton of three, so the carton stays one of three.
	unitAt := fmt.Sprintf("/masterdata/products/%d/units/%d", f.a, f.id(`SELECT x.id FROM product_units x JOIN units u ON u.id=x.unit_id WHERE x.product_id=$1 AND u.code=$2`, f.a, name))
	_, page := clerk.tell(unitAt, url.Values{"factor": {"30"}, "buys": {"1"}, "sells": {"1"}, "active": {"1"}, "barcode": {"8993"}})
	require.Contains(t, page, "This unit was used and stays as it is; switch it off and add another unit")
	_, page = clerk.tell(unitAt+"/remove", nil)
	require.Contains(t, page, "Documents or price lists have used this unit; switch it off instead")
	have = catalog(f.a)
	require.Equal(t, "[{1 24000 Umum} {2 23000 Umum}] [{1 51000 Umum}]", fmt.Sprint(have[0].Prices, " ", have[1].Prices), "six pieces at 85.00")
	require.Equal(t, six+" 6 "+f.text(`SELECT u.name FROM units u JOIN products p ON p.unit_id=u.id WHERE p.id=$1`, f.a), have[1].Name+" "+have[1].Is)

	session := early
	line := func(unit string, quantity, cents int) string {
		return fmt.Sprintf(`{"product_id":%d,"unit":%q,"quantity":%d,"unit_price_cents":%d}`, f.a, unit, quantity, cents)
	}
	f.refused(f.cashier, http.StatusConflict, "has changed", "/tickets", fmt.Sprintf(`{"session_id":%d,"lines":[%s]}`, session, line(name, 2, 24000)))
	f.refused(f.cashier, http.StatusConflict, "not sold in this unit", "/tickets", fmt.Sprintf(`{"session_id":%d,"lines":[%s]}`, session, line("BARREL", 2, 0)))
	ticket := f.sell(f.cashier, session, line(name, 2, 23000)+","+line("", 1, 9000))
	require.Equal(t, "6.0000 76.67 2.0000 230.0000,1.0000 90.00", f.text(`SELECT STRING_AGG(CONCAT_WS(' ',quantity,unit_price,written_qty,written_price),',' ORDER BY id) FROM pos_ticket_lines WHERE ticket_id=$1`, ticket))
	require.Equal(t, "550.00 63.25 613.25", f.text(`SELECT subtotal::numeric(18,2)||' '||tax_amount::numeric(18,2)||' '||total::numeric(18,2) FROM pos_tickets WHERE id=$1`, ticket))
	f.did(f.cashier, fmt.Sprintf("/tickets/%d/payments", ticket), `{"method":"CASH","amount_cents":61325,"idempotency_key":"a"}`)
	left := func() string {
		return f.text(`SELECT TRIM_SCALE(qty)::text FROM inventory_balances WHERE product_id=$1`, f.a)
	}
	require.Equal(t, "3", left())

	// The report has pieces, and the money of the ticket.
	f.user("reader", f.company, "report.run", "finance.ar.view", "pos.view")
	rows, err := csv.NewReader(strings.NewReader(f.signIn("reader").do(http.MethodGet, "/reports/export.csv?"+url.Values{"dataset": {"sales"}, "c": {"quantity", "unit", "net"}, "period": {"this-month"}, "sort": {"net"}}.Encode(), nil, nil).Body.String())).ReadAll()
	require.NoError(t, err)
	require.Contains(t, fmt.Sprint(rows), "Satuan dasar / Base unit")
	require.Regexp(t, `7 \S+ 550\.00`, fmt.Sprint(rows), "six pieces and one, for 460.00 and 90.00")

	// A quarter of a carton is not taken back, and the page says what to do; one carton is, at its part of the price.
	at := fmt.Sprintf("/pos/history/tickets/%d", ticket)
	shown := f.manager.do(http.MethodGet, at, nil, nil).Body.String()
	require.Contains(t, shown, name)
	require.Contains(t, shown, "Sell what the customer keeps as a new sale")
	carton := f.text(`SELECT MIN(id)::text FROM pos_ticket_lines WHERE ticket_id=$1`, ticket)
	back := func(quantity string) string {
		_, page := f.manager.tell(at+"/return", url.Values{"ticket_line_id": {carton}, "quantity": {quantity}, "reason": {"broken"}, "request": {quantity}})
		return page
	}
	require.Contains(t, back("0.25"), "take the whole carton back, and sell what is kept as a new sale")
	require.Contains(t, back("3"), "More than what is left of the ticket")
	require.Contains(t, back("1"), "1 "+name)
	require.Equal(t, "3.0000 230.00 26.45", f.text(`SELECT quantity||' '||amount||' '||tax_amount FROM pos_refund_lines WHERE ticket_line_id=$1::text::bigint`, carton))
	require.Equal(t, "6", left())
	f.manager.tell(at+"/return", url.Values{"all": {"1"}, "reason": {"broken"}, "request": {"all"}})
	require.Equal(t, "REFUNDED 613.25", f.text(`SELECT t.status||' '||(SELECT SUM(b.amount+b.tax_amount) FROM pos_refund_lines b JOIN pos_ticket_lines l ON l.id=b.ticket_line_id WHERE l.ticket_id=t.id) FROM pos_tickets t WHERE t.id=$1`, ticket))
	require.Equal(t, "10", left())
}
