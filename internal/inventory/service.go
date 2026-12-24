package inventory

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// RepositoryPort abstracts repository usage for service.
type RepositoryPort interface {
	WithTx(ctx context.Context, fn func(context.Context, TxRepository) error) error
	GetStockCard(ctx context.Context, filter StockCardFilter) ([]StockCardEntry, error)
	GetStockTake(ctx context.Context, id int64) (StockTake, error)
	ListStockTakes(ctx context.Context, companyID int64) ([]StockTake, error)
	UpdateStockTakeStatus(ctx context.Context, update StockTakeStatusUpdate) error
	GetValuation(ctx context.Context, companyID, warehouseID int64) ([]ValuationEntry, error)
	GetReorderAlerts(ctx context.Context, companyID int64) ([]ReorderAlert, error)
	GetStockBalance(ctx context.Context, query StockBalanceQuery) (StockBalanceResult, error)

	// Stock Adjustments
	InsertAdjustment(ctx context.Context, input AdjustmentInsert) (int64, error)
	GetAdjustment(ctx context.Context, id int64) (StockAdjustment, error)
	ListAdjustments(ctx context.Context, companyID int64) ([]StockAdjustment, error)
	InsertAdjustmentLine(ctx context.Context, input AdjustmentLineInsert) error
	GetAdjustmentLines(ctx context.Context, adjustmentID int64) ([]StockAdjustmentLine, error)
	UpdateAdjustmentStatus(ctx context.Context, update AdjustmentStatusUpdate) error

	GetInboundHistory(ctx context.Context, productID int64, warehouseID int64) ([]InboundHistoryRow, error)
}

// AuditPort abstracts audit logging functionality.
type AuditPort interface {
	Record(ctx context.Context, log shared.AuditLog) error
}

// Service coordinates inventory operations.
type Service struct {
	repo           RepositoryPort
	audit          AuditPort
	idempotency    *shared.IdempotencyStore
	allowNeg       bool
	integration    IntegrationHandler
	reorderCreator func(context.Context, ReorderRequest) error
	holds          HoldChecker
}

// SetReorderRequestCreator connects inventory replenishment to the procurement workflow.
func (s *Service) SetReorderRequestCreator(creator func(context.Context, ReorderRequest) error) {
	s.reorderCreator = creator
}

// ServiceConfig groups optional settings.
type ServiceConfig struct {
	AllowNegativeStock bool
}

// NewService builds Service.
func NewService(repo RepositoryPort, audit AuditPort, idem *shared.IdempotencyStore, cfg ServiceConfig, integration IntegrationHandler) *Service {
	return &Service{repo: repo, audit: audit, idempotency: idem, allowNeg: cfg.AllowNegativeStock, integration: integration}
}

// PostInbound posts an inbound movement (e.g. GRN).
func (s *Service) PostInbound(ctx context.Context, input InboundInput) (StockCardEntry, error) {
	if input.WarehouseID == 0 || input.ProductID == 0 {
		return StockCardEntry{}, errors.New("inventory: warehouse and product required")
	}
	if input.Qty <= 0 {
		return StockCardEntry{}, ErrInvalidQuantity
	}
	if input.UnitCost < 0 {
		return StockCardEntry{}, ErrInvalidUnitCost
	}
	if input.RefID != "" {
		if _, err := uuid.Parse(input.RefID); err != nil {
			return StockCardEntry{}, fmt.Errorf("inventory: invalid ref id: %w", err)
		}
	}
	code := input.Code
	if code == "" {
		code = fmt.Sprintf("INV-%d", time.Now().UTC().UnixNano())
		input.Code = code
	}
	key := fmt.Sprintf("%s:%s:%d:%d", TransactionTypeIn, code, input.WarehouseID, input.ProductID)
	var entry StockCardEntry
	err := s.repo.WithTx(ctx, func(ctx context.Context, tx TxRepository) error {
		// Idempotency key inside transaction — rolled back on failure
		if s.idempotency != nil {
			if err := tx.InsertIdempotencyKey(ctx, key, "inventory"); err != nil {
				return err
			}
		}
		trace, err := tx.GetProductTraceability(ctx, input.ProductID)
		if err != nil {
			return err
		}
		if trace.TrackBatch && input.LotNumber == "" {
			return errors.New("inventory: lot number is required for this product")
		}
		if trace.TrackSerial {
			expectedQty := math.Round(input.Qty)
			if len(input.SerialNumbers) == 0 || float64(len(input.SerialNumbers)) != expectedQty {
				return errors.New("inventory: one serial number is required for each received unit")
			}
		}
		if !trace.TrackBatch && input.LotNumber != "" {
			return errors.New("inventory: product does not use lot tracking")
		}
		if !trace.TrackSerial && len(input.SerialNumbers) > 0 {
			return errors.New("inventory: product does not use serial tracking")
		}

		lotID := int64(0)
		if trace.TrackBatch {
			lot, err := tx.UpsertLot(ctx, InventoryLot{ProductID: input.ProductID, WarehouseID: input.WarehouseID, LotNumber: input.LotNumber, ExpiryDate: input.ExpiryDate, QtyOnHand: input.Qty, UnitCost: input.UnitCost})
			if err != nil {
				return err
			}
			lotID = lot.ID
		}
		for _, serial := range input.SerialNumbers {
			if err := tx.CreateSerial(ctx, input.ProductID, input.WarehouseID, lotID, serial); err != nil {
				return err
			}
		}
		params := movementParams{
			Code:        input.Code,
			WarehouseID: input.WarehouseID,
			ProductID:   input.ProductID,
			QtyChange:   input.Qty,
			UnitCost:    input.UnitCost,
			TxType:      TransactionTypeIn,
			Note:        input.Note,
			ActorID:     input.ActorID,
			RefModule:   input.RefModule,
			RefID:       input.RefID,
			LotID:       lotID,
		}
		entry, err = s.postMovementInternal(ctx, tx, params)
		return err
	})
	if err != nil {
		return StockCardEntry{}, err
	}
	if s.audit != nil {
		_ = s.audit.Record(ctx, shared.AuditLog{ActorID: input.ActorID, Action: "inventory:IN", Entity: "inventory_tx", EntityID: fmt.Sprintf("IN:%d", input.ProductID), Meta: map[string]any{"warehouse_id": input.WarehouseID, "product_id": input.ProductID, "qty": input.Qty, "note": input.Note}})
	}
	return entry, err
}

// PostAdjustment posts an adjustment which may be positive or negative.
func (s *Service) PostAdjustment(ctx context.Context, input AdjustmentInput) (StockCardEntry, error) {
	var entry StockCardEntry
	err := s.repo.WithTx(ctx, func(ctx context.Context, tx TxRepository) error {
		var err error
		entry, err = s.postAdjustmentInternal(ctx, tx, input)
		return err
	})
	if err != nil {
		return StockCardEntry{}, err
	}
	s.RecordAdjustmentAudit(ctx, input)
	return entry, nil
}

// RecordAdjustmentAudit records a committed stock adjustment in the same shape
// as the other inventory_tx movement audits. PostAdjustment and PostStockTake
// call it after their own commit; a caller of PostAdjustmentTx or
// PostAdjustmentsTx owns the transaction and calls it for every input once
// that transaction has committed.
func (s *Service) RecordAdjustmentAudit(ctx context.Context, input AdjustmentInput) {
	if s.audit == nil {
		return
	}
	_ = s.audit.Record(ctx, shared.AuditLog{
		ActorID:  input.ActorID,
		Action:   fmt.Sprintf("inventory:%s", TransactionTypeAdjust),
		Entity:   "inventory_tx",
		EntityID: fmt.Sprintf("%s:%d", TransactionTypeAdjust, input.ProductID),
		Meta: map[string]any{
			"warehouse_id": input.WarehouseID,
			"product_id":   input.ProductID,
			"qty":          input.Qty,
			"note":         input.Note,
		},
	})
}

// PostAdjustmentTx applies an adjustment using a caller-owned transaction.
// It is used when an operational state transition and its stock movement must
// commit or roll back together. See PostAdjustmentsTx; it records no audit.
func (s *Service) PostAdjustmentTx(ctx context.Context, dbtx pgx.Tx, input AdjustmentInput) (StockCardEntry, error) {
	entries, err := s.PostAdjustmentsTx(ctx, dbtx, []AdjustmentInput{input})
	if err != nil {
		return StockCardEntry{}, err
	}
	return entries[0], nil
}

// PostAdjustmentsTx applies several adjustments using a caller-owned
// transaction. It sorts the inputs by (warehouse_id, product_id), posts every
// stock movement first and only then hands each movement to the GL hook, so
// the transaction takes all its balance-row locks before the journal period
// row lock (PostJournalInTx locks the period FOR UPDATE; a balance lock taken
// after it could wait on a writer that holds the balance and waits for the
// period). The GL hook is the integration's HandleInventoryAdjustmentPostedTx
// on dbtx when it implements TransactionalIntegrationHandler, so stock and GL
// commit or roll back with the caller; otherwise the plain hook. Inputs with
// SkipIntegration reach neither hook. Entries are returned in sorted order.
// No audit is recorded: the caller calls RecordAdjustmentAudit after commit.
func (s *Service) PostAdjustmentsTx(ctx context.Context, dbtx pgx.Tx, inputs []AdjustmentInput) ([]StockCardEntry, error) {
	r, ok := s.repo.(interface{ TransactionRepository(pgx.Tx) TxRepository })
	if !ok {
		return nil, errors.New("inventory: transactional repository is required")
	}
	tx := r.TransactionRepository(dbtx)
	sorted := make([]AdjustmentInput, len(inputs))
	copy(sorted, inputs)
	sort.SliceStable(sorted, func(i, j int) bool {
		if sorted[i].WarehouseID != sorted[j].WarehouseID {
			return sorted[i].WarehouseID < sorted[j].WarehouseID
		}
		return sorted[i].ProductID < sorted[j].ProductID
	})

	entries := make([]StockCardEntry, 0, len(sorted))
	for _, input := range sorted {
		entry, err := s.postAdjustmentMovement(ctx, tx, input)
		if err != nil {
			return nil, err
		}
		entries = append(entries, entry)
	}
	for i, input := range sorted {
		if s.integration != nil && !input.SkipIntegration {
			evt := adjustmentPostedEvent(input, entries[i])
			if txHandler, ok := s.integration.(TransactionalIntegrationHandler); ok {
				if err := txHandler.HandleInventoryAdjustmentPostedTx(ctx, dbtx, evt); err != nil {
					return nil, err
				}
			} else if err := s.integration.HandleInventoryAdjustmentPosted(ctx, evt); err != nil {
				return nil, err
			}
		}
	}
	return entries, nil
}

// postAdjustmentInternal posts one movement and its GL hook through the plain
// IntegrationHandler, for the entry points that own their transaction
// (PostAdjustment, PostStockTake, PostAdjustmentDocument).
func (s *Service) postAdjustmentInternal(ctx context.Context, tx TxRepository, input AdjustmentInput) (StockCardEntry, error) {
	entry, err := s.postAdjustmentMovement(ctx, tx, input)
	if err != nil {
		return StockCardEntry{}, err
	}
	if s.integration != nil && !input.SkipIntegration {
		if err := s.integration.HandleInventoryAdjustmentPosted(ctx, adjustmentPostedEvent(input, entry)); err != nil {
			return StockCardEntry{}, err
		}
	}
	return entry, nil
}

// postAdjustmentMovement validates and posts the stock movement of one
// adjustment, without any GL hook. A negative input consults the hold checker
// (see holds.go) unless SkipHoldCheck is set; the check runs inside tx.
func (s *Service) postAdjustmentMovement(ctx context.Context, tx TxRepository, input AdjustmentInput) (StockCardEntry, error) {
	if input.WarehouseID == 0 || input.ProductID == 0 {
		return StockCardEntry{}, errors.New("inventory: warehouse and product required")
	}
	if math.Abs(input.Qty) < 1e-9 {
		return StockCardEntry{}, ErrInvalidQuantity
	}
	if input.Qty > 0 && input.UnitCost < 0 {
		return StockCardEntry{}, ErrInvalidUnitCost
	}
	if input.Qty < 0 && s.holds != nil && !input.SkipHoldCheck {
		var pgxTx pgx.Tx
		if p, ok := tx.(interface{ PGXTx() pgx.Tx }); ok {
			pgxTx = p.PGXTx()
		}
		if err := s.checkHold(ctx, pgxTx, input); err != nil {
			return StockCardEntry{}, err
		}
	}
	params := movementParams{
		Code:        input.Code,
		WarehouseID: input.WarehouseID,
		ProductID:   input.ProductID,
		QtyChange:   input.Qty,
		UnitCost:    input.UnitCost,
		TxType:      TransactionTypeAdjust,
		Note:        input.Note,
		ActorID:     input.ActorID,
		RefModule:   input.RefModule,
		RefID:       input.RefID,
	}
	return s.postMovementInternal(ctx, tx, params)
}

func adjustmentPostedEvent(input AdjustmentInput, entry StockCardEntry) AdjustmentPostedEvent {
	return AdjustmentPostedEvent{
		Code:        entry.TxCode,
		WarehouseID: input.WarehouseID,
		ProductID:   input.ProductID,
		Qty:         input.Qty,
		UnitCost:    entry.UnitCost,
		PostedAt:    entry.PostedAt,
		RefModule:   input.RefModule,
		RefID:       input.RefID,
		ActorID:     input.ActorID,
	}
}

// PostTransfer moves stock between warehouses using OUT + IN.
func (s *Service) PostTransfer(ctx context.Context, input TransferInput) (StockCardEntry, StockCardEntry, error) {
	return s.postTransfer(ctx, nil, input)
}

// PostTransferTx posts both legs using a caller-owned transaction.
func (s *Service) PostTransferTx(ctx context.Context, dbtx pgx.Tx, input TransferInput) (StockCardEntry, StockCardEntry, error) {
	r, ok := s.repo.(interface{ TransactionRepository(pgx.Tx) TxRepository })
	if !ok {
		return StockCardEntry{}, StockCardEntry{}, errors.New("inventory: transactional repository is required")
	}
	return s.postTransfer(ctx, r.TransactionRepository(dbtx), input)
}

func (s *Service) postTransfer(ctx context.Context, tx TxRepository, input TransferInput) (StockCardEntry, StockCardEntry, error) {
	if input.SrcWarehouse == 0 || input.DstWarehouse == 0 || input.ProductID == 0 {
		return StockCardEntry{}, StockCardEntry{}, errors.New("inventory: warehouse and product required")
	}
	if input.SrcWarehouse == input.DstWarehouse {
		return StockCardEntry{}, StockCardEntry{}, errors.New("inventory: source and destination warehouse must differ")
	}
	if input.Qty <= 0 {
		return StockCardEntry{}, StockCardEntry{}, ErrInvalidQuantity
	}
	if input.UnitCost < 0 {
		return StockCardEntry{}, StockCardEntry{}, ErrInvalidUnitCost
	}
	outParams := movementParams{
		Code:        fmt.Sprintf("%s-OUT", baseCode(input.Code)),
		WarehouseID: input.SrcWarehouse,
		ProductID:   input.ProductID,
		QtyChange:   -input.Qty,
		UnitCost:    input.UnitCost,
		TxType:      TransactionTypeTransfer,
		Note:        fmt.Sprintf("Transfer to %d: %s", input.DstWarehouse, input.Note),
		ActorID:     input.ActorID,
		RefModule:   input.RefModule,
		RefID:       input.RefID,
	}
	inParams := movementParams{
		Code:        fmt.Sprintf("%s-IN", baseCode(input.Code)),
		WarehouseID: input.DstWarehouse,
		ProductID:   input.ProductID,
		QtyChange:   input.Qty,
		UnitCost:    input.UnitCost,
		TxType:      TransactionTypeTransfer,
		Note:        fmt.Sprintf("Transfer from %d: %s", input.SrcWarehouse, input.Note),
		ActorID:     input.ActorID,
		RefModule:   input.RefModule,
		RefID:       input.RefID,
	}
	var outCard StockCardEntry
	var err error
	if tx != nil {
		outCard, err = s.postMovementInternal(ctx, tx, outParams)
	} else {
		outCard, err = s.postMovement(ctx, outParams)
	}
	if err != nil {
		return StockCardEntry{}, StockCardEntry{}, err
	}
	var inCard StockCardEntry
	if tx != nil {
		inCard, err = s.postMovementInternal(ctx, tx, inParams)
	} else {
		inCard, err = s.postMovement(ctx, inParams)
	}
	if err != nil {
		return StockCardEntry{}, StockCardEntry{}, err
	}
	return outCard, inCard, nil
}

// CheckAvailability returns the available quantity of a product in a warehouse.
func (s *Service) CheckAvailability(ctx context.Context, warehouseID, productID int64) (float64, error) {
	bal, err := s.repo.GetStockBalance(ctx, StockBalanceQuery{
		WarehouseID: warehouseID,
		ProductID:   productID,
	})
	if err != nil {
		// If not found, availability is 0.
		if err.Error() == "no rows in result set" || err.Error() == "record not found" {
			return 0, nil
		}
		// Also handle pgx.ErrNoRows in higher layers, but here we can just return 0 to be safe
		// for testing
		return 0, nil
	}

	return bal.Qty, nil
}

// GetStockCard lists stock card entries.
func (s *Service) GetStockCard(ctx context.Context, filter StockCardFilter) ([]StockCardEntry, error) {
	if filter.WarehouseID == 0 || filter.ProductID == 0 {
		return nil, errors.New("inventory: warehouse and product required")
	}
	return s.repo.GetStockCard(ctx, filter)
}

type movementParams struct {
	Code        string
	WarehouseID int64
	ProductID   int64
	QtyChange   float64
	UnitCost    float64
	TxType      TransactionType
	Note        string
	ActorID     int64
	RefModule   string
	RefID       string
	LotID       int64
}

func (s *Service) postMovementInternal(ctx context.Context, tx TxRepository, params movementParams) (StockCardEntry, error) {
	balance, err := tx.GetBalanceForUpdate(ctx, params.WarehouseID, params.ProductID)
	if err != nil && !errors.Is(err, ErrBalanceNotFound) {
		return StockCardEntry{}, err
	}
	if errors.Is(err, ErrBalanceNotFound) {
		balance = Balance{WarehouseID: params.WarehouseID, ProductID: params.ProductID}
	}

	qtyChange := params.QtyChange
	newQty := balance.Qty + qtyChange

	if !s.allowNeg && newQty < -0.0001 {
		return StockCardEntry{}, ErrNegativeStock
	}

	var unitCost float64
	var newAvg float64
	if qtyChange > 0 {
		unitCost = params.UnitCost
		totalCost := balance.Qty*balance.AvgCost + qtyChange*unitCost
		if newQty != 0 {
			newAvg = totalCost / newQty
		}
	} else {
		unitCost = balance.AvgCost
		if math.Abs(newQty) < 0.0001 {
			newQty = 0
		}
		if newQty <= 0 {
			newAvg = 0
		} else {
			newAvg = balance.AvgCost
		}
	}

	now := time.Now().UTC()
	code := params.Code
	if code == "" {
		code = fmt.Sprintf("INV-%d", now.UnixNano())
	}

	txHeader := Transaction{
		Code:        code,
		Type:        params.TxType,
		WarehouseID: params.WarehouseID,
		RefModule:   params.RefModule,
		RefID:       params.RefID,
		Note:        params.Note,
		PostedAt:    now,
		CreatedBy:   params.ActorID,
	}
	txID, err := tx.InsertTransaction(ctx, txHeader)
	if err != nil {
		return StockCardEntry{}, err
	}

	line := TransactionLine{
		TransactionID: txID,
		ProductID:     params.ProductID,
		Qty:           qtyChange,
		UnitCost:      unitCost,
		LotID:         params.LotID,
	}
	if qtyChange < 0 {
		line.SrcWarehouseID = params.WarehouseID
	} else {
		line.DstWarehouseID = params.WarehouseID
	}

	if err := tx.InsertTransactionLines(ctx, txID, []TransactionLine{line}); err != nil {
		return StockCardEntry{}, err
	}

	balance.Qty = newQty
	balance.AvgCost = newAvg
	if err := tx.UpsertBalance(ctx, balance); err != nil {
		return StockCardEntry{}, err
	}

	card := StockCardEntry{
		TxCode:      code,
		TxType:      params.TxType,
		PostedAt:    now,
		QtyIn:       math.Max(qtyChange, 0),
		QtyOut:      math.Max(-qtyChange, 0),
		BalanceQty:  newQty,
		UnitCost:    unitCost,
		BalanceCost: newAvg,
		Note:        params.Note,
	}

	if err := tx.InsertCardEntry(ctx, card, params.WarehouseID, params.ProductID, txID); err != nil {
		return StockCardEntry{}, err
	}

	return card, nil
}

func (s *Service) postMovement(ctx context.Context, params movementParams) (StockCardEntry, error) {
	if params.QtyChange == 0 {
		return StockCardEntry{}, ErrInvalidQuantity
	}
	if params.WarehouseID == 0 || params.ProductID == 0 {
		return StockCardEntry{}, errors.New("inventory: warehouse and product required")
	}
	now := time.Now().UTC()
	code := params.Code
	if code == "" {
		code = fmt.Sprintf("INV-%d", now.UnixNano())
	}
	if params.RefID != "" {
		if _, err := uuid.Parse(params.RefID); err != nil {
			return StockCardEntry{}, fmt.Errorf("inventory: invalid ref id: %w", err)
		}
	}
	var card StockCardEntry
	key := fmt.Sprintf("%s:%s:%d:%d", params.TxType, code, params.WarehouseID, params.ProductID)
	insertedKey := false
	if s.idempotency != nil {
		if err := s.idempotency.CheckAndInsert(ctx, key, "inventory"); err != nil {
			return StockCardEntry{}, err
		}
		insertedKey = true
	}

	err := s.repo.WithTx(ctx, func(ctx context.Context, tx TxRepository) error {
		var err error
		card, err = s.postMovementInternal(ctx, tx, params)
		return err
	})
	if err != nil {
		if insertedKey {
			_ = s.idempotency.Delete(ctx, key)
		}
		return StockCardEntry{}, err
	}
	if s.audit != nil {
		_ = s.audit.Record(ctx, shared.AuditLog{
			ActorID:  params.ActorID,
			Action:   fmt.Sprintf("inventory:%s", params.TxType),
			Entity:   "inventory_tx",
			EntityID: fmt.Sprintf("%s:%d", params.TxType, params.ProductID),
			Meta: map[string]any{
				"warehouse_id": params.WarehouseID,
				"product_id":   params.ProductID,
				"qty":          params.QtyChange,
				"note":         params.Note,
			},
		})
	}
	return card, nil
}

// CreateStockTake starts a new stock take session.
func (s *Service) CreateStockTake(ctx context.Context, input CreateStockTakeInput) (int64, error) {
	if input.WarehouseID == 0 {
		return 0, errors.New("inventory: warehouse required for stock take")
	}
	now := time.Now().UTC()
	number := fmt.Sprintf("ST-%d", now.UnixNano())

	var id int64
	err := s.repo.WithTx(ctx, func(ctx context.Context, tx TxRepository) error {
		var err error
		id, err = tx.InsertStockTake(ctx, StockTakeInsert{
			Number:      number,
			WarehouseID: input.WarehouseID,
			Status:      StockTakeStatusDraft,
			Note:        input.Note,
			TakenAt:     input.TakenAt,
			CreatedBy:   input.CreatedBy,
		})
		return err
	})
	return id, err
}

// AddStockTakeLine adds a count entry to a session.
func (s *Service) AddStockTakeLine(ctx context.Context, input AddStockTakeLineInput) error {
	st, err := s.repo.GetStockTake(ctx, input.StockTakeID)
	if err != nil {
		return err
	}
	if st.Status != StockTakeStatusDraft {
		return errors.New("inventory: cannot add lines to non-draft stock take")
	}

	return s.repo.WithTx(ctx, func(ctx context.Context, tx TxRepository) error {
		// Get current system balance
		bal, err := tx.GetBalanceForUpdate(ctx, st.WarehouseID, input.ProductID)
		if err != nil && !errors.Is(err, ErrBalanceNotFound) {
			return err
		}
		systemQty := 0.0
		if err == nil {
			systemQty = bal.Qty
		}

		return tx.InsertStockTakeLine(ctx, StockTakeLineInsert{
			StockTakeID: input.StockTakeID,
			ProductID:   input.ProductID,
			SystemQty:   systemQty,
			PhysicalQty: input.PhysicalQty,
			Note:        input.Note,
		})
	})
}

// PostStockTake finalizes session and posts adjustments.
func (s *Service) PostStockTake(ctx context.Context, id int64, postedBy int64) error {
	var posted []AdjustmentInput
	err := s.repo.WithTx(ctx, func(ctx context.Context, tx TxRepository) error {
		posted = posted[:0]
		st, err := tx.GetStockTake(ctx, id)
		if err != nil {
			return err
		}
		if st.Status != StockTakeStatusDraft {
			return errors.New("inventory: only draft stock takes can be posted")
		}

		// 1. Post adjustments for each variance
		for _, line := range st.Lines {
			if math.Abs(line.VarianceQty) < 1e-9 {
				continue
			}
			adjInput := AdjustmentInput{
				Code:        st.Number,
				WarehouseID: st.WarehouseID,
				ProductID:   line.ProductID,
				Qty:         line.VarianceQty,
				Note:        fmt.Sprintf("Stock Take adjustment: %s", st.Number),
				ActorID:     postedBy,
				RefModule:   "STOCK_TAKE",
				RefID:       st.UUID,
				// A stock take records what is physically there; a hold
				// must not block it.
				SkipHoldCheck: true,
			}

			if _, err := s.postAdjustmentInternal(ctx, tx, adjInput); err != nil {
				return fmt.Errorf("failed to post adjustment for product %d: %w", line.ProductID, err)
			}
			posted = append(posted, adjInput)
		}

		// 2. Update status
		return tx.UpdateStockTakeStatus(ctx, StockTakeStatusUpdate{
			ID:       id,
			Status:   StockTakeStatusPosted,
			PostedBy: postedBy,
			PostedAt: time.Now().UTC(),
		})
	})
	if err != nil {
		return err
	}
	// 3. Audit the committed adjustments.
	for _, adj := range posted {
		s.RecordAdjustmentAudit(ctx, adj)
	}
	return nil
}

func (s *Service) GetValuation(ctx context.Context, companyID, warehouseID int64) ([]ValuationEntry, error) {
	return s.repo.GetValuation(ctx, companyID, warehouseID)
}

func (s *Service) GetReorderAlerts(ctx context.Context, companyID int64) ([]ReorderAlert, error) {
	return s.repo.GetReorderAlerts(ctx, companyID)
}

// CreateReorderRequests creates draft purchase requests grouped by preferred supplier.
// Approval remains required before a purchase order can be issued.
func (s *Service) CreateReorderRequests(ctx context.Context, companyID, actorID int64) (int, error) {
	if actorID <= 0 {
		return 0, errors.New("inventory: authenticated user required")
	}
	if s.reorderCreator == nil {
		return 0, errors.New("inventory: procurement replenishment is not configured")
	}
	alerts, err := s.repo.GetReorderAlerts(ctx, companyID)
	if err != nil {
		return 0, err
	}
	grouped := make(map[int64]*ReorderRequest)
	for _, alert := range alerts {
		if alert.PreferredSupplierID <= 0 {
			continue
		}
		target := alert.ReorderTarget
		if target <= alert.MinStock {
			target = alert.MinStock
		}
		qty := target - alert.CurrentQty
		if qty <= 0 {
			continue
		}
		request := grouped[alert.PreferredSupplierID]
		if request == nil {
			request = &ReorderRequest{CompanyID: companyID, SupplierID: alert.PreferredSupplierID, RequestedBy: actorID, Note: "Automatically created from inventory reorder alerts"}
			grouped[alert.PreferredSupplierID] = request
		}
		request.Lines = append(request.Lines, ReorderRequestLine{ProductID: alert.ProductID, Qty: qty, Note: fmt.Sprintf("Replenish %s for %s", alert.SKU, alert.WarehouseName)})
	}
	created := 0
	if err := s.repo.WithTx(ctx, func(ctx context.Context, tx TxRepository) error {
		for _, request := range grouped {
			if err := s.reorderCreator(ctx, *request); err != nil {
				return fmt.Errorf("failed to create reorder request for supplier %d: %w", request.SupplierID, err)
			}
			created++
		}
		return nil
	}); err != nil {
		return 0, err
	}
	return created, nil
}

func (s *Service) GetStockTake(ctx context.Context, id int64) (StockTake, error) {
	return s.repo.GetStockTake(ctx, id)
}

// --- Stock Adjustments ---

type CreateAdjustmentInput struct {
	WarehouseID  int64     `json:"warehouse_id"`
	AdjustmentAt time.Time `json:"adjustment_at"`
	Note         string    `json:"note"`
}

func (s *Service) CreateAdjustment(ctx context.Context, input CreateAdjustmentInput, userID int64) (int64, error) {
	number := fmt.Sprintf("ADJ/%s/%d", input.AdjustmentAt.Format("200601"), time.Now().UnixNano()%1000)

	arg := AdjustmentInsert{
		Number:       number,
		WarehouseID:  input.WarehouseID,
		Status:       StockAdjustmentStatusDraft,
		Note:         input.Note,
		AdjustmentAt: input.AdjustmentAt,
		CreatedBy:    userID,
	}

	return s.repo.InsertAdjustment(ctx, arg)
}

func (s *Service) ListAdjustments(ctx context.Context, companyID int64) ([]StockAdjustment, error) {
	return s.repo.ListAdjustments(ctx, companyID)
}

func (s *Service) GetAdjustment(ctx context.Context, id int64) (StockAdjustment, error) {
	return s.repo.GetAdjustment(ctx, id)
}

type AddAdjustmentLineInput struct {
	ProductID int64   `json:"product_id"`
	Qty       float64 `json:"qty"`
	Note      string  `json:"note"`
}

func (s *Service) AddAdjustmentLine(ctx context.Context, adjustmentID int64, input AddAdjustmentLineInput) error {
	adj, err := s.repo.GetAdjustment(ctx, adjustmentID)
	if err != nil {
		return err
	}
	if adj.Status != StockAdjustmentStatusDraft {
		return errors.New("cannot add lines to non-draft adjustment")
	}

	arg := AdjustmentLineInsert{
		AdjustmentID: adjustmentID,
		ProductID:    input.ProductID,
		Qty:          input.Qty,
		Note:         input.Note,
	}

	return s.repo.InsertAdjustmentLine(ctx, arg)
}

func (s *Service) PostAdjustmentDocument(ctx context.Context, id int64, userID int64) error {
	return s.repo.WithTx(ctx, func(ctx context.Context, tx TxRepository) error {
		adj, err := tx.GetAdjustment(ctx, id)
		if err != nil {
			return err
		}
		if adj.Status != StockAdjustmentStatusDraft {
			return errors.New("only draft adjustments can be posted")
		}

		lines, err := tx.GetAdjustmentLines(ctx, id)
		if err != nil {
			return err
		}

		// Execute movement via internal postAdjustmentInternal for each line
		for _, l := range lines {
			_, err = s.postAdjustmentInternal(ctx, tx, AdjustmentInput{
				Code:        adj.Number,
				WarehouseID: adj.WarehouseID,
				ProductID:   l.ProductID,
				Qty:         l.Qty,
				Note:        l.Note,
				ActorID:     userID,
			})
			if err != nil {
				return err
			}
		}

		// Update status
		return tx.UpdateAdjustmentStatus(ctx, AdjustmentStatusUpdate{
			ID:       id,
			Status:   StockAdjustmentStatusPosted,
			PostedBy: userID,
			PostedAt: time.Now(),
		})
	})
}

func baseCode(code string) string {
	if code != "" {
		return code
	}
	return fmt.Sprintf("TRF-%d", time.Now().UnixNano())
}

func (s *Service) GetFIFOValuation(ctx context.Context, companyID, warehouseID int64) ([]ValuationEntry, error) {
	// 1. Get current balances
	entries, err := s.repo.GetValuation(ctx, companyID, warehouseID)
	if err != nil {
		return nil, err
	}

	var results []ValuationEntry
	for _, entry := range entries {
		if entry.Qty <= 0 {
			results = append(results, entry)
			continue
		}

		// 2. Fetch inbound history for this product
		history, err := s.repo.GetInboundHistory(ctx, entry.ProductID, warehouseID)
		if err != nil {
			results = append(results, entry) // Fallback to avg
			continue
		}

		// 3. Calculate FIFO value
		remainingQty := entry.Qty
		totalValue := 0.0

		for _, h := range history {
			qty := h.Qty
			cost := h.UnitCost

			if remainingQty <= qty {
				totalValue += remainingQty * cost
				remainingQty = 0
				break
			} else {
				totalValue += qty * cost
				remainingQty -= qty
			}
		}

		// If there's still remaining qty (e.g. history missing or qty was adjusted without cost), use Avg for the rest
		if remainingQty > 0 {
			totalValue += remainingQty * entry.AvgCost
		}

		entry.TotalValue = totalValue
		if entry.Qty != 0 {
			entry.AvgCost = totalValue / entry.Qty // This is now effective FIFO unit cost for the report
		}
		results = append(results, entry)
	}

	return results, nil
}
