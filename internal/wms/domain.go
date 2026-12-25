package wms

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

var (
	ErrNotFound        = errors.New("wms: not found")
	ErrInvalidState    = errors.New("wms: invalid state transition")
	ErrInvalidQuantity = errors.New("wms: invalid quantity")
	// ErrWaveClosed refuses picking for a wave that is not released, and changes to one that is over.
	ErrWaveClosed = errors.New("wms: the wave is not open for this")
	// ErrBarcodeUnknown and ErrWrongProduct answer a scan.
	ErrBarcodeUnknown = errors.New("wms: unknown barcode")
	ErrWrongProduct   = fmt.Errorf("%w: barcode product does not match task", ErrNotFound)
	// ErrDeliveryOpen refuses to ship for a delivery order that has not taken its goods out of stock.
	ErrDeliveryOpen = errors.New("wms: the delivery order is not confirmed")
	// ErrNothingToPick refuses a delivery order that a wave has already, or of another warehouse.
	ErrNothingToPick = errors.New("wms: nothing to pick for this delivery order")
)

func init() {
	for err, message := range map[error]string{
		ErrInvalidState:    "Langkah ini tidak sesuai dengan status sekarang; muat ulang halaman / This step does not fit the present state; reload the page",
		ErrInvalidQuantity: "Isi jumlah yang benar, tidak lebih daripada yang diminta / Enter a proper quantity, not more than is asked for",
		ErrWaveClosed:      "Gelombang ini belum dilepas atau sudah selesai / This wave is not released yet, or is over",
		ErrBarcodeUnknown:  "Barcode atau SKU ini tidak dikenal / This barcode or SKU is not known",
		ErrWrongProduct:    "Barcode ini milik produk lain / This barcode belongs to another product",
		ErrDeliveryOpen:    "Konfirmasikan dahulu surat jalannya / Confirm the delivery order first",
		ErrNothingToPick:   "Surat jalan ini tidak dapat diambil di gelombang ini: sudah ada di gelombang lain, atau dari gudang lain / This delivery order cannot be picked in this wave: another wave has it, or it is of another warehouse",
	} {
		shared.RegisterUserSafeMessage(err, message)
	}
}

type Bin struct {
	ID, CompanyID, WarehouseID int64
	CreatedBy                  int64
	Code, Name                 string
	Capacity                   *float64
	Active                     bool
}

type PickTask struct {
	ID, CompanyID, WaveID, ProductID int64
	RequestedQty, PickedQty          float64
	Status, WaveStatus               string
}

type BarcodeTarget struct {
	ProductID, BinID int64
}

type ScanResult struct {
	Task      PickTask
	Duplicate bool
	ScanID    int64
	ScannedAt time.Time
}

type Repository interface {
	CreateBin(context.Context, Bin) (Bin, error)
	CreateBarcode(context.Context, int64, string, int64, int64) error
	CreatePickTask(context.Context, PickTask) (PickTask, error)
	ResolveBarcode(context.Context, int64, string) (BarcodeTarget, error)
	GetPickTask(context.Context, int64, int64) (PickTask, error)
	HasScan(context.Context, int64, int64, string) (bool, error)
	RecordScan(context.Context, int64, int64, string, float64, int64, string) (int64, bool, error)
	UpdatePickTask(context.Context, PickTask) error
	// WithTask locks a task and hands it over with a repository that works on the same transaction.
	WithTask(ctx context.Context, companyID, taskID int64, do func(Repository, PickTask) error) error

	CreatePutAwayTask(context.Context, PutAwayTask) (PutAwayTask, error)
	CreateCrossDockingPlan(context.Context, CrossDockingPlan) (CrossDockingPlan, error)
	CreateMHEEquipment(context.Context, MHEEquipment) (MHEEquipment, error)
}

type Service struct{ repo Repository }

func NewService(repo Repository) *Service { return &Service{repo: repo} }

func (s *Service) CreateBin(ctx context.Context, bin Bin) (Bin, error) {
	if s == nil || s.repo == nil {
		return Bin{}, errors.New("wms: repository is required")
	}
	if bin.CompanyID == 0 || bin.WarehouseID == 0 || bin.Code == "" || bin.Name == "" {
		return Bin{}, errors.New("wms: company, warehouse, code, and name are required")
	}
	return s.repo.CreateBin(ctx, bin)
}

func (s *Service) RegisterBarcode(ctx context.Context, companyID int64, barcode string, productID, binID int64) error {
	if s == nil || s.repo == nil {
		return errors.New("wms: repository is required")
	}
	if companyID == 0 || barcode == "" || (productID == 0) == (binID == 0) {
		return errors.New("wms: company, barcode, and target are required")
	}
	return s.repo.CreateBarcode(ctx, companyID, barcode, productID, binID)
}

func (s *Service) CreatePickTask(ctx context.Context, task PickTask) (PickTask, error) {
	if s == nil || s.repo == nil {
		return PickTask{}, errors.New("wms: repository is required")
	}
	if task.CompanyID == 0 || task.WaveID == 0 || task.ProductID == 0 || task.RequestedQty <= 0 {
		return PickTask{}, ErrInvalidQuantity
	}
	task.Status = "OPEN"
	return s.repo.CreatePickTask(ctx, task)
}

// Transition packs or ships a task, one step at a time.
func (s *Service) Transition(ctx context.Context, companyID, taskID int64, status string) (PickTask, error) {
	return s.step(ctx, companyID, taskID, func(now string) string {
		if now == "PICKED" && status == "PACKED" || now == "PACKED" && status == "SHIPPED" {
			return status
		}
		return ""
	})
}

// PackShort ends a task for which less was found than it asks: what was picked is packed, and a task of
// which nothing was picked is cancelled.
func (s *Service) PackShort(ctx context.Context, companyID, taskID int64) (PickTask, error) {
	return s.step(ctx, companyID, taskID, func(now string) string {
		return map[string]string{"OPEN": "CANCELLED", "PICKING": "PACKED", "SHORT": "PACKED"}[now]
	})
}

func (s *Service) step(ctx context.Context, companyID, taskID int64, next func(string) string) (PickTask, error) {
	var task PickTask
	err := s.repo.WithTask(ctx, companyID, taskID, func(repo Repository, locked PickTask) error {
		task = locked
		status := next(task.Status)
		if status == "" {
			return fmt.Errorf("%w: from %s", ErrInvalidState, task.Status)
		}
		task.Status = status
		return repo.UpdatePickTask(ctx, task)
	})
	if err != nil {
		return PickTask{}, err
	}
	return task, nil
}

// Scan counts what was picked. The task is locked meanwhile, so that two scanners do not lose a count.
func (s *Service) Scan(ctx context.Context, companyID, taskID, actorID int64, barcode, idempotencyKey string, quantity float64) (ScanResult, error) {
	if s == nil || s.repo == nil {
		return ScanResult{}, errors.New("wms: repository is required")
	}
	if companyID == 0 || taskID == 0 || actorID == 0 || barcode == "" || idempotencyKey == "" || !(quantity > 0) {
		return ScanResult{}, ErrInvalidQuantity
	}
	var result ScanResult
	err := s.repo.WithTask(ctx, companyID, taskID, func(repo Repository, task PickTask) error {
		seen, err := repo.HasScan(ctx, companyID, taskID, idempotencyKey)
		if err != nil {
			return err
		}
		if seen {
			result = ScanResult{Task: task, Duplicate: true}
			return nil
		}
		if task.Status != "OPEN" && task.Status != "PICKING" && task.Status != "SHORT" {
			return fmt.Errorf("%w: task is %s", ErrInvalidState, task.Status)
		}
		if task.WaveStatus != "RELEASED" {
			return ErrWaveClosed
		}
		target, err := repo.ResolveBarcode(ctx, companyID, barcode)
		if errors.Is(err, ErrNotFound) {
			return ErrBarcodeUnknown
		}
		if err != nil {
			return err
		}
		if target.ProductID != 0 && target.ProductID != task.ProductID {
			return ErrWrongProduct
		}
		if task.PickedQty+quantity > task.RequestedQty {
			return ErrInvalidQuantity
		}
		scanID, duplicate, err := repo.RecordScan(ctx, companyID, taskID, barcode, quantity, actorID, idempotencyKey)
		if err != nil {
			return err
		}
		if duplicate {
			result = ScanResult{Task: task, Duplicate: true}
			return nil
		}
		task.PickedQty += quantity
		task.Status = "PICKING"
		if task.PickedQty >= task.RequestedQty {
			task.Status = "PICKED"
		}
		result = ScanResult{Task: task, ScanID: scanID, ScannedAt: time.Now().UTC()}
		return repo.UpdatePickTask(ctx, task)
	})
	if err != nil {
		return ScanResult{}, err
	}
	return result, nil
}

// =============================================================================
// Advanced WMS Features (Put-away, Cross-docking, MHE)
// =============================================================================

type Wave struct {
	ID        int64
	CompanyID int64
	Status    string // DRAFT, RELEASED, IN_PROGRESS, COMPLETED
	CreatedAt time.Time
}

type PutAwayTask struct {
	ID        int64
	CompanyID int64
	ProductID int64
	BinID     int64
	Quantity  float64
	Status    string // PENDING, IN_PROGRESS, COMPLETED
}

type CrossDockingPlan struct {
	ID              int64
	CompanyID       int64
	ProductID       int64
	SourceReceiptID int64
	TargetOrderID   int64
	Quantity        float64
	Status          string // PENDING, EXECUTED
}

type MHEEquipment struct {
	ID        int64
	CompanyID int64
	Name      string
	Type      string // FORKLIFT, CONVEYOR, AGV
	Status    string // ACTIVE, MAINTENANCE, OFFLINE
}

func (s *Service) CreatePutAwayTask(ctx context.Context, task PutAwayTask) (PutAwayTask, error) {
	if s == nil || s.repo == nil {
		return PutAwayTask{}, errors.New("wms: repository is required")
	}
	if task.CompanyID == 0 || task.ProductID == 0 || task.BinID == 0 || task.Quantity <= 0 {
		return PutAwayTask{}, ErrInvalidQuantity
	}
	task.Status = "PENDING"
	return s.repo.CreatePutAwayTask(ctx, task)
}

func (s *Service) CreateCrossDockingPlan(ctx context.Context, plan CrossDockingPlan) (CrossDockingPlan, error) {
	if s == nil || s.repo == nil {
		return CrossDockingPlan{}, errors.New("wms: repository is required")
	}
	if plan.CompanyID == 0 || plan.ProductID == 0 || plan.SourceReceiptID == 0 || plan.TargetOrderID == 0 || plan.Quantity <= 0 {
		return CrossDockingPlan{}, ErrInvalidQuantity
	}
	plan.Status = "PENDING"
	return s.repo.CreateCrossDockingPlan(ctx, plan)
}

func (s *Service) CreateMHEEquipment(ctx context.Context, equip MHEEquipment) (MHEEquipment, error) {
	if s == nil || s.repo == nil {
		return MHEEquipment{}, errors.New("wms: repository is required")
	}
	if equip.CompanyID == 0 || equip.Name == "" || equip.Type == "" {
		return MHEEquipment{}, errors.New("wms: invalid mhe equipment data")
	}
	equip.Status = "ACTIVE"
	return s.repo.CreateMHEEquipment(ctx, equip)
}
