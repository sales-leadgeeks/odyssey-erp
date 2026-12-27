package marketplace

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/connectors"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
)

// stock tells the shop how many pieces of the mapped products can still be sold, where that is not what it was told last.
// It is the number that counts and not a difference, so telling it twice does no harm.
func (r *run) stock(ctx context.Context) error {
	if !r.settings.SendStock {
		return nil
	}
	if _, err := r.importer.records.Mapped(ctx, r.company, r.connection, "warehouse", defaultWarehouse); errors.Is(err, pgx.ErrNoRows) {
		r.trouble = say("Stok tidak dikirim: petakan dulu gudang pengiriman (nomor default)", "Stock is not sent: map the warehouse that ships first (number default)")
		return nil
	} else if err != nil {
		return fmt.Errorf("look for the warehouse: %w", err)
	}
	for refused := 0; ; {
		// Again and again in small parts, so that what is told is not older than some seconds.
		changed, err := r.queries.ShopStock(ctx, sqlc.ShopStockParams{ConnectionID: r.connection, CompanyID: r.company, LocationID: r.settings.LocationID, KeepBack: int64(r.settings.KeepBack)})
		if err != nil {
			return fmt.Errorf("count stock: %w", err)
		}
		for _, product := range changed {
			if ctx.Err() != nil || r.late(1) || refused >= refusals {
				return nil
			}
			err := r.tellStock(ctx, product)
			note := func() error {
				if err := r.queries.ShopRefusedStock(context.WithoutCancel(ctx), sqlc.ShopRefusedStockParams{ProductID: product.ProductID, VariantID: product.VariantID, LocationID: r.settings.LocationID, Trouble: shared.CleanText(err.Error(), 500), ConnectionID: r.connection, CompanyID: r.company}); err != nil {
					return fmt.Errorf("store refusal: %w", err)
				}
				return nil
			}
			var one broken
			switch {
			case err == nil:
				refused, r.failing = 0, 0
			case errors.As(err, &one):
				if err := r.blame(ctx, product.Sku, one, note); err != nil {
					return err
				}
			case refusedOnly(err), errors.Is(err, connectors.ErrShopUnreadable):
				refused, r.failing = refused+1, 0
				if err := note(); err != nil {
					return err
				}
			default:
				return err
			}
		}
		if len(changed) == 0 {
			return nil
		}
	}
}

func (r *run) tellStock(ctx context.Context, product sqlc.ShopStockRow) error {
	if product.Item == "" {
		var err error
		if product.Item, err = r.shop.StockItem(ctx, product.VariantID); err != nil {
			return asked(err)
		}
	}
	if err := r.shop.SetStock(ctx, r.settings.LocationID, product.Item, product.Quantity); err != nil {
		return asked(err)
	}
	return r.queries.ShopKnowsStock(ctx, sqlc.ShopKnowsStockParams{ProductID: product.ProductID, VariantID: product.VariantID, Item: product.Item, LocationID: r.settings.LocationID, Quantity: product.Quantity, ConnectionID: r.connection, CompanyID: r.company})
}
