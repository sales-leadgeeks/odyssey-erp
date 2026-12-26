package inventory

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
)

// Repository persists inventory data in PostgreSQL.
type Repository struct {
	pool    *pgxpool.Pool
	queries *sqlc.Queries
}

// NewRepository constructs Repository.
func NewRepository(pool *pgxpool.Pool) *Repository {
	return &Repository{
		pool:    pool,
		queries: sqlc.New(pool),
	}
}

// TxRepository exposes transactional operations used by service.
type TxRepository interface {
	InsertTransaction(ctx context.Context, tx Transaction) (int64, error)
	InsertTransactionLines(ctx context.Context, txID int64, lines []TransactionLine) error
	// GetBalanceForUpdate locks the balance until the transaction ends. A
	// product new to the warehouse gets an empty one.
	GetBalanceForUpdate(ctx context.Context, warehouseID, productID int64) (Balance, error)
	// AverageCostElsewhere returns the average cost in the other warehouses of
	// the company, false when none of them has the product.
	AverageCostElsewhere(ctx context.Context, warehouseID, productID int64) (float64, bool, error)
	// MovementCost returns the unit cost at which a movement booked a product,
	// false when there is no such movement.
	MovementCost(ctx context.Context, warehouseID int64, code string, productID int64) (float64, bool, error)
	UpsertBalance(ctx context.Context, balance Balance) error
	InsertCardEntry(ctx context.Context, card StockCardEntry, warehouseID, productID int64, txID int64) error
	InsertStockTake(ctx context.Context, input StockTakeInsert) (int64, error)
	// ReplaceStockTakeLine stores the count of a product instead of an earlier
	// one, ErrNotDraft once the stock take is posted.
	ReplaceStockTakeLine(ctx context.Context, input StockTakeLineInsert) error
	GetStockTake(ctx context.Context, companyID, id int64) (StockTake, error)
	// PostStockTakeHeader locks the document and marks it as posted,
	// ErrNotDraft when it is no draft. A second posting waits for the first.
	PostStockTakeHeader(ctx context.Context, posting DocumentPosting) error

	// Stock Adjustments
	InsertAdjustment(ctx context.Context, input AdjustmentInsert) (int64, error)
	GetAdjustment(ctx context.Context, companyID, id int64) (StockAdjustment, error)
	GetAdjustmentLines(ctx context.Context, adjustmentID int64) ([]StockAdjustmentLine, error)
	// PostAdjustmentHeader is PostStockTakeHeader for an adjustment.
	PostAdjustmentHeader(ctx context.Context, posting DocumentPosting) error
	GetProductTraceability(ctx context.Context, productID int64) (ProductTraceability, error)
	// LotsToTakeFrom returns the lots with stock in the order in which goods leave.
	LotsToTakeFrom(ctx context.Context, warehouseID, productID int64, today time.Time) ([]InventoryLot, error)
	TakeFromLot(ctx context.Context, lotID int64, qty float64) error
	AddToLot(ctx context.Context, lot InventoryLot) (int64, error)
	// EstimateLots marks lots that goods may have left from.
	EstimateLots(ctx context.Context, warehouseID, productID int64) error
	// HoldMovements lets nobody else bring back what these movements took, or name other lots of theirs. It comes before
	// the lock of a balance.
	HoldMovements(ctx context.Context, warehouseIDs []int64, codes []string) error
	// RefusesExpiredLots reports whether the company of a warehouse sells nothing out of an expired lot.
	RefusesExpiredLots(ctx context.Context, warehouseID int64) (bool, error)
	// LotsThatLeft returns what a movement took from lots and has not come back, and the id of the
	// movement, 0 when there is none.
	LotsThatLeft(ctx context.Context, warehouseID int64, code string, productID int64) ([]lotShare, int64, error)
	// ReceiveSerial stores a piece that arrives, ErrSerialKnown when it is in stock already.
	ReceiveSerial(ctx context.Context, productID, warehouseID int64, lotNumber, serialNumber string) error

	// Idempotency
	InsertIdempotencyKey(ctx context.Context, key, module string) error

	// PGXTx is the transaction, for the ledger and the hold checker.
	PGXTx() pgx.Tx
}

type txRepo struct {
	queries *sqlc.Queries
	tx      pgx.Tx
}

// WithTx runs the callback in a READ COMMITTED transaction: what a posting
// changes it locks first and reads afterwards, so simultaneous postings of a
// product wait for each other instead of failing.
func (r *Repository) WithTx(ctx context.Context, fn func(context.Context, TxRepository) error) error {
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	q := r.queries.WithTx(tx)
	wrapper := &txRepo{queries: q, tx: tx}

	if err := fn(ctx, wrapper); err != nil {
		return err
	}

	return tx.Commit(ctx)
}

// PGXTx exposes the underlying transaction so the hold checker runs inside it.
func (t *txRepo) PGXTx() pgx.Tx { return t.tx }

func (r *Repository) TransactionRepository(tx pgx.Tx) TxRepository {
	return &txRepo{queries: r.queries.WithTx(tx), tx: tx}
}

func (r *Repository) GetStockTake(ctx context.Context, companyID, id int64) (StockTake, error) {
	row, err := r.queries.GetStockTake(ctx, sqlc.GetStockTakeParams{ID: id, CompanyID: companyID})
	if err != nil {
		return StockTake{}, err
	}
	st := StockTake{
		ID:            row.ID,
		UUID:          uuid.UUID(row.Uuid.Bytes).String(),
		Number:        row.Number,
		WarehouseID:   int64(row.WarehouseID),
		Status:        StockTakeStatus(row.Status),
		Note:          row.Note,
		TakenAt:       row.TakenAt.Time,
		CreatedBy:     row.CreatedBy,
		PostedBy:      row.PostedBy.Int64,
		PostedAt:      row.PostedAt.Time,
		CreatedAt:     row.CreatedAt.Time,
		CreatorEmail:  row.CreatorEmail,
		WarehouseName: row.WarehouseName,
	}
	lines, err := r.queries.GetStockTakeLines(ctx, id)
	if err != nil {
		return st, err
	}
	for _, l := range lines {
		st.Lines = append(st.Lines, StockTakeLine{
			ID:          l.ID,
			StockTakeID: l.StockTakeID,
			ProductID:   int64(l.ProductID),
			ProductName: l.ProductName,
			SystemQty:   numericToFloat(l.SystemQty),
			PhysicalQty: numericToFloat(l.PhysicalQty),
			VarianceQty: numericToFloat(l.VarianceQty),
			UnitCost:    optionalFloat(l.UnitCost),
			Note:        l.Note,
		})
	}
	return st, nil
}

func (r *Repository) ListStockTakes(ctx context.Context, companyID int64) ([]StockTake, error) {
	rows, err := r.queries.ListStockTakes(ctx, companyID)
	if err != nil {
		return nil, err
	}
	var res []StockTake
	for _, row := range rows {
		res = append(res, StockTake{
			ID:            row.ID,
			UUID:          uuid.UUID(row.Uuid.Bytes).String(),
			Number:        row.Number,
			WarehouseID:   int64(row.WarehouseID),
			Status:        StockTakeStatus(row.Status),
			Note:          row.Note,
			TakenAt:       row.TakenAt.Time,
			CreatedBy:     row.CreatedBy,
			CreatedAt:     row.CreatedAt.Time,
			WarehouseName: row.WarehouseName,
		})
	}
	return res, nil
}

func (r *Repository) GetValuation(ctx context.Context, companyID, warehouseID int64) ([]ValuationEntry, error) {
	rows, err := r.queries.GetStockValuation(ctx, sqlc.GetStockValuationParams{CompanyID: companyID, WarehouseID: warehouseID})
	if err != nil {
		return nil, err
	}
	var res []ValuationEntry
	for _, row := range rows {
		res = append(res, ValuationEntry{
			WarehouseID:   int64(row.WarehouseID),
			WarehouseName: row.WarehouseName,
			ProductID:     int64(row.ProductID),
			ProductName:   row.ProductName,
			SKU:           row.Sku,
			Qty:           numericToFloat(row.Qty),
			AvgCost:       numericToFloat(row.AvgCost),
			TotalValue:    numericToFloat(row.TotalValue),
		})
	}
	return res, nil
}

func (r *Repository) GetStockBalance(ctx context.Context, query StockBalanceQuery) (StockBalanceResult, error) {
	row, err := r.queries.GetStockBalance(ctx, sqlc.GetStockBalanceParams{
		WarehouseID: query.WarehouseID,
		ProductID:   query.ProductID,
	})
	if err != nil {
		return StockBalanceResult{}, err
	}
	return StockBalanceResult{
		WarehouseID: row.WarehouseID,
		ProductID:   row.ProductID,
		Qty:         numericToFloat(row.Qty),
		AvgCost:     numericToFloat(row.AvgCost),
		UpdatedAt:   row.UpdatedAt.Time,
	}, nil
}

func (r *Repository) GetReorderAlerts(ctx context.Context, companyID int64) ([]ReorderAlert, error) {
	rows, err := r.pool.Query(ctx, `SELECT p.id, p.name, p.sku, p.min_stock, b.warehouse_id, w.name, b.qty,
		p.reorder_target, p.preferred_supplier_id, COALESCE(v.qty, 0)
		FROM products p JOIN inventory_balances b ON p.id = b.product_id JOIN warehouses w ON b.warehouse_id = w.id
		JOIN branches br ON br.id = w.branch_id
		LEFT JOIN (SELECT to_warehouse_id, product_id, SUM(qty) AS qty FROM v_goods_in_transit WHERE company_id = $1 GROUP BY to_warehouse_id, product_id) v ON v.to_warehouse_id = b.warehouse_id AND v.product_id = b.product_id
		WHERE br.company_id = $1 AND b.qty + COALESCE(v.qty, 0) < p.min_stock AND p.is_active = true ORDER BY w.name, p.name`, companyID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var res []ReorderAlert
	for rows.Next() {
		var alert ReorderAlert
		var minStock, currentQty, target, coming pgtype.Numeric
		var supplierID pgtype.Int8
		if err := rows.Scan(&alert.ProductID, &alert.ProductName, &alert.SKU, &minStock, &alert.WarehouseID, &alert.WarehouseName, &currentQty, &target, &supplierID, &coming); err != nil {
			return nil, err
		}
		alert.MinStock = numericToFloat(minStock)
		alert.CurrentQty, alert.Coming = numericToFloat(currentQty), numericToFloat(coming)
		alert.ReorderTarget = numericToFloat(target)
		if supplierID.Valid {
			alert.PreferredSupplierID = supplierID.Int64
		}
		res = append(res, alert)
	}
	return res, rows.Err()
}

func (r *Repository) GetStockCard(ctx context.Context, filter StockCardFilter) ([]StockCardEntry, error) {
	arg := sqlc.GetStockCardParams{
		WarehouseID: filter.WarehouseID,
		ProductID:   filter.ProductID,
		FromDate:    pgtype.Timestamptz{Time: filter.From, Valid: !filter.From.IsZero()},
		ToDate:      pgtype.Timestamptz{Time: filter.To, Valid: !filter.To.IsZero()},
		Limit:       int32(filter.Limit),
	}
	if arg.Limit <= 0 {
		arg.Limit = 200
	}

	rows, err := r.queries.GetStockCard(ctx, arg)
	if err != nil {
		return nil, err
	}

	var cards []StockCardEntry
	for _, row := range rows {
		entry := StockCardEntry{
			TxCode:      row.TxCode,
			TxType:      TransactionType(row.TxType),
			PostedAt:    row.PostedAt.Time,
			QtyIn:       float64(numericToFloat(row.QtyIn)),
			QtyOut:      float64(numericToFloat(row.QtyOut)),
			BalanceQty:  float64(numericToFloat(row.BalanceQty)),
			UnitCost:    float64(numericToFloat(row.UnitCost)),
			BalanceCost: float64(numericToFloat(row.BalanceCost)),
			Note:        row.Note,
		}
		cards = append(cards, entry)
	}
	return cards, nil
}

func (r *txRepo) InsertTransaction(ctx context.Context, tx Transaction) (int64, error) {
	return r.queries.InsertTransaction(ctx, sqlc.InsertTransactionParams{
		Code:        tx.Code,
		TxType:      string(tx.Type),
		WarehouseID: pgtype.Int8{Int64: tx.WarehouseID, Valid: tx.WarehouseID != 0},
		RefModule:   tx.RefModule,
		RefID:       refUUID(tx.RefID),
		Note:        tx.Note,
		PostedAt:    pgtype.Timestamptz{Time: tx.PostedAt, Valid: true},
		CreatedBy:   pgtype.Int8{Int64: tx.CreatedBy, Valid: tx.CreatedBy != 0},
		ReturnsTxID: pgtype.Int8{Int64: tx.ReturnsTxID, Valid: tx.ReturnsTxID != 0},
	})
}

func (r *txRepo) InsertTransactionLines(ctx context.Context, txID int64, lines []TransactionLine) error {
	for _, line := range lines {
		_, err := r.tx.Exec(ctx, `INSERT INTO inventory_tx_lines
			(tx_id, product_id, qty, unit_cost, src_warehouse_id, dst_warehouse_id, lot_id, lot_assumed)
			VALUES ($1,$2,$3,$4,NULLIF($5,0),NULLIF($6,0),NULLIF($7,0),$8)`,
			txID, line.ProductID, line.Qty, line.UnitCost, line.SrcWarehouseID, line.DstWarehouseID, line.LotID, line.LotAssumed)
		if err != nil {
			return err
		}
	}
	return nil
}

func (r *txRepo) GetProductTraceability(ctx context.Context, productID int64) (ProductTraceability, error) {
	var trace ProductTraceability
	err := r.tx.QueryRow(ctx, `SELECT cost_method, track_batch, track_serial FROM products WHERE id = $1`, productID).Scan(&trace.CostMethod, &trace.TrackBatch, &trace.TrackSerial)
	return trace, err
}

func (r *txRepo) GetBalanceForUpdate(ctx context.Context, warehouseID, productID int64) (Balance, error) {
	if err := r.queries.EnsureBalance(ctx, sqlc.EnsureBalanceParams{WarehouseID: warehouseID, ProductID: productID}); err != nil {
		return Balance{}, err
	}
	row, err := r.queries.GetBalanceForUpdate(ctx, sqlc.GetBalanceForUpdateParams{
		WarehouseID: warehouseID,
		ProductID:   productID,
	})
	if err != nil {
		return Balance{}, err
	}
	return Balance{
		WarehouseID: row.WarehouseID,
		ProductID:   row.ProductID,
		Qty:         float64(numericToFloat(row.Qty)),
		AvgCost:     float64(numericToFloat(row.AvgCost)),
		UpdatedAt:   row.UpdatedAt.Time,
	}, nil
}

func (r *txRepo) AverageCostElsewhere(ctx context.Context, warehouseID, productID int64) (float64, bool, error) {
	cost, err := r.queries.AverageCostElsewhere(ctx, sqlc.AverageCostElsewhereParams{ProductID: productID, WarehouseID: warehouseID})
	return numericToFloat(cost), cost.Valid, err
}

func (r *txRepo) MovementCost(ctx context.Context, warehouseID int64, code string, productID int64) (float64, bool, error) {
	cost, err := r.queries.MovementCost(ctx, sqlc.MovementCostParams{WarehouseID: warehouseID, Code: code, ProductID: productID})
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, false, nil
	}
	return numericToFloat(cost), err == nil, err
}

func (r *txRepo) UpsertBalance(ctx context.Context, balance Balance) error {
	return r.queries.UpsertBalance(ctx, sqlc.UpsertBalanceParams{
		WarehouseID: balance.WarehouseID,
		ProductID:   balance.ProductID,
		Qty:         floatToNumeric(balance.Qty),
		AvgCost:     floatToNumeric(balance.AvgCost),
	})
}

func (r *txRepo) InsertCardEntry(ctx context.Context, card StockCardEntry, warehouseID, productID int64, txID int64) error {
	return r.queries.InsertCardEntry(ctx, sqlc.InsertCardEntryParams{
		WarehouseID: warehouseID,
		ProductID:   productID,
		TxID:        txID,
		TxCode:      card.TxCode,
		TxType:      string(card.TxType),
		QtyIn:       floatToNumeric(card.QtyIn),
		QtyOut:      floatToNumeric(card.QtyOut),
		BalanceQty:  floatToNumeric(card.BalanceQty),
		UnitCost:    floatToNumeric(card.UnitCost),
		BalanceCost: floatToNumeric(card.BalanceCost),
		PostedAt:    pgtype.Timestamptz{Time: card.PostedAt, Valid: true},
		Note:        card.Note,
	})
}

func (r *txRepo) InsertStockTake(ctx context.Context, input StockTakeInsert) (int64, error) {
	return r.queries.InsertStockTake(ctx, sqlc.InsertStockTakeParams{
		Number:      input.Number,
		WarehouseID: int32(input.WarehouseID),
		Status:      string(input.Status),
		Note:        input.Note,
		TakenAt:     pgtype.Timestamptz{Time: input.TakenAt, Valid: !input.TakenAt.IsZero()},
		CreatedBy:   input.CreatedBy,
	})
}

func (r *txRepo) ReplaceStockTakeLine(ctx context.Context, input StockTakeLineInsert) error {
	if _, err := r.queries.LockDraftStockTake(ctx, sqlc.LockDraftStockTakeParams{ID: input.StockTakeID, CompanyID: input.CompanyID}); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotDraft
		}
		return err
	}
	if err := r.queries.DeleteStockTakeLine(ctx, sqlc.DeleteStockTakeLineParams{StockTakeID: input.StockTakeID, ProductID: int32(input.ProductID)}); err != nil {
		return err
	}
	return r.queries.InsertStockTakeLine(ctx, sqlc.InsertStockTakeLineParams{
		StockTakeID: input.StockTakeID,
		ProductID:   int32(input.ProductID),
		SystemQty:   floatToNumeric(input.SystemQty),
		PhysicalQty: floatToNumeric(input.PhysicalQty),
		UnitCost:    optionalNumeric(input.UnitCost),
		Note:        input.Note,
	})
}

func (r *txRepo) PostStockTakeHeader(ctx context.Context, posting DocumentPosting) error {
	return postedOne(r.queries.PostStockTakeHeader(ctx, sqlc.PostStockTakeHeaderParams{
		ID: posting.ID, CompanyID: posting.CompanyID, PostedBy: pgtype.Int8{Int64: posting.PostedBy, Valid: posting.PostedBy != 0}, PostedAt: pgtype.Timestamptz{Time: posting.PostedAt, Valid: true},
	}))
}

func (r *txRepo) PostAdjustmentHeader(ctx context.Context, posting DocumentPosting) error {
	return postedOne(r.queries.PostAdjustmentHeader(ctx, sqlc.PostAdjustmentHeaderParams{
		ID: posting.ID, CompanyID: posting.CompanyID, PostedBy: pgtype.Int8{Int64: posting.PostedBy, Valid: posting.PostedBy != 0}, PostedAt: pgtype.Timestamptz{Time: posting.PostedAt, Valid: true},
	}))
}

// postedOne turns "no draft was changed" into ErrNotDraft.
func postedOne(rows int64, err error) error {
	if err == nil && rows == 0 {
		return ErrNotDraft
	}
	return err
}

func (r *txRepo) GetStockTake(ctx context.Context, companyID, id int64) (StockTake, error) {
	row, err := r.queries.GetStockTake(ctx, sqlc.GetStockTakeParams{ID: id, CompanyID: companyID})
	if err != nil {
		return StockTake{}, err
	}
	st := StockTake{
		ID:            row.ID,
		UUID:          uuid.UUID(row.Uuid.Bytes).String(),
		Number:        row.Number,
		WarehouseID:   int64(row.WarehouseID),
		Status:        StockTakeStatus(row.Status),
		Note:          row.Note,
		TakenAt:       row.TakenAt.Time,
		CreatedBy:     row.CreatedBy,
		PostedBy:      row.PostedBy.Int64,
		PostedAt:      row.PostedAt.Time,
		CreatedAt:     row.CreatedAt.Time,
		CreatorEmail:  row.CreatorEmail,
		WarehouseName: row.WarehouseName,
	}
	lines, err := r.queries.GetStockTakeLines(ctx, id)
	if err != nil {
		return st, err
	}
	for _, l := range lines {
		st.Lines = append(st.Lines, StockTakeLine{
			ID:          l.ID,
			StockTakeID: l.StockTakeID,
			ProductID:   int64(l.ProductID),
			ProductName: l.ProductName,
			SystemQty:   numericToFloat(l.SystemQty),
			PhysicalQty: numericToFloat(l.PhysicalQty),
			VarianceQty: numericToFloat(l.VarianceQty),
			UnitCost:    optionalFloat(l.UnitCost),
			Note:        l.Note,
		})
	}
	return st, nil
}

// --- Stock Adjustments (Transactional) ---

func (r *txRepo) InsertAdjustment(ctx context.Context, input AdjustmentInsert) (int64, error) {
	return r.queries.InsertAdjustment(ctx, sqlc.InsertAdjustmentParams{
		Number:       input.Number,
		WarehouseID:  int32(input.WarehouseID),
		Status:       string(input.Status),
		Note:         input.Note,
		AdjustmentAt: pgtype.Timestamptz{Time: input.AdjustmentAt, Valid: !input.AdjustmentAt.IsZero()},
		CreatedBy:    input.CreatedBy,
	})
}

func (r *txRepo) GetAdjustment(ctx context.Context, companyID, id int64) (StockAdjustment, error) {
	row, err := r.queries.GetAdjustment(ctx, sqlc.GetAdjustmentParams{ID: id, CompanyID: companyID})
	if err != nil {
		return StockAdjustment{}, err
	}
	return mapRowToAdjustment(row), nil
}

func (r *txRepo) GetAdjustmentLines(ctx context.Context, adjustmentID int64) ([]StockAdjustmentLine, error) {
	rows, err := r.queries.GetAdjustmentLines(ctx, adjustmentID)
	if err != nil {
		return nil, err
	}
	var lines []StockAdjustmentLine
	for _, row := range rows {
		lines = append(lines, adjustmentLine(row))
	}
	return lines, nil
}

func (r *txRepo) InsertIdempotencyKey(ctx context.Context, key, module string) error {
	_, err := r.tx.Exec(ctx, `INSERT INTO idempotency_keys (key, module, created_at) VALUES ($1, $2, NOW())`, key, module)
	return err
}

// --- Stock Adjustments (Main) ---

func (r *Repository) InsertAdjustment(ctx context.Context, input AdjustmentInsert) (int64, error) {
	return r.queries.InsertAdjustment(ctx, sqlc.InsertAdjustmentParams{
		Number:       input.Number,
		WarehouseID:  int32(input.WarehouseID),
		Status:       string(input.Status),
		Note:         input.Note,
		AdjustmentAt: pgtype.Timestamptz{Time: input.AdjustmentAt, Valid: !input.AdjustmentAt.IsZero()},
		CreatedBy:    input.CreatedBy,
	})
}

func (r *Repository) GetAdjustment(ctx context.Context, companyID, id int64) (StockAdjustment, error) {
	row, err := r.queries.GetAdjustment(ctx, sqlc.GetAdjustmentParams{ID: id, CompanyID: companyID})
	if err != nil {
		return StockAdjustment{}, err
	}
	adj := mapRowToAdjustment(row)
	lines, err := r.queries.GetAdjustmentLines(ctx, id)
	if err == nil {
		for _, l := range lines {
			adj.Lines = append(adj.Lines, adjustmentLine(l))
		}
	}
	return adj, nil
}

func (r *Repository) ListAdjustments(ctx context.Context, companyID int64) ([]StockAdjustment, error) {
	rows, err := r.queries.ListAdjustments(ctx, companyID)
	if err != nil {
		return nil, err
	}
	var res []StockAdjustment
	for _, row := range rows {
		res = append(res, StockAdjustment{
			ID:            row.ID,
			UUID:          uuid.UUID(row.Uuid.Bytes).String(),
			Number:        row.Number,
			WarehouseID:   int64(row.WarehouseID),
			Status:        StockAdjustmentStatus(row.Status),
			Note:          row.Note,
			AdjustmentAt:  row.AdjustmentAt.Time,
			CreatedBy:     row.CreatedBy,
			CreatedAt:     row.CreatedAt.Time,
			WarehouseName: row.WarehouseName,
		})
	}
	return res, nil
}

func (r *Repository) InsertAdjustmentLine(ctx context.Context, input AdjustmentLineInsert) error {
	return postedOne(r.queries.InsertAdjustmentLine(ctx, sqlc.InsertAdjustmentLineParams{
		CompanyID:    input.CompanyID,
		AdjustmentID: input.AdjustmentID,
		ProductID:    int32(input.ProductID),
		Qty:          floatToNumeric(input.Qty),
		UnitCost:     optionalNumeric(input.UnitCost),
		Note:         input.Note,
		LotNumber:    input.LotNumber,
		ExpiryDate:   dateOf(input.ExpiryDate),
	}))
}

// NextNumber implements RepositoryPort. Stock documents name no company, so
// each series counts for the installation.
func (r *Repository) NextNumber(ctx context.Context, series shared.DocumentSeries) (string, error) {
	return shared.NextDocumentNumber(ctx, r.pool, series, 0, time.Now())
}

func (r *Repository) GetAdjustmentLines(ctx context.Context, adjustmentID int64) ([]StockAdjustmentLine, error) {
	rows, err := r.queries.GetAdjustmentLines(ctx, adjustmentID)
	if err != nil {
		return nil, err
	}
	var res []StockAdjustmentLine
	for _, l := range rows {
		res = append(res, adjustmentLine(l))
	}
	return res, nil
}

func adjustmentLine(row sqlc.GetAdjustmentLinesRow) StockAdjustmentLine {
	return StockAdjustmentLine{
		ID:           row.ID,
		AdjustmentID: row.AdjustmentID,
		ProductID:    int64(row.ProductID),
		ProductName:  row.ProductName,
		Qty:          numericToFloat(row.Qty),
		UnitCost:     optionalFloat(row.UnitCost),
		Note:         row.Note,
		LotNumber:    row.LotNumber,
		ExpiryDate:   timeOf(row.ExpiryDate),
	}
}

func (r *Repository) GetInboundHistory(ctx context.Context, productID int64, warehouseID int64) ([]InboundHistoryRow, error) {
	rows, err := r.queries.GetInboundHistory(ctx, sqlc.GetInboundHistoryParams{
		ProductID:      productID,
		DstWarehouseID: pgtype.Int8{Int64: warehouseID, Valid: true},
	})
	if err != nil {
		return nil, err
	}
	result := make([]InboundHistoryRow, 0, len(rows))
	for _, row := range rows {
		result = append(result, InboundHistoryRow{Qty: numericToFloat(row.Qty), UnitCost: numericToFloat(row.UnitCost), PostedAt: row.PostedAt.Time})
	}
	return result, nil
}

func mapRowToAdjustment(row sqlc.GetAdjustmentRow) StockAdjustment {
	return StockAdjustment{
		ID:            row.ID,
		UUID:          uuid.UUID(row.Uuid.Bytes).String(),
		Number:        row.Number,
		WarehouseID:   int64(row.WarehouseID),
		Status:        StockAdjustmentStatus(row.Status),
		Note:          row.Note,
		AdjustmentAt:  row.AdjustmentAt.Time,
		CreatedBy:     row.CreatedBy,
		PostedBy:      row.PostedBy.Int64,
		PostedAt:      row.PostedAt.Time,
		CreatedAt:     row.CreatedAt.Time,
		CreatorEmail:  row.CreatorEmail,
		WarehouseName: row.WarehouseName,
	}
}

// refUUID is null for a reference that is no UUID, such as the number of a
// delivery: the module and the code of the transaction identify those.
func refUUID(s string) pgtype.UUID {
	id, err := uuid.Parse(s)
	return pgtype.UUID{Bytes: id, Valid: err == nil && id != uuid.Nil}
}

func numericToFloat(n pgtype.Numeric) float64 {
	f, _ := n.Float64Value()
	return f.Float64
}

func optionalFloat(n pgtype.Numeric) *float64 {
	if !n.Valid {
		return nil
	}
	f := numericToFloat(n)
	return &f
}

func optionalNumeric(f *float64) pgtype.Numeric {
	if f == nil {
		return pgtype.Numeric{}
	}
	return floatToNumeric(*f)
}

func floatToNumeric(f float64) pgtype.Numeric {
	var n pgtype.Numeric
	_ = n.Scan(fmt.Sprintf("%f", f))
	return n
}
