package logistics

import (
	"time"

	accountingmoney "github.com/odyssey-erp/odyssey-erp/internal/accounting/money"
)

// Shipment represents goods in transit or scheduled for transit
type Shipment struct {
	ID                      int64
	CompanyID               int64
	ShipmentNumber          string
	Status                  ShipmentStatus
	ShipmentType            ShipmentType
	OriginWarehouseID       *int64
	DestinationWarehouseID  *int64
	DestinationAddress      string
	DestinationCity         string
	DestinationCountry      string
	DestinationContactName  string
	DestinationContactPhone string
	// Transport assignment: either vehicle+driver OR carrier+service
	VehicleID          *int64
	DriverID           *int64
	CarrierID          *int64
	CarrierServiceType *CarrierServiceType
	// Scheduling
	PlannedDispatchAt *time.Time
	PlannedDeliveryAt *time.Time
	ActualDispatchAt  *time.Time
	ActualDeliveryAt  *time.Time
	// Tracking
	TotalWeightKg   *accountingmoney.Money
	TotalVolumeCbm  *accountingmoney.Money
	FreightCharge   *accountingmoney.Money
	FreightCurrency string
	Notes           string
	CreatedAt       time.Time
	UpdatedAt       time.Time
	CreatedBy       int64
}

type ShipmentStatus string

const (
	ShipmentStatusDraft      ShipmentStatus = "DRAFT"
	ShipmentStatusConfirmed  ShipmentStatus = "CONFIRMED"
	ShipmentStatusDispatched ShipmentStatus = "DISPATCHED"
	ShipmentStatusInTransit  ShipmentStatus = "IN_TRANSIT"
	ShipmentStatusDelivered  ShipmentStatus = "DELIVERED"
	ShipmentStatusCancelled  ShipmentStatus = "CANCELLED"
)

type ShipmentType string

const (
	ShipmentTypeDelivery ShipmentType = "DELIVERY"
	ShipmentTypeReturn   ShipmentType = "RETURN"
	ShipmentTypeTransfer ShipmentType = "TRANSFER"
)

type CarrierServiceType string

const (
	CarrierServiceStandard  CarrierServiceType = "STANDARD"
	CarrierServiceExpress   CarrierServiceType = "EXPRESS"
	CarrierServiceOvernight CarrierServiceType = "OVERNIGHT"
	CarrierServiceEconomy   CarrierServiceType = "ECONOMY"
)

// ShipmentLine represents items in a shipment
type ShipmentLine struct {
	ID            int64
	CompanyID     int64
	ShipmentID    int64
	ProductID     int64
	Quantity      accountingmoney.Money
	WeightKg      *accountingmoney.Money
	VolumeCbm     *accountingmoney.Money
	LotNumber     string
	SerialNumbers []string
	CreatedAt     time.Time
}
