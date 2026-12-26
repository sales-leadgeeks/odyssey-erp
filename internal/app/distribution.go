package app

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	accountingshared "github.com/odyssey-erp/odyssey-erp/internal/accounting/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/distribution"
	"github.com/odyssey-erp/odyssey-erp/internal/inventory"
	"github.com/odyssey-erp/odyssey-erp/internal/logistics"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// logisticsDistributionGateway adapts the logistics service to the narrow
// distribution port. The distribution package never sees logistics' SQLC
// models or repository types.
type logisticsDistributionGateway struct {
	service *logistics.Service
}

// NewDistributionHandler wires distribution to the application-owned
// logistics and inventory services. The adapter is kept in app so neither
// domain package needs to import the other.
func NewDistributionHandler(db *pgxpool.Pool, logisticsService *logistics.Service, inventoryService *inventory.Service) *distribution.Handler {
	service := distribution.NewServiceWithDependencies(distribution.NewRepository(db), distribution.Dependencies{
		Shipments: logisticsDistributionGateway{service: logisticsService},
		Inventory: inventoryDistributionGateway{service: inventoryService},
		Join: func(tx pgx.Tx) (distribution.ShipmentGateway, distribution.InventoryGateway, func(context.Context)) {
			stock := inventoryDistributionGateway{service: inventoryService, tx: tx, posted: new([]inventory.AdjustmentInput)}
			return logisticsDistributionGateway{service: logistics.InTx(tx)}, stock, stock.committed
		},
	})
	return distribution.NewHandler(service)
}

func (g logisticsDistributionGateway) CreateShipment(ctx context.Context, input distribution.ShipmentCreateInput) (int64, error) {
	shipment, err := g.service.CreateShipment(ctx, logistics.CreateShipmentInput{
		CompanyID:              input.CompanyID,
		ShipmentNumber:         input.ShipmentNumber,
		ShipmentType:           logistics.ShipmentType(input.ShipmentType),
		OriginWarehouseID:      input.OriginWarehouseID,
		DestinationWarehouseID: input.DestinationWarehouseID,
		DestinationAddress:     input.DestinationAddress,
		DestinationCity:        input.DestinationCity,
		DestinationCountry:     input.DestinationCountry,
		PlannedDispatchAt:      input.PlannedDispatchAt,
		PlannedDeliveryAt:      input.PlannedDeliveryAt,
		CreatedBy:              input.CreatedBy,
	})
	if err != nil {
		return 0, err
	}
	return shipment.ID, nil
}

func (g logisticsDistributionGateway) AddShipmentLine(ctx context.Context, input distribution.ShipmentLineInput) error {
	_, err := g.service.AddItemToShipment(ctx, logistics.AddShipmentLineInput{
		CompanyID:  input.CompanyID,
		ShipmentID: input.ShipmentID,
		ProductID:  input.ProductID,
		Quantity:   input.Quantity,
		WeightKg:   input.WeightKg,
		VolumeCbm:  input.VolumeCbm,
	})
	return err
}

func (g logisticsDistributionGateway) GetShipmentLines(ctx context.Context, shipmentID int64) ([]distribution.ShipmentLine, error) {
	lines, err := g.service.GetShipmentLines(ctx, shipmentID)
	if err != nil {
		return nil, err
	}
	result := make([]distribution.ShipmentLine, 0, len(lines))
	for _, line := range lines {
		result = append(result, distribution.ShipmentLine{ProductID: line.ProductID, Quantity: moneyFloat(line.Quantity.String())})
	}
	return result, nil
}

var carrierServices = []logistics.CarrierServiceType{logistics.CarrierServiceStandard, logistics.CarrierServiceExpress, logistics.CarrierServiceOvernight, logistics.CarrierServiceEconomy}

func (g logisticsDistributionGateway) DispatchShipment(ctx context.Context, companyID, shipmentID int64, vehicleID, driverID, carrierID *int64, carrierService *string) error {
	shipment, err := g.service.GetShipment(ctx, companyID, shipmentID)
	if err != nil {
		return err
	}
	if shipment.Status != logistics.ShipmentStatusDraft && shipment.Status != logistics.ShipmentStatusConfirmed {
		return &distribution.Refusal{Kind: shared.ErrConflict, Text: fmt.Sprintf("Shipment %s is %s and cannot be dispatched", shipment.ShipmentNumber, shipment.Status)}
	}
	var serviceType *logistics.CarrierServiceType
	if carrierService != nil {
		value := logistics.CarrierServiceType(*carrierService)
		if !slices.Contains(carrierServices, value) {
			return &distribution.Refusal{Kind: shared.ErrInvalidInput, Text: fmt.Sprintf("The service of the carrier is one of %v", carrierServices)}
		}
		serviceType = &value
	}
	return g.service.DispatchShipment(ctx, companyID, shipmentID, vehicleID, driverID, carrierID, serviceType)
}

func (g logisticsDistributionGateway) MarkShipmentInTransit(ctx context.Context, companyID, shipmentID int64) error {
	return g.service.MarkShipmentInTransit(ctx, companyID, shipmentID)
}

func (g logisticsDistributionGateway) MarkShipmentDelivered(ctx context.Context, companyID, shipmentID int64, deliveredAt time.Time) error {
	return g.service.MarkShipmentDelivered(ctx, companyID, shipmentID, deliveredAt)
}

func (g logisticsDistributionGateway) VehicleType(ctx context.Context, companyID, vehicleID int64) (string, error) {
	vehicle, err := g.service.GetVehicle(ctx, companyID, vehicleID)
	if err != nil {
		return "", err
	}
	return string(vehicle.VehicleType), nil
}

// inventoryDistributionGateway posts stock, in a transaction of distribution when it has
// one.
type inventoryDistributionGateway struct {
	service *inventory.Service
	tx      pgx.Tx
	posted  *[]inventory.AdjustmentInput
}

func (g inventoryDistributionGateway) PostAdjustments(ctx context.Context, inputs []distribution.InventoryAdjustmentInput) error {
	adjustments := make([]inventory.AdjustmentInput, 0, len(inputs))
	for _, input := range inputs {
		adjustments = append(adjustments, distributionAdjustment(input))
	}
	var err error
	if g.tx == nil {
		_, err = g.service.PostAdjustments(ctx, adjustments)
	} else if _, err = g.service.PostAdjustmentsTx(ctx, g.tx, adjustments); err == nil {
		*g.posted = append(*g.posted, adjustments...)
	}
	var hold *inventory.QualityHoldError
	switch {
	case errors.As(err, &hold): // answered as by the tills and the warehouse
		return &distribution.Refusal{Kind: shared.ErrConflict, Text: "quality hold", Details: map[string]any{"hold_id": hold.HoldID, "reason": hold.Reason}}
	case errors.Is(err, inventory.ErrNegativeStock):
		return &distribution.Refusal{Kind: shared.ErrConflict, Text: "There is not enough stock of the goods on the load"}
	case errors.Is(err, accountingshared.ErrInvalidPeriod), errors.Is(err, accountingshared.ErrPeriodLocked):
		return &distribution.Refusal{Kind: shared.ErrConflict, Text: shared.UserSafeMessage(err)}
	}
	return err
}

// committed records in the trail what the transaction has posted.
func (g inventoryDistributionGateway) committed(ctx context.Context) {
	for _, input := range *g.posted {
		g.service.RecordAdjustmentAudit(ctx, input)
	}
}

func distributionAdjustment(input distribution.InventoryAdjustmentInput) inventory.AdjustmentInput {
	return inventory.AdjustmentInput{
		Code:        input.Code,
		WarehouseID: input.WarehouseID,
		ProductID:   input.ProductID,
		Qty:         input.Quantity,
		Note:        input.Note,
		ActorID:     input.ActorID,
		RefModule:   input.RefModule,
		RefID:       input.RefID,
	}
}

func moneyFloat(value string) float64 {
	result, _ := strconv.ParseFloat(value, 64)
	return result
}
