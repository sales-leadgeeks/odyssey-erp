//go:build integration

package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// stockSuite is a company with a warehouse, two products and somebody who may
// do everything with stock and purchasing.
type stockSuite struct {
	*httpSuite
	company, supplier, warehouse int64
	a, b                         int64
	c                            *sweepClient
}

func newStockSuite(t *testing.T) *stockSuite { return newStockSuiteFor(t, "full") }

func newStockSuiteFor(t *testing.T, profile string) *stockSuite {
	f := &stockSuite{httpSuite: newHTTPSuiteFor(t, profile)}
	f.company, _, f.supplier = f.httpSuite.company("A")
	f.user("keeper", f.company, "inventory.view", "inventory.edit", "procurement.view", "procurement.edit", "procurement.receive")
	f.warehouse = f.httpSuite.warehouse(f.company, "W")
	category := f.id(`INSERT INTO categories(code,name) VALUES($1,'x') RETURNING id`, "C"+f.suffix)
	unit := f.id(`INSERT INTO units(code,name) VALUES($1,'Unit') RETURNING id`, "U"+f.suffix)
	product := func(name string) int64 {
		return f.id(`INSERT INTO products(sku,name,category_id,unit_id,price,company_id) VALUES($1,$1,$2,$3,1,$4) RETURNING id`, name+f.suffix, category, unit, f.company)
	}
	f.a, f.b = product("A"), product("B")
	f.c = f.signIn("keeper")
	return f
}

func (f *stockSuite) stock(product int64, qty, cost float64) {
	f.exec(`INSERT INTO inventory_balances(warehouse_id,product_id,qty,avg_cost) VALUES($1,$2,$3,$4) ON CONFLICT (warehouse_id,product_id) DO UPDATE SET qty=$3, avg_cost=$4`, f.warehouse, product, qty, cost)
}

// have is "quantity@average cost" of a product.
func (f *stockSuite) have(product int64) string {
	return f.text(`SELECT COALESCE((SELECT qty::float8||'@'||avg_cost::float8 FROM inventory_balances WHERE warehouse_id=$1 AND product_id=$2),'none')`, f.warehouse, product)
}

func (f *stockSuite) journals(memo string) string {
	return f.text(`SELECT COUNT(DISTINCT e.id)||':'||COALESCE(SUM(l.debit),0)::float8 FROM journal_entries e JOIN journal_lines l ON l.je_id=e.id WHERE e.memo LIKE $1`, memo)
}

var createdDocument = regexp.MustCompile(`/(\d+)$`)

func (f *stockSuite) create(path string, form url.Values) string {
	f.t.Helper()
	w := f.c.do(http.MethodPost, path, form, nil)
	require.Equal(f.t, http.StatusSeeOther, w.Code, w.Body.String())
	require.Regexp(f.t, createdDocument, w.Header().Get("Location"))
	return w.Header().Get("Location")
}

// press submits a form of a page and returns the page the browser then loads,
// with the message it shows.
func (f *stockSuite) press(page, action string, form url.Values) string {
	f.t.Helper()
	require.Equal(f.t, http.StatusSeeOther, f.c.do(http.MethodPost, page+action, form, nil).Code)
	return f.c.do(http.MethodGet, page, nil, nil).Body.String()
}

func TestAnAdjustmentPostsAllItsLines(t *testing.T) {
	f := newStockSuite(t)
	f.stock(f.a, 10, 100)
	page := f.create("/inventory/adjustments", url.Values{"warehouse_id": {fmt.Sprint(f.warehouse)}, "note": {"count"}, "adjustment_at": {time.Now().Format("2006-01-02")}})
	id := createdDocument.FindStringSubmatch(page)[1]
	number := f.text(`SELECT number FROM inventory_adjustments WHERE id=$1::bigint`, id)
	require.Regexp(t, `^ADJ-\d{4}-\d{5}$`, number)
	f.c.do(http.MethodGet, page, nil, nil)
	line := func(product int64, qty string) string {
		return f.press(page, "/lines", url.Values{"product_id": {fmt.Sprint(product)}, "qty": {qty}, "unit_cost": {""}, "note": {"n"}})
	}
	require.Contains(t, line(f.a, "0"), "quantity cannot be zero")
	require.Contains(t, line(f.a, "2"), "Rata-rata")
	require.Contains(t, f.press(page, "/lines", url.Values{"product_id": {fmt.Sprint(f.b)}, "qty": {"4"}, "unit_cost": {"abc"}}), "must be a number")

	// B has no stock to take a cost from. A line written by an earlier release
	// may lack one, and then nothing at all is posted.
	require.Contains(t, line(f.b, "4"), "cost of this product is not known")
	f.exec(`INSERT INTO inventory_adjustment_lines(adjustment_id,product_id,qty) VALUES($1::bigint,$2,4)`, id, f.b)
	require.Contains(t, f.press(page, "/post", nil), "Make a new adjustment")
	require.Equal(t, "DRAFT", f.text(`SELECT status FROM inventory_adjustments WHERE id=$1::bigint`, id))
	require.Equal(t, "10@100", f.have(f.a))
	require.Equal(t, "none", f.have(f.b))
	require.Equal(t, "0:0", f.journals("%"+number+"%"))

	f.exec(`UPDATE inventory_adjustment_lines SET unit_cost=25 WHERE adjustment_id=$1::bigint AND product_id=$2`, id, f.b)
	line(f.a, "-1")
	require.Contains(t, f.press(page, "/post", nil), "berhasil diposting")
	require.Equal(t, "11@100", f.have(f.a))
	require.Equal(t, "4@25", f.have(f.b))
	require.Equal(t, "3:400", f.journals("%"+number+"%"), "200 and 100 gained, 100 lost")
	require.EqualValues(t, 3, f.id(`SELECT COUNT(*) FROM inventory_tx WHERE code LIKE $1 AND company_id=$2`, number+"-%", f.company))

	// Neither a second posting nor a late line changes anything.
	require.Contains(t, f.press(page, "/post", nil), "posted or cancelled already")
	require.Contains(t, line(f.a, "5"), "posted or cancelled already")
	require.Equal(t, "11@100", f.have(f.a))
	require.EqualValues(t, 3, f.id(`SELECT COUNT(*) FROM inventory_adjustment_lines WHERE adjustment_id=$1::bigint`, id))
}

func TestAStockTakePostsTheLastCountOfEachProduct(t *testing.T) {
	f := newStockSuite(t)
	f.stock(f.a, 10, 100)
	f.stock(f.b, 5, 20)
	page := f.create("/inventory/stock-takes", url.Values{"warehouse_id": {fmt.Sprint(f.warehouse)}, "taken_at": {time.Now().Format("2006-01-02")}})
	count := func(product int64, qty string) {
		require.Equal(t, http.StatusSeeOther, f.c.do(http.MethodPost, page+"/lines", url.Values{"product_id": {fmt.Sprint(product)}, "physical_qty": {qty}}, nil).Code)
	}
	count(f.a, "8")
	count(f.b, "6")
	count(f.a, "9")
	require.Equal(t, http.StatusSeeOther, f.c.do(http.MethodPost, page+"/post", nil, nil).Code)
	require.Equal(t, "9@100", f.have(f.a))
	require.Equal(t, "6@20", f.have(f.b))
	number := f.text(`SELECT number FROM inventory_stock_takes WHERE id=$1::bigint`, createdDocument.FindStringSubmatch(page)[1])
	require.Equal(t, "2:120", f.journals("%"+number+"%"))
}

// TestFoundGoodsTakeTheCostThatIsStated: a product that the books do not know
// is counted with its cost, and one whose average is zero has no cost either.
func TestFoundGoodsTakeTheCostThatIsStated(t *testing.T) {
	f := newStockSuite(t)
	f.stock(f.b, 5, 0)
	page := f.create("/inventory/stock-takes", url.Values{"warehouse_id": {fmt.Sprint(f.warehouse)}, "taken_at": {time.Now().Format("2006-01-02")}})
	f.c.do(http.MethodGet, page, nil, nil)
	count := func(product int64, qty, cost string) string {
		return f.press(page, "/lines", url.Values{"product_id": {fmt.Sprint(product)}, "physical_qty": {qty}, "unit_cost": {cost}})
	}
	for _, product := range []int64{f.a, f.b} {
		require.Contains(t, count(product, "7", ""), "cost of this product is not known")
		require.Contains(t, count(product, "7", "-1"), "must be a number")
	}
	count(f.a, "5", "20")
	count(f.b, "7", "0")
	f.press(page, "/post", nil)
	require.Equal(t, "5@20", f.have(f.a))
	require.Equal(t, "7@0", f.have(f.b))
}

// TestOneDocumentMayAddAndRemoveAProduct: what it adds takes the cost from
// before it removes the rest.
func TestOneDocumentMayAddAndRemoveAProduct(t *testing.T) {
	f := newStockSuite(t)
	f.stock(f.a, 10, 100)
	page := f.create("/inventory/adjustments", url.Values{"warehouse_id": {fmt.Sprint(f.warehouse)}, "note": {"x"}, "adjustment_at": {time.Now().Format("2006-01-02")}})
	f.c.do(http.MethodGet, page, nil, nil)
	for _, qty := range []string{"-10", "8"} {
		f.press(page, "/lines", url.Values{"product_id": {fmt.Sprint(f.a)}, "qty": {qty}, "unit_cost": {""}})
	}
	require.Contains(t, f.press(page, "/post", nil), "berhasil diposting")
	require.Equal(t, "8@100", f.have(f.a))
}

// TestAnEarlierReleasesHalfPostingIsFinishedNotRepeated: before 000161 a
// receipt committed each line and a document its journal, although the posting
// then failed on the next line.
func TestAnEarlierReleasesHalfPostingIsFinishedNotRepeated(t *testing.T) {
	f := newStockSuite(t)
	f.ledgerForReceipts()
	receipt := f.receipt(f.a, 10, 5, time.Now())
	f.exec(`INSERT INTO grn_lines(grn_id,product_id,qty,unit_cost) VALUES($1,$2,10,5),($1,$3,4,5)`, receipt, f.a, f.b)
	number := f.text(`SELECT number FROM grns WHERE id=$1`, receipt)
	ref := func(receipt int64) uuid.UUID {
		return uuid.NewSHA1(uuid.Nil, fmt.Appendf(nil, "GRN:%d:%d", receipt, f.a))
	}
	booked := f.id(`INSERT INTO inventory_tx(code,tx_type,warehouse_id,ref_id) VALUES($1,'IN',$2,$3) RETURNING id`, fmt.Sprintf("GRN-%s-%d", number, f.a), f.warehouse, ref(receipt))
	f.exec(`INSERT INTO inventory_tx_lines(tx_id,product_id,qty,unit_cost,dst_warehouse_id) VALUES($1,$2,10,5,$3)`, booked, f.a, f.warehouse)
	f.stock(f.a, 10, 5)
	require.Equal(t, http.StatusSeeOther, f.c.do(http.MethodPost, fmt.Sprintf("/procurement/grns/%d/post", receipt), nil, nil).Code)
	require.Equal(t, "20@5", f.have(f.a))
	require.Equal(t, "4@5", f.have(f.b))
	require.Equal(t, "1:120", f.journals("GRN "+number), "the journal is for the whole receipt")

	// In another currency it is finished unconverted, as it was begun: stock and
	// ledger agree, and the check of 000163 finds it.
	f.exec(`DELETE FROM fx_daily_rates`)
	dollars := f.receipt(f.b, 6, 5, time.Now())
	f.exec(`UPDATE grns SET po_id=(SELECT id FROM pos WHERE number=$2) WHERE id=$1`, dollars, f.foreignOrder())
	f.exec(`INSERT INTO inventory_tx_lines(tx_id,product_id,qty,unit_cost,dst_warehouse_id) SELECT id,$1,6,5,$2 FROM inventory_tx WHERE id=$3`, f.b, f.warehouse, f.id(`INSERT INTO inventory_tx(code,tx_type,warehouse_id,ref_id) SELECT 'GRN-'||number||'-'||$2::bigint,'IN',$3,$4 FROM grns WHERE id=$1 RETURNING id`, dollars, f.b, f.warehouse, uuid.NewSHA1(uuid.Nil, fmt.Appendf(nil, "GRN:%d:%d", dollars, f.b))))
	f.exec(`INSERT INTO grn_lines(grn_id,product_id,qty,unit_cost) VALUES($1,$2,10,5)`, dollars, f.b)
	f.stock(f.b, 10, 5)
	require.Equal(t, http.StatusSeeOther, f.c.do(http.MethodPost, fmt.Sprintf("/procurement/grns/%d/post", dollars), nil, nil).Code)
	require.Equal(t, "20@5", f.have(f.b))
	require.Equal(t, "1:80 true", f.text(`SELECT $2||' '||(fx_rate IS NULL) FROM grns WHERE id=$1`, dollars, f.journals("GRN "+f.text(`SELECT number FROM grns WHERE id=$1`, dollars))))

	// The movement of another receipt that had the same number is not this one's.
	namesake := f.receipt(f.a, 3, 5, time.Now())
	f.exec(`UPDATE inventory_tx SET code='GRN-'||(SELECT number FROM grns WHERE id=$1)||'-'||$2::bigint WHERE id=$3`, namesake, f.a, booked)
	require.Equal(t, http.StatusSeeOther, f.c.do(http.MethodPost, fmt.Sprintf("/procurement/grns/%d/post", namesake), nil, nil).Code)
	require.Equal(t, "23@5", f.have(f.a))
	f.stock(f.a, 20, 5)

	page := f.create("/inventory/adjustments", url.Values{"warehouse_id": {fmt.Sprint(f.warehouse)}, "note": {"x"}, "adjustment_at": {time.Now().Format("2006-01-02")}})
	f.c.do(http.MethodGet, page, nil, nil)
	f.press(page, "/lines", url.Values{"product_id": {fmt.Sprint(f.a)}, "qty": {"1"}, "unit_cost": {""}})
	document := f.text(`SELECT number FROM inventory_adjustments WHERE id=$1::bigint`, createdDocument.FindStringSubmatch(page)[1])
	account := f.id(`SELECT account_id FROM account_mappings WHERE key='inventory.adjustment.inventory'`)
	gain := f.id(`SELECT account_id FROM account_mappings WHERE key='inventory.adjustment.gain'`)
	leftover := func(document string) int64 {
		left := f.id(`INSERT INTO journal_entries(number,period_id,date,source_module,memo,status) SELECT nextval('journal_entries_number_seq'),p.id,CURRENT_DATE,'INVENTORY.ADJUSTMENT',$1,'POSTED' FROM periods p WHERE CURRENT_DATE BETWEEN p.start_date AND p.end_date ORDER BY p.id LIMIT 1 RETURNING id`, "Inventory Adjustment "+document)
		f.exec(`INSERT INTO journal_lines(je_id,account_id,debit,credit) VALUES($1,$2,5,0),($1,$3,0,5)`, left, account, gain)
		f.exec(`INSERT INTO source_links(module,ref_id,je_id) VALUES('INVENTORY.ADJUSTMENT',$1,$2)`, uuid.NewSHA1(uuid.Nil, fmt.Appendf(nil, "ADJ:%s:%d", document, f.a)), left)
		return f.id(`SELECT number FROM journal_entries WHERE id=$1`, left)
	}
	left := leftover(document)
	f.press(page, "/post", nil)
	require.Equal(t, "21@5", f.have(f.a))
	require.Equal(t, "2:10", f.journals("Inventory Adjustment "+document+"%"))
	require.Equal(t, "1:5", f.journals(fmt.Sprintf("Reversal%% %d", left)), "the one that was left is taken back")

	// Also when the product was counted again and has nothing left to adjust.
	page = f.create("/inventory/stock-takes", url.Values{"warehouse_id": {fmt.Sprint(f.warehouse)}, "taken_at": {time.Now().Format("2006-01-02")}})
	left = leftover(f.text(`SELECT number FROM inventory_stock_takes WHERE id=$1::bigint`, createdDocument.FindStringSubmatch(page)[1]))
	f.press(page, "/lines", url.Values{"product_id": {fmt.Sprint(f.a)}, "physical_qty": {"21"}})
	f.press(page, "/post", nil)
	require.Equal(t, "21@5", f.have(f.a))
	require.Equal(t, "1:5", f.journals(fmt.Sprintf("Reversal%% %d", left)))
}

// TestGoodsComeBackAtTheCostAtWhichTheyLeft: a delivery line and a till only
// know the price.
func TestGoodsComeBackAtTheCostAtWhichTheyLeft(t *testing.T) {
	f := newStockSuite(t)
	user, c := f.everything("seller", f.company)
	f.stock(f.a, 10, 100)
	customer := f.id(`SELECT MIN(id) FROM customers WHERE company_id=$1`, f.company)
	order := f.id(`INSERT INTO sales_orders(doc_number,company_id,customer_id,order_date,currency,status,created_by) VALUES($1,$2,$3,CURRENT_DATE,'IDR','CONFIRMED',$4) RETURNING id`, "SO"+f.suffix, f.company, customer, user)
	line := f.id(`INSERT INTO sales_order_lines(sales_order_id,product_id,quantity,uom,unit_price,line_total) VALUES($1,$2,8,'pcs',500,4000) RETURNING id`, order, f.a)
	deliver := func(number string, qty int) (id, lineID int64) {
		id = f.id(`INSERT INTO delivery_orders(doc_number,company_id,sales_order_id,warehouse_id,customer_id,delivery_date,created_by) VALUES($1,$2,$3,$4,$5,CURRENT_DATE,$6) RETURNING id`, number+f.suffix, f.company, order, f.warehouse, customer, user)
		lineID = f.id(`INSERT INTO delivery_order_lines(delivery_order_id,sales_order_line_id,product_id,quantity_to_deliver,uom,unit_price) VALUES($1,$2,$3,$4,'pcs',500) RETURNING id`, id, line, f.a, qty)
		require.Equal(t, http.StatusSeeOther, c.do(http.MethodPost, fmt.Sprintf("/delivery/orders/%d/confirm", id), nil, nil).Code)
		return id, lineID
	}
	cancelled, _ := deliver("DC", 4)
	require.Equal(t, "6@100", f.have(f.a))
	// Something dearer arrives before the goods come back.
	f.stock(f.a, 6, 200)
	c.do(http.MethodPost, fmt.Sprintf("/delivery/orders/%d/cancel", cancelled), url.Values{"cancellation_reason": {"changed mind"}}, nil)
	require.Equal(t, "10@160", f.have(f.a), "6 at 200 and 4 at 100")

	f.stock(f.a, 10, 100)
	delivered, deliveredLine := deliver("DR", 4)
	f.exec(`UPDATE delivery_orders SET status='DELIVERED', delivered_at=NOW() WHERE id=$1`, delivered)
	f.exec(`UPDATE delivery_order_lines SET quantity_delivered=4 WHERE id=$1`, deliveredLine)
	back := f.id(`INSERT INTO return_delivery_orders(number,company_id,customer_id,original_delivery_order_id,warehouse_id,return_date,status,reason,created_by) VALUES($1,$2,$3,$4,$5,CURRENT_DATE,'DRAFT','x',$6) RETURNING id`, "RD"+f.suffix, f.company, customer, delivered, f.warehouse, user)
	f.exec(`INSERT INTO return_delivery_order_lines(return_delivery_order_id,delivery_order_line_id,product_id,quantity_returned,unit_price) VALUES($1,$2,$3,2,500)`, back, deliveredLine, f.a)
	f.stock(f.a, 6, 200)
	c.do(http.MethodPost, fmt.Sprintf("/delivery/orders/returns/%d/confirm", back), nil, nil)
	require.Equal(t, "8@175", f.have(f.a), "6 at 200 and 2 at 100")

	f.mapping("POS", "pos.cash", f.id(`INSERT INTO accounts(code,name,type) VALUES($1,'Suite','ASSET') RETURNING id`, "T"+f.suffix[8:]))
	f.mapping("POS", "pos.sales", f.id(`INSERT INTO accounts(code,name,type) VALUES($1,'Suite','REVENUE') RETURNING id`, "S"+f.suffix[8:]))
	f.stock(f.a, 10, 100)
	f.exec(`UPDATE products SET price=500, tax_id=$2 WHERE id=$1`, f.a, f.id(`INSERT INTO taxes(code,name,rate) VALUES($1,'none',0) RETURNING id`, "T0"+f.suffix))
	terminal := f.id(`INSERT INTO pos_terminals(company_id,code,name,warehouse_id) VALUES($1,$2,'x',$3) RETURNING id`, f.company, "T"+f.suffix, f.warehouse)
	session := f.id(`INSERT INTO pos_sessions(company_id,terminal_id,cashier_id,status) VALUES($1,$2,$3,'OPEN') RETURNING id`, f.company, terminal, user)
	w := c.sendJSON(http.MethodPost, "/pos/tickets", fmt.Sprintf(`{"session_id":%d,"currency":"IDR","lines":[{"product_id":%d,"quantity":1,"unit_price_cents":50000},{"product_id":%d,"quantity":1,"unit_price_cents":50000}]}`, session, f.a, f.a))
	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
	ticket := f.id(`SELECT MAX(id) FROM pos_tickets WHERE session_id=$1`, session)
	c.key = "pay" + f.suffix
	w = c.sendJSON(http.MethodPost, fmt.Sprintf("/pos/tickets/%d/payments", ticket), fmt.Sprintf(`{"method":"CASH","amount_cents":%d}`, f.id(`SELECT (total*100)::bigint FROM pos_tickets WHERE id=$1`, ticket)))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Equal(t, "8@100", f.have(f.a))
	c.key = "refund" + f.suffix
	w = c.sendJSON(http.MethodPost, fmt.Sprintf("/pos/tickets/%d/refund", ticket), `{"reason":"x"}`)
	require.Less(t, w.Code, 300, w.Body.String())
	require.Equal(t, "10@100", f.have(f.a))
}

func TestOnlyAPackedTaskIsShipped(t *testing.T) {
	f := newStockSuite(t)
	user, c := f.everything("packer", f.company)
	f.stock(f.a, 10, 100)
	wave := f.id(`INSERT INTO wms_pick_waves(company_id,warehouse_id,number,created_by) VALUES($1,$2,'1',$3) RETURNING id`, f.company, f.warehouse, user)
	task := f.id(`INSERT INTO wms_pick_tasks(company_id,wave_id,product_id,requested_qty,picked_qty) VALUES($1,$2,$3,3,3) RETURNING id`, f.company, wave, f.a)
	ship := func() int {
		return c.sendJSON(http.MethodPost, fmt.Sprintf("/wms/pick-tasks/%d/ship", task), `{}`).Code
	}
	require.Equal(t, http.StatusBadRequest, ship())
	require.Equal(t, "10@100", f.have(f.a))
	f.exec(`UPDATE wms_pick_tasks SET status='PACKED' WHERE id=$1`, task)
	require.Equal(t, http.StatusOK, ship())
	require.Equal(t, "7@100", f.have(f.a), "from the warehouse of the wave, as the task names no bin")
	require.Equal(t, http.StatusBadRequest, ship())
	require.Equal(t, "7@100", f.have(f.a))
}

// TestSimultaneousAdjustmentsNeedOneConnectionEach posts more documents than
// the application has connections: one that asked for a second would wait for
// the others, and they for it.
func TestSimultaneousAdjustmentsNeedOneConnectionEach(t *testing.T) {
	f := newStockSuite(t)
	n := 3 * int(f.pool.Config().MaxConns)
	pages := make([]string, n)
	for i := range pages {
		product := f.id(`INSERT INTO products(sku,name,category_id,unit_id,price,company_id) SELECT $1,$1,category_id,unit_id,1,company_id FROM products WHERE id=$2 RETURNING id`, fmt.Sprintf("P%d-%s", i, f.suffix), f.a)
		pages[i] = f.create("/inventory/adjustments", url.Values{"warehouse_id": {fmt.Sprint(f.warehouse)}, "note": {"many"}, "adjustment_at": {time.Now().Format("2006-01-02")}})
		f.press(pages[i], "/lines", url.Values{"product_id": {fmt.Sprint(product)}, "qty": {"1"}, "unit_cost": {"5"}})
	}
	started := time.Now()
	var wg sync.WaitGroup
	for i := range pages {
		client := f.signIn("keeper")
		wg.Go(func() { client.do(http.MethodPost, pages[i]+"/post", nil, nil) })
	}
	wg.Wait()
	require.EqualValues(t, n, f.id(`SELECT COUNT(*) FROM inventory_adjustments WHERE warehouse_id=$1 AND status='POSTED'`, f.warehouse))
	require.Less(t, time.Since(started), 15*time.Second)
}

func (f *stockSuite) receipt(product int64, qty, cost float64, received time.Time) int64 {
	id := f.id(`INSERT INTO grns(number,supplier_id,warehouse_id,status,received_at,note,company_id) VALUES('S-'||nextval('grns_id_seq')||$1,$2,$3,'DRAFT',$4,'',$5) RETURNING id`, f.suffix, f.supplier, f.warehouse, received, f.company)
	f.exec(`INSERT INTO grn_lines(grn_id,product_id,qty,unit_cost) VALUES($1,$2,$3,$4)`, id, product, qty, cost)
	return id
}

// foreignOrder returns the number of a new order in dollars.
func (f *stockSuite) foreignOrder() string {
	return f.text(`INSERT INTO pos(number,supplier_id,status,company_id,currency) VALUES('PO-USD-'||$1,$2,'APPROVED',$3,'USD') RETURNING number`, f.suffix, f.supplier, f.company)
}

func (f *stockSuite) ledgerForReceipts() {
	account := func(code string) int64 {
		return f.id(`INSERT INTO accounts(code,name,type) VALUES($1,'Suite','ASSET') RETURNING id`, code+f.suffix[8:])
	}
	f.mapping("GRN", "grn.inventory", account("I"))
	f.mapping("GRN", "grn.grir", account("G"))
}

func TestAReceiptIsPostedWholeOrNotAtAll(t *testing.T) {
	f := newStockSuite(t)
	f.ledgerForReceipts()
	// No period is open in 1999, so the journal is refused after the stock.
	id := f.receipt(f.a, 3, 10, time.Date(1999, 5, 5, 0, 0, 0, 0, time.UTC))
	// The same product twice, at two prices, belongs on one receipt.
	f.exec(`INSERT INTO grn_lines(grn_id,product_id,qty,unit_cost) VALUES($1,$2,1,50)`, id, f.a)
	post := fmt.Sprintf("/procurement/grns/%d/post", id)
	require.GreaterOrEqual(t, f.c.do(http.MethodPost, post, nil, nil).Code, 400)
	require.Equal(t, "DRAFT", f.text(`SELECT status FROM grns WHERE id=$1`, id))
	require.Equal(t, "none", f.have(f.a))

	f.exec(`UPDATE grns SET received_at=NOW() WHERE id=$1`, id)
	require.Equal(t, http.StatusSeeOther, f.c.do(http.MethodPost, post, nil, nil).Code, "it can be posted once the reason is gone")
	require.Equal(t, "4@20", f.have(f.a))
	require.GreaterOrEqual(t, f.c.do(http.MethodPost, post, nil, nil).Code, 400)
	require.Equal(t, "4@20", f.have(f.a))
}

// TestSimultaneousReceiptsAllCount posts receipts of the same two products at
// the same time, each of them twice. None may be lost, doubled or refused.
func TestSimultaneousReceiptsAllCount(t *testing.T) {
	f := newStockSuite(t)
	f.ledgerForReceipts()
	var paths []string
	for i := range 6 {
		id := f.receipt([]int64{f.a, f.b}[i%2], 2, 10, time.Now())
		f.exec(`INSERT INTO grn_lines(grn_id,product_id,qty,unit_cost) VALUES($1,$2,2,10)`, id, []int64{f.b, f.a}[i%2])
		paths = append(paths, fmt.Sprintf("/procurement/grns/%d/post", id))
	}
	codes := make([]int, 2*len(paths))
	var wg sync.WaitGroup
	for i := range codes {
		client := f.signIn("keeper") // a session handles one request at a time
		wg.Go(func() { codes[i] = client.do(http.MethodPost, paths[i%len(paths)], nil, nil).Code })
	}
	wg.Wait()
	for i := range paths {
		pair := []int{codes[i], codes[i+len(paths)]}
		require.Contains(t, pair, http.StatusSeeOther)
		require.NotContains(t, pair, http.StatusInternalServerError)
	}
	require.Equal(t, "12@10", f.have(f.a))
	require.Equal(t, "12@10", f.have(f.b))
	require.EqualValues(t, 6, f.id(`SELECT COUNT(*) FROM source_links s JOIN journal_entries e ON e.id=s.je_id JOIN grns g ON e.memo='GRN '||g.number WHERE g.company_id=$1`, f.company))
}

func TestATransferKeepsTheValue(t *testing.T) {
	f := newStockSuite(t)
	f.stock(f.a, 10, 100)
	other := f.httpSuite.warehouse(f.company, "X")
	form := url.Values{"src_warehouse": {fmt.Sprint(f.warehouse)}, "dst_warehouse": {fmt.Sprint(other)}, "product_id": {fmt.Sprint(f.a)}, "qty": {"4"}}
	move := func() *httptest.ResponseRecorder { return f.c.do(http.MethodPost, "/inventory/transfers", form, nil) }
	require.Equal(t, http.StatusSeeOther, move().Code)
	require.Equal(t, "6@100", f.have(f.a))
	require.Equal(t, "4@100", f.text(`SELECT qty::float8||'@'||avg_cost::float8 FROM inventory_balances WHERE warehouse_id=$1 AND product_id=$2`, other, f.a))

	// A code somebody typed is stepped over.
	next := f.id(`SELECT seq+1 FROM document_sequences WHERE doc_type='TRF' AND period=$1`, time.Now().Format("0601"))
	form.Set("qty", "1")
	form.Set("code", fmt.Sprintf("TRF-%s-%05d", time.Now().Format("0601"), next))
	require.Equal(t, http.StatusSeeOther, move().Code)
	form.Del("code")
	require.Equal(t, http.StatusSeeOther, move().Code)
	require.Equal(t, "4@100", f.have(f.a))

	form.Set("qty", "7")
	w := move()
	require.Equal(t, http.StatusBadRequest, w.Code)
	require.Contains(t, w.Body.String(), "not enough stock")
	require.Equal(t, "4@100", f.have(f.a))
}

// TestTwoCompaniesCountTheirDocumentsSeparately: both get the first number of
// the month for each kind of document, and both can store it.
func TestTwoCompaniesCountTheirDocumentsSeparately(t *testing.T) {
	f := newHTTPSuite(t)
	number := func(company int64, table, column, series string) string {
		return f.text(`SELECT next_document_number($1::text::regclass,$2,$3,$4,'8001',5)`, table, column, company, series)
	}
	a, customerA, supplierA := f.company("A")
	b, customerB, supplierB := f.company("B")
	user := f.user("clerk", a)
	for _, s := range []struct{ company, customer, supplier int64 }{{a, customerA, supplierA}, {b, customerB, supplierB}} {
		// The next number is taken already, by one somebody typed.
		f.exec(`INSERT INTO sales_orders(doc_number,company_id,customer_id,order_date,currency,created_by) VALUES('SO-8001-0001',$1,$2,'2080-01-01','IDR',$3)`, s.company, s.customer, user)
		next, err := shared.NextDocumentNumber(t.Context(), f.pool, shared.SalesOrderNumbers, s.company, time.Date(2080, 1, 1, 0, 0, 0, 0, time.UTC))
		require.NoError(t, err)
		require.Equal(t, "SO-8001-0002", next)
		order := f.id(`INSERT INTO sales_orders(doc_number,company_id,customer_id,order_date,currency,created_by) VALUES('SO-8001-0002',$1,$2,'2080-01-01','IDR',$3) RETURNING id`, s.company, s.customer, user)
		delivery := f.text(`SELECT generate_delivery_order_number($1,'2080-01-15')`, s.company)
		require.Equal(t, "DO-208001-00001", delivery)
		f.exec(`INSERT INTO delivery_orders(doc_number,company_id,sales_order_id,warehouse_id,customer_id,delivery_date,created_by) VALUES($1,$2,$3,$4,$5,'2080-01-15',$6)`, delivery, s.company, order, f.warehouse(s.company, fmt.Sprintf("W%d", s.company)), s.customer, user)
		require.Equal(t, "DO-208001-00002", f.text(`SELECT generate_delivery_order_number($1,'2080-01-15')`, s.company))
		require.Equal(t, "PO-8001-00001", number(s.company, "pos", "number", "PO"))
		f.exec(`INSERT INTO pos(number,supplier_id,status,company_id) VALUES('PO-8001-00001',$1,'DRAFT',$2)`, s.supplier, s.company)
	}
	// What somebody typed is stepped over, and nothing is cut off.
	f.exec(`INSERT INTO pos(number,supplier_id,status,company_id) VALUES('PO-8001-00002',$1,'DRAFT',$2)`, supplierA, a)
	require.Equal(t, "PO-8001-00003", number(a, "pos", "number", "PO"))
	f.exec(`UPDATE document_sequences SET seq=99999 WHERE company_id=$1 AND doc_type='PO' AND period='8001'`, a)
	require.Equal(t, "PO-8001-100000", number(a, "pos", "number", "PO"))
}
