package orders

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// The over-delivery guard (S8): every writer locks the sales order lines
// first, then the delivery order row, then reads what the other open
// delivery orders reserve and writes the lines.

func reserveWarehouse() *int64 {
	w := int64(4)
	return &w
}

// reserveRepo serves a CONFIRMED sales order 33 with lines 70 (5 of product
// 9) and 80 (1 of product 5), both fulfilled from warehouse 4, and the DRAFT
// delivery order 10 for it.
func reserveRepo() *transitionRepo {
	return &transitionRepo{
		returnRepoFake: returnRepoFake{delivery: twoLineOrder(StatusDraft)},
		deliverable: []DeliverableSOLine{
			{SalesOrderLineID: 70, SalesOrderID: 33, ProductID: 9, Quantity: 5, RemainingQuantity: 5, FulfillmentWarehouseID: reserveWarehouse()},
			{SalesOrderLineID: 80, SalesOrderID: 33, ProductID: 5, Quantity: 1, RemainingQuantity: 1, FulfillmentWarehouseID: reserveWarehouse()},
		},
	}
}

func reserveCreateRequest(lines ...CreateLineReq) CreateRequest {
	return CreateRequest{CompanyID: 1, SalesOrderID: 33, WarehouseID: 4, DeliveryDate: time.Now(), Lines: lines}
}

// TestCreateRejectsQuantityReservedByOpenOrders: line 70 still shows 5
// remaining (quantity_delivered moves only on MarkDelivered), but open
// delivery orders reserve all 5, so the Create is refused inside the
// transaction and nothing is written.
func TestCreateRejectsQuantityReservedByOpenOrders(t *testing.T) {
	repo := reserveRepo()
	repo.open = []OpenDeliveryQuantity{{SalesOrderLineID: 70, Quantity: 5, OpenQuantity: 5}, {SalesOrderLineID: 80, Quantity: 1}}
	svc, _ := newTransitionService(repo)

	_, err := svc.Create(context.Background(), reserveCreateRequest(CreateLineReq{SalesOrderLineID: 70, ProductID: 9, QuantityToDeliver: 1}), 3)
	require.ErrorIs(t, err, ErrOverDelivery)
	require.ErrorContains(t, err, "line 70")
	require.ErrorContains(t, err, "remaining 0.00")
	require.Empty(t, repo.inserted)
	require.NotContains(t, repo.log, "create-do")
	require.Equal(t, 1, repo.rollbacks)
}

// TestCreateLockOrder: Create locks the sales order lines, re-reads the
// sales order status and the open quantities under that lock, and only then
// inserts the delivery order and its lines.
func TestCreateLockOrder(t *testing.T) {
	repo := reserveRepo()
	repo.open = []OpenDeliveryQuantity{{SalesOrderLineID: 70, Quantity: 5, OpenQuantity: 2}, {SalesOrderLineID: 80, Quantity: 1}}
	svc, _ := newTransitionService(repo)

	_, err := svc.Create(context.Background(), reserveCreateRequest(CreateLineReq{SalesOrderLineID: 70, ProductID: 9, QuantityToDeliver: 3}), 3)
	require.NoError(t, err)
	require.Equal(t, []string{"lock-so-lines:33", "so-status", "open:33/0", "create-do", "insert-line:70", "commit"}, repo.log)
}

// TestCreateRefusesSalesOrderCancelledMeanwhile: the sales order was
// CONFIRMED when read but a concurrent Cancel committed before Create took
// the line locks.
func TestCreateRefusesSalesOrderCancelledMeanwhile(t *testing.T) {
	repo := reserveRepo()
	repo.txSOStatus = "CANCELLED"
	svc, _ := newTransitionService(repo)

	_, err := svc.Create(context.Background(), reserveCreateRequest(CreateLineReq{SalesOrderLineID: 70, ProductID: 9, QuantityToDeliver: 1}), 3)
	require.ErrorIs(t, err, ErrSONotDeliverable)
	require.Empty(t, repo.inserted)
}

// TestCreateRejectsDuplicateLine: the same sales order line twice in one
// request is refused before any transaction.
func TestCreateRejectsDuplicateLine(t *testing.T) {
	repo := reserveRepo()
	svc, _ := newTransitionService(repo)

	_, err := svc.Create(context.Background(), reserveCreateRequest(
		CreateLineReq{SalesOrderLineID: 70, ProductID: 9, QuantityToDeliver: 3},
		CreateLineReq{SalesOrderLineID: 70, ProductID: 9, QuantityToDeliver: 3}), 3)
	require.ErrorIs(t, err, ErrDuplicateLine)
	require.Empty(t, repo.isolation, "no transaction")
}

func TestValidateRequestsRejectDuplicateLine(t *testing.T) {
	lines := []CreateLineReq{{SalesOrderLineID: 70, ProductID: 9, QuantityToDeliver: 1}, {SalesOrderLineID: 70, ProductID: 9, QuantityToDeliver: 1}}
	require.ErrorIs(t, ValidateCreateRequest(CreateRequest{Lines: lines}), ErrDuplicateLine)
	require.ErrorIs(t, ValidateUpdateRequest(UpdateRequest{Lines: &lines}), ErrDuplicateLine)
	require.NoError(t, ValidateCreateRequest(CreateRequest{Lines: lines[:1]}))
}

// TestUpdateRejectsQuantityReservedByOtherOrders: other open orders reserve
// 3 of line 70's 5, so raising this draft's line to 3 is refused; the
// open-quantity read excludes the draft itself (its own old lines are about
// to be replaced).
func TestUpdateRejectsQuantityReservedByOtherOrders(t *testing.T) {
	repo := reserveRepo()
	repo.open = []OpenDeliveryQuantity{{SalesOrderLineID: 70, Quantity: 5, OpenQuantity: 3}, {SalesOrderLineID: 80, Quantity: 1}}
	svc, _ := newTransitionService(repo)

	lines := []CreateLineReq{{SalesOrderLineID: 70, ProductID: 9, QuantityToDeliver: 3}}
	_, err := svc.Update(context.Background(), 10, 1, UpdateRequest{Lines: &lines})
	require.ErrorIs(t, err, ErrOverDelivery)
	require.ErrorContains(t, err, "remaining 2.00")
	require.Contains(t, repo.log, "open:33/10")
	require.Empty(t, repo.inserted)
	require.Equal(t, 1, repo.rollbacks)
}

// TestUpdateLockOrder: Update locks the sales order lines, then the delivery
// order row through the conditional DRAFT update, then reads its lines and the
// deliverable and open quantities through the transaction before replacing the lines.
func TestUpdateLockOrder(t *testing.T) {
	repo := reserveRepo()
	svc, _ := newTransitionService(repo)

	lines := []CreateLineReq{{SalesOrderLineID: 70, ProductID: 9, QuantityToDeliver: 3}}
	notes := "gate 2"
	_, err := svc.Update(context.Background(), 10, 1, UpdateRequest{Notes: &notes, Lines: &lines})
	require.NoError(t, err)
	require.Equal(t, []string{"lock-so-lines:33", "status:[DRAFT]->DRAFT", "do-lines", "deliverable", "open:33/10", "delete-lines", "insert-line:70", "commit"}, repo.log)
	require.Equal(t, &notes, repo.updates[0]["notes"], "field updates ride on the conditional update")
}

// TestUpdateStatusChangedDeletesNothing: the order was DRAFT when read but
// a concurrent Confirm or Cancel committed first; the conditional update
// matches nothing and Update returns ErrStatusChanged without deleting the
// lines.
func TestUpdateStatusChangedDeletesNothing(t *testing.T) {
	repo := reserveRepo()
	repo.statusErr = ErrStatusChanged
	svc, _ := newTransitionService(repo)

	lines := []CreateLineReq{{SalesOrderLineID: 70, ProductID: 9, QuantityToDeliver: 3}}
	_, err := svc.Update(context.Background(), 10, 1, UpdateRequest{Lines: &lines})
	require.ErrorIs(t, err, ErrStatusChanged)
	require.NotContains(t, repo.log, "delete-lines")
	require.Empty(t, repo.inserted)
}

// TestConfirmRejectsQuantityReservedByOtherOrders: line 70 has 5 ordered and
// other open orders reserve 4, so this order's 2 no longer fit; Confirm
// fails before any stock moves.
func TestConfirmRejectsQuantityReservedByOtherOrders(t *testing.T) {
	repo := reserveRepo()
	repo.open = []OpenDeliveryQuantity{{SalesOrderLineID: 70, Quantity: 5, OpenQuantity: 4}, {SalesOrderLineID: 80, Quantity: 1}}
	svc, stock := newTransitionService(repo)

	_, err := svc.Confirm(context.Background(), 10, 1, 3)
	require.ErrorIs(t, err, ErrOverDelivery)
	require.ErrorContains(t, err, "line 70")
	require.ErrorContains(t, err, "remaining 1.00")
	require.Zero(t, stock.calls)
	require.Equal(t, StatusDraft, repo.delivery.Status)
}

// TestConfirmRefusesSalesOrderCancelledMeanwhile: re-read under the lock,
// the sales order is no longer deliverable.
func TestConfirmRefusesSalesOrderCancelledMeanwhile(t *testing.T) {
	repo := reserveRepo()
	repo.txSOStatus = "CANCELLED"
	svc, stock := newTransitionService(repo)

	_, err := svc.Confirm(context.Background(), 10, 1, 3)
	require.ErrorIs(t, err, ErrSONotDeliverable)
	require.Zero(t, stock.calls)
}

// TestConfirmMovesLinesReadUnderLock: an Update committed between Confirm's
// first read and its locks; Confirm reduces the lines it read under the
// locks, not the ones it saw before.
func TestConfirmMovesLinesReadUnderLock(t *testing.T) {
	repo := reserveRepo()
	repo.txLines = []Line{{ID: 11, SalesOrderLineID: 70, ProductID: 9, QuantityToDeliver: 3, UnitPrice: 30}}
	svc, _ := newTransitionService(repo)

	_, err := svc.Confirm(context.Background(), 10, 1, 3)
	require.NoError(t, err)
	require.Len(t, repo.stockMoved, 1)
	require.Equal(t, "DO-DO-210001-00001-C-11", repo.stockMoved[0].Code)
	require.Equal(t, 3.0, repo.stockMoved[0].Quantity)
}

// TestMarkDeliveredAndCancelLockSalesOrderLinesFirst: both writers that fire
// the 000012 trigger (UpdateLineQuantity) take the sales order line locks,
// then the delivery order row, then the lines.
func TestMarkDeliveredAndCancelLockSalesOrderLinesFirst(t *testing.T) {
	repo := &transitionRepo{returnRepoFake: returnRepoFake{delivery: twoLineOrder(StatusInTransit)}}
	svc, _ := newTransitionService(repo)
	_, err := svc.MarkDelivered(context.Background(), 10, 1, MarkDeliveredRequest{DeliveredAt: time.Now()})
	require.NoError(t, err)
	require.Equal(t, []string{"lock-so-lines:33", "status:[IN_TRANSIT]->DELIVERED", "line:7=2", "line:8=1", "commit"}, repo.log)

	repo = &transitionRepo{returnRepoFake: returnRepoFake{delivery: twoLineOrder(StatusConfirmed)}}
	svc, _ = newTransitionService(repo)
	_, err = svc.Cancel(context.Background(), 10, 1, CancelRequest{Reason: "customer changed the order", CancelledBy: 3})
	require.NoError(t, err)
	require.Equal(t, []string{"lock-so-lines:33", "lock-do", "status:[DRAFT CONFIRMED]->CANCELLED", "line:7=0", "line:8=0", "restock", "commit", "audit-restock"}, repo.log)
}
