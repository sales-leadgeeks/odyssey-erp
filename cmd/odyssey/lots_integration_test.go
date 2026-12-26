//go:build integration

package main

import (
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/inventory"
	"github.com/odyssey-erp/odyssey-erp/internal/mrp"
	"github.com/odyssey-erp/odyssey-erp/internal/procurement"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// lotSuite has a warehouse with goods in lots, and moves them.
type lotSuite struct {
	*httpSuite
	company, keeper, warehouse, product int64
	c                                   *sweepClient
	stock                               *inventory.Service
}

func newLots(t *testing.T) *lotSuite {
	f := newHTTPSuiteFor(t, "v0.11-finance")
	l := &lotSuite{httpSuite: f, stock: inventory.NewService(inventory.NewRepository(f.pool), nil, nil, inventory.ServiceConfig{}, nil)}
	l.company, _, _ = f.company("A")
	l.warehouse, l.product = f.warehouse(l.company, "W"), f.product(l.company, "P")
	f.exec(`UPDATE products SET track_batch=TRUE WHERE id=$1`, l.product)
	l.keeper = f.user("keeper", l.company, "inventory.view", "inventory.edit")
	l.c = f.signIn("keeper")
	return l
}

func (l *lotSuite) receive(warehouse int64, lot string, days int, qty, cost float64) {
	l.t.Helper()
	expiry := shared.BusinessToday().AddDate(0, 0, days)
	_, err := l.stock.PostInbound(l.t.Context(), inventory.InboundInput{Code: "IN-" + lot + l.suffix, WarehouseID: warehouse, ProductID: l.product, Qty: qty, UnitCost: cost, ActorID: l.keeper, RefModule: "PROCUREMENT", LotNumber: lot, ExpiryDate: &expiry})
	require.NoError(l.t, err)
}

func (l *lotSuite) move(in inventory.AdjustmentInput) inventory.StockCardEntry {
	l.t.Helper()
	in.Code, in.ActorID = in.Code+l.suffix, l.keeper
	if in.CostOf != "" {
		in.CostOf += l.suffix
	}
	if in.ProductID == 0 {
		in.ProductID = l.product
	}
	if in.WarehouseID == 0 {
		in.WarehouseID = l.warehouse
	}
	entry, err := l.stock.PostAdjustment(l.t.Context(), in)
	require.NoError(l.t, err)
	return entry
}

// lots shows the lots of a warehouse, and what is in none.
func (l *lotSuite) lots(warehouse int64) string {
	return l.text(`SELECT COALESCE((SELECT STRING_AGG(lot_number||' '||qty_on_hand::float8||CASE WHEN estimated THEN '?' ELSE '' END,', ' ORDER BY expiry_date,id) FROM inventory_lots WHERE warehouse_id=$1 AND product_id=$2 AND qty_on_hand>0),'')
		||'; '||(SELECT qty::float8 FROM inventory_balances WHERE warehouse_id=$1 AND product_id=$2)`, warehouse, l.product)
}

// lines shows the lines of a movement.
func (l *lotSuite) lines(code string) string {
	return l.text(`SELECT STRING_AGG(COALESCE(o.lot_number,'-')||' '||l.qty::float8||CASE WHEN l.lot_assumed THEN '?' ELSE '' END,', ' ORDER BY l.id) FROM inventory_tx t JOIN inventory_tx_lines l ON l.tx_id=t.id LEFT JOIN inventory_lots o ON o.id=l.lot_id WHERE t.code=$1`, code+l.suffix)
}

// TestGoodsLeaveByLot: what leaves takes from lots, what comes back returns to them, and none of
// that changes quantities or costs.
func TestGoodsLeaveByLot(t *testing.T) {
	l := newLots(t)
	shop := l.httpSuite.warehouse(l.company, "S")
	l.receive(l.warehouse, "LATE", 100, 10, 100)
	l.receive(l.warehouse, "SOON", 10, 5, 200)
	l.receive(l.warehouse, "GONE", -1, 3, 100)
	l.move(inventory.AdjustmentInput{Code: "FOUND", Qty: 2, UnitCost: 120})
	require.Equal(t, "GONE 3, SOON 5, LATE 10; 20", l.lots(l.warehouse))

	// The same goods without lots, to compare costs with.
	plain := l.httpSuite.product(l.company, "Q")
	for i, cost := range []struct{ qty, cost float64 }{{10, 100}, {5, 200}, {3, 100}, {2, 120}} {
		l.move(inventory.AdjustmentInput{Code: fmt.Sprintf("PLAIN%d", i), ProductID: plain, Qty: cost.qty, UnitCost: cost.cost})
	}

	// First what is in no lot, then what expires first of what can be used.
	sale := l.move(inventory.AdjustmentInput{Code: "SALE", Qty: -8, RefModule: "DELIVERY"})
	require.Equal(t, "- -2?, SOON -5?, LATE -1?", l.lines("SALE"))
	require.Equal(t, "GONE 3?, LATE 9?; 12", l.lots(l.warehouse))
	same := l.move(inventory.AdjustmentInput{Code: "PLAINSALE", ProductID: plain, Qty: -8})
	require.Equal(t, "- -8", l.lines("PLAINSALE"), "one line without a lot, as before")
	require.InDelta(t, same.UnitCost, sale.UnitCost, 1e-9)

	// A part comes back, to another place; then all of the rest, and it is where it was.
	back := l.move(inventory.AdjustmentInput{Code: "BACK1", CostOf: "SALE", WarehouseID: shop, Qty: 4})
	l.move(inventory.AdjustmentInput{Code: "PLAINBACK1", ProductID: plain, CostOf: "PLAINSALE", WarehouseID: shop, Qty: 4})
	require.InDelta(t, sale.UnitCost, back.UnitCost, 1e-9, "at the cost at which it left")
	require.Equal(t, "- 2?, SOON 2?", l.lines("BACK1"))
	require.Equal(t, "SOON 2?; 4", l.lots(shop))
	require.Equal(t, l.text(`SELECT expiry_date||' '||received_at FROM inventory_lots WHERE product_id=$1 AND warehouse_id=$2 AND lot_number='SOON'`, l.product, l.warehouse),
		l.text(`SELECT expiry_date||' '||received_at FROM inventory_lots WHERE product_id=$1 AND warehouse_id=$2 AND lot_number='SOON'`, l.product, shop))
	l.move(inventory.AdjustmentInput{Code: "BACK2", CostOf: "SALE", Qty: 4})
	l.move(inventory.AdjustmentInput{Code: "PLAINBACK2", ProductID: plain, CostOf: "PLAINSALE", Qty: 4})
	require.Equal(t, "SOON 3?, LATE 1?", l.lines("BACK2"), "what is not back yet")
	require.Equal(t, "GONE 3?, SOON 3?, LATE 10?; 16", l.lots(l.warehouse))

	// A transfer takes its lots along.
	for _, product := range []int64{l.product, plain} {
		_, _, err := l.stock.PostTransfer(t.Context(), inventory.TransferInput{Code: fmt.Sprintf("MOVE%d", product), ProductID: product, Qty: 5, SrcWarehouse: l.warehouse, DstWarehouse: shop, ActorID: l.keeper})
		require.NoError(t, err)
	}
	require.Equal(t, "GONE 3?, LATE 8?; 11", l.lots(l.warehouse))
	require.Equal(t, "SOON 5?, LATE 2?; 9", l.lots(shop))
	_, _, err := l.stock.PostTransfer(t.Context(), inventory.TransferInput{Code: "NAMED" + l.suffix, ProductID: l.product, Qty: 1, SrcWarehouse: l.warehouse, DstWarehouse: shop, LotNumber: "GONE", ActorID: l.keeper})
	require.NoError(t, err)
	require.Equal(t, "GONE 1, SOON 5?, LATE 2?; 10", l.lots(shop))
	_, _, err = l.stock.PostTransfer(t.Context(), inventory.TransferInput{Code: "NAMEDPLAIN" + l.suffix, ProductID: plain, Qty: 1, SrcWarehouse: l.warehouse, DstWarehouse: shop, ActorID: l.keeper})
	require.NoError(t, err)

	// Two lots or none: the same stock at the same value, one movement and one row of the card.
	books := func(product int64) string {
		return l.text(`SELECT STRING_AGG(warehouse_id||':'||qty||'@'||avg_cost||'/'||(SELECT COUNT(*) FROM inventory_cards c WHERE c.product_id=b.product_id AND c.warehouse_id=b.warehouse_id),' ' ORDER BY warehouse_id) FROM inventory_balances b WHERE product_id=$1`, product)
	}
	require.Equal(t, books(plain), books(l.product))
	values, err := l.stock.GetFIFOValuation(t.Context(), l.company, 0)
	require.NoError(t, err)
	value := map[string]float64{}
	for _, v := range values {
		value[fmt.Sprint(v.ProductID, " ", v.WarehouseID)] = v.TotalValue
	}
	for _, place := range []int64{l.warehouse, shop} {
		require.InDelta(t, value[fmt.Sprint(plain, " ", place)], value[fmt.Sprint(l.product, " ", place)], 0.001)
	}

	// Expired goods leave when nothing else is there: whoever holds them is right.
	l.move(inventory.AdjustmentInput{Code: "ALL", Qty: -9})
	require.Equal(t, "GONE 1?; 1", l.lots(l.warehouse))

	// Many at once: the lots never hold more than the stock.
	l.receive(l.warehouse, "MANY", 50, 20, 100)
	var people sync.WaitGroup
	for i := range 8 {
		people.Go(func() {
			_, err := l.stock.PostAdjustment(t.Context(), inventory.AdjustmentInput{Code: fmt.Sprintf("RUSH%d%s", i, l.suffix), WarehouseID: l.warehouse, ProductID: l.product, Qty: -2, ActorID: l.keeper})
			assert.NoError(t, err)
		})
	}
	people.Wait()
	require.Equal(t, "GONE 1?, MANY 4?; 5", l.lots(l.warehouse))
}

// TestLotsAreCountedAndCorrected: people see the lots, write off expired ones by name, and say
// what is really there.
func TestLotsAreCountedAndCorrected(t *testing.T) {
	l := newLots(t)
	l.controlAccounts()
	l.receive(l.warehouse, "LATE", 100, 10, 100)
	l.receive(l.warehouse, "GONE", -1, 3, 100)
	other, _, _ := l.httpSuite.company("B")
	l.user("stranger", other, "inventory.view", "inventory.edit")
	l.user("reader", l.company, "inventory.view")
	stranger, reader := l.signIn("stranger"), l.signIn("reader")
	page := func(c *sweepClient, query string) string {
		answer := c.do(http.MethodGet, "/inventory/lots"+query, nil, nil)
		require.Equal(t, http.StatusOK, answer.Code)
		return answer.Body.String()
	}
	of := fmt.Sprintf("?product_id=%d", l.product)
	require.Contains(t, page(l.c, "?within=0"), "GONE")
	require.NotContains(t, page(l.c, "?within=0"), "LATE")
	require.Contains(t, page(l.c, "?search=late"), "LATE")
	require.Contains(t, page(l.c, of), "/count")
	require.NotContains(t, page(reader, of), "/count")
	require.NotContains(t, page(stranger, of), "GONE")
	require.Contains(t, l.c.do(http.MethodGet, "/inventory/dashboard", nil, nil).Body.String(), `href="/inventory/lots"`)

	// Expired goods are thrown away, by name.
	l.c.do(http.MethodPost, "/inventory/adjustments", url.Values{"warehouse_id": {fmt.Sprint(l.warehouse)}, "note": {"expired"}}, nil)
	document := l.id(`SELECT MAX(id) FROM inventory_adjustments WHERE warehouse_id=$1`, l.warehouse)
	path := fmt.Sprintf("/inventory/adjustments/%d", document)
	line := func(lot, qty string) string {
		_, body := l.c.tell(path+"/lines", url.Values{"product_id": {fmt.Sprint(l.product)}, "qty": {qty}, "lot_number": {lot}, "unit_cost": {"100"}, "expiry_date": {"2031-05-06"}})
		return body
	}
	l.c.quiet()
	require.Contains(t, line("GONE", "-4"), "holds less than that")
	require.Contains(t, line("NONE", "-1"), "holds less than that")
	require.Contains(t, line("GONE", "-3"), "Item ditambahkan")
	require.Contains(t, line("NEW", "2"), "Item ditambahkan")
	l.c.do(http.MethodPost, path+"/post", nil, nil)
	require.Equal(t, "LATE 10, NEW 2; 12", l.lots(l.warehouse))
	require.Equal(t, "2031-05-06", l.text(`SELECT expiry_date::text FROM inventory_lots WHERE lot_number='NEW' AND product_id=$1`, l.product))

	// Somebody counts: five of the late ones are gone, whatever the books assumed.
	l.move(inventory.AdjustmentInput{Code: "SALE", Qty: -5})
	require.Equal(t, "LATE 5?, NEW 2?; 7", l.lots(l.warehouse))
	late, fresh := l.id(`SELECT id FROM inventory_lots WHERE product_id=$1 AND lot_number='LATE'`, l.product), l.id(`SELECT id FROM inventory_lots WHERE product_id=$1 AND lot_number='NEW'`, l.product)
	count := func(c *sweepClient, lot int64, qty, expiry string) string {
		_, body := c.tell(fmt.Sprintf("/inventory/lots/%d/count", lot), url.Values{"qty": {qty}, "expiry_date": {expiry}, "product_id": {fmt.Sprint(l.product)}})
		return body
	}
	l.c.quiet()
	require.Contains(t, count(l.c, late, "6", ""), "more than the stock")
	require.Contains(t, count(l.c, late, "-1", ""), "must be a number")
	require.Contains(t, count(l.c, late, "5", "2031-01-03"), "was saved")
	require.Equal(t, "LATE 5?, NEW 2?; 7", l.lots(l.warehouse), "another date is no count")
	require.Contains(t, count(l.c, late, "4.5", "2031-01-02"), "was saved")
	require.Contains(t, count(l.c, fresh, "2.5", ""), "was saved")
	require.Equal(t, "LATE 4.5, NEW 2.5; 7", l.lots(l.warehouse))
	require.Equal(t, "2031-01-02 5 4.5", l.text(`SELECT l.expiry_date||' '||(a.meta->>'qty_before')||' '||(a.meta->>'qty') FROM inventory_lots l JOIN audit_logs a ON a.entity='inventory_lot' AND a.entity_id=l.id::text WHERE l.id=$1 AND a.company_id=$2 ORDER BY a.id DESC LIMIT 1`, late, l.company))
	for _, c := range []*sweepClient{stranger, reader} {
		c.do(http.MethodPost, fmt.Sprintf("/inventory/lots/%d/count", late), url.Values{"qty": {"0"}}, nil)
	}
	require.Equal(t, "LATE 4.5, NEW 2.5; 7", l.lots(l.warehouse))

	// A transfer can name its lot as well; lots on hold are otherwise the last to go.
	shop := l.httpSuite.warehouse(l.company, "S")
	l.exec(`INSERT INTO qms_holds(company_id,reference_module,reference_id,reason,created_by,product_id,warehouse_id,lot_id) VALUES($1,'PRODUCT',$2,'x',$3,$2,$4,$5)`, l.company, l.product, l.keeper, l.warehouse, late)
	transfer := func(lot, qty string) string {
		return l.c.do(http.MethodPost, "/inventory/transfers", url.Values{"src_warehouse": {fmt.Sprint(l.warehouse)}, "dst_warehouse": {fmt.Sprint(shop)}, "product_id": {fmt.Sprint(l.product)}, "qty": {qty}, "lot_number": {lot}}, nil).Body.String()
	}
	require.Contains(t, transfer("LATE", "5"), "holds less than that")
	transfer("", "0.5")
	transfer("LATE", "1")
	require.Equal(t, "LATE 1, NEW 0.5?; 1.5", l.lots(shop))
	require.Equal(t, "LATE 3.5?, NEW 2?; 5.5", l.lots(l.warehouse))

	// Not part of the core release.
	core := newHTTPSuiteFor(t, "v0.10-core")
	company, _, _ := core.company("C")
	core.user("keeper", company, "inventory.view", "inventory.edit")
	require.Equal(t, http.StatusNotFound, core.signIn("keeper").do(http.MethodGet, "/inventory/lots", nil, nil).Code)
}

// TestSerialNumbersSayWhereAPieceIs: a piece is in stock until somebody says that it left, and
// with what.
func TestSerialNumbersSayWhereAPieceIs(t *testing.T) {
	l := newLots(t)
	l.exec(`UPDATE products SET track_batch=FALSE,track_serial=TRUE WHERE id=$1`, l.product)
	receive := func(product, warehouse int64, code string, serials ...string) error {
		_, err := l.stock.PostInbound(t.Context(), inventory.InboundInput{Code: code + l.suffix, WarehouseID: warehouse, ProductID: product, Qty: float64(len(serials)), UnitCost: 10, ActorID: l.keeper, RefModule: "PROCUREMENT", SerialNumbers: serials})
		return err
	}
	require.NoError(t, receive(l.product, l.warehouse, "A", "S1", "S2", "S3", "S4"))
	second := l.httpSuite.product(l.company, "Q")
	l.exec(`UPDATE products SET track_serial=TRUE WHERE id=$1`, second)
	require.NoError(t, receive(second, l.warehouse, "B", "S1"), "another product may have the same number")
	require.ErrorIs(t, receive(l.product, l.warehouse, "C", "S1"), inventory.ErrSerialKnown)

	l.move(inventory.AdjustmentInput{Code: "SALE", Qty: -2, RefModule: "DELIVERY"})
	l.move(inventory.AdjustmentInput{Code: "USED", Qty: -1, RefModule: "MRP"})
	sale, used := l.id(`SELECT id FROM inventory_tx WHERE code=$1`, "SALE"+l.suffix), l.id(`SELECT id FROM inventory_tx WHERE code=$1`, "USED"+l.suffix)
	page := l.c.do(http.MethodGet, fmt.Sprintf("/inventory/lots?product_id=%d", l.product), nil, nil).Body.String()
	require.Contains(t, page, "Stock that is not clear", "one piece in stock, four numbers")
	require.Contains(t, page, "SALE"+l.suffix)
	require.Contains(t, l.c.do(http.MethodGet, "/inventory/lots?search=s3", nil, nil).Body.String(), ">S3</a>", "whatever the product")

	shop := l.httpSuite.warehouse(l.company, "S")
	say := func(c *sweepClient, what string, movement, place int64, note string, serials ...string) string {
		form := url.Values{"product_id": {fmt.Sprint(l.product)}, "what": {what}, "movement_id": {fmt.Sprint(movement)}, "warehouse_id": {fmt.Sprint(place)}, "note": {note}}
		for _, serial := range serials {
			form.Add("serial_id", l.text(`SELECT id::text FROM inventory_serials WHERE product_id=$1 AND serial_number=$2`, l.product, serial))
		}
		_, body := c.tell("/inventory/lots/serials", form)
		return body
	}
	state := func() string {
		return l.text(`SELECT STRING_AGG(serial_number||' '||status||CASE WHEN s.warehouse_id=$2 THEN '' ELSE ' shop' END||COALESCE(' '||LEFT(t.code,4),''),', ' ORDER BY serial_number) FROM inventory_serials s LEFT JOIN inventory_tx t ON t.id=s.left_tx_id WHERE s.product_id=$1`, l.product, l.warehouse)
	}
	l.c.quiet()
	require.Contains(t, say(l.c, "left", sale, 0, ""), "at least one serial number")
	require.Contains(t, say(l.c, "left", 0, 0, "", "S1"), "Choose the movement")
	require.Contains(t, say(l.c, "left", sale, 0, "", "S1", "S2", "S3"), "More serial numbers than pieces")
	require.Contains(t, say(l.c, "left", sale, 0, "", "S1", "S2"), "were saved")
	require.Contains(t, say(l.c, "left", used, 0, "", "S2"), "no longer in that state")
	require.Contains(t, say(l.c, "left", used, 0, "", "S3"), "were saved")
	require.Equal(t, "S1 SOLD SALE, S2 SOLD SALE, S3 VOID USED, S4 IN_STOCK", state())
	require.Contains(t, say(l.c, "used", 0, 0, "", "S4"), "Say what happened")
	require.Contains(t, say(l.c, "used", 0, 0, "lost", "S4"), "were saved")
	require.Contains(t, say(l.c, "found", 0, shop, "", "S4"), "were saved")
	require.Equal(t, "S1 SOLD SALE, S2 SOLD SALE, S3 VOID USED, S4 IN_STOCK shop", state())

	// One that was sold can be received again, by the company that had it.
	other, _, _ := l.httpSuite.company("B")
	theirs := l.httpSuite.warehouse(other, "X")
	l.exec(`UPDATE products SET company_id=NULL WHERE id=$1`, l.product)
	require.ErrorIs(t, receive(l.product, theirs, "D", "S1"), inventory.ErrSerialKnown)
	require.NoError(t, receive(l.product, l.warehouse, "E", "S1"))
	require.Equal(t, "← SALE"+l.suffix, l.text(`SELECT note FROM inventory_serials WHERE product_id=$1 AND serial_number='S1'`, l.product), "it was sold before")
	require.Equal(t, "S1 IN_STOCK, S2 SOLD SALE, S3 VOID USED, S4 IN_STOCK shop", state())
	l.user("stranger", other, "inventory.view", "inventory.edit")
	l.user("reader", l.company, "inventory.view")
	for _, name := range []string{"stranger", "reader"} {
		c := l.signIn(name)
		c.do(http.MethodPost, "/inventory/lots/serials", url.Values{"product_id": {fmt.Sprint(l.product)}, "what": {"used"}, "note": {"mine"}, "serial_id": {l.text(`SELECT id::text FROM inventory_serials WHERE product_id=$1 AND serial_number='S1'`, l.product)}}, nil)
	}
	require.Contains(t, state(), "S1 IN_STOCK")
	require.EqualValues(t, 4, l.id(`SELECT COUNT(*) FROM audit_logs WHERE entity='product' AND action='serials' AND company_id=$1 AND occurred_at>$2`, l.company, time.Now().Add(-time.Hour)))
}

// TestLotsThatDocumentsKnow: production and returns to a supplier name the lot themselves, and
// the stock agrees with them.
func TestLotsThatDocumentsKnow(t *testing.T) {
	l := newLots(t)
	l.controlAccounts()
	l.receive(l.warehouse, "SOON", 10, 5, 10)
	l.receive(l.warehouse, "LATE", 100, 5, 10)
	made, wip := l.httpSuite.product(l.company, "M"), l.httpSuite.warehouse(l.company, "WIP")
	l.exec(`UPDATE products SET track_batch=TRUE WHERE id=$1`, made)
	bom := l.id(`INSERT INTO mrp_boms(company_id,product_id,version,effective_from,created_by) VALUES($1,$2,'1',CURRENT_DATE,$3) RETURNING id`, l.company, made, l.keeper)
	l.exec(`INSERT INTO mrp_bom_lines(bom_id,component_product_id,quantity) VALUES($1,$2,1)`, bom, l.product)
	order := l.id(`INSERT INTO mrp_work_orders(company_id,number,product_id,bom_id,planned_qty,status,created_by,warehouse_id) VALUES($1,$2,$3,$4,2,'IN_PROGRESS',$5,$6) RETURNING id`, l.company, "WO"+l.suffix, made, bom, l.keeper, l.warehouse)
	l.exec(`INSERT INTO mrp_wip_locations(company_id,warehouse_id,wip_warehouse_id,name,created_by) VALUES($1,$2,$3,'WIP',$4)`, l.company, l.warehouse, wip, l.keeper)
	executor := mrp.NewProductionExecutor(l.pool, l.stock)
	issue := mrp.MaterialMovementInput{CompanyID: l.company, ActorID: l.keeper, WorkOrderID: order, ProductID: l.product, Quantity: 3, LotID: l.id(`SELECT id FROM inventory_lots WHERE product_id=$1 AND lot_number='LATE'`, l.product), IdempotencyKey: "a"}
	require.NoError(t, executor.MoveMaterial(t.Context(), issue))
	require.Equal(t, "SOON 5, LATE 2; 7", l.lots(l.warehouse), "the lot that the genealogy names")
	require.Equal(t, "LATE 3; 3", l.lots(wip))
	issue.Quantity, issue.Return, issue.IdempotencyKey = 1, true, "b"
	require.NoError(t, executor.MoveMaterial(t.Context(), issue), "the lot has another row there")
	require.Equal(t, "SOON 5, LATE 3; 8", l.lots(l.warehouse))
	batch := l.id(`INSERT INTO inventory_lots(product_id,warehouse_id,lot_number) VALUES($1,$2,'BATCH') RETURNING id`, made, l.warehouse)
	done := mrp.CompletionInput{CompanyID: l.company, ActorID: l.keeper, WorkOrderID: order, Quantity: 1, ProducedLotID: issue.LotID, IdempotencyKey: "c"}
	_, err := executor.Complete(t.Context(), done)
	require.ErrorIs(t, err, mrp.ErrInvalidState, "a lot of another product")
	done.ProducedLotID = batch
	_, err = executor.Complete(t.Context(), done)
	require.NoError(t, err)
	require.Equal(t, "1.0000 LATE 1; 1", l.text(`SELECT qty_on_hand::text FROM inventory_lots WHERE id=$1`, batch)+" "+l.lots(wip))

	// What goes back to the supplier is of the lot that it came with.
	supplier := l.id(`SELECT MIN(id) FROM suppliers WHERE company_id=$1`, l.company)
	receipt := l.id(`INSERT INTO grns(number,company_id,supplier_id,warehouse_id,status,received_at) VALUES($1,$2,$3,$4,'POSTED',NOW()) RETURNING id`, "G"+l.suffix, l.company, supplier, l.warehouse)
	line := l.id(`INSERT INTO grn_lines(grn_id,product_id,qty,unit_cost,lot_number) VALUES($1,$2,5,10,'LATE') RETURNING id`, receipt, l.product)
	back := l.id(`INSERT INTO goods_return_grns(number,company_id,supplier_id,grn_id,warehouse_id,return_date,status,reason,created_by) VALUES($1,$2,$3,$4,$5,CURRENT_DATE,'DRAFT','x',$6) RETURNING id`, "R"+l.suffix, l.company, supplier, receipt, l.warehouse, l.keeper)
	l.exec(`INSERT INTO goods_return_grn_lines(goods_return_grn_id,grn_line_id,product_id,quantity_returned,unit_cost) VALUES($1,$2,$3,2,10)`, back, line, l.product)
	returns := procurement.NewService(slog.New(slog.DiscardHandler), procurement.NewRepository(l.pool), l.stock, nil, nil, nil, nil)
	_, err = returns.ConfirmGoodsReturnGRN(t.Context(), l.company, back, l.keeper)
	require.NoError(t, err)
	require.Equal(t, "SOON 5, LATE 1; 6", l.lots(l.warehouse))
}
