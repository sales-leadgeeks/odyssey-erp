package marketplace

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/connectors"
)

// TestWhatTheShopIsToldOfShipments: what has left here, less what the shop knows, from what it still waits for. Lines 1 and
// 2 of the order are product 21, line 3 is product 22.
func TestWhatTheShopIsToldOfShipments(t *testing.T) {
	order := connectors.ShopOrder{Lines: []connectors.ShopLine{{ID: "1", VariantID: "555"}, {ID: "2", VariantID: "555"}, {ID: "3", VariantID: "556"}, {ID: "4", VariantID: "not mapped"}}}
	products := map[string]int64{"555": 21, "556": 22}
	waits := func(line string, quantity int64, place string) connectors.ShopWaiting {
		return connectors.ShopWaiting{Group: "g" + place, Item: "i" + line, LocationID: place, LineID: line, Quantity: quantity}
	}
	first := func(quantity int64) *parcel {
		return &parcel{id: 1, number: "DO-1", tracking: "A", goods: []goods{{21, quantity, "KAOS"}}}
	}
	second := &parcel{id: 2, number: "DO-2", tracking: "B", goods: []goods{{21, 2, "KAOS"}, {22, 1, "TOPI"}}}
	told := func(p *parcel) *parcel { c := *p; c.told = true; return &c }
	for _, tc := range []struct {
		name    string
		parcels []*parcel
		there   connectors.ShopShipments
		want    string // delivery and tracking: line x quantity @ place; ? if the shop does not know all of it
		amiss   string
	}{
		{"all of it", []*parcel{first(2)}, connectors.ShopShipments{Waiting: []connectors.ShopWaiting{waits("1", 2, "P")}}, "1A:1x2@P", ""},
		{"a part", []*parcel{first(1)}, connectors.ShopShipments{Waiting: []connectors.ShopWaiting{waits("1", 3, "P")}}, "1A:1x1@P", ""},
		{"over two lines of the order", []*parcel{first(3)}, connectors.ShopShipments{Waiting: []connectors.ShopWaiting{waits("1", 2, "P"), waits("2", 2, "P")}}, "1A:1x2@P,2x1@P", ""},
		{"from two places, in two parcels", []*parcel{first(3)}, connectors.ShopShipments{Waiting: []connectors.ShopWaiting{waits("1", 2, "P"), waits("2", 1, "Q")}}, "1A:1x2@P;2x1@Q", ""},
		{"the shop knows already: the answer was lost", []*parcel{first(2)}, connectors.ShopShipments{Shipped: map[string]int64{"1": 2}, Waiting: []connectors.ShopWaiting{waits("1", 1, "P")}}, "1A:", ""},
		{"half of it had arrived", []*parcel{first(3)}, connectors.ShopShipments{Shipped: map[string]int64{"1": 2}, Waiting: []connectors.ShopWaiting{waits("1", 1, "P")}}, "1A:1x1@P", ""},
		{"the shop knows more than has left here", []*parcel{first(1)}, connectors.ShopShipments{Shipped: map[string]int64{"1": 3}, Waiting: []connectors.ShopWaiting{waits("2", 1, "P")}}, "1A:", ""},
		{"two deliveries with numbers of their own", []*parcel{first(1), second}, connectors.ShopShipments{Waiting: []connectors.ShopWaiting{waits("1", 3, "P"), waits("3", 1, "P")}}, "1A:1x1@P 2B:1x2@P,3x1@P", ""},
		{"the second, after the first", []*parcel{told(first(1)), second}, connectors.ShopShipments{Shipped: map[string]int64{"1": 1}, Waiting: []connectors.ShopWaiting{waits("1", 2, "P"), waits("3", 1, "P")}}, "2B:1x2@P,3x1@P", ""},
		{"somebody has said that the shop knows", []*parcel{told(first(2))}, connectors.ShopShipments{Waiting: []connectors.ShopWaiting{waits("1", 2, "P")}}, "", ""},
		{"more than the shop waits for", []*parcel{first(3)}, connectors.ShopShipments{Waiting: []connectors.ShopWaiting{waits("1", 2, "P")}}, "1A?:1x2@P", "Delivery DO-1: the shop does not wait for 1 × KAOS"},
		{"nothing of the order", []*parcel{{id: 3, number: "DO-3", goods: []goods{{99, 1, "LAIN"}}}}, connectors.ShopShipments{Waiting: []connectors.ShopWaiting{waits("1", 2, "P")}}, "3?:", "the shop does not wait for 1 × LAIN"},
		{"on hold there", []*parcel{first(1)}, connectors.ShopShipments{Held: true}, "1A?:", "the shop holds this order back"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := fmt.Sprint(tc.there.Waiting)
			loads, amiss := share(tc.parcels, order, products, tc.there)
			var said []string
			for _, load := range loads {
				var parts []string
				for _, part := range load.parts {
					var items []string
					for _, item := range part {
						items = append(items, fmt.Sprintf("%sx%d@%s", item.LineID, item.Quantity, item.LocationID))
					}
					parts = append(parts, strings.Join(items, ","))
				}
				said = append(said, fmt.Sprintf("%d%s%s:%s", load.id, load.tracking, map[bool]string{true: "?"}[load.incomplete], strings.Join(parts, ";")))
			}
			require.Equal(t, tc.want, strings.Join(said, " "))
			if tc.amiss == "" {
				require.Empty(t, amiss)
			} else {
				require.Contains(t, strings.Join(amiss, "\n"), tc.amiss)
			}
			require.Equal(t, before, fmt.Sprint(tc.there.Waiting), "what the shop said is not changed")
		})
	}
}
