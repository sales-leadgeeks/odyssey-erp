//go:build integration

package main

import (
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"testing"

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
		for _, step := range []string{"confirm", "ship", "complete"} {
			_, page = c.tell(path+"/"+step, nil)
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
