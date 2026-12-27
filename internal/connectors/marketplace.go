package connectors

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// Marketplace is what the adapter of a shop can do besides its notices. Numbers of the shop are texts.
type Marketplace interface {
	// ReadOrder reads an order as a notice or FetchOrder has it.
	ReadOrder(payload []byte) (ShopOrder, error)
	// FetchOrder returns an order as it is now, or ErrShopLacks.
	FetchOrder(ctx context.Context, conn *Connection, orderID string) (ShopOrder, error)
	// Shipments says what the shop knows to have been shipped of an order, and what it still waits for.
	Shipments(ctx context.Context, conn *Connection, orderID string) (ShopShipments, error)
	// Ship tells the shop that parts of an order are on their way. It is asked once: after an error that is not a refusal
	// nobody knows whether the shop has taken it.
	Ship(ctx context.Context, conn *Connection, parcel ShopParcel) error
	// StockItem returns the number under which the shop counts the stock of a variant, or ErrShopLacks.
	StockItem(ctx context.Context, conn *Connection, variantID string) (string, error)
	// SetStock says how many pieces can be sold at a place of the shop.
	SetStock(ctx context.Context, conn *Connection, locationID, item string, available int64) error
	// Locations lists the places of the shop that have stock.
	Locations(ctx context.Context, conn *Connection) ([]ShopLocation, error)
	// Address is where the shop is, written in the same way for every connection to it.
	Address(conn *Connection) (string, error)
}

// ErrShopLacks is returned for something that the shop does not have, or not any more.
var ErrShopLacks error = cleaned{"the shop does not have it", ErrRefused}

// ErrShopShut is returned when a shop takes nothing from us, whatever it is: the secret is not good any more, or the shop is closed.
var ErrShopShut error = cleaned{"the shop does not let us in", ErrRefused}

// ErrShopUnreadable is returned when a shop has answered, but not with something that makes sense.
var ErrShopUnreadable = errors.New("the answer of the shop cannot be read")

// TooBusy is the answer of a provider that has done nothing and wants to be left alone for a while.
type TooBusy struct{ For time.Duration }

func (t TooBusy) Error() string { return fmt.Sprintf("the provider asks to wait %s", t.For) }

// ShopOrder is an order as a shop has it. Amounts are what the shop wrote, such as "1250.50".
type ShopOrder struct {
	ID            string     `json:"id"`
	Name          string     `json:"name"` // that the shop shows, such as #1001
	OrderedAt     time.Time  `json:"ordered_at"`
	UpdatedAt     time.Time  `json:"updated_at"`
	CancelledAt   *time.Time `json:"cancelled_at,omitempty"`
	Test          bool       `json:"test,omitempty"`
	Currency      string     `json:"currency"`
	Total         string     `json:"total"` // after what was changed and given back
	Tax           string     `json:"tax"`   // in Total
	TaxesIncluded bool       `json:"taxes_included,omitempty"`
	CustomerID    string     `json:"customer_id,omitempty"` // empty without an account
	Lines         []ShopLine `json:"lines"`
	Shipping      []ShopLine `json:"shipping,omitempty"`
	GivenBack     string     `json:"given_back"` // money
	Shipped       bool       `json:"shipped,omitempty"`
	PartlyShipped bool       `json:"partly_shipped,omitempty"`
	Unpaid        bool       `json:"unpaid,omitempty"` // the customer, all of it
	// Contact is about a person and is not kept as long as the rest.
	Contact *ShopContact `json:"-"`
}

// ShopLine is something that was sold. Discount and Taxes are for as many as were Ordered; Quantity is what is left of
// them, and Open what the shop still waits for.
type ShopLine struct {
	ID        string    `json:"id"`
	VariantID string    `json:"variant_id,omitempty"`
	Title     string    `json:"title"`
	Ordered   int64     `json:"ordered"`
	Quantity  int64     `json:"quantity"`
	Open      int64     `json:"open"`
	Price     string    `json:"price"` // of one
	Discount  string    `json:"discount"`
	Taxes     []ShopTax `json:"taxes,omitempty"`
}

// ShopTax is a tax on a line. Rate is a part of one: 0.11.
type ShopTax struct {
	Rate   string `json:"rate"`
	Amount string `json:"amount"`
}

// ShopContact is who gets the goods.
type ShopContact struct {
	Name    string `json:"name,omitempty"`
	Email   string `json:"email,omitempty"`
	Phone   string `json:"phone,omitempty"`
	Address string `json:"address,omitempty"`
	Note    string `json:"note,omitempty"`
}

// ShopShipments is how far an order has been shipped.
type ShopShipments struct {
	Shipped map[string]int64 // pieces by line of the order
	Waiting []ShopWaiting
	Held    bool // the shop does not let the rest go yet
}

// ShopWaiting is pieces of a line that the shop waits for at one of its places.
type ShopWaiting struct {
	Group, Item string // what the shop calls it
	LocationID  string
	LineID      string // of the order
	Quantity    int64
}

// ShopParcel is what goes on its way together, from one place.
type ShopParcel struct {
	Items          []ShopWaiting
	TrackingNumber string
	TellCustomer   bool
}

// ShopLocation is a place of the shop.
type ShopLocation struct{ ID, Name string }

// Shop is the connection to one shop. Its errors name no secret.
type Shop struct {
	Connection Connection
	adapter    Marketplace
	health     ProviderAdapter
	vault      *shared.Vault
}

// Shop opens a connection of a company to a marketplace. One that is switched off is ErrConnectionDisabled.
func (s *Service) Shop(ctx context.Context, companyID, connectionID int64) (*Shop, error) {
	conn, adapter, err := s.connection(ctx, companyID, connectionID)
	if err != nil {
		return nil, err
	}
	market, ok := adapter.(Marketplace)
	if !ok {
		return nil, fmt.Errorf("%w: %q is no marketplace", ErrUnknownProvider, conn.Provider)
	}
	return &Shop{Connection: conn, adapter: market, health: adapter, vault: s.vault}, nil
}

// SameShop returns the first of these connections of a company that leads to the same shop as another one, also one that is
// switched off, or pgx.ErrNoRows.
func (s *Service) SameShop(ctx context.Context, companyID, connectionID int64, others []int64) (Connection, error) {
	mine, _, err := s.address(ctx, companyID, connectionID)
	if err != nil {
		return Connection{}, err
	}
	for _, other := range others {
		// One whose secret cannot be read any more says nothing.
		if theirs, conn, err := s.address(ctx, companyID, other); err == nil && theirs == mine {
			return conn, nil
		} else if ctx.Err() != nil {
			return Connection{}, ctx.Err()
		}
	}
	return Connection{}, pgx.ErrNoRows
}

func (s *Service) address(ctx context.Context, companyID, connectionID int64) (string, Connection, error) {
	conn, err := s.repo.GetConnection(ctx, companyID, connectionID)
	if err != nil {
		return "", conn, err
	}
	adapter, err := s.registry.GetAdapter(conn.Provider)
	if err != nil {
		return "", conn, err
	}
	market, ok := adapter.(Marketplace)
	if !ok {
		return "", conn, fmt.Errorf("%w: %q is no marketplace", ErrUnknownProvider, conn.Provider)
	}
	address, err := market.Address(&conn)
	return address, conn, err
}

// ReadShopOrder reads the order of a notice, also one that came before the connection was switched off.
func (s *Service) ReadShopOrder(ctx context.Context, companyID, connectionID int64, payload []byte) (ShopOrder, error) {
	conn, err := s.repo.GetConnection(ctx, companyID, connectionID)
	if err != nil {
		return ShopOrder{}, err
	}
	adapter, err := s.registry.GetAdapter(conn.Provider)
	if err != nil {
		return ShopOrder{}, err
	}
	market, ok := adapter.(Marketplace)
	if !ok {
		return ShopOrder{}, fmt.Errorf("%w: %q is no marketplace", ErrUnreadableWebhook, conn.Provider)
	}
	order, err := market.ReadOrder(payload)
	if err != nil {
		return ShopOrder{}, fmt.Errorf("%w: %w", ErrUnreadableWebhook, err)
	}
	return order, nil
}

// cleaned is an error with another text, and what kind of error it was.
type cleaned struct {
	text string
	kind error
}

func (c cleaned) Error() string { return c.text }
func (c cleaned) Unwrap() error { return c.kind }

// clean takes the secrets out of an error.
func (s *Shop) clean(err error) error {
	if err == nil {
		return nil
	}
	text := withoutSecrets(s.vault, &s.Connection, err.Error())
	if text == err.Error() {
		return err
	}
	var busy TooBusy
	if errors.As(err, &busy) {
		return cleaned{text, busy}
	}
	for _, kind := range []error{ErrShopLacks, ErrShopShut, ErrRefused, ErrShopUnreadable, context.Canceled, context.DeadlineExceeded} {
		if errors.Is(err, kind) {
			return cleaned{text, kind}
		}
	}
	return errors.New(text)
}

// Answers asks whether the shop works at all, whatever it says about one order.
func (s *Shop) Answers(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, healthTimeout)
	defer cancel()
	_, err := s.health.CheckHealth(ctx, &s.Connection)
	return s.clean(err)
}

// Order returns an order as it is now, or ErrShopLacks.
func (s *Shop) Order(ctx context.Context, orderID string) (ShopOrder, error) {
	order, err := s.adapter.FetchOrder(ctx, &s.Connection, orderID)
	return order, s.clean(err)
}

// Shipments says how far an order has been shipped.
func (s *Shop) Shipments(ctx context.Context, orderID string) (ShopShipments, error) {
	found, err := s.adapter.Shipments(ctx, &s.Connection, orderID)
	return found, s.clean(err)
}

// Ship tells the shop that parts of an order are on their way.
func (s *Shop) Ship(ctx context.Context, parcel ShopParcel) error {
	return s.clean(s.adapter.Ship(ctx, &s.Connection, parcel))
}

// StockItem returns the number under which the shop counts the stock of a variant.
func (s *Shop) StockItem(ctx context.Context, variantID string) (string, error) {
	item, err := s.adapter.StockItem(ctx, &s.Connection, variantID)
	return item, s.clean(err)
}

// SetStock says how many pieces can be sold at a place of the shop.
func (s *Shop) SetStock(ctx context.Context, locationID, item string, available int64) error {
	return s.clean(s.adapter.SetStock(ctx, &s.Connection, locationID, item, available))
}

// Locations lists the places of the shop.
func (s *Shop) Locations(ctx context.Context) ([]ShopLocation, error) {
	places, err := s.adapter.Locations(ctx, &s.Connection)
	return places, s.clean(err)
}
