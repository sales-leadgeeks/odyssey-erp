package marketplace

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/odyssey-erp/odyssey-erp/internal/connectors"
	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/sales/customers"
	"github.com/odyssey-erp/odyssey-erp/internal/sales/orders"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
)

// What keeps an order from becoming a sales order until somebody does something. Each comes as a *Trouble, with a text
// for people. Any other error is one of ours, after which it is tried again.
var (
	// ErrMappingMissing: a customer, a product, the warehouse or the product for shipping is not named.
	ErrMappingMissing = errors.New("marketplace: something of the shop is not mapped")
	// ErrConfiguration: the user in whose name the worker acts is not there.
	ErrConfiguration = errors.New("marketplace: the worker has no user to act for")
	// ErrInvalidPayload: the order makes no sense, or the sales module refuses it.
	ErrInvalidPayload = errors.New("marketplace: the order cannot be taken over")
	// ErrAmounts: the sales order would come to something else than the shop has asked for.
	ErrAmounts = errors.New("marketplace: the amounts differ")
)

// Trouble is something that somebody has to deal with.
type Trouble struct {
	Kind error
	Text string // in both languages; a line for each
}

func (t *Trouble) Error() string { return t.Kind.Error() + ": " + t.Text }
func (t *Trouble) Unwrap() error { return t.Kind }

func trouble(kind error, indonesian, english string, args ...any) error {
	return &Trouble{Kind: kind, Text: say(indonesian, english, args...)}
}

// The numbers with which people say who an order without an account belongs to, and from which warehouse is shipped.
const (
	guest            = "guest"
	defaultWarehouse = "default"
)

// SalesOrders makes sales orders. *orders.Service is one.
type SalesOrders interface {
	// CreateWithMapping makes an order and notes in the same transaction that it is the one of the shop. A second one for the
	// same order of the shop violates orders.MarketplaceRemoteMappingConstraint.
	CreateWithMapping(ctx context.Context, req orders.CreateSalesOrderRequest, createdBy int64, m orders.ExternalOrderMapping) (*orders.SalesOrder, error)
}

// Records knows what is here.
type Records interface {
	// Mapped returns the record that a shop knows under a number, or pgx.ErrNoRows.
	Mapped(ctx context.Context, companyID, connectionID int64, kind, remoteID string) (int64, error)
	// Product returns a product that the company may sell, or pgx.ErrNoRows.
	Product(ctx context.Context, companyID, productID int64) (Product, error)
}

// Product is a product to sell.
type Product struct {
	SKU, Unit string
	Active    bool
}

// SystemUser says whether a user exists and is active. app.SystemUserChecker is one.
type SystemUser interface {
	UserIsActive(ctx context.Context, userID int64) (bool, error)
}

// Importer makes sales orders of the orders of shops.
type Importer struct {
	sales        SalesOrders
	records      Records
	users        SystemUser
	systemUserID int64
}

// NewImporter returns an importer that acts in the name of the system user of the worker.
func NewImporter(sales SalesOrders, records Records, users SystemUser, systemUserID int64) *Importer {
	return &Importer{sales: sales, records: records, users: users, systemUserID: systemUserID}
}

// Terms is what a company has said about the orders of a shop.
type Terms struct {
	ShippingProductID int64      // 0: none
	Tolerance         fx.Decimal // by which total and tax may differ
}

// Taken is a sales order that was made of an order of a shop, now or before.
type Taken struct {
	SalesOrderID int64
	Products     map[string]int64 // by the number of the variant
	Before       bool             // it was there already
}

// Note writes down what follows from a new sales order, in the transaction that makes it: there is no order without it.
type Note func(ctx context.Context, db sqlc.DBTX, taken Taken) error

// Import makes a draft of a sales order, once. It never puts something in the place of what it does not know: customer (or
// the one for guests), products and the warehouse have to be mapped, and total and tax have to be those of the shop.
func (i *Importer) Import(ctx context.Context, companyID, connectionID int64, order connectors.ShopOrder, terms Terms, note Note) (Taken, error) {
	taken := Taken{Products: map[string]int64{}}
	mapped := func(kind, remoteID string) (id int64, found bool, err error) {
		id, err = i.records.Mapped(ctx, companyID, connectionID, kind, remoteID)
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, false, nil
		}
		if err != nil {
			return 0, false, fmt.Errorf("marketplace: look for the mapping of %s %s: %w", kind, remoteID, err)
		}
		return id, true, nil
	}
	if order.ID == "" {
		return taken, trouble(ErrInvalidPayload, "Pesanan ini tidak punya nomor", "This order has no number")
	}
	var err error
	var found bool
	if taken.SalesOrderID, found, err = mapped("order", order.ID); err != nil || found {
		taken.Before = found
		return taken, err
	}

	active := false
	if i.systemUserID > 0 {
		if active, err = i.users.UserIsActive(ctx, i.systemUserID); err != nil {
			return taken, fmt.Errorf("marketplace: check the system user: %w", err)
		}
	}
	if !active {
		return taken, trouble(ErrConfiguration, "Pengguna sistem worker (WORKER_SYSTEM_USER_ID) tidak ada atau tidak aktif", "The system user of the worker (WORKER_SYSTEM_USER_ID) does not exist or is not active")
	}

	// All that is missing is said at once.
	var missing []string
	miss := func(indonesian, english string, args ...any) {
		missing = append(missing, say(indonesian, english, args...))
	}
	who := order.CustomerID
	if who == "" {
		who = guest
	}
	customerID, found, err := mapped("customer", who)
	if err != nil {
		return taken, err
	}
	if !found && who == guest {
		miss("Pelanggan tanpa akun belum dipetakan (nomor guest)", "Customers without an account are not mapped yet (number guest)")
	} else if !found {
		miss("Pelanggan toko nomor %s belum dipetakan", "The customer of the shop with number %s is not mapped", who)
	}
	warehouseID, found, err := mapped("warehouse", defaultWarehouse)
	if err != nil {
		return taken, err
	}
	if !found {
		miss("Gudang pengiriman belum dipetakan (nomor default)", "The warehouse that ships is not mapped yet (number default)")
	}

	req := orders.CreateSalesOrderRequest{CompanyID: companyID, CustomerID: customerID, OrderDate: shared.BusinessDate(order.OrderedAt), Currency: order.Currency, Notes: &order.Name}
	var total, tax fx.Decimal
	add := func(line connectors.ShopLine, productID int64) error {
		product, err := i.records.Product(ctx, companyID, productID)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("marketplace: look for product %d: %w", productID, err)
		}
		if err != nil || !product.Active {
			miss("Produk untuk %s tidak aktif di sini: %s", "The product for %s is not active here: %s", line.Title, product.SKU)
			return nil
		}
		parts := represent(line, order.TaxesIncluded)
		if parts == nil {
			return trouble(ErrInvalidPayload, "Jumlah untuk %s tidak masuk akal", "The amounts of %s make no sense", line.Title)
		}
		title := line.Title
		for _, p := range parts {
			req.Lines = append(req.Lines, orders.CreateSalesOrderLineReq{ProductID: productID, FulfillmentWarehouseID: warehouseID, Description: &title, Quantity: float64(p.quantity), UOM: product.Unit,
				UnitPrice: p.price.Float64(), DiscountPercent: p.discount.Float64(), TaxPercent: p.rate.Float64(), LineOrder: len(req.Lines) + 1})
		}
		t, x := sums(parts)
		total, tax = total.Add(t), tax.Add(x)
		return nil
	}
	if len(order.Lines) == 0 {
		return taken, trouble(ErrInvalidPayload, "Pesanan ini tidak punya baris", "This order has no lines")
	}
	for _, line := range order.Lines {
		switch {
		case line.Ordered <= 0 || line.Quantity < 0 || line.Quantity > line.Ordered:
			return taken, trouble(ErrInvalidPayload, "Jumlah barang %s tidak masuk akal", "The quantity of %s makes no sense", line.Title)
		case line.Quantity == 0: // it was taken off the order
			continue
		case line.VariantID == "":
			miss("%s bukan produk toko, jadi tidak dapat dipetakan; buat pesanannya sendiri", "%s is no product of the shop, so it cannot be mapped; enter the order by hand", line.Title)
			continue
		}
		productID, found, err := mapped("product", line.VariantID)
		if err != nil {
			return taken, err
		}
		if !found {
			miss("%s belum dipetakan: varian nomor %s", "%s is not mapped: variant number %s", line.Title, line.VariantID)
			continue
		}
		taken.Products[line.VariantID] = productID
		if err := add(line, productID); err != nil {
			return taken, err
		}
	}
	for _, charge := range order.Shipping {
		if number(charge.Price).Cmp(number(charge.Discount)) == 0 { // it costs nothing
			continue
		}
		if terms.ShippingProductID == 0 {
			miss("Pilih produk untuk ongkos kirim pada koneksi toko ini", "Choose a product for the cost of shipping on the connection of this shop")
			break
		}
		if err := add(charge, terms.ShippingProductID); err != nil {
			return taken, err
		}
	}
	if len(missing) > 0 {
		return taken, &Trouble{Kind: ErrMappingMissing, Text: strings.Join(missing, "\n")}
	}
	if len(req.Lines) == 0 {
		return taken, errNothingLeft
	}
	if err := differ(order, total, tax, terms.Tolerance); err != nil {
		return taken, err
	}

	mapping := orders.ExternalOrderMapping{ConnectionID: connectionID, RemoteEntityType: "order", RemoteEntityID: order.ID}
	if note != nil {
		mapping.Note = func(ctx context.Context, db sqlc.DBTX, id int64) error {
			taken.SalesOrderID = id
			return note(ctx, db, taken)
		}
	}
	made, err := i.sales.CreateWithMapping(ctx, req, i.systemUserID, mapping)
	if refused := (*pgconn.PgError)(nil); errors.As(err, &refused) && refused.Code == "23505" && refused.ConstraintName == orders.MarketplaceRemoteMappingConstraint {
		// Somebody else was faster.
		if taken.SalesOrderID, found, err = mapped("order", order.ID); err == nil && !found {
			err = fmt.Errorf("marketplace: order %s was taken over, and is not", order.ID)
		}
		taken.Before = true
		return taken, err
	}
	var invalid *shared.ValidationError
	switch {
	case errors.Is(err, customers.ErrInactive):
		return taken, trouble(ErrInvalidPayload, "Pelanggan yang dipetakan tidak aktif", "The customer that it is mapped to is not active")
	case errors.As(err, &invalid), errors.Is(err, shared.ErrValidation):
		return taken, trouble(ErrInvalidPayload, "Modul penjualan menolaknya: %s", "The sales module refuses it: %s", shared.UserMessage(err))
	case err != nil:
		return taken, fmt.Errorf("marketplace: make a sales order of order %s: %w", order.ID, err)
	}
	taken.SalesOrderID = made.ID
	return taken, nil
}

// errNothingLeft is an order of which everything was taken off.
var errNothingLeft = &Trouble{Kind: ErrInvalidPayload, Text: say("Tidak ada lagi barang pada pesanan ini", "Nothing is left on this order")}

// differ compares what the sales order would come to with the shop.
func differ(order connectors.ShopOrder, total, tax, tolerance fx.Decimal) error {
	said := func(indonesian, english string, here, there fx.Decimal) string {
		return say(indonesian, english, amount(order.Currency, here), amount(order.Currency, there), amount(order.Currency, distance(here, there)))
	}
	var texts []string
	if there := number(order.Total); distance(total, there).Cmp(tolerance) > 0 {
		texts = append(texts, said("Totalnya di sini akan menjadi %s, di toko %s: selisih %s", "The total would be %s here and is %s at the shop: %s apart", total, there))
	}
	if there := number(order.Tax); distance(tax, there).Cmp(tolerance) > 0 {
		texts = append(texts, said("Pajaknya di sini akan menjadi %s, di toko %s: selisih %s", "The tax would be %s here and is %s at the shop: %s apart", tax, there))
	}
	if texts == nil {
		return nil
	}
	return &Trouble{Kind: ErrAmounts, Text: strings.Join(texts, "\n")}
}
