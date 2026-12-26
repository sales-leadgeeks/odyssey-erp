package marketplace

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/odyssey-erp/odyssey-erp/internal/connectors"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
)

// shipments tells the shop what is on its way.
func (r *run) shipments(ctx context.Context) error {
	if !r.settings.SendShipments {
		return nil
	}
	due, err := r.queries.ShopOrdersToShip(ctx, sqlc.ShopOrdersToShipParams{ConnectionID: r.connection, CompanyID: r.company})
	if err != nil {
		return fmt.Errorf("look for shipments: %w", err)
	}
	return r.oneByOne(ctx, due, 0.75, r.shipOne)
}

// parcel is a delivery from here.
type parcel struct {
	id       int64
	number   string
	tracking string
	told     bool // the shop, before
	goods    []goods
}

type goods struct {
	productID, quantity int64
	sku                 string
}

// shipOne asks the shop how much of an order it knows to be shipped, and tells it the rest, a delivery at a time. Nothing
// is remembered of what was asked before: after an answer that was lost the shop knows of the shipment, or it does not and
// is told again.
func (r *run) shipOne(ctx context.Context, id int64) error {
	row, order, err := r.order(ctx, id)
	if err != nil {
		return err
	}
	var before content
	if err := json.Unmarshal(row.Settled, &before); err != nil {
		return fmt.Errorf("read what was settled: %w", err)
	}
	rows, err := r.queries.ShippedHere(ctx, sqlc.ShippedHereParams{SalesOrderID: row.SalesOrderID.Int64, CompanyID: r.company})
	if err != nil {
		return fmt.Errorf("read deliveries: %w", err)
	}
	var parcels []*parcel
	for _, line := range rows {
		if line.ProductID == before.Shipping { // its cost is no goods
			line.Quantity = 0
		}
		if len(parcels) == 0 || parcels[len(parcels)-1].id != line.ID {
			parcels = append(parcels, &parcel{id: line.ID, number: line.DocNumber, tracking: line.TrackingNumber, told: line.Told})
		}
		of := parcels[len(parcels)-1]
		of.goods = append(of.goods, goods{line.ProductID, line.Quantity, line.Sku})
	}
	products, err := r.productsOf(ctx, order, before)
	if err != nil {
		return err
	}
	there, err := r.shop.Shipments(ctx, row.RemoteID)
	if err != nil {
		return asked(err)
	}
	loads, amiss := share(parcels, order, products, there)
	for _, load := range loads {
		for _, part := range load.parts {
			if err := r.shop.Ship(ctx, connectors.ShopParcel{Items: part, TrackingNumber: load.tracking, TellCustomer: r.settings.TellCustomers}); err != nil {
				return asked(err)
			}
		}
		if load.incomplete {
			continue
		}
		if err := r.queries.ShopKnowsDeliveries(ctx, sqlc.ShopKnowsDeliveriesParams{OrderID: id, CompanyID: r.company, DeliveryOrderID: load.id}); err != nil {
			return fmt.Errorf("store shipment: %w", err)
		}
		if len(load.parts) > 0 {
			r.note(ctx, "ship", id, map[string]any{"delivery_order_id": load.id, "order": row.RemoteID})
		}
	}
	if len(amiss) > 0 {
		return r.failed(ctx, id, strings.Join(amiss, "\n"))
	}
	_, err = r.queries.ShopOrderWorked(ctx, sqlc.ShopOrderWorkedParams{ID: id, CompanyID: r.company})
	return err
}

// load is what the shop is told of a delivery: one parcel from each of its places.
type load struct {
	id         int64
	tracking   string
	parts      [][]connectors.ShopWaiting
	incomplete bool // the shop does not know all of it afterwards
}

// share compares what has left here with what the shop knows, and divides the difference among what it still waits for.
// What it knows counts for the deliveries that left first. What it cannot be told is said in amiss.
func share(parcels []*parcel, order connectors.ShopOrder, products map[string]int64, there connectors.ShopShipments) (loads []load, amiss []string) {
	lines := map[int64][]string{} // of the order, by product here
	for _, line := range order.Lines {
		if product, known := products[line.VariantID]; known {
			lines[product] = append(lines[product], line.ID)
		}
	}
	known := map[int64]int64{} // pieces of a product that the shop has as shipped
	for product, of := range lines {
		for _, line := range of {
			known[product] += there.Shipped[line]
		}
	}
	waiting := slices.Clone(there.Waiting)
	for _, p := range parcels {
		var items []connectors.ShopWaiting
		complete := true
		for _, g := range p.goods {
			covered := min(known[g.productID], g.quantity)
			known[g.productID] -= covered
			rest := g.quantity - covered
			if p.told {
				continue
			}
			for i := range waiting {
				if take := min(rest, waiting[i].Quantity); take > 0 && slices.Contains(lines[g.productID], waiting[i].LineID) {
					item := waiting[i]
					item.Quantity = take
					items = append(items, item)
					waiting[i].Quantity -= take
					rest -= take
				}
			}
			if rest > 0 {
				complete = false
				if there.Held && len(lines[g.productID]) > 0 {
					amiss = append(amiss, say("Surat jalan %s: toko menahan pesanan ini, jadi %d × %s belum dapat diberitahukan", "Delivery %s: the shop holds this order back, so it cannot be told of %d × %s yet", p.number, rest, g.sku))
				} else {
					amiss = append(amiss, say("Surat jalan %s: toko tidak menunggu %d × %s", "Delivery %s: the shop does not wait for %d × %s", p.number, rest, g.sku))
				}
			}
		}
		if p.told {
			continue
		}
		of := load{id: p.id, tracking: p.tracking, incomplete: !complete}
		places := map[string]int{}
		for _, item := range items {
			at, begun := places[item.LocationID]
			if !begun {
				at = len(of.parts)
				places[item.LocationID] = at
				of.parts = append(of.parts, nil)
			}
			of.parts[at] = append(of.parts[at], item)
		}
		loads = append(loads, of)
	}
	return loads, amiss
}
