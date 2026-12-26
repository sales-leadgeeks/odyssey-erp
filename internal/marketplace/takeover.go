package marketplace

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"

	"github.com/odyssey-erp/odyssey-erp/internal/connectors"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
)

// imports makes sales orders of the orders that wait, the oldest first. A backlog leaves time for the rest.
func (r *run) imports(ctx context.Context) error {
	waiting, err := r.queries.ShopOrdersToImport(ctx, sqlc.ShopOrdersToImportParams{ConnectionID: r.connection, CompanyID: r.company})
	if err != nil {
		return fmt.Errorf("look for waiting orders: %w", err)
	}
	return r.oneByOne(ctx, waiting, 0.5, r.importOne)
}

func (r *run) order(ctx context.Context, id int64) (sqlc.MarketplaceOrder, connectors.ShopOrder, error) {
	var order connectors.ShopOrder
	row, err := r.queries.ShopOrder(ctx, sqlc.ShopOrderParams{ID: id, CompanyID: r.company})
	if err == nil {
		err = json.Unmarshal(row.Snapshot, &order)
	}
	if err != nil {
		return row, order, fmt.Errorf("read order: %w", err)
	}
	return row, order, nil
}

// importOne asks the shop for the order first. What a notice has said may be old: earlier releases have held some of them
// and thrown others away.
func (r *run) importOne(ctx context.Context, id int64) error {
	row, _, err := r.order(ctx, id)
	if err != nil {
		return err
	}
	decide := func(state, why string) error {
		if _, err := r.queries.ShopOrderDecided(ctx, sqlc.ShopOrderDecidedParams{State: state, Problem: why, ID: id, CompanyID: r.company}); err != nil {
			return fmt.Errorf("store decision: %w", err)
		}
		return nil
	}
	fresh, err := r.shop.Order(ctx, row.RemoteID)
	if errors.Is(err, connectors.ErrShopLacks) {
		return decide(Problem, say("Toko tidak mengenal pesanan ini lagi, atau aplikasi ini tidak boleh membaca pesanan yang lebih tua dari 60 hari", "The shop does not know this order any more, or this app may not read orders that are older than 60 days"))
	}
	if err != nil {
		return asked(err)
	}
	if err := store(ctx, r.pool, r.company, r.connection, fresh); err != nil {
		return err
	}
	row, order, err := r.order(ctx, id)
	if err != nil {
		return err
	}
	switch {
	case row.State != Waiting || row.CancelledAt.Valid: // it is not any more
		return nil
	case order.Test:
		return decide(Skipped, say("Pesanan uji", "A test order"))
	case order.Shipped && !row.Wanted:
		return decide(Skipped, say("Toko sudah mengirim seluruh pesanan ini", "The shop has shipped all of this order already"))
	case order.PartlyShipped && !row.Wanted:
		return decide(Problem, say("Toko sudah mengirim sebagian pesanan ini. Coba lagi bila pesanan penjualannya tetap untuk semuanya", "The shop has shipped a part of this order already. Try again if there should be a sales order for all of it nevertheless"))
	}
	taken, err := r.importer.Import(ctx, r.company, r.connection, order, Terms{ShippingProductID: r.settings.ShippingProductID.Int64, Tolerance: number(r.settings.Allowed)})
	var trouble *Trouble
	switch {
	case errors.Is(err, errNothingLeft):
		return decide(Skipped, errNothingLeft.Text)
	case errors.As(err, &trouble):
		return decide(Problem, trouble.Text)
	case err != nil:
		return err
	}
	done, err := r.queries.ShopOrderImported(ctx, sqlc.ShopOrderImportedParams{SalesOrderID: taken.SalesOrderID, Settled: written(contentOf(order, false, content{Products: taken.Products, Shipping: r.settings.ShippingProductID.Int64})), Seen: row.RemoteUpdatedAt, ID: id, CompanyID: r.company})
	if err != nil {
		return fmt.Errorf("store sales order: %w", err)
	}
	if done > 0 {
		r.note(ctx, "import", id, map[string]any{"sales_order_id": taken.SalesOrderID, "order": row.RemoteID, "connection": r.connection})
		r.logger.InfoContext(ctx, "order of a shop was taken over", slog.Int64("company_id", r.company), slog.Int64("connection_id", r.connection), slog.String("remote_order_id", row.RemoteID), slog.Int64("sales_order_id", taken.SalesOrderID))
	}
	return nil
}
