//go:build integration

package main

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/inventory"
)

// TestRealisticStockAgreesWithItsMovements: whoever tries the demo data finds stock that adds up.
func TestRealisticStockAgreesWithItsMovements(t *testing.T) {
	f := newHTTPSuite(t)
	found, err := inventory.Differences(t.Context(), f.pool, 0)
	require.NoError(t, err)
	require.Empty(t, found)
}

// TestStockThatDoesNotAgreeIsFound: movements through the program always add up. What changed the stock another way is
// found, those who manage the stock hear of it once, and can write it down.
func TestStockThatDoesNotAgreeIsFound(t *testing.T) {
	f := newHTTPSuite(t)
	company, _, _ := f.company("A")
	other, _, _ := f.company("B")
	warehouse := f.warehouse(company, "W")
	product := f.product(company, "Bolt")
	keeper := f.user("keeper", company, "inventory.view", "inventory.edit")
	f.user("viewer", company, "inventory.view")
	f.user("stranger", other, "inventory.view", "inventory.edit")
	c := f.signIn("keeper")
	move := func(qty, cost float64) {
		service := inventory.NewService(inventory.NewRepository(f.pool), nil, nil, inventory.ServiceConfig{}, nil)
		_, err := service.PostAdjustment(t.Context(), inventory.AdjustmentInput{WarehouseID: warehouse, ProductID: product, Qty: qty, UnitCost: cost, ActorID: keeper, SkipIntegration: true, Note: "test"})
		require.NoError(t, err)
	}
	found := func() string {
		differences, err := inventory.Differences(t.Context(), f.pool, company)
		require.NoError(t, err)
		var list []string
		for _, d := range differences {
			require.Equal(t, []int64{company, warehouse, product}, []int64{d.CompanyID, d.WarehouseID, d.ProductID})
			list = append(list, d.Kind+" "+d.Stock+" "+d.Expected)
		}
		return strings.Join(list, "; ")
	}
	move(10, 3)
	move(5, 4)
	move(-7, 0)
	require.Empty(t, found())
	require.Contains(t, c.do(http.MethodGet, "/inventory/check", nil, nil).Body.String(), "Everything agrees")

	// Somebody corrects the stock by hand.
	f.exec(`UPDATE inventory_balances SET qty=11 WHERE warehouse_id=$1 AND product_id=$2`, warehouse, product)
	f.exec(`INSERT INTO inventory_lots(product_id,warehouse_id,lot_number,qty_on_hand) VALUES($1,$2,'L',12)`, product, warehouse)
	require.Equal(t, "MOVEMENTS 11 8; LOTS 11 12", found())
	f.exec(`UPDATE products SET name='Baut / Bolt',sku='Baut / Bolt'||$2 WHERE id=$1`, product, f.suffix)
	var notices noticed
	keys := func() int {
		_, err := inventory.TellAboutDifferences(t.Context(), f.pool, &notices)
		require.NoError(t, err)
		different := map[string]bool{}
		for _, notice := range notices {
			if !strings.HasPrefix(notice.DedupeKey, fmt.Sprintf("stock-differs:%d:", company)) { // of other tests
				require.NotEqual(t, keeper, notice.RecipientID)
				continue
			}
			require.Equal(t, keeper, notice.RecipientID, "nobody else")
			require.Contains(t, notice.Body, "Baut/Bolt", "a page shows one side of a text in two languages")
			different[notice.DedupeKey] = true
		}
		return len(different)
	}
	require.Equal(t, 1, keys())
	require.Equal(t, 1, keys(), "the same is told once")

	page := c.do(http.MethodGet, "/inventory/check", nil, nil).Body.String()
	form, ok := formTo(t, page, "/inventory/check")
	require.True(t, ok)
	require.Contains(t, page, fmt.Sprintf("/inventory/lots?product_id=%d&amp;warehouse_id=%d", product, warehouse))
	form.Set("reason", " ")
	_, said := c.tell("/inventory/check", form)
	require.Contains(t, said, "Say where the difference comes from")
	form.Set("reason", "Corrected by hand")
	require.Equal(t, http.StatusForbidden, f.signIn("viewer").do(http.MethodPost, "/inventory/check", form, nil).Code)
	stranger := f.signIn("stranger")
	require.NotEqual(t, http.StatusSeeOther, stranger.do(http.MethodPost, "/inventory/check", form, nil).Code)
	require.NotContains(t, stranger.do(http.MethodGet, "/inventory/check", nil, nil).Body.String(), "Bolt"+f.suffix)
	stale := url.Values{}
	for name, values := range form {
		stale[name] = values
	}
	stale.Set("expected", "9")
	_, said = c.tell("/inventory/check", stale)
	require.Contains(t, said, "has changed or is gone")
	require.Equal(t, "MOVEMENTS 11 8; LOTS 11 12", found())

	value := `SELECT qty||' '||avg_cost FROM inventory_balances WHERE warehouse_id=$1 AND product_id=$2`
	fifo := func() (total float64) {
		entries, err := inventory.NewService(inventory.NewRepository(f.pool), nil, nil, inventory.ServiceConfig{}, nil).GetFIFOValuation(t.Context(), company, warehouse)
		require.NoError(t, err)
		require.Len(t, entries, 1)
		return entries[0].Qty * entries[0].AvgCost
	}
	require.InDelta(t, 38, fifo(), 0.001, "5 at 4 and 6 at 3")
	before, journals := f.text(value, warehouse, product), f.id(`SELECT COUNT(*) FROM journal_entries`)
	f.atOnce("keeper", "/inventory/check", form)
	require.Equal(t, "LOTS 11 12", found())
	require.Equal(t, before, f.text(value, warehouse, product), "the stock itself stays")
	require.Equal(t, journals, f.id(`SELECT COUNT(*) FROM journal_entries`))
	require.Equal(t, "1 3.0000 Corrected by hand", f.text(`SELECT COUNT(*)||' '||SUM(c.qty_in-c.qty_out)||' '||MAX(t.note) FROM inventory_tx t JOIN inventory_cards c ON c.tx_id=t.id WHERE t.ref_module='INVENTORY.CHECK' AND t.company_id=$1`, company), "two at once write it down once")
	require.Zero(t, f.id(`SELECT COUNT(*) FROM inventory_tx t JOIN inventory_tx_lines l ON l.tx_id=t.id WHERE t.ref_module='INVENTORY.CHECK' AND t.company_id=$1`, company), "it is no receipt, and no lot moved with it")
	require.InDelta(t, 38, fifo(), 0.001, "nor does it change what the goods have cost")
	require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM audit_logs WHERE company_id=$1 AND action='reconcile' AND actor_id=$2`, company, keeper))
	require.Equal(t, 2, keys(), "something else is left")
	move(-1, 0)
	require.NotContains(t, found(), "MOVEMENTS", "the next movement adds up as well")

	// A cost that was changed by hand.
	f.exec(`UPDATE inventory_lots SET qty_on_hand=0 WHERE product_id=$1`, product)
	f.exec(`UPDATE inventory_balances SET avg_cost=9 WHERE warehouse_id=$1 AND product_id=$2`, warehouse, product)
	require.Contains(t, found(), "COST 9 ")
	form, _ = formTo(t, c.do(http.MethodGet, "/inventory/check", nil, nil).Body.String(), "/inventory/check")
	form.Set("reason", "Price of the supplier")
	c.tell("/inventory/check", form)
	require.Empty(t, found())
	move(2, 9)
	require.Empty(t, found())
}
