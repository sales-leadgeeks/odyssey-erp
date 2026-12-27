//go:build integration

package main

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/inventory"
	"github.com/odyssey-erp/odyssey-erp/internal/notifications"
	"github.com/odyssey-erp/odyssey-erp/internal/qms"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

func (l *lotSuite) lot(number string, warehouse int64) int64 {
	return l.id(`SELECT id FROM inventory_lots WHERE lot_number=$1 AND warehouse_id=$2 AND product_id=$3`, number, warehouse, l.product)
}

// TestACompanyRefusesExpiredLots: only in sales, only if it wants it, and only when nothing else is left.
func TestACompanyRefusesExpiredLots(t *testing.T) {
	l := newLots(t)
	l.receive(l.warehouse, "GONE", -1, 5, 100)
	l.receive(l.warehouse, "GOOD", 30, 5, 100)
	take := func(code, module string, qty float64) error {
		_, err := l.stock.PostAdjustment(t.Context(), inventory.AdjustmentInput{Code: code + l.suffix, WarehouseID: l.warehouse, ProductID: l.product, Qty: -qty, ActorID: l.keeper, RefModule: module})
		return err
	}
	require.NoError(t, take("WARNED", "DELIVERY", 6), "with a warning, as long as nobody decided otherwise")
	require.Equal(t, "GOOD -5?, GONE -1?", l.lines("WARNED"))

	l.user("steward", l.company, "master.view", "master.edit", "org.view", "org.edit")
	admin := l.signIn("steward")
	form := func(lots, days string) (int, string) {
		return admin.tell(fmt.Sprintf("/masterdata/companies/%d/edit", l.company), url.Values{"code": {l.text(`SELECT code FROM companies WHERE id=$1`, l.company)}, "name": {"A"}, "expired_lots": {lots}, "expiry_notice_days": {days}})
	}
	setting := func() string {
		return l.text(`SELECT refuse_expired_lots||' '||COALESCE(expiry_notice_days::text,'-') FROM companies WHERE id=$1`, l.company)
	}
	form("refuse", "")
	require.Equal(t, "true -", setting())
	page := show(t, admin, fmt.Sprintf("/masterdata/companies/%d/edit", l.company))
	require.Contains(t, page, `value="refuse" selected`)
	_, body := form("refuse", "400")
	require.Contains(t, body, "1 to 365 days before lots expire")
	require.Equal(t, "true -", setting(), "a year at most")

	l.receive(l.warehouse, "NEW", 40, 2, 100)
	require.NoError(t, take("OK", "DELIVERY", 2))
	for _, module := range []string{"DELIVERY", "POS"} {
		require.ErrorIs(t, take("NO", module, 1), inventory.ErrLotExpired)
	}
	require.Equal(t, "GONE 4?; 4", l.lots(l.warehouse), "nothing has left")
	require.NoError(t, take("DISPOSED", "STOCK_ADJUSTMENT", 1), "that is where they go")
	form("warn", "7")
	require.Equal(t, "false 7", setting())
	require.NoError(t, take("AGAIN", "POS", 1))
}

type noticed []notifications.Message

func (n *noticed) Dispatch(_ context.Context, m notifications.Message) error {
	*n = append(*n, m)
	return nil
}

// TestSomebodyHearsOfLotsThatExpire: once for each lot and date, in companies that want it.
func TestSomebodyHearsOfLotsThatExpire(t *testing.T) {
	l := newLots(t)
	quiet, _, _ := l.httpSuite.company("Q")
	l.receive(l.warehouse, "NEAR", 5, 1, 100)
	l.receive(l.warehouse, "FAR", 50, 1, 100)
	l.receive(l.httpSuite.warehouse(quiet, "Q"), "QUIET", 5, 1, 100)
	tell := func() noticed {
		t.Helper()
		var all, ours noticed
		_, err := inventory.TellAboutExpiry(t.Context(), l.pool, &all, shared.BusinessToday())
		require.NoError(t, err)
		for _, m := range all {
			if m.URL == fmt.Sprintf("/inventory/lots?company=%d", l.company) || m.URL == fmt.Sprintf("/inventory/lots?company=%d", quiet) {
				ours = append(ours, m)
			}
		}
		return ours
	}
	require.Empty(t, tell(), "nobody asked")
	l.exec(`UPDATE companies SET expiry_notice_days=10 WHERE id=$1`, l.company)
	defer l.exec(`UPDATE companies SET expiry_notice_days=NULL WHERE id=$1`, l.company)
	l.exec(`UPDATE products SET name='Kabel / Wire' WHERE id=$1`, l.product)
	told := tell()
	require.Len(t, told, 1)
	require.Equal(t, l.keeper, told[0].RecipientID)
	require.Contains(t, told[0].Body, "Kabel/Wire NEAR (", "a page shows one side of a text in two languages")
	require.NotContains(t, told[0].Body, "FAR")
	require.Empty(t, tell(), "once")
	soon := shared.BusinessToday().AddDate(0, 0, 3)
	require.NoError(t, inventory.NewRepository(l.pool).CountLot(t.Context(), l.company, l.keeper, l.lot("FAR", l.warehouse), 1, &soon, nil))
	told = tell()
	require.Len(t, told, 1)
	require.Contains(t, told[0].Body, " FAR (")
	require.NotContains(t, told[0].Body, "NEAR")
}

// TestAHoldMeansTheLotWhereverItIs, unless it names a warehouse.
func TestAHoldMeansTheLotWhereverItIs(t *testing.T) {
	l := newLots(t)
	shop := l.httpSuite.warehouse(l.company, "S")
	l.receive(l.warehouse, "A", 10, 5, 100)
	_, _, err := l.stock.PostTransfer(t.Context(), inventory.TransferInput{Code: "T" + l.suffix, SrcWarehouse: l.warehouse, DstWarehouse: shop, ProductID: l.product, Qty: 2, ActorID: l.keeper})
	require.NoError(t, err)
	l.receive(shop, "B", 20, 5, 100)
	held := func(number string, warehouse int64) bool {
		tx, err := l.pool.Begin(t.Context())
		require.NoError(t, err)
		defer func() { _ = tx.Rollback(context.Background()) }()
		goods, err := qms.NewRepository(l.pool).HeldGoods(t.Context(), tx, l.product, warehouse, 0)
		require.NoError(t, err)
		return slices.ContainsFunc(goods, func(held inventory.HeldGoods) bool { return held.Lot == number })
	}
	hold := l.id(`INSERT INTO qms_holds(company_id,reference_module,reference_id,reason,created_by,product_id,lot_id) VALUES($1,'PRODUCT',$2,'x',$3,$2,$4) RETURNING id`, l.company, l.product, l.keeper, l.lot("A", l.warehouse))
	require.True(t, held("A", l.warehouse))
	require.True(t, held("A", shop))
	require.False(t, held("B", shop))
	w := l.c.do(http.MethodGet, "/inventory/lots", nil, nil)
	require.Regexp(t, `(?s)(On hold.*){2}`, w.Body.String())
	l.move(inventory.AdjustmentInput{Code: "SALE", WarehouseID: shop, Qty: -1})
	require.Equal(t, "B -1?", l.lines("SALE"), "what is held leaves last")
	l.exec(`UPDATE qms_holds SET warehouse_id=$2 WHERE id=$1`, hold, l.warehouse)
	require.False(t, held("A", shop))
	l.exec(`UPDATE qms_holds SET warehouse_id=NULL,status='RELEASED',released_by=$2,released_at=NOW() WHERE id=$1`, hold, l.keeper)
	require.False(t, held("A", l.warehouse))
}

// TestWhatWasCountedIsKnown: a count after the sale says what is there. Naming the lots of the sale does not change it,
// and lots that came later have nothing to do with it.
func TestWhatWasCountedIsKnown(t *testing.T) {
	l := newLots(t)
	l.receive(l.warehouse, "A", 10, 10, 100)
	l.receive(l.warehouse, "B", 20, 10, 100)
	l.move(inventory.AdjustmentInput{Code: "SALE", Qty: -5, RefModule: "DELIVERY"})
	require.Equal(t, "A 5?, B 10?; 15", l.lots(l.warehouse))
	movement := l.id(`SELECT id FROM inventory_tx WHERE code=$1`, "SALE"+l.suffix)
	lots := inventory.NewRepository(l.pool)
	soon, late := shared.BusinessToday().AddDate(0, 0, 10), shared.BusinessToday().AddDate(0, 0, 20)
	require.NoError(t, lots.CountLot(t.Context(), l.company, l.keeper, l.lot("B", l.warehouse), 5, &late, nil))
	require.NoError(t, lots.CountLot(t.Context(), l.company, l.keeper, l.lot("A", l.warehouse), 10, &soon, nil))
	l.receive(l.warehouse, "LATER", 5, 10, 100)
	name := func(number string, qty float64) error {
		return lots.NameLots(t.Context(), l.company, l.keeper, movement, map[int64]float64{l.lot(number, l.warehouse): qty}, nil)
	}
	trace, err := lots.Movement(t.Context(), l.company, movement)
	require.NoError(t, err)
	require.Len(t, trace.Lots, 2)
	require.True(t, trace.Lots[0].Counted)
	require.ErrorIs(t, name("LATER", 5), inventory.ErrLotShort)
	require.NoError(t, name("B", 5))
	require.Equal(t, "B -5", l.lines("SALE"))
	require.Equal(t, "LATER 10, A 10, B 5; 25", l.lots(l.warehouse), "as they were counted")
	require.NoError(t, name("A", 4))
	require.Equal(t, "A -4, - -1", l.lines("SALE"))
	require.Equal(t, "LATER 10, A 10, B 5; 25", l.lots(l.warehouse))
}

// TestTheSameGoodsComeBackOnce: two returns of one sale at the same moment, into different warehouses, share its lots.
func TestTheSameGoodsComeBackOnce(t *testing.T) {
	l := newLots(t)
	shop := l.httpSuite.warehouse(l.company, "S")
	l.receive(l.warehouse, "A", 10, 2, 100)
	l.receive(l.warehouse, "B", 20, 10, 100)
	l.move(inventory.AdjustmentInput{Code: "SALE", Qty: -5, RefModule: "DELIVERY"})
	require.Equal(t, "A -2?, B -3?", l.lines("SALE"))
	back := func(code string, warehouse int64, qty float64) []inventory.AdjustmentInput {
		return []inventory.AdjustmentInput{{Code: code + l.suffix, CostOf: "SALE" + l.suffix, WarehouseID: warehouse, ProductID: l.product, Qty: qty, ActorID: l.keeper, RefModule: "RETURN_DELIVERY"}}
	}
	tx, err := l.pool.Begin(t.Context())
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(context.Background()) }()
	_, err = l.stock.PostAdjustmentsTx(t.Context(), tx, back("ONE", shop, 2))
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() {
		_, err := l.stock.PostAdjustments(context.Background(), back("TWO", l.warehouse, 3))
		done <- err
	}()
	require.Eventually(t, func() bool {
		return l.id(`SELECT COUNT(*) FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock'`) > 0
	}, 5*time.Second, 5*time.Millisecond)
	require.NoError(t, tx.Commit(t.Context()))
	require.NoError(t, <-done)
	require.Equal(t, "A 2? B 3?", l.lines("ONE")+" "+l.lines("TWO"))
}
