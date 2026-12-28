//go:build integration

package main

import (
	"fmt"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/delivery/orders"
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

// TestAReturnLeavesTheAccountOfItsSale: whatever account a company chooses, or does not, a sale and its return cancel out,
// and so do a return and its cancellation.
func TestAReturnLeavesTheAccountOfItsSale(t *testing.T) {
	f := newTillSuite(t)
	customer := f.id(`INSERT INTO customers(code,name,company_id,country,created_by) SELECT $1,'Customer',$2,'ID',MAX(id) FROM users RETURNING id`, "K"+f.suffix, f.company)
	_, c := f.everything("clerk", f.company)
	account := func(name string) int64 {
		return f.id(`INSERT INTO accounts(code,name,type) VALUES($1,$1,'EXPENSE') RETURNING id`, name+f.suffix[8:])
	}
	cost, other, loss := account("cost"), account("other"), account("loss")
	for _, key := range []string{"loss", "gain"} {
		f.exec(`INSERT INTO account_mappings(module,key,account_id,company_id) VALUES('INVENTORY',$1,$2,$3)`, "inventory.adjustment."+key, loss, f.company)
	}
	f.exec(`UPDATE account_mappings SET key='aside.'||key WHERE key='ar.return.cogs'`) // the one for all companies
	t.Cleanup(func() { f.exec(`UPDATE account_mappings SET key='ar.return.cogs' WHERE key='aside.ar.return.cogs'`) })
	choose := func(account int64) {
		f.exec(`DELETE FROM account_mappings WHERE key='ar.return.cogs' AND company_id=$1`, f.company)
		if account > 0 {
			f.exec(`INSERT INTO account_mappings(module,key,account_id,company_id) VALUES('AR','ar.return.cogs',$1,$2)`, account, f.company)
		}
	}
	books := func() string {
		return f.text(`SELECT STRING_AGG(TRIM_SCALE(COALESCE((SELECT SUM(l.debit-l.credit) FROM journal_lines l WHERE l.account_id=a.id),0))::text,' ' ORDER BY a.at) FROM UNNEST($1::bigint[]) WITH ORDINALITY a(id,at)`, []int64{cost, other, loss})
	}
	sold := func(quantity int) int64 {
		delivery := f.ordered(c, f.company, customer, f.warehouse, quantity, f.a) // 40 each
		for _, step := range []string{"ship", "complete"} {
			c.tell(fmt.Sprintf("/delivery/orders/%d/%s", delivery, step), url.Values{"delivered_at": {time.Now().Format(time.DateOnly)}})
		}
		return delivery
	}
	returned := func(delivery int64, quantity int) string {
		t.Helper()
		line := f.id(`SELECT id FROM delivery_order_lines WHERE delivery_order_id=$1`, delivery)
		c.tell(fmt.Sprintf("/delivery/orders/%d/returns", delivery), url.Values{"return_date": {time.Now().Format(time.DateOnly)}, "delivery_order_line_id[]": {fmt.Sprint(line)}, "product_id[]": {fmt.Sprint(f.a)}, "quantity[]": {fmt.Sprint(quantity)}, "restock_warehouse_id[]": {fmt.Sprint(f.warehouse)}, "reason": {"broken"}})
		path := fmt.Sprintf("/delivery/orders/returns/%d", f.id(`SELECT MAX(id) FROM return_delivery_orders WHERE original_delivery_order_id=$1`, delivery))
		_, said := c.tell(path+"/confirm", nil)
		require.Equal(t, "CONFIRMED", f.text(`SELECT status::text FROM return_delivery_orders ORDER BY id DESC LIMIT 1`), messages(said))
		return path
	}

	// Without an account the return is not refused, and comes out of the loss of stock like its sale.
	delivery := sold(4)
	require.Equal(t, "0 0 160", books())
	returned(delivery, 2)
	require.Equal(t, "0 0 80", books())
	// As after an upgrade: sold when nobody had chosen one, returned when somebody has.
	choose(cost)
	path := returned(delivery, 2)
	require.Equal(t, "0 0 0", books())
	// The return was a mistake: the goods are sold again, where they were.
	c.tell(path+"/cancel", url.Values{"reason": {"a mistake"}})
	require.Equal(t, "CANCELLED", f.text(`SELECT status::text FROM return_delivery_orders ORDER BY id DESC LIMIT 1`))
	require.Equal(t, "0 0 80", books())

	// Another account is chosen between a sale and its return.
	delivery = sold(1)
	require.Equal(t, "40 0 80", books())
	choose(other)
	returned(delivery, 1)
	require.Equal(t, "0 0 80", books())
	sold(1)
	require.Equal(t, "0 40 80", books())

	// Releases before 34ca8a8 took a return from the account that was chosen then, not from that of the sale. Cancelled now, it
	// goes back to where it came from.
	choose(cost)
	delivery = sold(2)
	require.Equal(t, "80 40 80", books())
	path = returned(delivery, 2)
	f.exec(`UPDATE journal_lines SET account_id=$1 WHERE account_id=$2 AND credit>0 AND je_id=(SELECT MAX(je_id) FROM source_links WHERE module='SALES.RETURN_INVENTORY')`, other, cost)
	require.Equal(t, "80 -40 80", books())
	c.tell(path+"/cancel", url.Values{"reason": {"a mistake"}})
	require.Equal(t, "80 40 80", books())
	choose(other)

	// An account that is not active any more counts as none, and the page of the accounts says so.
	f.exec(`UPDATE accounts SET is_active=FALSE WHERE id=$1`, other)
	sold(1)
	require.Equal(t, "80 40 120", books())
	page := c.do(http.MethodGet, "/accounting/account-mappings?own=1", nil, nil).Body.String()
	require.Contains(t, page, `id="AR:ar.return.cogs-missing">Akun yang dipilih tidak aktif lagi, jadi dianggap kosong / The chosen account is not active any more, so it counts as empty`)
}

// TestDeliveriesLeaveTogether: several of them ship in one transaction, or none does. One that never got to its customer is
// where it was before it left, and goods that were put on hold after they were packed do not leave.
func TestDeliveriesLeaveTogether(t *testing.T) {
	f := newHTTPSuiteFor(t, "full")
	company, customer, _ := f.company("A")
	user, c := f.everything("clerk", company)
	warehouse, bolts, nuts := f.warehouse(company, "W"), f.product(company, "BOLT"), f.product(company, "NUT")
	f.exec(`INSERT INTO inventory_balances(warehouse_id,product_id,qty,avg_cost) VALUES($1,$2,10,5),($1,$3,10,5)`, warehouse, bolts, nuts)
	first, second := f.ordered(c, company, customer, warehouse, 2, bolts), f.ordered(c, company, customer, warehouse, 1, nuts)
	status := func() string {
		return f.text(`SELECT STRING_AGG(status::text,' ' ORDER BY id) FROM delivery_orders WHERE company_id=$1`, company)
	}
	service := orders.NewService(orders.NewRepository(f.pool))
	together := func(ids ...int64) error {
		return pgx.BeginFunc(t.Context(), f.pool, func(tx pgx.Tx) error {
			for _, id := range ids {
				if _, err := service.In(tx).MarkInTransit(t.Context(), id, company, orders.MarkInTransitRequest{UpdatedBy: user}); err != nil {
					return err
				}
			}
			return nil
		})
	}
	require.ErrorIs(t, together(first, second, second+1), orders.ErrNotFound)
	require.Equal(t, "CONFIRMED CONFIRMED", status())
	require.NoError(t, together(first, second))
	require.Equal(t, "IN_TRANSIT IN_TRANSIT", status())
	require.ErrorIs(t, service.ComeBack(t.Context(), first, company+1, "x"), orders.ErrNotFound)
	require.NoError(t, service.ComeBack(t.Context(), first, company, "nobody was there"))
	require.ErrorIs(t, service.ComeBack(t.Context(), first, company, "again"), orders.ErrStatusChanged)
	require.Equal(t, "CONFIRMED IN_TRANSIT", status())

	path := fmt.Sprintf("/delivery/orders/%d", first)
	hold := f.id(`INSERT INTO qms_holds(company_id,reference_module,reference_id,product_id,warehouse_id,reason,status,created_by) VALUES($1,'MANUAL',1,$2,$3,'rust','ACTIVE',$4) RETURNING id`, company, bolts, warehouse, user)
	_, said := c.tell(path+"/ship", nil)
	require.Contains(t, messages(said), "rust")
	require.Equal(t, "CONFIRMED IN_TRANSIT", status())
	f.exec(`UPDATE qms_holds SET status='RELEASED' WHERE id=$1`, hold)
	c.tell(path+"/ship", nil)
	require.Equal(t, "IN_TRANSIT IN_TRANSIT", status())
}
