package logistics

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
)

// LogisticsRepository reads and writes shipments.
type LogisticsRepository struct {
	db sqlc.DBTX // a pool or a transaction
}

// NewRepository creates a new logistics repository
func NewRepository(db *pgxpool.Pool) *LogisticsRepository {
	return &LogisticsRepository{db: db}
}

// VehicleType returns what kind of vehicle one is.
func (r *LogisticsRepository) VehicleType(ctx context.Context, companyID, vehicleID int64) (string, error) {
	return sqlc.New(r.db).VehicleType(ctx, sqlc.VehicleTypeParams{ID: vehicleID, CompanyID: companyID})
}

type CreateShipmentInput struct {
	CompanyID               int64
	ShipmentNumber          string
	ShipmentType            ShipmentType
	OriginWarehouseID       *int64
	DestinationWarehouseID  *int64
	DestinationAddress      string
	DestinationCity         string
	DestinationCountry      string
	DestinationContactName  string
	DestinationContactPhone string
	PlannedDispatchAt       *time.Time
	PlannedDeliveryAt       *time.Time
	CreatedBy               int64
}

func (r *LogisticsRepository) CreateShipment(ctx context.Context, input CreateShipmentInput) (int64, error) {
	queries := sqlc.New(r.db)
	return queries.CreateShipment(ctx, sqlc.CreateShipmentParams{
		CompanyID:               input.CompanyID,
		ShipmentNumber:          input.ShipmentNumber,
		ShipmentType:            string(input.ShipmentType),
		OriginWarehouseID:       pgtype.Int8{Int64: coalesceInt64(input.OriginWarehouseID), Valid: input.OriginWarehouseID != nil},
		DestinationWarehouseID:  pgtype.Int8{Int64: coalesceInt64(input.DestinationWarehouseID), Valid: input.DestinationWarehouseID != nil},
		DestinationAddress:      pgtype.Text{String: input.DestinationAddress, Valid: input.DestinationAddress != ""},
		DestinationCity:         pgtype.Text{String: input.DestinationCity, Valid: input.DestinationCity != ""},
		DestinationCountry:      pgtype.Text{String: input.DestinationCountry, Valid: input.DestinationCountry != ""},
		DestinationContactName:  pgtype.Text{String: input.DestinationContactName, Valid: input.DestinationContactName != ""},
		DestinationContactPhone: pgtype.Text{String: input.DestinationContactPhone, Valid: input.DestinationContactPhone != ""},
		PlannedDispatchAt:       timeToTimestamptz(input.PlannedDispatchAt),
		PlannedDeliveryAt:       timeToTimestamptz(input.PlannedDeliveryAt),
		CreatedBy:               input.CreatedBy,
	})
}

func (r *LogisticsRepository) GetShipment(ctx context.Context, companyID, shipmentID int64) (*Shipment, error) {
	queries := sqlc.New(r.db)
	s, err := queries.GetShipment(ctx, sqlc.GetShipmentParams{ID: shipmentID, CompanyID: companyID})
	if err != nil {
		return nil, err
	}
	return mapShipment(s), nil
}

func (r *LogisticsRepository) UpdateShipmentStatus(ctx context.Context, companyID, shipmentID int64, status ShipmentStatus) error {
	queries := sqlc.New(r.db)
	return shared.Changed(queries.UpdateShipmentStatus(ctx, sqlc.UpdateShipmentStatusParams{
		ID:        shipmentID,
		CompanyID: companyID,
		Status:    string(status),
	}))
}

func (r *LogisticsRepository) UpdateShipmentDispatch(ctx context.Context, companyID, shipmentID int64, vehicleID *int64, driverID *int64, carrierID *int64, carrierService *CarrierServiceType) error {
	queries := sqlc.New(r.db)
	if carrierID != nil {
		var cs string
		if carrierService != nil {
			cs = string(*carrierService)
		}
		return shared.Changed(queries.AssignShipmentTransportCarrier(ctx, sqlc.AssignShipmentTransportCarrierParams{
			ID:                 shipmentID,
			CompanyID:          companyID,
			CarrierID:          pgtype.Int8{Int64: *carrierID, Valid: true},
			CarrierServiceType: pgtype.Text{String: cs, Valid: cs != ""},
		}))
	}
	if vehicleID != nil && driverID != nil {
		return shared.Changed(queries.AssignShipmentTransportFleet(ctx, sqlc.AssignShipmentTransportFleetParams{
			ID:        shipmentID,
			CompanyID: companyID,
			VehicleID: pgtype.Int8{Int64: *vehicleID, Valid: true},
			DriverID:  pgtype.Int8{Int64: *driverID, Valid: true},
		}))
	}
	return fmt.Errorf("must provide either carrierID or vehicleID+driverID")
}

func coalesceInt64(ptr *int64) int64 {
	if ptr == nil {
		return 0
	}
	return *ptr
}

func mapShipment(s sqlc.Shipment) *Shipment {
	var origin, dest, vID, dID, cID *int64
	if s.OriginWarehouseID.Valid {
		v := s.OriginWarehouseID.Int64
		origin = &v
	}
	if s.DestinationWarehouseID.Valid {
		v := s.DestinationWarehouseID.Int64
		dest = &v
	}
	if s.VehicleID.Valid {
		v := s.VehicleID.Int64
		vID = &v
	}
	if s.DriverID.Valid {
		v := s.DriverID.Int64
		dID = &v
	}
	if s.CarrierID.Valid {
		v := s.CarrierID.Int64
		cID = &v
	}

	var cst *CarrierServiceType
	if s.CarrierServiceType.Valid {
		v := CarrierServiceType(s.CarrierServiceType.String)
		cst = &v
	}

	return &Shipment{
		ID:                      s.ID,
		CompanyID:               s.CompanyID,
		ShipmentNumber:          s.ShipmentNumber,
		Status:                  ShipmentStatus(s.Status),
		ShipmentType:            ShipmentType(s.ShipmentType),
		OriginWarehouseID:       origin,
		DestinationWarehouseID:  dest,
		DestinationAddress:      s.DestinationAddress.String,
		DestinationCity:         s.DestinationCity.String,
		DestinationCountry:      s.DestinationCountry.String,
		DestinationContactName:  s.DestinationContactName.String,
		DestinationContactPhone: s.DestinationContactPhone.String,
		VehicleID:               vID,
		DriverID:                dID,
		CarrierID:               cID,
		CarrierServiceType:      cst,
		PlannedDispatchAt:       timestamptzToTime(s.PlannedDispatchAt),
		PlannedDeliveryAt:       timestamptzToTime(s.PlannedDeliveryAt),
		ActualDispatchAt:        timestamptzToTime(s.ActualDispatchAt),
		ActualDeliveryAt:        timestamptzToTime(s.ActualDeliveryAt),
		Notes:                   s.Notes.String,
		CreatedAt:               s.CreatedAt.Time,
		UpdatedAt:               s.UpdatedAt.Time,
		CreatedBy:               s.CreatedBy,
	}
}

type AddShipmentLineInput struct {
	CompanyID     int64
	ShipmentID    int64
	ProductID     int64
	Quantity      float64
	WeightKg      *float64
	VolumeCbm     *float64
	LotNumber     string
	SerialNumbers []string
}

func (r *LogisticsRepository) AddShipmentLine(ctx context.Context, input AddShipmentLineInput) (int64, error) {
	queries := sqlc.New(r.db)
	return queries.AddShipmentLine(ctx, sqlc.AddShipmentLineParams{
		CompanyID:  input.CompanyID,
		ShipmentID: input.ShipmentID,
		ProductID:  input.ProductID,
		Quantity:   floatToNumeric(input.Quantity),
		WeightKg:   optFloatToNumeric(input.WeightKg),
		VolumeCbm:  optFloatToNumeric(input.VolumeCbm),
	})
}

func timeToTimestamptz(t *time.Time) pgtype.Timestamptz {
	if t == nil {
		return pgtype.Timestamptz{Valid: false}
	}
	return pgtype.Timestamptz{Time: *t, Valid: true}
}

func timestamptzToTime(tz pgtype.Timestamptz) *time.Time {
	if !tz.Valid {
		return nil
	}
	return &tz.Time
}

func floatToNumeric(f float64) pgtype.Numeric {
	var n pgtype.Numeric
	_ = n.Scan(fmt.Sprintf("%f", f))
	return n
}

func optFloatToNumeric(f *float64) pgtype.Numeric {
	if f == nil {
		return pgtype.Numeric{Valid: false}
	}
	var n pgtype.Numeric
	_ = n.Scan(fmt.Sprintf("%f", *f))
	return n
}
