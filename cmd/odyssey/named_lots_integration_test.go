//go:build integration

package main

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/inventory"
)

// TestADeliverySaysWhichLotsLeft: a draft proposes lots, confirming assumes them, and the warehouse names the right ones.
func TestADeliverySaysWhichLotsLeft(t *testing.T) {
	l := newLots(t)
	user, c := l.everything("driver", l.company)
	customer := l.id(`SELECT id FROM customers WHERE company_id=$1 ORDER BY id LIMIT 1`, l.company)
	l.exec(`UPDATE products SET name='Yogurt' WHERE id=$1`, l.product)
	l.receive(l.warehouse, "OLD", -2, 2, 100)
	l.receive(l.warehouse, "SOON", 3, 4, 100)
	l.receive(l.warehouse, "LATE", 90, 10, 100)
	order := l.id(`INSERT INTO sales_orders(doc_number,company_id,customer_id,order_date,status,created_by) VALUES('SO-'||$1,$2,$3,CURRENT_DATE,'CONFIRMED',$4) RETURNING id`, l.suffix, l.company, customer, user)
	line := l.id(`INSERT INTO sales_order_lines(sales_order_id,product_id,quantity,uom,unit_price,line_total,line_order,fulfillment_warehouse_id) VALUES($1,$2,6,'PCS',5,30,1,$3) RETURNING id`, order, l.product, l.warehouse)
	c.do(http.MethodPost, "/delivery/orders", url.Values{"sales_order_id": {fmt.Sprint(order)}, "warehouse_id": {fmt.Sprint(l.warehouse)}, "delivery_date": {time.Now().Format(time.DateOnly)}, "so_line_id[]": {fmt.Sprint(line)}, "product_id[]": {fmt.Sprint(l.product)}, "quantity[]": {"6"}}, nil)
	path := fmt.Sprintf("/delivery/orders/%d", l.id(`SELECT id FROM delivery_orders WHERE sales_order_id=$1`, order))
	show := func(who *sweepClient, path string) string {
		w := who.do(http.MethodGet, path, nil, nil)
		require.Equal(t, http.StatusOK, w.Code, path)
		return w.Body.String()
	}
	page := show(c, path)
	require.Contains(t, page[strings.Index(page, "Goods to deliver"):strings.Index(page, "what expires first goes first")], "Yogurt", "the table of the goods")
	require.Contains(t, page, "what expires first goes first")
	require.Contains(t, page, "SOON")
	require.Contains(t, page, "LATE")
	require.NotContains(t, page, "OLD", "what has expired goes last")
	require.NotContains(t, page, "expiry date. Check")

	c.do(http.MethodPost, path+"/confirm", nil, nil)
	code := l.text(`SELECT code FROM inventory_tx WHERE ref_module='DELIVERY' AND warehouse_id=$1`, l.warehouse)
	movement := l.id(`SELECT id FROM inventory_tx WHERE code=$1`, code)
	taken := func() string {
		return l.text(`SELECT STRING_AGG(COALESCE(o.lot_number,'-')||' '||(-x.qty)::float8||CASE WHEN x.lot_assumed THEN '?' ELSE '' END,', ' ORDER BY x.id) FROM inventory_tx_lines x LEFT JOIN inventory_lots o ON o.id=x.lot_id WHERE x.tx_id=$1`, movement)
	}
	require.Equal(t, "SOON 4?, LATE 2?", taken())
	named := fmt.Sprintf("/inventory/lots/movements/%d", movement)
	page = show(c, path)
	require.Contains(t, page, fmt.Sprintf(`href="%s?back=%s"`, named, "%2fdelivery%2forders%2f"+path[len("/delivery/orders/"):]))
	require.Contains(t, page, "Assumed")

	// What really left: the two old ones, one of SOON, and the rest of LATE.
	lot := func(number string) string {
		return fmt.Sprint(l.id(`SELECT id FROM inventory_lots WHERE lot_number=$1 AND warehouse_id=$2`, number, l.warehouse))
	}
	form := func(quantities ...string) url.Values {
		return url.Values{"lot_id": {lot("OLD"), lot("SOON"), lot("LATE")}, "lot_qty": quantities, "back": {path}}
	}
	page = show(c, named+"?back="+url.QueryEscape(path))
	require.Contains(t, page, `name="lot_qty"`)
	require.Contains(t, page, `value="4"`)
	stock := l.text(`SELECT qty||' '||avg_cost FROM inventory_balances WHERE product_id=$1`, l.product)
	refused := func(text string, form url.Values) {
		t.Helper()
		w := c.do(http.MethodPost, named, form, nil)
		require.Equal(t, http.StatusBadRequest, w.Code)
		require.Contains(t, w.Body.String(), text)
		require.Equal(t, "SOON 4?, LATE 2?", taken())
		require.Equal(t, "OLD 2?, LATE 8?; 10", l.lots(l.warehouse))
	}
	refused("holds less than that", form("3", "1", "2"))
	refused("add up to more than what left", form("2", "4", "1"))
	refused("must be a number", form("x", "", ""))
	refused("would hold more than the stock", form("", "", "")) // 16 in lots, and 10 there
	w := c.do(http.MethodPost, named, form("2", "1", "3"), nil)
	require.Equal(t, http.StatusSeeOther, w.Code, w.Body.String())
	require.Equal(t, path, w.Header().Get("Location"), "back to the delivery")
	require.Equal(t, "OLD 2, SOON 1, LATE 3", taken())
	require.Equal(t, "SOON 3, LATE 7?; 10", l.lots(l.warehouse))
	require.Equal(t, stock, l.text(`SELECT qty||' '||avg_cost FROM inventory_balances WHERE product_id=$1`, l.product))
	page = show(c, path)
	require.Contains(t, page, "A lot was past its expiry date on that day")
	require.NotContains(t, page, "Assumed</span>")
	require.Equal(t, "1", l.text(`SELECT COUNT(*)::text FROM audit_logs WHERE action='name_lots' AND entity_id=$1::text`, fmt.Sprint(movement)))

	// Others: another company, and somebody who may only look.
	other, _, _ := l.httpSuite.company("B")
	_, stranger := l.everything("stranger", other)
	require.Equal(t, http.StatusNotFound, stranger.do(http.MethodGet, named, nil, nil).Code)
	require.Equal(t, http.StatusNotFound, stranger.do(http.MethodPost, named, form("1", "1", "1"), nil).Code)
	l.httpSuite.user("looker", l.company, "inventory.view", "delivery.order.view")
	looker := l.signIn("looker")
	require.NotContains(t, show(looker, named), `name="lot_qty"`)
	require.NotContains(t, show(looker, path), named)
	require.Equal(t, http.StatusForbidden, looker.do(http.MethodPost, named, form("1", "1", "1"), nil).Code)

	// Once goods have come back to their lots, the movement stays as it is.
	l.stockBack(code, 1)
	require.Contains(t, c.do(http.MethodPost, named, form("1", "2", "3"), nil).Body.String(), "have come back to their lots")
	require.Equal(t, "OLD 2, SOON 1, LATE 3", taken())
}

// TestGoodsComeBackWhileSomebodyNamesTheirLots, into another warehouse, whose stock nobody else holds: whoever is first
// decides, and the other one knows it.
func TestGoodsComeBackWhileSomebodyNamesTheirLots(t *testing.T) {
	for _, first := range []string{"the return", "the naming"} {
		t.Run(first, func(t *testing.T) {
			l := newLots(t)
			shop := l.httpSuite.warehouse(l.company, "S")
			l.receive(l.warehouse, "A", 10, 10, 100)
			l.receive(l.warehouse, "B", 20, 10, 100)
			l.move(inventory.AdjustmentInput{Code: "SALE", Qty: -5, RefModule: "DELIVERY"})
			movement := l.id(`SELECT id FROM inventory_tx WHERE code=$1`, "SALE"+l.suffix)
			back := []inventory.AdjustmentInput{{Code: "BACK" + l.suffix, CostOf: "SALE" + l.suffix, WarehouseID: shop, ProductID: l.product, Qty: 5, ActorID: l.keeper, RefModule: "RETURN_DELIVERY"}}
			lots := inventory.NewRepository(l.pool)
			name := func() error {
				return lots.NameLots(context.Background(), l.company, l.keeper, movement, map[int64]float64{l.id(`SELECT id FROM inventory_lots WHERE lot_number='B' AND warehouse_id=$1`, l.warehouse): 5}, nil)
			}
			waits := func() {
				require.Eventually(t, func() bool {
					return l.id(`SELECT COUNT(*) FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock'`) > 0
				}, 5*time.Second, 5*time.Millisecond)
			}
			tx, err := l.pool.Begin(t.Context())
			require.NoError(t, err)
			defer func() { _ = tx.Rollback(context.Background()) }()
			done := make(chan error, 1)
			if first == "the return" {
				_, err = l.stock.PostAdjustmentsTx(t.Context(), tx, back)
				require.NoError(t, err)
				go func() { done <- name() }()
				waits()
				require.NoError(t, tx.Commit(t.Context()))
				require.ErrorIs(t, <-done, inventory.ErrCameBack)
				require.Equal(t, "A -5? and back A 5?", l.lines("SALE")+" and back "+l.lines("BACK"))
				return
			}
			// Somebody else holds the movement, as naming does, and lets go once the lots are written.
			_, err = tx.Exec(t.Context(), `SELECT 1 FROM inventory_tx WHERE id=$1 FOR UPDATE`, movement)
			require.NoError(t, err)
			go func() {
				_, err := l.stock.PostAdjustments(context.Background(), back)
				done <- err
			}()
			waits()
			_, err = tx.Exec(t.Context(), `UPDATE inventory_tx_lines SET lot_id=(SELECT id FROM inventory_lots WHERE lot_number='B' AND warehouse_id=$2),lot_assumed=FALSE WHERE tx_id=$1`, movement, l.warehouse)
			require.NoError(t, err)
			require.NoError(t, tx.Commit(t.Context()))
			require.NoError(t, <-done)
			require.Equal(t, "B -5 and back B 5", l.lines("SALE")+" and back "+l.lines("BACK"))
		})
	}
}

// stockBack brings goods of a movement back.
func (l *lotSuite) stockBack(code string, qty float64) {
	l.t.Helper()
	_, err := l.stock.PostAdjustment(l.t.Context(), inventory.AdjustmentInput{Code: "BACK-" + code, CostOf: code, WarehouseID: l.warehouse, ProductID: l.product, Qty: qty, ActorID: l.keeper})
	require.NoError(l.t, err)
}

// TestATicketSaysWhichPieceWasSold: with its serial number, scanned after the sale.
func TestATicketSaysWhichPieceWasSold(t *testing.T) {
	f := newTillSuite(t)
	f.exec(`UPDATE products SET track_serial=TRUE,track_batch=FALSE,name='Telepon' WHERE id=$1`, f.b)
	for _, number := range []string{"SN-1", "SN-2", "SN-3"} {
		f.exec(`INSERT INTO inventory_serials(product_id,warehouse_id,serial_number,status) VALUES($1,$2,$3::text||$4,'IN_STOCK')`, f.b, f.warehouse, number, f.suffix)
	}
	ticket := f.sell(f.cashier, f.open(f.cashier, f.terminal, "0"), f.line(f.b, 2))
	f.did(f.cashier, fmt.Sprintf("/tickets/%d/payments", ticket), pay("CASH", 1000, "n1"))
	require.Equal(t, "COMPLETED 10", f.status(ticket))
	page := fmt.Sprintf("/pos/history/tickets/%d", ticket)
	_, manager := f.everything("boss", f.company)
	body := manager.do(http.MethodGet, page, nil, nil).Body.String()
	require.Contains(t, body, "0/2")
	movement := f.id(`SELECT id FROM inventory_tx WHERE code LIKE 'POS-SALE-'||$1||'-%'`, fmt.Sprint(ticket))
	named := fmt.Sprintf("/inventory/lots/movements/%d", movement)
	require.Contains(t, body, named)
	scan := func(numbers string) (int, string) {
		w := manager.do(http.MethodPost, named, url.Values{"numbers": {numbers}, "back": {"https://evil.test"}}, nil)
		return w.Code, w.Body.String() + w.Header().Get("Location")
	}
	code, body := scan("SN-1" + f.suffix + "\nSN-9")
	require.Equal(t, http.StatusBadRequest, code)
	require.Contains(t, body, "Not in stock: SN-9")
	code, body = scan("SN-1" + f.suffix + " SN-2" + f.suffix + "\r\nSN-3" + f.suffix)
	require.Equal(t, http.StatusBadRequest, code)
	require.Contains(t, body, "More serial numbers than pieces")
	code, body = scan("SN-1" + f.suffix + "\r\nSN-3" + f.suffix + "\r\n")
	require.Equal(t, http.StatusSeeOther, code, body)
	require.Contains(t, body, named, "and not to another site")
	require.Equal(t, "SN-1 SOLD, SN-2 IN_STOCK, SN-3 SOLD", f.text(`SELECT STRING_AGG(SUBSTR(serial_number,1,4)||' '||status,', ' ORDER BY serial_number) FROM inventory_serials WHERE product_id=$1`, f.b))
	body = manager.do(http.MethodGet, page, nil, nil).Body.String()
	require.Contains(t, body, "SN-3"+f.suffix)
	require.Contains(t, body, "2/2")
}
