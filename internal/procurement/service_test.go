package procurement

import (
	"context"
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	approvalengine "github.com/odyssey-erp/odyssey-erp/internal/approvals"
	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/inventory"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

type memoryProcRepo struct {
	numbers     int
	prs         map[int64]PurchaseRequest
	prLines     map[int64][]PRLine
	pos         map[int64]PurchaseOrder
	poLines     map[int64][]POLine
	grns        map[int64]GoodsReceipt
	grnLines    map[int64][]GRNLine
	returns     map[int64]GoodsReturnGRN
	returnLines map[int64][]GoodsReturnGRNLine
	invoices    map[int64]APInvoice
	payments    map[int64][]APPayment
	nextID      int64
}

type memoryProcTx struct {
	repo *memoryProcRepo
}

func newMemoryProcRepo() *memoryProcRepo {
	return &memoryProcRepo{
		prs:         make(map[int64]PurchaseRequest),
		prLines:     make(map[int64][]PRLine),
		pos:         make(map[int64]PurchaseOrder),
		poLines:     make(map[int64][]POLine),
		grns:        make(map[int64]GoodsReceipt),
		grnLines:    make(map[int64][]GRNLine),
		returns:     make(map[int64]GoodsReturnGRN),
		returnLines: make(map[int64][]GoodsReturnGRNLine),
		invoices:    make(map[int64]APInvoice),
		payments:    make(map[int64][]APPayment),
	}
}

func (r *memoryProcRepo) WithTx(ctx context.Context, fn func(context.Context, TxRepository) error) error {
	tx := &memoryProcTx{repo: r}
	return fn(ctx, tx)
}

func (r *memoryProcRepo) GetPR(ctx context.Context, companyID, id int64) (PurchaseRequest, []PRLine, error) {
	pr, ok := r.prs[id]
	if !ok || pr.CompanyID != companyID {
		return PurchaseRequest{}, nil, ErrNotFound
	}
	return pr, append([]PRLine(nil), r.prLines[id]...), nil
}

func (r *memoryProcRepo) GetPO(ctx context.Context, companyID, id int64) (PurchaseOrder, []POLine, error) {
	po, ok := r.pos[id]
	if !ok || po.CompanyID != companyID {
		return PurchaseOrder{}, nil, ErrNotFound
	}
	return po, append([]POLine(nil), r.poLines[id]...), nil
}

func (r *memoryProcRepo) CompanyOfOrder(_ context.Context, id int64) (int64, error) {
	return r.pos[id].CompanyID, nil
}

func (*memoryProcRepo) BaseCurrency(context.Context, int64) (string, error) { return "IDR", nil }

func (*memoryProcRepo) GRNCurrencies(context.Context, int64, int64) (string, string, error) {
	return "IDR", "IDR", nil
}

func (r *memoryProcRepo) GetGRN(ctx context.Context, companyID, id int64) (GoodsReceipt, []GRNLine, error) {
	grn, ok := r.grns[id]
	if !ok || grn.CompanyID != companyID {
		return GoodsReceipt{}, nil, ErrNotFound
	}
	return grn, append([]GRNLine(nil), r.grnLines[id]...), nil
}

func (r *memoryProcRepo) ListPOs(ctx context.Context, limit, offset int, filters ListFilters) ([]POListItem, int, error) {
	return nil, 0, nil
}

func (r *memoryProcRepo) ListGRNs(ctx context.Context, limit, offset int, filters ListFilters) ([]GRNListItem, int, error) {
	return nil, 0, nil
}

func (r *memoryProcRepo) GetAPInvoice(ctx context.Context, id int64) (APInvoice, error) {
	inv, ok := r.invoices[id]
	if !ok {
		return APInvoice{}, ErrNotFound
	}
	return inv, nil
}

func (r *memoryProcRepo) ListAPOutstanding(ctx context.Context) ([]APInvoice, error) {
	invoices := make([]APInvoice, 0, len(r.invoices))
	for _, inv := range r.invoices {
		invoices = append(invoices, inv)
	}
	return invoices, nil
}

func (r *memoryProcRepo) NextNumber(_ context.Context, series shared.DocumentSeries, _ int64) (string, error) {
	r.numbers++
	return fmt.Sprintf("%s-TEST-%d", series.Prefix, r.numbers), nil
}

func (r *memoryProcRepo) POExistsByNumber(ctx context.Context, companyID int64, number string) (bool, error) {
	for _, po := range r.pos {
		if po.Number == number {
			return true, nil
		}
	}
	return false, nil
}

func (tx *memoryProcTx) nextID() int64 {
	tx.repo.nextID++
	return tx.repo.nextID
}

func (tx *memoryProcTx) CreatePR(ctx context.Context, pr PurchaseRequest) (int64, error) {
	id := tx.nextID()
	pr.ID = id
	tx.repo.prs[id] = pr
	return id, nil
}

func (tx *memoryProcTx) InsertPRLine(ctx context.Context, _ int64, line PRLine) error {
	line.ID = tx.nextID()
	tx.repo.prLines[line.PRID] = append(tx.repo.prLines[line.PRID], line)
	return nil
}

func (tx *memoryProcTx) MovePRStatus(_ context.Context, was PurchaseRequest, to PRStatus) error {
	pr := tx.repo.prs[was.ID]
	if pr.Status != was.Status {
		return ErrInvalidState
	}
	pr.Status = to
	tx.repo.prs[was.ID] = pr
	return nil
}

func (tx *memoryProcTx) ReadPO(ctx context.Context, companyID, id int64) (PurchaseOrder, []POLine, error) {
	return tx.repo.GetPO(ctx, companyID, id)
}

func (tx *memoryProcTx) CancelGRN(_ context.Context, id, _ int64) error {
	grn := tx.repo.grns[id]
	if grn.Status != GRNStatusDraft {
		return ErrInvalidState
	}
	grn.Status = GRNStatusCancelled
	tx.repo.grns[id] = grn
	return nil
}

func (tx *memoryProcTx) UpdateDraftPO(ctx context.Context, po PurchaseOrder, lines []POLine) error {
	if tx.repo.pos[po.ID].Status != POStatusDraft {
		return ErrInvalidState
	}
	po.Status = POStatusDraft
	tx.repo.pos[po.ID] = po
	delete(tx.repo.poLines, po.ID)
	for _, line := range lines {
		if err := tx.InsertPOLine(ctx, po.CompanyID, line); err != nil {
			return err
		}
	}
	return nil
}

func (tx *memoryProcTx) CreatePO(ctx context.Context, po PurchaseOrder) (int64, error) {
	id := tx.nextID()
	po.ID = id
	tx.repo.pos[id] = po
	return id, nil
}

func (tx *memoryProcTx) InsertPOLine(ctx context.Context, _ int64, line POLine) error {
	line.ID = tx.nextID()
	tx.repo.poLines[line.POID] = append(tx.repo.poLines[line.POID], line)
	return nil
}

func (tx *memoryProcTx) MovePOStatus(ctx context.Context, was PurchaseOrder, to POStatus) error {
	po := tx.repo.pos[was.ID]
	if po.Status != was.Status {
		return ErrInvalidState
	}
	po.Status = to
	tx.repo.pos[was.ID] = po
	return nil
}

func (tx *memoryProcTx) SetPOApproval(ctx context.Context, _, id, approvedBy int64, approvedAt time.Time) error {
	po := tx.repo.pos[id]
	po.Status = POStatusApproved
	tx.repo.pos[id] = po
	return nil
}

func (tx *memoryProcTx) CreateGRN(ctx context.Context, grn GoodsReceipt) (int64, error) {
	id := tx.nextID()
	grn.ID = id
	tx.repo.grns[id] = grn
	return id, nil
}

func (tx *memoryProcTx) ValidateGRNQuantities(ctx context.Context, poID, supplierID int64, lines []GRNLineInput) error {
	po, ok := tx.repo.pos[poID]
	if !ok {
		return ErrNotFound
	}
	if po.Status != POStatusApproved {
		return ErrInvalidState
	}
	if po.SupplierID != supplierID {
		return fmt.Errorf("%w: GRN supplier does not match PO supplier", ErrValidation)
	}

	zero := fx.MustDecimal("0")
	ordered := make(map[int64]fx.Decimal)
	for _, line := range tx.repo.poLines[poID] {
		qty, err := fx.FromLegacyFloat(line.Qty, 4)
		if line.ProductID <= 0 || err != nil || qty.Cmp(zero) <= 0 {
			return fmt.Errorf("%w: PO line has invalid quantity", ErrValidation)
		}
		ordered[line.ProductID] = ordered[line.ProductID].Add(qty)
	}
	if len(ordered) == 0 {
		return fmt.Errorf("%w: PO must contain at least one line", ErrValidation)
	}

	received := make(map[int64]fx.Decimal)
	for id, grn := range tx.repo.grns {
		if grn.POID != poID || grn.Status == GRNStatusCancelled {
			continue
		}
		for _, line := range tx.repo.grnLines[id] {
			qty, err := fx.FromLegacyFloat(line.Qty, 4)
			if err != nil {
				return fmt.Errorf("%w: invalid received quantity for product %d", ErrValidation, line.ProductID)
			}
			received[line.ProductID] = received[line.ProductID].Add(qty)
		}
	}

	requested := make(map[int64]fx.Decimal)
	for _, line := range lines {
		qty, err := fx.FromLegacyFloat(line.Qty, 4)
		if line.ProductID <= 0 || err != nil || qty.Cmp(zero) <= 0 {
			return fmt.Errorf("%w: quantity for product %d must be positive", ErrValidation, line.ProductID)
		}
		requested[line.ProductID] = requested[line.ProductID].Add(qty)
	}
	for productID, requestedQty := range requested {
		orderedQty, ok := ordered[productID]
		if !ok {
			return fmt.Errorf("%w: product %d is not on PO", ErrValidation, productID)
		}
		if received[productID].Add(requestedQty).Cmp(orderedQty) > 0 {
			return fmt.Errorf("%w: quantity for product %d exceeds PO quantity", ErrValidation, productID)
		}
	}
	return nil
}

func (tx *memoryProcTx) InsertGRNLine(ctx context.Context, line GRNLine) error {
	line.ID = tx.nextID()
	tx.repo.grnLines[line.GRNID] = append(tx.repo.grnLines[line.GRNID], line)
	return nil
}

func (tx *memoryProcTx) PGXTx() pgx.Tx { return nil }

func (tx *memoryProcTx) ReceivedParts(_ context.Context, _, order, besides int64) ([]ReceivedPart, error) {
	var parts []ReceivedPart
	for id, grn := range tx.repo.grns {
		if grn.POID != order || id == besides || grn.Status == GRNStatusCancelled {
			continue
		}
		for _, line := range tx.repo.grnLines[id] {
			parts = append(parts, ReceivedPart{ProductID: line.ProductID, Qty: fx.Exact(line.Qty), Value: line.Value})
		}
	}
	return parts, nil
}

func (tx *memoryProcTx) ReturnValues(context.Context, int64) (map[int64]fx.Decimal, error) {
	return nil, nil
}

func (*memoryProcTx) ProductsBookedForGRN(context.Context, int64, int64, []uuid.UUID) ([]int64, error) {
	return nil, nil
}

func (tx *memoryProcTx) PostGRNHeader(ctx context.Context, id, companyID int64, _ fx.FXQuote) error {
	grn := tx.repo.grns[id]
	if grn.Status != GRNStatusDraft {
		return ErrInvalidState
	}
	grn.Status = GRNStatusPosted
	tx.repo.grns[id] = grn
	return nil
}

func (tx *memoryProcTx) CreateGoodsReturnGRN(ctx context.Context, ret GoodsReturnGRN) (int64, error) {
	id := tx.nextID()
	ret.ID = id
	tx.repo.returns[id] = ret
	return id, nil
}

func (tx *memoryProcTx) InsertGoodsReturnGRNLine(ctx context.Context, line GoodsReturnGRNLine) error {
	line.ID = tx.nextID()
	tx.repo.returnLines[line.GoodsReturnGRNID] = append(tx.repo.returnLines[line.GoodsReturnGRNID], line)
	return nil
}

func (tx *memoryProcTx) ConfirmGoodsReturnGRN(ctx context.Context, _, id, actorID int64) error {
	ret := tx.repo.returns[id]
	ret.Status = GoodsReturnStatusConfirmed
	tx.repo.returns[id] = ret
	return nil
}

func (tx *memoryProcTx) CancelGoodsReturnGRN(ctx context.Context, _, id, actorID int64) error {
	ret := tx.repo.returns[id]
	ret.Status = GoodsReturnStatusCancelled
	tx.repo.returns[id] = ret
	return nil
}

func (r *memoryProcRepo) GetGoodsReturnGRN(ctx context.Context, companyID, id int64) (GoodsReturnGRN, []GoodsReturnGRNLine, error) {
	ret, ok := r.returns[id]
	if !ok || ret.CompanyID != companyID {
		return GoodsReturnGRN{}, nil, ErrGoodsReturnNotFound
	}
	return ret, append([]GoodsReturnGRNLine(nil), r.returnLines[id]...), nil
}

func (r *memoryProcRepo) ListGoodsReturnGRNs(ctx context.Context) ([]GoodsReturnGRN, error) {
	returns := make([]GoodsReturnGRN, 0, len(r.returns))
	for _, ret := range r.returns {
		returns = append(returns, ret)
	}
	return returns, nil
}

func (tx *memoryProcTx) CreateAPInvoice(ctx context.Context, inv APInvoice) (int64, error) {
	id := tx.nextID()
	inv.ID = id
	tx.repo.invoices[id] = inv
	return id, nil
}

func (tx *memoryProcTx) UpdateAPStatus(ctx context.Context, id int64, status APInvoiceStatus) error {
	inv := tx.repo.invoices[id]
	inv.Status = status
	tx.repo.invoices[id] = inv
	return nil
}

func (tx *memoryProcTx) CreatePayment(ctx context.Context, payment APPayment) (int64, error) {
	id := tx.nextID()
	payment.ID = id
	tx.repo.payments[payment.APInvoiceID] = append(tx.repo.payments[payment.APInvoiceID], payment)
	return id, nil
}

type stubInventory struct {
	records     []inventory.InboundInput
	adjustments []inventory.AdjustmentInput
}

func (s *stubInventory) PostInboundsTx(_ context.Context, _ pgx.Tx, inputs []inventory.InboundInput) ([]inventory.StockCardEntry, error) {
	s.records = append(s.records, inputs...)
	return make([]inventory.StockCardEntry, len(inputs)), nil
}

func (s *stubInventory) PostAdjustmentsTx(_ context.Context, _ pgx.Tx, inputs []inventory.AdjustmentInput) ([]inventory.StockCardEntry, error) {
	s.adjustments = append(s.adjustments, inputs...)
	return make([]inventory.StockCardEntry, len(inputs)), nil
}

func (s *stubInventory) RecordInboundAudit(context.Context, inventory.InboundInput)       {}
func (s *stubInventory) RecordAdjustmentAudit(context.Context, inventory.AdjustmentInput) {}

func TestProcurementFlow(t *testing.T) {
	repo := newMemoryProcRepo()
	inv := &stubInventory{}
	svc := NewService(nil, repo, inv, nil, nil, nil, nil)
	ctx := context.Background()

	pr, err := svc.CreatePurchaseRequest(ctx, CreatePRInput{
		CompanyID:  3,
		SupplierID: 1,
		RequestBy:  99,
		Lines:      []PRLineInput{{ProductID: 11, Qty: 5}},
	})
	require.NoError(t, err)
	require.NotZero(t, pr.ID)

	require.NoError(t, svc.SubmitPurchaseRequest(ctx, 3, pr.ID, 100))

	po, err := svc.CreatePurchaseOrder(ctx, CreatePOInput{CompanyID: 3, PRID: pr.ID, Currency: "IDR", ExpectedDate: time.Now(), ExpectedWarehouseID: 1})
	require.NoError(t, err)
	require.ErrorIs(t, svc.SubmitPurchaseOrder(ctx, 3, po.ID, 100), ErrOrderWithoutPrice)
	_, err = svc.CreatePurchaseOrder(ctx, CreatePOInput{CompanyID: 3, PRID: pr.ID, ExpectedWarehouseID: 1})
	require.ErrorIs(t, err, ErrInvalidState, "a request is ordered once")
	err = svc.EditPurchaseOrder(ctx, po.ID, CreatePOInput{CompanyID: 3, SupplierID: 1, ExpectedWarehouseID: 1, Lines: []POLineInput{{ProductID: 11, Qty: 5, Price: 10000}}})
	require.NoError(t, err)
	require.NotZero(t, po.ID)

	require.NoError(t, svc.SubmitPurchaseOrder(ctx, 3, po.ID, 100))
	require.NoError(t, svc.ApprovePurchaseOrder(ctx, 3, po.ID, 200))

	grn, err := svc.CreateGoodsReceipt(ctx, CreateGRNInput{
		CompanyID:   3,
		POID:        po.ID,
		WarehouseID: 2,
		SupplierID:  1,
		Lines:       []GRNLineInput{{ProductID: 11, Qty: 5, UnitCost: 10000}},
	})
	require.NoError(t, err)
	require.NotZero(t, grn.ID)

	require.NoError(t, svc.PostGoodsReceipt(ctx, 3, grn.ID))
	require.Len(t, inv.records, 1)
	require.Equal(t, 5.0, inv.records[0].Qty)
}

func TestGRNPostPropagatesTraceabilityToInventory(t *testing.T) {
	repo := newMemoryProcRepo()
	inv := &stubInventory{}
	svc := NewService(nil, repo, inv, nil, nil, nil, nil)
	ctx := context.Background()

	poID := int64(1)
	repo.pos[poID] = PurchaseOrder{ID: poID, CompanyID: 3, Number: "PO-TRACE", SupplierID: 1, Status: POStatusApproved}
	repo.poLines[poID] = []POLine{{ID: 8, POID: poID, ProductID: 11, Qty: 2}}
	expiry := time.Date(2027, time.January, 31, 0, 0, 0, 0, time.UTC)
	grn, err := svc.CreateGoodsReceipt(ctx, CreateGRNInput{CompanyID: 3, POID: poID, WarehouseID: 2, SupplierID: 1, Lines: []GRNLineInput{{ProductID: 11, Qty: 2, UnitCost: 10000, LotNumber: "LOT-2026-001", ExpiryDate: &expiry, SerialNumbers: []string{"SN-001", "SN-002"}}}})
	require.NoError(t, err)
	require.NoError(t, svc.PostGoodsReceipt(ctx, 3, grn.ID))
	require.Len(t, inv.records, 1)
	require.Equal(t, "LOT-2026-001", inv.records[0].LotNumber)
	require.Equal(t, expiry, *inv.records[0].ExpiryDate)
	require.Equal(t, []string{"SN-001", "SN-002"}, inv.records[0].SerialNumbers)
}

func TestCreateGoodsReceiptInheritsPOCompany(t *testing.T) {
	repo := newMemoryProcRepo()
	svc := NewService(nil, repo, &stubInventory{}, nil, nil, nil, nil)
	poID := int64(41)
	repo.pos[poID] = PurchaseOrder{
		ID: poID, CompanyID: 17, Number: "PO-TENANT", SupplierID: 1,
		Status: POStatusApproved,
	}
	repo.poLines[poID] = []POLine{{POID: poID, ProductID: 11, Qty: 1}}

	grn, err := svc.CreateGoodsReceipt(context.Background(), CreateGRNInput{
		CompanyID: 17, POID: poID, WarehouseID: 2, SupplierID: 1,
		Lines: []GRNLineInput{{ProductID: 11, Qty: 1, UnitCost: 1}},
	})
	require.NoError(t, err)
	require.Equal(t, int64(17), grn.CompanyID)
	require.Equal(t, int64(17), repo.grns[grn.ID].CompanyID)
}

func TestCreateGoodsReceiptBoundsLinesToApprovedPO(t *testing.T) {
	tests := []struct {
		name    string
		input   CreateGRNInput
		wantErr string
	}{
		{
			name:    "supplier mismatch",
			input:   CreateGRNInput{CompanyID: 3, POID: 1, WarehouseID: 2, SupplierID: 8, Lines: []GRNLineInput{{ProductID: 11, Qty: 1, UnitCost: 10}}},
			wantErr: "GRN supplier does not match PO supplier",
		},
		{
			name:    "unknown product",
			input:   CreateGRNInput{CompanyID: 3, POID: 1, WarehouseID: 2, SupplierID: 7, Lines: []GRNLineInput{{ProductID: 99, Qty: 1, UnitCost: 10}}},
			wantErr: "product 99 is not on PO",
		},
		{
			name:    "over ordered quantity",
			input:   CreateGRNInput{CompanyID: 3, POID: 1, WarehouseID: 2, SupplierID: 7, Lines: []GRNLineInput{{ProductID: 11, Qty: 5.001, UnitCost: 10}}},
			wantErr: "quantity for product 11 exceeds PO quantity",
		},
		{
			name:    "empty lines",
			input:   CreateGRNInput{CompanyID: 3, POID: 1, WarehouseID: 2, SupplierID: 7},
			wantErr: "at least one GRN line is required",
		},
		{
			name:    "negative unit cost",
			input:   CreateGRNInput{CompanyID: 3, POID: 1, WarehouseID: 2, SupplierID: 7, Lines: []GRNLineInput{{ProductID: 11, Qty: 1, UnitCost: -1}}},
			wantErr: "unit cost for product 11 must be non-negative",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := newMemoryProcRepo()
			repo.pos[1] = PurchaseOrder{ID: 1, CompanyID: 3, Number: "PO-BOUND", SupplierID: 7, Status: POStatusApproved}
			repo.poLines[1] = []POLine{{ID: 2, POID: 1, ProductID: 11, Qty: 5}}
			svc := NewService(nil, repo, nil, nil, nil, nil, nil)

			_, err := svc.CreateGoodsReceipt(context.Background(), tt.input)
			require.ErrorContains(t, err, tt.wantErr)
			require.Empty(t, repo.grns, "invalid receipt must not create a header")
		})
	}
}

func TestCreateGoodsReceiptAllowsSplitLinesWithinPOQuantity(t *testing.T) {
	repo := newMemoryProcRepo()
	repo.pos[1] = PurchaseOrder{ID: 1, CompanyID: 3, Number: "PO-SPLIT", SupplierID: 7, Status: POStatusApproved}
	repo.poLines[1] = []POLine{
		{ID: 2, POID: 1, ProductID: 11, Qty: 2},
		{ID: 3, POID: 1, ProductID: 11, Qty: 3},
	}
	svc := NewService(nil, repo, nil, nil, nil, nil, nil)

	grn, err := svc.CreateGoodsReceipt(context.Background(), CreateGRNInput{
		CompanyID:   3,
		POID:        1,
		WarehouseID: 2,
		SupplierID:  7,
		Lines: []GRNLineInput{
			{ProductID: 11, Qty: 2, UnitCost: 10},
			{ProductID: 11, Qty: 3, UnitCost: 10},
		},
	})
	require.NoError(t, err)
	require.NotZero(t, grn.ID)
	require.Len(t, repo.grnLines[grn.ID], 2)
}

func TestCreateGoodsReceiptCountsEarlierReceiptsAgainstPOQuantity(t *testing.T) {
	repo := newMemoryProcRepo()
	repo.pos[1] = PurchaseOrder{ID: 1, CompanyID: 3, Number: "PO-CUMULATIVE", SupplierID: 7, Status: POStatusApproved}
	repo.poLines[1] = []POLine{{ID: 2, POID: 1, ProductID: 11, Qty: 5}}
	repo.grns[3] = GoodsReceipt{ID: 3, CompanyID: 3, POID: 1, SupplierID: 7, Status: GRNStatusPosted}
	repo.grnLines[3] = []GRNLine{{ID: 4, GRNID: 3, ProductID: 11, Qty: 4}}
	svc := NewService(nil, repo, nil, nil, nil, nil, nil)

	grn, err := svc.CreateGoodsReceipt(context.Background(), CreateGRNInput{
		CompanyID:   3,
		POID:        1,
		WarehouseID: 2,
		SupplierID:  7,
		Lines:       []GRNLineInput{{ProductID: 11, Qty: 1, UnitCost: 10}},
	})
	require.NoError(t, err)
	require.NotZero(t, grn.ID)

	_, err = svc.CreateGoodsReceipt(context.Background(), CreateGRNInput{
		CompanyID:   3,
		POID:        1,
		WarehouseID: 2,
		SupplierID:  7,
		Lines:       []GRNLineInput{{ProductID: 11, Qty: 0.0001, UnitCost: 10}},
	})
	require.ErrorContains(t, err, "quantity for product 11 exceeds PO quantity")
}

func TestCreateGoodsReceiptIgnoresCancelledReceipts(t *testing.T) {
	repo := newMemoryProcRepo()
	repo.pos[1] = PurchaseOrder{ID: 1, CompanyID: 3, Number: "PO-CANCELLED", SupplierID: 7, Status: POStatusApproved}
	repo.poLines[1] = []POLine{{ID: 2, POID: 1, ProductID: 11, Qty: 5}}
	repo.grns[3] = GoodsReceipt{ID: 3, CompanyID: 3, POID: 1, SupplierID: 7, Status: GRNStatusCancelled}
	repo.grnLines[3] = []GRNLine{{ID: 4, GRNID: 3, ProductID: 11, Qty: 5}}
	svc := NewService(nil, repo, nil, nil, nil, nil, nil)

	grn, err := svc.CreateGoodsReceipt(context.Background(), CreateGRNInput{
		CompanyID:   3,
		POID:        1,
		WarehouseID: 2,
		SupplierID:  7,
		Lines:       []GRNLineInput{{ProductID: 11, Qty: 5, UnitCost: 10}},
	})
	require.NoError(t, err)
	require.NotZero(t, grn.ID)
}

func TestCreateGoodsReturnPreventsDuplicateQuantities(t *testing.T) {
	repo := newMemoryProcRepo()
	repo.grns[1] = GoodsReceipt{ID: 1, CompanyID: 3, SupplierID: 7, POID: 22, Status: GRNStatusPosted}
	repo.grnLines[1] = []GRNLine{{ID: 9, ProductID: 100, Qty: 5, UnitCost: 12}}
	svc := NewService(nil, repo, nil, nil, nil, nil, nil)

	_, err := svc.CreateGoodsReturnGRN(context.Background(), CreateGoodsReturnGRNInput{
		GRNID:       1,
		CompanyID:   3,
		SupplierID:  7,
		WarehouseID: 4,
		Reason:      "damaged",
		Lines: []GoodsReturnGRNLineInput{
			{GRNLineID: 9, ProductID: 100, QuantityReturned: 3, UnitCost: 12},
			{GRNLineID: 9, ProductID: 100, QuantityReturned: 3, UnitCost: 12},
		},
	})
	require.ErrorIs(t, err, ErrReturnsTooMuch)
}

func TestCreateGoodsReturnUsesExactCumulativeQuantities(t *testing.T) {
	repo := newMemoryProcRepo()
	repo.grns[1] = GoodsReceipt{ID: 1, CompanyID: 3, SupplierID: 7, POID: 22, Status: GRNStatusPosted}
	repo.grnLines[1] = []GRNLine{{ID: 9, ProductID: 100, Qty: 0.3, UnitCost: 12}}
	svc := NewService(nil, repo, nil, nil, nil, nil, nil)

	ret, err := svc.CreateGoodsReturnGRN(context.Background(), CreateGoodsReturnGRNInput{
		GRNID:       1,
		CompanyID:   3,
		SupplierID:  7,
		WarehouseID: 4,
		Reason:      "damaged",
		Lines: []GoodsReturnGRNLineInput{
			{GRNLineID: 9, ProductID: 100, QuantityReturned: 0.1, UnitCost: 12},
			{GRNLineID: 9, ProductID: 100, QuantityReturned: 0.2, UnitCost: 12},
		},
	})
	if err != nil {
		t.Fatalf("exact cumulative return was rejected: %v", err)
	}
	require.Len(t, ret.Lines, 2)
}

func TestCreateGoodsReturnRejectsNonFiniteQuantity(t *testing.T) {
	repo := newMemoryProcRepo()
	repo.grns[1] = GoodsReceipt{ID: 1, CompanyID: 3, SupplierID: 7, POID: 22, Status: GRNStatusPosted}
	repo.grnLines[1] = []GRNLine{{ID: 9, ProductID: 100, Qty: 1, UnitCost: 12}}
	svc := NewService(nil, repo, nil, nil, nil, nil, nil)

	_, err := svc.CreateGoodsReturnGRN(context.Background(), CreateGoodsReturnGRNInput{
		GRNID:       1,
		CompanyID:   3,
		SupplierID:  7,
		WarehouseID: 4,
		Reason:      "damaged",
		Lines:       []GoodsReturnGRNLineInput{{GRNLineID: 9, ProductID: 100, QuantityReturned: math.NaN(), UnitCost: 12}},
	})
	require.ErrorIs(t, err, ErrNothingReturned)
}

func TestGoodsReturnLifecycleTransitions(t *testing.T) {
	repo := newMemoryProcRepo()
	repo.grns[1] = GoodsReceipt{ID: 1, CompanyID: 3, SupplierID: 7, POID: 22, Status: GRNStatusPosted}
	repo.grnLines[1] = []GRNLine{{ID: 9, ProductID: 100, Qty: 5, UnitCost: 12}}
	svc := NewService(nil, repo, &stubInventory{}, nil, nil, nil, nil)

	ret, err := svc.CreateGoodsReturnGRN(context.Background(), CreateGoodsReturnGRNInput{
		GRNID:       1,
		CompanyID:   3,
		SupplierID:  7,
		WarehouseID: 4,
		Reason:      "damaged",
		Lines:       []GoodsReturnGRNLineInput{{GRNLineID: 9, ProductID: 100, QuantityReturned: 2, UnitCost: 12}},
	})
	require.NoError(t, err)
	require.Equal(t, GoodsReturnStatusDraft, ret.Status)

	confirmed, err := svc.ConfirmGoodsReturnGRN(context.Background(), 3, ret.ID, 11)
	require.NoError(t, err)
	require.Equal(t, GoodsReturnStatusConfirmed, confirmed.Status)

	_, err = svc.ConfirmGoodsReturnGRN(context.Background(), 3, ret.ID, 11)
	require.ErrorIs(t, err, ErrInvalidState)

	cancelRepo := newMemoryProcRepo()
	cancelRepo.returns[2] = GoodsReturnGRN{ID: 2, CompanyID: 3, Number: "GRN-RET-2", Status: GoodsReturnStatusCancelled}
	cancelSvc := NewService(nil, cancelRepo, nil, nil, nil, nil, nil)
	_, err = cancelSvc.CancelGoodsReturnGRN(context.Background(), 3, 2, 11)
	require.ErrorIs(t, err, ErrInvalidState)
}

// The approver decides about the order of the request, whichever company they work in.
func TestFinalizeApprovalFindsTheOrderOfTheRequest(t *testing.T) {
	company, other := int64(3), int64(4)
	for _, tt := range []struct {
		name    string
		order   int64 // the company of it
		request *int64
		want    error
	}{
		{"of the company", company, &company, nil},
		{"of another company", company, &other, ErrNotFound},
		{"asked for without a company", company, nil, nil},
		{"without a company at all", 0, nil, nil},
	} {
		repo := newMemoryProcRepo()
		repo.pos[1] = PurchaseOrder{ID: 1, CompanyID: tt.order, Number: "PO-1", SupplierID: 7, Status: POStatusApproval}
		err := NewService(nil, repo, nil, nil, nil, nil, nil).FinalizeApproval(procurementTenantContext(9), approvalengine.Request{Module: "PO", DocumentID: 1, CompanyID: tt.request}, approvalengine.StatusApproved, 11, "")
		require.ErrorIs(t, err, tt.want, tt.name)
		if tt.want != nil {
			require.Equal(t, POStatusApproval, repo.pos[1].Status, tt.name)
		} else {
			require.Equal(t, POStatusApproved, repo.pos[1].Status, tt.name)
		}
	}
}
