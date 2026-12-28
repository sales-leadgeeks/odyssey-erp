//go:build integration

package main

import (
	"fmt"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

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

// TestBoughtByTheCarton: one product from the request to the debit note, in cartons and in pieces. What was written is what
// people read and pay; stock has pieces, and the ledger every cent.
func TestBoughtByTheCarton(t *testing.T) {
	m := newMatchingSuite(t)
	c := m.clerk
	gain := m.id(`INSERT INTO accounts(code,name,type) VALUES($1,'Suite','EXPENSE') RETURNING id`, "GAIN"+m.suffix[8:])
	for key, account := range map[string]int64{"loss": gain, "gain": gain, "inventory": m.ledger["INVENTORY"]} {
		m.exec(`INSERT INTO account_mappings(module,key,account_id) VALUES('INVENTORY',$1,$2) ON CONFLICT (module, key, company_id) DO UPDATE SET account_id=$2`, "inventory.adjustment."+key, account)
	}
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
	require.Contains(t, text, "Documents have used this unit; switch it off instead")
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

// TestAskedForByTheCarton: suppliers answer with a price for a carton, the order has it, and the contract is about pieces. In
// a foreign currency each receipt has its part of the order at the rate of its day.
func TestAskedForByTheCarton(t *testing.T) {
	q := newQuoting(t)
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
func TestACartonIsScanned(t *testing.T) {
	f := newStockSuite(t)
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
