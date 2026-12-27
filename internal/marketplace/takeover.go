package marketplace

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/odyssey-erp/odyssey-erp/internal/connectors"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
)

// imports makes sales orders of the orders that wait, the oldest first. A backlog leaves time for the rest.
func (r *run) imports(ctx context.Context) error {
	if !r.settings.ImportOrders {
		return nil
	}
	if same, err := sameShop(ctx, r.queries, r.shops, r.company, r.connection); err != nil {
		return err
	} else if same != "" {
		r.trouble = same
		return nil
	}
	waiting, err := r.queries.ShopOrdersToImport(ctx, sqlc.ShopOrdersToImportParams{ConnectionID: r.connection, CompanyID: r.company})
	if err != nil {
		return fmt.Errorf("look for waiting orders: %w", err)
	}
	return r.oneByOne(ctx, waiting, 0.5, r.importOne)
}

// sameShop says that another connection takes over the orders of the shop, if one does: they would come twice.
func sameShop(ctx context.Context, q *sqlc.Queries, shops Shops, companyID, connectionID int64) (string, error) {
	others, err := q.ShopsBefore(ctx, sqlc.ShopsBeforeParams{ConnectionID: connectionID, CompanyID: companyID})
	if err != nil || len(others) == 0 {
		return "", err
	}
	other, err := shops.SameShop(ctx, companyID, connectionID, others)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("look for the same shop: %w", err)
	}
	return say("Pesanan toko ini sudah diambil lewat koneksi %s, dan akan datang dua kali. Pakai koneksi itu, dan ganti rahasianya bila perlu", "The orders of this shop are taken over through the connection %s already, and would come twice. Use that one, and replace its secret if necessary", other.Name), nil
}

// errDecided is returned when an order was cancelled or left out while a sales order was made of it.
var errDecided = errors.New("marketplace: the order does not wait any more")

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
	terms := Terms{ShippingProductID: r.settings.ShippingProductID.Int64, Tolerance: number(r.settings.Allowed)}
	taken, err := r.importer.Import(ctx, r.company, r.connection, order, terms, func(ctx context.Context, db sqlc.DBTX, taken Taken) error {
		return r.taken(ctx, db, row, taken, contentOf(order, false, content{Products: taken.Products, Shipping: terms.ShippingProductID}), row.RemoteUpdatedAt)
	})
	if err == nil && taken.Before {
		// Something else has made it, and nobody knows what it was made of: the review shows everything.
		err = pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
			return r.taken(ctx, tx, row, taken, content{Total: "0", GivenBack: "0", Shipping: terms.ShippingProductID}, atOrNever(nil))
		})
	}
	var trouble *Trouble
	switch {
	case errors.Is(err, errDecided):
		return nil
	case errors.Is(err, errNothingLeft):
		return decide(Skipped, errNothingLeft.Text)
	case errors.As(err, &trouble):
		return decide(Problem, trouble.Text)
	case err != nil:
		return err
	}
	r.logger.InfoContext(ctx, "order of a shop was taken over", slog.Int64("company_id", r.company), slog.Int64("connection_id", r.connection), slog.String("remote_order_id", row.RemoteID), slog.Int64("sales_order_id", taken.SalesOrderID))
	return nil
}

// taken notes that there is a sales order for an order of the shop. If it is not to have one any more, it returns errDecided,
// and what was done in the same transaction is undone.
func (r *run) taken(ctx context.Context, db sqlc.DBTX, row sqlc.MarketplaceOrder, taken Taken, settled content, seen pgtype.Timestamptz) error {
	done, err := sqlc.New(db).ShopOrderImported(ctx, sqlc.ShopOrderImportedParams{SalesOrderID: taken.SalesOrderID, Settled: written(settled), Seen: seen, ID: row.ID, CompanyID: r.company})
	if err != nil {
		return fmt.Errorf("store sales order: %w", err)
	}
	if done == 0 {
		return errDecided
	}
	return shared.RecordAudit(ctx, db, shared.AuditLog{CompanyID: r.company, ActorID: r.actor, Action: "import", Entity: "marketplace_order", EntityID: strconv.FormatInt(row.ID, 10), Meta: map[string]any{"sales_order_id": taken.SalesOrderID, "order": row.RemoteID, "connection": r.connection}})
}
