package mrp

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

var (
	ErrNotFound               = errors.New("mrp: not found")
	ErrInvalidState           = errors.New("mrp: invalid state")
	ErrIdempotencyKeyRequired = errors.New("mrp: idempotency key required")
)

type BOMLine struct {
	ProductID          int64
	Quantity, ScrapPct float64
}
type BOM struct {
	ID, CompanyID, ProductID, CreatedBy   int64
	ApprovedBy                            *int64
	Version, RevisionStatus, ChangeReason string
	Lines                                 []BOMLine
	Active                                bool
	ScrapPct                              float64
	EffectiveFrom, EffectiveTo            time.Time
	ApprovedAt                            *time.Time
}

const (
	BOMRevisionDraft      = "DRAFT"
	BOMRevisionApproved   = "APPROVED"
	BOMRevisionSuperseded = "SUPERSEDED"
)

func (b BOM) IsApprovedEffective(on time.Time) bool {
	if b.RevisionStatus != BOMRevisionApproved || !b.Active || b.EffectiveFrom.IsZero() {
		return false
	}
	on = planningDay(on)
	return !on.Before(planningDay(b.EffectiveFrom)) && (b.EffectiveTo.IsZero() || !on.After(planningDay(b.EffectiveTo)))
}

// BOMRevisionInput is a new revision of a recipe. Without Lines it has those of its source.
type BOMRevisionInput struct {
	Version       string
	EffectiveFrom time.Time
	ChangeReason  string
	ScrapPct      *float64
	Lines         []BOMLine
}
type WorkOrder struct {
	ID, CompanyID, ProductID, BOMID, WarehouseID, CreatedBy int64
	PlannedQty, CompletedQty                                float64
	Status                                                  string
	Number                                                  string
	PlannedStart, PlannedDue                                *time.Time
}

type WorkOrderOperation struct {
	ID, CompanyID, WorkOrderID, RoutingOperationID, WorkCenterID int64
	Sequence                                                     int
	Code, Name, Status                                           string
	PlannedSetupMinutes, PlannedRunMinutes                       float64
	ActualSetupMinutes, ActualRunMinutes                         float64
	GoodQuantity, ScrapQuantity                                  float64
	OperatorID                                                   *int64
	ScheduledStart, ScheduledEnd                                 time.Time
	ScheduleManual                                               bool
}

type WIPLocation struct {
	ID, CompanyID, WarehouseID, WIPWarehouseID int64
	WorkCenterID                               *int64
	Name                                       string
	Active                                     bool
	CreatedBy                                  int64
}

type WorkCenter struct {
	ID, CompanyID, CreatedBy int64
	Code, Name               string
	CapacityHoursPerDay      float64
	Active                   bool
}

// RoutingOperation is a step. Its RunMinutes are for the whole order, or with PerPiece for each piece of it.
type RoutingOperation struct {
	ID, RoutingID, WorkCenterID int64
	Sequence                    int
	Code, Name                  string
	SetupMinutes, RunMinutes    float64
	YieldPct                    float64
	PerPiece                    bool
}

type Routing struct {
	ID, CompanyID, ProductID, CreatedBy int64
	Code, Version                       string
	Active                              bool
	Operations                          []RoutingOperation
}

type Repository interface {
	CreateBOM(context.Context, BOM) (BOM, error)
	CreateBOMRevision(context.Context, int64, int64, int64, BOMRevisionInput) (BOM, error)
	ApproveBOM(context.Context, int64, int64, int64, string) (BOM, error)
	ListBOMRevisions(context.Context, int64, int64) ([]BOM, error)
	CreateWorkOrder(context.Context, WorkOrder, time.Time) (WorkOrder, error)
	GetBOM(context.Context, int64, int64) (BOM, error)
	CreateWIPLocation(context.Context, WIPLocation) (WIPLocation, error)
	ListWIPLocations(context.Context, int64) ([]WIPLocation, error)
	DeactivateWIPLocation(context.Context, int64, int64) error
	CreateWorkCenter(context.Context, WorkCenter) (WorkCenter, error)
	CreateRouting(context.Context, Routing) (Routing, error)
}

type Service struct{ repo Repository }

func NewService(repo Repository) *Service { return &Service{repo: repo} }

func (s *Service) CreateBOM(ctx context.Context, bom BOM) (BOM, error) {
	bom.Version = strings.TrimSpace(bom.Version)
	if bom.CompanyID == 0 || bom.ProductID == 0 || bom.CreatedBy == 0 || bom.Version == "" {
		return BOM{}, refuse("Isi produk dan versinya / Enter the product and the version")
	}
	if err := checkLines(bom.ProductID, bom.ScrapPct, bom.Lines); err != nil {
		return BOM{}, err
	}
	bom.Active = true
	bom.RevisionStatus = BOMRevisionDraft
	if bom.EffectiveFrom.IsZero() {
		bom.EffectiveFrom = shared.BusinessToday()
	}
	return s.repo.CreateBOM(ctx, bom)
}

func checkLines(productID int64, scrap float64, lines []BOMLine) error {
	if len(lines) == 0 {
		return refuse("Isi paling sedikit satu bahan / Enter at least one material")
	}
	if scrap < 0 || scrap > 100 {
		return refuse("Susut adalah 0 sampai 100 persen / Scrap is 0 to 100 per cent")
	}
	seen := map[int64]bool{}
	for _, line := range lines {
		switch {
		case line.ProductID == 0 || line.Quantity <= 0:
			return refuse("Isi bahan dan jumlah lebih dari nol di setiap baris / Enter a material and a quantity above zero on every line")
		case line.ProductID == productID:
			return refuse("Produk tidak dapat menjadi bahannya sendiri / A product cannot be a material of itself")
		case line.ScrapPct < 0 || line.ScrapPct > 100:
			return refuse("Susut adalah 0 sampai 100 persen / Scrap is 0 to 100 per cent")
		case seen[line.ProductID]:
			return refuse("Setiap bahan cukup sekali; jumlahkan barisnya / Every material once; add its lines up")
		}
		seen[line.ProductID] = true
	}
	return nil
}

func (s *Service) CreateBOMRevision(ctx context.Context, companyID, sourceBOMID, actorID int64, in BOMRevisionInput) (BOM, error) {
	in.Version, in.ChangeReason = strings.TrimSpace(in.Version), strings.TrimSpace(in.ChangeReason)
	if companyID <= 0 || sourceBOMID <= 0 || actorID <= 0 || in.Version == "" || in.EffectiveFrom.IsZero() || in.ChangeReason == "" {
		return BOM{}, refuse("Isi versi, tanggal mulai, dan alasan perubahan / Enter the version, the first day and the reason of the change")
	}
	return s.repo.CreateBOMRevision(ctx, companyID, sourceBOMID, actorID, in)
}

func (s *Service) ApproveBOM(ctx context.Context, companyID, bomID, actorID int64, reason string) (BOM, error) {
	if companyID <= 0 || bomID <= 0 || actorID <= 0 || strings.TrimSpace(reason) == "" {
		return BOM{}, refuse("Isi alasan persetujuan / Enter the reason of the approval")
	}
	return s.repo.ApproveBOM(ctx, companyID, bomID, actorID, reason)
}

func (s *Service) ListBOMRevisions(ctx context.Context, companyID, productID int64) ([]BOM, error) {
	if companyID <= 0 || productID <= 0 {
		return nil, ErrInvalidState
	}
	return s.repo.ListBOMRevisions(ctx, companyID, productID)
}

func (s *Service) CreateWIPLocation(ctx context.Context, location WIPLocation) (WIPLocation, error) {
	if location.CompanyID <= 0 || location.WarehouseID <= 0 || location.WIPWarehouseID <= 0 || location.WarehouseID == location.WIPWarehouseID || location.CreatedBy <= 0 || strings.TrimSpace(location.Name) == "" {
		return WIPLocation{}, refuse("Isi nama dan dua gudang yang berbeda / Enter a name and two different warehouses")
	}
	location.Active = true
	return s.repo.CreateWIPLocation(ctx, location)
}
func (s *Service) ListWIPLocations(ctx context.Context, companyID int64) ([]WIPLocation, error) {
	if companyID <= 0 {
		return nil, ErrInvalidState
	}
	return s.repo.ListWIPLocations(ctx, companyID)
}
func (s *Service) DeactivateWIPLocation(ctx context.Context, companyID, id int64) error {
	if companyID <= 0 || id <= 0 {
		return ErrInvalidState
	}
	return s.repo.DeactivateWIPLocation(ctx, companyID, id)
}

// CreateWorkOrder makes a draft. Without BOMID it gets the recipe that is in force on the day on which it starts.
func (s *Service) CreateWorkOrder(ctx context.Context, order WorkOrder) (WorkOrder, error) {
	if order.CompanyID == 0 || order.ProductID == 0 || order.WarehouseID == 0 || order.CreatedBy == 0 || units(order.PlannedQty) <= 0 {
		return WorkOrder{}, refuse("Isi produk, gudang, dan jumlah lebih dari nol / Enter the product, the warehouse and a quantity above zero")
	}
	if order.PlannedStart != nil && order.PlannedDue != nil && order.PlannedDue.Before(*order.PlannedStart) {
		return WorkOrder{}, refuse("Tanggal selesai tidak boleh sebelum tanggal mulai / The due date cannot be before the first day")
	}
	starts := shared.BusinessToday()
	if order.PlannedStart != nil && order.PlannedStart.After(starts) {
		starts = *order.PlannedStart
	}
	if order.BOMID != 0 {
		bom, err := s.repo.GetBOM(ctx, order.CompanyID, order.BOMID)
		if err != nil {
			return WorkOrder{}, err
		}
		if bom.ProductID != order.ProductID || !bom.IsApprovedEffective(starts) {
			return WorkOrder{}, errNoRecipe
		}
	}
	order.Status = "DRAFT"
	return s.repo.CreateWorkOrder(ctx, order, starts)
}

var errNoRecipe = refuse("Produk ini belum punya resep yang disetujui dan berlaku pada tanggal mulai / This product has no approved recipe that is in force on the day on which the order starts")

func (s *Service) CreateWorkCenter(ctx context.Context, center WorkCenter) (WorkCenter, error) {
	if center.CompanyID <= 0 || center.CreatedBy <= 0 || strings.TrimSpace(center.Code) == "" || strings.TrimSpace(center.Name) == "" || center.CapacityHoursPerDay <= 0 {
		return WorkCenter{}, refuse("Isi kode, nama, dan jam kerja per hari / Enter a code, a name and the hours of a day")
	}
	center.Active = true
	return s.repo.CreateWorkCenter(ctx, center)
}

func (s *Service) CreateRouting(ctx context.Context, routing Routing) (Routing, error) {
	if routing.CompanyID <= 0 || routing.ProductID <= 0 || routing.CreatedBy <= 0 || strings.TrimSpace(routing.Code) == "" || strings.TrimSpace(routing.Version) == "" || len(routing.Operations) == 0 {
		return Routing{}, refuse("Isi produk, kode, versi, dan paling sedikit satu langkah / Enter the product, a code, a version and at least one step")
	}
	lastSequence := 0
	for _, operation := range routing.Operations {
		if operation.WorkCenterID <= 0 || operation.Sequence <= lastSequence || strings.TrimSpace(operation.Code) == "" || strings.TrimSpace(operation.Name) == "" || operation.SetupMinutes < 0 || operation.RunMinutes < 0 || operation.YieldPct <= 0 || operation.YieldPct > 100 {
			return Routing{}, refuse("Setiap langkah punya urutan yang naik, tempat kerja, kode, nama, menit, dan hasil 1 sampai 100 persen / Every step has a rising number, a workplace, a code, a name, minutes and a yield of 1 to 100 per cent")
		}
		lastSequence = operation.Sequence
	}
	routing.Active = true
	return s.repo.CreateRouting(ctx, routing)
}

func validateCompletionInput(input CompletionInput) error {
	if input.CompanyID <= 0 || input.ActorID <= 0 || input.WorkOrderID <= 0 || input.Quantity <= 0 {
		return ErrInvalidState
	}
	if strings.TrimSpace(input.IdempotencyKey) == "" {
		return ErrIdempotencyKeyRequired
	}
	return nil
}
