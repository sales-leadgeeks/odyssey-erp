//go:build integration

package main

import (
	"fmt"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// ordered makes a delivery order through its form, for one line of a sales order each, and confirms it.
func (f *httpSuite) ordered(c *sweepClient, company, customer, warehouse int64, quantity int, products ...int64) int64 {
	f.t.Helper()
	order := f.id(`INSERT INTO sales_orders(doc_number,company_id,customer_id,order_date,status,created_by) SELECT 'SO-'||nextval('sales_orders_id_seq')||$1,$2,$3,CURRENT_DATE,'CONFIRMED',MAX(id) FROM users RETURNING id`, f.suffix, company, customer)
	form := url.Values{"sales_order_id": {fmt.Sprint(order)}, "warehouse_id": {fmt.Sprint(warehouse)}, "delivery_date": {time.Now().Format(time.DateOnly)}}
	for i, product := range products {
		line := f.id(`INSERT INTO sales_order_lines(sales_order_id,product_id,quantity,uom,unit_price,line_total,line_order,fulfillment_warehouse_id) VALUES($1,$2,$3::int,'PCS',7,7*$3::int,$4,$5) RETURNING id`, order, product, quantity, i+1, warehouse)
		for name, value := range map[string]string{"so_line_id[]": fmt.Sprint(line), "product_id[]": fmt.Sprint(product), "quantity[]": fmt.Sprint(quantity), "line_notes[]": ""} {
			form.Add(name, value)
		}
	}
	_, said := c.tell("/delivery/orders", form)
	delivery := f.id(`SELECT COALESCE(MAX(id),0) FROM delivery_orders WHERE sales_order_id=$1`, order)
	require.NotZero(f.t, delivery, messages(said))
	_, said = c.tell(fmt.Sprintf("/delivery/orders/%d/confirm", delivery), nil)
	require.Equal(f.t, "CONFIRMED", f.text(`SELECT status::text FROM delivery_orders WHERE id=$1`, delivery), messages(said))
	return delivery
}

// TestGoodsOfASaleAreCostOfSales: what somebody buys is no loss of stock, whether it leaves with a delivery order or over
// the counter, and what comes back leaves the account in which the sale has put it.
func TestGoodsOfASaleAreCostOfSales(t *testing.T) {
	f := newTillSuite(t)
	customer := f.id(`INSERT INTO customers(code,name,company_id,country,created_by) SELECT $1,'Customer',$2,'ID',MAX(id) FROM users RETURNING id`, "K"+f.suffix, f.company)
	_, c := f.everything("clerk", f.company)
	accounts := map[string]int64{}
	for name, keys := range map[string][][2]string{"stock": {{"INVENTORY", "inventory.adjustment.inventory"}}, "loss": {{"INVENTORY", "inventory.adjustment.loss"}, {"INVENTORY", "inventory.adjustment.gain"}}, "cost": {{"AR", "ar.return.cogs"}}} {
		accounts[name] = f.id(`INSERT INTO accounts(code,name,type) VALUES($1,$2,'EXPENSE') RETURNING id`, name+f.suffix[8:], name)
		for _, key := range keys {
			f.exec(`INSERT INTO account_mappings(module,key,account_id,company_id) VALUES($1,$2,$3,$4)`, key[0], key[1], accounts[name], f.company)
		}
	}
	books := func() string {
		return f.text(`SELECT STRING_AGG(TRIM_SCALE(COALESCE((SELECT SUM(l.debit-l.credit) FROM journal_lines l WHERE l.account_id=a.id),0))::text,' ' ORDER BY a.at) FROM UNNEST($1::bigint[]) WITH ORDINALITY a(id,at)`, []int64{accounts["stock"], accounts["cost"], accounts["loss"]})
	}
	// a costs 40 each. Somebody cancels before it leaves.
	delivery := f.ordered(c, f.company, customer, f.warehouse, 2, f.a)
	require.Equal(t, "-80 80 0", books())
	c.tell(fmt.Sprintf("/delivery/orders/%d/cancel", delivery), url.Values{"cancellation_reason": {"The customer has changed their mind"}})
	require.Equal(t, "CANCELLED", f.text(`SELECT status::text FROM delivery_orders WHERE id=$1`, delivery))
	require.Equal(t, "0 0 0", books())

	// Another one arrives, and a part of it comes back.
	delivery = f.ordered(c, f.company, customer, f.warehouse, 3, f.a)
	path := fmt.Sprintf("/delivery/orders/%d", delivery)
	for _, step := range []string{"ship", "complete"} {
		c.tell(path+"/"+step, url.Values{"delivered_at": {time.Now().Format(time.DateOnly)}})
	}
	line := f.id(`SELECT id FROM delivery_order_lines WHERE delivery_order_id=$1`, delivery)
	_, said := c.tell(path+"/returns", url.Values{"return_date": {time.Now().Format(time.DateOnly)}, "delivery_order_line_id[]": {fmt.Sprint(line)}, "product_id[]": {fmt.Sprint(f.a)}, "quantity[]": {"1"}, "restock_warehouse_id[]": {fmt.Sprint(f.warehouse)}, "reason": {"broken"}})
	c.tell(fmt.Sprintf("/delivery/orders/returns/%d/confirm", f.id(`SELECT COALESCE(MAX(id),0) FROM return_delivery_orders`)), nil)
	require.Equal(t, "-80 80 0", books(), messages(said))

	// Over the counter, and refunded.
	session := f.open(f.cashier, f.terminal, "0")
	sale := f.sell(f.cashier, session, f.line(f.a, 1))
	f.did(f.cashier, fmt.Sprintf("/tickets/%d/payments", sale), pay("CASH", 11150, "k"))
	require.Equal(t, "-120 120 0", books())
	f.did(f.manager, fmt.Sprintf("/tickets/%d/refund", sale), `{"reason":"broken"}`)
	require.Equal(t, "-80 80 0", books())

	// Without an account for it the sale goes on as before, and what comes back later leaves that account, whatever has
	// been chosen since.
	f.exec(`UPDATE account_mappings SET key='aside.'||key WHERE key='ar.return.cogs'`)
	t.Cleanup(func() { f.exec(`UPDATE account_mappings SET key='ar.return.cogs' WHERE key='aside.ar.return.cogs'`) })
	delivery = f.ordered(c, f.company, customer, f.warehouse, 2, f.a)
	require.Equal(t, "-160 80 80", books())
	f.exec(`UPDATE account_mappings SET key='ar.return.cogs' WHERE key='aside.ar.return.cogs'`)
	c.tell(fmt.Sprintf("/delivery/orders/%d/cancel", delivery), url.Values{"cancellation_reason": {"The customer has changed their mind"}})
	require.Equal(t, "-80 80 0", books())
}
