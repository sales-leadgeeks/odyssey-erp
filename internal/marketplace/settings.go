package marketplace

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/connectors"
	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
)

// Settings is what a company lets each of its shops do. It implements connectors.ShopSettings, whose page shows it.
type Settings struct {
	pool    *pgxpool.Pool
	queries *sqlc.Queries
	shops   Shops
}

// NewSettings returns the settings of shops.
func NewSettings(pool *pgxpool.Pool, shops Shops) *Settings {
	return &Settings{pool: pool, queries: sqlc.New(pool), shops: shops}
}

var _ connectors.ShopSettings = (*Settings)(nil)

// SettingsView is what the page of a connection shows. The first part is as somebody typed it.
type SettingsView struct {
	ImportOrders, SendShipments, TellCustomers, SendStock    bool
	ImportFrom, Tolerance, ShippingSKU, LocationID, KeepBack string
	RanAt, PausedUntil                                       *time.Time
	Trouble                                                  string
	Waiting, Problems                                        int64
	Stock                                                    []sqlc.ShopStockTroublesRow
	Orders                                                   []FailingOrder
	Today                                                    string
}

// FailingOrder is an order about which the shop fails or refuses something.
type FailingOrder struct {
	sqlc.ShopOrderTroublesRow
	Troubles []string
}

func orNil(t pgtype.Timestamptz) *time.Time {
	if !t.Valid {
		return nil
	}
	return &t.Time
}

// Show implements connectors.ShopSettings.
func (s *Settings) Show(ctx context.Context, companyID, connectionID int64, typed url.Values) (any, error) {
	row, err := s.queries.ShopSettings(ctx, sqlc.ShopSettingsParams{ConnectionID: connectionID, CompanyID: companyID})
	if errors.Is(err, pgx.ErrNoRows) {
		row.Allowed = "0.00"
	} else if err != nil {
		return nil, fmt.Errorf("marketplace: read settings: %w", err)
	}
	view := SettingsView{ImportOrders: row.ImportOrders, SendShipments: row.SendShipments, TellCustomers: row.TellCustomers, SendStock: row.SendStock,
		Tolerance: row.Allowed, ShippingSKU: row.ShippingSku, LocationID: row.LocationID, KeepBack: strconv.Itoa(int(row.KeepBack)),
		RanAt: orNil(row.RanAt), PausedUntil: orNil(row.PausedUntil), Trouble: row.Trouble, Today: shared.BusinessToday().Format(time.DateOnly)}
	if row.ImportFrom.Valid {
		view.ImportFrom = row.ImportFrom.Time.Format(time.DateOnly)
	}
	if view.PausedUntil != nil && view.PausedUntil.Before(time.Now()) {
		view.PausedUntil = nil
	}
	if typed != nil {
		view.ImportOrders, view.SendShipments, view.TellCustomers, view.SendStock = typed.Get("import_orders") != "", typed.Get("send_shipments") != "", typed.Get("tell_customers") != "", typed.Get("send_stock") != ""
		view.ImportFrom, view.Tolerance, view.ShippingSKU, view.LocationID, view.KeepBack = typed.Get("import_from"), typed.Get("tolerance"), typed.Get("shipping_sku"), typed.Get("place"), typed.Get("keep_back")
	}
	counts, err := s.queries.ShopOrderCounts(ctx, companyID)
	if err != nil {
		return nil, fmt.Errorf("marketplace: count orders: %w", err)
	}
	for _, count := range counts {
		if count.ConnectionID == connectionID && count.State == Waiting {
			view.Waiting = count.Orders
		}
		if count.ConnectionID == connectionID && count.State == Problem {
			view.Problems = count.Orders
		}
	}
	if view.Stock, err = s.queries.ShopStockTroubles(ctx, sqlc.ShopStockTroublesParams{ConnectionID: connectionID, CompanyID: companyID}); err != nil {
		return nil, fmt.Errorf("marketplace: read stock: %w", err)
	}
	failing, err := s.queries.ShopOrderTroubles(ctx, sqlc.ShopOrderTroublesParams{ConnectionID: connectionID, CompanyID: companyID})
	if err != nil {
		return nil, fmt.Errorf("marketplace: read orders: %w", err)
	}
	for _, order := range failing {
		view.Orders = append(view.Orders, FailingOrder{order, sentences(order.Trouble)})
	}
	return view, nil
}

func invalid(indonesian, english string, args ...any) error {
	return shared.NewValidationError("", say(indonesian, english, args...))
}

// Save implements connectors.ShopSettings.
func (s *Settings) Save(ctx context.Context, companyID, actorID, connectionID int64, form url.Values) error {
	text := func(name string) string { return strings.TrimSpace(form.Get(name)) }
	on := func(name string) bool { return form.Get(name) != "" }
	to := sqlc.SaveShopSettingsParams{ConnectionID: connectionID, CompanyID: companyID, ImportOrders: on("import_orders"), SendShipments: on("send_shipments"), TellCustomers: on("tell_customers"), SendStock: on("send_stock"), LocationID: text("place"), Tolerance: "0"}
	if from := text("import_from"); from != "" {
		day, err := time.Parse(time.DateOnly, from)
		if err != nil || day.Year() < 2000 || day.Year() > 2200 {
			return invalid("Tanggal mulai tidak dapat dibaca", "The day to begin with cannot be read")
		}
		to.ImportFrom = pgtype.Date{Time: day, Valid: true}
	} else if to.ImportOrders {
		return invalid("Pilih sejak tanggal berapa pesanan toko diambil", "Choose from which day the orders of the shop are taken over")
	}
	if typed := text("tolerance"); typed != "" {
		value, err := shared.ParseMoneyText(typed)
		if err != nil {
			return invalid("Selisih yang diterima bukan jumlah", "The difference that is accepted is no amount")
		}
		if d := number(value); d.Cmp(fx.Decimal{}) < 0 || d.Cmp(whole(1_000_000)) > 0 || d.Round(2).Cmp(d) != 0 {
			return invalid("Selisih yang diterima: 0 sampai 1000000, paling banyak dua desimal", "The difference that is accepted: 0 to 1000000, with at most two decimals")
		}
		to.Tolerance = value
	}
	if typed := text("keep_back"); typed != "" {
		pieces, err := strconv.ParseInt(typed, 10, 32)
		if err != nil || pieces < 0 {
			return invalid("Jumlah yang disisihkan harus bilangan bulat", "The number of pieces to keep back has to be a whole number")
		}
		to.KeepBack = int32(pieces)
	}
	if sku := text("shipping_sku"); sku != "" {
		product, err := s.queries.RecordToMap(ctx, sqlc.RecordToMapParams{Kind: "product", Code: sku, CompanyID: companyID})
		if errors.Is(err, pgx.ErrNoRows) {
			return invalid("Produk %s tidak ditemukan", "Product %s was not found", sku)
		}
		if err != nil {
			return fmt.Errorf("marketplace: look for the product: %w", err)
		}
		to.ShippingProductID = pgtype.Int8{Int64: product, Valid: true}
	}
	if to.SendStock && to.LocationID == "" {
		return invalid("Isi nomor lokasi toko yang stoknya dikirim", "Enter the number of the place of the shop whose stock is sent")
	}
	before, err := s.queries.ShopSettings(ctx, sqlc.ShopSettingsParams{ConnectionID: connectionID, CompanyID: companyID})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("marketplace: read settings: %w", err)
	}
	if to.ImportOrders && !before.ImportOrders {
		if err := s.queries.OpenShopSettings(ctx, sqlc.OpenShopSettingsParams{ConnectionID: connectionID, CompanyID: companyID}); err != nil {
			return fmt.Errorf("marketplace: open settings: %w", err)
		}
		if same, err := sameShop(ctx, s.queries, s.shops, companyID, connectionID); err != nil {
			return fmt.Errorf("marketplace: %w", err)
		} else if same != "" {
			return shared.NewValidationError("", same)
		}
	}
	if to.SendStock && (!before.SendStock || before.LocationID != to.LocationID) {
		if err := s.checkPlace(ctx, companyID, connectionID, to.LocationID); err != nil {
			return err
		}
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := s.queries.WithTx(tx)
		if err := q.OpenShopSettings(ctx, sqlc.OpenShopSettingsParams{ConnectionID: connectionID, CompanyID: companyID}); err != nil {
			return fmt.Errorf("marketplace: open settings: %w", err)
		}
		was, err := q.LockShopSettings(ctx, sqlc.LockShopSettingsParams{ConnectionID: connectionID, CompanyID: companyID})
		if errors.Is(err, pgx.ErrNoRows) {
			return connectors.ErrConnectionNotFound
		}
		if err != nil {
			return fmt.Errorf("marketplace: lock settings: %w", err)
		}
		if err := q.SaveShopSettings(ctx, to); err != nil {
			return fmt.Errorf("marketplace: save settings: %w", err)
		}
		from := ""
		if to.ImportFrom.Valid {
			from = to.ImportFrom.Time.Format(time.DateOnly)
		}
		return shared.RecordAudit(ctx, tx, shared.AuditLog{CompanyID: companyID, ActorID: actorID, Action: "marketplace", Entity: "connection", EntityID: strconv.FormatInt(connectionID, 10), Meta: map[string]any{
			"import_orders": to.ImportOrders, "import_orders_before": was.ImportOrders, "import_from": from, "tolerance": to.Tolerance, "shipping_product_id": to.ShippingProductID.Int64,
			"send_shipments": to.SendShipments, "send_shipments_before": was.SendShipments, "tell_customers": to.TellCustomers, "send_stock": to.SendStock, "send_stock_before": was.SendStock, "place": to.LocationID, "keep_back": to.KeepBack}})
	})
}

// checkPlace asks the shop whether it has a place, and says which ones it has if not.
func (s *Settings) checkPlace(ctx context.Context, companyID, connectionID int64, place string) error {
	shop, err := s.shops.Shop(ctx, companyID, connectionID)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second) // somebody is waiting
	defer cancel()
	places, err := shop.Locations(ctx)
	if err != nil {
		return fmt.Errorf("%w: %w", connectors.ErrProviderFailed, err)
	}
	var names []string
	for _, known := range places {
		if known.ID == place {
			return nil
		}
		names = append(names, known.ID+" "+known.Name)
	}
	return invalid("Toko tidak punya lokasi ini. Lokasinya: %s", "The shop has no such place. It has: %s", strings.Join(names, ", "))
}

// Resume implements connectors.ShopSettings.
func (s *Settings) Resume(ctx context.Context, companyID, actorID, connectionID int64) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		done, err := s.queries.WithTx(tx).ResumeShop(ctx, sqlc.ResumeShopParams{ConnectionID: connectionID, CompanyID: companyID})
		if err != nil {
			return fmt.Errorf("marketplace: resume: %w", err)
		}
		if done == 0 {
			return connectors.ErrNothingToDo
		}
		return shared.RecordAudit(ctx, tx, shared.AuditLog{CompanyID: companyID, ActorID: actorID, Action: "resume", Entity: "connection", EntityID: strconv.FormatInt(connectionID, 10), Meta: map[string]any{}})
	})
}
