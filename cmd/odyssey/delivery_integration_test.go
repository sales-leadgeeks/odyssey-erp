//go:build integration

package main

import (
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestADeliveryFromTheFormToTheReturn: somebody chooses a sales order, delivers part of
// it, changes the draft and takes goods back, without knowing a number of the database.
func TestADeliveryFromTheFormToTheReturn(t *testing.T) {
	onBothProfiles(t, func(t *testing.T, f *httpSuite, _ bool) {
		company, customer, _ := f.company("A")
		other, _, _ := f.company("B")
		first, second := f.warehouse(company, "W1"), f.warehouse(company, "W2")
		apple, pear := f.product(company, "Apple"), f.product(company, "Pear")
		user, c := f.everything("clerk", company)
		_, away := f.everything("away", other)
		f.exec(`INSERT INTO inventory_balances(warehouse_id,product_id,qty,avg_cost) VALUES($1,$2,100,5),($3,$4,100,5)`, first, apple, second, pear)
		order := f.id(`INSERT INTO sales_orders(doc_number,company_id,customer_id,order_date,status,created_by) VALUES($1,$2,$3,'2031-01-05','CONFIRMED',$4) RETURNING id`, "SO-"+f.suffix, company, customer, user)
		line := func(product, warehouse int64, quantity int) int64 {
			return f.id(`INSERT INTO sales_order_lines(sales_order_id,product_id,quantity,uom,unit_price,line_total,line_order,fulfillment_warehouse_id) VALUES($1,$2,$3::int,'PCS',7,7*$3::int,1,$4) RETURNING id`, order, product, quantity, warehouse)
		}
		apples, pears := line(apple, first, 10), line(pear, second, 4)
		get := func(c *sweepClient, path string) (int, string) {
			res := c.do(http.MethodGet, path, nil, nil)
			return res.Code, res.Body.String()
		}
		_, page := get(c, "/delivery/orders/new")
		require.Contains(t, page, "SO-"+f.suffix)
		_, page = get(away, "/delivery/orders/new")
		require.NotContains(t, page, "SO-"+f.suffix)
		choose := fmt.Sprintf("/delivery/orders/new?sales_order_id=%d", order)
		code, _ := get(away, choose)
		require.Equal(t, http.StatusNotFound, code)
		quantity := func(page string, line int64) string {
			found := regexp.MustCompile(fmt.Sprintf(`(?s)name="so_line_id\[\]" value="%d".*?name="quantity\[\]"[^>]*value="([^"]*)"`, line)).FindStringSubmatch(page)
			if found == nil {
				return "-"
			}
			return found[1]
		}
		_, page = get(c, choose)
		require.Equal(t, "10", quantity(page, apples))
		require.Equal(t, "-", quantity(page, pears), "it comes from another warehouse")
		require.Contains(t, page, fmt.Sprintf("warehouse_id=%d", second))
		_, page = get(c, fmt.Sprintf("%s&warehouse_id=%d", choose, second))
		require.Equal(t, "4", quantity(page, pears))

		form := func(amount string, more ...string) url.Values {
			values := url.Values{"sales_order_id": {fmt.Sprint(order)}, "warehouse_id": {fmt.Sprint(first)}, "delivery_date": {"2031-01-06"}, "so_line_id[]": {fmt.Sprint(apples)}, "product_id[]": {fmt.Sprint(apple)}, "quantity[]": {amount}, "line_notes[]": {"Handle with care"}, "driver_name": {"Budi"}, "vehicle_number": {"D 1"}, "tracking_number": {"T-1"}, "notes": {"Ring twice"}}
			for i := 0; i < len(more); i += 2 {
				values.Set(more[i], more[i+1])
			}
			return values
		}
		// What is refused stays in the form, with the reason.
		code, page = c.tell("/delivery/orders", form("11"))
		require.Equal(t, http.StatusUnprocessableEntity, code)
		require.Contains(t, page, "more than what is left of the order")
		require.Equal(t, "11", quantity(page, apples))
		require.Contains(t, page, "Ring twice")
		code, page = c.tell("/delivery/orders", form("3", "delivery_date", ""))
		require.Equal(t, http.StatusBadRequest, code)
		require.Contains(t, page, "Enter the date")
		code, page = c.tell("/delivery/orders", form(""))
		require.Equal(t, http.StatusBadRequest, code)
		require.Contains(t, page, "at least one line")

		_, page = c.tell("/delivery/orders", form("3"))
		require.Contains(t, page, "created as a draft")
		delivery := f.id(`SELECT id FROM delivery_orders WHERE sales_order_id=$1`, order)
		path := fmt.Sprintf("/delivery/orders/%d", delivery)
		state := func() string {
			return f.text(`SELECT d.delivery_date||' '||CONCAT_WS(',',COALESCE(d.driver_name,'-'),COALESCE(d.vehicle_number,'-'),COALESCE(d.tracking_number,'-'),COALESCE(d.notes,'-'))||' '||(SELECT STRING_AGG(TRIM_SCALE(l.quantity_to_deliver)||' '||COALESCE(l.notes,'-'),',') FROM delivery_order_lines l WHERE l.delivery_order_id=d.id) FROM delivery_orders d WHERE d.id=$1`, delivery)
		}
		require.Equal(t, "2031-01-06 Budi,D 1,T-1,Ring twice 3 Handle with care", state())
		_, page = get(c, choose)
		require.Equal(t, "7", quantity(page, apples), "a draft reserves")

		_, page = get(c, path+"/edit")
		require.Equal(t, "3", quantity(page, apples))
		for _, text := range []string{"Handle with care", "T-1", "D 1", `max="10"`} {
			require.Contains(t, page, text)
		}
		_, page = c.tell(path+"/edit", form("5", "line_notes[]", "", "vehicle_number", "D 2", "driver_name", "", "delivery_date", "2031-01-07"))
		require.Contains(t, page, "Delivery order saved")
		require.Equal(t, "2031-01-07 -,D 2,T-1,Ring twice 5 -", state())
		code, page = c.tell(path+"/edit", form("50"))
		require.Equal(t, http.StatusUnprocessableEntity, code)
		require.Equal(t, "50", quantity(page, apples))
		require.Equal(t, "2031-01-07 -,D 2,T-1,Ring twice 5 -", state(), "all or nothing")
		require.Equal(t, http.StatusNotFound, away.do(http.MethodPost, path+"/edit", form("1"), nil).Code)

		// A failure does not look like a success.
		_, page = c.tell(path+"/complete", nil)
		require.Contains(t, page, `data-flash-kind="error"`)
		require.Contains(t, page, "Its status has changed")
		today := time.Now()
		for _, step := range []string{"confirm", "ship", "complete"} {
			if step == "complete" {
				for day, why := range map[int]string{-1: "cannot have arrived before", 1: "has not come yet"} {
					_, page = c.tell(path+"/complete", url.Values{"delivered_at": {today.AddDate(0, 0, day).Format(time.DateOnly)}})
					require.Contains(t, page, why)
				}
			}
			// The page proposes today, also for goods that left today.
			_, page = c.tell(path+"/"+step, url.Values{"delivered_at": {today.Format(time.DateOnly)}})
			require.Contains(t, page, `data-flash-kind="success"`, step)
		}
		_, page = c.tell(path+"/edit", form("1"))
		require.Contains(t, page, "Only a draft can be changed")
		_, page = get(c, path+"/returns/new")
		require.Contains(t, page, "Apple")
		require.Contains(t, page, fmt.Sprintf(`<option value="%d" selected>`, first))
		require.Contains(t, page, fmt.Sprintf(`<option value="%d">`, second))
		_, page = get(c, "/delivery/orders?date_from=2031-01-08")
		require.NotContains(t, page, path+`"`)
		_, page = get(c, "/delivery/orders?date_from=2031-01-07&date_to=2031-01-07")
		require.Contains(t, page, path+`"`)
	})
}

// TestSavingADraftLosesNothing: neither what a colleague saved meanwhile, nor lines from
// before a warehouse was chosen per line.
func TestSavingADraftLosesNothing(t *testing.T) {
	onBothProfiles(t, func(t *testing.T, f *httpSuite, _ bool) {
		company, customer, _ := f.company("A")
		warehouse := f.warehouse(company, "W1")
		f.warehouse(company, "W2")
		apple, pear := f.product(company, "Apple"), f.product(company, "Pear")
		user, c := f.everything("clerk", company)
		f.exec(`INSERT INTO inventory_balances(warehouse_id,product_id,qty,avg_cost) VALUES($1,$2,100,5),($1,$3,1,5)`, warehouse, apple, pear)
		order := func(status string) int64 {
			return f.id(`INSERT INTO sales_orders(doc_number,company_id,customer_id,order_date,status,created_by) VALUES('SO-'||$5||$1,$2,$3,'2031-01-05',$1::sales_order_status,$4) RETURNING id`, status, company, customer, user, f.suffix)
		}
		line := func(order, product int64, warehouse any) int64 {
			return f.id(`INSERT INTO sales_order_lines(sales_order_id,product_id,quantity,uom,unit_price,line_total,line_order,fulfillment_warehouse_id) VALUES($1,$2,10,'PCS',7,70,1,$3) RETURNING id`, order, product, warehouse)
		}
		confirmed := order("CONFIRMED")
		apples, pears := line(confirmed, apple, warehouse), line(confirmed, pear, nil)
		draft := f.id(`INSERT INTO delivery_orders(doc_number,company_id,sales_order_id,warehouse_id,customer_id,delivery_date,status,created_by) VALUES($1,$2,$3,$4,$5,'2031-01-06','DRAFT',$6) RETURNING id`, "DO-"+f.suffix, company, confirmed, warehouse, customer, user)
		f.exec(`INSERT INTO delivery_order_lines(delivery_order_id,sales_order_line_id,product_id,quantity_to_deliver,uom,unit_price,line_order) VALUES($1,$2,$3,3.3333,'PCS',7,0),($1,$4,$5,2,'PCS',7,1)`, draft, apples, apple, pears, pear)
		state := func() string {
			return f.text(`SELECT COALESCE(d.driver_name,'-')||' '||(SELECT STRING_AGG(TRIM_SCALE(l.quantity_to_deliver)::text,',' ORDER BY l.product_id) FROM delivery_order_lines l WHERE l.delivery_order_id=d.id) FROM delivery_orders d WHERE d.id=$1`, draft)
		}
		path := fmt.Sprintf("/delivery/orders/%d", draft)
		open := func() url.Values {
			page := c.do(http.MethodGet, path+"/edit", nil, nil).Body.String()
			form := url.Values{}
			for _, input := range regexp.MustCompile(`<input[^>]* name="([^"]+)"[^>]* value="([^"]*)"`).FindAllStringSubmatch(page, -1) {
				form.Add(input[1], strings.ReplaceAll(input[2], "&#43;", "+"))
			}
			require.Equal(t, []string{"3.3333", "2"}, form["quantity[]"], "every line of the draft")
			return form
		}
		anna, bert := open(), open()
		bert["quantity[]"][0] = "8"
		_, page := c.tell(path+"/edit", bert)
		require.Contains(t, page, "Delivery order saved")
		require.Equal(t, "- 8,2", state(), "a line without a warehouse stays")
		anna.Set("driver_name", "Budi")
		for range 2 {
			code, page := c.tell(path+"/edit", anna)
			require.Equal(t, http.StatusUnprocessableEntity, code)
			require.Contains(t, page, "was changed after you opened this page")
			require.Contains(t, page, `value="Budi"`)
			require.Equal(t, "- 8,2", state())
		}
		// Two that opened the same page and save at once: one of them.
		f.exec(`UPDATE delivery_order_lines SET quantity_to_deliver=3.3333 WHERE delivery_order_id=$1 AND product_id=$2`, draft, apple)
		form := open()
		saved := make(chan int, 6)
		var wg sync.WaitGroup
		for range cap(saved) {
			mine := maps.Clone(form) // the client writes its token into it
			wg.Go(func() { saved <- c.do(http.MethodPost, path+"/edit", mine, nil).Code })
		}
		wg.Wait()
		close(saved)
		won := 0
		for code := range saved {
			if code == http.StatusSeeOther {
				won++
			}
		}
		require.Equal(t, 1, won)
		for range 6 {
			c.do(http.MethodGet, "/profile", nil, nil)
		}
		// What leaves is what the page showed.
		confirm := url.Values{"seen": {form.Get("seen")}}
		_, page = c.tell(path+"/confirm", confirm)
		require.Contains(t, page, "Check it and confirm again")
		shown := regexp.MustCompile(`name="seen" value="([^"]+)"`).FindStringSubmatch(c.do(http.MethodGet, path, nil, nil).Body.String())
		require.NotNil(t, shown)
		confirm.Set("seen", strings.ReplaceAll(shown[1], "&#43;", "+"))
		_, page = c.tell(path+"/confirm", confirm)
		require.Regexp(t, `Pear\d*: The warehouse does not have enough stock`, page)

		// Why an order cannot be delivered, and with what.
		get := func(path string) string { return c.do(http.MethodGet, path, nil, nil).Body.String() }
		form = url.Values{"sales_order_id": {fmt.Sprint(confirmed)}, "warehouse_id": {fmt.Sprint(warehouse)}, "delivery_date": {"2031-01-06"}, "so_line_id[]": {fmt.Sprint(apples)}, "product_id[]": {fmt.Sprint(apple)}, "quantity[]": {"50"}}
		_, page = c.tell("/delivery/orders", form)
		require.Regexp(t, `Apple\d*: A quantity is more than what is left`, page)
		form.Set("quantity[]", "0.00001")
		_, page = c.tell("/delivery/orders", form)
		require.Contains(t, page, "has to be more than zero")
		form.Del("sales_order_id")
		_, page = c.tell("/delivery/orders", form)
		require.Contains(t, page, "The sales order was not found in this company")
		old := order("PROCESSING")
		line(old, apple, nil)
		require.Contains(t, get(fmt.Sprintf("/delivery/orders/new?sales_order_id=%d", old)), "have no warehouse")
		require.Contains(t, get(fmt.Sprintf("/delivery/orders/new?sales_order_id=%d", old)), "Cancel the order and enter it again")
		require.Contains(t, get(fmt.Sprintf("/delivery/orders/new?sales_order_id=%d", confirmed)), "Enter a new order for the rest", "the other line has a warehouse")
		_, page = c.tell(fmt.Sprintf("/sales/orders/%d/cancel", confirmed), url.Values{"reason": {"Entered by mistake"}})
		require.Contains(t, page, "This order has delivery orders")
		for _, status := range []string{"DRAFT", "COMPLETED", "CANCELLED"} {
			other := order(status)
			line(other, apple, warehouse)
			page = get(fmt.Sprintf("/delivery/orders/new?sales_order_id=%d", other))
			require.Contains(t, page, "Only a sales order that is confirmed", status)
			require.NotContains(t, page, `name="quantity[]"`, status)
		}
		require.Equal(t, http.StatusBadRequest, c.do(http.MethodGet, "/delivery/orders/new?q=%00", nil, nil).Code)
		require.Equal(t, http.StatusBadRequest, c.do(http.MethodPost, "/auth/login", url.Values{"email": {"a\x00b@example.com"}, "password": {"x"}}, nil).Code)
		require.NotContains(t, get("/delivery/orders/new"), "Only the 100 oldest")
		f.exec(`WITH o AS (INSERT INTO sales_orders(doc_number,company_id,customer_id,order_date,status,created_by) SELECT 'MANY-'||$1||n,$2,$3,'2031-01-06','CONFIRMED',$4 FROM GENERATE_SERIES(1,100) n RETURNING id)
			INSERT INTO sales_order_lines(sales_order_id,product_id,quantity,uom,unit_price,line_total,line_order,fulfillment_warehouse_id) SELECT id,$5,1,'PCS',1,1,1,$6 FROM o`, f.suffix, company, customer, user, apple, warehouse)
		require.Contains(t, get("/delivery/orders/new"), "Only the 100 oldest")
		f.exec(`INSERT INTO delivery_orders(doc_number,company_id,sales_order_id,warehouse_id,customer_id,delivery_date,status,created_by) SELECT 'MANY-'||$1||n,$2,$3,$4,$5,'2031-02-01','CANCELLED',$6 FROM GENERATE_SERIES(1,30) n`, f.suffix, company, confirmed, warehouse, customer, user)
		require.Contains(t, get("/delivery/orders?date_from=2031-02-01&date_to=2031-02-01"), "?page=2&date_from=2031-02-01&date_to=2031-02-01")
	})
}
