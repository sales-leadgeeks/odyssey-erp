package app

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/delivery/orders"
	"github.com/odyssey-erp/odyssey-erp/internal/distribution"
	"github.com/odyssey-erp/odyssey-erp/internal/logistics"
)

// LoadDeliveries lets loads send, complete and take back delivery orders through the module that owns them.
type LoadDeliveries struct{ Orders *orders.Service }

// Ship sends the goods of a delivery order, and says who brings them.
func (d LoadDeliveries) Ship(ctx context.Context, tx pgx.Tx, by distribution.Actor, id int64, vehicle, driver, tracking string) error {
	said := func(text string) *string {
		if text == "" {
			return nil
		}
		return &text
	}
	request := orders.MarkInTransitRequest{VehicleNumber: said(vehicle), DriverName: said(driver), TrackingNumber: said(tracking), UpdatedBy: by.UserID}
	_, err := d.Orders.In(tx).MarkInTransit(ctx, id, by.CompanyID, request)
	return err
}

// Complete says when a delivery arrived.
func (d LoadDeliveries) Complete(ctx context.Context, tx pgx.Tx, by distribution.Actor, id int64, at time.Time) error {
	_, err := d.Orders.In(tx).MarkDelivered(ctx, id, by.CompanyID, orders.MarkDeliveredRequest{DeliveredAt: at, UpdatedBy: by.UserID})
	return err
}

// ComeBack lets a delivery that did not get there wait again.
func (d LoadDeliveries) ComeBack(ctx context.Context, tx pgx.Tx, by distribution.Actor, id int64, reason string) error {
	return d.Orders.In(tx).ComeBack(ctx, id, by.CompanyID, reason)
}

// LoadTrips lets loads go with the trips of logistics.
type LoadTrips struct{ Transport *logistics.Transport }

// PutOn lets a planned trip carry a load.
func (t LoadTrips) PutOn(ctx context.Context, by distribution.Actor, trip int64, load string) error {
	return t.Transport.AddStop(ctx, logistics.Actor(by), trip, logistics.NewStop{Document: "LOAD " + load})
}

// TakeOff takes a load off the trips that have not left.
func (t LoadTrips) TakeOff(ctx context.Context, tx pgx.Tx, by distribution.Actor, load int64) error {
	return t.Transport.TakeOffLoad(ctx, tx, logistics.Actor(by), load)
}

// EndShipments ends the shipments of a load of an earlier release.
func (t LoadTrips) EndShipments(ctx context.Context, tx pgx.Tx, by distribution.Actor, load int64, arrived bool) error {
	return t.Transport.EndShipments(ctx, tx, logistics.Actor(by), load, arrived)
}
