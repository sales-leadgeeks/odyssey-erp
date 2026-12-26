package logistics

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	accountingmoney "github.com/odyssey-erp/odyssey-erp/internal/accounting/money"
)

// Service moves shipments along with the loads of distribution. Transport has the carriers, vehicles, drivers and trips.
type Service struct {
	repo *LogisticsRepository
}

// NewService creates a new logistics service
func NewService(db *pgxpool.Pool) *Service {
	return &Service{
		repo: NewRepository(db),
	}
}

// InTx returns a service that works in a transaction of the caller.
func InTx(tx pgx.Tx) *Service {
	return &Service{repo: &LogisticsRepository{db: tx}}
}

// VehicleType returns what kind of vehicle one is.
func (s *Service) VehicleType(ctx context.Context, companyID, vehicleID int64) (string, error) {
	return s.repo.VehicleType(ctx, companyID, vehicleID)
}

// GetShipment returns a shipment.
func (s *Service) GetShipment(ctx context.Context, companyID, shipmentID int64) (*Shipment, error) {
	return s.repo.GetShipment(ctx, companyID, shipmentID)
}

// CreateShipment creates a new draft shipment
func (s *Service) CreateShipment(ctx context.Context, input CreateShipmentInput) (*Shipment, error) {
	if input.ShipmentNumber == "" {
		return nil, fmt.Errorf("shipment number is required")
	}
	if input.ShipmentType != ShipmentTypeDelivery && input.ShipmentType != ShipmentTypeReturn &&
		input.ShipmentType != ShipmentTypeTransfer {
		return nil, fmt.Errorf("invalid shipment type")
	}
	if input.DestinationCity == "" && input.DestinationWarehouseID == nil {
		return nil, fmt.Errorf("destination city or warehouse is required")
	}

	shipmentID, err := s.repo.CreateShipment(ctx, input)
	if err != nil {
		return nil, fmt.Errorf("failed to create shipment: %w", err)
	}

	return s.repo.GetShipment(ctx, input.CompanyID, shipmentID)
}

// AddItemToShipment adds a line item (product) to a shipment
func (s *Service) AddItemToShipment(ctx context.Context, input AddShipmentLineInput) (*ShipmentLine, error) {
	shipment, err := s.repo.GetShipment(ctx, input.CompanyID, input.ShipmentID)
	if err != nil {
		return nil, fmt.Errorf("shipment not found: %w", err)
	}

	if shipment.Status != ShipmentStatusDraft {
		return nil, fmt.Errorf("can only add items to DRAFT shipments, current status: %s", shipment.Status)
	}

	lineID, err := s.repo.AddShipmentLine(ctx, input)
	if err != nil {
		return nil, fmt.Errorf("failed to add shipment line: %w", err)
	}

	quantity, err := accountingmoney.Parse(fmt.Sprintf("%f", input.Quantity), 4)
	if err != nil {
		return nil, fmt.Errorf("failed to map shipment quantity: %w", err)
	}
	var weight, volume *accountingmoney.Money
	if input.WeightKg != nil {
		value, parseErr := accountingmoney.Parse(fmt.Sprintf("%f", *input.WeightKg), 4)
		if parseErr != nil {
			return nil, fmt.Errorf("failed to map shipment weight: %w", parseErr)
		}
		weight = &value
	}
	if input.VolumeCbm != nil {
		value, parseErr := accountingmoney.Parse(fmt.Sprintf("%f", *input.VolumeCbm), 4)
		if parseErr != nil {
			return nil, fmt.Errorf("failed to map shipment volume: %w", parseErr)
		}
		volume = &value
	}
	return &ShipmentLine{
		ID:         lineID,
		CompanyID:  input.CompanyID,
		ShipmentID: input.ShipmentID,
		ProductID:  input.ProductID,
		Quantity:   quantity,
		WeightKg:   weight,
		VolumeCbm:  volume,
	}, nil
}

// DispatchShipment assigns transport (vehicle+driver OR carrier+service) and transitions to DISPATCHED
func (s *Service) DispatchShipment(ctx context.Context, companyID, shipmentID int64, vehicleID *int64, driverID *int64, carrierID *int64, carrierService *CarrierServiceType) error {
	shipment, err := s.repo.GetShipment(ctx, companyID, shipmentID)
	if err != nil {
		return fmt.Errorf("shipment not found: %w", err)
	}

	if shipment.Status != ShipmentStatusDraft && shipment.Status != ShipmentStatusConfirmed {
		return fmt.Errorf("can only dispatch DRAFT or CONFIRMED shipments, current status: %s", shipment.Status)
	}

	// Validate transport assignment: must have vehicle+driver XOR carrier+service
	hasOwnTransport := (vehicleID != nil && driverID != nil)
	hasCarrierService := (carrierID != nil && carrierService != nil)

	if !hasOwnTransport && !hasCarrierService {
		return fmt.Errorf("must assign either vehicle+driver or carrier+service")
	}
	if hasOwnTransport && hasCarrierService {
		return fmt.Errorf("cannot assign both vehicle+driver and carrier+service")
	}

	// Update shipment with transport assignment
	err = s.repo.UpdateShipmentDispatch(ctx, companyID, shipmentID, vehicleID, driverID, carrierID, carrierService)
	if err != nil {
		return fmt.Errorf("failed to dispatch shipment: %w", err)
	}

	// Transition to DISPATCHED status
	err = s.repo.UpdateShipmentStatus(ctx, companyID, shipmentID, ShipmentStatusDispatched)
	if err != nil {
		return fmt.Errorf("failed to update shipment status: %w", err)
	}

	return nil
}

// MarkShipmentInTransit advances a dispatched shipment once the vehicle or
// carrier has physically started the journey.
func (s *Service) MarkShipmentInTransit(ctx context.Context, companyID, shipmentID int64) error {
	shipment, err := s.repo.GetShipment(ctx, companyID, shipmentID)
	if err != nil {
		return fmt.Errorf("shipment not found: %w", err)
	}
	if shipment.Status != ShipmentStatusDispatched {
		return fmt.Errorf("can only start DISPATCHED shipments, current status: %s", shipment.Status)
	}
	if err := s.repo.UpdateShipmentStatus(ctx, companyID, shipmentID, ShipmentStatusInTransit); err != nil {
		return fmt.Errorf("failed to mark shipment in transit: %w", err)
	}
	return nil
}

// MarkShipmentDelivered transitions shipment from IN_TRANSIT to DELIVERED
func (s *Service) MarkShipmentDelivered(ctx context.Context, companyID, shipmentID int64, deliveredAt time.Time) error {
	shipment, err := s.repo.GetShipment(ctx, companyID, shipmentID)
	if err != nil {
		return fmt.Errorf("shipment not found: %w", err)
	}

	if shipment.Status != ShipmentStatusInTransit {
		return fmt.Errorf("can only mark IN_TRANSIT shipments as delivered, current status: %s", shipment.Status)
	}

	err = s.repo.UpdateShipmentStatus(ctx, companyID, shipmentID, ShipmentStatusDelivered)
	if err != nil {
		return fmt.Errorf("failed to mark shipment delivered: %w", err)
	}

	return nil
}
