package marketplace

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/connectors"
	"github.com/odyssey-erp/odyssey-erp/internal/connectors/providers/shopify"
	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/sales/customers"
	"github.com/odyssey-erp/odyssey-erp/internal/sales/orders"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

const (
	ourCompany    = int64(3)
	ourConnection = int64(70)
	systemUser    = int64(42)
	shipping      = int64(90) // the product for it
)

// here is what is known here: mappings by "kind/number", with products of the same unit. errs has errors by the same key.
type here struct {
	rows     map[string]int64
	errs     map[string]error
	inactive map[int64]bool
	asked    [][2]int64 // company and connection
}

func (h *here) Mapped(_ context.Context, companyID, connectionID int64, kind, remoteID string) (int64, error) {
	h.asked = append(h.asked, [2]int64{companyID, connectionID})
	key := kind + "/" + remoteID
	if err, broken := h.errs[key]; broken {
		return 0, err
	}
	id, known := h.rows[key]
	if !known {
		return 0, pgx.ErrNoRows
	}
	return id, nil
}

func (h *here) Product(_ context.Context, _, id int64) (Product, error) {
	return Product{SKU: fmt.Sprint("SKU", id), Unit: "PCS", Active: !h.inactive[id]}, nil
}

func usual() *here {
	return &here{rows: map[string]int64{"customer/77": 11, "customer/guest": 12, "product/555": 21, "product/556": 22, "warehouse/default": 31}, errs: map[string]error{}, inactive: map[int64]bool{}}
}

type users struct {
	active map[int64]bool
	err    error
}

func (u users) UserIsActive(_ context.Context, id int64) (bool, error) { return u.active[id], u.err }

// sales records what it was asked for.
type sales struct {
	made []orders.CreateSalesOrderRequest
	as   []orders.ExternalOrderMapping
	by   []int64
	err  error
	then func()
}

func (s *sales) CreateWithMapping(_ context.Context, req orders.CreateSalesOrderRequest, by int64, m orders.ExternalOrderMapping) (*orders.SalesOrder, error) {
	s.made, s.as, s.by = append(s.made, req), append(s.as, m), append(s.by, by)
	if s.then != nil {
		s.then()
	}
	if s.err != nil {
		return nil, s.err
	}
	return &orders.SalesOrder{ID: 501, CompanyID: req.CompanyID}, nil
}

// theirs is an order as Shopify writes it: two of one thing and one of another, 1,100.00 in all.
func theirs(change func(o map[string]any)) []byte {
	o := map[string]any{
		"id": 9001, "name": "#1001", "currency": "IDR", "created_at": "2026-12-01T23:30:00+07:00", "updated_at": "2026-12-01T23:30:05+07:00",
		"total_price": "1100.00", "current_total_price": "1100.00", "total_tax": "0.00", "customer": map[string]any{"id": 77},
		"line_items": []any{
			map[string]any{"id": 1, "variant_id": 555, "title": "Widget", "quantity": 2, "price": "500.00"},
			map[string]any{"id": 2, "variant_id": 556, "title": "Gadget", "quantity": 1, "price": "100"},
		},
	}
	if change != nil {
		change(o)
	}
	text, _ := json.Marshal(o)
	return text
}

func line(o map[string]any, n int) map[string]any { return o["line_items"].([]any)[n].(map[string]any) }

func read(payload []byte) (connectors.ShopOrder, error) {
	return shopify.NewAdapter(slog.New(slog.DiscardHandler)).ReadOrder(payload)
}

func violation(constraint string) error {
	return fmt.Errorf("create: %w", &pgconn.PgError{Code: "23505", ConstraintName: constraint})
}

// TestAnOrderOfAShopBecomesOneSalesOrder: an order is taken over once, with everything that it names mapped, or not at all.
// What somebody has to do is a *Trouble; what may work the next time is not.
func TestAnOrderOfAShopBecomesOneSalesOrder(t *testing.T) {
	broken := errors.New("connection reset")
	tests := []struct {
		name       string
		change     func(o map[string]any)
		records    func(h *here)
		users      *users
		systemUser int64
		salesErr   error
		want       error  // nil: it worked
		says       string // to people
		constraint string // of an error that is passed on
		makes      bool
	}{
		{name: "as it should be", makes: true},
		{name: "taken over before", records: func(h *here) { h.rows["order/9001"] = 900 }},
		{name: "mapping of the order cannot be read", records: func(h *here) { h.errs["order/9001"] = broken }, want: broken},
		{name: "customer not mapped", records: func(h *here) { delete(h.rows, "customer/77") }, want: ErrMappingMissing, says: "number 77 is not mapped"},
		{name: "guest not mapped", change: func(o map[string]any) { delete(o, "customer") }, records: func(h *here) { delete(h.rows, "customer/guest") }, want: ErrMappingMissing, says: "number guest"},
		{name: "product not mapped", records: func(h *here) { delete(h.rows, "product/556") }, want: ErrMappingMissing, says: "Gadget is not mapped: variant number 556"},
		{name: "warehouse not mapped", records: func(h *here) { delete(h.rows, "warehouse/default") }, want: ErrMappingMissing, says: "number default"},
		{name: "customer cannot be read", records: func(h *here) { h.errs["customer/77"] = broken }, want: broken},
		{name: "product cannot be read", records: func(h *here) { h.errs["product/555"] = broken }, want: broken},
		{name: "warehouse cannot be read", records: func(h *here) { h.errs["warehouse/default"] = broken }, want: broken},
		{name: "product is not sold any more", records: func(h *here) { h.inactive[22] = true }, want: ErrMappingMissing, says: "Gadget is not active here: SKU22"},
		{name: "something that is no product of the shop", change: func(o map[string]any) { line(o, 1)["variant_id"] = nil }, want: ErrMappingMissing, says: "Gadget is no product of the shop"},
		{name: "no system user", systemUser: -1, want: ErrConfiguration},
		{name: "system user inactive", users: &users{active: map[int64]bool{systemUser: false}}, want: ErrConfiguration},
		{name: "system user missing", users: &users{active: map[int64]bool{}}, want: ErrConfiguration},
		{name: "system user cannot be read", users: &users{err: broken}, want: broken},
		{name: "no lines", change: func(o map[string]any) { o["line_items"] = nil }, want: ErrInvalidPayload},
		{name: "quantity of nothing", change: func(o map[string]any) { line(o, 0)["quantity"] = 0 }, want: ErrInvalidPayload},
		{name: "quantity below nothing", change: func(o map[string]any) { line(o, 0)["quantity"] = -1 }, want: ErrInvalidPayload},
		{name: "price below nothing", change: func(o map[string]any) { line(o, 1)["price"] = "-5.00" }, want: ErrInvalidPayload},
		{name: "everything was taken off", change: func(o map[string]any) { line(o, 0)["current_quantity"], line(o, 1)["current_quantity"] = 0, 0 }, want: errNothingLeft},
		{name: "sales refuses the amounts", salesErr: fmt.Errorf("create order: %w", shared.NewValidationError("", "amount is too large")), want: ErrInvalidPayload, says: "amount is too large", makes: true},
		{name: "customer inactive", salesErr: fmt.Errorf("verify customer: %w", customers.ErrInactive), want: ErrInvalidPayload, says: "customer that it is mapped to is not active", makes: true},
		{name: "another number twice", salesErr: violation("sales_orders_doc_number_key"), constraint: "sales_orders_doc_number_key", makes: true},
		{name: "sales order mapped twice", salesErr: violation("connector_object_mappings_connection_id_local_entity_type_l_key"), constraint: "connector_object_mappings_connection_id_local_entity_type_l_key", makes: true},
		{name: "sales is broken", salesErr: broken, want: broken, makes: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			known, who, actor := usual(), tc.users, systemUser
			if tc.records != nil {
				tc.records(known)
			}
			if who == nil {
				who = &users{active: map[int64]bool{systemUser: true}}
			}
			if tc.systemUser != 0 {
				actor = tc.systemUser
			}
			order, err := read(theirs(tc.change))
			require.NoError(t, err)
			made := &sales{err: tc.salesErr}
			taken, err := NewImporter(made, known, who, actor).Import(context.Background(), ourCompany, ourConnection, order, Terms{}, nil)
			var trouble *Trouble
			switch {
			case tc.want != nil:
				require.ErrorIs(t, err, tc.want)
				require.Equal(t, tc.want != broken, errors.As(err, &trouble), "what is broken is tried again")
				if trouble != nil {
					require.Contains(t, trouble.Text, " / ", "in both languages")
					require.Contains(t, trouble.Text, tc.says)
				}
			case tc.constraint != "":
				var refused *pgconn.PgError
				require.ErrorAs(t, err, &refused)
				require.Equal(t, tc.constraint, refused.ConstraintName)
				require.False(t, errors.As(err, &trouble))
			default:
				require.NoError(t, err)
				require.NotZero(t, taken.SalesOrderID)
			}
			require.Len(t, made.made, map[bool]int{true: 1}[tc.makes])
			for _, asked := range known.asked {
				require.Equal(t, [2]int64{ourCompany, ourConnection}, asked)
			}
		})
	}
}

// TestSomebodyElseWasFaster: two that take over the same order make one: the other gets that.
func TestSomebodyElseWasFaster(t *testing.T) {
	known := usual()
	made := &sales{err: violation(orders.MarketplaceRemoteMappingConstraint), then: func() { known.rows["order/9001"] = 777 }}
	order, err := read(theirs(nil))
	require.NoError(t, err)
	taken, err := NewImporter(made, known, users{active: map[int64]bool{systemUser: true}}, systemUser).Import(context.Background(), ourCompany, ourConnection, order, Terms{}, nil)
	require.NoError(t, err)
	require.EqualValues(t, 777, taken.SalesOrderID)
}

// TestWhatTheSalesOrderSays: customer, products, warehouse, unit, user, day and number are those that are meant.
func TestWhatTheSalesOrderSays(t *testing.T) {
	for _, tc := range []struct {
		name     string
		change   func(o map[string]any)
		customer int64
	}{
		{"with an account", nil, 11},
		{"without one", func(o map[string]any) { o["customer"] = nil }, 12},
	} {
		t.Run(tc.name, func(t *testing.T) {
			made := &sales{}
			order, err := read(theirs(tc.change))
			require.NoError(t, err)
			taken, err := NewImporter(made, usual(), users{active: map[int64]bool{systemUser: true}}, systemUser).Import(context.Background(), ourCompany, ourConnection, order, Terms{}, nil)
			require.NoError(t, err)
			require.Equal(t, Taken{SalesOrderID: 501, Products: map[string]int64{"555": 21, "556": 22}}, taken)
			require.Equal(t, []int64{systemUser}, made.by)
			require.Equal(t, orders.ExternalOrderMapping{ConnectionID: ourConnection, RemoteEntityType: "order", RemoteEntityID: "9001"}, made.as[0])
			req := made.made[0]
			require.Equal(t, ourCompany, req.CompanyID)
			require.Equal(t, tc.customer, req.CustomerID)
			require.Equal(t, "IDR", req.Currency)
			require.Equal(t, "#1001", *req.Notes)
			require.Equal(t, "2026-12-01", req.OrderDate.Format("2006-01-02"), "the day in Jakarta")
			require.Len(t, req.Lines, 2)
			require.EqualValues(t, 21, req.Lines[0].ProductID)
			require.EqualValues(t, 22, req.Lines[1].ProductID)
			require.Equal(t, 500.0, req.Lines[0].UnitPrice)
			for i, l := range req.Lines {
				require.EqualValues(t, 31, l.FulfillmentWarehouseID)
				require.Equal(t, "PCS", l.UOM)
				require.Equal(t, i+1, l.LineOrder)
			}
		})
	}
}

// TestTheTotalIsThatOfTheShop: discounts, taxes in the prices or on top, shipping and pieces that were taken off, to the
// cent; and nothing at all if it cannot be written so.
func TestTheTotalIsThatOfTheShop(t *testing.T) {
	taxed := func(rate, amount string) []any {
		return []any{map[string]any{"rate": rate, "price": amount, "title": "PPN"}}
	}
	less := func(amounts ...string) (all []any) {
		for _, amount := range amounts {
			all = append(all, map[string]any{"amount": amount})
		}
		return all
	}
	single := func(o map[string]any, item map[string]any, total, tax string) {
		item["id"], item["variant_id"], item["title"] = 1, 555, "Widget"
		o["line_items"], o["total_price"], o["total_tax"], o["current_total_price"] = []any{item}, total, tax, nil
	}
	tests := []struct {
		name      string
		change    func(o map[string]any)
		tolerance string
		lines     string // quantity x price -discount +tax
		says      string // instead of lines
	}{
		{name: "a price with more decimals than ours", lines: "1x12.34 1x12.35", change: func(o map[string]any) {
			single(o, map[string]any{"quantity": 2, "price": "12.345"}, "24.69", "0")
		}},
		{name: "a discount in per cent", lines: "3x100.00 -10%", change: func(o map[string]any) {
			single(o, map[string]any{"quantity": 3, "price": "100.00", "discount_allocations": less("20.00", "10.00")}, "270.00", "0")
		}},
		{name: "a discount that is no per cent", lines: "2x88.88 1x88.89", change: func(o map[string]any) {
			single(o, map[string]any{"quantity": 3, "price": "100.00", "discount_allocations": less("33.35")}, "266.65", "0")
		}},
		{name: "a tax on top", lines: "2x100.00 +11%", change: func(o map[string]any) {
			single(o, map[string]any{"quantity": 2, "price": "100.00", "tax_lines": taxed("0.11", "22.00")}, "222.00", "22.00")
		}},
		{name: "a tax in the price", lines: "1x100000.00 +11%", change: func(o map[string]any) {
			o["taxes_included"] = true
			single(o, map[string]any{"quantity": 1, "price": "111000.00", "tax_lines": taxed("0.11", "11000.00")}, "111000.00", "11000.00")
		}},
		{name: "two taxes", lines: "1x100.00 +8.88%", change: func(o map[string]any) {
			single(o, map[string]any{"quantity": 1, "price": "100.00", "tax_lines": []any{map[string]any{"rate": 0.06, "price": "6.00"}, map[string]any{"rate": 0.0288, "price": "2.88"}}}, "108.88", "8.88")
		}},
		{name: "one of three was given back", lines: "2x100.00 -10% +11%", change: func(o map[string]any) {
			single(o, map[string]any{"quantity": 3, "current_quantity": 2, "price": "100.00", "discount_allocations": less("30.00"), "tax_lines": taxed("0.11", "29.70")}, "299.70", "29.70")
			o["current_total_price"], o["current_total_tax"] = "199.80", "19.80"
		}},
		{name: "a tax in the price that no price without it comes to", says: "The total would be IDR 49.999,99 here and is IDR 50.000,00 at the shop: IDR 0,01 apart", change: func(o map[string]any) {
			o["taxes_included"] = true
			single(o, map[string]any{"quantity": 1, "price": "50000.00", "tax_lines": taxed("0.11", "4954.95")}, "50000.00", "4954.95")
		}},
		{name: "the same, if somebody accepts a cent", tolerance: "0.01", lines: "1x45045.04 +11%", change: func(o map[string]any) {
			o["taxes_included"] = true
			single(o, map[string]any{"quantity": 1, "price": "50000.00", "tax_lines": taxed("0.11", "4954.95")}, "50000.00", "4954.95")
		}},
		{name: "a tax that is not what its rate says", says: "The tax would be IDR 11,00 here and is IDR 5,00 at the shop: IDR 6,00 apart", change: func(o map[string]any) {
			single(o, map[string]any{"quantity": 1, "price": "100.00", "tax_lines": taxed("0.11", "5.00")}, "105.00", "5.00")
		}},
		{name: "something that has no line, such as a tip", says: "IDR 1.100,00 here and is IDR 1.150,00 at the shop: IDR 50,00 apart", change: func(o map[string]any) { o["current_total_price"] = "1150.00" }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			made := &sales{}
			order, err := read(theirs(tc.change))
			require.NoError(t, err)
			terms := Terms{}
			if tc.tolerance != "" {
				terms.Tolerance = fx.MustDecimal(tc.tolerance)
			}
			_, err = NewImporter(made, usual(), users{active: map[int64]bool{systemUser: true}}, systemUser).Import(context.Background(), ourCompany, ourConnection, order, terms, nil)
			if tc.says != "" {
				var trouble *Trouble
				require.ErrorAs(t, err, &trouble)
				require.ErrorIs(t, err, ErrAmounts)
				require.Contains(t, trouble.Text, tc.says)
				require.Empty(t, made.made, "nothing is made to fit")
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.lines, written2(made.made[0].Lines))
		})
	}
}

func written2(lines []orders.CreateSalesOrderLineReq) string {
	var all []string
	for _, l := range lines {
		text := fmt.Sprintf("%gx%.2f", l.Quantity, l.UnitPrice)
		if l.DiscountPercent != 0 {
			text += fmt.Sprintf(" -%g%%", l.DiscountPercent)
		}
		if l.TaxPercent != 0 {
			text += fmt.Sprintf(" +%g%%", l.TaxPercent)
		}
		all = append(all, text)
	}
	return strings.Join(all, " ")
}

// TestShippingIsALineOfItsOwn: with the product that somebody has chosen for it, unless it costs nothing.
func TestShippingIsALineOfItsOwn(t *testing.T) {
	with := func(price, discounted, total string) []byte {
		return theirs(func(o map[string]any) {
			o["shipping_lines"] = []any{map[string]any{"id": 5, "title": "JNE", "price": price, "discounted_price": discounted}}
			o["current_total_price"] = total
		})
	}
	try := func(payload []byte, terms Terms) (*sales, error) {
		made := &sales{}
		order, err := read(payload)
		require.NoError(t, err)
		_, err = NewImporter(made, usual(), users{active: map[int64]bool{systemUser: true}}, systemUser).Import(context.Background(), ourCompany, ourConnection, order, terms, nil)
		return made, err
	}
	_, err := try(with("20.00", "15.00", "1115.00"), Terms{})
	var trouble *Trouble
	require.ErrorAs(t, err, &trouble)
	require.Contains(t, trouble.Text, "Choose a product for the cost of shipping")
	made, err := try(with("20.00", "15.00", "1115.00"), Terms{ShippingProductID: shipping})
	require.NoError(t, err)
	require.Len(t, made.made[0].Lines, 3)
	last := made.made[0].Lines[2]
	require.Equal(t, shipping, last.ProductID)
	require.Equal(t, "JNE", *last.Description)
	require.Equal(t, "1x20.00 -25%", written2(made.made[0].Lines[2:]))
	made, err = try(with("20.00", "0.00", "1100.00"), Terms{})
	require.NoError(t, err)
	require.Len(t, made.made[0].Lines, 2)
}
