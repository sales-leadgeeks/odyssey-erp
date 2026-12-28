package inventory

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// RepositoryPort abstracts repository usage for service.
type RepositoryPort interface {
	WithTx(ctx context.Context, fn func(context.Context, TxRepository) error) error
	GetStockCard(ctx context.Context, filter StockCardFilter) ([]StockCardEntry, error)
	GetStockTake(ctx context.Context, companyID, id int64) (StockTake, error)
	ListStockTakes(ctx context.Context, companyID int64) ([]StockTake, error)
	GetValuation(ctx context.Context, companyID, warehouseID int64) ([]ValuationEntry, error)
	GetReorderAlerts(ctx context.Context, companyID int64) ([]ReorderAlert, error)
	GetStockBalance(ctx context.Context, query StockBalanceQuery) (StockBalanceResult, error)

	// Stock Adjustments
	InsertAdjustment(ctx context.Context, input AdjustmentInsert) (int64, error)
	GetAdjustment(ctx context.Context, companyID, id int64) (StockAdjustment, error)
	ListAdjustments(ctx context.Context, companyID int64) ([]StockAdjustment, error)
	InsertAdjustmentLine(ctx context.Context, input AdjustmentLineInsert) error
	GetAdjustmentLines(ctx context.Context, adjustmentID int64) ([]StockAdjustmentLine, error)

	GetInboundHistory(ctx context.Context, productID int64, warehouseID int64) ([]InboundHistoryRow, error)

	// NextNumber returns the next number of a document series.
	NextNumber(ctx context.Context, series shared.DocumentSeries) (string, error)
}

// AuditPort abstracts audit logging functionality.
type AuditPort interface {
	Record(ctx context.Context, log shared.AuditLog) error
}

// Service coordinates inventory operations.
type Service struct {
	repo        RepositoryPort
	audit       AuditPort
	idempotency *shared.IdempotencyStore
	allowNeg    bool
	integration IntegrationHandler
	holds       HoldChecker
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
	var entries []StockCardEntry
	err := s.repo.WithTx(ctx, func(ctx context.Context, tx TxRepository) error {
		var err error
		entries, err = s.postInbounds(ctx, tx, []InboundInput{input})
		return err
	})
	if err != nil {
		return StockCardEntry{}, err
	}
	s.RecordInboundAudit(ctx, input)
	return entries[0], nil
}

// PostInboundsTx posts the lines of one receipt on the caller's transaction,
// in (warehouse, product) order so that receipts never wait for each other in
// a circle. The caller records the audit with RecordInboundAudit once it has
// committed.
func (s *Service) PostInboundsTx(ctx context.Context, dbtx pgx.Tx, inputs []InboundInput) ([]StockCardEntry, error) {
	tx, err := s.onTx(dbtx)
	if err != nil {
		return nil, err
	}
	return s.postInbounds(ctx, tx, inputs)
}

// RecordInboundAudit records a committed receipt line.
func (s *Service) RecordInboundAudit(ctx context.Context, input InboundInput) {
	s.recordMovement(ctx, TransactionTypeIn, input.ActorID, input.WarehouseID, input.ProductID, input.Qty, input.Note)
}

func (s *Service) recordMovement(ctx context.Context, kind TransactionType, actorID, warehouseID, productID int64, qty float64, note string) {
	if s.audit == nil {
		return
	}
	_ = s.audit.Record(ctx, shared.AuditLog{
		ActorID:  actorID,
		Action:   fmt.Sprintf("inventory:%s", kind),
		Entity:   "inventory_tx",
		EntityID: fmt.Sprintf("%s:%d", kind, productID),
		Meta:     map[string]any{"warehouse_id": warehouseID, "product_id": productID, "qty": qty, "note": note},
	})
}

func (s *Service) onTx(dbtx pgx.Tx) (TxRepository, error) {
	r, ok := s.repo.(interface{ TransactionRepository(pgx.Tx) TxRepository })
	if !ok {
		return nil, errors.New("inventory: transactional repository is required")
	}
	return r.TransactionRepository(dbtx), nil
}

func (s *Service) postInbounds(ctx context.Context, tx TxRepository, inputs []InboundInput) ([]StockCardEntry, error) {
	sorted := slices.Clone(inputs)
	slices.SortStableFunc(sorted, func(a, b InboundInput) int {
		return cmp.Or(cmp.Compare(a.WarehouseID, b.WarehouseID), cmp.Compare(a.ProductID, b.ProductID))
	})
	entries := make([]StockCardEntry, 0, len(sorted))
	for _, input := range sorted {
		entry, err := s.postInbound(ctx, tx, input)
		if err != nil {
			return nil, err
		}
		entries = append(entries, entry)
	}
	return entries, nil
}

func (s *Service) postInbound(ctx context.Context, tx TxRepository, input InboundInput) (StockCardEntry, error) {
	if input.WarehouseID == 0 || input.ProductID == 0 {
		return StockCardEntry{}, errors.New("inventory: warehouse and product required")
	}
	if input.Qty <= 0 {
		return StockCardEntry{}, ErrInvalidQuantity
	}
	if input.UnitCost < 0 {
		return StockCardEntry{}, ErrInvalidUnitCost
	}
	if input.Code == "" {
		input.Code = fmt.Sprintf("INV-%d", time.Now().UnixNano())
	}
	// Part of the transaction, so a failure gives the key back.
	if s.idempotency != nil {
		if err := tx.InsertIdempotencyKey(ctx, fmt.Sprintf("%s:%s:%d:%d", TransactionTypeIn, input.Code, input.WarehouseID, input.ProductID), "inventory"); err != nil {
			return StockCardEntry{}, err
		}
	}
	trace, err := tx.GetProductTraceability(ctx, input.ProductID)
	if err != nil {
		return StockCardEntry{}, err
	}
	if trace.TrackBatch && input.LotNumber == "" {
		return StockCardEntry{}, errors.New("inventory: lot number is required for this product")
	}
	if trace.TrackSerial && (len(input.SerialNumbers) == 0 || float64(len(input.SerialNumbers)) != math.Round(input.Qty)) {
		return StockCardEntry{}, errors.New("inventory: one serial number is required for each received unit")
	}
	if !trace.TrackBatch && input.LotNumber != "" {
		return StockCardEntry{}, errors.New("inventory: product does not use lot tracking")
	}
	if !trace.TrackSerial && len(input.SerialNumbers) > 0 {
		return StockCardEntry{}, errors.New("inventory: product does not use serial tracking")
	}

	// The balance is locked before the lot, as in every other movement.
	balance, err := tx.GetBalanceForUpdate(ctx, input.WarehouseID, input.ProductID)
	if err != nil {
		return StockCardEntry{}, err
	}
	entry, err := s.postMovement(ctx, tx, balance, movementParams{
		Code: input.Code, WarehouseID: input.WarehouseID, ProductID: input.ProductID,
		QtyChange: input.Qty, UnitCost: input.UnitCost, Value: input.Value, TxType: TransactionTypeIn, Note: input.Note,
		ActorID: input.ActorID, RefModule: input.RefModule, RefID: input.RefID, at: input.at,
		lots: arriving(input.LotNumber, input.ExpiryDate, input.Qty, input.UnitCost),
	})
	if err != nil {
		return StockCardEntry{}, err
	}
	for _, serial := range input.SerialNumbers {
		if err := tx.ReceiveSerial(ctx, input.ProductID, input.WarehouseID, input.LotNumber, serial); err != nil {
			return StockCardEntry{}, err
		}
	}
	return entry, nil
}

// PostAdjustment posts an adjustment which may be positive or negative.
func (s *Service) PostAdjustment(ctx context.Context, input AdjustmentInput) (StockCardEntry, error) {
	entries, err := s.PostAdjustments(ctx, []AdjustmentInput{input})
	if err != nil {
		return StockCardEntry{}, err
	}
	return entries[0], nil
}

// PostAdjustments posts several adjustments, all or none. Entries are returned
// in (warehouse, product) order.
func (s *Service) PostAdjustments(ctx context.Context, inputs []AdjustmentInput) ([]StockCardEntry, error) {
	var entries []StockCardEntry
	err := s.repo.WithTx(ctx, func(ctx context.Context, tx TxRepository) error {
		var err error
		entries, err = s.postAdjustments(ctx, tx, inputs)
		return err
	})
	if err != nil {
		return nil, err
	}
	for _, input := range inputs {
		s.RecordAdjustmentAudit(ctx, input)
	}
	return entries, nil
}

// StockKey names the stock of a product in a warehouse.
type StockKey struct{ WarehouseID, ProductID int64 }

// LockStockTx locks balances in (warehouse, product) order for a caller that
// then posts them in another order.
func (s *Service) LockStockTx(ctx context.Context, dbtx pgx.Tx, keys []StockKey) error {
	tx, err := s.onTx(dbtx)
	if err != nil {
		return err
	}
	sorted := slices.Clone(keys)
	slices.SortFunc(sorted, func(a, b StockKey) int {
		return cmp.Or(cmp.Compare(a.WarehouseID, b.WarehouseID), cmp.Compare(a.ProductID, b.ProductID))
	})
	for _, key := range sorted {
		if _, err := tx.GetBalanceForUpdate(ctx, key.WarehouseID, key.ProductID); err != nil {
			return err
		}
	}
	return nil
}

// RecordAdjustmentAudit records a committed stock adjustment. The entry points
// that own their transaction call it themselves; a caller of PostAdjustmentTx
// or PostAdjustmentsTx calls it for every input once its transaction has
// committed.
func (s *Service) RecordAdjustmentAudit(ctx context.Context, input AdjustmentInput) {
	s.recordMovement(ctx, TransactionTypeAdjust, input.ActorID, input.WarehouseID, input.ProductID, input.Qty, input.Note)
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
// transaction. Entries are returned in (warehouse, product) order. No audit is
// recorded: the caller calls RecordAdjustmentAudit after commit.
func (s *Service) PostAdjustmentsTx(ctx context.Context, dbtx pgx.Tx, inputs []AdjustmentInput) ([]StockCardEntry, error) {
	tx, err := s.onTx(dbtx)
	if err != nil {
		return nil, err
	}
	return s.postAdjustments(ctx, tx, inputs)
}

// postAdjustments sorts the inputs by (warehouse, product), posts every stock
// movement first and only then hands each to the ledger, so the transaction
// takes all its balance locks before the lock on the period row
// (PostJournalInTx locks the period FOR UPDATE; a balance lock taken after it
// could wait for a writer that holds the balance and waits for the period).
// Within a product, goods that take over the cost of the stock come first,
// before the same document takes that stock away. Inputs with SkipIntegration
// do not reach the ledger.
func (s *Service) postAdjustments(ctx context.Context, tx TxRepository, inputs []AdjustmentInput) ([]StockCardEntry, error) {
	takesCost := func(in AdjustmentInput) int {
		if in.Qty > 0 && in.CostFromStock && in.UnitCost == 0 {
			return 0
		}
		return 1
	}
	sorted := slices.Clone(inputs)
	slices.SortStableFunc(sorted, func(a, b AdjustmentInput) int {
		return cmp.Or(cmp.Compare(a.WarehouseID, b.WarehouseID), cmp.Compare(a.ProductID, b.ProductID), cmp.Compare(takesCost(a), takesCost(b)))
	})
	var back []string
	var arrivesAt []int64
	for _, input := range sorted {
		if input.Qty > 0 && input.CostOf != "" {
			back, arrivesAt = append(back, input.CostOf), append(arrivesAt, input.WarehouseID)
		}
	}
	if len(back) > 0 {
		if err := tx.HoldMovements(ctx, arrivesAt, back); err != nil {
			return nil, err
		}
	}
	entries := make([]StockCardEntry, 0, len(sorted))
	for _, input := range sorted {
		entry, err := s.postAdjustmentMovement(ctx, tx, input)
		if err != nil {
			return nil, err
		}
		entries = append(entries, entry)
	}
	for i, input := range sorted {
		if s.integration == nil || input.SkipIntegration {
			continue
		}
		event := adjustmentPostedEvent(input, entries[i])
		event.ReceiptValue = input.ReceiptValue
		if input.Qty < 0 && input.CostOf != "" {
			cost, found, err := tx.MovementCost(ctx, input.WarehouseID, input.CostOf, input.ProductID)
			if err != nil {
				return nil, err
			}
			if found {
				event.ReceiptCost = cost
			} else if input.UnitCost > 0 { // a receipt of a release that named its movements differently
				event.ReceiptCost = input.UnitCost
			}
		}
		if err := s.integration.HandleInventoryAdjustmentPosted(ctx, tx.PGXTx(), event); err != nil {
			return nil, err
		}
	}
	return entries, nil
}

// postAdjustmentMovement validates and posts the stock movement of one
// adjustment, without the ledger. A negative input consults the hold checker
// (see holds.go) unless SkipHoldCheck is set.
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
	balance, err := tx.GetBalanceForUpdate(ctx, input.WarehouseID, input.ProductID)
	if err != nil {
		return StockCardEntry{}, err
	}
	var keep int64
	heldAreGone := false
	if input.Qty < 0 {
		if keep, err = s.checkHold(ctx, tx, balance, -input.Qty, input.LotNumber, input.Destination, input.OfHolds...); err != nil && (!input.SkipHoldCheck || !errors.Is(err, ErrQualityHold)) {
			return StockCardEntry{}, err
		}
		heldAreGone = err != nil
	}
	params := movementParams{
		Code: input.Code, WarehouseID: input.WarehouseID, ProductID: input.ProductID,
		QtyChange: input.Qty, TxType: TransactionTypeAdjust, Note: input.Note,
		ActorID: input.ActorID, RefModule: input.RefModule, RefID: input.RefID, LotNumber: input.LotNumber, keep: keep,
	}
	if input.Qty > 0 && input.CostOf != "" {
		cost, found, err := tx.MovementCost(ctx, input.WarehouseID, input.CostOf, input.ProductID)
		if err == nil && !found {
			// Moved by a release that named its movements differently.
			if cost, err = s.stockCost(ctx, tx, balance); errors.Is(err, ErrCostUnknown) {
				cost, err = 0, nil
			}
		}
		if err != nil {
			return StockCardEntry{}, err
		}
		input.UnitCost = cost
		left, returns, err := tx.LotsThatLeft(ctx, input.WarehouseID, input.CostOf, input.ProductID)
		if err != nil {
			return StockCardEntry{}, err
		}
		params.returns, params.lots = returns, returnToLots(left, toUnits(input.Qty))
	} else if input.Qty > 0 && input.UnitCost == 0 && input.CostFromStock {
		if input.UnitCost, err = s.stockCost(ctx, tx, balance); err != nil {
			return StockCardEntry{}, err
		}
	}
	params.UnitCost = input.UnitCost
	if input.Qty > 0 && input.LotNumber != "" {
		params.lots = arriving(input.LotNumber, input.ExpiryDate, input.Qty, input.UnitCost)
	}
	entry, err := s.postMovement(ctx, tx, balance, params)
	// Goods that somebody finds come with a stock take or with an adjustment.
	found := input.Qty > 0 && (input.SkipHoldCheck || input.RefModule == "STOCK_ADJUSTMENT")
	if err == nil && s.holds != nil && (heldAreGone || found) {
		count := Counted{ProductID: input.ProductID, WarehouseID: input.WarehouseID, ActorID: input.ActorID}
		if found {
			count.Found = map[string]float64{input.LotNumber: input.Qty}
		}
		err = s.holds.GoodsCounted(ctx, tx.PGXTx(), count)
	}
	return entry, err
}

// stockCost is the average cost of the stock itself, else that of the same
// product in the other warehouses of the company. An average of zero is no
// cost to take over: earlier releases booked found goods at zero.
func (s *Service) stockCost(ctx context.Context, tx TxRepository, balance Balance) (float64, error) {
	if balance.Qty > 0 && balance.AvgCost > 0 {
		return balance.AvgCost, nil
	}
	cost, known, err := tx.AverageCostElsewhere(ctx, balance.WarehouseID, balance.ProductID)
	if err != nil {
		return 0, err
	}
	if !known || cost <= 0 {
		return 0, ErrCostUnknown
	}
	return cost, nil
}

func adjustmentPostedEvent(input AdjustmentInput, entry StockCardEntry) AdjustmentPostedEvent {
	return AdjustmentPostedEvent{
		Code:         entry.TxCode,
		WarehouseID:  input.WarehouseID,
		ProductID:    input.ProductID,
		Qty:          input.Qty,
		UnitCost:     entry.UnitCost,
		ReceiptCost:  entry.UnitCost,
		BalanceQty:   entry.BalanceQty,
		BalanceCost:  entry.BalanceCost,
		CostBefore:   entry.costBefore,
		LedgerAmount: input.LedgerAmount,
		ReturnOf:     input.CostOf,
		PostedAt:     entry.PostedAt,
		RefModule:    input.RefModule,
		RefID:        input.RefID,
		ActorID:      input.ActorID,
	}
}

// PostTransfer moves stock between warehouses using OUT + IN.
func (s *Service) PostTransfer(ctx context.Context, input TransferInput) (StockCardEntry, StockCardEntry, error) {
	if input.Code == "" {
		number, err := s.repo.NextNumber(ctx, shared.StockTransferNumbers)
		if err != nil {
			return StockCardEntry{}, StockCardEntry{}, err
		}
		input.Code = number
	}
	var out, in StockCardEntry
	err := s.repo.WithTx(ctx, func(ctx context.Context, tx TxRepository) error {
		err := shared.FirstTime(ctx, tx.PGXTx())
		if err == nil {
			out, in, err = s.postTransfer(ctx, tx, input)
		}
		return err
	})
	if err != nil {
		return StockCardEntry{}, StockCardEntry{}, err
	}
	s.recordMovement(ctx, TransactionTypeTransfer, input.ActorID, input.SrcWarehouse, input.ProductID, -input.Qty, input.Note)
	s.recordMovement(ctx, TransactionTypeTransfer, input.ActorID, input.DstWarehouse, input.ProductID, input.Qty, input.Note)
	return out, in, nil
}

// PostTransferTx posts both legs using a caller-owned transaction.
func (s *Service) PostTransferTx(ctx context.Context, dbtx pgx.Tx, input TransferInput) (StockCardEntry, StockCardEntry, error) {
	tx, err := s.onTx(dbtx)
	if err != nil {
		return StockCardEntry{}, StockCardEntry{}, err
	}
	return s.postTransfer(ctx, tx, input)
}

// postTransfer moves the goods at the average cost they have where they come
// from, so a transfer changes no value.
func (s *Service) postTransfer(ctx context.Context, tx TxRepository, input TransferInput) (StockCardEntry, StockCardEntry, error) {
	fail := func(err error) (StockCardEntry, StockCardEntry, error) {
		return StockCardEntry{}, StockCardEntry{}, err
	}
	if input.SrcWarehouse == 0 || input.DstWarehouse == 0 || input.ProductID == 0 {
		return fail(errors.New("inventory: warehouse and product required"))
	}
	if input.SrcWarehouse == input.DstWarehouse {
		return fail(ErrSameWarehouse)
	}
	if input.Qty <= 0 {
		return fail(ErrInvalidQuantity)
	}
	if input.Code == "" {
		return fail(errors.New("inventory: transfer code required"))
	}
	// Both rows in the order every other posting takes them.
	balances := map[int64]Balance{}
	for _, warehouse := range []int64{min(input.SrcWarehouse, input.DstWarehouse), max(input.SrcWarehouse, input.DstWarehouse)} {
		balance, err := tx.GetBalanceForUpdate(ctx, warehouse, input.ProductID)
		if err != nil {
			return fail(err)
		}
		balances[warehouse] = balance
	}
	keep, err := s.checkHold(ctx, tx, balances[input.SrcWarehouse], input.Qty, input.LotNumber, input.DstWarehouse)
	if err != nil {
		return fail(err)
	}
	leg := movementParams{ProductID: input.ProductID, TxType: TransactionTypeTransfer, ActorID: input.ActorID, RefModule: input.RefModule, RefID: input.RefID, LotNumber: input.LotNumber, keep: keep}
	leg.Code, leg.WarehouseID, leg.QtyChange = input.Code+"-OUT", input.SrcWarehouse, -input.Qty
	leg.Note = fmt.Sprintf("Transfer to %d: %s", input.DstWarehouse, input.Note)
	out, moved, err := s.moveStock(ctx, tx, balances[input.SrcWarehouse], leg)
	if err != nil {
		return fail(err)
	}
	leg.Code, leg.WarehouseID, leg.QtyChange, leg.UnitCost, leg.lots = input.Code+"-IN", input.DstWarehouse, input.Qty, out.UnitCost, moved
	leg.Note = fmt.Sprintf("Transfer from %d: %s", input.SrcWarehouse, input.Note)
	in, err := s.postMovement(ctx, tx, balances[input.DstWarehouse], leg)
	if err != nil {
		return fail(err)
	}
	return out, in, nil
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
	Value       *fx.Decimal // of goods that arrive, nil where it is QtyChange at UnitCost
	TxType      TransactionType
	Note        string
	ActorID     int64
	RefModule   string
	RefID       string
	LotNumber   string     // of the lot that goods leave from, where somebody named it
	lots        []lotShare // that goods arrive in
	keep        int64      // of the stock without a lot, on hold: taken last
	returns     int64      // the movement whose goods come back
	at          time.Time  // when it was, zero for now
}

// postMovement books one movement against a balance the caller has locked.
func (s *Service) postMovement(ctx context.Context, tx TxRepository, balance Balance, params movementParams) (StockCardEntry, error) {
	entry, _, err := s.moveStock(ctx, tx, balance, params)
	return entry, err
}

// moveStock is postMovement that also returns the lots.
func (s *Service) moveStock(ctx context.Context, tx TxRepository, balance Balance, params movementParams) (StockCardEntry, []lotShare, error) {
	qtyChange, costBefore := params.QtyChange, balance.AvgCost
	newQty := fx.Exact(balance.Qty).Add(fx.Exact(qtyChange)).Round(4).Float64()

	if !s.allowNeg && newQty < -0.0001 {
		return StockCardEntry{}, nil, ErrNegativeStock
	}

	var unitCost float64
	var newAvg float64
	if qtyChange > 0 {
		unitCost = params.UnitCost
		if newQty != 0 {
			arrives := fx.Exact(qtyChange).Mul(fx.Exact(unitCost))
			if params.Value != nil {
				arrives = *params.Value
			}
			value := fx.Exact(balance.Qty).Mul(fx.Exact(balance.AvgCost)).Add(arrives)
			newAvg = value.Div(fx.Exact(newQty)).Round(4).Float64() // what is stored
		}
	} else {
		unitCost = balance.AvgCost
		if newQty < 0 && newQty >= -0.0001 { // allowed above, and nothing
			newQty = 0
		}
		if newQty <= 0 {
			newAvg = 0
		} else {
			newAvg = balance.AvgCost
		}
	}

	now := params.at
	if now.IsZero() {
		now = time.Now()
	}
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
		ReturnsTxID: params.returns,
	}
	txID, err := tx.InsertTransaction(ctx, txHeader)
	if err != nil {
		return StockCardEntry{}, nil, err
	}

	line := TransactionLine{
		TransactionID: txID,
		ProductID:     params.ProductID,
		Qty:           qtyChange,
		UnitCost:      unitCost,
	}
	if qtyChange < 0 {
		line.SrcWarehouseID = params.WarehouseID
	} else {
		line.DstWarehouseID = params.WarehouseID
	}

	lines, shares, err := s.moveLots(ctx, tx, balance, params, line)
	if err != nil {
		return StockCardEntry{}, nil, err
	}
	if err := tx.InsertTransactionLines(ctx, txID, lines); err != nil {
		return StockCardEntry{}, nil, err
	}

	balance.Qty = newQty
	balance.AvgCost = newAvg
	if err := tx.UpsertBalance(ctx, balance); err != nil {
		return StockCardEntry{}, nil, err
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
		costBefore:  costBefore,
	}

	if err := tx.InsertCardEntry(ctx, card, params.WarehouseID, params.ProductID, txID); err != nil {
		return StockCardEntry{}, nil, err
	}

	return card, shares, nil
}

// CreateStockTake starts a new stock take session.
func (s *Service) CreateStockTake(ctx context.Context, input CreateStockTakeInput) (int64, error) {
	if input.WarehouseID == 0 {
		return 0, errors.New("inventory: warehouse required for stock take")
	}
	number, err := s.repo.NextNumber(ctx, shared.StockTakeNumbers)
	if err != nil {
		return 0, err
	}
	var id int64
	err = s.repo.WithTx(ctx, func(ctx context.Context, tx TxRepository) error {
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

// AddStockTakeLine records a count, with the quantity the books show at that
// moment. Counting a product again replaces its earlier count.
func (s *Service) AddStockTakeLine(ctx context.Context, input AddStockTakeLineInput) error {
	if input.PhysicalQty < 0 {
		return ErrInvalidQuantity
	}
	if input.UnitCost != nil && *input.UnitCost < 0 {
		return ErrInvalidUnitCost
	}
	st, err := s.repo.GetStockTake(ctx, input.CompanyID, input.StockTakeID)
	if err != nil {
		return err
	}
	balance, err := s.repo.GetStockBalance(ctx, StockBalanceQuery{WarehouseID: st.WarehouseID, ProductID: input.ProductID})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	return s.repo.WithTx(ctx, func(ctx context.Context, tx TxRepository) error {
		if input.PhysicalQty > balance.Qty && input.UnitCost == nil {
			if _, err := s.stockCost(ctx, tx, Balance{WarehouseID: st.WarehouseID, ProductID: input.ProductID, Qty: balance.Qty, AvgCost: balance.AvgCost}); err != nil {
				return err
			}
		}
		return tx.ReplaceStockTakeLine(ctx, StockTakeLineInsert{
			CompanyID:   input.CompanyID,
			StockTakeID: input.StockTakeID,
			ProductID:   input.ProductID,
			SystemQty:   balance.Qty,
			PhysicalQty: input.PhysicalQty,
			UnitCost:    input.UnitCost,
			Note:        input.Note,
		})
	})
}

// PostStockTake posts the differences of a stock take, all or none. A draft
// written before counts replaced each other may hold a product twice: the last
// count is the one that applies.
func (s *Service) PostStockTake(ctx context.Context, companyID, id, postedBy int64) error {
	var adjustments []AdjustmentInput
	err := s.repo.WithTx(ctx, func(ctx context.Context, tx TxRepository) error {
		if err := tx.PostStockTakeHeader(ctx, DocumentPosting{CompanyID: companyID, ID: id, PostedBy: postedBy, PostedAt: time.Now()}); err != nil {
			return err
		}
		st, err := tx.GetStockTake(ctx, companyID, id)
		if err != nil {
			return err
		}
		last := map[int64]StockTakeLine{}
		counted := make([]int64, 0, len(st.Lines))
		for _, line := range st.Lines {
			last[line.ProductID] = line
			counted = append(counted, line.ProductID)
		}
		adjustments = adjustments[:0]
		for _, line := range last {
			if math.Abs(line.VarianceQty) < 1e-9 {
				continue
			}
			adjustments = append(adjustments, AdjustmentInput{
				Code:          fmt.Sprintf("%s-%d", st.Number, line.ID),
				WarehouseID:   st.WarehouseID,
				ProductID:     line.ProductID,
				Qty:           line.VarianceQty,
				UnitCost:      valueOr(line.UnitCost, 0),
				CostFromStock: line.UnitCost == nil,
				Note:          fmt.Sprintf("Stock Take adjustment: %s", st.Number),
				ActorID:       postedBy,
				RefModule:     "STOCK_TAKE",
				RefID:         st.UUID,
				// A stock take records what is physically there; a hold
				// must not block it.
				SkipHoldCheck: true,
			})
		}
		return s.postDocument(ctx, tx, st.Number, st.WarehouseID, counted, adjustments, postedBy)
	})
	if err != nil {
		return err
	}
	for _, adjustment := range adjustments {
		s.RecordAdjustmentAudit(ctx, adjustment)
	}
	return nil
}

// postDocument posts the lines of a numbered stock document, and takes back
// what a failed attempt of an earlier release left in the ledger. The products
// are all that the document names: one that was counted again may have nothing
// left to adjust, and still have a journal.
func (s *Service) postDocument(ctx context.Context, tx TxRepository, number string, warehouseID int64, products []int64, lines []AdjustmentInput, actorID int64) error {
	if _, err := s.postAdjustments(ctx, tx, lines); err != nil || s.integration == nil {
		return err
	}
	slices.Sort(products)
	return s.integration.ReverseUnpostedDocument(ctx, tx.PGXTx(), number, warehouseID, slices.Compact(products), actorID)
}

func valueOr(value *float64, otherwise float64) float64 {
	if value == nil {
		return otherwise
	}
	return *value
}

func (s *Service) GetValuation(ctx context.Context, companyID, warehouseID int64) ([]ValuationEntry, error) {
	return s.repo.GetValuation(ctx, companyID, warehouseID)
}

func (s *Service) GetReorderAlerts(ctx context.Context, companyID int64) ([]ReorderAlert, error) {
	return s.repo.GetReorderAlerts(ctx, companyID)
}

func (s *Service) GetStockTake(ctx context.Context, companyID, id int64) (StockTake, error) {
	return s.repo.GetStockTake(ctx, companyID, id)
}

// --- Stock Adjustments ---

type CreateAdjustmentInput struct {
	WarehouseID  int64     `json:"warehouse_id"`
	AdjustmentAt time.Time `json:"adjustment_at"`
	Note         string    `json:"note"`
}

func (s *Service) CreateAdjustment(ctx context.Context, input CreateAdjustmentInput, userID int64) (int64, error) {
	number, err := s.repo.NextNumber(ctx, shared.StockAdjustmentNumbers)
	if err != nil {
		return 0, err
	}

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

func (s *Service) GetAdjustment(ctx context.Context, companyID, id int64) (StockAdjustment, error) {
	return s.repo.GetAdjustment(ctx, companyID, id)
}

type AddAdjustmentLineInput struct {
	ProductID int64    `json:"product_id"`
	Qty       float64  `json:"qty"`
	UnitCost  *float64 `json:"unit_cost"` // of goods added; nil takes the average cost
	Note      string   `json:"note"`

	LotNumber  string     `json:"lot_number"` // to which goods are added, or from which they are taken
	ExpiryDate *time.Time `json:"expiry_date"`
}

func (s *Service) AddAdjustmentLine(ctx context.Context, companyID, adjustmentID int64, input AddAdjustmentLineInput) error {
	if math.Abs(input.Qty) < 1e-9 {
		return ErrInvalidQuantity
	}
	if input.UnitCost != nil && *input.UnitCost < 0 {
		return ErrInvalidUnitCost
	}
	if input.Qty > 0 && input.UnitCost == nil {
		if err := s.costKnown(ctx, companyID, adjustmentID, input.ProductID); err != nil {
			return err
		}
	}
	if err := s.checkLot(ctx, companyID, adjustmentID, input); err != nil {
		return err
	}
	return s.repo.InsertAdjustmentLine(ctx, AdjustmentLineInsert{
		CompanyID:    companyID,
		AdjustmentID: adjustmentID,
		ProductID:    input.ProductID,
		Qty:          input.Qty,
		UnitCost:     input.UnitCost,
		Note:         input.Note,
		LotNumber:    input.LotNumber,
		ExpiryDate:   input.ExpiryDate,
	})
}

// checkLot tells whoever writes a line at once that a lot is not known, or holds less. The posting
// refuses nothing because of lots.
func (s *Service) checkLot(ctx context.Context, companyID, adjustmentID int64, input AddAdjustmentLineInput) error {
	if input.LotNumber == "" {
		return nil
	}
	adj, err := s.repo.GetAdjustment(ctx, companyID, adjustmentID)
	if err != nil {
		return err
	}
	return s.repo.WithTx(ctx, func(ctx context.Context, tx TxRepository) error {
		if input.Qty > 0 {
			trace, err := tx.GetProductTraceability(ctx, input.ProductID)
			if err == nil && !trace.TrackBatch {
				err = ErrNoLotTracking
			}
			return err
		}
		return lotHolds(ctx, tx, adj.WarehouseID, input.ProductID, input.LotNumber, -input.Qty)
	})
}

// CheckLot tells whoever names a lot on a form that it is not there, or holds less.
func (s *Service) CheckLot(ctx context.Context, warehouseID, productID int64, number string, qty float64) error {
	if number == "" {
		return nil
	}
	return s.repo.WithTx(ctx, func(ctx context.Context, tx TxRepository) error {
		return lotHolds(ctx, tx, warehouseID, productID, number, qty)
	})
}

// CheckLotTx is CheckLot for a caller that holds the balance in its own transaction.
func (s *Service) CheckLotTx(ctx context.Context, tx pgx.Tx, warehouseID, productID int64, number string, qty float64) error {
	held, err := s.onTx(tx)
	if err != nil {
		return err
	}
	return lotHolds(ctx, held, warehouseID, productID, number, qty)
}

func lotHolds(ctx context.Context, tx TxRepository, warehouseID, productID int64, number string, qty float64) error {
	lots, err := tx.LotsToTakeFrom(ctx, warehouseID, productID, shared.BusinessToday())
	if err != nil {
		return err
	}
	for _, lot := range lots {
		if lot.LotNumber == number && toUnits(lot.QtyOnHand) >= toUnits(qty) {
			return nil
		}
	}
	return ErrLotShort
}

// costKnown refuses a line at once that could not be posted for want of a cost.
func (s *Service) costKnown(ctx context.Context, companyID, adjustmentID, productID int64) error {
	adj, err := s.repo.GetAdjustment(ctx, companyID, adjustmentID)
	if err != nil {
		return err
	}
	balance, err := s.repo.GetStockBalance(ctx, StockBalanceQuery{WarehouseID: adj.WarehouseID, ProductID: productID})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	return s.repo.WithTx(ctx, func(ctx context.Context, tx TxRepository) error {
		_, err := s.stockCost(ctx, tx, Balance{WarehouseID: adj.WarehouseID, ProductID: productID, Qty: balance.Qty, AvgCost: balance.AvgCost})
		return err
	})
}

// PostAdjustmentDocument posts every line of an adjustment, or none.
func (s *Service) PostAdjustmentDocument(ctx context.Context, companyID, id, userID int64) error {
	var adjustments []AdjustmentInput
	err := s.repo.WithTx(ctx, func(ctx context.Context, tx TxRepository) error {
		if err := tx.PostAdjustmentHeader(ctx, DocumentPosting{CompanyID: companyID, ID: id, PostedBy: userID, PostedAt: time.Now()}); err != nil {
			return err
		}
		adj, err := tx.GetAdjustment(ctx, companyID, id)
		if err != nil {
			return err
		}
		lines, err := tx.GetAdjustmentLines(ctx, id)
		if err != nil {
			return err
		}
		if len(lines) == 0 {
			return ErrNoLines
		}
		adjustments = adjustments[:0]
		products := make([]int64, 0, len(lines))
		for _, line := range lines {
			products = append(products, line.ProductID)
			adjustments = append(adjustments, AdjustmentInput{
				Code:          fmt.Sprintf("%s-%d", adj.Number, line.ID),
				WarehouseID:   adj.WarehouseID,
				ProductID:     line.ProductID,
				LotNumber:     line.LotNumber,
				ExpiryDate:    line.ExpiryDate,
				Qty:           line.Qty,
				UnitCost:      valueOr(line.UnitCost, 0),
				CostFromStock: line.UnitCost == nil,
				Note:          line.Note,
				ActorID:       userID,
				RefModule:     "STOCK_ADJUSTMENT",
				RefID:         adj.UUID,
			})
		}
		return s.postDocument(ctx, tx, adj.Number, adj.WarehouseID, products, adjustments, userID)
	})
	if errors.Is(err, ErrCostUnknown) {
		return ErrDraftWithoutCost
	}
	if err != nil {
		return err
	}
	for _, adjustment := range adjustments {
		s.RecordAdjustmentAudit(ctx, adjustment)
	}
	return nil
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
		history, err := s.repo.GetInboundHistory(ctx, entry.ProductID, entry.WarehouseID)
		if err != nil {
			results = append(results, entry) // Fallback to avg
			continue
		}

		// 3. Calculate FIFO value
		left, value := fx.Exact(entry.Qty), fx.Decimal{}
		for _, h := range history {
			taken := fx.Exact(h.Qty)
			if left.Cmp(taken) < 0 {
				taken = left
			}
			value, left = value.Add(taken.Mul(fx.Exact(h.UnitCost))), left.Sub(taken)
			if left.IsZero() {
				break
			}
		}
		// If there's still remaining qty (e.g. history missing or qty was adjusted without cost), use Avg for the rest
		value = value.Add(left.Mul(fx.Exact(entry.AvgCost)))

		entry.TotalValue = value.Round(2).Float64()
		entry.AvgCost = value.Div(fx.Exact(entry.Qty)).Round(4).Float64() // This is now effective FIFO unit cost for the report
		results = append(results, entry)
	}

	return results, nil
}
