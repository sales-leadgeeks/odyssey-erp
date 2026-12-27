//go:build integration

package main

import (
	"fmt"
	"net/http"
	"net/url"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/inventory"
	"github.com/odyssey-erp/odyssey-erp/internal/qms"
)

// TestHoldsKeepWhatTheyName: goods of a lot, a receipt, a work order or a warehouse stay while a hold is on them, and
// everything else of the product goes on leaving.
func TestHoldsKeepWhatTheyName(t *testing.T) {
	f := newHTTPSuiteFor(t, "full")
	company, _, _ := f.company("A")
	other, _, _ := f.company("B")
	home, shop, quarantine := f.warehouse(company, "H"), f.warehouse(company, "S"), f.warehouse(company, "Q")
	lots, loose := f.product(company, "L"), f.product(company, "N")
	f.exec(`UPDATE products SET track_batch=TRUE WHERE id=$1`, lots)
	sku := func(product int64) string { return f.text(`SELECT sku FROM products WHERE id=$1`, product) }
	may := []string{"qms.hold.view", "qms.hold.manage", "qms.inspection.view", "qms.inspection.execute", "inventory.view", "inventory.edit"}
	keeper := f.user("keeper", company, may...)
	f.user("reader", company, "qms.hold.view", "inventory.view")
	f.user("stranger", other, may...)
	c, reader, stranger := f.signIn("keeper"), f.signIn("reader"), f.signIn("stranger")

	stock := inventory.NewService(inventory.NewRepository(f.pool), nil, nil, inventory.ServiceConfig{}, nil)
	stock.SetHoldChecker(qms.NewService(qms.NewRepository(f.pool)))
	n := 0
	code := func() string { n++; return fmt.Sprintf("HOLD-%d-%s", n, f.suffix) }
	arrive := func(product, warehouse int64, lot string, qty float64) {
		_, err := stock.PostInbound(t.Context(), inventory.InboundInput{Code: code(), WarehouseID: warehouse, ProductID: product, Qty: qty, UnitCost: 10, ActorID: keeper, LotNumber: lot})
		require.NoError(t, err)
	}
	leaves := func(product, warehouse int64, lot string, qty float64) bool {
		_, err := stock.PostAdjustment(t.Context(), inventory.AdjustmentInput{Code: code(), WarehouseID: warehouse, ProductID: product, Qty: -qty, LotNumber: lot, ActorID: keeper})
		if err != nil {
			require.ErrorIs(t, err, inventory.ErrQualityHold)
		}
		return err == nil
	}
	moves := func(product, from, to int64, lot string, qty string) string {
		_, said := c.tell("/inventory/transfers", url.Values{"src_warehouse": {fmt.Sprint(from)}, "dst_warehouse": {fmt.Sprint(to)}, "product_id": {fmt.Sprint(product)}, "qty": {qty}, "lot_number": {lot}})
		return said
	}
	hold := func(form url.Values) int64 {
		form.Set("reason", "Tercemar")
		_, said := c.tell("/qms/holds", form)
		require.Contains(t, said, "The goods are on hold")
		return f.id(`SELECT MAX(id) FROM qms_holds WHERE company_id=$1`, company)
	}
	release := func(id int64) { c.tell(fmt.Sprintf("/qms/holds/%d/release", id), url.Values{}) }

	// One lot: the other one leaves, also when nobody names it. It is on hold wherever it is, so it can be moved.
	arrive(lots, home, "BAD", 10)
	arrive(lots, home, "GOOD", 10)
	require.Contains(t, c.do(http.MethodGet, "/inventory/lots", nil, nil).Body.String(), "/qms/holds?product="+sku(lots)+"&amp;lot=BAD")
	require.NotContains(t, reader.do(http.MethodGet, "/inventory/lots", nil, nil).Body.String(), "/qms/holds?product=")
	bad := hold(url.Values{"product": {sku(lots)}, "lot": {"BAD"}})
	require.False(t, leaves(lots, home, "BAD", 1))
	require.True(t, leaves(lots, home, "GOOD", 2))
	require.True(t, leaves(lots, home, "", 7))
	require.False(t, leaves(lots, home, "", 2), "one is left of the good lot")
	require.NotContains(t, moves(lots, home, shop, "BAD", "4"), "Quality hold")
	require.False(t, leaves(lots, shop, "", 1))
	list := reader.do(http.MethodGet, "/qms/holds", nil, nil).Body.String()
	for _, text := range []string{sku(lots), "BAD", "Tercemar"} {
		require.Contains(t, list, text)
	}
	require.NotContains(t, list, `id="place-hold"`)
	require.NotContains(t, list, "/release")
	release(bad)
	require.True(t, leaves(lots, home, "BAD", 1))

	// A receipt without lots: as much as it brought stays, in its warehouse.
	arrive(loose, home, "", 30)
	arrive(loose, shop, "", 5)
	receipt := func(number string, product, qty int64, lot any) {
		id := f.id(`INSERT INTO grns(number,company_id,supplier_id,warehouse_id,status) SELECT $1,$2,(SELECT id FROM suppliers ORDER BY id LIMIT 1),$3,'POSTED' RETURNING id`, number+f.suffix, company, home)
		f.exec(`INSERT INTO grn_lines(grn_id,product_id,qty,unit_cost,lot_number) VALUES($1,$2,$3,10,$4)`, id, product, qty, lot)
	}
	receipt("R1", loose, 20, nil)
	receipt("R2", lots, 5, "BAD")

	// The inspection of a receipt fails on its page, and its goods are on hold.
	_, said := c.tell("/qms/inspections", url.Values{"name": {"Terima"}, "reference_module": {"GRN"}, "reference": {"R1" + f.suffix}, "inspector_id": {fmt.Sprint(keeper)}})
	require.Contains(t, said, "planned")
	inspection := f.id(`SELECT id FROM qms_inspections WHERE company_id=$1`, company)
	_, said = c.tell(fmt.Sprintf("/qms/inspections/%d/results", inspection), url.Values{"characteristic_name[]": {"Tebal"}, "expected_value[]": {"2"}, "actual_value[]": {"1"}, "is_conforming[]": {"false"}, "notes[]": {""}})
	require.Contains(t, said, "a quality hold")
	require.True(t, leaves(loose, home, "", 10))
	require.False(t, leaves(loose, home, "", 1), "the twenty of the receipt")
	require.True(t, leaves(loose, shop, "", 1))
	require.Contains(t, moves(loose, home, shop, "", "1"), "Quality hold")
	keep := hold(url.Values{"product": {sku(loose)}, "warehouse_id": {fmt.Sprint(quarantine)}})
	require.NotContains(t, moves(loose, home, quarantine, "", "1"), "Quality hold")
	require.False(t, leaves(loose, quarantine, "", 1))
	release(keep)
	// Whoever inspected it does not release it.
	f.user("second", company, "qms.hold.view", "qms.hold.manage")
	_, said = f.signIn("second").tell(fmt.Sprintf("/qms/holds/%d/release", f.id(`SELECT hold_id FROM qms_inspections WHERE id=$1`, inspection)), nil)
	require.Contains(t, said, "released")
	require.True(t, leaves(loose, home, "", 19))

	// A receipt with a lot, and a work order.
	byLot := hold(url.Values{"document": {"R2" + f.suffix}})
	require.False(t, leaves(lots, home, "BAD", 1))
	require.Contains(t, c.do(http.MethodGet, "/inventory/lots", nil, nil).Body.String(), "Ditahan / On hold")
	release(byLot)
	order := f.id(`INSERT INTO mrp_work_orders(company_id,number,product_id,warehouse_id,planned_qty,status,created_by) VALUES($1,$2,$3,$4,9,'IN_PROGRESS',$5) RETURNING id`, company, "WO1"+f.suffix, lots, home, keeper)
	made := hold(url.Values{"document": {"WO1" + f.suffix}})
	require.EqualValues(t, order, f.id(`SELECT reference_id FROM qms_holds WHERE id=$1 AND reference_module='WORK_ORDER'`, made))
	require.True(t, leaves(lots, home, "GOOD", 1), "it has made nothing yet")
	release(made)

	// Mistakes come back with what was typed; nobody else can do it.
	for want, form := range map[string]url.Values{
		"Name a document or a product": {"reason": {"x"}},
		"Write the reason":             {"product": {sku(loose)}},
		"for a product only":           {"document": {"R1" + f.suffix}, "lot": {"BAD"}, "reason": {"x"}},
		"There is no document":         {"document": {"nothing"}, "reason": {"x"}},
	} {
		_, said := c.tell("/qms/holds", form)
		require.Contains(t, said, want)
	}
	w := c.do(http.MethodPost, "/qms/holds", url.Values{"product": {sku(lots)}, "lot": {"NONE"}, "reason": {"Diduga"}}, nil)
	page := c.do(http.MethodGet, w.Header().Get("Location"), nil, nil).Body.String()
	require.Contains(t, page, `value="Diduga"`)
	require.NotContains(t, page, "are on hold")
	require.Equal(t, http.StatusForbidden, reader.do(http.MethodPost, "/qms/holds", url.Values{"product": {sku(loose)}, "reason": {"x"}}, nil).Code)
	_, said = stranger.tell("/qms/holds", url.Values{"product": {sku(loose)}, "reason": {"x"}})
	require.NotContains(t, said, "are on hold")
	require.Equal(t, http.StatusNotFound, stranger.do(http.MethodPost, fmt.Sprintf("/qms/holds/%d/release", made), url.Values{}, nil).Code)
	require.Equal(t, "0", f.text(`SELECT COUNT(*)::text FROM qms_holds WHERE company_id=$1`, other))
}

// TestHoldsCountWhatIsThere: goods with and without a lot side by side, received and made for real. What a movement
// takes is what is checked, and what is in the books afterwards.
func TestHoldsCountWhatIsThere(t *testing.T) {
	f := newProduction(t, "M1")
	company := f.id(`SELECT company_id FROM mrp_work_orders WHERE id=$1`, f.order)
	f.controlAccounts()
	supplier := f.id(`INSERT INTO suppliers(code,name,company_id) VALUES($1,'x',$2) RETURNING id`, "S"+f.suffix, company)
	stock := inventory.NewService(inventory.NewRepository(f.pool), nil, nil, inventory.ServiceConfig{}, nil)
	stock.SetHoldChecker(qms.NewService(qms.NewRepository(f.pool)))
	n := 0
	leaves := func(product int64, lot string, qty float64) error {
		n++
		_, err := stock.PostAdjustment(t.Context(), inventory.AdjustmentInput{Code: fmt.Sprintf("OUT-%d-%s", n, f.suffix), WarehouseID: f.store, ProductID: product, Qty: -qty, LotNumber: lot, ActorID: f.user})
		return err
	}
	free := func(product int64, lot string, qty float64) {
		t.Helper()
		require.NoError(t, leaves(product, lot, qty))
	}
	stays := func(product int64, lot string, qty float64) {
		t.Helper()
		require.ErrorIs(t, leaves(product, lot, qty), inventory.ErrQualityHold)
	}
	tracked := func(product int64) { f.exec(`UPDATE products SET track_batch=TRUE WHERE id=$1`, product) }
	receive := func(product int64, qty int, lot string) string {
		t.Helper()
		n++
		number := fmt.Sprintf("GRN-%d-%s", n, f.suffix)
		id := f.id(`INSERT INTO grns(number,supplier_id,warehouse_id,status,company_id) VALUES($1,$2,$3,'DRAFT',$4) RETURNING id`, number, supplier, f.store, company)
		f.exec(`INSERT INTO grn_lines(grn_id,product_id,qty,unit_cost,lot_number) VALUES($1,$2,$3,10,NULLIF($4,''))`, id, product, qty, lot)
		_, said := f.c.tell(fmt.Sprintf("/procurement/grns/%d/post", id), nil)
		require.Equal(t, "POSTED", f.text(`SELECT status FROM grns WHERE id=$1`, id), said)
		return number
	}
	hold := func(document string) {
		_, said := f.c.tell("/qms/holds", url.Values{"document": {document}, "reason": {"x"}})
		require.Contains(t, said, "The goods are on hold")
	}
	books := func(product int64) string {
		return f.text(`SELECT COALESCE((SELECT STRING_AGG(lot_number||' '||qty_on_hand::float8,', ' ORDER BY lot_number) FROM inventory_lots WHERE warehouse_id=$1 AND product_id=$2 AND qty_on_hand>0),'-')||' of '||(SELECT qty::float8 FROM inventory_balances WHERE warehouse_id=$1 AND product_id=$2)`, f.store, product)
	}

	// Lots began after the receipt on hold: what is free leaves first, although older stock usually does.
	mixed := f.product(company, "MIX")
	first := receive(mixed, 10, "")
	tracked(mixed)
	receive(mixed, 10, "GOOD")
	hold(first)
	free(mixed, "", 8)
	require.Equal(t, "GOOD 2 of 12", books(mixed))
	stays(mixed, "", 3)
	free(mixed, "GOOD", 2)
	stays(mixed, "", 1)

	// Two holds on one receipt mean the same goods. A second receipt has its own.
	twice := f.product(company, "TWO")
	again := receive(twice, 20, "")
	receive(twice, 30, "")
	hold(again)
	hold(again)
	free(twice, "", 20)
	stays(twice, "", 11)
	free(twice, "", 10)
	stays(twice, "", 1)

	// Most of the receipt had left before. A lot that somebody names has nothing to do with the rest.
	late := f.product(company, "LATE")
	mostly := receive(late, 20, "")
	free(late, "", 15)
	tracked(late)
	receive(late, 10, "GOOD")
	hold(mostly)
	free(late, "GOOD", 1)
	free(late, "", 9)
	require.Equal(t, "- of 5", books(late))
	stays(late, "", 1)

	// An order made one piece without a lot and one with.
	require.Less(t, f.keyed(f.path+"/materials/issue", fmt.Sprintf(`{"product_id":%d,"quantity":6}`, f.materials[0])), 300)
	require.Less(t, f.keyed(f.path+"/complete", `{"quantity":1}`), 300)
	tracked(f.article)
	require.Less(t, f.keyed(f.path+"/complete", `{"quantity":1,"lot_number":"MADE"}`), 300)
	require.Equal(t, "MADE 1 of 2", books(f.article))
	hold("WO" + f.suffix)
	stays(f.article, "", 1)
	stays(f.article, "MADE", 1)
	receive(f.article, 3, "BOUGHT")
	free(f.article, "", 3)
	stays(f.article, "", 1)

	// A count takes the free goods first, and a delivery is told to take them.
	counted := f.product(company, "COUNT")
	number := receive(counted, 10, "")
	tracked(counted)
	receive(counted, 10, "GOOD")
	hold(number)
	suggested, err := inventory.NewRepository(f.pool).Suggest(t.Context(), company, f.store, []inventory.LotNeed{{ProductID: counted, Qty: 6}})
	require.NoError(t, err)
	require.Len(t, suggested[0], 1)
	require.Equal(t, "GOOD", suggested[0][0].Number)
	_, err = stock.PostAdjustment(t.Context(), inventory.AdjustmentInput{Code: "TAKE-" + f.suffix, WarehouseID: f.store, ProductID: counted, Qty: -7, ActorID: f.user, SkipHoldCheck: true})
	require.NoError(t, err)
	require.Equal(t, "GOOD 3 of 13", books(counted))
	stays(counted, "", 4)
	_, err = stock.PostAdjustment(t.Context(), inventory.AdjustmentInput{Code: "TAKE2-" + f.suffix, WarehouseID: f.store, ProductID: counted, Qty: -9, ActorID: f.user, SkipHoldCheck: true})
	require.NoError(t, err)
	require.Equal(t, "- of 4", books(counted), "even what is on hold, when nothing else is left")

	// Too little is too little, and no matter of quality.
	shop := f.warehouse(company, "SHOP")
	require.ErrorIs(t, func() error {
		_, err := stock.PostAdjustment(t.Context(), inventory.AdjustmentInput{Code: "SHOP-" + f.suffix, WarehouseID: shop, ProductID: f.article, Qty: -1, ActorID: f.user})
		return err
	}(), inventory.ErrNegativeStock)
}
