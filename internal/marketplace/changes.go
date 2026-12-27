package marketplace

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strings"

	"github.com/odyssey-erp/odyssey-erp/internal/connectors"
	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/sales/orders"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
)

// content is what counts of an order: whatever else changes at the shop is no matter of the sales order.
type content struct {
	Total     string        `json:"total"`
	GivenBack string        `json:"given_back"`
	Cancelled bool          `json:"cancelled,omitempty"`
	Lines     []contentLine `json:"lines"`
	// What the lines were here when the order was taken over.
	Products map[string]int64 `json:"products,omitempty"` // by the number of the variant
	Shipping int64            `json:"shipping,omitempty"` // the product for its cost
}

type contentLine struct {
	ID        string `json:"id"`
	VariantID string `json:"variant_id"`
	Title     string `json:"title"`
	Quantity  int64  `json:"quantity"`
}

// contentOf returns the content of an order now, with what was taken over before.
func contentOf(order connectors.ShopOrder, cancelled bool, before content) content {
	c := content{Total: order.Total, GivenBack: order.GivenBack, Cancelled: cancelled, Products: before.Products, Shipping: before.Shipping}
	for _, line := range order.Lines {
		c.Lines = append(c.Lines, contentLine{ID: line.ID, VariantID: line.VariantID, Title: line.Title, Quantity: line.Quantity})
	}
	return c
}

// changes says what is different from before, a line for each.
func (c content) changes(before content, currency string) []string {
	var said []string
	differs := func(now, then string) (fx.Decimal, fx.Decimal, bool) {
		a, b := number(now), number(then)
		return a, b, a.Cmp(b) != 0
	}
	had := map[string]contentLine{}
	for _, line := range before.Lines {
		had[line.ID] = line
	}
	for _, line := range c.Lines {
		then := had[line.ID]
		if delete(had, line.ID); then.Quantity != line.Quantity {
			said = append(said, say("%s: sekarang %d, sebelumnya %d", "%s: %d now, %d before", line.Title, line.Quantity, then.Quantity))
		}
	}
	for _, line := range before.Lines {
		if _, gone := had[line.ID]; gone && line.Quantity != 0 {
			said = append(said, say("%s: sekarang %d, sebelumnya %d", "%s: %d now, %d before", line.Title, int64(0), line.Quantity))
		}
	}
	if now, then, changed := differs(c.Total, before.Total); changed {
		said = append(said, say("Total di toko sekarang %s, sebelumnya %s", "The total at the shop is %s now, and was %s", amount(currency, now), amount(currency, then)))
	}
	if now, then, changed := differs(c.GivenBack, before.GivenBack); changed {
		said = append(said, say("Uang yang dikembalikan toko sekarang %s, sebelumnya %s", "The shop has given back %s now, and %s before", amount(currency, now), amount(currency, then)))
	}
	return said
}

// review looks at the orders that have changed at the shop since a sales order was made of them. One that was cancelled
// there is cancelled here if nothing has happened with it yet. Anything else is for somebody to decide: nothing is
// credited, paid or changed by itself.
func (r *run) review(ctx context.Context) error {
	changed, err := r.queries.ShopOrdersToReview(ctx, sqlc.ShopOrdersToReviewParams{ConnectionID: r.connection, CompanyID: r.company})
	if err != nil {
		return fmt.Errorf("look for changed orders: %w", err)
	}
	byID := map[int64]sqlc.MarketplaceOrder{}
	ids := make([]int64, len(changed))
	for i, order := range changed {
		ids[i], byID[order.ID] = order.ID, order
	}
	return r.oneByOne(ctx, ids, 1, func(ctx context.Context, id int64) error { return r.reviewOne(ctx, byID[id]) })
}

func (r *run) reviewOne(ctx context.Context, row sqlc.MarketplaceOrder) error {
	var order connectors.ShopOrder
	var before content
	if err := json.Unmarshal(row.Snapshot, &order); err != nil {
		return fmt.Errorf("read order: %w", err)
	}
	if err := json.Unmarshal(row.Settled, &before); err != nil {
		return fmt.Errorf("read what was settled: %w", err)
	}
	now := contentOf(order, row.CancelledAt.Valid, before)
	result := sqlc.ShopOrderReviewedParams{State: row.State, Problem: row.Problem, ID: row.ID, CompanyID: row.CompanyID, Seen: row.RemoteUpdatedAt, Cancelled: now.Cancelled}
	settle := func(state string) { result.State, result.Problem, result.Settled = state, "", written(now) }
	changes := now.changes(before, row.Currency)
	problem := func(text string) {
		result.State, result.Problem = Problem, strings.Join(append([]string{text}, changes...), "\n")
	}
	switch {
	case now.Cancelled && !before.Cancelled:
		sale, err := r.queries.SalesOrderOfShop(ctx, sqlc.SalesOrderOfShopParams{ID: row.SalesOrderID.Int64, CompanyID: r.company})
		if err != nil {
			return fmt.Errorf("read sales order: %w", err)
		}
		if sale.Status != string(orders.SalesOrderStatusCancelled) && !sale.Invoiced {
			_, err = r.sales.CancelUntouched(ctx, r.company, row.SalesOrderID.Int64, r.actor, say("Dibatalkan di toko: %s", "Cancelled at the shop: %s", row.Name))
			if err != nil && !errors.Is(err, orders.ErrInvalidStatus) { // ErrHasDeliveries is one of those
				return fmt.Errorf("cancel sales order: %w", err)
			}
			if err == nil {
				r.note(ctx, "cancel", row.ID, map[string]any{"sales_order_id": row.SalesOrderID.Int64, "order": row.RemoteID})
			}
		}
		switch {
		case sale.Invoiced:
			problem(say("Pesanan ini dibatalkan di toko, tetapi di sini sudah ada fakturnya", "This order was cancelled at the shop, but there is an invoice for it here"))
		case err != nil:
			problem(say("Pesanan ini dibatalkan di toko, tetapi di sini barangnya sudah disiapkan atau dikirim", "This order was cancelled at the shop, but here its goods are being delivered or have left"))
		default:
			settle(Cancelled)
		}
	case row.State == Cancelled: // the money goes back after an order was cancelled, and there is nothing to do about it here
		settle(Cancelled)
	case len(changes) == 0 && row.State == Problem && !now.Cancelled: // it was changed back
		settle(Imported)
	case len(changes) > 0:
		problem(say("Pesanan ini berubah di toko; sesuaikan pesanan penjualannya", "This order has changed at the shop; adjust its sales order"))
	}
	if err := r.queries.ShopOrderReviewed(ctx, result); err != nil {
		return fmt.Errorf("store review: %w", err)
	}
	return nil
}

// productsOf returns which products here the lines of an order are, by their numbers: as they were when it was taken over,
// and as they are mapped now for those that were not.
func (r *run) productsOf(ctx context.Context, order connectors.ShopOrder, before content) (map[string]int64, error) {
	products := map[string]int64{}
	var missing []string
	for _, line := range order.Lines {
		if _, known := before.Products[line.VariantID]; !known && line.VariantID != "" {
			missing = append(missing, line.VariantID)
		}
	}
	maps.Copy(products, before.Products)
	if len(missing) > 0 {
		rows, err := r.queries.MappedProducts(ctx, sqlc.MappedProductsParams{ConnectionID: r.connection, CompanyID: r.company, Variants: missing})
		if err != nil {
			return nil, fmt.Errorf("read mappings: %w", err)
		}
		for _, row := range rows {
			products[row.VariantID] = row.ProductID
		}
	}
	return products, nil
}
