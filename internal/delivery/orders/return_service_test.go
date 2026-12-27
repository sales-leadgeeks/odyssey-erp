package orders

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type returnRepoFake struct {
	delivery         *DeliveryOrder
	returnedQuantity float64
	hasCreditNote    bool
	returned         *ReturnDeliveryOrder
	// lockedReturnStatus is LockReturnDeliveryOrder's answer; default the
	// return's status.
	lockedReturnStatus *ReturnStatus
	// calls records the return-path repository calls in order.
	calls []string
}

func (r *returnRepoFake) GetByID(_ context.Context, companyID, _ int64) (*DeliveryOrder, error) {
	if r.delivery != nil && r.delivery.CompanyID != companyID {
		return nil, ErrNotFound
	}
	return r.delivery, nil
}
func (r *returnRepoFake) GetByDocNumber(context.Context, int64, string) (*DeliveryOrder, error) {
	return nil, nil
}
func (r *returnRepoFake) GetWithDetails(context.Context, int64, int64) (*WithDetails, error) {
	return nil, nil
}
func (r *returnRepoFake) GetLinesWithDetails(context.Context, int64) ([]LineWithDetails, error) {
	return nil, nil
}
func (r *returnRepoFake) List(context.Context, ListRequest) ([]WithDetails, int, error) {
	return nil, 0, nil
}
func (r *returnRepoFake) GetDeliverableSOLines(context.Context, int64) ([]DeliverableSOLine, error) {
	return nil, nil
}
func (r *returnRepoFake) GetReturnByID(_ context.Context, companyID, _ int64) (*ReturnDeliveryOrder, error) {
	if r.returned != nil && r.returned.CompanyID != companyID {
		return nil, ErrNotFound
	}
	return r.returned, nil
}
func (r *returnRepoFake) ListReturns(context.Context, ListReturnRequest) ([]ReturnDeliveryOrderWithDetails, int, error) {
	return nil, 0, nil
}
func (r *returnRepoFake) GetReturnedQuantity(context.Context, int64) (float64, error) {
	r.calls = append(r.calls, "pool-returned-quantity")
	return r.returnedQuantity, nil
}
func (r *returnRepoFake) HasCreditNoteForReturn(context.Context, int64) (bool, error) {
	r.calls = append(r.calls, "pool-has-credit-note")
	return r.hasCreditNote, nil
}
func (r *returnRepoFake) GenerateDocNumber(context.Context, int64, time.Time) (string, error) {
	return "DO", nil
}
func (r *returnRepoFake) GetSalesOrderDetails(context.Context, int64, int64) (*SalesOrderInfo, error) {
	return nil, nil
}
func (r *returnRepoFake) CheckWarehouseExists(context.Context, int64) (bool, error) { return true, nil }

// WarehouseBelongsToCompany: warehouses 1-99 belong to company 1; 0 and others to
// no company the tests use.
func (r *returnRepoFake) WarehouseBelongsToCompany(_ context.Context, warehouseID, companyID int64) (bool, error) {
	return companyID == 1 && warehouseID > 0 && warehouseID < 100, nil
}
func (r *returnRepoFake) GenerateReturnDocNumber(context.Context, int64, time.Time) (string, error) {
	return "RDO-1", nil
}
func (r *returnRepoFake) WithTx(ctx context.Context, fn func(context.Context, TxRepository) error) error {
	return fn(ctx, &returnTxFake{repo: r})
}
func (r *returnRepoFake) WithTxIsolation(ctx context.Context, _ pgx.TxIsoLevel, fn func(context.Context, TxRepository) error) error {
	return fn(ctx, &returnTxFake{repo: r})
}

type returnTxFake struct{ repo *returnRepoFake }

func (*returnTxFake) PGXTx() pgx.Tx                                                   { return nil }
func (*returnTxFake) LockSalesOrderLines(context.Context, int64) error                { return nil }
func (t *returnTxFake) UnchangedSince(context.Context, int64, int64, time.Time) error { return nil }
func (t *returnTxFake) LockDeliveryOrder(context.Context, int64, int64) (Status, error) {
	if t.repo.delivery == nil {
		return "", ErrNotFound
	}
	return t.repo.delivery.Status, nil
}

func (t *returnTxFake) GetSalesOrderDetails(ctx context.Context, companyID, id int64) (*SalesOrderInfo, error) {
	return t.repo.GetSalesOrderDetails(ctx, companyID, id)
}
func (*returnTxFake) GetDeliverableSOLines(context.Context, int64) ([]DeliverableSOLine, error) {
	return nil, nil
}
func (*returnTxFake) OpenDeliveryQuantities(context.Context, int64, int64) ([]OpenDeliveryQuantity, error) {
	return nil, nil
}
func (t *returnTxFake) GetLines(context.Context, int64) ([]Line, error) {
	if t.repo.delivery == nil {
		return nil, nil
	}
	return t.repo.delivery.Lines, nil
}

func (*returnTxFake) CreateDeliveryOrder(context.Context, DeliveryOrder) (int64, error) {
	return 0, nil
}
func (*returnTxFake) InsertLine(context.Context, Line) (int64, error) { return 0, nil }
func (*returnTxFake) UpdateStatus(context.Context, int64, int64, []Status, Status, map[string]interface{}) error {
	return nil
}
func (*returnTxFake) DeleteLines(context.Context, int64) error                 { return nil }
func (*returnTxFake) UpdateLineQuantity(context.Context, int64, float64) error { return nil }
func (t *returnTxFake) CreateReturnDeliveryOrder(_ context.Context, returned ReturnDeliveryOrder) (int64, error) {
	t.repo.calls = append(t.repo.calls, "create-return")
	returned.ID = 1
	t.repo.returned = &returned
	return 1, nil
}
func (t *returnTxFake) InsertReturnLine(_ context.Context, line ReturnLine) (int64, error) {
	t.repo.calls = append(t.repo.calls, "insert-return-line")
	line.ID = 1
	t.repo.returned.Lines = append(t.repo.returned.Lines, line)
	return 1, nil
}
func (t *returnTxFake) UpdateReturnStatus(_ context.Context, _, _ int64, from []ReturnStatus, status ReturnStatus, _ map[string]interface{}) error {
	t.repo.calls = append(t.repo.calls, fmt.Sprintf("return-status:%v->%s", from, status))
	t.repo.returned.Status = status
	return nil
}
func (*returnTxFake) DeleteReturnLines(context.Context, int64) error { return nil }

func (t *returnTxFake) LockDeliveryOrderLines(_ context.Context, deliveryOrderID int64) error {
	t.repo.calls = append(t.repo.calls, fmt.Sprintf("lock-do-lines:%d", deliveryOrderID))
	return nil
}

// ReturnedQuantities answers every line of the delivery with its delivered
// quantity and returnedQuantity already returned.
func (t *returnTxFake) ReturnedQuantities(_ context.Context, deliveryOrderID int64) ([]ReturnedQuantity, error) {
	t.repo.calls = append(t.repo.calls, fmt.Sprintf("returned-quantities:%d", deliveryOrderID))
	var out []ReturnedQuantity
	if t.repo.delivery != nil {
		for _, line := range t.repo.delivery.Lines {
			out = append(out, ReturnedQuantity{DeliveryOrderLineID: line.ID, QuantityDelivered: line.QuantityDelivered, QuantityReturned: t.repo.returnedQuantity})
		}
	}
	return out, nil
}

func (t *returnTxFake) LockReturnDeliveryOrder(_ context.Context, companyID, id int64) (ReturnStatus, error) {
	t.repo.calls = append(t.repo.calls, fmt.Sprintf("lock-return:%d", id))
	if t.repo.returned == nil || t.repo.returned.CompanyID != companyID {
		return "", ErrNotFound
	}
	if t.repo.lockedReturnStatus != nil {
		return *t.repo.lockedReturnStatus, nil
	}
	return t.repo.returned.Status, nil
}

func (t *returnTxFake) HasCreditNoteForReturn(_ context.Context, id int64) (bool, error) {
	t.repo.calls = append(t.repo.calls, fmt.Sprintf("has-credit-note:%d", id))
	return t.repo.hasCreditNote, nil
}

// inventoryFake records every stock movement and reports ample stock, so a
// test that expects no movement fails on the recorded call, not on a
// stock shortage.
type inventoryFake struct{ reduced, restocked []InventoryItem }

func (f *inventoryFake) ReduceTx(_ context.Context, _ pgx.Tx, items []InventoryItem) error {
	f.reduced = append(f.reduced, items...)
	return nil
}
func (f *inventoryFake) RestockTx(_ context.Context, _ pgx.Tx, items []InventoryItem) error {
	f.restocked = append(f.restocked, items...)
	return nil
}
func (*inventoryFake) AuditReduce(context.Context, []InventoryItem)                      {}
func (*inventoryFake) AuditRestock(context.Context, []InventoryItem)                     {}
func (*inventoryFake) StillFreeTx(context.Context, pgx.Tx, int64, []InventoryItem) error { return nil }

func (f *inventoryFake) CheckAvailability(context.Context, int64, int64) (float64, error) {
	return 1e9, nil
}

func TestCreateReturnRejectsCumulativeQuantityAboveDelivered(t *testing.T) {
	repo := &returnRepoFake{returnedQuantity: 4, delivery: &DeliveryOrder{ID: 10, CompanyID: 1, CustomerID: 2, Status: StatusDelivered, WarehouseID: 4, Lines: []Line{{ID: 7, ProductID: 9, QuantityDelivered: 5}}}}
	service := NewService(repo)

	_, err := service.CreateReturnDeliveryOrder(context.Background(), CreateReturnRequest{CompanyID: 1, OriginalDeliveryOrderID: 10, ReturnDate: time.Now(), Lines: []CreateReturnLineReq{{DeliveryOrderLineID: 7, ProductID: 9, QuantityReturned: 2}}}, 3)
	require.ErrorIs(t, err, ErrReturnExceedsDelivered)
	// The check runs under the line locks, before anything is written.
	require.Equal(t, []string{"lock-do-lines:10", "returned-quantities:10"}, repo.calls)
}

// TestCreateReturnLocksLinesBeforeSum: the cumulative returned quantity is
// summed inside the transaction after the delivery order's lines are
// locked, so concurrent returns of the same delivery are serialized and the
// later one sees what the earlier committed.
func TestCreateReturnLocksLinesBeforeSum(t *testing.T) {
	repo := &returnRepoFake{returnedQuantity: 3, delivery: &DeliveryOrder{ID: 10, CompanyID: 1, CustomerID: 2, Status: StatusDelivered, WarehouseID: 4, Lines: []Line{{ID: 7, ProductID: 9, QuantityDelivered: 5}}}}
	_, err := NewService(repo).CreateReturnDeliveryOrder(context.Background(), CreateReturnRequest{CompanyID: 1, OriginalDeliveryOrderID: 10, ReturnDate: time.Now(),
		Lines: []CreateReturnLineReq{{DeliveryOrderLineID: 7, ProductID: 9, QuantityReturned: 2}}}, 3)
	require.NoError(t, err)
	require.Equal(t, []string{"lock-do-lines:10", "returned-quantities:10", "create-return", "insert-return-line"}, repo.calls)
}

// TestCreateReturnCumulativeCountsDuplicateRequestLines: two request lines
// for the same delivery line add up against what is already returned.
func TestCreateReturnCumulativeCountsDuplicateRequestLines(t *testing.T) {
	repo := &returnRepoFake{returnedQuantity: 2, delivery: &DeliveryOrder{ID: 10, CompanyID: 1, CustomerID: 2, Status: StatusDelivered, WarehouseID: 4, Lines: []Line{{ID: 7, ProductID: 9, QuantityDelivered: 5}}}}
	_, err := NewService(repo).CreateReturnDeliveryOrder(context.Background(), CreateReturnRequest{CompanyID: 1, OriginalDeliveryOrderID: 10, ReturnDate: time.Now(),
		Lines: []CreateReturnLineReq{{DeliveryOrderLineID: 7, ProductID: 9, QuantityReturned: 2}, {DeliveryOrderLineID: 7, ProductID: 9, QuantityReturned: 2}}}, 3)
	require.ErrorIs(t, err, ErrReturnExceedsDelivered)
	require.NotContains(t, repo.calls, "create-return")
}

// TestMapReturnQuantityError: the over-return exception of the trigger
// enforce_return_delivery_quantity (P0001 with its message) becomes
// ErrReturnExceedsDelivered; other errors pass through unchanged.
func TestMapReturnQuantityError(t *testing.T) {
	trigger := &pgconn.PgError{Code: "P0001", Message: "cumulative returned quantity exceeds delivered quantity"}
	require.ErrorIs(t, mapReturnQuantityError(trigger), ErrReturnExceedsDelivered)
	require.ErrorIs(t, mapReturnQuantityError(fmt.Errorf("insert return line: %w", trigger)), ErrReturnExceedsDelivered)

	other := &pgconn.PgError{Code: "P0001", Message: "some other raise"}
	require.Same(t, other, mapReturnQuantityError(other))
	unique := &pgconn.PgError{Code: "23505", Message: "cumulative returned quantity exceeds delivered quantity"}
	require.Same(t, unique, mapReturnQuantityError(unique))
	plain := errors.New("boom")
	require.Equal(t, plain, mapReturnQuantityError(plain))
	require.NoError(t, mapReturnQuantityError(nil))
}

// TestCancelReturnLocksBeforeCreditNoteCheck: return cancel locks the
// return row first, then checks for a live credit note in the same
// transaction, then changes the status.
func TestCancelReturnLocksBeforeCreditNoteCheck(t *testing.T) {
	t.Run("credit note refuses", func(t *testing.T) {
		repo := &returnRepoFake{hasCreditNote: true, returned: &ReturnDeliveryOrder{ID: 1, CompanyID: 1, Number: "RDO-9", WarehouseID: 4, Status: ReturnStatusConfirmed, Lines: []ReturnLine{{ProductID: 9, QuantityReturned: 2}}}}
		stock := &inventoryFake{}
		service := NewService(repo)
		service.SetInventory(stock)
		_, err := service.CancelReturnDeliveryOrder(context.Background(), 1, 1, 3, "customer rejected")
		require.ErrorContains(t, err, "active credit note")
		require.Equal(t, []string{"lock-return:1", "has-credit-note:1"}, repo.calls)
		require.Empty(t, stock.reduced)
	})
	t.Run("no credit note cancels", func(t *testing.T) {
		repo := &returnRepoFake{returned: &ReturnDeliveryOrder{ID: 1, CompanyID: 1, Number: "RDO-9", WarehouseID: 4, Status: ReturnStatusConfirmed, Lines: []ReturnLine{{ProductID: 9, QuantityReturned: 2}}}}
		stock := &inventoryFake{}
		service := NewService(repo)
		service.SetInventory(stock)
		_, err := service.CancelReturnDeliveryOrder(context.Background(), 1, 1, 3, "customer rejected")
		require.NoError(t, err)
		require.Equal(t, []string{"lock-return:1", "has-credit-note:1", "return-status:[CONFIRMED]->CANCELLED"}, repo.calls)
		require.Len(t, stock.reduced, 1)
	})
	t.Run("status changed under the lock", func(t *testing.T) {
		draft := ReturnStatusDraft
		repo := &returnRepoFake{lockedReturnStatus: &draft, returned: &ReturnDeliveryOrder{ID: 1, CompanyID: 1, Number: "RDO-9", WarehouseID: 4, Status: ReturnStatusConfirmed, Lines: []ReturnLine{{ProductID: 9, QuantityReturned: 2}}}}
		stock := &inventoryFake{}
		service := NewService(repo)
		service.SetInventory(stock)
		_, err := service.CancelReturnDeliveryOrder(context.Background(), 1, 1, 3, "customer rejected")
		require.ErrorIs(t, err, ErrStatusChanged)
		require.Equal(t, []string{"lock-return:1"}, repo.calls)
		require.Empty(t, stock.reduced)
	})
}

func TestConfirmReturnRestocksSelectedWarehouse(t *testing.T) {
	warehouseID := int64(8)
	repo := &returnRepoFake{returned: &ReturnDeliveryOrder{ID: 1, CompanyID: 1, Number: "RDO-1", WarehouseID: 4, Status: ReturnStatusDraft, Lines: []ReturnLine{{ProductID: 9, QuantityReturned: 2, UnitPrice: 30, RestockWarehouseID: &warehouseID}}}}
	stock := &inventoryFake{}
	service := NewService(repo)
	service.SetInventory(stock)

	returned, err := service.ConfirmReturnDeliveryOrder(context.Background(), 1, 1, 3)
	require.NoError(t, err)
	require.Equal(t, ReturnStatusConfirmed, returned.Status)
	require.Len(t, stock.restocked, 1)
	require.Equal(t, int64(8), stock.restocked[0].WarehouseID)
	require.Equal(t, 2.0, stock.restocked[0].Quantity)
}

func TestConfirmReturnReversesOnCancel(t *testing.T) {
	repo := &returnRepoFake{returned: &ReturnDeliveryOrder{ID: 1, CompanyID: 1, Number: "RDO-2", WarehouseID: 4, Status: ReturnStatusConfirmed, Lines: []ReturnLine{{ProductID: 9, QuantityReturned: 2, UnitPrice: 30}}}}
	stock := &inventoryFake{}
	service := NewService(repo)
	service.SetInventory(stock)

	returned, err := service.CancelReturnDeliveryOrder(context.Background(), 1, 1, 3, "customer rejected")
	require.NoError(t, err)
	require.Equal(t, ReturnStatusCancelled, returned.Status)
	// The reversal takes the restocked quantity back out of stock, with a
	// code of its own per return line (RDO-<number>-X-<returnLineID>).
	require.Empty(t, stock.restocked)
	require.Len(t, stock.reduced, 1)
	require.Equal(t, 2.0, stock.reduced[0].Quantity)
	require.Equal(t, "RDO-RDO-2-X-0", stock.reduced[0].Code)
}

func TestCreateReturnRejectsDuplicateLinesBeyondDelivered(t *testing.T) {
	repo := &returnRepoFake{
		delivery: &DeliveryOrder{
			ID:          10,
			CompanyID:   1,
			CustomerID:  2,
			Status:      StatusDelivered,
			WarehouseID: 4,
			Lines:       []Line{{ID: 7, ProductID: 9, QuantityDelivered: 5}},
		},
	}
	service := NewService(repo)

	_, err := service.CreateReturnDeliveryOrder(context.Background(), CreateReturnRequest{
		CompanyID:               1,
		OriginalDeliveryOrderID: 10,
		ReturnDate:              time.Now(),
		Lines: []CreateReturnLineReq{
			{DeliveryOrderLineID: 7, ProductID: 9, QuantityReturned: 3},
			{DeliveryOrderLineID: 7, ProductID: 9, QuantityReturned: 3},
		},
	}, 3)
	require.ErrorContains(t, err, "quantity returned exceeds delivered quantity")
}

func TestConfirmReturnRejectsInvalidStatus(t *testing.T) {
	repo := &returnRepoFake{returned: &ReturnDeliveryOrder{ID: 1, CompanyID: 1, Number: "RDO-3", WarehouseID: 4, Status: ReturnStatusCancelled, Lines: []ReturnLine{{ProductID: 9, QuantityReturned: 2, UnitPrice: 30}}}}
	service := NewService(repo)
	_, err := service.ConfirmReturnDeliveryOrder(context.Background(), 1, 1, 3)
	require.Error(t, err)
	require.ErrorContains(t, err, "cannot confirm return delivery order")
}

// TestReturnActionsHideOtherCompany: confirming or cancelling a return of
// another company, or with no company, answers ErrNotFound and moves no
// stock (FIND-036).
func TestReturnActionsHideOtherCompany(t *testing.T) {
	for _, companyID := range []int64{2, 0} {
		repo := &returnRepoFake{returned: &ReturnDeliveryOrder{ID: 1, CompanyID: 1, Number: "RDO-4", WarehouseID: 4, Status: ReturnStatusConfirmed, Lines: []ReturnLine{{ProductID: 9, QuantityReturned: 2, UnitPrice: 30}}}}
		stock := &inventoryFake{}
		service := NewService(repo)
		service.SetInventory(stock)

		_, err := service.CancelReturnDeliveryOrder(context.Background(), 1, companyID, 3, "reason")
		require.ErrorIs(t, err, ErrNotFound, "company %d", companyID)
		repo.returned.Status = ReturnStatusDraft
		_, err = service.ConfirmReturnDeliveryOrder(context.Background(), 1, companyID, 3)
		require.ErrorIs(t, err, ErrNotFound, "company %d", companyID)
		_, err = service.GetReturnByID(context.Background(), 1, companyID)
		require.ErrorIs(t, err, ErrNotFound, "company %d", companyID)
		require.Empty(t, stock.restocked, "company %d", companyID)
	}
}

// TestOrderActionsHideOtherCompany: every by-id delivery order action of
// another company, or with no company, answers ErrNotFound and moves no
// stock (FIND-036).
func TestOrderActionsHideOtherCompany(t *testing.T) {
	for _, companyID := range []int64{2, 0} {
		order := &DeliveryOrder{ID: 10, CompanyID: 1, Status: StatusDraft, WarehouseID: 4, Lines: []Line{{ID: 7, ProductID: 9, QuantityToDeliver: 1}}}
		repo := &returnRepoFake{delivery: order}
		stock := &inventoryFake{}
		service := NewService(repo)
		service.SetInventory(stock)
		ctx := context.Background()

		_, err := service.GetByID(ctx, 10, companyID)
		require.ErrorIs(t, err, ErrNotFound)
		_, err = service.Update(ctx, 10, companyID, UpdateRequest{})
		require.ErrorIs(t, err, ErrNotFound)
		_, err = service.Confirm(ctx, 10, companyID, 3)
		require.ErrorIs(t, err, ErrNotFound)
		order.Status = StatusConfirmed
		_, err = service.MarkInTransit(ctx, 10, companyID, MarkInTransitRequest{})
		require.ErrorIs(t, err, ErrNotFound)
		_, err = service.Cancel(ctx, 10, companyID, CancelRequest{Reason: "x"})
		require.ErrorIs(t, err, ErrNotFound)
		order.Status = StatusInTransit
		_, err = service.MarkDelivered(ctx, 10, companyID, MarkDeliveredRequest{})
		require.ErrorIs(t, err, ErrNotFound)
		order.Status = StatusDelivered
		_, err = service.CreateReturnDeliveryOrder(ctx, CreateReturnRequest{CompanyID: companyID, OriginalDeliveryOrderID: 10}, 3)
		require.ErrorIs(t, err, ErrNotFound)
		require.Empty(t, stock.restocked)
		require.Empty(t, stock.reduced)
	}
}

// TestReturnRefusesRestockWarehouseOfAnotherCompany: creating or confirming
// a return whose restock warehouse is not the company's is refused and
// moves no stock.
func TestReturnRefusesRestockWarehouseOfAnotherCompany(t *testing.T) {
	foreign := int64(500)
	repo := &returnRepoFake{delivery: &DeliveryOrder{ID: 10, CompanyID: 1, CustomerID: 2, Status: StatusDelivered, WarehouseID: 4, Lines: []Line{{ID: 7, ProductID: 9, QuantityDelivered: 5}}}}
	service := NewService(repo)
	_, err := service.CreateReturnDeliveryOrder(context.Background(), CreateReturnRequest{CompanyID: 1, OriginalDeliveryOrderID: 10, ReturnDate: time.Now(),
		Lines: []CreateReturnLineReq{{DeliveryOrderLineID: 7, ProductID: 9, QuantityReturned: 1, RestockWarehouseID: &foreign}}}, 3)
	require.ErrorIs(t, err, ErrRestockWarehouse)

	repo.returned = &ReturnDeliveryOrder{ID: 1, CompanyID: 1, Number: "RDO-5", WarehouseID: 4, Status: ReturnStatusDraft, Lines: []ReturnLine{{ProductID: 9, QuantityReturned: 1, RestockWarehouseID: &foreign}}}
	stock := &inventoryFake{}
	service.SetInventory(stock)
	_, err = service.ConfirmReturnDeliveryOrder(context.Background(), 1, 1, 3)
	require.ErrorIs(t, err, ErrRestockWarehouse)
	require.Empty(t, stock.restocked)
}

// TestReturnRefusesFallbackWarehouseOfAnotherCompany: a return without a
// restock warehouse falls back to the delivery's warehouse; when that is not
// a warehouse of the return's company, create and confirm are refused and
// no stock moves.
func TestReturnRefusesFallbackWarehouseOfAnotherCompany(t *testing.T) {
	zero := int64(0)
	repo := &returnRepoFake{delivery: &DeliveryOrder{ID: 10, CompanyID: 1, CustomerID: 2, Status: StatusDelivered, WarehouseID: 500, Lines: []Line{{ID: 7, ProductID: 9, QuantityDelivered: 5}}}}
	service := NewService(repo)
	_, err := service.CreateReturnDeliveryOrder(context.Background(), CreateReturnRequest{CompanyID: 1, OriginalDeliveryOrderID: 10, ReturnDate: time.Now(),
		Lines: []CreateReturnLineReq{{DeliveryOrderLineID: 7, ProductID: 9, QuantityReturned: 1, RestockWarehouseID: &zero}}}, 3)
	require.ErrorIs(t, err, ErrRestockWarehouse)

	repo.returned = &ReturnDeliveryOrder{ID: 1, CompanyID: 1, Number: "RDO-6", WarehouseID: 500, Status: ReturnStatusDraft, Lines: []ReturnLine{{ProductID: 9, QuantityReturned: 1}}}
	stock := &inventoryFake{}
	service.SetInventory(stock)
	_, err = service.ConfirmReturnDeliveryOrder(context.Background(), 1, 1, 3)
	require.ErrorIs(t, err, ErrRestockWarehouse)
	require.Empty(t, stock.restocked)
}

// TestCreateRefusesWarehouseOutsideCompany: a delivery order may only ship
// from a warehouse of the order's company; a missing and a foreign warehouse
// get the same error.
func TestCreateRefusesWarehouseOutsideCompany(t *testing.T) {
	for _, warehouseID := range []int64{500, 0} {
		repo := &createCountingRepo{fulfillmentWarehouseRepoFake: fulfillmentWarehouseRepoFake{
			returnRepoFake: returnRepoFake{delivery: &DeliveryOrder{ID: 99, CompanyID: 1}},
			salesOrder:     &SalesOrderInfo{ID: 1, CompanyID: 1, CustomerID: 7, Status: "CONFIRMED"},
			lines:          []DeliverableSOLine{{SalesOrderLineID: 1, ProductID: 3, Quantity: 2, RemainingQuantity: 2, FulfillmentWarehouseID: &warehouseID}},
		}}
		_, err := NewService(repo).Create(context.Background(), CreateRequest{CompanyID: 1, SalesOrderID: 1, WarehouseID: warehouseID, DeliveryDate: time.Now(),
			Lines: []CreateLineReq{{SalesOrderLineID: 1, ProductID: 3, QuantityToDeliver: 1}}}, 7)
		require.ErrorIs(t, err, ErrWarehouseNotFound, "warehouse %d", warehouseID)
		require.Zero(t, repo.created, "warehouse %d", warehouseID)
	}
}

// TestDeliveryConfirmCancelRefuseWarehouseOutsideCompany: an order whose
// stored warehouse is not the company's is neither confirmed nor cancelled,
// and no stock moves.
func TestDeliveryConfirmCancelRefuseWarehouseOutsideCompany(t *testing.T) {
	order := &DeliveryOrder{ID: 10, CompanyID: 1, Status: StatusDraft, WarehouseID: 500, Lines: []Line{{ID: 7, ProductID: 9, QuantityToDeliver: 1}}}
	stock := &inventoryFake{}
	service := NewService(&returnRepoFake{delivery: order})
	service.SetInventory(stock)
	_, err := service.Confirm(context.Background(), 10, 1, 3)
	assert.ErrorIs(t, err, ErrWarehouseNotFound)
	assert.Empty(t, stock.reduced, "confirm must not reduce stock in another company's warehouse")
	order.Status = StatusConfirmed
	stock.reduced = nil
	_, err = service.Cancel(context.Background(), 10, 1, CancelRequest{Reason: "x", CancelledBy: 3})
	assert.ErrorIs(t, err, ErrWarehouseNotFound)
	assert.Empty(t, stock.reduced, "cancel must not restore stock in another company's warehouse")
	assert.Empty(t, stock.restocked)
}

// TestReturnCancelRefusesWarehouseOutsideCompany: cancelling a confirmed
// return reverses its restock; a restock (or fallback) warehouse outside the
// company is refused and no stock moves.
func TestReturnCancelRefusesWarehouseOutsideCompany(t *testing.T) {
	foreign := int64(500)
	for _, rdo := range []*ReturnDeliveryOrder{
		{ID: 1, CompanyID: 1, Number: "RDO-7", WarehouseID: 4, Status: ReturnStatusConfirmed, Lines: []ReturnLine{{ProductID: 9, QuantityReturned: 1, RestockWarehouseID: &foreign}}},
		{ID: 1, CompanyID: 1, Number: "RDO-8", WarehouseID: 500, Status: ReturnStatusConfirmed, Lines: []ReturnLine{{ProductID: 9, QuantityReturned: 1}}},
	} {
		stock := &inventoryFake{}
		service := NewService(&returnRepoFake{returned: rdo})
		service.SetInventory(stock)
		_, err := service.CancelReturnDeliveryOrder(context.Background(), 1, 1, 3, "x")
		assert.ErrorIs(t, err, ErrRestockWarehouse, rdo.Number)
		assert.Empty(t, stock.restocked, "%s: cancel must not reverse a restock in another company's warehouse", rdo.Number)
	}
}
