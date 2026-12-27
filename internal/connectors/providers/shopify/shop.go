package shopify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/odyssey-erp/odyssey-erp/internal/connectors"
	"github.com/odyssey-erp/odyssey-erp/internal/fx"
)

var _ connectors.Marketplace = (*Adapter)(nil)

// money is an amount of theirs: a text, sometimes a number, or null.
type money string

func (m *money) UnmarshalJSON(data []byte) error {
	if text := strings.Trim(string(data), `"`); text != "null" {
		*m = money(text)
	}
	return nil
}

type (
	order struct {
		ID                int64      `json:"id"`
		Name              string     `json:"name"`
		Email             string     `json:"email"`
		Phone             string     `json:"phone"`
		Note              string     `json:"note"`
		CreatedAt         time.Time  `json:"created_at"`
		UpdatedAt         time.Time  `json:"updated_at"`
		CancelledAt       *time.Time `json:"cancelled_at"`
		Test              bool       `json:"test"`
		Currency          string     `json:"currency"` // of the shop, as are all amounts here
		TotalPrice        money      `json:"total_price"`
		CurrentTotalPrice money      `json:"current_total_price"`
		TotalTax          money      `json:"total_tax"`
		CurrentTotalTax   money      `json:"current_total_tax"`
		TaxesIncluded     bool       `json:"taxes_included"`
		FulfillmentStatus string     `json:"fulfillment_status"`
		FinancialStatus   string     `json:"financial_status"`
		Customer          struct {
			ID        int64  `json:"id"`
			FirstName string `json:"first_name"`
			LastName  string `json:"last_name"`
		} `json:"customer"`
		ShippingAddress address `json:"shipping_address"`
		LineItems       []struct {
			ID                  int64        `json:"id"`
			VariantID           int64        `json:"variant_id"`
			Title               string       `json:"title"`
			Name                string       `json:"name"` // with that of the variant
			Quantity            int64        `json:"quantity"`
			CurrentQuantity     *int64       `json:"current_quantity"`
			FulfillableQuantity *int64       `json:"fulfillable_quantity"`
			Price               money        `json:"price"`
			DiscountAllocations []allocation `json:"discount_allocations"`
			TaxLines            []taxLine    `json:"tax_lines"`
		} `json:"line_items"`
		ShippingLines []struct {
			ID                  int64        `json:"id"`
			Title               string       `json:"title"`
			Price               money        `json:"price"`
			DiscountedPrice     money        `json:"discounted_price"`
			DiscountAllocations []allocation `json:"discount_allocations"`
			TaxLines            []taxLine    `json:"tax_lines"`
		} `json:"shipping_lines"`
		Refunds []struct {
			Transactions []struct {
				Kind   string `json:"kind"`
				Status string `json:"status"`
				Amount money  `json:"amount"`
			} `json:"transactions"`
		} `json:"refunds"`
	}
	allocation struct {
		Amount money `json:"amount"`
	}
	taxLine struct {
		Price money `json:"price"`
		Rate  money `json:"rate"`
	}
	address struct {
		FirstName string `json:"first_name"`
		LastName  string `json:"last_name"`
		Company   string `json:"company"`
		Address1  string `json:"address1"`
		Address2  string `json:"address2"`
		City      string `json:"city"`
		Province  string `json:"province"`
		Zip       string `json:"zip"`
		Country   string `json:"country"`
		Phone     string `json:"phone"`
	}
)

var decimal = regexp.MustCompile(`^-?[0-9]{1,18}(\.[0-9]{1,10})?$`)

// exact reads an amount. What was not said is nothing.
func (m money) exact() (fx.Decimal, error) {
	if m == "" {
		return fx.Decimal{}, nil
	}
	if !decimal.MatchString(string(m)) {
		return fx.Decimal{}, fmt.Errorf("shopify: %q is no amount", string(m))
	}
	return fx.ParseDecimal(string(m))
}

var share = regexp.MustCompile(`^-?[0-9]{1,9}(\.[0-9]{1,60})?([eE]-?[0-9]{1,2})?$`)

// rounded reads a rate, which can be the result of a division, to ten decimals.
func (m money) rounded() (string, error) {
	if m == "" {
		return "0", nil
	}
	value, ok := new(big.Rat), share.MatchString(string(m))
	if ok {
		_, ok = value.SetString(string(m))
	}
	if !ok {
		return "", fmt.Errorf("shopify: %q is no rate", string(m))
	}
	return strings.TrimRight(strings.TrimRight(value.FloatString(10), "0"), "."), nil
}

func sum(amounts []money) (string, error) {
	var all fx.Decimal
	for _, amount := range amounts {
		one, err := amount.exact()
		if err != nil {
			return "", err
		}
		all = all.Add(one)
	}
	return plain(all), nil
}

// plain writes an amount without the zeros at its end, but for two.
func plain(d fx.Decimal) string {
	text := strings.TrimRight(d.Round(10).String(), "0")
	for whole := strings.IndexByte(text, '.'); len(text)-whole < 3; {
		text += "0"
	}
	return text
}

func or(first, second money) money {
	if first == "" {
		return second
	}
	return first
}

func text(id int64) string {
	if id == 0 {
		return ""
	}
	return strconv.FormatInt(id, 10)
}

func taxes(lines []taxLine) ([]connectors.ShopTax, error) {
	var all []connectors.ShopTax
	for _, line := range lines {
		amount, err := line.Price.exact()
		if err != nil {
			return nil, err
		}
		rate, err := line.Rate.rounded()
		if err != nil {
			return nil, err
		}
		if !amount.IsZero() {
			all = append(all, connectors.ShopTax{Rate: rate, Amount: plain(amount)})
		}
	}
	return all, nil
}

func words(separator string, parts ...string) string {
	parts = slices.DeleteFunc(parts, func(part string) bool { return strings.TrimSpace(part) == "" })
	return strings.Join(parts, separator)
}

// ReadOrder implements connectors.Marketplace.
func (a *Adapter) ReadOrder(payload []byte) (connectors.ShopOrder, error) {
	var o order
	if err := json.Unmarshal(connectors.Storable(payload), &o); err != nil {
		return connectors.ShopOrder{}, fmt.Errorf("shopify: the order cannot be read: %w", err)
	}
	return o.read()
}

func (o order) read() (out connectors.ShopOrder, err error) {
	if o.ID <= 0 {
		return out, errors.New("shopify: the order has no number")
	}
	if o.UpdatedAt.IsZero() {
		o.UpdatedAt = o.CreatedAt
	}
	if o.CreatedAt.IsZero() {
		return out, errors.New("shopify: the order has no date")
	}
	out = connectors.ShopOrder{ID: text(o.ID), Name: o.Name, OrderedAt: o.CreatedAt.UTC(), UpdatedAt: o.UpdatedAt.UTC(), CancelledAt: o.CancelledAt, Test: o.Test,
		Currency: strings.ToUpper(o.Currency), TaxesIncluded: o.TaxesIncluded, CustomerID: text(o.Customer.ID),
		Shipped: o.FulfillmentStatus == "fulfilled", PartlyShipped: o.FulfillmentStatus == "partial",
		Unpaid: slices.Contains([]string{"pending", "authorized", "partially_paid", "voided"}, o.FinancialStatus)}
	if out.Name == "" {
		out.Name = out.ID
	}
	if out.Total, err = sum([]money{or(o.CurrentTotalPrice, o.TotalPrice)}); err != nil {
		return out, err
	}
	tax := []money{or(o.CurrentTotalTax, o.TotalTax)}
	if tax[0] == "" { // null, where there is none
		for _, item := range o.LineItems {
			for _, one := range item.TaxLines {
				tax = append(tax, one.Price)
			}
		}
		for _, charge := range o.ShippingLines {
			for _, one := range charge.TaxLines {
				tax = append(tax, one.Price)
			}
		}
	}
	if out.Tax, err = sum(tax); err != nil {
		return out, err
	}
	var back []money
	for _, refund := range o.Refunds {
		for _, t := range refund.Transactions {
			if t.Kind == "refund" && t.Status == "success" {
				back = append(back, t.Amount)
			}
		}
	}
	if out.GivenBack, err = sum(back); err != nil {
		return out, err
	}
	discount := func(allocations []allocation) (string, error) {
		amounts := make([]money, len(allocations))
		for i, one := range allocations {
			amounts[i] = one.Amount
		}
		return sum(amounts)
	}
	for _, item := range o.LineItems {
		line := connectors.ShopLine{ID: text(item.ID), VariantID: text(item.VariantID), Title: item.Name, Ordered: item.Quantity, Quantity: item.Quantity}
		if line.Title == "" {
			line.Title = item.Title
		}
		if item.CurrentQuantity != nil {
			line.Quantity = *item.CurrentQuantity
		}
		if line.Open = line.Quantity; item.FulfillableQuantity != nil {
			line.Open = min(line.Quantity, *item.FulfillableQuantity)
		}
		if line.Price, err = sum([]money{item.Price}); err != nil {
			return out, err
		}
		if line.Discount, err = discount(item.DiscountAllocations); err != nil {
			return out, err
		}
		if line.Taxes, err = taxes(item.TaxLines); err != nil {
			return out, err
		}
		out.Lines = append(out.Lines, line)
	}
	for _, charge := range o.ShippingLines {
		line := connectors.ShopLine{ID: text(charge.ID), Title: charge.Title, Ordered: 1, Quantity: 1}
		if line.Price, err = sum([]money{charge.Price}); err != nil {
			return out, err
		}
		if charge.DiscountedPrice != "" {
			var full, asked fx.Decimal
			if full, err = charge.Price.exact(); err != nil {
				return out, err
			}
			if asked, err = charge.DiscountedPrice.exact(); err != nil {
				return out, err
			}
			line.Discount = plain(full.Sub(asked))
		} else if line.Discount, err = discount(charge.DiscountAllocations); err != nil {
			return out, err
		}
		if line.Taxes, err = taxes(charge.TaxLines); err != nil {
			return out, err
		}
		out.Shipping = append(out.Shipping, line)
	}
	to := o.ShippingAddress
	if to.FirstName == "" && to.LastName == "" {
		to.FirstName, to.LastName = o.Customer.FirstName, o.Customer.LastName
	}
	if to.Phone == "" {
		to.Phone = o.Phone
	}
	out.Contact = &connectors.ShopContact{Name: words(", ", words(" ", to.FirstName, to.LastName), to.Company), Email: o.Email, Phone: to.Phone, Note: o.Note,
		Address: words(", ", to.Address1, to.Address2, to.City, words(" ", to.Province, to.Zip), to.Country)}
	return out, nil
}

// client opens the shop of a connection.
func (a *Adapter) client(conn *connectors.Connection) (*Client, error) {
	creds, err := a.credentials(conn)
	if err != nil {
		return nil, err
	}
	return newClient(creds.ShopURL, creds.AccessToken, a.options), nil
}

// number makes sure that a text that somebody may have typed is a number of theirs, and nothing else in an address.
func number(id string) (json.Number, error) {
	if n, err := strconv.ParseInt(id, 10, 64); err != nil || n <= 0 {
		return "", fmt.Errorf("shopify: %q is no number of a shop: %w", id, connectors.ErrShopLacks)
	}
	return json.Number(id), nil
}

// about asks for something that belongs to one record.
func (a *Adapter) about(ctx context.Context, conn *connectors.Connection, before, id, after string, query url.Values, answer any) error {
	client, err := a.client(conn)
	if err != nil {
		return err
	}
	n, err := number(id)
	if err != nil {
		return err
	}
	return client.get(ctx, before+n.String()+after, query, answer)
}

// FetchOrder implements connectors.Marketplace.
func (a *Adapter) FetchOrder(ctx context.Context, conn *connectors.Connection, orderID string) (connectors.ShopOrder, error) {
	var answer struct {
		Order order `json:"order"`
	}
	if err := a.about(ctx, conn, "/orders/", orderID, ".json", nil, &answer); err != nil {
		return connectors.ShopOrder{}, err
	}
	order, err := answer.Order.read()
	if err != nil {
		return order, fmt.Errorf("%w: %w", connectors.ErrShopUnreadable, err)
	}
	return order, nil
}

// Address implements connectors.Marketplace.
func (a *Adapter) Address(conn *connectors.Connection) (string, error) {
	creds, err := a.credentials(conn)
	if err != nil {
		return "", err
	}
	at, err := url.Parse(strings.TrimSpace(creds.ShopURL))
	if err != nil {
		return "", errors.New("shopify: shop_url cannot be read")
	}
	return strings.TrimSuffix(strings.ToLower(at.Host), ":443"), nil
}

// Shipments implements connectors.Marketplace. What is waiting is asked before what was shipped: whatever goes on its way in
// between counts in both, and is not shipped again.
func (a *Adapter) Shipments(ctx context.Context, conn *connectors.Connection, orderID string) (connectors.ShopShipments, error) {
	out := connectors.ShopShipments{Shipped: map[string]int64{}}
	var waiting struct {
		Groups []struct {
			ID         int64    `json:"id"`
			Status     string   `json:"status"`
			LocationID int64    `json:"assigned_location_id"`
			Actions    []string `json:"supported_actions"`
			LineItems  []struct {
				ID                  int64 `json:"id"`
				LineItemID          int64 `json:"line_item_id"`
				FulfillableQuantity int64 `json:"fulfillable_quantity"`
			} `json:"line_items"`
		} `json:"fulfillment_orders"`
	}
	if err := a.about(ctx, conn, "/orders/", orderID, "/fulfillment_orders.json", nil, &waiting); err != nil {
		return out, err
	}
	for _, group := range waiting.Groups {
		if group.Status == "closed" || group.Status == "cancelled" || group.Status == "incomplete" {
			continue
		}
		may := (group.Status == "open" || group.Status == "in_progress") && (len(group.Actions) == 0 || slices.Contains(group.Actions, "create_fulfillment"))
		for _, item := range group.LineItems {
			switch {
			case item.FulfillableQuantity <= 0:
			case !may:
				out.Held = true
			default:
				out.Waiting = append(out.Waiting, connectors.ShopWaiting{Group: text(group.ID), Item: text(item.ID), LocationID: text(group.LocationID), LineID: text(item.LineItemID), Quantity: item.FulfillableQuantity})
			}
		}
	}
	var shipped struct {
		Fulfillments []struct {
			Status    string `json:"status"`
			LineItems []struct {
				ID       int64 `json:"id"`
				Quantity int64 `json:"quantity"`
			} `json:"line_items"`
		} `json:"fulfillments"`
	}
	if err := a.about(ctx, conn, "/orders/", orderID, "/fulfillments.json", url.Values{"limit": {"250"}}, &shipped); err != nil {
		return out, err
	}
	for _, parcel := range shipped.Fulfillments {
		if parcel.Status == "cancelled" || parcel.Status == "error" || parcel.Status == "failure" {
			continue
		}
		for _, item := range parcel.LineItems {
			out.Shipped[text(item.ID)] += item.Quantity
		}
	}
	return out, nil
}

// Ship implements connectors.Marketplace.
func (a *Adapter) Ship(ctx context.Context, conn *connectors.Connection, parcel connectors.ShopParcel) error {
	client, err := a.client(conn)
	if err != nil {
		return err
	}
	type item struct {
		ID       json.Number `json:"id"`
		Quantity int64       `json:"quantity"`
	}
	type group struct {
		ID    json.Number `json:"fulfillment_order_id"`
		Items []item      `json:"fulfillment_order_line_items"`
	}
	type tracking struct {
		Number string `json:"number"`
	}
	var request struct {
		Fulfillment struct {
			Groups         []*group  `json:"line_items_by_fulfillment_order"`
			NotifyCustomer bool      `json:"notify_customer"`
			TrackingInfo   *tracking `json:"tracking_info,omitempty"`
		} `json:"fulfillment"`
	}
	groups := map[string]*group{}
	for _, one := range parcel.Items {
		id, err := number(one.Item)
		if err != nil {
			return err
		}
		of := groups[one.Group]
		if of == nil {
			of = &group{}
			if of.ID, err = number(one.Group); err != nil {
				return err
			}
			groups[one.Group] = of
			request.Fulfillment.Groups = append(request.Fulfillment.Groups, of)
		}
		of.Items = append(of.Items, item{ID: id, Quantity: one.Quantity})
	}
	request.Fulfillment.NotifyCustomer = parcel.TellCustomer
	if parcel.TrackingNumber != "" {
		request.Fulfillment.TrackingInfo = &tracking{Number: parcel.TrackingNumber}
	}
	return client.call(ctx, http.MethodPost, "/fulfillments.json", request, false, nil)
}

// StockItem implements connectors.Marketplace.
func (a *Adapter) StockItem(ctx context.Context, conn *connectors.Connection, variantID string) (string, error) {
	var answer struct {
		Variant struct {
			InventoryItemID int64 `json:"inventory_item_id"`
		} `json:"variant"`
	}
	if err := a.about(ctx, conn, "/variants/", variantID, ".json", url.Values{"fields": {"id,inventory_item_id"}}, &answer); err != nil {
		return "", err
	}
	if answer.Variant.InventoryItemID <= 0 {
		return "", fmt.Errorf("shopify: the shop counts no stock of this variant: %w", connectors.ErrShopLacks)
	}
	return text(answer.Variant.InventoryItemID), nil
}

// SetStock implements connectors.Marketplace.
func (a *Adapter) SetStock(ctx context.Context, conn *connectors.Connection, locationID, item string, available int64) error {
	client, err := a.client(conn)
	if err != nil {
		return err
	}
	place, err := number(locationID)
	if err != nil {
		return err
	}
	of, err := number(item)
	if err != nil {
		return err
	}
	return client.call(ctx, http.MethodPost, "/inventory_levels/set.json", map[string]any{"location_id": place, "inventory_item_id": of, "available": available}, true, nil)
}

// Locations implements connectors.Marketplace.
func (a *Adapter) Locations(ctx context.Context, conn *connectors.Connection) ([]connectors.ShopLocation, error) {
	client, err := a.client(conn)
	if err != nil {
		return nil, err
	}
	var places []connectors.ShopLocation
	next := url.Values{"limit": {"250"}}
	for pages := 0; next != nil && pages < 40; pages++ {
		var answer struct {
			Locations []struct {
				ID     int64  `json:"id"`
				Name   string `json:"name"`
				Active *bool  `json:"active"`
			} `json:"locations"`
		}
		if next, err = client.page(ctx, "/locations.json", next, &answer); err != nil {
			return nil, err
		}
		for _, place := range answer.Locations {
			if place.Active == nil || *place.Active {
				places = append(places, connectors.ShopLocation{ID: text(place.ID), Name: place.Name})
			}
		}
	}
	return places, nil
}
