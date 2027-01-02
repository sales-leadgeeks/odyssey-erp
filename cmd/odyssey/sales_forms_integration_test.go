//go:build integration

package main

import (
	"context"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/masterdata/choices"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// salesSuite is a company that sells two products from one warehouse.
type salesSuite struct {
	*httpSuite
	c                             *sweepClient
	company, customer, warehouse  int64
	seller                        int64
	bolt, nut, tax                int64
	skuBolt, skuNut, today, later string
}

func newSalesSuite(t *testing.T, profile string) *salesSuite {
	f := &salesSuite{httpSuite: newHTTPSuiteFor(t, profile)}
	f.company, f.customer, _ = f.httpSuite.company("A")
	f.seller, f.c = f.everything("seller", f.company)
	f.warehouse = f.httpSuite.warehouse(f.company, "W")
	number := f.suffix[len(f.suffix)-9:]
	category := f.id(`INSERT INTO categories(code,name,company_id) VALUES($1,$1,$2) RETURNING id`, "K"+number, f.company)
	unit := f.id(`INSERT INTO units(code,name) VALUES($1,'Box') RETURNING id`, "B"+number)
	f.tax = f.id(`INSERT INTO taxes(code,name,rate) VALUES($1,'VAT suite',11) RETURNING id`, "V"+number)
	f.skuBolt, f.skuNut = "BOLT"+number, "NUT"+number
	f.bolt = f.id(`INSERT INTO products(sku,name,category_id,unit_id,price,company_id,tax_id) VALUES($1,'Bolt',$2,$3,1250.50,$4,$5) RETURNING id`, f.skuBolt, category, unit, f.company, f.tax)
	f.nut = f.id(`INSERT INTO products(sku,name,category_id,unit_id,price,company_id) VALUES($1,'Nut',$2,$3,0,$4) RETURNING id`, f.skuNut, category, unit, f.company)
	f.today, f.later = shared.BusinessToday().Format("2006-01-02"), shared.BusinessToday().AddDate(0, 0, 14).Format("2006-01-02")
	return f
}

// order is a form with a line of bolts at the price and tax of the product, and one of nuts.
func (f *salesSuite) order() url.Values {
	return url.Values{"lines": {"1"}, "customer_id": {fmt.Sprint(f.customer)}, "currency": {"idr"}, "order_date": {f.today}, "notes": {"call first"},
		"product": {strings.ToLower(f.skuBolt), f.skuNut + " — Nut"}, "fulfillment_warehouse_id": {fmt.Sprint(f.warehouse), fmt.Sprint(f.warehouse)},
		"quantity": {"10", "2.5"}, "unit_price": {"", "400"}, "discount_percent": {"", "10"}, "tax_percent": {"product", "0"}, "line_note": {"", "zinc"}, "line_description": {"", ""}}
}

func (f *salesSuite) quotation() url.Values {
	form := f.order()
	form.Del("fulfillment_warehouse_id")
	form.Del("order_date")
	form.Set("quote_date", f.today)
	form.Set("valid_until", f.later)
	return form
}

func (f *salesSuite) refused(path string, form url.Values, why string) string {
	f.t.Helper()
	w := f.c.do(http.MethodPost, path, form, nil)
	require.Equal(f.t, http.StatusBadRequest, w.Code, w.Body.String())
	require.Contains(f.t, w.Body.String(), why)
	return w.Body.String()
}

func (f *salesSuite) press(path string, form url.Values) string {
	f.t.Helper()
	code, page := f.c.tell(path, form)
	require.Equal(f.t, http.StatusSeeOther, code, page)
	return page
}

func (f *salesSuite) lines(table, parent string, id int64) string {
	return f.text(`SELECT STRING_AGG(p.name||' '||TRIM_SCALE(l.quantity)||' '||l.unit_price||' -'||TRIM_SCALE(l.discount_percent)||'% +'||TRIM_SCALE(l.tax_percent)||'% = '||l.line_total||COALESCE(' '||l.notes,''),', ' ORDER BY l.line_order) FROM `+table+` l JOIN products p ON p.id=l.product_id WHERE l.`+parent+`=$1`, id)
}

func (f *salesSuite) see(path string) string {
	return f.c.do(http.MethodGet, path, nil, nil).Body.String()
}

// TestSalesFormsKnowTheirProducts: goods are named by code, a mistake keeps what was typed, a draft can be
// edited without losing anything, and nobody needs the number of a row.
func TestSalesFormsKnowTheirProducts(t *testing.T) {
	f := newSalesSuite(t, "v0.10-core")
	blank := f.see(fmt.Sprintf("/sales/orders/new?customer_id=%d", f.customer))
	require.Contains(t, blank, fmt.Sprintf(`<option value="%d" selected>C`, f.customer))
	require.Contains(t, blank, fmt.Sprintf(`<option value="%d" selected>W`, f.warehouse), "the only warehouse")
	require.Contains(t, blank, f.skuBolt+" — Bolt")
	require.NotContains(t, blank, `name="product_id"`)

	form := f.order()
	form["product"][1] = "NAIL"
	page := f.refused("/sales/orders", form, "Line 2: there is no product &#34;NAIL&#34;")
	for _, typed := range []string{`value="NAIL"`, `value="2.5"`, `value="zinc"`, "call first</textarea>", `value="` + f.today + `"`, fmt.Sprintf(`<option value="%d" selected>C`, f.customer)} {
		require.Contains(t, page, typed)
	}
	for field, c := range map[string][2]string{"quantity": {"0", "above zero"}, "unit_price": {"30.000", "Line 2: price:"}, "discount_percent": {"101", "the discount is between 0 and 100"}, "fulfillment_warehouse_id": {"", "choose the warehouse"}, "tax_percent": {"-1", "the tax is between 0 and 100"}} {
		form := f.order()
		form[field][1] = c[0]
		f.refused("/sales/orders", form, c[1])
	}
	form = f.order()
	form["unit_price"][1] = ""
	f.refused("/sales/orders", form, "product "+f.skuNut+" has none")
	form = f.order()
	form.Set("currency", "USD")
	f.refused("/sales/orders", form, "prices of products are in IDR")
	require.Zero(t, f.id(`SELECT COUNT(*) FROM sales_orders WHERE company_id=$1`, f.company))

	f.press("/sales/orders", f.order())
	id := f.id(`SELECT id FROM sales_orders WHERE company_id=$1`, f.company)
	path := fmt.Sprintf("/sales/orders/%d", id)
	const stored = "Bolt 10 1250.50 -0% +11% = 13880.55, Nut 2.5 400.00 -10% +0% = 900.00 zinc"
	require.Equal(t, stored, f.lines("sales_order_lines", "sales_order_id", id))
	require.Equal(t, "B"+f.suffix[len(f.suffix)-9:], f.text(`SELECT uom FROM sales_order_lines WHERE sales_order_id=$1 AND product_id=$2`, id, f.bolt))
	page = f.see(path)
	require.Contains(t, page, f.skuBolt)
	require.NotContains(t, page, "ID: ")

	// What the form of a draft shows is sent back as it is.
	edit := f.see(path + "/edit")
	require.Regexp(t, `value="11" selected`, edit, "the tax that it has")
	again := url.Values{"lines": {"1"}, "order_date": {f.today}, "notes": {""}}
	for _, name := range []string{"product", "quantity", "unit_price", "discount_percent", "line_note", "line_description"} {
		body := edit[strings.Index(edit, "<tbody data-lines-body>"):strings.Index(edit, "<template")]
		for _, found := range regexp.MustCompile(`name="`+name+`"[^>]* value="([^"]*)"`).FindAllStringSubmatch(body, -1) {
			again.Add(name, found[1])
		}
		require.Len(t, again[name], 2, name)
	}
	again["unit"], again["unit_of"] = []string{"CARTON", "CARTON"}, []string{again["product"][0], "another product"}
	again["fulfillment_warehouse_id"], again["tax_percent"] = f.order()["fulfillment_warehouse_id"], []string{"11", "0"}
	f.press(path+"/edit", again)
	require.Equal(t, stored, f.lines("sales_order_lines", "sales_order_id", id))
	require.Empty(t, f.text(`SELECT COALESCE(notes,'') FROM sales_orders WHERE id=$1`, id), "notes can be cleared")
	require.Regexp(t, `^CARTON,B`, f.text(`SELECT STRING_AGG(uom,',' ORDER BY line_order) FROM sales_order_lines WHERE sales_order_id=$1`, id), "the unit that a product had stays with it")
	f.refused(path+"/edit", url.Values{"lines": {"1"}, "order_date": {f.today}}, "Fill in at least one line")

	// A product that is not sold any more stays in the draft, and enters no other.
	f.exec(`UPDATE products SET is_active=FALSE WHERE id=$1`, f.nut)
	f.press(path+"/edit", again)
	f.refused("/sales/orders", f.order(), "is not sold any more")
}

// TestAnEditWaitsForACancellation that has begun: they lock the order in the same way, and the later one finds it done.
func TestAnEditWaitsForACancellation(t *testing.T) {
	f := newSalesSuite(t, "full")
	f.press("/sales/orders", f.order())
	id := f.id(`SELECT id FROM sales_orders WHERE company_id=$1`, f.company)
	tx, err := f.pool.Begin(t.Context())
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(context.Background()) }()
	_, err = tx.Exec(t.Context(), `SELECT id FROM sales_order_lines WHERE sales_order_id=$1 ORDER BY id FOR UPDATE`, id)
	require.NoError(t, err)
	saved := make(chan string, 1)
	form := f.order()
	go func() {
		saved <- f.c.do(http.MethodPost, fmt.Sprintf("/sales/orders/%d/edit", id), form, nil).Body.String()
	}()
	require.Eventually(t, func() bool {
		return f.id(`SELECT COUNT(*) FROM pg_stat_activity WHERE datname=CURRENT_DATABASE() AND wait_event_type='Lock'`) > 0
	}, 20*time.Second, 20*time.Millisecond)
	_, err = tx.Exec(t.Context(), `UPDATE sales_orders SET status='CANCELLED' WHERE id=$1`, id)
	require.NoError(t, err, "the edit holds the order and waits for its lines")
	require.NoError(t, tx.Commit(t.Context()))
	require.NotContains(t, <-saved, "unexpected error")
	require.Equal(t, "CANCELLED", f.text(`SELECT status::text FROM sales_orders WHERE id=$1`, id))
}

// TestAQuotationBecomesAnOrder while it is valid, for a customer who still buys; afterwards it is quoted again.
func TestAQuotationBecomesAnOrder(t *testing.T) {
	f := newSalesSuite(t, "full")
	f.press("/sales/quotations", f.quotation())
	id := f.id(`SELECT id FROM quotations WHERE company_id=$1`, f.company)
	path := fmt.Sprintf("/sales/quotations/%d", id)
	const stored = "Bolt 10 1250.50 -0% +11% = 13880.55, Nut 2.5 400.00 -10% +0% = 900.00 zinc"
	require.Equal(t, stored, f.lines("quotation_lines", "quotation_id", id))
	f.press(path+"/submit", nil)
	f.refused(path+"/edit", f.quotation(), "The status of the quotation does not allow that")
	require.Equal(t, http.StatusSeeOther, f.c.do(http.MethodGet, path+"/edit", nil, nil).Code)
	require.Contains(t, f.see(path), "Only a draft can be edited")
	require.Equal(t, "SUBMITTED", f.text(`SELECT status::text FROM quotations WHERE id=$1`, id))

	convert := url.Values{"order_date": {f.today}, "fulfillment_warehouse_id": {fmt.Sprint(f.warehouse)}}
	require.Contains(t, f.press(path+"/convert", convert), "Only an approved quotation can become an order")
	f.exec(`UPDATE customers SET is_active=FALSE WHERE id=$1`, f.customer)
	f.press(path+"/approve", nil)
	require.Contains(t, f.press(path+"/convert", convert), "This customer is not active")
	f.refused("/sales/quotations", f.quotation(), "This customer is not active")
	require.NotContains(t, f.see("/sales/quotations/new"), fmt.Sprintf(`<option value="%d"`, f.customer))
	f.exec(`UPDATE customers SET is_active=TRUE WHERE id=$1`, f.customer)

	// It has expired: an order of the last day still counts, one of today does not.
	f.exec(`UPDATE quotations SET quote_date=CURRENT_DATE-20,valid_until=CURRENT_DATE-3 WHERE id=$1`, id)
	require.Contains(t, f.see(path), "This quotation has expired")
	require.Contains(t, f.press(path+"/convert", convert), "The quotation has expired")
	require.Zero(t, f.id(`SELECT COUNT(*) FROM sales_orders WHERE company_id=$1`, f.company))
	offer := f.see(fmt.Sprintf("/sales/quotations/new?from=%d", id))
	require.Contains(t, offer, f.skuBolt+" — Bolt")
	require.Contains(t, offer, `value="1250.5"`)
	require.Contains(t, offer, `value="`+f.today+`"`)
	_, stranger := f.everything("stranger", f.id(`INSERT INTO companies(code,name) VALUES($1,'B') RETURNING id`, "B"+f.suffix))
	require.Equal(t, http.StatusNotFound, stranger.do(http.MethodGet, fmt.Sprintf("/sales/quotations/new?from=%d", id), nil, nil).Code)
	convert.Set("order_date", shared.BusinessToday().AddDate(0, 0, -30).Format("2006-01-02"))
	require.Contains(t, f.press(path+"/convert", convert), "cannot be dated before the quotation")
	convert.Set("order_date", shared.BusinessToday().AddDate(0, 0, -4).Format("2006-01-02"))
	require.Contains(t, f.press(path+"/convert", convert), "Sales order created from quotation")
	require.Equal(t, stored, f.lines("sales_order_lines", "sales_order_id", f.id(`SELECT id FROM sales_orders WHERE quotation_id=$1`, id)))
	require.Contains(t, f.press(path+"/convert", convert), "Only an approved quotation can become an order")
}

// TestAnEditDoesNotSlipPastTheLimit: an order that is being edited is confirmed as it becomes, or not at all.
func TestAnEditDoesNotSlipPastTheLimit(t *testing.T) {
	f := newSalesSuite(t, "full")
	f.exec(`UPDATE customers SET credit_limit=20000 WHERE id=$1`, f.customer)
	f.press("/sales/orders", f.order())
	id := f.id(`SELECT id FROM sales_orders WHERE company_id=$1`, f.company)
	path := fmt.Sprintf("/sales/orders/%d", id)
	edit, err := f.pool.Begin(t.Context())
	require.NoError(t, err)
	defer func() { _ = edit.Rollback(context.WithoutCancel(t.Context())) }()
	_, err = edit.Exec(t.Context(), `UPDATE sales_orders SET total_amount=100000000,updated_at=NOW() WHERE id=$1`, id)
	require.NoError(t, err)
	done := make(chan struct{})
	client := f.signIn("seller")
	go func() { defer close(done); client.do(http.MethodPost, path+"/confirm", nil, nil) }()
	require.Eventually(t, func() bool {
		return f.id(`SELECT COUNT(*) FROM pg_stat_activity WHERE datname=CURRENT_DATABASE() AND wait_event_type='Lock'`) > 0
	}, 5*time.Second, 20*time.Millisecond, "it waits for the edit")
	require.NoError(t, edit.Commit(t.Context()))
	<-done
	require.Equal(t, "DRAFT", f.text(`SELECT status::text FROM sales_orders WHERE id=$1`, id))
}

// TestTheRestOfAnOrderIsCancelled: a customer who takes only a part does not use up their credit for ever.
func TestTheRestOfAnOrderIsCancelled(t *testing.T) {
	f := newSalesSuite(t, "v0.10-core")
	f.exec(`UPDATE customers SET credit_limit=20000 WHERE id=$1`, f.customer)
	f.press("/sales/orders", f.order()) // 13,880.55 and 900.00
	id := f.id(`SELECT id FROM sales_orders WHERE company_id=$1`, f.company)
	path := fmt.Sprintf("/sales/orders/%d", id)
	f.press(path+"/confirm", nil)
	delivery := f.id(`INSERT INTO delivery_orders(doc_number,company_id,sales_order_id,warehouse_id,customer_id,delivery_date,status,created_by) VALUES($1,$2,$3,$4,$5,CURRENT_DATE,'IN_TRANSIT',$6) RETURNING id`, "D"+f.suffix, f.company, id, f.warehouse, f.customer, f.seller)
	f.exec(`UPDATE sales_order_lines SET quantity_delivered=2 WHERE sales_order_id=$1 AND product_id=$2`, id, f.bolt)
	require.Contains(t, f.press(path+"/cancel", url.Values{"reason": {"enough"}}), "delivery orders under way")
	f.exec(`UPDATE delivery_orders SET status='DELIVERED' WHERE id=$1`, delivery)
	page := f.press(path+"/cancel", url.Values{"reason": {"enough"}})
	require.Contains(t, page, "Delivered in part; the rest was cancelled")
	require.Contains(t, page, "enough")
	require.Equal(t, "COMPLETED true", f.text(`SELECT status::text||' '||(confirmed_at IS NOT NULL) FROM sales_orders WHERE id=$1`, id))

	f.press("/sales/orders", f.order())
	page = f.see(fmt.Sprintf("/sales/orders/%d", f.id(`SELECT MAX(id) FROM sales_orders WHERE company_id=$1`, f.company)))
	require.Regexp(t, `(?s)Other orders not invoiced.*2\.776,11.*This order.*14\.780,55.*17\.556,66`, page, "two of ten bolts")
}

// TestTheCreditLimitOfACustomer counts unpaid invoices and what was ordered, also when two orders are
// confirmed at the same moment. Over it a second person confirms with a reason.
func TestTheCreditLimitOfACustomer(t *testing.T) {
	f := newSalesSuite(t, "full")
	f.exec(`UPDATE customers SET credit_limit=30000,email='buyer@example.test' WHERE id=$1`, f.customer)
	order := func() (int64, string) { // of 14,780.55
		f.press("/sales/orders", f.order())
		id := f.id(`SELECT MAX(id) FROM sales_orders WHERE company_id=$1`, f.company)
		return id, fmt.Sprintf("/sales/orders/%d", id)
	}
	status := func(id int64) string { return f.text(`SELECT status::text FROM sales_orders WHERE id=$1`, id) }
	first, at := order()
	require.Contains(t, f.see(at), "Send by email")
	f.press(at+"/confirm", nil)
	require.Equal(t, "CONFIRMED", status(first))

	// Room for one more, and two are confirmed at once.
	a, _ := order()
	b, _ := order()
	var both sync.WaitGroup
	for _, id := range []int64{a, b} {
		client := f.signIn("seller")
		both.Go(func() { client.do(http.MethodPost, fmt.Sprintf("/sales/orders/%d/confirm", id), nil, nil) })
	}
	both.Wait()
	require.ElementsMatch(t, []string{"CONFIRMED", "DRAFT"}, []string{status(a), status(b)})
	left := a
	if status(a) == "CONFIRMED" {
		left = b
	}
	at = fmt.Sprintf("/sales/orders/%d", left)
	page := f.see(at)
	require.Regexp(t, `(?s)30\.000,00.*Unpaid invoices.*0,00.*29\.561,10.*14\.780,55.*44\.341,65`, page)
	require.Contains(t, page, "Somebody with the permission for it who has not filled it in")
	require.Contains(t, f.press(at+"/confirm", url.Values{"credit_reason": {"x"}}), "Somebody else has to confirm an order that you filled in")

	// An invoice of the first order takes its place, and money that was paid makes room.
	number := f.suffix[len(f.suffix)-9:]
	f.exec(`INSERT INTO ar_invoices(number,customer_id,so_id,currency,total,status,due_at,posted_at,created_by) VALUES($1,$2,$3,'IDR',14780.55,'POSTED',NOW(),NOW(),$4)`, "I"+number, f.customer, first, f.seller)
	require.Regexp(t, `(?s)Unpaid invoices.*14\.780,55.*Other orders not invoiced.*14\.780,55.*This order.*14\.780,55.*44\.341,65`, f.see(at))

	boss, chief := f.everything("boss", f.company)
	require.Contains(t, chief.do(http.MethodGet, at, nil, nil).Body.String(), "Confirm over the limit")
	_, page = chief.tell(at+"/confirm", nil)
	require.Contains(t, page, "Enter the reason")
	require.Equal(t, "DRAFT", status(left))
	seen := func() string {
		found := regexp.MustCompile(`name="seen" value="([^"]+)"`).FindStringSubmatch(chief.do(http.MethodGet, at, nil, nil).Body.String())
		require.Len(t, found, 2)
		return html.UnescapeString(found[1])
	}
	// The order that they agree to is the one that they saw.
	before := seen()
	small := f.order()
	small["quantity"][0] = "11"
	f.press(at+"/edit", small)
	_, page = chief.tell(at+"/confirm", url.Values{"credit_reason": {"bank guarantee"}, "seen": {before}})
	require.Contains(t, page, "This order was changed meanwhile")
	small["quantity"][0] = "10"
	f.press(at+"/edit", small)
	chief.tell(at+"/confirm", url.Values{"credit_reason": {"bank guarantee"}, "seen": {seen()}})
	require.Equal(t, "CONFIRMED", status(left))
	require.Contains(t, f.see(at), f.text(`SELECT COALESCE(NULLIF(name,''),email) FROM users WHERE id=$1`, boss), "who confirmed it")
	require.Equal(t, fmt.Sprintf("%d bank guarantee 30000.00 44341.65", boss), f.text(`SELECT actor_id||' '||(meta->>'reason')||' '||(meta->>'limit')||' '||(meta->>'total') FROM audit_logs WHERE action='sales_order.credit_limit_exceeded' AND entity_id=$1 AND company_id=$2`, fmt.Sprint(left), f.company))

	state := func(order int64) string {
		return f.text(`SELECT TO_CHAR(updated_at AT TIME ZONE 'UTC','YYYY-MM-DD"T"HH24:MI:SS.US"Z"') FROM sales_orders WHERE id=$1`, order)
	}
	// Whoever has changed an order has filled it in, too.
	changed, at := order()
	require.Equal(t, http.StatusSeeOther, chief.do(http.MethodPost, at+"/edit", f.order(), nil).Code)
	require.NotContains(t, chief.do(http.MethodGet, at, nil, nil).Body.String(), "Confirm over the limit")
	_, page = chief.tell(at+"/confirm", url.Values{"credit_reason": {"x"}, "seen": {state(changed)}})
	require.Contains(t, page, "Somebody else has to confirm an order that you filled in")

	// Who made the quotation has set the terms, also when somebody else makes the order of it.
	chief.tell("/sales/quotations", f.quotation())
	offer := f.id(`SELECT MAX(id) FROM quotations WHERE company_id=$1 AND created_by=$2`, f.company, boss)
	f.exec(`UPDATE quotations SET status='APPROVED' WHERE id=$1`, offer)
	f.press(fmt.Sprintf("/sales/quotations/%d/convert", offer), url.Values{"order_date": {f.today}, "fulfillment_warehouse_id": {fmt.Sprint(f.warehouse)}})
	made := f.id(`SELECT id FROM sales_orders WHERE quotation_id=$1`, offer)
	_, page = chief.tell(fmt.Sprintf("/sales/orders/%d/confirm", made), url.Values{"credit_reason": {"x"}, "seen": {state(made)}})
	require.Contains(t, page, "Somebody else has to confirm an order that you filled in")

	// Without the permission nobody goes over it.
	next, at := order()
	f.user("clerk", f.company, "sales.order.view", "sales.order.confirm")
	clerk := f.signIn("clerk")
	require.NotContains(t, clerk.do(http.MethodGet, at, nil, nil).Body.String(), "Send by email")
	_, page = clerk.tell(at+"/confirm", url.Values{"credit_reason": {"x"}})
	require.Contains(t, page, "Somebody with the permission for it has to confirm")
	require.Equal(t, "DRAFT", status(next))

	// An order in dollars counts in rupiah, and not at all without a rate.
	form := f.order()
	form.Set("currency", "XTS")
	form["unit_price"][0] = "1"
	f.press("/sales/orders", form)
	at = fmt.Sprintf("/sales/orders/%d", f.id(`SELECT MAX(id) FROM sales_orders WHERE company_id=$1`, f.company))
	require.Contains(t, f.see(at), "The credit limit of the customer cannot be checked")
	f.press(at+"/confirm", nil)
	require.Equal(t, "DRAFT", f.text(`SELECT status::text FROM sales_orders WHERE company_id=$1 AND currency='XTS'`, f.company))
}

// TestProductsWhoseCodesLookAlike: codes can differ in case only, and hold the separator of the list.
func TestProductsWhoseCodesLookAlike(t *testing.T) {
	f := newSalesSuite(t, "full")
	dash := "A — " + f.suffix
	f.exec(`INSERT INTO products(sku,name,category_id,unit_id,price,company_id) SELECT x.sku,x.name,category_id,unit_id,7,company_id FROM products p,(VALUES($2,'Other thing'),($3,'Dash')) x(sku,name) WHERE p.id=$1`, f.bolt, strings.ToLower(f.skuBolt), dash)
	service := choices.NewService(f.pool)
	upper, lower, dashed := f.skuBolt+" — Bolt", strings.ToLower(f.skuBolt)+" — Other thing", dash+" — Dash"
	mixed := f.skuBolt[:1] + strings.ToLower(f.skuBolt[1:])
	found, err := service.Find(t.Context(), f.company, []string{upper, lower, dashed, dash, f.skuBolt, mixed, "nothing"})
	require.NoError(t, err)
	require.Equal(t, "Bolt", found[upper].Name)
	require.Equal(t, "Other thing", found[lower].Name)
	require.Equal(t, "Dash", found[dashed].Name)
	require.Equal(t, "Dash", found[dash].Name)
	require.Equal(t, "Bolt", found[f.skuBolt].Name)
	require.NotZero(t, found[mixed].ID)
	require.NotContains(t, found, "nothing")
}
