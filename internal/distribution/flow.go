package distribution

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
)

// ShipmentGateway is the small logistics port used by distribution. Keeping
// this interface here prevents the planning module from depending on the
// logistics repository or its generated database types.
type ShipmentGateway interface {
	CreateShipment(context.Context, ShipmentCreateInput) (int64, error)
	AddShipmentLine(context.Context, ShipmentLineInput) error
	GetShipmentLines(context.Context, int64) ([]ShipmentLine, error)
	// What follows names the company before the shipment or the vehicle.
	DispatchShipment(ctx context.Context, companyID, shipmentID int64, vehicleID, driverID, carrierID *int64, carrierService *string) error
	MarkShipmentInTransit(ctx context.Context, companyID, shipmentID int64) error
	MarkShipmentDelivered(ctx context.Context, companyID, shipmentID int64, deliveredAt time.Time) error
	// VehicleType is the type of a vehicle, for planning rules that require one.
	VehicleType(ctx context.Context, companyID, vehicleID int64) (string, error)
}

// InventoryGateway is the inventory boundary used when a delivered load
// leaves its origin warehouse. Implementations are responsible for invoking
// the normal inventory-to-GL integration hooks, and refuse goods that are on a quality
// hold.
type InventoryGateway interface {
	PostAdjustments(context.Context, []InventoryAdjustmentInput) error
}

type ShipmentCreateInput struct {
	CompanyID              int64
	ShipmentNumber         string
	ShipmentType           string
	OriginWarehouseID      *int64
	DestinationWarehouseID *int64
	DestinationAddress     string
	DestinationCity        string
	DestinationCountry     string
	PlannedDispatchAt      *time.Time
	PlannedDeliveryAt      *time.Time
	CreatedBy              int64
}

type ShipmentLineInput struct {
	CompanyID  int64
	ShipmentID int64
	ProductID  int64
	Quantity   float64
	WeightKg   *float64
	VolumeCbm  *float64
}

type ShipmentLine struct {
	ProductID int64
	Quantity  float64
}

type InventoryAdjustmentInput struct {
	Code        string
	WarehouseID int64
	ProductID   int64
	Quantity    float64
	Note        string
	ActorID     int64
	RefModule   string
	RefID       string
}

// Dependencies are the modules that take part in the life of a load.
type Dependencies struct {
	Shipments ShipmentGateway
	Inventory InventoryGateway
	// Join returns both bound to a transaction, and what is left to do once it has
	// been committed. Without it they work beside the transaction.
	Join func(pgx.Tx) (ShipmentGateway, InventoryGateway, func(context.Context))
}
