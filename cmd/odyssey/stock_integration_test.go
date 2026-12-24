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

	"github.com/stretchr/testify/require"
)

// stockSuite is a company with a warehouse, two products and somebody who may
// do everything with stock and purchasing.
type stockSuite struct {
	*httpSuite
	company, supplier, warehouse int64
	a, b                         int64
	c                            *sweepClient
}

func newStockSuite(t *testing.T) *stockSuite {
	f := &stockSuite{httpSuite: newHTTPSuite(t)}
	f.company, _, f.supplier = f.httpSuite.company("A")
	f.user("keeper", f.company, "inventory.view", "inventory.edit", "procurement.view", "procurement.edit")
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
	line(f.a, "2")
	require.Contains(t, line(f.b, "4"), "Rata-rata")

	// B has no stock to take a cost from: nothing at all is posted.
	require.Contains(t, f.press(page, "/post", nil), "no stock to take a cost from")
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

func (f *stockSuite) receipt(product int64, qty, cost float64, received time.Time) int64 {
	id := f.id(`INSERT INTO grns(number,supplier_id,warehouse_id,status,received_at,note,company_id) VALUES('S-'||nextval('grns_id_seq')||$1,$2,$3,'DRAFT',$4,'',$5) RETURNING id`, f.suffix, f.supplier, f.warehouse, received, f.company)
	f.exec(`INSERT INTO grn_lines(grn_id,product_id,qty,unit_cost) VALUES($1,$2,$3,$4)`, id, product, qty, cost)
	return id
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

	form.Set("qty", "7")
	w := move()
	require.Equal(t, http.StatusBadRequest, w.Code)
	require.Contains(t, w.Body.String(), "not enough stock")
	require.Equal(t, "6@100", f.have(f.a))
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
		require.Equal(t, "SO-8001-00001", number(s.company, "sales_orders", "doc_number", "SO"))
		order := f.id(`INSERT INTO sales_orders(doc_number,company_id,customer_id,order_date,currency,created_by) VALUES('SO-8001-00001',$1,$2,'2080-01-01','IDR',$3) RETURNING id`, s.company, s.customer, user)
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
