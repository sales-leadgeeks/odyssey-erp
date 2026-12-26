package orders

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

// stagedTx is the pgx.Tx the transition fake hands out through PGXTx: the
// fake inventory stages its movements on it and they only become visible
// (transitionRepo.stockMoved) when the transaction commits.
type stagedTx struct {
	pgx.Tx
	moves []InventoryItem
}

// transitionRepo serves one delivery order or return and runs every
// transaction for real: changes are staged on the tx and applied on commit
// only, so a rolled-back transaction leaves the fake's state unchanged.
type transitionRepo struct {
	returnRepoFake
	statusErr    error   // returned by UpdateStatus / UpdateReturnStatus
	lockedStatus *Status // LockDeliveryOrder's answer; default the order's status

	isolation  []pgx.TxIsoLevel
	commits    int
	rollbacks  int
	log        []string // every tx call in order, committed or not
	from       [][]Status
	updates    []map[string]interface{}
	stockMoved []InventoryItem // committed stock movements
	lineQty    map[int64]float64

	// The sales order as Create reads it before its transaction, and the
	// status the transactions read under the line locks (default: the same
	// order, CONFIRMED).
	salesOrder  *SalesOrderInfo
	txSOStatus  string
	deliverable []DeliverableSOLine
	// open answers OpenDeliveryQuantities; nil: every line of the delivery
	// order with ample quantity and nothing reserved elsewhere.
	open []OpenDeliveryQuantity
	// txLines are the delivery order lines read under the locks; nil: the
	// order's lines.
	txLines  []Line
	inserted []Line
}

func (r *transitionRepo) GetSalesOrderDetails(context.Context, int64, int64) (*SalesOrderInfo, error) {
	if r.salesOrder != nil {
		return r.salesOrder, nil
	}
	return &SalesOrderInfo{ID: 33, CompanyID: 1, CustomerID: 2, Status: "CONFIRMED"}, nil
}

func (r *transitionRepo) GetDeliverableSOLines(context.Context, int64) ([]DeliverableSOLine, error) {
	return r.deliverable, nil
}

func (r *transitionRepo) WithTx(ctx context.Context, fn func(context.Context, TxRepository) error) error {
	return r.WithTxIsolation(ctx, pgx.RepeatableRead, fn)
}

func (r *transitionRepo) WithTxIsolation(ctx context.Context, level pgx.TxIsoLevel, fn func(context.Context, TxRepository) error) error {
	r.isolation = append(r.isolation, level)
	tx := &transitionTx{returnTxFake: returnTxFake{repo: &r.returnRepoFake}, r: r, pg: &stagedTx{}, lineQty: map[int64]float64{}}
	if err := fn(ctx, tx); err != nil {
		r.rollbacks++
		r.log = append(r.log, "rollback")
		return err
	}
	r.commits++
	r.log = append(r.log, "commit")
	tx.apply()
	return nil
}

type transitionTx struct {
	returnTxFake
	r            *transitionRepo
	pg           *stagedTx
	status       *Status
	notes        *string
	returnStatus *ReturnStatus
	lineQty      map[int64]float64
}

func (t *transitionTx) PGXTx() pgx.Tx { return t.pg }

func (t *transitionTx) LockSalesOrderLines(_ context.Context, salesOrderID int64) error {
	t.r.log = append(t.r.log, fmt.Sprintf("lock-so-lines:%d", salesOrderID))
	return nil
}

func (t *transitionTx) UnchangedSince(context.Context, int64, time.Time) error { return nil }
func (t *transitionTx) LockDeliveryOrder(context.Context, int64) (Status, error) {
	t.r.log = append(t.r.log, "lock-do")
	if t.r.lockedStatus != nil {
		return *t.r.lockedStatus, nil
	}
	return t.r.delivery.Status, nil
}

func (t *transitionTx) UpdateStatus(_ context.Context, _ int64, from []Status, to Status, updates map[string]interface{}) error {
	t.r.log = append(t.r.log, fmt.Sprintf("status:%v->%s", from, to))
	t.r.from = append(t.r.from, from)
	t.r.updates = append(t.r.updates, updates)
	if t.r.statusErr != nil {
		return t.r.statusErr
	}
	t.status = &to
	if line, ok := updates["notes"].(appendedLine); ok {
		// The SQL CASE of appendSetClauses.
		notes := string(line)
		if prev := t.r.delivery.Notes; prev != nil && *prev != "" {
			notes = *prev + "\n" + string(line)
		}
		t.notes = &notes
	}
	return nil
}

func (t *transitionTx) UpdateLineQuantity(_ context.Context, lineID int64, qty float64) error {
	t.r.log = append(t.r.log, fmt.Sprintf("line:%d=%g", lineID, qty))
	t.lineQty[lineID] = qty
	return nil
}

func (t *transitionTx) UpdateReturnStatus(_ context.Context, _ int64, from []ReturnStatus, to ReturnStatus, _ map[string]interface{}) error {
	t.r.log = append(t.r.log, fmt.Sprintf("return-status:%v->%s", from, to))
	if t.r.statusErr != nil {
		return t.r.statusErr
	}
	t.returnStatus = &to
	return nil
}

func (t *transitionTx) GetSalesOrderDetails(ctx context.Context, companyID, id int64) (*SalesOrderInfo, error) {
	t.r.log = append(t.r.log, "so-status")
	so, _ := t.r.GetSalesOrderDetails(ctx, companyID, id)
	info := *so
	if t.r.txSOStatus != "" {
		info.Status = t.r.txSOStatus
	}
	return &info, nil
}

func (t *transitionTx) GetDeliverableSOLines(context.Context, int64) ([]DeliverableSOLine, error) {
	t.r.log = append(t.r.log, "deliverable")
	return t.r.deliverable, nil
}

func (t *transitionTx) OpenDeliveryQuantities(_ context.Context, salesOrderID, excludeDeliveryOrderID int64) ([]OpenDeliveryQuantity, error) {
	t.r.log = append(t.r.log, fmt.Sprintf("open:%d/%d", salesOrderID, excludeDeliveryOrderID))
	if t.r.open != nil {
		return t.r.open, nil
	}
	var rows []OpenDeliveryQuantity
	for _, l := range t.r.deliverable {
		rows = append(rows, OpenDeliveryQuantity{SalesOrderLineID: l.SalesOrderLineID, Quantity: 100})
	}
	if t.r.delivery != nil {
		for _, l := range t.r.delivery.Lines {
			rows = append(rows, OpenDeliveryQuantity{SalesOrderLineID: l.SalesOrderLineID, Quantity: 100})
		}
	}
	return rows, nil
}

func (t *transitionTx) GetLines(context.Context, int64) ([]Line, error) {
	t.r.log = append(t.r.log, "do-lines")
	if t.r.txLines != nil {
		return t.r.txLines, nil
	}
	return t.r.delivery.Lines, nil
}

func (t *transitionTx) CreateDeliveryOrder(context.Context, DeliveryOrder) (int64, error) {
	t.r.log = append(t.r.log, "create-do")
	return 10, nil
}

func (t *transitionTx) InsertLine(_ context.Context, line Line) (int64, error) {
	t.r.log = append(t.r.log, fmt.Sprintf("insert-line:%d", line.SalesOrderLineID))
	t.r.inserted = append(t.r.inserted, line)
	return 1, nil
}

func (t *transitionTx) DeleteLines(context.Context, int64) error {
	t.r.log = append(t.r.log, "delete-lines")
	return nil
}

func (t *transitionTx) UpdateDeliveryOrder(context.Context, int64, map[string]interface{}) error {
	t.r.log = append(t.r.log, "update-do")
	return nil
}

func (t *transitionTx) apply() {
	if t.status != nil {
		t.r.delivery.Status = *t.status
	}
	if t.notes != nil {
		t.r.delivery.Notes = t.notes
	}
	if t.returnStatus != nil {
		t.r.returned.Status = *t.returnStatus
	}
	if t.r.lineQty == nil {
		t.r.lineQty = map[int64]float64{}
	}
	for id, qty := range t.lineQty {
		t.r.lineQty[id] = qty
	}
	t.r.stockMoved = append(t.r.stockMoved, t.pg.moves...)
}

// txInventory stages movements on the caller's transaction and can fail on
// the n-th item of a call.
type txInventory struct {
	r       *transitionRepo
	failAt  int // 1-based item index that fails; 0 never
	calls   int
	seenTx  []pgx.Tx
	audited []InventoryItem
}

func (f *txInventory) move(kind string, tx pgx.Tx, items []InventoryItem) error {
	f.calls++
	f.seenTx = append(f.seenTx, tx)
	f.r.log = append(f.r.log, kind)
	staged, inTx := tx.(*stagedTx)
	for i, item := range items {
		if f.failAt == i+1 {
			return errors.New("inventory: insufficient stock")
		}
		if !inTx {
			// Moved outside any transaction: committed at once.
			f.r.stockMoved = append(f.r.stockMoved, item)
			continue
		}
		staged.moves = append(staged.moves, item)
	}
	return nil
}

func (f *txInventory) ReduceTx(_ context.Context, tx pgx.Tx, items []InventoryItem) error {
	return f.move("reduce", tx, items)
}
func (f *txInventory) RestockTx(_ context.Context, tx pgx.Tx, items []InventoryItem) error {
	return f.move("restock", tx, items)
}
func (f *txInventory) AuditReduce(_ context.Context, items []InventoryItem) {
	f.r.log = append(f.r.log, "audit-reduce")
	f.audited = append(f.audited, items...)
}
func (f *txInventory) AuditRestock(_ context.Context, items []InventoryItem) {
	f.r.log = append(f.r.log, "audit-restock")
	f.audited = append(f.audited, items...)
}
func (*txInventory) CheckAvailability(context.Context, int64, int64) (float64, error) {
	return 1e9, nil
}

func twoLineOrder(status Status) *DeliveryOrder {
	notes := "pack fragile"
	return &DeliveryOrder{ID: 10, CompanyID: 1, SalesOrderID: 33, DocNumber: "DO-210001-00001", Status: status, WarehouseID: 4, Notes: &notes,
		Lines: []Line{{ID: 7, SalesOrderLineID: 70, ProductID: 9, QuantityToDeliver: 2, UnitPrice: 30}, {ID: 8, SalesOrderLineID: 80, ProductID: 5, QuantityToDeliver: 1, UnitPrice: 40}}}
}

func newTransitionService(repo *transitionRepo) (*Service, *txInventory) {
	stock := &txInventory{r: repo}
	svc := NewService(repo)
	svc.SetInventory(stock)
	return svc, stock
}

// TestConfirmMovesStockInsideStatusTx: Confirm locks the sales order lines,
// conditionally moves DRAFT to CONFIRMED and reduces stock (one item per line
// with its own code) on the same READ COMMITTED transaction; the audit runs
// only after the commit.
func TestConfirmMovesStockInsideStatusTx(t *testing.T) {
	repo := &transitionRepo{returnRepoFake: returnRepoFake{delivery: twoLineOrder(StatusDraft)}}
	svc, stock := newTransitionService(repo)

	do, err := svc.Confirm(context.Background(), 10, 1, 3)
	require.NoError(t, err)
	require.Equal(t, StatusConfirmed, do.Status)
	require.Equal(t, []pgx.TxIsoLevel{pgx.ReadCommitted}, repo.isolation)
	require.Equal(t, []string{"lock-so-lines:33", "status:[DRAFT]->CONFIRMED", "do-lines", "so-status", "open:33/10", "reduce", "commit", "audit-reduce"}, repo.log)
	require.Len(t, stock.seenTx, 1)
	require.NotNil(t, stock.seenTx[0], "stock moves on the status transaction")
	require.Len(t, repo.stockMoved, 2)
	require.Equal(t, "DO-DO-210001-00001-C-7", repo.stockMoved[0].Code)
	require.Equal(t, "DO-DO-210001-00001-C-8", repo.stockMoved[1].Code)
	require.Equal(t, 2.0, repo.stockMoved[0].Quantity)
	require.Len(t, stock.audited, 2)
}

// TestConfirmStatusChangedMovesNoStock: a concurrent action changed the
// status, so the conditional update matches nothing; Confirm returns
// ErrStatusChanged and never reaches the inventory.
func TestConfirmStatusChangedMovesNoStock(t *testing.T) {
	repo := &transitionRepo{returnRepoFake: returnRepoFake{delivery: twoLineOrder(StatusDraft)}, statusErr: ErrStatusChanged}
	svc, stock := newTransitionService(repo)

	_, err := svc.Confirm(context.Background(), 10, 1, 3)
	require.ErrorIs(t, err, ErrStatusChanged)
	require.Zero(t, stock.calls, "no ReduceTx after a lost status race")
	require.Equal(t, 1, repo.rollbacks)
	require.Empty(t, repo.stockMoved)
	require.Empty(t, stock.audited)
}

// TestConfirmRollsBackWhenSecondItemFails: the inventory fails on line 2;
// the whole transaction rolls back, so the order stays DRAFT, line 1's stock
// did not move and nothing is audited.
func TestConfirmRollsBackWhenSecondItemFails(t *testing.T) {
	repo := &transitionRepo{returnRepoFake: returnRepoFake{delivery: twoLineOrder(StatusDraft)}}
	svc, stock := newTransitionService(repo)
	stock.failAt = 2

	_, err := svc.Confirm(context.Background(), 10, 1, 3)
	require.ErrorContains(t, err, "insufficient stock")
	require.Equal(t, 0, repo.commits)
	require.Equal(t, 1, repo.rollbacks)
	require.Equal(t, StatusDraft, repo.delivery.Status, "no status change is visible")
	require.Empty(t, repo.stockMoved, "line 1 must not be reduced")
	require.Empty(t, stock.audited, "no audit for a rolled-back movement")
	require.NotContains(t, repo.log, "audit-reduce")
}

// TestCancelInTransitRefused: IN_TRANSIT is not cancellable (CanCancel), and
// nothing is written.
func TestCancelInTransitRefused(t *testing.T) {
	repo := &transitionRepo{returnRepoFake: returnRepoFake{delivery: twoLineOrder(StatusInTransit)}}
	svc, stock := newTransitionService(repo)

	_, err := svc.Cancel(context.Background(), 10, 1, CancelRequest{Reason: "customer changed the order", CancelledBy: 3})
	require.ErrorIs(t, err, ErrCannotCancel)
	require.Empty(t, repo.isolation, "no transaction")
	require.Zero(t, stock.calls)
}

// TestCancelAppendsReasonAndKeepsNotes: the reason is appended to the
// existing notes instead of overwriting them, and the conditional update
// accepts DRAFT or CONFIRMED only.
func TestCancelAppendsReasonAndKeepsNotes(t *testing.T) {
	repo := &transitionRepo{returnRepoFake: returnRepoFake{delivery: twoLineOrder(StatusDraft)}}
	svc, stock := newTransitionService(repo)

	do, err := svc.Cancel(context.Background(), 10, 1, CancelRequest{Reason: "customer changed the order", CancelledBy: 3})
	require.NoError(t, err)
	require.Equal(t, StatusCancelled, do.Status)
	require.Equal(t, [][]Status{{StatusDraft, StatusConfirmed}}, repo.from)
	require.Equal(t, appendedLine("Cancelled: customer changed the order"), repo.updates[0]["notes"])
	require.NotNil(t, do.Notes)
	require.Equal(t, "pack fragile\nCancelled: customer changed the order", *do.Notes)
	require.Zero(t, stock.calls, "a DRAFT order moved no stock, so nothing is restocked")
}

// TestCancelConfirmedRestocksInsideTx: cancelling a CONFIRMED order resets
// its lines and restocks one item per line (own code) in the same
// transaction, in the global lock order; the audit follows the commit.
func TestCancelConfirmedRestocksInsideTx(t *testing.T) {
	repo := &transitionRepo{returnRepoFake: returnRepoFake{delivery: twoLineOrder(StatusConfirmed)}}
	svc, stock := newTransitionService(repo)

	_, err := svc.Cancel(context.Background(), 10, 1, CancelRequest{Reason: "customer changed the order", CancelledBy: 3})
	require.NoError(t, err)
	require.Equal(t, []pgx.TxIsoLevel{pgx.ReadCommitted}, repo.isolation)
	require.Equal(t, []string{"lock-so-lines:33", "lock-do", "status:[DRAFT CONFIRMED]->CANCELLED", "line:7=0", "line:8=0", "restock", "commit", "audit-restock"}, repo.log)
	require.Len(t, repo.stockMoved, 2)
	require.Equal(t, "DO-DO-210001-00001-X-7", repo.stockMoved[0].Code)
	require.Equal(t, "DO-DO-210001-00001-X-8", repo.stockMoved[1].Code)
	require.Equal(t, 2.0, repo.stockMoved[0].Quantity, "restock quantities are positive")
	require.Len(t, stock.audited, 2)
}

// TestCancelRefusesStatusMovedSinceRead: the order was DRAFT when read but a
// concurrent Confirm committed before Cancel took its locks. Cancelling it
// as DRAFT would skip the restock of the stock Confirm reduced, so Cancel
// returns ErrStatusChanged and writes nothing.
func TestCancelRefusesStatusMovedSinceRead(t *testing.T) {
	confirmed := StatusConfirmed
	repo := &transitionRepo{returnRepoFake: returnRepoFake{delivery: twoLineOrder(StatusDraft)}, lockedStatus: &confirmed}
	svc, stock := newTransitionService(repo)

	_, err := svc.Cancel(context.Background(), 10, 1, CancelRequest{Reason: "customer changed the order", CancelledBy: 3})
	require.ErrorIs(t, err, ErrStatusChanged)
	require.Equal(t, 1, repo.rollbacks)
	require.Empty(t, repo.from, "no status update")
	require.Zero(t, stock.calls)
}

// TestReturnConfirmRestockFailureLeavesStatus: a RestockTx failure rolls the
// return's status change back with it; no compensation movement is posted.
func TestReturnConfirmRestockFailureLeavesStatus(t *testing.T) {
	repo := &transitionRepo{returnRepoFake: returnRepoFake{returned: &ReturnDeliveryOrder{ID: 1, CompanyID: 1, Number: "RDO-1", WarehouseID: 4, Status: ReturnStatusDraft,
		Lines: []ReturnLine{{ID: 21, ProductID: 9, QuantityReturned: 2, UnitPrice: 30}, {ID: 22, ProductID: 5, QuantityReturned: 1, UnitPrice: 40}}}}}
	svc, stock := newTransitionService(repo)
	stock.failAt = 2

	_, err := svc.ConfirmReturnDeliveryOrder(context.Background(), 1, 1, 3)
	require.ErrorContains(t, err, "insufficient stock")
	require.Equal(t, ReturnStatusDraft, repo.returned.Status)
	require.Equal(t, 1, stock.calls, "one RestockTx, no compensating call")
	require.Empty(t, repo.stockMoved)
	require.Empty(t, stock.audited)
	require.Equal(t, []string{"return-status:[DRAFT]->CONFIRMED", "restock", "rollback"}, repo.log)
}

// TestReturnConfirmCancelMoveStockInsideTx: return confirm restocks and
// return cancel reverses it, one item per return line with its own code,
// each on its status transaction.
func TestReturnConfirmCancelMoveStockInsideTx(t *testing.T) {
	repo := &transitionRepo{returnRepoFake: returnRepoFake{returned: &ReturnDeliveryOrder{ID: 1, CompanyID: 1, Number: "RDO-1", WarehouseID: 4, Status: ReturnStatusDraft,
		Lines: []ReturnLine{{ID: 21, ProductID: 9, QuantityReturned: 2, UnitPrice: 30}, {ID: 22, ProductID: 5, QuantityReturned: 1, UnitPrice: 40}}}}}
	svc, stock := newTransitionService(repo)

	rdo, err := svc.ConfirmReturnDeliveryOrder(context.Background(), 1, 1, 3)
	require.NoError(t, err)
	require.Equal(t, ReturnStatusConfirmed, rdo.Status)
	rdo, err = svc.CancelReturnDeliveryOrder(context.Background(), 1, 1, 3, "booked in error")
	require.NoError(t, err)
	require.Equal(t, ReturnStatusCancelled, rdo.Status)

	require.Equal(t, []pgx.TxIsoLevel{pgx.ReadCommitted, pgx.ReadCommitted}, repo.isolation)
	require.Equal(t, []string{
		"return-status:[DRAFT]->CONFIRMED", "restock", "commit", "audit-restock",
		"return-status:[CONFIRMED]->CANCELLED", "reduce", "commit", "audit-reduce",
	}, repo.log)
	codes := make([]string, 0, len(repo.stockMoved))
	for _, m := range repo.stockMoved {
		codes = append(codes, m.Code)
	}
	require.Equal(t, []string{"RDO-RDO-1-C-21", "RDO-RDO-1-C-22", "RDO-RDO-1-X-21", "RDO-RDO-1-X-22"}, codes)
	require.Len(t, stock.audited, 4)
}

// TestGuardedTransitionsRunAtReadCommitted: MarkInTransit and MarkDelivered
// use READ COMMITTED and a status predicate; MarkDelivered takes the sales
// order line lock first.
func TestGuardedTransitionsRunAtReadCommitted(t *testing.T) {
	repo := &transitionRepo{returnRepoFake: returnRepoFake{delivery: twoLineOrder(StatusConfirmed)}}
	svc, _ := newTransitionService(repo)

	_, err := svc.MarkInTransit(context.Background(), 10, 1, MarkInTransitRequest{})
	require.NoError(t, err)
	_, err = svc.MarkDelivered(context.Background(), 10, 1, MarkDeliveredRequest{DeliveredAt: time.Now()})
	require.NoError(t, err)
	require.Equal(t, []pgx.TxIsoLevel{pgx.ReadCommitted, pgx.ReadCommitted}, repo.isolation)
	require.Equal(t, []string{
		"status:[CONFIRMED]->IN_TRANSIT", "commit",
		"lock-so-lines:33", "status:[IN_TRANSIT]->DELIVERED", "line:7=2", "line:8=1", "commit",
	}, repo.log)
}
