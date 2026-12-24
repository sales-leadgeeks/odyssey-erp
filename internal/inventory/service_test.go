package inventory

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

type memoryRepo struct {
	balances map[string]Balance
	cards    []StockCardEntry
	nextID   int64
	takes    map[int64]StockTake
	// events records, in order, every inventory_tx insert ("tx:<code>") and
	// every journal posting a test integration makes ("gl:<code>").
	events []string
}

// TransactionRepository lets PostAdjustmentTx/PostAdjustmentsTx run on the
// memory repository; the pgx.Tx is not used.
func (r *memoryRepo) TransactionRepository(pgx.Tx) TxRepository {
	return &memoryTx{repo: r}
}

type memoryTx struct {
	repo *memoryRepo
}

type recordingIntegration struct{ calls int }

func (r *recordingIntegration) HandleInventoryAdjustmentPosted(context.Context, AdjustmentPostedEvent) error {
	r.calls++
	return nil
}

func newMemoryRepo() *memoryRepo {
	return &memoryRepo{
		balances: make(map[string]Balance),
		takes:    make(map[int64]StockTake),
	}
}

func (r *memoryRepo) balanceKey(warehouseID, productID int64) string {
	return key(warehouseID, productID)
}

func key(warehouseID, productID int64) string {
	return fmt.Sprintf("%d:%d", warehouseID, productID)
}

func (r *memoryRepo) WithTx(ctx context.Context, fn func(context.Context, TxRepository) error) error {
	tx := &memoryTx{repo: r}
	return fn(ctx, tx)
}

func (r *memoryRepo) GetStockCard(ctx context.Context, filter StockCardFilter) ([]StockCardEntry, error) {
	result := make([]StockCardEntry, len(r.cards))
	copy(result, r.cards)
	return result, nil
}

func (r *memoryRepo) GetStockTake(ctx context.Context, id int64) (StockTake, error) {
	return r.takes[id], nil
}

func (r *memoryRepo) ListStockTakes(ctx context.Context, companyID int64) ([]StockTake, error) {
	var res []StockTake
	for _, t := range r.takes {
		res = append(res, t)
	}
	return res, nil
}

func (r *memoryRepo) UpdateStockTakeStatus(ctx context.Context, update StockTakeStatusUpdate) error {
	take := r.takes[update.ID]
	take.Status = update.Status
	r.takes[update.ID] = take
	return nil
}

func (r *memoryRepo) GetValuation(ctx context.Context, companyID, warehouseID int64) ([]ValuationEntry, error) {
	return nil, nil
}

func (r *memoryRepo) GetReorderAlerts(ctx context.Context, companyID int64) ([]ReorderAlert, error) {
	return nil, nil
}

func (r *memoryRepo) InsertAdjustment(ctx context.Context, arg AdjustmentInsert) (int64, error) {
	return 1, nil
}

func (r *memoryRepo) GetAdjustment(ctx context.Context, id int64) (StockAdjustment, error) {
	return StockAdjustment{}, nil
}

func (r *memoryRepo) ListAdjustments(ctx context.Context, companyID int64) ([]StockAdjustment, error) {
	return nil, nil
}

func (r *memoryRepo) InsertAdjustmentLine(ctx context.Context, arg AdjustmentLineInsert) error {
	return nil
}

func (r *memoryRepo) GetAdjustmentLines(ctx context.Context, adjustmentID int64) ([]StockAdjustmentLine, error) {
	return nil, nil
}

func (r *memoryRepo) UpdateAdjustmentStatus(ctx context.Context, arg AdjustmentStatusUpdate) error {
	return nil
}

func (r *memoryRepo) GetInboundHistory(ctx context.Context, productID int64, warehouseID int64) ([]InboundHistoryRow, error) {
	return nil, nil
}
func (r *memoryRepo) GetStockBalance(ctx context.Context, arg StockBalanceQuery) (StockBalanceResult, error) {
	b, ok := r.balances[key(arg.WarehouseID, arg.ProductID)]
	if !ok {
		return StockBalanceResult{}, nil
	}
	return StockBalanceResult{
		WarehouseID: b.WarehouseID,
		ProductID:   b.ProductID,
		Qty:         b.Qty,
		AvgCost:     b.AvgCost,
	}, nil
}

func (tx *memoryTx) InsertTransaction(ctx context.Context, t Transaction) (int64, error) {
	tx.repo.events = append(tx.repo.events, "tx:"+t.Code)
	tx.repo.nextID++
	return tx.repo.nextID, nil
}

func (tx *memoryTx) InsertTransactionLines(ctx context.Context, txID int64, lines []TransactionLine) error {
	return nil
}

func (tx *memoryTx) GetBalanceForUpdate(ctx context.Context, warehouseID, productID int64) (Balance, error) {
	key := tx.repo.balanceKey(warehouseID, productID)
	if bal, ok := tx.repo.balances[key]; ok {
		return bal, nil
	}
	return Balance{WarehouseID: warehouseID, ProductID: productID}, ErrBalanceNotFound
}

func (tx *memoryTx) UpsertBalance(ctx context.Context, balance Balance) error {
	key := tx.repo.balanceKey(balance.WarehouseID, balance.ProductID)
	tx.repo.balances[key] = balance
	return nil
}

func (tx *memoryTx) InsertCardEntry(ctx context.Context, card StockCardEntry, warehouseID, productID int64, txID int64) error {
	tx.repo.cards = append(tx.repo.cards, card)
	return nil
}

func (tx *memoryTx) InsertStockTake(ctx context.Context, arg StockTakeInsert) (int64, error) {
	tx.repo.nextID++
	tx.repo.takes[tx.repo.nextID] = StockTake{
		ID:          tx.repo.nextID,
		Number:      arg.Number,
		WarehouseID: arg.WarehouseID,
		Status:      arg.Status,
	}
	return tx.repo.nextID, nil
}

func (tx *memoryTx) InsertStockTakeLine(ctx context.Context, arg StockTakeLineInsert) error {
	take := tx.repo.takes[arg.StockTakeID]
	take.Lines = append(take.Lines, StockTakeLine{
		ProductID:   int64(arg.ProductID),
		SystemQty:   arg.SystemQty,
		PhysicalQty: arg.PhysicalQty,
	})
	tx.repo.takes[arg.StockTakeID] = take
	return nil
}

func (tx *memoryTx) GetStockTake(ctx context.Context, id int64) (StockTake, error) {
	return tx.repo.takes[id], nil
}

func (tx *memoryTx) UpdateStockTakeStatus(ctx context.Context, update StockTakeStatusUpdate) error {
	take := tx.repo.takes[update.ID]
	take.Status = update.Status
	tx.repo.takes[update.ID] = take
	return nil
}

func (tx *memoryTx) GetProductTraceability(ctx context.Context, productID int64) (ProductTraceability, error) {
	return ProductTraceability{CostMethod: "AVG"}, nil
}

func (tx *memoryTx) UpsertLot(ctx context.Context, lot InventoryLot) (InventoryLot, error) {
	lot.ID = 1
	return lot, nil
}

func (tx *memoryTx) CreateSerial(ctx context.Context, productID, warehouseID, lotID int64, serialNumber string) error {
	return nil
}

func (tx *memoryTx) InsertAdjustment(ctx context.Context, arg AdjustmentInsert) (int64, error) {
	return 1, nil
}

func (tx *memoryTx) GetAdjustment(ctx context.Context, id int64) (StockAdjustment, error) {
	return StockAdjustment{}, nil
}

func (tx *memoryTx) InsertAdjustmentLine(ctx context.Context, arg AdjustmentLineInsert) error {
	return nil
}

func (tx *memoryTx) GetAdjustmentLines(ctx context.Context, adjustmentID int64) ([]StockAdjustmentLine, error) {
	return nil, nil
}

func (tx *memoryTx) UpdateAdjustmentStatus(ctx context.Context, arg AdjustmentStatusUpdate) error {
	return nil
}

func (tx *memoryTx) InsertIdempotencyKey(ctx context.Context, key, module string) error {
	return nil
}

func TestAverageMovingCost(t *testing.T) {
	repo := newMemoryRepo()
	svc := NewService(repo, nil, nil, ServiceConfig{}, nil)
	ctx := context.Background()

	entry, err := svc.PostInbound(ctx, InboundInput{WarehouseID: 1, ProductID: 1, Qty: 10, UnitCost: 100000, Note: "GRN#1"})
	require.NoError(t, err)
	require.InDelta(t, 10.0, entry.BalanceQty, 0.0001)
	require.InDelta(t, 100000.0, entry.BalanceCost, 0.01)

	entry, err = svc.PostInbound(ctx, InboundInput{WarehouseID: 1, ProductID: 1, Qty: 5, UnitCost: 120000, Note: "GRN#2"})
	require.NoError(t, err)
	require.InDelta(t, 15.0, entry.BalanceQty, 0.0001)
	require.InDelta(t, 106666.6667, entry.BalanceCost, 0.1)

	entry, err = svc.PostAdjustment(ctx, AdjustmentInput{WarehouseID: 1, ProductID: 1, Qty: -8, Note: "Issue"})
	require.NoError(t, err)
	require.InDelta(t, 7.0, entry.BalanceQty, 0.0001)
	require.InDelta(t, 106666.6667, entry.UnitCost, 0.1)
	require.InDelta(t, 106666.6667, entry.BalanceCost, 0.1)
}

func TestTransfer(t *testing.T) {
	repo := newMemoryRepo()
	svc := NewService(repo, nil, nil, ServiceConfig{}, nil)
	ctx := context.Background()

	_, err := svc.PostInbound(ctx, InboundInput{WarehouseID: 1, ProductID: 1, Qty: 20, UnitCost: 50000, Note: "GRN"})
	require.NoError(t, err)

	out, in, err := svc.PostTransfer(ctx, TransferInput{SrcWarehouse: 1, DstWarehouse: 2, ProductID: 1, Qty: 5, UnitCost: 50000, Note: "Move"})
	require.NoError(t, err)
	require.InDelta(t, 15, out.BalanceQty, 0.0001)
	require.InDelta(t, 5, in.BalanceQty, 0.0001)

	_, _, err = svc.PostTransfer(ctx, TransferInput{SrcWarehouse: 1, DstWarehouse: 2, ProductID: 1, Qty: 50, UnitCost: 50000, Note: "Too much"})
	require.Error(t, err)
}

func TestNegativeStockGuard(t *testing.T) {
	repo := newMemoryRepo()
	svc := NewService(repo, nil, nil, ServiceConfig{}, nil)
	ctx := context.Background()

	_, err := svc.PostAdjustment(ctx, AdjustmentInput{WarehouseID: 1, ProductID: 1, Qty: -1, Note: "negative"})
	require.ErrorIs(t, err, ErrNegativeStock)
}

func TestAdjustmentCanDeferAccountingIntegrationToOperationalFlow(t *testing.T) {
	repo := newMemoryRepo()
	integration := &recordingIntegration{}
	svc := NewService(repo, nil, nil, ServiceConfig{}, integration)
	ctx := context.Background()

	_, err := svc.PostInbound(ctx, InboundInput{WarehouseID: 1, ProductID: 1, Qty: 2, UnitCost: 10})
	require.NoError(t, err)
	_, err = svc.PostAdjustment(ctx, AdjustmentInput{WarehouseID: 1, ProductID: 1, Qty: -1, SkipIntegration: true})
	require.NoError(t, err)
	require.Zero(t, integration.calls)

	_, err = svc.PostAdjustment(ctx, AdjustmentInput{WarehouseID: 1, ProductID: 1, Qty: -1})
	require.NoError(t, err)
	require.Equal(t, 1, integration.calls)
}

// fakePgxTx is a caller transaction identity; the memory repository never
// calls it.
type fakePgxTx struct{ pgx.Tx }

// txIntegration implements both integration variants and records which one
// each adjustment reached, with the transaction it was given.
type txIntegration struct {
	repo       *memoryRepo
	plain      int
	txCalls    int
	txSeen     []pgx.Tx
	plainCodes []string
}

func (i *txIntegration) HandleInventoryAdjustmentPosted(_ context.Context, evt AdjustmentPostedEvent) error {
	i.plain++
	i.plainCodes = append(i.plainCodes, evt.Code)
	if i.repo != nil {
		i.repo.events = append(i.repo.events, "gl:"+evt.Code)
	}
	return nil
}

func (i *txIntegration) HandleInventoryAdjustmentPostedTx(_ context.Context, tx pgx.Tx, evt AdjustmentPostedEvent) error {
	i.txCalls++
	i.txSeen = append(i.txSeen, tx)
	if i.repo != nil {
		i.repo.events = append(i.repo.events, "gl:"+evt.Code)
	}
	return nil
}

type recordingAudit struct{ logs []shared.AuditLog }

func (a *recordingAudit) Record(_ context.Context, log shared.AuditLog) error {
	a.logs = append(a.logs, log)
	return nil
}

func seedBalance(repo *memoryRepo, warehouseID, productID int64, qty float64) {
	repo.balances[key(warehouseID, productID)] = Balance{WarehouseID: warehouseID, ProductID: productID, Qty: qty, AvgCost: 10}
}

// TestPostAdjustmentTxPrefersTransactionalHandler: through the caller
// transaction entry point the GL hook runs on the caller's transaction (the
// Tx variant), never on its own connection.
func TestPostAdjustmentTxPrefersTransactionalHandler(t *testing.T) {
	repo := newMemoryRepo()
	seedBalance(repo, 1, 1, 5)
	integ := &txIntegration{}
	svc := NewService(repo, nil, nil, ServiceConfig{}, integ)
	callerTx := &fakePgxTx{}

	_, err := svc.PostAdjustmentTx(context.Background(), callerTx, AdjustmentInput{Code: "A-1", WarehouseID: 1, ProductID: 1, Qty: -1})
	require.NoError(t, err)
	require.Equal(t, 1, integ.txCalls, "the Tx variant must be called")
	require.Same(t, callerTx, integ.txSeen[0], "with the caller's transaction")
	require.Zero(t, integ.plain, "the plain variant must not be called")

	_, err = svc.PostAdjustmentsTx(context.Background(), callerTx, []AdjustmentInput{{Code: "A-2", WarehouseID: 1, ProductID: 1, Qty: -1}})
	require.NoError(t, err)
	require.Equal(t, 2, integ.txCalls)
	require.Zero(t, integ.plain)
}

// TestPostAdjustmentsTxPostsEveryMovementBeforeGL (momus round 3 C1): the
// stock movements are posted in (warehouse, product) order and every
// inventory_tx insert precedes the first journal posting, so no balance row
// is locked after the journal period row.
func TestPostAdjustmentsTxPostsEveryMovementBeforeGL(t *testing.T) {
	repo := newMemoryRepo()
	seedBalance(repo, 2, 1, 5)
	seedBalance(repo, 1, 5, 5)
	seedBalance(repo, 1, 2, 5)
	integ := &txIntegration{repo: repo}
	svc := NewService(repo, nil, nil, ServiceConfig{}, integ)

	entries, err := svc.PostAdjustmentsTx(context.Background(), &fakePgxTx{}, []AdjustmentInput{
		{Code: "W2-P1", WarehouseID: 2, ProductID: 1, Qty: -1},
		{Code: "W1-P5", WarehouseID: 1, ProductID: 5, Qty: -1},
		{Code: "W1-P2", WarehouseID: 1, ProductID: 2, Qty: -1},
	})
	require.NoError(t, err)
	require.Len(t, entries, 3)
	require.Equal(t, []string{"tx:W1-P2", "tx:W1-P5", "tx:W2-P1", "gl:W1-P2", "gl:W1-P5", "gl:W2-P1"}, repo.events)
}

// TestPlainAdjustmentPathsKeepPlainHandler (momus round 3 C2): PostAdjustment
// and PostStockTake open their own transaction and keep the plain hook even
// when the integration also implements the Tx variant.
func TestPlainAdjustmentPathsKeepPlainHandler(t *testing.T) {
	repo := newMemoryRepo()
	seedBalance(repo, 1, 1, 5)
	integ := &txIntegration{}
	svc := NewService(repo, nil, nil, ServiceConfig{}, integ)
	ctx := context.Background()

	_, err := svc.PostAdjustment(ctx, AdjustmentInput{Code: "P-1", WarehouseID: 1, ProductID: 1, Qty: -1})
	require.NoError(t, err)
	require.Equal(t, 1, integ.plain)

	repo.takes[7] = StockTake{ID: 7, Number: "ST-7", WarehouseID: 1, Status: StockTakeStatusDraft, Lines: []StockTakeLine{{ProductID: 1, VarianceQty: 2}}}
	require.NoError(t, svc.PostStockTake(ctx, 7, 3))
	require.Equal(t, 2, integ.plain)
	require.Zero(t, integ.txCalls, "plain entry points must never use the Tx variant")
}

// TestSkipIntegrationCallsNeitherHandler (momus round 3 C3): SkipIntegration
// (MRP) reaches neither hook variant through any entry point.
func TestSkipIntegrationCallsNeitherHandler(t *testing.T) {
	repo := newMemoryRepo()
	seedBalance(repo, 1, 1, 5)
	integ := &txIntegration{}
	svc := NewService(repo, nil, nil, ServiceConfig{}, integ)
	ctx := context.Background()

	_, err := svc.PostAdjustmentTx(ctx, &fakePgxTx{}, AdjustmentInput{Code: "S-1", WarehouseID: 1, ProductID: 1, Qty: -1, SkipIntegration: true})
	require.NoError(t, err)
	_, err = svc.PostAdjustmentsTx(ctx, &fakePgxTx{}, []AdjustmentInput{{Code: "S-2", WarehouseID: 1, ProductID: 1, Qty: -1, SkipIntegration: true}})
	require.NoError(t, err)
	_, err = svc.PostAdjustment(ctx, AdjustmentInput{Code: "S-3", WarehouseID: 1, ProductID: 1, Qty: -1, SkipIntegration: true})
	require.NoError(t, err)
	require.Zero(t, integ.plain)
	require.Zero(t, integ.txCalls)
}

// TestCallerTxAdjustmentsLeaveAuditToCaller: PostAdjustmentsTx cannot know
// whether the caller commits, so it records no audit; the caller records one
// per committed movement with RecordAdjustmentAudit.
func TestCallerTxAdjustmentsLeaveAuditToCaller(t *testing.T) {
	repo := newMemoryRepo()
	seedBalance(repo, 1, 1, 5)
	audit := &recordingAudit{}
	svc := NewService(repo, audit, nil, ServiceConfig{}, nil)
	input := AdjustmentInput{Code: "AU-1", WarehouseID: 1, ProductID: 1, Qty: -1, Note: "Delivery X Confirmed", ActorID: 4}

	_, err := svc.PostAdjustmentsTx(context.Background(), &fakePgxTx{}, []AdjustmentInput{input})
	require.NoError(t, err)
	require.Empty(t, audit.logs, "no audit before the caller commits")

	svc.RecordAdjustmentAudit(context.Background(), input)
	require.Len(t, audit.logs, 1)
	require.Equal(t, "inventory_tx", audit.logs[0].Entity)
	require.Equal(t, int64(4), audit.logs[0].ActorID)
	require.Equal(t, "Delivery X Confirmed", audit.logs[0].Meta["note"])
}

// fakeHoldChecker reports a hold for every product in held and records each
// ActiveHold call.
type fakeHoldChecker struct {
	held  map[int64]int64 // product id -> hold id
	calls []holdCall
}

type holdCall struct {
	tx                     pgx.Tx
	productID, warehouseID int64
}

func (f *fakeHoldChecker) ActiveHold(_ context.Context, tx pgx.Tx, productID, warehouseID, _ int64) (int64, string, error) {
	f.calls = append(f.calls, holdCall{tx: tx, productID: productID, warehouseID: warehouseID})
	if id, ok := f.held[productID]; ok {
		return id, "contaminated batch", nil
	}
	return 0, "", nil
}

func (f *fakeHoldChecker) ActiveHoldForReference(context.Context, pgx.Tx, int64, string, int64) (int64, string, error) {
	return 0, "", nil
}

func TestNegativeAdjustmentBlockedByQualityHold(t *testing.T) {
	repo := newMemoryRepo()
	seedBalance(repo, 1, 1, 5)
	checker := &fakeHoldChecker{held: map[int64]int64{1: 42}}
	svc := NewService(repo, nil, nil, ServiceConfig{}, nil)
	svc.SetHoldChecker(checker)
	require.True(t, svc.HoldCheckerConfigured())

	_, err := svc.PostAdjustment(context.Background(), AdjustmentInput{Code: "H-1", WarehouseID: 1, ProductID: 1, Qty: -1})
	require.ErrorIs(t, err, ErrQualityHold)
	var qh *QualityHoldError
	require.True(t, errors.As(err, &qh))
	require.Equal(t, int64(42), qh.HoldID)
	require.Equal(t, "contaminated batch", qh.Reason)
	require.Empty(t, repo.events, "no inventory_tx insert")
	require.InDelta(t, 5, repo.balances[key(1, 1)].Qty, 1e-9)
	require.Len(t, checker.calls, 1)
	require.Equal(t, holdCall{productID: 1, warehouseID: 1}, checker.calls[0])

	// The caller-transaction entry point is gated the same way.
	_, err = svc.PostAdjustmentsTx(context.Background(), &fakePgxTx{}, []AdjustmentInput{{Code: "H-2", WarehouseID: 1, ProductID: 1, Qty: -1}})
	require.ErrorIs(t, err, ErrQualityHold)
	require.Empty(t, repo.events)
}

func TestPositiveAdjustmentNeverCallsHoldChecker(t *testing.T) {
	repo := newMemoryRepo()
	checker := &fakeHoldChecker{held: map[int64]int64{1: 42}}
	svc := NewService(repo, nil, nil, ServiceConfig{}, nil)
	svc.SetHoldChecker(checker)

	_, err := svc.PostAdjustment(context.Background(), AdjustmentInput{Code: "P-1", WarehouseID: 1, ProductID: 1, Qty: 3, UnitCost: 10})
	require.NoError(t, err)
	require.Empty(t, checker.calls)
}

func TestTransferOutLegNeverCallsHoldChecker(t *testing.T) {
	repo := newMemoryRepo()
	seedBalance(repo, 1, 1, 5)
	checker := &fakeHoldChecker{held: map[int64]int64{1: 42}}
	svc := NewService(repo, nil, nil, ServiceConfig{}, nil)
	svc.SetHoldChecker(checker)

	_, _, err := svc.PostTransferTx(context.Background(), &fakePgxTx{}, TransferInput{Code: "T-1", SrcWarehouse: 1, DstWarehouse: 2, ProductID: 1, Qty: 2, UnitCost: 10})
	require.NoError(t, err)
	require.Empty(t, checker.calls)
}

func TestStockTakeSkipsHoldCheck(t *testing.T) {
	repo := newMemoryRepo()
	seedBalance(repo, 1, 1, 5)
	checker := &fakeHoldChecker{held: map[int64]int64{1: 42}}
	svc := NewService(repo, nil, nil, ServiceConfig{}, nil)
	svc.SetHoldChecker(checker)

	repo.takes[9] = StockTake{ID: 9, Number: "ST-9", WarehouseID: 1, Status: StockTakeStatusDraft, Lines: []StockTakeLine{{ProductID: 1, VarianceQty: -2}}}
	require.NoError(t, svc.PostStockTake(context.Background(), 9, 3))
	require.Empty(t, checker.calls)
	require.InDelta(t, 3, repo.balances[key(1, 1)].Qty, 1e-9)
	require.Equal(t, StockTakeStatusPosted, repo.takes[9].Status)
}

func TestCheckOutboundHolds(t *testing.T) {
	inputs := []AdjustmentInput{
		{WarehouseID: 1, ProductID: 7, Qty: 2},  // inbound: never checked
		{WarehouseID: 1, ProductID: 1, Qty: -1}, // free
		{WarehouseID: 1, ProductID: 2, Qty: -1}, // first held
		{WarehouseID: 1, ProductID: 3, Qty: -1}, // also held, not reached
	}

	svc := NewService(newMemoryRepo(), nil, nil, ServiceConfig{}, nil)
	require.False(t, svc.HoldCheckerConfigured())
	require.NoError(t, svc.CheckOutboundHolds(context.Background(), inputs))

	checker := &fakeHoldChecker{held: map[int64]int64{2: 20, 3: 30}}
	svc.SetHoldChecker(checker)
	err := svc.CheckOutboundHolds(context.Background(), inputs)
	var qh *QualityHoldError
	require.True(t, errors.As(err, &qh))
	require.Equal(t, int64(20), qh.HoldID)
	require.Equal(t, []holdCall{{productID: 1, warehouseID: 1}, {productID: 2, warehouseID: 1}}, checker.calls)
	require.Nil(t, checker.calls[0].tx, "the pre-check runs on the pool")
}

// pgxTxMemoryRepo hands out a TxRepository that exposes a caller pgx.Tx the
// way the real txRepo does, so the checker can be seen running inside it.
type pgxTxMemoryRepo struct {
	*memoryRepo
	tx pgx.Tx
}

type pgxMemoryTx struct {
	*memoryTx
	tx pgx.Tx
}

func (t *pgxMemoryTx) PGXTx() pgx.Tx { return t.tx }

func (r *pgxTxMemoryRepo) WithTx(ctx context.Context, fn func(context.Context, TxRepository) error) error {
	return fn(ctx, &pgxMemoryTx{memoryTx: &memoryTx{repo: r.memoryRepo}, tx: r.tx})
}

func TestHoldCheckRunsInsideTheStockTransaction(t *testing.T) {
	inner := newMemoryRepo()
	seedBalance(inner, 1, 1, 5)
	stockTx := &fakePgxTx{}
	checker := &fakeHoldChecker{}
	svc := NewService(&pgxTxMemoryRepo{memoryRepo: inner, tx: stockTx}, nil, nil, ServiceConfig{}, nil)
	svc.SetHoldChecker(checker)

	_, err := svc.PostAdjustment(context.Background(), AdjustmentInput{Code: "IN-1", WarehouseID: 1, ProductID: 1, Qty: -1})
	require.NoError(t, err)
	require.Len(t, checker.calls, 1)
	require.Same(t, stockTx, checker.calls[0].tx)
}

// TestNilHoldCheckerKeepsBehaviour is the regression guard for the bounded
// release profiles: with no checker the same negative adjustment succeeds and
// the repository sees exactly the calls it saw before holds existed.
func TestNilHoldCheckerKeepsBehaviour(t *testing.T) {
	run := func(svc *Service, repo *memoryRepo) ([]string, float64, error) {
		_, err := svc.PostAdjustment(context.Background(), AdjustmentInput{Code: "N-1", WarehouseID: 1, ProductID: 1, Qty: -1})
		return repo.events, repo.balances[key(1, 1)].Qty, err
	}

	baseRepo := newMemoryRepo()
	seedBalance(baseRepo, 1, 1, 5)
	baseEvents, baseQty, err := run(NewService(baseRepo, nil, nil, ServiceConfig{}, nil), baseRepo)
	require.NoError(t, err)

	repo := newMemoryRepo()
	seedBalance(repo, 1, 1, 5)
	svc := NewService(repo, nil, nil, ServiceConfig{}, nil)
	svc.SetHoldChecker(nil)
	require.False(t, svc.HoldCheckerConfigured())
	events, qty, err := run(svc, repo)
	require.NoError(t, err)
	require.Equal(t, baseEvents, events)
	require.Equal(t, []string{"tx:N-1"}, events)
	require.InDelta(t, baseQty, qty, 1e-9)
	require.InDelta(t, 4, qty, 1e-9)
}
