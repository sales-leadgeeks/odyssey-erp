package cmms

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
)

// Repository persists CMMS entities.
type Repository struct {
	pool    *pgxpool.Pool
	queries *sqlc.Queries
}

// NewRepository constructs a repository wrapper.
func NewRepository(pool *pgxpool.Pool) *Repository {
	return &Repository{
		pool:    pool,
		queries: sqlc.New(pool),
	}
}

// =============================================================================
// Work Orders
// =============================================================================

func (r *Repository) InsertWorkOrder(ctx context.Context, req CreateWorkOrderRequest, number string) (WorkOrder, error) {
	id, err := r.queries.InsertWorkOrder(ctx, sqlc.InsertWorkOrderParams{
		CompanyID:      req.CompanyID,
		Number:         number,
		Title:          req.Title,
		Description:    pgtype.Text{String: req.Description, Valid: req.Description != ""},
		AssetID:        pgtype.Int8{Int64: valueOrZero(req.AssetID), Valid: req.AssetID != nil},
		LocationID:     pgtype.Int8{Int64: valueOrZero(req.LocationID), Valid: req.LocationID != nil},
		Priority:       string(req.Priority),
		Status:         string(WorkOrderStatusDraft),
		Category:       req.Category,
		RequesterID:    req.RequesterID,
		AssigneeID:     pgtype.Int8{Int64: valueOrZero(req.AssigneeID), Valid: req.AssigneeID != nil},
		PlannedStart:   pgtype.Timestamptz{Time: valueOrZeroTime(req.PlannedStart), Valid: req.PlannedStart != nil},
		PlannedEnd:     pgtype.Timestamptz{Time: valueOrZeroTime(req.PlannedEnd), Valid: req.PlannedEnd != nil},
		EstimatedHours: req.EstimatedHours,
		CreatedBy:      req.ActorID,
	})
	if err != nil {
		return WorkOrder{}, err
	}
	return r.GetWorkOrder(ctx, id, req.CompanyID)
}

// GetWorkOrder loads a work order of the company; ErrWorkOrderNotFound when
// the id is unknown or belongs to another company.
func (r *Repository) GetWorkOrder(ctx context.Context, id, companyID int64) (WorkOrder, error) {
	row, err := r.queries.GetWorkOrder(ctx, sqlc.GetWorkOrderParams{ID: id, CompanyID: companyID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return WorkOrder{}, ErrWorkOrderNotFound
		}
		return WorkOrder{}, err
	}
	return toWorkOrder(row), nil
}

func (r *Repository) ListWorkOrders(ctx context.Context, filter ListWorkOrdersFilter) ([]WorkOrder, error) {
	rows, err := r.queries.ListWorkOrders(ctx, sqlc.ListWorkOrdersParams{
		CompanyID:  filter.CompanyID,
		AssetID:    optInt8(filter.AssetID),
		LocationID: optInt8(filter.LocationID),
		AssigneeID: optInt8(filter.AssigneeID),
		Status:     optText(statusStringOrEmpty(filter.Status)),
		Priority:   optText(priorityStringOrEmpty(filter.Priority)),
		Category:   optText(filter.Category),
		DateFrom:   optTime(filter.DateFrom),
		DateTo:     optTime(filter.DateTo),
		RowLimit:   listLimit(filter.Limit),
		RowOffset:  int32(filter.Offset),
	})
	if err != nil {
		return nil, err
	}
	items := make([]WorkOrder, len(rows))
	for i, row := range rows {
		items[i] = toWorkOrderFromListRow(row)
	}
	return items, nil
}

// UpdateWorkOrderStatus moves a work order of the company from one status to
// another. It reports false when no row matched (unknown id, other company or
// the status changed since it was read).
func (r *Repository) UpdateWorkOrderStatus(ctx context.Context, id, companyID int64, from, to Status) (bool, error) {
	n, err := r.queries.UpdateWorkOrderStatus(ctx, sqlc.UpdateWorkOrderStatusParams{
		ID:         id,
		CompanyID:  companyID,
		FromStatus: string(from),
		Status:     string(to),
	})
	if err != nil {
		return false, err
	}
	return n == 1, nil
}

// CompleteWorkOrder sets an IN_PROGRESS or ON_HOLD work order of the company
// to COMPLETED, recording actualHours when given. It reports false when no
// row matched.
func (r *Repository) CompleteWorkOrder(ctx context.Context, id, companyID int64, actualHours *float64) (bool, error) {
	n, err := r.queries.CompleteWorkOrder(ctx, sqlc.CompleteWorkOrderParams{
		ID:          id,
		CompanyID:   companyID,
		ActualHours: pgtype.Float8{Float64: valueOrZeroFloat(actualHours), Valid: actualHours != nil},
	})
	if err != nil {
		return false, err
	}
	return n == 1, nil
}

// CloseWorkOrder sets a COMPLETED work order of the company to CLOSED. It
// reports false when no row matched.
func (r *Repository) CloseWorkOrder(ctx context.Context, id, companyID int64) (bool, error) {
	n, err := r.queries.CloseWorkOrder(ctx, sqlc.CloseWorkOrderParams{ID: id, CompanyID: companyID})
	if err != nil {
		return false, err
	}
	return n == 1, nil
}

// NextWorkOrderNumber returns the next number of the company, WO-<year>-<number>.
func (r *Repository) NextWorkOrderNumber(ctx context.Context, companyID int64) (string, error) {
	return r.queries.NextWorkOrderNumber(ctx, companyID)
}

// =============================================================================
// Work Order Tasks
// =============================================================================

// InsertTask adds a task to a work order. The caller checks that the work
// order belongs to req.CompanyID.
func (r *Repository) InsertTask(ctx context.Context, req CreateTaskRequest) (WorkOrderTask, error) {
	id, err := r.queries.InsertWorkOrderTask(ctx, sqlc.InsertWorkOrderTaskParams{
		WorkOrderID:    req.WorkOrderID,
		Sequence:       int32(req.Sequence),
		Title:          req.Title,
		Description:    pgtype.Text{String: req.Description, Valid: req.Description != ""},
		Status:         string(WorkOrderStatusDraft),
		AssigneeID:     pgtype.Int8{Int64: valueOrZero(req.AssigneeID), Valid: req.AssigneeID != nil},
		EstimatedHours: req.EstimatedHours,
	})
	if err != nil {
		return WorkOrderTask{}, err
	}
	return r.GetWorkOrderTask(ctx, id, req.CompanyID)
}

// GetWorkOrderTask loads a task of a work order of the company.
func (r *Repository) GetWorkOrderTask(ctx context.Context, id, companyID int64) (WorkOrderTask, error) {
	row, err := r.queries.GetWorkOrderTask(ctx, sqlc.GetWorkOrderTaskParams{ID: id, CompanyID: companyID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return WorkOrderTask{}, errors.New("cmms: task not found")
		}
		return WorkOrderTask{}, err
	}
	return toWorkOrderTask(row), nil
}

// ListWorkOrderTasks lists the tasks of a work order of the company.
func (r *Repository) ListWorkOrderTasks(ctx context.Context, companyID, workOrderID int64) ([]WorkOrderTask, error) {
	rows, err := r.queries.ListWorkOrderTasks(ctx, sqlc.ListWorkOrderTasksParams{WorkOrderID: workOrderID, CompanyID: companyID})
	if err != nil {
		return nil, err
	}
	items := make([]WorkOrderTask, len(rows))
	for i, row := range rows {
		items[i] = toWorkOrderTask(row)
	}
	return items, nil
}

// =============================================================================
// Assets
// =============================================================================

func (r *Repository) InsertAsset(ctx context.Context, req CreateAssetRequest) (Asset, error) {
	id, err := r.queries.InsertAsset(ctx, sqlc.InsertAssetParams{
		CompanyID:      req.CompanyID,
		Code:           req.Code,
		Name:           req.Name,
		Description:    pgtype.Text{String: req.Description, Valid: req.Description != ""},
		AssetType:      req.AssetType,
		ParentID:       pgtype.Int8{Int64: valueOrZero(req.ParentID), Valid: req.ParentID != nil},
		LocationID:     pgtype.Int8{Int64: valueOrZero(req.LocationID), Valid: req.LocationID != nil},
		Manufacturer:   pgtype.Text{String: req.Manufacturer, Valid: req.Manufacturer != ""},
		Model:          pgtype.Text{String: req.Model, Valid: req.Model != ""},
		SerialNumber:   pgtype.Text{String: req.SerialNumber, Valid: req.SerialNumber != ""},
		InstallDate:    pgtype.Date{Time: valueOrZeroTime(req.InstallDate), Valid: req.InstallDate != nil},
		WarrantyExpiry: pgtype.Date{Time: valueOrZeroTime(req.WarrantyExpiry), Valid: req.WarrantyExpiry != nil},
		Status:         "ACTIVE",
		Criticality:    req.Criticality,
	})
	if err != nil {
		return Asset{}, err
	}
	return r.GetAsset(ctx, id, req.CompanyID)
}

// GetAsset loads an asset of the company; ErrAssetNotFound when the id is
// unknown or belongs to another company.
func (r *Repository) GetAsset(ctx context.Context, id, companyID int64) (Asset, error) {
	row, err := r.queries.GetAsset(ctx, sqlc.GetAssetParams{ID: id, CompanyID: companyID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return Asset{}, ErrAssetNotFound
		}
		return Asset{}, err
	}
	return toAsset(row), nil
}

func (r *Repository) ListAssets(ctx context.Context, filter ListAssetsFilter) ([]Asset, error) {
	rows, err := r.queries.ListAssets(ctx, sqlc.ListAssetsParams{
		CompanyID:  filter.CompanyID,
		LocationID: optInt8(filter.LocationID),
		AssetType:  optText(filter.AssetType),
		Status:     optText(filter.Status),
		Search:     optText(filter.Search),
		RowLimit:   listLimit(filter.Limit),
		RowOffset:  int32(filter.Offset),
	})
	if err != nil {
		return nil, err
	}
	items := make([]Asset, len(rows))
	for i, row := range rows {
		items[i] = toAssetFromListRow(row)
	}
	return items, nil
}

// =============================================================================
// Locations
// =============================================================================

func (r *Repository) InsertLocation(ctx context.Context, req CreateLocationRequest) (Location, error) {
	id, err := r.queries.InsertLocation(ctx, sqlc.InsertLocationParams{
		CompanyID:   req.CompanyID,
		Code:        req.Code,
		Name:        req.Name,
		Description: pgtype.Text{String: req.Description, Valid: req.Description != ""},
		ParentID:    pgtype.Int8{Int64: valueOrZero(req.ParentID), Valid: req.ParentID != nil},
		Address:     pgtype.Text{String: req.Address, Valid: req.Address != ""},
		GpsLat:      pgtype.Float8{Float64: valueOrZeroFloat(req.GPSLat), Valid: req.GPSLat != nil},
		GpsLng:      pgtype.Float8{Float64: valueOrZeroFloat(req.GPSLng), Valid: req.GPSLng != nil},
		Active:      req.Active,
	})
	if err != nil {
		return Location{}, err
	}
	return r.GetLocation(ctx, id, req.CompanyID)
}

// GetLocation loads a location of the company; ErrLocationNotFound otherwise.
func (r *Repository) GetLocation(ctx context.Context, id, companyID int64) (Location, error) {
	row, err := r.queries.GetLocation(ctx, sqlc.GetLocationParams{ID: id, CompanyID: companyID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return Location{}, ErrLocationNotFound
		}
		return Location{}, err
	}
	return toLocation(row), nil
}

func (r *Repository) ListLocations(ctx context.Context, companyID int64) ([]Location, error) {
	rows, err := r.queries.ListLocations(ctx, companyID)
	if err != nil {
		return nil, err
	}
	items := make([]Location, len(rows))
	for i, row := range rows {
		items[i] = toLocation(row)
	}
	return items, nil
}

// =============================================================================
// PM Schedules
// =============================================================================

func (r *Repository) InsertPMSchedule(ctx context.Context, req CreatePMScheduleRequest) (PreventiveMaintenanceSchedule, error) {
	id, err := r.queries.InsertPMSchedule(ctx, sqlc.InsertPMScheduleParams{
		CompanyID:        req.CompanyID,
		AssetID:          req.AssetID,
		Name:             req.Name,
		Description:      pgtype.Text{String: req.Description, Valid: req.Description != ""},
		FrequencyType:    req.FrequencyType,
		FrequencyValue:   int32(req.FrequencyValue),
		MeterReadingType: pgtype.Text{String: req.MeterReadingType, Valid: req.MeterReadingType != ""},
		TaskTemplateID:   pgtype.Int8{Int64: valueOrZero(req.TaskTemplateID), Valid: req.TaskTemplateID != nil},
		NextDueDate:      pgtype.Date{Time: valueOrZeroTime(req.NextDueDate), Valid: req.NextDueDate != nil},
		NextDueMeter:     pgtype.Float8{Float64: valueOrZeroFloat(req.NextDueMeter), Valid: req.NextDueMeter != nil},
		Active:           req.Active,
	})
	if err != nil {
		return PreventiveMaintenanceSchedule{}, err
	}
	return r.GetPMSchedule(ctx, id, req.CompanyID)
}

// GetPMSchedule loads a PM schedule of the company; ErrPMScheduleNotFound
// when the id is unknown or belongs to another company.
func (r *Repository) GetPMSchedule(ctx context.Context, id, companyID int64) (PreventiveMaintenanceSchedule, error) {
	row, err := r.queries.GetPMSchedule(ctx, sqlc.GetPMScheduleParams{ID: id, CompanyID: companyID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return PreventiveMaintenanceSchedule{}, ErrPMScheduleNotFound
		}
		return PreventiveMaintenanceSchedule{}, err
	}
	return toPMSchedule(row), nil
}

// ListPMSchedules lists the PM schedules of the company for one asset.
func (r *Repository) ListPMSchedules(ctx context.Context, companyID, assetID int64) ([]PreventiveMaintenanceSchedule, error) {
	rows, err := r.queries.ListPMSchedules(ctx, sqlc.ListPMSchedulesParams{CompanyID: companyID, AssetID: assetID})
	if err != nil {
		return nil, err
	}
	items := make([]PreventiveMaintenanceSchedule, len(rows))
	for i, row := range rows {
		items[i] = toPMScheduleFromListRow(row)
	}
	return items, nil
}

// ListDuePMSchedules returns the active schedules of a company due on or
// before asOf (a UTC date).
func (r *Repository) ListDuePMSchedules(ctx context.Context, companyID int64, asOf time.Time) ([]PreventiveMaintenanceSchedule, error) {
	rows, err := r.queries.ListDuePMSchedules(ctx, sqlc.ListDuePMSchedulesParams{
		CompanyID: companyID,
		AsOf:      pgtype.Date{Time: asOf, Valid: true},
	})
	if err != nil {
		return nil, err
	}
	items := make([]PreventiveMaintenanceSchedule, len(rows))
	for i, row := range rows {
		items[i] = toPMScheduleFromDueListRow(row)
	}
	return items, nil
}

// =============================================================================
// Task Templates
// =============================================================================

func (r *Repository) InsertTaskTemplate(ctx context.Context, companyID int64, name, description, category string, estimatedHours float64, instructions, safetyNotes string, actorID int64) (TaskTemplate, error) {
	id, err := r.queries.InsertTaskTemplate(ctx, sqlc.InsertTaskTemplateParams{
		CompanyID:      companyID,
		Name:           name,
		Description:    pgtype.Text{String: description, Valid: description != ""},
		Category:       pgtype.Text{String: category, Valid: category != ""},
		EstimatedHours: estimatedHours,
		Instructions:   pgtype.Text{String: instructions, Valid: instructions != ""},
		SafetyNotes:    pgtype.Text{String: safetyNotes, Valid: safetyNotes != ""},
	})
	if err != nil {
		return TaskTemplate{}, err
	}
	return r.GetTaskTemplate(ctx, id, companyID)
}

// GetTaskTemplate loads a task template of the company.
func (r *Repository) GetTaskTemplate(ctx context.Context, id, companyID int64) (TaskTemplate, error) {
	row, err := r.queries.GetTaskTemplate(ctx, sqlc.GetTaskTemplateParams{ID: id, CompanyID: companyID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return TaskTemplate{}, ErrTaskTemplateNotFound
		}
		return TaskTemplate{}, err
	}
	return toTaskTemplate(row), nil
}

func (r *Repository) ListTaskTemplates(ctx context.Context, companyID int64) ([]TaskTemplate, error) {
	rows, err := r.queries.ListTaskTemplates(ctx, companyID)
	if err != nil {
		return nil, err
	}
	items := make([]TaskTemplate, len(rows))
	for i, row := range rows {
		items[i] = toTaskTemplate(row)
	}
	return items, nil
}

func (r *Repository) InsertTaskTemplateStep(ctx context.Context, taskTemplateID int64, sequence int, title, description string, estimatedHours float64, instructions string) error {
	return r.queries.InsertTaskTemplateStep(ctx, sqlc.InsertTaskTemplateStepParams{
		TaskTemplateID: taskTemplateID,
		Sequence:       int32(sequence),
		Title:          title,
		Description:    pgtype.Text{String: description, Valid: description != ""},
		EstimatedHours: estimatedHours,
		Instructions:   pgtype.Text{String: instructions, Valid: instructions != ""},
	})
}

// ListTaskTemplateSteps lists the steps of a task template of the company.
func (r *Repository) ListTaskTemplateSteps(ctx context.Context, companyID, taskTemplateID int64) ([]TaskTemplateStep, error) {
	rows, err := r.queries.ListTaskTemplateSteps(ctx, sqlc.ListTaskTemplateStepsParams{TaskTemplateID: taskTemplateID, CompanyID: companyID})
	if err != nil {
		return nil, err
	}
	items := make([]TaskTemplateStep, len(rows))
	for i, row := range rows {
		items[i] = toTaskTemplateStep(row)
	}
	return items, nil
}

// =============================================================================
// Spare Parts
// =============================================================================

func (r *Repository) InsertSparePart(ctx context.Context, req CreateSparePartRequest) (SparePart, error) {
	id, err := r.queries.InsertSparePart(ctx, sqlc.InsertSparePartParams{
		CompanyID:     req.CompanyID,
		Code:          req.Code,
		Name:          req.Name,
		Description:   pgtype.Text{String: req.Description, Valid: req.Description != ""},
		Category:      pgtype.Text{String: req.Category, Valid: req.Category != ""},
		UnitOfMeasure: req.UnitOfMeasure,
		MinQuantity:   req.MinQuantity,
		MaxQuantity:   req.MaxQuantity,
		ReorderPoint:  req.ReorderPoint,
		LeadTimeDays:  int32(req.LeadTimeDays),
		UnitCost:      req.UnitCost,
		CriticalSpare: req.CriticalSpare,
		ProductID:     pgtype.Int8{Int64: valueOrZero(req.ProductID), Valid: req.ProductID != nil},
		WarehouseID:   pgtype.Int8{Int64: valueOrZero(req.WarehouseID), Valid: req.WarehouseID != nil},
	})
	if err != nil {
		return SparePart{}, err
	}
	return r.GetSparePart(ctx, id, req.CompanyID)
}

// GetSparePart loads a spare part of the company; ErrSparePartNotFound
// otherwise.
func (r *Repository) GetSparePart(ctx context.Context, id, companyID int64) (SparePart, error) {
	row, err := r.queries.GetSparePart(ctx, sqlc.GetSparePartParams{ID: id, CompanyID: companyID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return SparePart{}, ErrSparePartNotFound
		}
		return SparePart{}, err
	}
	return toSparePart(row), nil
}

func (r *Repository) ListSpareParts(ctx context.Context, companyID int64) ([]SparePart, error) {
	rows, err := r.queries.ListSpareParts(ctx, companyID)
	if err != nil {
		return nil, err
	}
	items := make([]SparePart, len(rows))
	for i, row := range rows {
		part := toSparePart(sqlc.SparePart{
			ID: row.ID, CompanyID: row.CompanyID, Code: row.Code, Name: row.Name,
			Description: row.Description, Category: row.Category, UnitOfMeasure: row.UnitOfMeasure,
			MinQuantity: row.MinQuantity, MaxQuantity: row.MaxQuantity, ReorderPoint: row.ReorderPoint,
			LeadTimeDays: row.LeadTimeDays, UnitCost: row.UnitCost, CriticalSpare: row.CriticalSpare,
			CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt,
			ProductID: row.ProductID, WarehouseID: row.WarehouseID,
		})
		part.ProductSKU = row.ProductSku.String
		part.WarehouseCode = row.WarehouseCode.String
		items[i] = part
	}
	return items, nil
}

// SparePartProductVisible reports whether the product belongs to the company
// or is shared.
func (r *Repository) SparePartProductVisible(ctx context.Context, productID, companyID int64) (bool, error) {
	return r.queries.SparePartProductVisible(ctx, sqlc.SparePartProductVisibleParams{ProductID: productID, CompanyID: pgtype.Int8{Int64: companyID, Valid: true}})
}

// SparePartWarehouseVisible reports whether the warehouse's branch belongs to
// the company.
func (r *Repository) SparePartWarehouseVisible(ctx context.Context, warehouseID, companyID int64) (bool, error) {
	return r.queries.SparePartWarehouseVisible(ctx, sqlc.SparePartWarehouseVisibleParams{WarehouseID: warehouseID, CompanyID: companyID})
}

func (r *Repository) ListSparePartProductOptions(ctx context.Context, companyID int64) ([]SparePartOption, error) {
	rows, err := r.queries.ListSparePartProductOptions(ctx, pgtype.Int8{Int64: companyID, Valid: true})
	if err != nil {
		return nil, err
	}
	items := make([]SparePartOption, len(rows))
	for i, row := range rows {
		items[i] = SparePartOption{ID: row.ID, Code: row.Sku, Name: row.Name}
	}
	return items, nil
}

func (r *Repository) ListSparePartWarehouseOptions(ctx context.Context, companyID int64) ([]SparePartOption, error) {
	rows, err := r.queries.ListSparePartWarehouseOptions(ctx, companyID)
	if err != nil {
		return nil, err
	}
	items := make([]SparePartOption, len(rows))
	for i, row := range rows {
		items[i] = SparePartOption{ID: row.ID, Code: row.Code, Name: row.Name}
	}
	return items, nil
}

// =============================================================================
// Work Order Spare Parts
// =============================================================================

func (r *Repository) InsertWorkOrderSparePart(ctx context.Context, req AddSparePartRequest) (WorkOrderSparePart, error) {
	id, err := r.queries.InsertWorkOrderSparePart(ctx, sqlc.InsertWorkOrderSparePartParams{
		WorkOrderID: req.WorkOrderID,
		SparePartID: req.SparePartID,
		Quantity:    req.Quantity,
		UnitCost:    req.UnitCost,
		TotalCost:   req.Quantity * req.UnitCost,
	})
	if err != nil {
		return WorkOrderSparePart{}, err
	}
	return r.GetWorkOrderSparePart(ctx, id, req.CompanyID)
}

// GetWorkOrderSparePart loads a spare-part usage of a work order of the
// company; ErrSparePartUsageNotFound otherwise.
func (r *Repository) GetWorkOrderSparePart(ctx context.Context, id, companyID int64) (WorkOrderSparePart, error) {
	row, err := r.queries.GetWorkOrderSparePart(ctx, sqlc.GetWorkOrderSparePartParams{ID: id, CompanyID: companyID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return WorkOrderSparePart{}, ErrSparePartUsageNotFound
		}
		return WorkOrderSparePart{}, err
	}
	return toWorkOrderSparePart(row), nil
}

// ListWorkOrderSpareParts lists the spare-part usages of a work order of the
// company.
func (r *Repository) ListWorkOrderSpareParts(ctx context.Context, companyID, workOrderID int64) ([]WorkOrderSparePart, error) {
	rows, err := r.queries.ListWorkOrderSpareParts(ctx, sqlc.ListWorkOrderSparePartsParams{WorkOrderID: workOrderID, CompanyID: companyID})
	if err != nil {
		return nil, err
	}
	items := make([]WorkOrderSparePart, len(rows))
	for i, row := range rows {
		items[i] = toWorkOrderSparePart(row)
	}
	return items, nil
}

// IssueSparePart marks a usage of a work order of the company issued by
// actorID. It reports false when the usage was already issued (or does not
// exist in the company).
func (r *Repository) IssueSparePart(ctx context.Context, id, companyID, actorID int64) (bool, error) {
	n, err := r.queries.IssueWorkOrderSparePart(ctx, sqlc.IssueWorkOrderSparePartParams{
		ID:        id,
		CompanyID: companyID,
		IssuedBy:  pgtype.Int8{Int64: actorID, Valid: true},
	})
	if err != nil {
		return false, err
	}
	return n == 1, nil
}

// =============================================================================
// Meter Readings
// =============================================================================

func (r *Repository) InsertMeterReading(ctx context.Context, req CreateMeterReadingRequest) (MeterReading, error) {
	id, err := r.queries.InsertMeterReading(ctx, sqlc.InsertMeterReadingParams{
		AssetID:     req.AssetID,
		ReadingType: req.ReadingType,
		Value:       req.Value,
		ReadingDate: pgtype.Date{Time: req.ReadingDate, Valid: !req.ReadingDate.IsZero()},
		EnteredBy:   req.EnteredBy,
		Notes:       pgtype.Text{String: req.Notes, Valid: req.Notes != ""},
	})
	if err != nil {
		return MeterReading{}, err
	}
	return r.GetMeterReading(ctx, id, req.CompanyID)
}

// GetMeterReading loads a meter reading of an asset of the company.
func (r *Repository) GetMeterReading(ctx context.Context, id, companyID int64) (MeterReading, error) {
	row, err := r.queries.GetMeterReading(ctx, sqlc.GetMeterReadingParams{ID: id, CompanyID: companyID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return MeterReading{}, errors.New("cmms: meter reading not found")
		}
		return MeterReading{}, err
	}
	return toMeterReading(row), nil
}

// GetMeterReadings lists the latest readings of an asset of the company.
func (r *Repository) GetMeterReadings(ctx context.Context, companyID, assetID int64, readingType string, limit int) ([]MeterReading, error) {
	rows, err := r.queries.ListMeterReadings(ctx, sqlc.ListMeterReadingsParams{
		AssetID:     assetID,
		CompanyID:   companyID,
		ReadingType: pgtype.Text{String: readingType, Valid: readingType != ""},
		RowLimit:    int32(limit),
	})
	if err != nil {
		return nil, err
	}
	items := make([]MeterReading, len(rows))
	for i, row := range rows {
		items[i] = toMeterReading(row)
	}
	return items, nil
}

// =============================================================================
// Helpers for conversion
// =============================================================================

func toWorkOrder(row sqlc.GetWorkOrderRow) WorkOrder {
	var assetID, locationID, assigneeID *int64
	if row.AssetID.Valid {
		assetID = &row.AssetID.Int64
	}
	if row.LocationID.Valid {
		locationID = &row.LocationID.Int64
	}
	if row.AssigneeID.Valid {
		assigneeID = &row.AssigneeID.Int64
	}
	var plannedStart, plannedEnd, actualStart, actualEnd *time.Time
	if row.PlannedStart.Valid {
		plannedStart = &row.PlannedStart.Time
	}
	if row.PlannedEnd.Valid {
		plannedEnd = &row.PlannedEnd.Time
	}
	if row.ActualStart.Valid {
		actualStart = &row.ActualStart.Time
	}
	if row.ActualEnd.Valid {
		actualEnd = &row.ActualEnd.Time
	}
	return WorkOrder{
		ID:             row.ID,
		CompanyID:      row.CompanyID,
		Number:         row.Number,
		Title:          row.Title,
		Description:    row.Description.String,
		AssetID:        assetID,
		AssetName:      row.AssetName.String,
		LocationID:     locationID,
		LocationName:   row.LocationName.String,
		Priority:       Priority(row.Priority),
		Status:         Status(row.Status),
		Category:       row.Category,
		RequesterID:    row.RequesterID,
		AssigneeID:     assigneeID,
		PlannedStart:   plannedStart,
		PlannedEnd:     plannedEnd,
		ActualStart:    actualStart,
		ActualEnd:      actualEnd,
		EstimatedHours: row.EstimatedHours,
		ActualHours:    row.ActualHours,
		CreatedBy:      row.CreatedBy,
		CreatedAt:      row.CreatedAt.Time,
		UpdatedAt:      row.UpdatedAt.Time,
	}
}

func toWorkOrderFromListRow(row sqlc.ListWorkOrdersRow) WorkOrder {
	var assetID *int64
	if row.AssetID.Valid {
		assetID = &row.AssetID.Int64
	}
	var locationID *int64
	if row.LocationID.Valid {
		locationID = &row.LocationID.Int64
	}
	var assigneeID *int64
	if row.AssigneeID.Valid {
		assigneeID = &row.AssigneeID.Int64
	}
	var plannedStart *time.Time
	if row.PlannedStart.Valid {
		plannedStart = &row.PlannedStart.Time
	}
	var plannedEnd *time.Time
	if row.PlannedEnd.Valid {
		plannedEnd = &row.PlannedEnd.Time
	}

	return WorkOrder{
		ID:             row.ID,
		CompanyID:      row.CompanyID,
		Number:         row.Number,
		Title:          row.Title,
		Description:    row.Description.String,
		AssetID:        assetID,
		LocationID:     locationID,
		Priority:       Priority(row.Priority),
		Status:         Status(row.Status),
		Category:       row.Category,
		AssigneeID:     assigneeID,
		PlannedStart:   plannedStart,
		PlannedEnd:     plannedEnd,
		EstimatedHours: row.EstimatedHours,
		ActualHours:    row.ActualHours,
		CreatedAt:      row.CreatedAt.Time,
		UpdatedAt:      row.UpdatedAt.Time,
	}
}

func toWorkOrderTask(row sqlc.WorkOrderTask) WorkOrderTask {
	var assigneeID *int64
	if row.AssigneeID.Valid {
		assigneeID = &row.AssigneeID.Int64
	}
	var completedAt *time.Time
	if row.CompletedAt.Valid {
		completedAt = &row.CompletedAt.Time
	}
	return WorkOrderTask{
		ID:             row.ID,
		WorkOrderID:    row.WorkOrderID,
		Sequence:       int(row.Sequence),
		Title:          row.Title,
		Description:    row.Description.String,
		Status:         Status(row.Status),
		AssigneeID:     assigneeID,
		EstimatedHours: row.EstimatedHours,
		ActualHours:    row.ActualHours,
		CompletedAt:    completedAt,
		CreatedAt:      row.CreatedAt.Time,
		UpdatedAt:      row.UpdatedAt.Time,
	}
}

func toAsset(row sqlc.GetAssetRow) Asset {
	var parentID, locationID *int64
	if row.ParentID.Valid {
		parentID = &row.ParentID.Int64
	}
	if row.LocationID.Valid {
		locationID = &row.LocationID.Int64
	}
	var installDate, warrantyExpiry *time.Time
	if row.InstallDate.Valid {
		installDate = &row.InstallDate.Time
	}
	if row.WarrantyExpiry.Valid {
		warrantyExpiry = &row.WarrantyExpiry.Time
	}
	return Asset{
		ID:             row.ID,
		CompanyID:      row.CompanyID,
		Code:           row.Code,
		Name:           row.Name,
		Description:    row.Description.String,
		AssetType:      row.AssetType,
		ParentID:       parentID,
		LocationID:     locationID,
		Manufacturer:   row.Manufacturer.String,
		Model:          row.Model.String,
		SerialNumber:   row.SerialNumber.String,
		InstallDate:    installDate,
		WarrantyExpiry: warrantyExpiry,
		Status:         row.Status,
		Criticality:    row.Criticality,
		CreatedAt:      row.CreatedAt.Time,
		UpdatedAt:      row.UpdatedAt.Time,
	}
}

func toLocation(row sqlc.Location) Location {
	var parentID *int64
	if row.ParentID.Valid {
		parentID = &row.ParentID.Int64
	}
	var gpsLat, gpsLng *float64
	if row.GpsLat.Valid {
		gpsLat = &row.GpsLat.Float64
	}
	if row.GpsLng.Valid {
		gpsLng = &row.GpsLng.Float64
	}
	return Location{
		ID:          row.ID,
		CompanyID:   row.CompanyID,
		Code:        row.Code,
		Name:        row.Name,
		Description: row.Description.String,
		ParentID:    parentID,
		Address:     row.Address.String,
		GPSLat:      gpsLat,
		GPSLng:      gpsLng,
		Active:      row.Active,
		CreatedAt:   row.CreatedAt.Time,
		UpdatedAt:   row.UpdatedAt.Time,
	}
}

func toPMSchedule(row sqlc.GetPMScheduleRow) PreventiveMaintenanceSchedule {
	var taskTemplateID *int64
	if row.TaskTemplateID.Valid {
		taskTemplateID = &row.TaskTemplateID.Int64
	}
	var nextDueDate *time.Time
	if row.NextDueDate.Valid {
		nextDueDate = &row.NextDueDate.Time
	}
	var nextDueMeter *float64
	if row.NextDueMeter.Valid {
		nextDueMeter = &row.NextDueMeter.Float64
	}
	return PreventiveMaintenanceSchedule{
		ID:               row.ID,
		CompanyID:        row.CompanyID,
		AssetID:          row.AssetID,
		Name:             row.Name,
		Description:      row.Description.String,
		FrequencyType:    row.FrequencyType,
		FrequencyValue:   int(row.FrequencyValue),
		MeterReadingType: row.MeterReadingType.String,
		TaskTemplateID:   taskTemplateID,
		NextDueDate:      nextDueDate,
		NextDueMeter:     nextDueMeter,
		Active:           row.Active,
		CreatedAt:        row.CreatedAt.Time,
		UpdatedAt:        row.UpdatedAt.Time,
	}
}

func toAssetFromListRow(row sqlc.ListAssetsRow) Asset {
	var parentID *int64
	if row.ParentID.Valid {
		parentID = &row.ParentID.Int64
	}
	var locationID *int64
	if row.LocationID.Valid {
		locationID = &row.LocationID.Int64
	}
	var installDate *time.Time
	if row.InstallDate.Valid {
		installDate = &row.InstallDate.Time
	}
	var warrantyExpiry *time.Time
	if row.WarrantyExpiry.Valid {
		warrantyExpiry = &row.WarrantyExpiry.Time
	}
	return Asset{
		ID:             row.ID,
		CompanyID:      row.CompanyID,
		Code:           row.Code,
		Name:           row.Name,
		Description:    row.Description.String,
		AssetType:      row.AssetType,
		ParentID:       parentID,
		LocationID:     locationID,
		Manufacturer:   row.Manufacturer.String,
		Model:          row.Model.String,
		SerialNumber:   row.SerialNumber.String,
		InstallDate:    installDate,
		WarrantyExpiry: warrantyExpiry,
		Status:         row.Status,
		Criticality:    row.Criticality,
		CreatedAt:      row.CreatedAt.Time,
		UpdatedAt:      row.UpdatedAt.Time,
	}
}

func toTaskTemplate(row sqlc.TaskTemplate) TaskTemplate {
	return TaskTemplate{
		ID:             row.ID,
		CompanyID:      row.CompanyID,
		Name:           row.Name,
		Description:    row.Description.String,
		Category:       row.Category.String,
		EstimatedHours: row.EstimatedHours,
		Instructions:   row.Instructions.String,
		SafetyNotes:    row.SafetyNotes.String,
		CreatedAt:      row.CreatedAt.Time,
		UpdatedAt:      row.UpdatedAt.Time,
	}
}

func toTaskTemplateStep(row sqlc.TaskTemplateStep) TaskTemplateStep {
	return TaskTemplateStep{
		ID:             row.ID,
		TaskTemplateID: row.TaskTemplateID,
		Sequence:       int(row.Sequence),
		Title:          row.Title,
		Description:    row.Description.String,
		EstimatedHours: row.EstimatedHours,
		Instructions:   row.Instructions.String,
		CreatedAt:      row.CreatedAt.Time,
	}
}

func toPMScheduleFromListRow(row sqlc.ListPMSchedulesRow) PreventiveMaintenanceSchedule {
	var taskTemplateID *int64
	if row.TaskTemplateID.Valid {
		taskTemplateID = &row.TaskTemplateID.Int64
	}
	var nextDueDate *time.Time
	if row.NextDueDate.Valid {
		nextDueDate = &row.NextDueDate.Time
	}
	var nextDueMeter *float64
	if row.NextDueMeter.Valid {
		nextDueMeter = &row.NextDueMeter.Float64
	}

	return PreventiveMaintenanceSchedule{
		ID:               row.ID,
		CompanyID:        row.CompanyID,
		AssetID:          row.AssetID,
		Name:             row.Name,
		Description:      row.Description.String,
		FrequencyType:    row.FrequencyType,
		FrequencyValue:   int(row.FrequencyValue),
		MeterReadingType: row.MeterReadingType.String,
		TaskTemplateID:   taskTemplateID,
		NextDueDate:      nextDueDate,
		NextDueMeter:     nextDueMeter,
		Active:           row.Active,
		CreatedAt:        row.CreatedAt.Time,
		UpdatedAt:        row.UpdatedAt.Time,
	}
}

func toPMScheduleFromDueListRow(row sqlc.ListDuePMSchedulesRow) PreventiveMaintenanceSchedule {
	var taskTemplateID *int64
	if row.TaskTemplateID.Valid {
		taskTemplateID = &row.TaskTemplateID.Int64
	}
	var nextDueDate *time.Time
	if row.NextDueDate.Valid {
		nextDueDate = &row.NextDueDate.Time
	}
	var nextDueMeter *float64
	if row.NextDueMeter.Valid {
		nextDueMeter = &row.NextDueMeter.Float64
	}

	return PreventiveMaintenanceSchedule{
		ID:               row.ID,
		CompanyID:        row.CompanyID,
		AssetID:          row.AssetID,
		Name:             row.Name,
		Description:      row.Description.String,
		FrequencyType:    row.FrequencyType,
		FrequencyValue:   int(row.FrequencyValue),
		MeterReadingType: row.MeterReadingType.String,
		TaskTemplateID:   taskTemplateID,
		NextDueDate:      nextDueDate,
		NextDueMeter:     nextDueMeter,
		Active:           row.Active,
		CreatedAt:        row.CreatedAt.Time,
		UpdatedAt:        row.UpdatedAt.Time,
	}
}

func toSparePart(row sqlc.SparePart) SparePart {
	var productID, warehouseID *int64
	if row.ProductID.Valid {
		productID = &row.ProductID.Int64
	}
	if row.WarehouseID.Valid {
		warehouseID = &row.WarehouseID.Int64
	}
	return SparePart{
		ID:            row.ID,
		CompanyID:     row.CompanyID,
		Code:          row.Code,
		Name:          row.Name,
		Description:   row.Description.String,
		Category:      row.Category.String,
		UnitOfMeasure: row.UnitOfMeasure,
		MinQuantity:   row.MinQuantity,
		MaxQuantity:   row.MaxQuantity,
		ReorderPoint:  row.ReorderPoint,
		LeadTimeDays:  int(row.LeadTimeDays),
		UnitCost:      row.UnitCost,
		CriticalSpare: row.CriticalSpare,
		ProductID:     productID,
		WarehouseID:   warehouseID,
		CreatedAt:     row.CreatedAt.Time,
		UpdatedAt:     row.UpdatedAt.Time,
	}
}

func toWorkOrderSparePart(row sqlc.WorkOrderSparePart) WorkOrderSparePart {
	var issuedAt *time.Time
	if row.IssuedAt.Valid {
		issuedAt = &row.IssuedAt.Time
	}
	var issuedBy *int64
	if row.IssuedBy.Valid {
		issuedBy = &row.IssuedBy.Int64
	}
	return WorkOrderSparePart{
		ID:          row.ID,
		WorkOrderID: row.WorkOrderID,
		SparePartID: row.SparePartID,
		Quantity:    row.Quantity,
		UnitCost:    row.UnitCost,
		TotalCost:   row.TotalCost,
		IssuedAt:    issuedAt,
		IssuedBy:    issuedBy,
		CreatedAt:   row.CreatedAt.Time,
	}
}

func toMeterReading(row sqlc.MeterReading) MeterReading {
	return MeterReading{
		ID:          row.ID,
		AssetID:     row.AssetID,
		ReadingType: row.ReadingType,
		Value:       row.Value,
		ReadingDate: row.ReadingDate.Time,
		EnteredBy:   row.EnteredBy,
		Notes:       row.Notes.String,
		CreatedAt:   row.CreatedAt.Time,
	}
}

// Helper functions
func valueOrZero(ptr *int64) int64 {
	if ptr == nil {
		return 0
	}
	return *ptr
}

func valueOrZeroTime(ptr *time.Time) time.Time {
	if ptr == nil {
		return time.Time{}
	}
	return *ptr
}

func valueOrZeroFloat(ptr *float64) float64 {
	if ptr == nil {
		return 0
	}
	return *ptr
}

// optText maps a list filter onto a nullable query argument: "" (after
// trimming) is NULL, which the list queries read as "any".
func optText(v string) pgtype.Text {
	v = strings.TrimSpace(v)
	return pgtype.Text{String: v, Valid: v != ""}
}

// optInt8 maps an optional id filter onto a nullable query argument.
func optInt8(v *int64) pgtype.Int8 {
	if v == nil {
		return pgtype.Int8{}
	}
	return pgtype.Int8{Int64: *v, Valid: true}
}

// optTime maps an optional time filter onto a nullable query argument.
func optTime(v *time.Time) pgtype.Timestamptz {
	if v == nil {
		return pgtype.Timestamptz{}
	}
	return pgtype.Timestamptz{Time: *v, Valid: true}
}

// defaultListLimit is the page size of a list call that passes no limit.
const defaultListLimit = 50

// listLimit returns limit, or defaultListLimit when it is not positive (a
// LIMIT 0 would return no rows).
func listLimit(limit int) int32 {
	if limit <= 0 {
		return defaultListLimit
	}
	return int32(limit)
}

func statusStringOrEmpty(s *Status) string {
	if s == nil {
		return ""
	}
	return string(*s)
}

func priorityStringOrEmpty(p *Priority) string {
	if p == nil {
		return ""
	}
	return string(*p)
}

// ListAllDuePMSchedules returns the active schedules of every company due on
// or before asOf (a UTC date).
func (r *Repository) ListAllDuePMSchedules(ctx context.Context, asOf time.Time) ([]PreventiveMaintenanceSchedule, error) {
	rows, err := r.queries.ListAllDuePMSchedules(ctx, pgtype.Date{Time: asOf, Valid: true})
	if err != nil {
		return nil, err
	}
	items := make([]PreventiveMaintenanceSchedule, len(rows))
	for i, row := range rows {
		items[i] = toPMScheduleFromAllDueListRow(row)
	}
	return items, nil
}

// GeneratePMWorkOrderTx advances a schedule of the company and inserts and
// links its PM work order in one transaction. The advance runs first as a
// compare-and-set against the due values sched was loaded with
// (sched.NextDueDate, sched.NextDueMeter); when another scan has already
// advanced the schedule it matches no row and the transaction rolls back with
// ErrPMScheduleAdvanced before any work order is inserted.
func (r *Repository) GeneratePMWorkOrderTx(ctx context.Context, req CreateWorkOrderRequest, number string, sched PreventiveMaintenanceSchedule, nextDate time.Time, nextMeter float64) (WorkOrder, error) {
	schedID, companyID := sched.ID, sched.CompanyID
	if companyID <= 0 || req.CompanyID != companyID {
		return WorkOrder{}, errors.New("cmms: PM work order company does not match the schedule company")
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return WorkOrder{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	qtx := r.queries.WithTx(tx)

	var nextDatePg pgtype.Date
	if !nextDate.IsZero() {
		nextDatePg = pgtype.Date{Time: nextDate, Valid: true}
	}
	var nextMeterPg pgtype.Float8
	if nextMeter > 0 {
		nextMeterPg = pgtype.Float8{Float64: nextMeter, Valid: true}
	}
	var expectedDatePg pgtype.Date
	if sched.NextDueDate != nil {
		expectedDatePg = pgtype.Date{Time: *sched.NextDueDate, Valid: true}
	}
	var expectedMeterPg pgtype.Float8
	if sched.NextDueMeter != nil {
		expectedMeterPg = pgtype.Float8{Float64: *sched.NextDueMeter, Valid: true}
	}
	advanced, err := qtx.UpdatePMScheduleNextDue(ctx, sqlc.UpdatePMScheduleNextDueParams{
		ID:            schedID,
		CompanyID:     companyID,
		NextDueDate:   nextDatePg,
		NextDueMeter:  nextMeterPg,
		ExpectedDate:  expectedDatePg,
		ExpectedMeter: expectedMeterPg,
	})
	if err != nil {
		return WorkOrder{}, err
	}
	if advanced == 0 {
		return WorkOrder{}, ErrPMScheduleAdvanced
	}

	woID, err := qtx.InsertWorkOrder(ctx, sqlc.InsertWorkOrderParams{
		CompanyID:      req.CompanyID,
		Number:         number,
		Title:          req.Title,
		Description:    pgtype.Text{String: req.Description, Valid: req.Description != ""},
		AssetID:        pgtype.Int8{Int64: valueOrZero(req.AssetID), Valid: req.AssetID != nil},
		LocationID:     pgtype.Int8{Int64: valueOrZero(req.LocationID), Valid: req.LocationID != nil},
		Priority:       string(req.Priority),
		Category:       req.Category,
		Status:         "REQUESTED",
		RequesterID:    req.RequesterID,
		AssigneeID:     pgtype.Int8{Int64: valueOrZero(req.AssigneeID), Valid: req.AssigneeID != nil},
		PlannedStart:   pgtype.Timestamptz{Time: valueOrZeroTime(req.PlannedStart), Valid: req.PlannedStart != nil},
		PlannedEnd:     pgtype.Timestamptz{Time: valueOrZeroTime(req.PlannedEnd), Valid: req.PlannedEnd != nil},
		EstimatedHours: req.EstimatedHours,
		CreatedBy:      req.ActorID,
	})
	if err != nil {
		return WorkOrder{}, err
	}
	if sched.TaskTemplateID != nil {
		if _, err := tx.Exec(ctx, `INSERT INTO work_order_tasks(work_order_id,sequence,title,description,status,estimated_hours)
			SELECT $1,s.sequence,s.title,s.description,'PLANNED',s.estimated_hours FROM task_template_steps s JOIN task_templates t ON t.id=s.task_template_id WHERE t.id=$2 AND t.company_id=$3 ORDER BY s.sequence`, woID, *sched.TaskTemplateID, companyID); err != nil {
			return WorkOrder{}, err
		}
	}
	if err := qtx.LinkWorkOrderPMSchedule(ctx, sqlc.LinkWorkOrderPMScheduleParams{
		ID:           woID,
		CompanyID:    companyID,
		PmScheduleID: pgtype.Int8{Int64: schedID, Valid: true},
	}); err != nil {
		return WorkOrder{}, err
	}

	if err := tx.Commit(ctx); err != nil {
		return WorkOrder{}, err
	}

	return r.GetWorkOrder(ctx, woID, companyID)
}

func toPMScheduleFromAllDueListRow(row sqlc.ListAllDuePMSchedulesRow) PreventiveMaintenanceSchedule {
	return PreventiveMaintenanceSchedule{
		ID:               row.ID,
		CompanyID:        row.CompanyID,
		AssetID:          row.AssetID,
		Name:             row.Name,
		Description:      row.Description.String,
		FrequencyType:    row.FrequencyType,
		FrequencyValue:   int(row.FrequencyValue),
		MeterReadingType: row.MeterReadingType.String,
		TaskTemplateID:   &row.TaskTemplateID.Int64, // simplified handling for brevity
		NextDueDate: func() *time.Time {
			if row.NextDueDate.Valid {
				return &row.NextDueDate.Time
			} else {
				return nil
			}
		}(),
		NextDueMeter: func() *float64 {
			if row.NextDueMeter.Valid {
				return &row.NextDueMeter.Float64
			} else {
				return nil
			}
		}(),
		Active:    row.Active,
		CreatedAt: row.CreatedAt.Time,
		UpdatedAt: row.UpdatedAt.Time,
	}
}

// =============================================================================
// Advanced CMMS Features (Predictive Maintenance, IoT)
// =============================================================================

func (r *Repository) CreateIoTSensor(ctx context.Context, sensor IoTSensor) (int64, error) {
	return r.queries.CreateIoTSensor(ctx, sqlc.CreateIoTSensorParams{
		CompanyID:  sensor.CompanyID,
		AssetID:    sensor.AssetID,
		SensorCode: sensor.SensorCode,
		SensorType: sensor.SensorType,
		Status:     sensor.Status,
	})
}

// GetIoTSensor loads an IoT sensor of the company.
func (r *Repository) GetIoTSensor(ctx context.Context, id, companyID int64) (IoTSensor, error) {
	row, err := r.queries.GetIoTSensor(ctx, sqlc.GetIoTSensorParams{ID: id, CompanyID: companyID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return IoTSensor{}, ErrIoTSensorNotFound
		}
		return IoTSensor{}, err
	}
	var lastReadingAt *time.Time
	if row.LastReadingAt.Valid {
		lastReadingAt = &row.LastReadingAt.Time
	}
	var lastReadingValue *float64
	if row.LastReadingValue.Valid {
		value, valueErr := row.LastReadingValue.Float64Value()
		if valueErr == nil {
			lastReading := value.Float64
			lastReadingValue = &lastReading
		}
	}
	return IoTSensor{
		ID:               row.ID,
		CompanyID:        row.CompanyID,
		AssetID:          row.AssetID,
		SensorCode:       row.SensorCode,
		SensorType:       row.SensorType,
		Status:           row.Status,
		LastReadingAt:    lastReadingAt,
		LastReadingValue: lastReadingValue,
		CreatedAt:        row.CreatedAt.Time,
	}, nil
}

func (r *Repository) InsertIoTReading(ctx context.Context, sensorID int64, value float64) (int64, error) {
	val := pgtype.Numeric{}
	if err := val.Scan(fmt.Sprintf("%f", value)); err != nil {
		return 0, err
	}
	return r.queries.InsertIoTReading(ctx, sqlc.InsertIoTReadingParams{
		SensorID: sensorID,
		Value:    val,
	})
}

// InsertIoTReadingAt stores a reading of a sensor of the company. A sensor
// of another company inserts nothing and returns ErrIoTSensorNotFound.
func (r *Repository) InsertIoTReadingAt(ctx context.Context, companyID, sensorID int64, value float64, timestamp time.Time) (int64, error) {
	val := pgtype.Numeric{}
	if err := val.Scan(fmt.Sprintf("%f", value)); err != nil {
		return 0, err
	}
	id, err := r.queries.InsertIoTReadingAt(ctx, sqlc.InsertIoTReadingAtParams{
		SensorID:  sensorID,
		CompanyID: companyID,
		Value:     val,
		ReadingAt: pgtype.Timestamptz{Time: timestamp, Valid: true},
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, ErrIoTSensorNotFound
	}
	return id, err
}

// UpdateIoTSensorReading records the latest reading on a sensor of the
// company.
func (r *Repository) UpdateIoTSensorReading(ctx context.Context, companyID, sensorID int64, val float64, ts time.Time) error {
	numericVal := pgtype.Numeric{}
	if err := numericVal.Scan(fmt.Sprintf("%f", val)); err != nil {
		return err
	}
	var lastReading pgtype.Timestamptz
	lastReading.Time = ts
	lastReading.Valid = true
	return r.queries.UpdateIoTSensorReading(ctx, sqlc.UpdateIoTSensorReadingParams{
		ID:               sensorID,
		CompanyID:        companyID,
		LastReadingAt:    lastReading,
		LastReadingValue: numericVal,
	})
}

func (r *Repository) CreatePredictiveModel(ctx context.Context, model PredictiveModel) (int64, error) {
	acc := pgtype.Numeric{}
	if err := acc.Scan(fmt.Sprintf("%f", model.Accuracy)); err != nil {
		return 0, err
	}
	return r.queries.CreatePredictiveModel(ctx, sqlc.CreatePredictiveModelParams{
		CompanyID: model.CompanyID,
		AssetType: model.AssetType,
		ModelName: model.ModelName,
		Version:   model.Version,
		Accuracy:  acc,
		IsActive:  model.IsActive,
	})
}

// CreatePredictiveAlert inserts an open alert. It returns
// ErrPredictiveAlertExists when an open alert for the same company, asset,
// sensor and model already exists.
func (r *Repository) CreatePredictiveAlert(ctx context.Context, alert PredictiveAlert) (int64, error) {
	if err := alert.Validate(); err != nil {
		return 0, err
	}
	id, err := r.queries.CreatePredictiveAlert(ctx, sqlc.CreatePredictiveAlertParams{
		CompanyID:   alert.CompanyID,
		AssetID:     alert.AssetID,
		SensorID:    pgtype.Int8{Int64: *alert.SensorID, Valid: true},
		ModelID:     pgtype.Int8{Int64: *alert.ModelID, Valid: true},
		Severity:    alert.Severity,
		Description: alert.Description,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, ErrPredictiveAlertExists
	}
	return id, err
}

// Keep the projection query local to the repository until sqlc is regenerated.
// The checked-in generated query still contains the old heuristic predicate;
// using the pool here keeps runtime behavior aligned with the service-level
// threshold without modifying generated files.
const listPredictiveAnomaliesQuery = `
SELECT s.company_id, s.asset_id, s.id AS sensor_id, m.id AS model_id,
       r.value, r.timestamp
FROM cmms_iot_sensors s
JOIN assets a ON a.id = s.asset_id AND a.company_id = s.company_id
JOIN LATERAL (
    SELECT value, timestamp
    FROM cmms_iot_readings r
    WHERE r.sensor_id = s.id
    ORDER BY r.timestamp DESC, r.id DESC
    LIMIT 1
) r ON TRUE
JOIN LATERAL (
    SELECT pm.id
    FROM cmms_predictive_models pm
    WHERE pm.company_id = s.company_id
      AND pm.is_active = TRUE
      AND (pm.asset_type = '' OR pm.asset_type = a.asset_type)
    ORDER BY pm.deployed_at DESC, pm.id DESC
    LIMIT 1
) m ON TRUE
WHERE s.company_id = $1
  AND NOT EXISTS (
      SELECT 1
      FROM cmms_predictive_alerts pa
      WHERE pa.company_id = s.company_id
        AND pa.asset_id = s.asset_id
        AND pa.sensor_id = s.id
        AND pa.model_id = m.id
        AND pa.resolved_at IS NULL
  )
`

func (r *Repository) ListPredictiveAnomalies(ctx context.Context, companyID int64) ([]PredictiveAnomaly, error) {
	if r == nil || r.pool == nil {
		return nil, errors.New("cmms: repository is not configured")
	}
	rows, err := r.pool.Query(ctx, listPredictiveAnomaliesQuery, companyID)
	if err != nil {
		return nil, err
	}
	items := make([]PredictiveAnomaly, 0)
	defer rows.Close()
	for rows.Next() {
		var (
			anomaly   PredictiveAnomaly
			value     pgtype.Numeric
			timeValue pgtype.Timestamptz
		)
		if err := rows.Scan(
			&anomaly.CompanyID,
			&anomaly.AssetID,
			&anomaly.SensorID,
			&anomaly.ModelID,
			&value,
			&timeValue,
		); err != nil {
			return nil, err
		}
		converted, valueErr := value.Float64Value()
		if valueErr != nil {
			return nil, fmt.Errorf("cmms: convert predictive reading: %w", valueErr)
		}
		anomaly.Value = converted.Float64
		anomaly.Timestamp = timeValue.Time
		items = append(items, anomaly)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}

// ResolvePredictiveAlert resolves a predictive alert of the company.
func (r *Repository) ResolvePredictiveAlert(ctx context.Context, id, companyID int64) error {
	return r.queries.ResolvePredictiveAlert(ctx, sqlc.ResolvePredictiveAlertParams{ID: id, CompanyID: companyID})
}
