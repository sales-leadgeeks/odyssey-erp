package cmms

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// AuditPort records audit events for CMMS writes.
type AuditPort interface {
	Record(ctx context.Context, log shared.AuditLog) error
}

// Audit entities written by the CMMS service.
const (
	AuditEntityAsset              = "cmms_asset"
	AuditEntityWorkOrder          = "cmms_work_order"
	AuditEntityPMSchedule         = "cmms_pm_schedule"
	AuditEntityMeterReading       = "cmms_meter_reading"
	AuditEntitySparePart          = "cmms_spare_part"
	AuditEntityWorkOrderSparePart = "cmms_work_order_spare_part"
	AuditEntityIoTSensor          = "cmms_iot_sensor"
	AuditEntityIoTReading         = "cmms_iot_reading"
	AuditEntityPredictiveModel    = "cmms_predictive_model"
	AuditEntityPredictiveAlert    = "cmms_predictive_alert"
)

// ServiceRepository is the persistence contract used by the CMMS service.
// Keeping the contract at the service boundary makes predictive evaluation
// testable without a database while the SQL repository remains the production
// implementation.
type ServiceRepository interface {
	InsertWorkOrder(ctx context.Context, req CreateWorkOrderRequest, number string) (WorkOrder, error)
	GetWorkOrder(ctx context.Context, id, companyID int64) (WorkOrder, error)
	ListWorkOrders(ctx context.Context, filter ListWorkOrdersFilter) ([]WorkOrder, error)
	UpdateWorkOrderStatus(ctx context.Context, id, companyID int64, from, to Status) (bool, error)
	CountWorkOrdersWithPrefix(ctx context.Context, companyID int64, prefix string) (int64, error)
	InsertTask(ctx context.Context, req CreateTaskRequest) (WorkOrderTask, error)
	ListWorkOrderTasks(ctx context.Context, companyID, workOrderID int64) ([]WorkOrderTask, error)
	InsertAsset(ctx context.Context, req CreateAssetRequest) (Asset, error)
	GetAsset(ctx context.Context, id, companyID int64) (Asset, error)
	ListAssets(ctx context.Context, filter ListAssetsFilter) ([]Asset, error)
	InsertLocation(ctx context.Context, req CreateLocationRequest) (Location, error)
	GetLocation(ctx context.Context, id, companyID int64) (Location, error)
	ListLocations(ctx context.Context, companyID int64) ([]Location, error)
	GetTaskTemplate(ctx context.Context, id, companyID int64) (TaskTemplate, error)
	InsertPMSchedule(ctx context.Context, req CreatePMScheduleRequest) (PreventiveMaintenanceSchedule, error)
	GetPMSchedule(ctx context.Context, id, companyID int64) (PreventiveMaintenanceSchedule, error)
	ListPMSchedules(ctx context.Context, companyID, assetID int64) ([]PreventiveMaintenanceSchedule, error)
	ListAllDuePMSchedules(ctx context.Context, asOf time.Time) ([]PreventiveMaintenanceSchedule, error)
	GeneratePMWorkOrderTx(ctx context.Context, req CreateWorkOrderRequest, number string, sched PreventiveMaintenanceSchedule, nextDate time.Time, nextMeter float64) (WorkOrder, error)
	InsertMeterReading(ctx context.Context, req CreateMeterReadingRequest) (MeterReading, error)
	GetMeterReadings(ctx context.Context, companyID, assetID int64, readingType string, limit int) ([]MeterReading, error)
	InsertSparePart(ctx context.Context, req CreateSparePartRequest) (SparePart, error)
	GetSparePart(ctx context.Context, id, companyID int64) (SparePart, error)
	ListSpareParts(ctx context.Context, companyID int64) ([]SparePart, error)
	SparePartProductVisible(ctx context.Context, productID, companyID int64) (bool, error)
	SparePartWarehouseVisible(ctx context.Context, warehouseID, companyID int64) (bool, error)
	ListSparePartProductOptions(ctx context.Context, companyID int64) ([]SparePartOption, error)
	ListSparePartWarehouseOptions(ctx context.Context, companyID int64) ([]SparePartOption, error)
	InsertWorkOrderSparePart(ctx context.Context, req AddSparePartRequest) (WorkOrderSparePart, error)
	IssueSparePart(ctx context.Context, id, companyID, actorID int64) (bool, error)
	GetIoTSensor(ctx context.Context, id, companyID int64) (IoTSensor, error)
	CreateIoTSensor(ctx context.Context, sensor IoTSensor) (int64, error)
	InsertIoTReadingAt(ctx context.Context, companyID, sensorID int64, value float64, timestamp time.Time) (int64, error)
	UpdateIoTSensorReading(ctx context.Context, companyID, sensorID int64, val float64, ts time.Time) error
	CreatePredictiveModel(ctx context.Context, model PredictiveModel) (int64, error)
	CreatePredictiveAlert(ctx context.Context, alert PredictiveAlert) (int64, error)
	ListPredictiveAnomalies(ctx context.Context, companyID int64) ([]PredictiveAnomaly, error)
	CloseWorkOrder(ctx context.Context, id, companyID int64) (bool, error)
	CompleteWorkOrder(ctx context.Context, id, companyID int64, actualHours *float64) (bool, error)
	GetWorkOrderSparePart(ctx context.Context, id, companyID int64) (WorkOrderSparePart, error)
	ListDuePMSchedules(ctx context.Context, companyID int64, asOf time.Time) ([]PreventiveMaintenanceSchedule, error)
	ListWorkOrderSpareParts(ctx context.Context, companyID, workOrderID int64) ([]WorkOrderSparePart, error)
}

var _ ServiceRepository = (*Repository)(nil)

// DefaultPredictiveThreshold is the service-level fallback for predictive
// evaluations. Threshold selection belongs to the service so callers can
// replace it with a rule that uses the complete anomaly projection.
const DefaultPredictiveThreshold = 1000.0

// PredictiveThresholdRule resolves the threshold for one predictive anomaly.
// The service rejects a non-finite value returned by the rule.
type PredictiveThresholdRule func(PredictiveAnomaly) float64

// PredictiveThreshold is retained as a concise alias for callers that prefer
// to name the injected dependency as a threshold rather than a rule.
type PredictiveThreshold = PredictiveThresholdRule

func defaultPredictiveThreshold(_ PredictiveAnomaly) float64 {
	return DefaultPredictiveThreshold
}

// Service orchestrates CMMS operations.
type Service struct {
	repo                ServiceRepository
	now                 func() time.Time
	predictiveThreshold PredictiveThresholdRule
	audit               AuditPort
}

// SetAuditLogger attaches the audit sink. Without one, writes are not audited.
func (s *Service) SetAuditLogger(audit AuditPort) {
	s.audit = audit
}

// AuditLoggerConfigured reports whether an audit sink is attached; used by
// the composition-root wiring tests.
func (s *Service) AuditLoggerConfigured() bool { return s.audit != nil }

// record writes an audit event after a successful write. The write has
// already committed, so a failing audit sink is logged rather than returned.
func (s *Service) record(ctx context.Context, actorID int64, entity, action string, entityID int64, meta map[string]any) {
	if s.audit == nil {
		return
	}
	if err := s.audit.Record(ctx, shared.AuditLog{
		ActorID:  actorID,
		Action:   action,
		Entity:   entity,
		EntityID: strconv.FormatInt(entityID, 10),
		Meta:     meta,
	}); err != nil {
		slog.Default().Warn("cmms: record audit event", slog.String("entity", entity), slog.String("action", action), slog.Int64("entity_id", entityID), slog.Any("error", err))
	}
}

// NewService constructs a Service instance.
func NewService(repo ServiceRepository) *Service {
	return &Service{repo: repo, now: time.Now, predictiveThreshold: defaultPredictiveThreshold}
}

// NewServiceWithPredictiveThreshold constructs a Service with an injected
// threshold rule for predictive evaluations. A nil rule restores the default.
func NewServiceWithPredictiveThreshold(repo ServiceRepository, rule PredictiveThresholdRule) *Service {
	service := NewService(repo)
	if rule != nil {
		service.predictiveThreshold = rule
	}
	return service
}

// NewServiceWithThresholdRule is an explicit alias for callers that describe
// the injected threshold dependency as a rule.
func NewServiceWithThresholdRule(repo ServiceRepository, rule PredictiveThresholdRule) *Service {
	return NewServiceWithPredictiveThreshold(repo, rule)
}

// WithNow overrides the clock for deterministic tests.
func (s *Service) WithNow(now func() time.Time) {
	if now != nil {
		s.now = now
	}
}

// CreateWorkOrder inserts a new work order after validating inputs. The
// asset and location must belong to req.CompanyID (ErrAssetNotFound,
// ErrLocationNotFound). RequesterID and AssigneeID are users, which are not
// company-scoped, so they are not checked here.
func (s *Service) CreateWorkOrder(ctx context.Context, req CreateWorkOrderRequest) (WorkOrder, error) {
	if err := req.Validate(); err != nil {
		return WorkOrder{}, err
	}
	if req.AssetID != nil {
		if _, err := s.AssetForCompany(ctx, *req.AssetID, req.CompanyID); err != nil {
			return WorkOrder{}, err
		}
	}
	if req.LocationID != nil {
		if _, err := s.locationForCompany(ctx, *req.LocationID, req.CompanyID); err != nil {
			return WorkOrder{}, err
		}
	}

	// Generate work order number
	number, err := s.generateWorkOrderNumber(ctx, req.CompanyID)
	if err != nil {
		return WorkOrder{}, err
	}

	wo, err := s.repo.InsertWorkOrder(ctx, req, number)
	if err != nil {
		return WorkOrder{}, err
	}
	s.record(ctx, req.ActorID, AuditEntityWorkOrder, "create", wo.ID, map[string]any{"number": wo.Number, "company_id": wo.CompanyID, "category": wo.Category})
	return wo, nil
}

func (s *Service) generateWorkOrderNumber(ctx context.Context, companyID int64) (string, error) {
	// Simple numbering: WO-YYYY-XXXXX
	year := time.Now().Year()
	prefix := fmt.Sprintf("WO-%d-", year)
	count, err := s.repo.CountWorkOrdersWithPrefix(ctx, companyID, prefix)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%s%05d", prefix, count+1), nil
}

// GetWorkOrder loads a work order of the company; ErrWorkOrderNotFound for
// an unknown id or one of another company.
func (s *Service) GetWorkOrder(ctx context.Context, id, companyID int64) (WorkOrder, error) {
	return s.workOrderForCompany(ctx, id, companyID)
}

// ListWorkOrders returns work orders filtered by various criteria.
func (s *Service) ListWorkOrders(ctx context.Context, filter ListWorkOrdersFilter) ([]WorkOrder, error) {
	return s.repo.ListWorkOrders(ctx, filter)
}

// UpdateWorkOrderStatus transitions a work order of the company along the
// transition map. COMPLETED and CLOSED are owned by CompleteWorkOrder and
// CloseWorkOrder and are refused here. Setting the current status is an
// idempotent no-op.
func (s *Service) UpdateWorkOrderStatus(ctx context.Context, id, companyID int64, status Status, actorID int64) (WorkOrder, error) {
	if status == WorkOrderStatusCompleted || status == WorkOrderStatusClosed {
		return WorkOrder{}, fmt.Errorf("%w: use the complete or close action for %s", ErrInvalidStatus, status)
	}
	if _, known := workOrderTransitions[status]; !known {
		return WorkOrder{}, fmt.Errorf("%w: unknown status %s", ErrInvalidStatus, status)
	}
	if actorID <= 0 {
		return WorkOrder{}, errors.New("cmms: actor id required")
	}
	wo, err := s.workOrderForCompany(ctx, id, companyID)
	if err != nil {
		return WorkOrder{}, err
	}
	if err := validateWorkOrderStatusTransition(wo.Status, status); err != nil {
		return WorkOrder{}, err
	}
	if wo.Status == status {
		return wo, nil
	}
	updated, err := s.repo.UpdateWorkOrderStatus(ctx, id, companyID, wo.Status, status)
	if err != nil {
		return WorkOrder{}, err
	}
	if !updated {
		return WorkOrder{}, fmt.Errorf("%w: work order %d changed concurrently", ErrInvalidStatus, id)
	}
	s.record(ctx, actorID, AuditEntityWorkOrder, "status", id, map[string]any{"from": string(wo.Status), "to": string(status)})
	return s.repo.GetWorkOrder(ctx, id, companyID)
}

// CompleteWorkOrder moves an IN_PROGRESS or ON_HOLD work order of the
// company to COMPLETED, recording actualHours when given. Completing an
// already COMPLETED work order succeeds without changing it.
func (s *Service) CompleteWorkOrder(ctx context.Context, id, companyID, actorID int64, actualHours *float64) (WorkOrder, error) {
	if actorID <= 0 {
		return WorkOrder{}, errors.New("cmms: actor id required")
	}
	if actualHours != nil && (*actualHours < 0 || math.IsNaN(*actualHours) || math.IsInf(*actualHours, 0)) {
		return WorkOrder{}, errors.New("cmms: actual hours must be a non-negative number")
	}
	return s.finishWorkOrder(ctx, id, companyID, actorID, WorkOrderStatusCompleted, "complete", func() (bool, error) {
		return s.repo.CompleteWorkOrder(ctx, id, companyID, actualHours)
	}, map[string]any{"actual_hours": actualHours})
}

// CloseWorkOrder moves a COMPLETED work order of the company to CLOSED.
// Closing an already CLOSED work order succeeds without changing it.
func (s *Service) CloseWorkOrder(ctx context.Context, id, companyID, actorID int64) (WorkOrder, error) {
	if actorID <= 0 {
		return WorkOrder{}, errors.New("cmms: actor id required")
	}
	return s.finishWorkOrder(ctx, id, companyID, actorID, WorkOrderStatusClosed, "close", func() (bool, error) {
		return s.repo.CloseWorkOrder(ctx, id, companyID)
	}, nil)
}

// finishWorkOrder runs a conditional status update. When no row matched it
// reloads the work order: already being in the target state is success,
// anything else is a transition error.
func (s *Service) finishWorkOrder(ctx context.Context, id, companyID, actorID int64, target Status, action string, update func() (bool, error), meta map[string]any) (WorkOrder, error) {
	updated, err := update()
	if err != nil {
		return WorkOrder{}, err
	}
	wo, err := s.workOrderForCompany(ctx, id, companyID)
	if err != nil {
		return WorkOrder{}, err
	}
	if !updated {
		if wo.Status == target {
			return wo, nil
		}
		return WorkOrder{}, validateWorkOrderStatusTransition(wo.Status, target)
	}
	s.record(ctx, actorID, AuditEntityWorkOrder, action, id, meta)
	return wo, nil
}

// workOrderForCompany loads a work order of the company (scoped in SQL);
// one of another company is ErrWorkOrderNotFound.
func (s *Service) workOrderForCompany(ctx context.Context, id, companyID int64) (WorkOrder, error) {
	if companyID <= 0 {
		return WorkOrder{}, errors.New("cmms: company id required")
	}
	return s.repo.GetWorkOrder(ctx, id, companyID)
}

// AddTask adds a task to a work order of req.CompanyID.
func (s *Service) AddTask(ctx context.Context, req CreateTaskRequest) (WorkOrderTask, error) {
	if err := req.Validate(); err != nil {
		return WorkOrderTask{}, err
	}
	if _, err := s.workOrderForCompany(ctx, req.WorkOrderID, req.CompanyID); err != nil {
		return WorkOrderTask{}, err
	}
	return s.repo.InsertTask(ctx, req)
}

// ListWorkOrderTasks returns the tasks of a work order of the company.
func (s *Service) ListWorkOrderTasks(ctx context.Context, companyID, workOrderID int64) ([]WorkOrderTask, error) {
	if companyID <= 0 {
		return nil, errors.New("cmms: company id required")
	}
	return s.repo.ListWorkOrderTasks(ctx, companyID, workOrderID)
}

// CreateAsset creates a new asset. Its location and parent asset must
// belong to req.CompanyID (ErrLocationNotFound, ErrAssetNotFound).
func (s *Service) CreateAsset(ctx context.Context, req CreateAssetRequest) (Asset, error) {
	if err := req.Validate(); err != nil {
		return Asset{}, err
	}
	if req.LocationID != nil {
		if _, err := s.locationForCompany(ctx, *req.LocationID, req.CompanyID); err != nil {
			return Asset{}, err
		}
	}
	if req.ParentID != nil {
		if _, err := s.AssetForCompany(ctx, *req.ParentID, req.CompanyID); err != nil {
			return Asset{}, err
		}
	}
	asset, err := s.repo.InsertAsset(ctx, req)
	if err != nil {
		return Asset{}, err
	}
	s.record(ctx, req.ActorID, AuditEntityAsset, "create", asset.ID, map[string]any{"code": asset.Code, "company_id": asset.CompanyID})
	return asset, nil
}

// AssetForCompany loads an asset of the company (scoped in SQL); one of
// another company is ErrAssetNotFound.
func (s *Service) AssetForCompany(ctx context.Context, id, companyID int64) (Asset, error) {
	if companyID <= 0 {
		return Asset{}, errors.New("cmms: company id required")
	}
	return s.repo.GetAsset(ctx, id, companyID)
}

// GetAsset loads an asset of the company; ErrAssetNotFound otherwise.
func (s *Service) GetAsset(ctx context.Context, id, companyID int64) (Asset, error) {
	return s.AssetForCompany(ctx, id, companyID)
}

// ListAssets returns assets filtered by criteria.
func (s *Service) ListAssets(ctx context.Context, filter ListAssetsFilter) ([]Asset, error) {
	return s.repo.ListAssets(ctx, filter)
}

// CreateLocation creates a new location. Its parent must belong to
// req.CompanyID (ErrLocationNotFound).
func (s *Service) CreateLocation(ctx context.Context, req CreateLocationRequest) (Location, error) {
	if err := req.Validate(); err != nil {
		return Location{}, err
	}
	if req.ParentID != nil {
		if _, err := s.locationForCompany(ctx, *req.ParentID, req.CompanyID); err != nil {
			return Location{}, err
		}
	}
	return s.repo.InsertLocation(ctx, req)
}

// GetLocation loads a location of the company; ErrLocationNotFound otherwise.
func (s *Service) GetLocation(ctx context.Context, id, companyID int64) (Location, error) {
	return s.locationForCompany(ctx, id, companyID)
}

// locationForCompany loads a location of the company (scoped in SQL); one
// of another company is ErrLocationNotFound.
func (s *Service) locationForCompany(ctx context.Context, id, companyID int64) (Location, error) {
	if companyID <= 0 {
		return Location{}, errors.New("cmms: company id required")
	}
	return s.repo.GetLocation(ctx, id, companyID)
}

// ListLocations returns locations for a company.
func (s *Service) ListLocations(ctx context.Context, companyID int64) ([]Location, error) {
	return s.repo.ListLocations(ctx, companyID)
}

// CreatePMSchedule creates a preventive maintenance schedule. The asset and
// the task template, when set, must belong to req.CompanyID
// (ErrAssetNotFound, ErrTaskTemplateNotFound).
func (s *Service) CreatePMSchedule(ctx context.Context, req CreatePMScheduleRequest) (PreventiveMaintenanceSchedule, error) {
	if err := req.Validate(); err != nil {
		return PreventiveMaintenanceSchedule{}, err
	}
	if _, err := s.AssetForCompany(ctx, req.AssetID, req.CompanyID); err != nil {
		return PreventiveMaintenanceSchedule{}, err
	}
	if req.TaskTemplateID != nil {
		if _, err := s.repo.GetTaskTemplate(ctx, *req.TaskTemplateID, req.CompanyID); err != nil {
			return PreventiveMaintenanceSchedule{}, err
		}
	}
	if req.FrequencyType == FrequencyMeterBased {
		// A meter schedule is first due one frequency past the latest
		// reading of its type (or at the frequency when there is none), the
		// same rule migration 000139 backfills; it keeps a nil date.
		readings, err := s.GetMeterReadings(ctx, req.CompanyID, req.AssetID, req.MeterReadingType, 1)
		if err != nil {
			return PreventiveMaintenanceSchedule{}, fmt.Errorf("cmms: latest meter reading: %w", err)
		}
		next := float64(req.FrequencyValue)
		if len(readings) > 0 {
			next += readings[0].Value
		}
		req.NextDueMeter = &next
	} else if req.NextDueDate == nil {
		// A calendar schedule without a first due date is due today (UTC),
		// so the next run-due picks it up.
		today := utcDate(s.now())
		req.NextDueDate = &today
	}
	sched, err := s.repo.InsertPMSchedule(ctx, req)
	if err != nil {
		return PreventiveMaintenanceSchedule{}, err
	}
	meta := map[string]any{"asset_id": sched.AssetID, "frequency_type": sched.FrequencyType, "frequency_value": sched.FrequencyValue}
	if sched.NextDueMeter != nil {
		meta["next_due_meter"] = *sched.NextDueMeter
	}
	s.record(ctx, req.ActorID, AuditEntityPMSchedule, "create", sched.ID, meta)
	return sched, nil
}

// GetPMSchedule loads a PM schedule of the company; ErrPMScheduleNotFound
// otherwise.
func (s *Service) GetPMSchedule(ctx context.Context, id, companyID int64) (PreventiveMaintenanceSchedule, error) {
	if companyID <= 0 {
		return PreventiveMaintenanceSchedule{}, errors.New("cmms: company id required")
	}
	return s.repo.GetPMSchedule(ctx, id, companyID)
}

// ListPMSchedules returns the PM schedules of the company for an asset.
func (s *Service) ListPMSchedules(ctx context.Context, companyID, assetID int64) ([]PreventiveMaintenanceSchedule, error) {
	if companyID <= 0 {
		return nil, errors.New("cmms: company id required")
	}
	return s.repo.ListPMSchedules(ctx, companyID, assetID)
}

// GenerateDuePMWorkOrders generates one PREVENTIVE work order for every
// schedule of the company due on or before today (UTC), with the actor as
// requester, and advances each schedule. Failures of individual schedules are
// joined into the returned error; the work orders that were created are
// returned alongside it.
func (s *Service) GenerateDuePMWorkOrders(ctx context.Context, companyID, actorID int64) ([]WorkOrder, error) {
	if companyID <= 0 {
		return nil, errors.New("cmms: company id required")
	}
	if actorID <= 0 {
		return nil, errors.New("cmms: actor id required")
	}
	asOf := utcDate(s.now())
	schedules, err := s.repo.ListDuePMSchedules(ctx, companyID, asOf)
	if err != nil {
		return nil, fmt.Errorf("cmms: list due PM schedules: %w", err)
	}
	return s.generateWorkOrdersForSchedules(ctx, schedules, actorID, asOf)
}

// GenerateAllPMWorkOrders generates work orders from all due PM schedules
// across all companies (the worker's hourly scan), with actorID (the
// configured CMMS system user) as requester. Like GenerateDuePMWorkOrders it
// returns the joined per-schedule failures. Overlapping scans are safe: the
// schedule advance is a compare-and-set, so only one scan generates each due
// work order and the others skip it.
func (s *Service) GenerateAllPMWorkOrders(ctx context.Context, actorID int64) ([]WorkOrder, error) {
	if actorID <= 0 {
		return nil, errors.New("cmms: system user id required for the PM scan")
	}
	asOf := utcDate(s.now())
	schedules, err := s.repo.ListAllDuePMSchedules(ctx, asOf)
	if err != nil {
		return nil, fmt.Errorf("cmms: list due PM schedules: %w", err)
	}
	return s.generateWorkOrdersForSchedules(ctx, schedules, actorID, asOf)
}

func (s *Service) generateWorkOrdersForSchedules(ctx context.Context, schedules []PreventiveMaintenanceSchedule, actorID int64, asOf time.Time) ([]WorkOrder, error) {
	var (
		workOrders []WorkOrder
		errs       []error
	)
	for _, sched := range schedules {
		wo, err := s.generateWorkOrderForSchedule(ctx, sched, actorID, asOf)
		if errors.Is(err, ErrPMScheduleAdvanced) {
			// An overlapping scan generated this one; nothing to do.
			slog.Default().Debug("cmms: PM schedule already advanced by another scan", slog.Int64("pm_schedule_id", sched.ID), slog.Int64("company_id", sched.CompanyID))
			continue
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("cmms: PM schedule %d: %w", sched.ID, err))
			continue
		}
		workOrders = append(workOrders, wo)
	}
	return workOrders, errors.Join(errs...)
}

func (s *Service) generateWorkOrderForSchedule(ctx context.Context, sched PreventiveMaintenanceSchedule, actorID int64, asOf time.Time) (WorkOrder, error) {
	nextDate, nextMeter, err := nextDueDate(sched, asOf)
	if err != nil {
		return WorkOrder{}, err
	}
	assetID := sched.AssetID
	req := CreateWorkOrderRequest{
		CompanyID:   sched.CompanyID,
		Title:       sched.Name,
		Description: sched.Description,
		AssetID:     &assetID,
		Priority:    PriorityMedium,
		Category:    "PREVENTIVE",
		RequesterID: actorID,
		ActorID:     actorID,
	}
	number, err := s.generateWorkOrderNumber(ctx, sched.CompanyID)
	if err != nil {
		return WorkOrder{}, fmt.Errorf("number work order: %w", err)
	}
	wo, err := s.repo.GeneratePMWorkOrderTx(ctx, req, number, sched, nextDate, nextMeter)
	if err != nil {
		return WorkOrder{}, fmt.Errorf("generate work order: %w", err)
	}
	s.record(ctx, actorID, AuditEntityWorkOrder, "create", wo.ID, map[string]any{"number": wo.Number, "company_id": wo.CompanyID, "category": wo.Category, "pm_schedule_id": sched.ID})
	meta := map[string]any{"work_order_id": wo.ID}
	if !nextDate.IsZero() {
		meta["next_due_date"] = nextDate.Format("2006-01-02")
	}
	if nextMeter > 0 {
		meta["next_due_meter"] = nextMeter
	}
	s.record(ctx, actorID, AuditEntityPMSchedule, "run_due", sched.ID, meta)
	return wo, nil
}

// PM schedule frequency types (domain.go PreventiveMaintenanceSchedule).
const (
	FrequencyDaily      = "DAILY"
	FrequencyWeekly     = "WEEKLY"
	FrequencyMonthly    = "MONTHLY"
	FrequencyQuarterly  = "QUARTERLY"
	FrequencySemiAnnual = "SEMI_ANNUAL"
	FrequencyAnnual     = "ANNUAL"
	FrequencyMeterBased = "METER_BASED"
)

// nextDueDate computes the values a schedule advances to once it has fired.
// Calendar schedules step from their current next_due_date by the frequency
// until the first occurrence after asOf (missed occurrences are not
// generated one by one); month-based steps keep the day of month, clamped to
// the month's last day. METER_BASED advances next_due_meter only and returns
// a zero date. Unknown frequency types and non-positive values are errors.
func nextDueDate(sched PreventiveMaintenanceSchedule, asOf time.Time) (time.Time, float64, error) {
	n := sched.FrequencyValue
	if n <= 0 {
		return time.Time{}, 0, fmt.Errorf("frequency value %d must be positive", n)
	}
	var months, days int
	switch sched.FrequencyType {
	case FrequencyDaily:
		days = n
	case FrequencyWeekly:
		days = 7 * n
	case FrequencyMonthly:
		months = n
	case FrequencyQuarterly:
		months = 3 * n
	case FrequencySemiAnnual:
		months = 6 * n
	case FrequencyAnnual:
		months = 12 * n
	case FrequencyMeterBased:
		if sched.NextDueMeter == nil {
			return time.Time{}, 0, errors.New("meter-based schedule has no next due meter")
		}
		return time.Time{}, *sched.NextDueMeter + float64(n), nil
	default:
		return time.Time{}, 0, fmt.Errorf("unknown frequency type %q", sched.FrequencyType)
	}
	if sched.NextDueDate == nil {
		return time.Time{}, 0, errors.New("calendar schedule has no next due date")
	}
	base := utcDate(*sched.NextDueDate)
	asOf = utcDate(asOf)
	for k := 1; ; k++ {
		next := base.AddDate(0, 0, k*days)
		if months > 0 {
			next = addMonthsClamped(base, k*months)
		}
		if next.After(asOf) {
			return next, 0, nil
		}
	}
}

// addMonthsClamped adds months to t, clamping the day to the target month's
// last day (Jan 31 + 1 month = Feb 28/29, not Mar 3).
func addMonthsClamped(t time.Time, months int) time.Time {
	first := time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC).AddDate(0, months, 0)
	lastDay := first.AddDate(0, 1, -1).Day()
	day := t.Day()
	if day > lastDay {
		day = lastDay
	}
	return time.Date(first.Year(), first.Month(), day, 0, 0, 0, 0, time.UTC)
}

// utcDate truncates t to its UTC calendar date.
func utcDate(t time.Time) time.Time {
	t = t.UTC()
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
}

// RecordMeterReading records a meter reading for an asset.
func (s *Service) RecordMeterReading(ctx context.Context, req CreateMeterReadingRequest) (MeterReading, error) {
	if err := req.Validate(); err != nil {
		return MeterReading{}, err
	}
	if _, err := s.AssetForCompany(ctx, req.AssetID, req.CompanyID); err != nil {
		return MeterReading{}, err
	}
	if req.ReadingDate.IsZero() {
		req.ReadingDate = s.now().UTC()
	}
	reading, err := s.repo.InsertMeterReading(ctx, req)
	if err != nil {
		return MeterReading{}, err
	}
	s.record(ctx, req.ActorID, AuditEntityMeterReading, "create", reading.ID, map[string]any{"asset_id": reading.AssetID, "reading_type": reading.ReadingType, "value": reading.Value})
	return reading, nil
}

// GetMeterReadings returns the meter readings of an asset of the company.
func (s *Service) GetMeterReadings(ctx context.Context, companyID, assetID int64, readingType string, limit int) ([]MeterReading, error) {
	if companyID <= 0 {
		return nil, errors.New("cmms: company id required")
	}
	return s.repo.GetMeterReadings(ctx, companyID, assetID, readingType, limit)
}

// CreateSparePart creates a new spare part. An optional product link must
// name a product of the company or a shared one (ErrProductNotFound); an
// optional warehouse link must name a warehouse whose branch belongs to the
// company (ErrWarehouseNotFound). No stock movement is posted.
func (s *Service) CreateSparePart(ctx context.Context, req CreateSparePartRequest) (SparePart, error) {
	if err := req.Validate(); err != nil {
		return SparePart{}, err
	}
	if req.ProductID != nil {
		ok, err := s.repo.SparePartProductVisible(ctx, *req.ProductID, req.CompanyID)
		if err != nil {
			return SparePart{}, fmt.Errorf("check spare part product: %w", err)
		}
		if !ok {
			return SparePart{}, ErrProductNotFound
		}
	}
	if req.WarehouseID != nil {
		ok, err := s.repo.SparePartWarehouseVisible(ctx, *req.WarehouseID, req.CompanyID)
		if err != nil {
			return SparePart{}, fmt.Errorf("check spare part warehouse: %w", err)
		}
		if !ok {
			return SparePart{}, ErrWarehouseNotFound
		}
	}
	part, err := s.repo.InsertSparePart(ctx, req)
	if err != nil {
		return SparePart{}, err
	}
	s.record(ctx, req.ActorID, AuditEntitySparePart, "create", part.ID, map[string]any{
		"code": part.Code, "company_id": part.CompanyID,
		"product_id": part.ProductID, "warehouse_id": part.WarehouseID,
	})
	return part, nil
}

// SparePartFormOptions returns the products (of the company or shared) and
// the warehouses of the company offered as spare-part links.
func (s *Service) SparePartFormOptions(ctx context.Context, companyID int64) (products, warehouses []SparePartOption, err error) {
	if companyID <= 0 {
		return nil, nil, errors.New("cmms: company id required")
	}
	if products, err = s.repo.ListSparePartProductOptions(ctx, companyID); err != nil {
		return nil, nil, fmt.Errorf("list spare part product options: %w", err)
	}
	if warehouses, err = s.repo.ListSparePartWarehouseOptions(ctx, companyID); err != nil {
		return nil, nil, fmt.Errorf("list spare part warehouse options: %w", err)
	}
	return products, warehouses, nil
}

// GetSparePart loads a spare part of the company; ErrSparePartNotFound
// otherwise.
func (s *Service) GetSparePart(ctx context.Context, id, companyID int64) (SparePart, error) {
	if companyID <= 0 {
		return SparePart{}, errors.New("cmms: company id required")
	}
	return s.repo.GetSparePart(ctx, id, companyID)
}

// ListSpareParts returns spare parts for a company.
func (s *Service) ListSpareParts(ctx context.Context, companyID int64) ([]SparePart, error) {
	return s.repo.ListSpareParts(ctx, companyID)
}

// AddSparePartToWorkOrder adds a spare part of the company to an open work
// order of the same company. No stock movement is created:
// work_order_spare_parts carries no stock columns.
func (s *Service) AddSparePartToWorkOrder(ctx context.Context, req AddSparePartRequest) (WorkOrderSparePart, error) {
	if err := req.Validate(); err != nil {
		return WorkOrderSparePart{}, err
	}
	wo, err := s.workOrderForCompany(ctx, req.WorkOrderID, req.CompanyID)
	if err != nil {
		return WorkOrderSparePart{}, err
	}
	if !workOrderOpen(wo.Status) {
		return WorkOrderSparePart{}, ErrWorkOrderNotOpen
	}
	if _, err := s.repo.GetSparePart(ctx, req.SparePartID, req.CompanyID); err != nil {
		return WorkOrderSparePart{}, err
	}
	usage, err := s.repo.InsertWorkOrderSparePart(ctx, req)
	if err != nil {
		return WorkOrderSparePart{}, err
	}
	s.record(ctx, req.ActorID, AuditEntityWorkOrderSparePart, "add", usage.ID, map[string]any{"work_order_id": usage.WorkOrderID, "spare_part_id": usage.SparePartID, "quantity": usage.Quantity})
	return usage, nil
}

// ListWorkOrderSpareParts returns the spare-part usages of a work order of
// the company.
func (s *Service) ListWorkOrderSpareParts(ctx context.Context, companyID, workOrderID int64) ([]WorkOrderSparePart, error) {
	if companyID <= 0 {
		return nil, errors.New("cmms: company id required")
	}
	return s.repo.ListWorkOrderSpareParts(ctx, companyID, workOrderID)
}

// IssueSparePart marks a spare-part usage of an open work order of the
// company as issued by actorID. A usage that is already issued is returned
// unchanged with ErrSparePartAlreadyIssued.
func (s *Service) IssueSparePart(ctx context.Context, id, companyID, actorID int64) (WorkOrderSparePart, error) {
	if actorID <= 0 {
		return WorkOrderSparePart{}, errors.New("cmms: actor id required")
	}
	if companyID <= 0 {
		return WorkOrderSparePart{}, errors.New("cmms: company id required")
	}
	usage, err := s.repo.GetWorkOrderSparePart(ctx, id, companyID)
	if err != nil {
		return WorkOrderSparePart{}, err
	}
	wo, err := s.workOrderForCompany(ctx, usage.WorkOrderID, companyID)
	if err != nil {
		if errors.Is(err, ErrWorkOrderNotFound) {
			return WorkOrderSparePart{}, ErrSparePartUsageNotFound
		}
		return WorkOrderSparePart{}, err
	}
	if usage.IssuedAt != nil {
		return usage, ErrSparePartAlreadyIssued
	}
	if !workOrderOpen(wo.Status) {
		return usage, ErrWorkOrderNotOpen
	}
	issued, err := s.repo.IssueSparePart(ctx, id, companyID, actorID)
	if err != nil {
		return WorkOrderSparePart{}, err
	}
	if !issued {
		return usage, ErrSparePartAlreadyIssued
	}
	s.record(ctx, actorID, AuditEntityWorkOrderSparePart, "issue", id, map[string]any{"work_order_id": usage.WorkOrderID})
	return s.repo.GetWorkOrderSparePart(ctx, id, companyID)
}

// workOrderOpen reports whether spare parts may still be added or issued:
// once a work order is completed its parts are final, so COMPLETED, CLOSED
// and CANCELLED all refuse them.
func workOrderOpen(status Status) bool {
	switch status {
	case WorkOrderStatusCompleted, WorkOrderStatusClosed, WorkOrderStatusCancelled:
		return false
	}
	return true
}

// CreateTaskRequest defines the payload for creating a task.
type CreateTaskRequest struct {
	CompanyID      int64 // the work order must belong to it
	WorkOrderID    int64
	Sequence       int
	Title          string
	Description    string
	AssigneeID     *int64
	EstimatedHours float64
	ActorID        int64
}

func (r CreateTaskRequest) Validate() error {
	if r.CompanyID <= 0 {
		return errors.New("cmms: company id required")
	}
	if r.WorkOrderID <= 0 {
		return errors.New("cmms: work order id required")
	}
	if strings.TrimSpace(r.Title) == "" {
		return errors.New("cmms: title required")
	}
	if r.ActorID <= 0 {
		return errors.New("cmms: actor id required")
	}
	return nil
}

// CreateLocationRequest defines the payload for creating a location.
type CreateLocationRequest struct {
	CompanyID   int64
	Code        string
	Name        string
	Description string
	ParentID    *int64
	Address     string
	GPSLat      *float64
	GPSLng      *float64
	Active      bool
	ActorID     int64
}

func (r CreateLocationRequest) Validate() error {
	if r.CompanyID <= 0 {
		return errors.New("cmms: company id required")
	}
	if strings.TrimSpace(r.Code) == "" {
		return errors.New("cmms: location code required")
	}
	if strings.TrimSpace(r.Name) == "" {
		return errors.New("cmms: location name required")
	}
	if r.ActorID <= 0 {
		return errors.New("cmms: actor id required")
	}
	return nil
}

// CreatePMScheduleRequest defines the payload for creating a PM schedule.
type CreatePMScheduleRequest struct {
	CompanyID        int64
	AssetID          int64
	Name             string
	Description      string
	FrequencyType    string
	FrequencyValue   int
	MeterReadingType string
	TaskTemplateID   *int64
	NextDueDate      *time.Time // first due date; defaults to today (UTC) for calendar schedules
	NextDueMeter     *float64   // set by CreatePMSchedule for METER_BASED schedules
	Active           bool
	ActorID          int64
}

func (r CreatePMScheduleRequest) Validate() error {
	if r.CompanyID <= 0 {
		return errors.New("cmms: company id required")
	}
	if r.AssetID <= 0 {
		return errors.New("cmms: asset id required")
	}
	if strings.TrimSpace(r.Name) == "" {
		return errors.New("cmms: name required")
	}
	if r.FrequencyValue <= 0 {
		return errors.New("cmms: frequency value required")
	}
	if r.FrequencyType == FrequencyMeterBased && strings.TrimSpace(r.MeterReadingType) == "" {
		return errors.New("cmms: meter reading type required for meter-based schedules")
	}
	if r.ActorID <= 0 {
		return errors.New("cmms: actor id required")
	}
	return nil
}

// CreateMeterReadingRequest defines the payload for creating a meter reading.
type CreateMeterReadingRequest struct {
	CompanyID   int64 // the asset must belong to this company
	AssetID     int64
	ReadingType string
	Value       float64
	ReadingDate time.Time
	EnteredBy   int64
	Notes       string
	ActorID     int64
}

func (r CreateMeterReadingRequest) Validate() error {
	if r.CompanyID <= 0 {
		return errors.New("cmms: company id required")
	}
	if math.IsNaN(r.Value) || math.IsInf(r.Value, 0) {
		return errors.New("cmms: reading value must be finite")
	}
	if r.AssetID <= 0 {
		return errors.New("cmms: asset id required")
	}
	if strings.TrimSpace(r.ReadingType) == "" {
		return errors.New("cmms: reading type required")
	}
	if r.EnteredBy <= 0 {
		return errors.New("cmms: entered by required")
	}
	if r.ActorID <= 0 {
		return errors.New("cmms: actor id required")
	}
	return nil
}

// CreateSparePartRequest defines the payload for creating a spare part.
type CreateSparePartRequest struct {
	CompanyID     int64
	Code          string
	Name          string
	Description   string
	Category      string
	UnitOfMeasure string
	MinQuantity   float64
	MaxQuantity   float64
	ReorderPoint  float64
	LeadTimeDays  int
	UnitCost      float64
	CriticalSpare bool
	// ProductID and WarehouseID optionally link the spare part to an
	// inventory product (of the company or shared) and a warehouse of the
	// company. Nil means no link.
	ProductID   *int64
	WarehouseID *int64
	ActorID     int64
}

func (r CreateSparePartRequest) Validate() error {
	if r.CompanyID <= 0 {
		return errors.New("cmms: company id required")
	}
	if strings.TrimSpace(r.Code) == "" {
		return errors.New("cmms: code required")
	}
	if strings.TrimSpace(r.Name) == "" {
		return errors.New("cmms: name required")
	}
	for _, f := range []struct {
		name  string
		value float64
	}{
		{"unit cost", r.UnitCost},
		{"minimum quantity", r.MinQuantity},
		{"maximum quantity", r.MaxQuantity},
		{"reorder point", r.ReorderPoint},
	} {
		if math.IsNaN(f.value) || math.IsInf(f.value, 0) || f.value < 0 {
			return fmt.Errorf("cmms: %s must be a finite, non-negative number", f.name)
		}
	}
	if r.MinQuantity > 0 && r.MaxQuantity > 0 && r.MaxQuantity < r.MinQuantity {
		return errors.New("cmms: maximum quantity must not be below minimum quantity")
	}
	if r.LeadTimeDays < 0 {
		return errors.New("cmms: lead time days must not be negative")
	}
	if r.ProductID != nil && *r.ProductID <= 0 {
		return errors.New("cmms: product id must be positive")
	}
	if r.WarehouseID != nil && *r.WarehouseID <= 0 {
		return errors.New("cmms: warehouse id must be positive")
	}
	if r.ActorID <= 0 {
		return errors.New("cmms: actor id required")
	}
	return nil
}

// AddSparePartRequest defines the payload for adding a spare part to a work order.
type AddSparePartRequest struct {
	CompanyID   int64 // work order and spare part must belong to it
	WorkOrderID int64
	SparePartID int64
	Quantity    float64
	UnitCost    float64
	ActorID     int64
}

func (r AddSparePartRequest) Validate() error {
	if r.CompanyID <= 0 {
		return errors.New("cmms: company id required")
	}
	if math.IsNaN(r.Quantity) || math.IsInf(r.Quantity, 0) || math.IsNaN(r.UnitCost) || math.IsInf(r.UnitCost, 0) || r.UnitCost < 0 {
		return errors.New("cmms: quantity and unit cost must be finite and unit cost non-negative")
	}
	if r.WorkOrderID <= 0 {
		return errors.New("cmms: work order id required")
	}
	if r.SparePartID <= 0 {
		return errors.New("cmms: spare part id required")
	}
	if r.Quantity <= 0 {
		return errors.New("cmms: quantity required")
	}
	if r.ActorID <= 0 {
		return errors.New("cmms: actor id required")
	}
	return nil
}

// workOrderTransitions lists the statuses each work-order status may move to.
// CLOSED and CANCELLED are terminal. COMPLETED is reached only from
// IN_PROGRESS or ON_HOLD and CLOSED only from COMPLETED.
var workOrderTransitions = map[Status][]Status{
	WorkOrderStatusDraft:      {WorkOrderStatusPlanned, WorkOrderStatusScheduled, WorkOrderStatusInProgress, WorkOrderStatusCancelled},
	WorkOrderStatusRequested:  {WorkOrderStatusPlanned, WorkOrderStatusScheduled, WorkOrderStatusInProgress, WorkOrderStatusCancelled},
	WorkOrderStatusPlanned:    {WorkOrderStatusScheduled, WorkOrderStatusInProgress, WorkOrderStatusOnHold, WorkOrderStatusCancelled},
	WorkOrderStatusScheduled:  {WorkOrderStatusInProgress, WorkOrderStatusOnHold, WorkOrderStatusCancelled},
	WorkOrderStatusInProgress: {WorkOrderStatusOnHold, WorkOrderStatusCompleted, WorkOrderStatusCancelled},
	WorkOrderStatusOnHold:     {WorkOrderStatusInProgress, WorkOrderStatusCompleted, WorkOrderStatusCancelled},
	WorkOrderStatusCompleted:  {WorkOrderStatusClosed},
	WorkOrderStatusClosed:     nil,
	WorkOrderStatusCancelled:  nil,
}

// validateWorkOrderStatusTransition reports whether a work order may move
// from one status to another. from == to is an idempotent no-op for any known
// status.
func validateWorkOrderStatusTransition(from, to Status) error {
	allowed, known := workOrderTransitions[from]
	if !known {
		return fmt.Errorf("%w: unknown status %s", ErrInvalidStatus, from)
	}
	if _, ok := workOrderTransitions[to]; !ok {
		return fmt.Errorf("%w: unknown status %s", ErrInvalidStatus, to)
	}
	if from == to {
		return nil
	}
	for _, s := range allowed {
		if s == to {
			return nil
		}
	}
	return fmt.Errorf("%w: %s to %s", ErrInvalidStatus, from, to)
}

// =============================================================================
// Advanced CMMS Features (Predictive Maintenance, IoT)
// =============================================================================

// errActorRequired is returned by the telemetry writes, which take the actor
// as a parameter instead of a request field.
var errActorRequired = errors.New("cmms: actor id required")

// RegisterIoTSensor registers a new IoT sensor attached to an asset and
// audits it as actorID.
func (s *Service) RegisterIoTSensor(ctx context.Context, sensor IoTSensor, actorID int64) (IoTSensor, error) {
	if sensor.CompanyID <= 0 || sensor.AssetID <= 0 || sensor.SensorCode == "" {
		return IoTSensor{}, errors.New("cmms: invalid sensor data")
	}
	if actorID <= 0 {
		return IoTSensor{}, errActorRequired
	}
	if _, err := s.repo.GetAsset(ctx, sensor.AssetID, sensor.CompanyID); err != nil {
		if errors.Is(err, ErrAssetNotFound) {
			return IoTSensor{}, errors.New("cmms: sensor asset does not belong to company")
		}
		return IoTSensor{}, fmt.Errorf("cmms: load sensor asset: %w", err)
	}
	sensor.Status = "ACTIVE"

	id, err := s.repo.CreateIoTSensor(ctx, sensor)
	if err != nil {
		return IoTSensor{}, fmt.Errorf("cmms: failed to register IoT sensor: %w", err)
	}
	sensor.ID = id
	s.record(ctx, actorID, AuditEntityIoTSensor, "create", sensor.ID, map[string]any{"company_id": sensor.CompanyID, "asset_id": sensor.AssetID, "sensor_code": sensor.SensorCode})
	return sensor, nil
}

// ProcessIoTReading ingests a time-series reading from an IoT sensor of the
// company and updates its latest state, auditing it as actorID.
func (s *Service) ProcessIoTReading(ctx context.Context, companyID, sensorID int64, value float64, actorID int64) error {
	_, err := s.RecordIoTReading(ctx, IoTReading{CompanyID: companyID, SensorID: sensorID, Value: value, Timestamp: s.now()}, actorID)
	return err
}

// EvaluatePredictiveAlerts runs a simplified heuristic model evaluation over incoming sensor data.
// In a real system, this would call out to an external ML inference service or rule engine.
// An alert it opens is audited as actorID.
func (s *Service) EvaluatePredictiveAlerts(ctx context.Context, companyID, assetID int64, modelID int64, sensorID int64, reading float64, actorID int64) error {
	if actorID <= 0 {
		return errActorRequired
	}
	anomaly := PredictiveAnomaly{
		CompanyID: companyID,
		AssetID:   assetID,
		SensorID:  sensorID,
		ModelID:   modelID,
		Value:     reading,
	}
	if err := validatePredictiveFinite("reading", anomaly.Value); err != nil {
		return err
	}
	threshold, err := s.predictiveThresholdFor(anomaly)
	if err != nil {
		return err
	}
	if reading <= threshold {
		return nil
	}

	alert := PredictiveAlert{
		CompanyID:   companyID,
		AssetID:     assetID,
		SensorID:    &sensorID,
		ModelID:     &modelID,
		Severity:    "CRITICAL",
		Description: fmt.Sprintf("Predictive Model detected anomaly in sensor reading: %f", reading),
	}
	id, err := s.repo.CreatePredictiveAlert(ctx, alert)
	if err != nil {
		if errors.Is(err, ErrPredictiveAlertExists) {
			// Already open for this sensor and model: nothing to do.
			return nil
		}
		return fmt.Errorf("cmms: failed to generate predictive alert: %w", err)
	}
	alert.ID = id
	s.recordPredictiveAlert(ctx, actorID, alert)
	return nil
}

func (s *Service) recordPredictiveAlert(ctx context.Context, actorID int64, alert PredictiveAlert) {
	meta := map[string]any{"company_id": alert.CompanyID, "asset_id": alert.AssetID, "severity": alert.Severity}
	if alert.SensorID != nil {
		meta["sensor_id"] = *alert.SensorID
	}
	if alert.ModelID != nil {
		meta["model_id"] = *alert.ModelID
	}
	s.record(ctx, actorID, AuditEntityPredictiveAlert, "create", alert.ID, meta)
}

func (s *Service) predictiveThresholdFor(anomaly PredictiveAnomaly) (float64, error) {
	rule := s.predictiveThreshold
	if rule == nil {
		rule = defaultPredictiveThreshold
	}
	threshold := rule(anomaly)
	if err := validatePredictiveFinite("threshold", threshold); err != nil {
		return 0, err
	}
	return threshold, nil
}

func validatePredictiveFinite(name string, value float64) error {
	if math.IsNaN(value) || math.IsInf(value, 0) {
		return fmt.Errorf("cmms: predictive %s must be finite", name)
	}
	return nil
}

// RecordIoTReading stores a reading for an active sensor of the company and
// audits it as actorID.
func (s *Service) RecordIoTReading(ctx context.Context, reading IoTReading, actorID int64) (IoTReading, error) {
	if reading.SensorID <= 0 {
		return IoTReading{}, errors.New("cmms: sensor id required")
	}
	if reading.CompanyID <= 0 {
		return IoTReading{}, errors.New("cmms: company id required")
	}
	if actorID <= 0 {
		return IoTReading{}, errActorRequired
	}
	if math.IsNaN(reading.Value) || math.IsInf(reading.Value, 0) {
		return IoTReading{}, errors.New("cmms: IoT reading must be finite")
	}
	sensor, err := s.repo.GetIoTSensor(ctx, reading.SensorID, reading.CompanyID)
	if err != nil {
		return IoTReading{}, fmt.Errorf("cmms: load IoT sensor: %w", err)
	}
	if sensor.Status != "ACTIVE" {
		return IoTReading{}, errors.New("cmms: IoT sensor is not active")
	}
	if reading.Timestamp.IsZero() {
		reading.Timestamp = s.now()
	}
	reading.ID, err = s.repo.InsertIoTReadingAt(ctx, reading.CompanyID, reading.SensorID, reading.Value, reading.Timestamp)
	if err != nil {
		return IoTReading{}, fmt.Errorf("cmms: insert IoT reading: %w", err)
	}
	if err := s.repo.UpdateIoTSensorReading(ctx, reading.CompanyID, reading.SensorID, reading.Value, reading.Timestamp); err != nil {
		return IoTReading{}, fmt.Errorf("cmms: update IoT sensor state: %w", err)
	}
	reading.CompanyID = sensor.CompanyID
	s.record(ctx, actorID, AuditEntityIoTReading, "create", reading.ID, map[string]any{"company_id": reading.CompanyID, "sensor_id": reading.SensorID, "value": reading.Value})
	return reading, nil
}

// CreatePredictiveModel stores a predictive model and audits it as actorID.
func (s *Service) CreatePredictiveModel(ctx context.Context, model PredictiveModel, actorID int64) (PredictiveModel, error) {
	if model.CompanyID <= 0 || strings.TrimSpace(model.AssetType) == "" || strings.TrimSpace(model.ModelName) == "" || strings.TrimSpace(model.Version) == "" {
		return PredictiveModel{}, errors.New("cmms: company, asset type, model name, and version are required")
	}
	if actorID <= 0 {
		return PredictiveModel{}, errActorRequired
	}
	if model.Accuracy < 0 || model.Accuracy > 1 || math.IsNaN(model.Accuracy) || math.IsInf(model.Accuracy, 0) {
		return PredictiveModel{}, errors.New("cmms: model accuracy must be between 0 and 1")
	}
	model.AssetType = strings.TrimSpace(model.AssetType)
	model.ModelName = strings.TrimSpace(model.ModelName)
	model.Version = strings.TrimSpace(model.Version)
	if model.DeployedAt.IsZero() {
		model.DeployedAt = s.now()
	}
	id, err := s.repo.CreatePredictiveModel(ctx, model)
	if err != nil {
		return PredictiveModel{}, fmt.Errorf("cmms: create predictive model: %w", err)
	}
	model.ID = id
	s.record(ctx, actorID, AuditEntityPredictiveModel, "create", model.ID, map[string]any{"company_id": model.CompanyID, "asset_type": model.AssetType, "model_name": model.ModelName, "version": model.Version})
	return model, nil
}

// EvaluatePredictiveAlertsBatch opens an alert for every anomaly of the
// company over its threshold and audits each new alert as actorID.
func (s *Service) EvaluatePredictiveAlertsBatch(ctx context.Context, companyID, actorID int64) ([]PredictiveAlert, error) {
	if companyID <= 0 {
		return nil, errors.New("cmms: company id required")
	}
	if actorID <= 0 {
		return nil, errActorRequired
	}
	anomalies, err := s.repo.ListPredictiveAnomalies(ctx, companyID)
	if err != nil {
		return nil, fmt.Errorf("cmms: list predictive anomalies: %w", err)
	}
	alerts := make([]PredictiveAlert, 0, len(anomalies))
	for _, anomaly := range anomalies {
		if err := validatePredictiveFinite("anomaly value", anomaly.Value); err != nil {
			return alerts, err
		}
		threshold, err := s.predictiveThresholdFor(anomaly)
		if err != nil {
			return alerts, err
		}
		if anomaly.Value <= threshold {
			continue
		}

		alert := PredictiveAlert{
			CompanyID:   anomaly.CompanyID,
			AssetID:     anomaly.AssetID,
			SensorID:    &anomaly.SensorID,
			ModelID:     &anomaly.ModelID,
			Severity:    "CRITICAL",
			Description: fmt.Sprintf("Predictive model reading %.4f exceeded the configured anomaly threshold", anomaly.Value),
			GeneratedAt: anomaly.Timestamp,
		}
		alert.ID, err = s.repo.CreatePredictiveAlert(ctx, alert)
		if errors.Is(err, ErrPredictiveAlertExists) {
			// A concurrent evaluation opened it after the anomaly scan.
			continue
		}
		if err != nil {
			return alerts, fmt.Errorf("cmms: create predictive alert: %w", err)
		}
		if alert.GeneratedAt.IsZero() {
			alert.GeneratedAt = s.now()
		}
		s.recordPredictiveAlert(ctx, actorID, alert)
		alerts = append(alerts, alert)
	}
	return alerts, nil
}
