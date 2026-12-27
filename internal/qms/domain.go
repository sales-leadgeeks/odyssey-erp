package qms

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// Status captures the state of a quality record.
type Status string

const (
	// NCR Statuses
	NCRStatusOpen          Status = "OPEN"
	NCRStatusUnderReview   Status = "UNDER_REVIEW"
	NCRStatusDispositioned Status = "DISPOSITIONED"
	NCRStatusClosed        Status = "CLOSED"
	NCRStatusCancelled     Status = "CANCELLED"

	// CAPA Statuses (reuses OPEN, CLOSED from NCR — same string values are intentional)
	CAPAStatusOpen              = NCRStatusOpen
	CAPAStatusInProgress Status = "IN_PROGRESS"
	CAPAStatusVerifying  Status = "VERIFYING"
	CAPAStatusEffective  Status = "EFFECTIVE"
	CAPAStatusClosed            = NCRStatusClosed

	// Audit Statuses
	AuditStatusPlanned    Status = "PLANNED"
	AuditStatusInProgress        = CAPAStatusInProgress
	AuditStatusCompleted  Status = "COMPLETED"
	AuditStatusReported   Status = "REPORTED"
	AuditStatusClosed            = NCRStatusClosed

	// Supplier Quality Statuses
	SupplierStatusApproved    Status = "APPROVED"
	SupplierStatusConditional Status = "CONDITIONAL"
	SupplierStatusRejected    Status = "REJECTED"
	SupplierStatusOnHold      Status = "ON_HOLD"
)

// NonConformanceReport represents a non-conformance record.
type NonConformanceReport struct {
	ID                 int64
	CompanyID          int64
	Number             string
	Title              string
	Description        string
	SourceType         string // INTERNAL, SUPPLIER, CUSTOMER, AUDIT, PRODUCTION
	SourceID           *int64
	SourceReference    string
	Category           string // MATERIAL, PROCESS, PRODUCT, DOCUMENTATION, SERVICE
	Severity           string // MINOR, MAJOR, CRITICAL
	Status             Status
	DetectedBy         int64
	DetectedAt         time.Time
	DetectedLocation   string
	ResponsiblePartyID *int64
	AssignedTo         *int64
	TargetClosureDate  *time.Time
	ActualClosureDate  *time.Time
	RootCause          string
	ContainmentAction  string
	CreatedBy          int64
	CreatedAt          time.Time
	UpdatedAt          time.Time
}

// NCRDisposition represents the disposition decision for an NCR.
type NCRDisposition struct {
	ID              int64
	NCRID           int64
	DispositionType string // REWORK, REPAIR, USE_AS_IS, SCRAP, RETURN_TO_SUPPLIER
	Description     string
	ApprovedBy      int64
	ApprovedAt      time.Time
	CreatedAt       time.Time
}

// CorrectiveAction represents a CAPA record.
type CorrectiveAction struct {
	ID                 int64
	CompanyID          int64
	Number             string
	Title              string
	Description        string
	SourceType         string // NCR, AUDIT, CUSTOMER_COMPLAINT, REGULATORY, INTERNAL
	SourceID           *int64
	SourceReference    string
	NCRID              *int64 // capas.ncr_id: linked NCR of the same company, nil when none
	Status             Status
	Priority           string // LOW, MEDIUM, HIGH, CRITICAL
	OwnerID            int64
	TeamMembers        []int64
	RootCause          string
	RootCauseMethod    string // FIVE_WHYS, FISHBONE, FAULT_TREE, PARETO
	CorrectiveAction   string
	PreventiveAction   string
	VerificationMethod string
	VerificationResult string
	EffectivenessCheck string
	TargetDate         *time.Time
	CompletionDate     *time.Time
	EffectivenessDate  *time.Time
	CreatedBy          int64
	CreatedAt          time.Time
	UpdatedAt          time.Time
}

// Audit represents a quality audit.
type Audit struct {
	ID            int64
	CompanyID     int64
	Number        string
	Title         string
	Description   string
	AuditType     string // INTERNAL, SUPPLIER, REGULATORY, CERTIFICATION, PROCESS, PRODUCT
	Status        Status
	Standard      string // ISO9001, ISO13485, IATF16949, AS9100, CUSTOM
	Scope         string
	LeadAuditorID int64
	AuditTeamIDs  []int64
	AuditeeID     *int64
	PlannedStart  *time.Time
	PlannedEnd    *time.Time
	ActualStart   *time.Time
	ActualEnd     *time.Time
	ReportNumber  string
	ReportDate    *time.Time
	CreatedBy     int64
	CreatedAt     time.Time
	UpdatedAt     time.Time
}

// AuditFinding represents a finding from an audit.
type AuditFinding struct {
	ID              int64
	AuditID         int64
	FindingNumber   string
	Category        string // MAJOR, MINOR, OBSERVATION, OPPORTUNITY
	Clause          string
	Description     string
	Evidence        string
	Requirement     string
	RiskLevel       string // HIGH, MEDIUM, LOW
	Status          Status // OPEN, IN_PROGRESS, CLOSED
	Response        string
	ResponseDueDate *time.Time
	ResponseDate    *time.Time
	AssignedTo      *int64
	VerifiedBy      *int64
	VerifiedAt      *time.Time
	CreatedAt       time.Time
	UpdatedAt       time.Time
}

// SupplierQuality represents a supplier quality record.
type SupplierQuality struct {
	ID            int64
	CompanyID     int64
	SupplierID    int64
	SupplierName  string
	Status        Status
	QualityRating float64 // 0-100
	RiskLevel     string  // LOW, MEDIUM, HIGH, CRITICAL
	ApprovedDate  *time.Time
	ExpiryDate    *time.Time
	LastAuditDate *time.Time
	NextAuditDate *time.Time
	Notes         string
	CreatedBy     int64
	CreatedAt     time.Time
	UpdatedAt     time.Time
}

// SupplierAudit represents a supplier audit.
type SupplierAudit struct {
	ID            int64
	CompanyID     int64
	SupplierID    int64
	AuditNumber   string
	AuditType     string // INITIAL, SURVEILLANCE, REQUALIFICATION, FOR_CAUSE
	Status        Status
	Standard      string
	PlannedDate   *time.Time
	ActualDate    *time.Time
	Score         float64
	LeadAuditorID int64
	ReportNumber  string
	CreatedBy     int64
	CreatedAt     time.Time
	UpdatedAt     time.Time
}

// QualityObjective represents a quality objective/KPI.
type QualityObjective struct {
	ID           int64
	CompanyID    int64
	Name         string
	Description  string
	MetricType   string // DPPM, FPY, COQ, OTD, CUSTOMER_COMPLAINTS
	TargetValue  float64
	CurrentValue float64
	Unit         string
	Frequency    string // DAILY, WEEKLY, MONTHLY, QUARTERLY, ANNUAL
	OwnerID      int64
	Status       string // ACTIVE, INACTIVE, ACHIEVED
	StartDate    time.Time
	EndDate      *time.Time
	CreatedAt    time.Time
	UpdatedAt    time.Time
}

// QualityObjectiveMeasurement represents a measurement for a quality objective.
type QualityObjectiveMeasurement struct {
	ID              int64
	ObjectiveID     int64
	Value           float64
	MeasurementDate time.Time
	Notes           string
	RecordedBy      int64
	CreatedAt       time.Time
}

// CreateNCRRequest defines the payload for creating an NCR.
type CreateNCRRequest struct {
	CompanyID          int64
	Title              string
	Description        string
	SourceType         string
	SourceID           *int64
	SourceReference    string
	Category           string
	Severity           string
	DetectedBy         int64
	DetectedLocation   string
	ResponsiblePartyID *int64
	AssignedTo         *int64
	TargetClosureDate  *time.Time
	ActorID            int64
}

// Validate ensures the creation request can be processed.
func (r CreateNCRRequest) Validate() error {
	if r.CompanyID <= 0 {
		return errors.New("qms: company id required")
	}
	if strings.TrimSpace(r.Title) == "" {
		return errors.New("qms: title required")
	}
	if r.DetectedBy <= 0 {
		return errors.New("qms: detected by required")
	}
	if r.ActorID <= 0 {
		return errors.New("qms: actor id required")
	}
	if !slices.Contains(NCRSourceTypes, NormaliseSourceType(r.SourceType)) {
		return invalidf("unknown NCR source type %q", r.SourceType)
	}
	if sev := NormaliseSourceType(r.Severity); sev != "" && !slices.Contains(NCRSeverities, sev) {
		return invalidf("unknown NCR severity %q", r.Severity)
	}
	return nil
}

// CreateCAPARequest defines the payload for creating a CAPA.
type CreateCAPARequest struct {
	CompanyID       int64
	Title           string
	Description     string
	SourceType      string
	SourceID        *int64
	SourceReference string
	NCRID           *int64 // explicit NCR link; see ResolveCAPANCRLink
	Priority        string
	OwnerID         int64
	TeamMembers     []int64
	RootCauseMethod string
	TargetDate      *time.Time
	ActorID         int64
}

// Validate ensures the creation request can be processed.
func (r CreateCAPARequest) Validate() error {
	if r.CompanyID <= 0 {
		return errors.New("qms: company id required")
	}
	if strings.TrimSpace(r.Title) == "" {
		return errors.New("qms: title required")
	}
	if r.OwnerID <= 0 {
		return errors.New("qms: owner id required")
	}
	if r.ActorID <= 0 {
		return errors.New("qms: actor id required")
	}
	if !slices.Contains(CAPASourceTypes, NormaliseSourceType(r.SourceType)) {
		return invalidf("unknown CAPA source type %q", r.SourceType)
	}
	if r.NCRID != nil && *r.NCRID <= 0 {
		return invalidf("NCR id must be a positive number")
	}
	return nil
}

// ResolveCAPANCRLink applies the CAPA-to-NCR link rule (the same as the
// 000145 backfill): an explicit NCRID wins; otherwise a CAPA whose source
// type is NCR links to its SourceID. explicit reports whether the id came
// from NCRID: only an explicit link that does not resolve is an error, a
// derived one is dropped (mrp.capa.requested carries an unvalidated id).
func ResolveCAPANCRLink(r CreateCAPARequest) (ncrID *int64, explicit bool) {
	if r.NCRID != nil {
		id := *r.NCRID
		return &id, true
	}
	if NormaliseSourceType(r.SourceType) == "NCR" && r.SourceID != nil && *r.SourceID > 0 {
		id := *r.SourceID
		return &id, false
	}
	return nil, false
}

// CAPANCRLinkDecision decides whether a CAPA keeps the NCR link that
// ResolveCAPANCRLink produced, given the result of loading that NCR (ncr,
// loadErr). An explicit link is refused when the NCR does not resolve
// (ErrNCRNotFound) or is CLOSED or CANCELLED (ErrNCRNotLinkable). A derived
// link is dropped (keep=false, no error) in both cases, per plan constraint
// M3. Any other load error is returned.
func CAPANCRLinkDecision(ncr NonConformanceReport, loadErr error, explicit bool) (keep bool, err error) {
	if loadErr != nil {
		if errors.Is(loadErr, ErrNCRNotFound) && !explicit {
			return false, nil
		}
		return false, loadErr
	}
	switch ncr.Status {
	case NCRStatusClosed, NCRStatusCancelled:
		if explicit {
			return false, fmt.Errorf("%w: NCR %d is %s", ErrNCRNotLinkable, ncr.ID, ncr.Status)
		}
		return false, nil
	}
	return true, nil
}

// CreateAuditRequest defines the payload for creating an audit.
type CreateAuditRequest struct {
	CompanyID     int64
	Title         string
	Description   string
	AuditType     string
	Standard      string
	Scope         string
	LeadAuditorID int64
	AuditTeamIDs  []int64
	AuditeeID     *int64
	PlannedStart  *time.Time
	PlannedEnd    *time.Time
	ActorID       int64
}

// Validate ensures the creation request can be processed.
func (r CreateAuditRequest) Validate() error {
	if r.CompanyID <= 0 {
		return errors.New("qms: company id required")
	}
	if strings.TrimSpace(r.Title) == "" {
		return errors.New("qms: title required")
	}
	if r.LeadAuditorID <= 0 {
		return errors.New("qms: lead auditor id required")
	}
	if r.ActorID <= 0 {
		return errors.New("qms: actor id required")
	}
	if r.PlannedStart != nil && r.PlannedEnd != nil && r.PlannedEnd.Before(*r.PlannedStart) {
		return invalidf("The planned end date cannot be before the planned start date.")
	}
	return nil
}

// ListNCRsFilter configures ListNCRs queries.
type ListNCRsFilter struct {
	CompanyID  int64
	SourceType string
	Category   string
	Severity   string
	Status     *Status
	AssignedTo *int64
	DateFrom   *time.Time
	DateTo     *time.Time
	Limit      int
	Offset     int
}

// ListCAPAsFilter configures ListCAPAs queries.
type ListCAPAsFilter struct {
	CompanyID  int64
	SourceType string
	Status     *Status
	Priority   string
	OwnerID    *int64
	DateFrom   *time.Time
	DateTo     *time.Time
	Limit      int
	Offset     int
}

var (
	ErrNCRNotFound        = errors.New("qms: non-conformance report not found")
	ErrCAPANotFound       = errors.New("qms: corrective action not found")
	ErrAuditNotFound      = errors.New("qms: audit not found")
	ErrInvalidStatus      = errors.New("qms: invalid status transition")
	ErrInspectionNotFound = errors.New("qms: inspection not found")
	ErrComplaintNotFound  = errors.New("qms: customer complaint not found")

	ErrFindingNotFound          = errors.New("qms: audit finding not found")
	ErrSupplierQualityNotFound  = errors.New("qms: supplier quality record not found")
	ErrSupplierAuditNotFound    = errors.New("qms: supplier audit not found")
	ErrSupplierNotFound         = errors.New("qms: supplier not found")
	ErrProductNotFound          = errors.New("qms: product not found")
	ErrQualityObjectiveNotFound = errors.New("qms: quality objective not found")
	ErrMeasurementNotFound      = errors.New("qms: quality objective measurement not found")
	ErrInspectionPlanNotFound   = errors.New("qms: inspection plan not found")
	ErrHoldNotFound             = errors.New("qms: active quality hold not found")
	ErrSPCChartNotFound         = errors.New("qms: SPC chart not found")
	ErrATENotFound              = errors.New("qms: ATE integration not found")
	ErrLabSampleNotFound        = errors.New("qms: lab sample not found")

	// ErrInvalidTransition is returned (wrapped with the pair) when a status
	// change is not in the NCR or CAPA transition table, or targets a status
	// owned by a dedicated action (DISPOSITIONED, EFFECTIVE).
	ErrInvalidTransition = errors.New("qms: invalid status transition")
	// ErrStatusChanged is returned when the record left the status it was
	// read in before the compare-and-set update ran.
	ErrStatusChanged = errors.New("qms: status changed concurrently")
	// ErrSelfApproval: the detector or creator of an NCR cannot approve its
	// disposition.
	ErrSelfApproval = errors.New("qms: the detector or creator of an NCR cannot approve its disposition")
	// ErrSelfVerification: the owner of a CAPA cannot verify its effectiveness.
	ErrSelfVerification = errors.New("qms: the owner of a CAPA cannot verify it")
	// ErrNCRNotDispositionable: only OPEN or UNDER_REVIEW NCRs take a
	// disposition.
	ErrNCRNotDispositionable = errors.New("qms: NCR cannot be dispositioned in its current status")
	// ErrNCRAlreadyDispositioned: an NCR takes exactly one disposition.
	ErrNCRAlreadyDispositioned = errors.New("qms: NCR already has a disposition")
	// ErrInvalidDispositionType: the disposition type is not one of
	// DispositionTypes.
	ErrInvalidDispositionType = errors.New("qms: invalid disposition type")
	// ErrVerificationResultRequired: VerifyCAPA records the verification
	// result, so it must be given.
	ErrVerificationResultRequired = errors.New("qms: verification result required")
	// ErrNumberCollision reports that the next document number was taken
	// twice in a row (rows numbered outside document_sequences).
	ErrNumberCollision = errors.New("qms: document number already in use")
	// ErrNCROpenCAPAs: an NCR with linked CAPAs that are not yet EFFECTIVE
	// or CLOSED cannot be closed (wrapped with the count).
	ErrNCROpenCAPAs = errors.New("qms: NCR has open CAPAs")
	// ErrNCRNotLinkable: a CAPA cannot be linked to a CLOSED or CANCELLED
	// NCR (wrapped with the NCR id and status).
	ErrNCRNotLinkable = errors.New("qms: CAPA cannot be linked to a closed or cancelled NCR")
	// ErrInvalidHoldScope: a hold's product, warehouse or lot fields do not
	// fit together (a PRODUCT hold whose ProductID differs from ReferenceID,
	// a lot without a product, a non-positive id, a lot of another product
	// or warehouse).
	ErrInvalidHoldScope = errors.New("qms: invalid quality hold scope")
	// ErrWarehouseNotFound: the hold's warehouse is not one of the company's.
	ErrWarehouseNotFound = errors.New("qms: warehouse not found")
	// ErrLotNotFound: the hold's lot is not in one of the company's warehouses.
	ErrLotNotFound = errors.New("qms: lot not found")
	// ErrHoldOfInspection: nobody lets goods go that wait for their inspection.
	ErrHoldOfInspection = errors.New("qms: the goods wait for their inspection")
	// ErrOwnInspection: whoever inspected goods that failed does not let them
	// go.
	ErrOwnInspection = errors.New("qms: whoever inspected the goods does not let them go")
	// ErrInspectionNotOpen: results are recorded only on a PLANNED or
	// IN_PROGRESS inspection.
	ErrInspectionNotOpen = errors.New("qms: inspection is not open for results")
)

// DispositionTypes are the accepted ncr_dispositions.disposition_type values.
var DispositionTypes = []string{"REWORK", "REPAIR", "USE_AS_IS", "SCRAP", "RETURN_TO_SUPPLIER"}

// NCRSourceTypes are the accepted ncrs.source_type values (000143 CHECK).
// mrp.ncr.requested sends INSPECTION.
var NCRSourceTypes = []string{"INTERNAL", "SUPPLIER", "CUSTOMER", "AUDIT", "PRODUCTION", "INSPECTION"}

// NCRSeverities are the accepted ncrs.severity values (000143 CHECK).
var NCRSeverities = []string{"MINOR", "MAJOR", "CRITICAL"}

// DefaultNCRSeverity and DefaultNCRCategory are the ncrs column defaults
// (000083); CreateNCR applies them when a request (mrp.ncr.requested) leaves
// the field empty, since the insert writes ” rather than the column default.
const (
	DefaultNCRSeverity = "MAJOR"
	DefaultNCRCategory = "MATERIAL"
)

// CAPASourceTypes are the accepted capas.source_type values (000143 CHECK).
// mrp.capa.requested sends NCR.
var CAPASourceTypes = []string{"NCR", "AUDIT", "CUSTOMER_COMPLAINT", "REGULATORY", "INTERNAL"}

// NormaliseSourceType uppercases and trims a source type.
func NormaliseSourceType(v string) string {
	return strings.ToUpper(strings.TrimSpace(v))
}

// ncrTransitions lists the statuses an NCR may move to through the status
// action. DISPOSITIONED is reachable only through RecordDisposition; CLOSED
// and CANCELLED are terminal.
var ncrTransitions = map[Status][]Status{
	NCRStatusOpen:          {NCRStatusUnderReview, NCRStatusCancelled},
	NCRStatusUnderReview:   {NCRStatusOpen, NCRStatusCancelled},
	NCRStatusDispositioned: {NCRStatusClosed},
	NCRStatusClosed:        nil,
	NCRStatusCancelled:     nil,
}

// capaTransitions lists the statuses a CAPA may move to. EFFECTIVE is
// reachable only through VerifyCAPA (VERIFYING -> EFFECTIVE); CLOSED is
// terminal.
var capaTransitions = map[Status][]Status{
	CAPAStatusOpen:       {CAPAStatusInProgress},
	CAPAStatusInProgress: {CAPAStatusVerifying},
	CAPAStatusVerifying:  {CAPAStatusInProgress, CAPAStatusEffective},
	CAPAStatusEffective:  {CAPAStatusClosed},
	CAPAStatusClosed:     nil,
}

// NextNCRStatus reports whether an NCR may move from one status to another.
// from == to is an idempotent no-op for any known status.
func NextNCRStatus(from, to Status) error {
	return nextStatus("NCR", ncrTransitions, from, to)
}

// NextCAPAStatus reports whether a CAPA may move from one status to another.
// from == to is an idempotent no-op for any known status.
func NextCAPAStatus(from, to Status) error {
	return nextStatus("CAPA", capaTransitions, from, to)
}

func nextStatus(kind string, table map[Status][]Status, from, to Status) error {
	allowed, known := table[from]
	if !known {
		return fmt.Errorf("%w: unknown %s status %s", ErrInvalidTransition, kind, from)
	}
	if _, ok := table[to]; !ok {
		return fmt.Errorf("%w: unknown %s status %s", ErrInvalidTransition, kind, to)
	}
	if from == to {
		return nil
	}
	for _, s := range allowed {
		if s == to {
			return nil
		}
	}
	return fmt.Errorf("%w: %s %s to %s", ErrInvalidTransition, kind, from, to)
}

// Inspection represents a QMS Inspection.
type Inspection struct {
	ID              int64
	CompanyID       int64
	Name            string
	Description     string
	ReferenceModule string
	ReferenceID     *int64
	Status          string
	InspectorID     *int64
	ScheduledAt     *time.Time
	StartedAt       *time.Time
	CompletedAt     *time.Time
	CreatedBy       int64
	CreatedAt       time.Time
	UpdatedAt       time.Time

	// Its goods, where it names them: in a warehouse, or on a step of
	// production. Quantity is a decimal, empty where it names none. Without
	// them the fields are 0.
	PlanID      int64
	PlanVersion int32
	ProductID   int64
	WarehouseID int64
	LotID       int64
	OperationID int64
	HoldID      int64
	Quantity    string
}

// InspectionResult represents a single result characteristic of an Inspection.
type InspectionResult struct {
	ID                 int64
	CompanyID          int64
	InspectionID       int64
	CharacteristicName string
	ExpectedValue      string
	ActualValue        string
	IsConforming       bool
	Notes              string
	CreatedBy          int64
	CreatedAt          time.Time
}

// CustomerComplaint represents a customer complaint.
type CustomerComplaint struct {
	ID               int64
	CompanyID        int64
	ComplaintNumber  string
	CustomerID       int64
	Title            string
	Description      string
	Status           string
	Severity         string
	AssignedTo       *int64
	ResponseEvidence string
	ReceivedAt       time.Time
	ClosedAt         *time.Time
	CreatedBy        int64
	CreatedAt        time.Time
	UpdatedAt        time.Time
}

// CreateInspectionRequest defines the payload for creating an Inspection.
type CreateInspectionRequest struct {
	CompanyID       int64
	Name            string
	Description     string
	ReferenceModule string
	ReferenceID     *int64
	InspectorID     *int64
	ScheduledAt     *time.Time
	ActorID         int64
}

func (r CreateInspectionRequest) Validate() error {
	if r.CompanyID <= 0 {
		return errors.New("qms: company id required")
	}
	if strings.TrimSpace(r.Name) == "" {
		return errors.New("qms: name required")
	}
	if r.ActorID <= 0 {
		return errors.New("qms: actor id required")
	}
	return nil
}

// InspectionResultInput is one characteristic posted by RecordInspectionResults.
type InspectionResultInput struct {
	CharacteristicName string
	ExpectedValue      string
	ActualValue        string
	IsConforming       bool
	Notes              string
}

// inspectionResultFieldMax is the VARCHAR(200) width of
// characteristic_name, expected_value and actual_value (000084).
const inspectionResultFieldMax = 200

// ValidateInspectionResults checks a results post: at least one result, each
// with a non-empty characteristic name, and no field wider than its column.
func ValidateInspectionResults(results []InspectionResultInput) error {
	if len(results) == 0 {
		return invalidf("record at least one inspection result")
	}
	for i, res := range results {
		if strings.TrimSpace(res.CharacteristicName) == "" {
			return invalidf("result %d: characteristic name required", i+1)
		}
		for _, field := range []struct{ name, value string }{
			{"characteristic name", res.CharacteristicName},
			{"expected value", res.ExpectedValue},
			{"actual value", res.ActualValue},
		} {
			if utf8.RuneCountInString(strings.TrimSpace(field.value)) > inspectionResultFieldMax {
				return invalidf("result %d: %s is longer than %d characters", i+1, field.name, inspectionResultFieldMax)
			}
		}
	}
	return nil
}

// InspectionPassed reports whether every result conforms (the pass fold).
func InspectionPassed(results []InspectionResultInput) bool {
	for _, res := range results {
		if !res.IsConforming {
			return false
		}
	}
	return true
}

// FirstNonConforming returns the characteristic name of the first
// non-conforming result, or "".
func FirstNonConforming(results []InspectionResultInput) string {
	for _, res := range results {
		if !res.IsConforming {
			return strings.TrimSpace(res.CharacteristicName)
		}
	}
	return ""
}

// InspectionHoldTarget maps a failed inspection onto the hold it raises: the
// inspection's reference (module normalised by NormaliseHoldModule) when the
// module is WORK_ORDER, GRN or PRODUCT and a reference id is set, otherwise
// the inspection itself (HoldModuleInspection, inspectionID). Unknown or
// empty modules never fail.
func InspectionHoldTarget(referenceModule string, referenceID *int64, inspectionID int64) (string, int64) {
	module := NormaliseHoldModule(referenceModule)
	switch module {
	case HoldModuleWorkOrder, HoldModuleGRN, HoldModuleProduct:
		if referenceID != nil && *referenceID > 0 {
			return module, *referenceID
		}
	}
	return HoldModuleInspection, inspectionID
}

// CreateComplaintRequest defines the payload for creating a Customer Complaint.
type CreateComplaintRequest struct {
	CompanyID   int64
	CustomerID  int64
	Title       string
	Description string
	Severity    string
	AssignedTo  *int64
	ActorID     int64
}

func (r CreateComplaintRequest) Validate() error {
	if r.CompanyID <= 0 {
		return errors.New("qms: company id required")
	}
	if r.CustomerID <= 0 {
		return errors.New("qms: customer id required")
	}
	if strings.TrimSpace(r.Title) == "" {
		return errors.New("qms: title required")
	}
	if r.ActorID <= 0 {
		return errors.New("qms: actor id required")
	}
	return nil
}

// ValidationError reports QMS input refused by a validator. It unwraps to
// shared.ErrValidation, so the JSON handlers answer 400, and its Message is
// written for users (UserMessage shows it in flashes and JSON errors).
type ValidationError struct {
	Message string
}

func (e *ValidationError) Error() string { return "qms: " + e.Message }

// Unwrap makes errors.Is(err, shared.ErrValidation) hold.
func (e *ValidationError) Unwrap() error { return shared.ErrValidation }

// invalidf builds a *ValidationError with a user-facing message.
func invalidf(format string, args ...any) error {
	return &ValidationError{Message: fmt.Sprintf(format, args...)}
}

// UserMessage is the text a handler shows for err: the message of a
// *ValidationError, otherwise shared.UserSafeMessage.
func UserMessage(err error) string {
	var ve *ValidationError
	if errors.As(err, &ve) {
		return ve.Message
	}
	return shared.UserMessage(err)
}

// QualityHold represents a blocking hold on an entity in QMS.
type QualityHold struct {
	ID              int64      `json:"id"`
	CompanyID       int64      `json:"company_id"`
	ReferenceModule string     `json:"reference_module"`
	ReferenceID     int64      `json:"reference_id"`
	Reason          string     `json:"reason"`
	Status          string     `json:"status"` // ACTIVE, RELEASED
	CreatedBy       int64      `json:"created_by"`
	CreatedAt       time.Time  `json:"created_at"`
	ReleasedBy      *int64     `json:"released_by"`
	ReleasedAt      *time.Time `json:"released_at"`

	// What it is on, and who did what, by name; lists have them.
	Document       string `json:"document,omitempty"`
	Product        string `json:"product,omitempty"`
	Warehouse      string `json:"warehouse,omitempty"`
	Lot            string `json:"lot,omitempty"`
	Qty            string `json:"qty,omitempty"`
	InspectionID   int64  `json:"inspection_id,omitempty"` // whose goods it keeps
	Waits          bool   `json:"waits,omitempty"`         // for the results of that
	RaisedBy       string `json:"raised_by,omitempty"`
	ReleasedByName string `json:"released_by_name,omitempty"`
}

// Hold reference modules: the values qms_holds.reference_module holds after
// NormaliseHoldModule. The column has no CHECK (000144), so these are the
// only values the hold checker matches.
const (
	HoldModuleWorkOrder  = "WORK_ORDER"
	HoldModuleGRN        = "GRN"
	HoldModuleProduct    = "PRODUCT"
	HoldModuleInspection = "INSPECTION"
)

// NormaliseHoldModule maps a producer's reference module onto the hold
// module vocabulary: MRP, MRP_WORK_ORDER and WORK_ORDER become WORK_ORDER, and
// so does what an earlier page called MANUFACTURING, as PROCUREMENT was a GRN;
// every other value is trimmed and uppercased (so known values in any case
// match, and unknown ones are kept for the finder doc to report).
func NormaliseHoldModule(s string) string {
	v := strings.ToUpper(strings.TrimSpace(s))
	switch v {
	case "MRP", "MRP_WORK_ORDER", "MANUFACTURING", HoldModuleWorkOrder:
		return HoldModuleWorkOrder
	case "PROCUREMENT":
		return HoldModuleGRN
	default:
		return v
	}
}

// CreateQualityHoldRequest contains input for creating a hold. ProductID,
// WarehouseID and LotID are optional; for a PRODUCT hold ProductID defaults
// to ReferenceID and must equal it. Any hold may carry a ProductID (a failed
// inspection's hold does), so the product is always checked against the
// company; see CreateQualityHold.
type CreateQualityHoldRequest struct {
	CompanyID       int64
	ReferenceModule string
	ReferenceID     int64
	Reason          string
	ActorID         int64
	ProductID       *int64
	WarehouseID     *int64
	LotID           *int64
	// Qty is so much of the product in the warehouse, or of the lot there;
	// empty is all of it. Only inspections hold a quantity.
	Qty string `json:"-"`
}

// ValidateHoldScope checks the shape of a hold's product, warehouse and lot
// fields after CreateQualityHold has defaulted a PRODUCT hold's ProductID
// to its ReferenceID: every set id is positive, a PRODUCT hold's ProductID
// equals its ReferenceID, and a lot needs a product (the hold checker
// matches holds by product first, so a lot-only hold would never block).
// Company membership is checked against the database afterwards.
func ValidateHoldScope(req CreateQualityHoldRequest) error {
	for _, f := range []struct {
		name string
		id   *int64
	}{{"product", req.ProductID}, {"warehouse", req.WarehouseID}, {"lot", req.LotID}} {
		if f.id != nil && *f.id <= 0 {
			return fmt.Errorf("%w: %s id must be positive", ErrInvalidHoldScope, f.name)
		}
	}
	if req.ReferenceModule == HoldModuleProduct && (req.ProductID == nil || *req.ProductID != req.ReferenceID) {
		return fmt.Errorf("%w: a PRODUCT hold's product must be its reference %d", ErrInvalidHoldScope, req.ReferenceID)
	}
	if req.LotID != nil && req.ProductID == nil {
		return fmt.Errorf("%w: a lot hold needs a product", ErrInvalidHoldScope)
	}
	return nil
}

// CreateInspectionPlanRequest defines the payload for creating an InspectionPlan.
type CreateInspectionPlanRequest struct {
	CompanyID       int64
	Name            string
	Description     string
	ReferenceModule string
	ReferenceID     int64
	ActorID         int64
}

func (r CreateInspectionPlanRequest) Validate() error {
	if r.CompanyID <= 0 {
		return errors.New("qms: company id required")
	}
	if strings.TrimSpace(r.Name) == "" {
		return errors.New("qms: name required")
	}
	if r.ActorID <= 0 {
		return errors.New("qms: actor id required")
	}
	return nil
}

// InspectionPlan represents a predefined inspection plan.
type InspectionPlan struct {
	ID              int64     `json:"id"`
	CompanyID       int64     `json:"company_id"`
	Name            string    `json:"name"`
	Description     string    `json:"description"`
	ReferenceModule string    `json:"reference_module"`
	ReferenceID     int64     `json:"reference_id"`
	IsActive        bool      `json:"is_active"`
	CreatedAt       time.Time `json:"created_at"`
	UpdatedAt       time.Time `json:"updated_at"`
	CreatedBy       int64     `json:"created_by"`
}

// NormaliseStatus uppercases and trims the provided status string.
func NormaliseStatus(v string) Status {
	v = strings.TrimSpace(strings.ToUpper(v))
	switch Status(v) {
	case "OPEN", "UNDER_REVIEW", "DISPOSITIONED", "CLOSED", "CANCELLED",
		"IN_PROGRESS", "VERIFYING", "EFFECTIVE",
		"PLANNED", "COMPLETED", "REPORTED",
		"APPROVED", "CONDITIONAL", "REJECTED", "ON_HOLD",
		"PASSED", "FAILED", "RECEIVED", "TRIAGED", "INVESTIGATING", "RESPONDED":
		return Status(v)
	default:
		return NCRStatusOpen
	}
}

// ═══════════════════════════════════════════════════════════════════════════
// ADVANCED QMS (SPC, ATE, LIMS)
// ═══════════════════════════════════════════════════════════════════════════

// SPCChart represents a statistical process control chart definition (SPC)
type SPCChart struct {
	ID                int64
	CompanyID         int64
	Name              string
	Characteristic    string
	UCL               float64 // Upper Control Limit
	LCL               float64 // Lower Control Limit
	UWL               float64 // Upper Warning Limit
	LWL               float64 // Lower Warning Limit
	TargetValue       float64
	SampleIntervalMin int
	IsActive          bool
	CreatedAt         time.Time
}

// SPCValueLimit bounds every SPC limit and sample value: the columns are
// NUMERIC(10,4) (migrations/000090), so |v| >= 1e6 raises SQLSTATE 22003.
const SPCValueLimit = 1e6

// Validate checks the chart definition: name and characteristic set, every
// limit finite and inside SPCValueLimit, LCL <= LWL <= TargetValue <= UWL <=
// UCL with UCL > LCL, and a non-negative sample interval (0 takes the
// default).
func (c SPCChart) Validate() error {
	if strings.TrimSpace(c.Name) == "" || strings.TrimSpace(c.Characteristic) == "" {
		return invalidf("Chart name and characteristic are required.")
	}
	for _, f := range []struct {
		name string
		v    float64
	}{{"UCL", c.UCL}, {"LCL", c.LCL}, {"UWL", c.UWL}, {"LWL", c.LWL}, {"Target value", c.TargetValue}} {
		if err := validateSPCValue(f.name, f.v); err != nil {
			return err
		}
	}
	if c.UCL <= c.LCL {
		return invalidf("UCL must be greater than LCL.")
	}
	if !(c.LCL <= c.LWL && c.LWL <= c.TargetValue && c.TargetValue <= c.UWL && c.UWL <= c.UCL) {
		return invalidf("Limits must satisfy LCL <= LWL <= target value <= UWL <= UCL.")
	}
	if c.SampleIntervalMin < 0 {
		return invalidf("Sample interval cannot be negative.")
	}
	return nil
}

// validateSPCValue refuses a non-finite value or one outside SPCValueLimit.
func validateSPCValue(name string, v float64) error {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return invalidf("%s must be a finite number.", name)
	}
	if math.Abs(v) >= SPCValueLimit {
		return invalidf("%s must be between -%g and %g (exclusive).", name, SPCValueLimit, SPCValueLimit)
	}
	return nil
}

// SPCSample represents a data point on an SPC chart
type SPCSample struct {
	ID         int64
	ChartID    int64
	Value      float64
	SampledAt  time.Time
	OperatorID int64
	IsOutlier  bool
	Notes      string
}

// ATEIntegration represents a configuration for Automated Test Equipment (ATE)
type ATEIntegration struct {
	ID            int64
	CompanyID     int64
	EquipmentName string
	IPAddress     string
	Protocol      string // TCP/IP, SECS/GEM, REST
	Status        string // ONLINE, OFFLINE, ERROR
	LastPingAt    *time.Time
	CreatedAt     time.Time
}

// ATETestResult represents a result transmitted by ATE
type ATETestResult struct {
	ID            int64
	CompanyID     int64
	EquipmentID   int64
	ProductSerial string
	TestSequence  string
	Pass          bool
	RawData       string // JSON payload from ATE
	TestedAt      time.Time
}

// LabSample represents a sample sent to the laboratory for testing (LIMS)
type LabSample struct {
	ID           int64
	CompanyID    int64
	SampleNumber string
	SourceType   string // INCOMING_MATERIAL, WIP, FINISHED_GOODS
	SourceID     int64
	Status       string // LOGGED, IN_TESTING, COMPLETED, DISCARDED
	Priority     string // ROUTINE, URGENT
	AssignedLab  string
	CollectedBy  int64
	CollectedAt  time.Time
	CompletedAt  *time.Time
	CreatedAt    time.Time
}

// LabTest represents a specific test run on a LabSample (LIMS)
type LabTest struct {
	ID          int64
	SampleID    int64
	TestName    string
	Method      string
	ResultValue string
	IsPass      bool
	TestedBy    int64
	TestedAt    time.Time
}
