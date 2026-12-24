package inventory

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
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
	GetBalanceForUpdate(ctx context.Context, warehouseID, productID int64) (Balance, error)
	UpsertBalance(ctx context.Context, balance Balance) error
	InsertCardEntry(ctx context.Context, card StockCardEntry, warehouseID, productID int64, txID int64) error
	InsertStockTake(ctx context.Context, input StockTakeInsert) (int64, error)
	InsertStockTakeLine(ctx context.Context, input StockTakeLineInsert) error
	GetStockTake(ctx context.Context, id int64) (StockTake, error)
	UpdateStockTakeStatus(ctx context.Context, update StockTakeStatusUpdate) error

	// Stock Adjustments
	InsertAdjustment(ctx context.Context, input AdjustmentInsert) (int64, error)
	GetAdjustment(ctx context.Context, id int64) (StockAdjustment, error)
	InsertAdjustmentLine(ctx context.Context, input AdjustmentLineInsert) error
	GetAdjustmentLines(ctx context.Context, adjustmentID int64) ([]StockAdjustmentLine, error)
	UpdateAdjustmentStatus(ctx context.Context, update AdjustmentStatusUpdate) error
	GetProductTraceability(ctx context.Context, productID int64) (ProductTraceability, error)
	UpsertLot(ctx context.Context, lot InventoryLot) (InventoryLot, error)
	CreateSerial(ctx context.Context, productID, warehouseID, lotID int64, serialNumber string) error

	// Idempotency
	InsertIdempotencyKey(ctx context.Context, key, module string) error
}

type txRepo struct {
	queries *sqlc.Queries
	tx      pgx.Tx
}

// ErrBalanceNotFound indicates missing balance row.
var ErrBalanceNotFound = errors.New("inventory balance not found")

// WithTx executes the callback inside repeatable-read transaction.
func (r *Repository) WithTx(ctx context.Context, fn func(context.Context, TxRepository) error) error {
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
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

func (r *Repository) GetStockTake(ctx context.Context, id int64) (StockTake, error) {
	row, err := r.queries.GetStockTake(ctx, id)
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

func (r *Repository) UpdateStockTakeStatus(ctx context.Context, update StockTakeStatusUpdate) error {
	return r.queries.UpdateStockTakeStatus(ctx, sqlc.UpdateStockTakeStatusParams{
		ID:       update.ID,
		Status:   string(update.Status),
		PostedBy: pgtype.Int8{Int64: update.PostedBy, Valid: update.PostedBy != 0},
		PostedAt: pgtype.Timestamptz{Time: update.PostedAt, Valid: !update.PostedAt.IsZero()},
	})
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
		p.reorder_target, p.preferred_supplier_id
		FROM products p JOIN inventory_balances b ON p.id = b.product_id JOIN warehouses w ON b.warehouse_id = w.id
		JOIN branches br ON br.id = w.branch_id
		WHERE br.company_id = $1 AND b.qty < p.min_stock AND p.is_active = true ORDER BY w.name, p.name`, companyID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var res []ReorderAlert
	for rows.Next() {
		var alert ReorderAlert
		var minStock, currentQty, target pgtype.Numeric
		var supplierID pgtype.Int8
		if err := rows.Scan(&alert.ProductID, &alert.ProductName, &alert.SKU, &minStock, &alert.WarehouseID, &alert.WarehouseName, &currentQty, &target, &supplierID); err != nil {
			return nil, err
		}
		alert.MinStock = numericToFloat(minStock)
		alert.CurrentQty = numericToFloat(currentQty)
		alert.ReorderTarget = numericToFloat(target)
		if supplierID.Valid {
			alert.PreferredSupplierID = supplierID.Int64
		}
		res = append(res, ReorderAlert{
			ProductID: alert.ProductID, ProductName: alert.ProductName, SKU: alert.SKU, MinStock: alert.MinStock,
			WarehouseID: alert.WarehouseID, WarehouseName: alert.WarehouseName, CurrentQty: alert.CurrentQty,
			ReorderTarget: alert.ReorderTarget, PreferredSupplierID: alert.PreferredSupplierID,
		})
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
		RefID:       pgtype.UUID{Bytes: parseUUID(tx.RefID), Valid: tx.RefID != ""},
		Note:        tx.Note,
		PostedAt:    pgtype.Timestamptz{Time: tx.PostedAt, Valid: true},
		CreatedBy:   pgtype.Int8{Int64: tx.CreatedBy, Valid: tx.CreatedBy != 0},
	})
}

func (r *txRepo) InsertTransactionLines(ctx context.Context, txID int64, lines []TransactionLine) error {
	for _, line := range lines {
		_, err := r.tx.Exec(ctx, `INSERT INTO inventory_tx_lines
			(tx_id, product_id, qty, unit_cost, src_warehouse_id, dst_warehouse_id, lot_id, serial_id)
			VALUES ($1,$2,$3,$4,NULLIF($5,0),NULLIF($6,0),NULLIF($7,0),NULLIF($8,0))`,
			txID, line.ProductID, line.Qty, line.UnitCost, line.SrcWarehouseID, line.DstWarehouseID, line.LotID, line.SerialID)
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

func (r *txRepo) UpsertLot(ctx context.Context, lot InventoryLot) (InventoryLot, error) {
	var expiry any
	if lot.ExpiryDate != nil {
		expiry = *lot.ExpiryDate
	}
	err := r.tx.QueryRow(ctx, `INSERT INTO inventory_lots
		(product_id, warehouse_id, lot_number, expiry_date, qty_on_hand, unit_cost)
		VALUES ($1,$2,$3,$4,$5,$6)
		ON CONFLICT (product_id, warehouse_id, lot_number) DO UPDATE SET
			qty_on_hand = inventory_lots.qty_on_hand + EXCLUDED.qty_on_hand,
			expiry_date = COALESCE(EXCLUDED.expiry_date, inventory_lots.expiry_date),
			unit_cost = EXCLUDED.unit_cost, updated_at = NOW()
		RETURNING id, qty_on_hand`, lot.ProductID, lot.WarehouseID, lot.LotNumber, expiry, lot.QtyOnHand, lot.UnitCost).Scan(&lot.ID, &lot.QtyOnHand)
	return lot, err
}

func (r *txRepo) CreateSerial(ctx context.Context, productID, warehouseID, lotID int64, serialNumber string) error {
	_, err := r.tx.Exec(ctx, `INSERT INTO inventory_serials (product_id, warehouse_id, lot_id, serial_number)
		VALUES ($1,$2,NULLIF($3,0),$4)`, productID, warehouseID, lotID, serialNumber)
	return err
}

func (r *txRepo) GetBalanceForUpdate(ctx context.Context, warehouseID, productID int64) (Balance, error) {
	row, err := r.queries.GetBalanceForUpdate(ctx, sqlc.GetBalanceForUpdateParams{
		WarehouseID: warehouseID,
		ProductID:   productID,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return Balance{WarehouseID: warehouseID, ProductID: productID}, ErrBalanceNotFound
		}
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

func (r *txRepo) InsertStockTakeLine(ctx context.Context, input StockTakeLineInsert) error {
	return r.queries.InsertStockTakeLine(ctx, sqlc.InsertStockTakeLineParams{
		StockTakeID: input.StockTakeID,
		ProductID:   int32(input.ProductID),
		SystemQty:   floatToNumeric(input.SystemQty),
		PhysicalQty: floatToNumeric(input.PhysicalQty),
		Note:        input.Note,
	})
}

func (r *txRepo) GetStockTake(ctx context.Context, id int64) (StockTake, error) {
	row, err := r.queries.GetStockTake(ctx, id)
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
			Note:        l.Note,
		})
	}
	return st, nil
}

func (r *txRepo) UpdateStockTakeStatus(ctx context.Context, update StockTakeStatusUpdate) error {
	return r.queries.UpdateStockTakeStatus(ctx, sqlc.UpdateStockTakeStatusParams{
		ID:       update.ID,
		Status:   string(update.Status),
		PostedBy: pgtype.Int8{Int64: update.PostedBy, Valid: update.PostedBy != 0},
		PostedAt: pgtype.Timestamptz{Time: update.PostedAt, Valid: !update.PostedAt.IsZero()},
	})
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

func (r *txRepo) GetAdjustment(ctx context.Context, id int64) (StockAdjustment, error) {
	row, err := r.queries.GetAdjustment(ctx, id)
	if err != nil {
		return StockAdjustment{}, err
	}
	return mapRowToAdjustment(row), nil
}

func (r *txRepo) InsertAdjustmentLine(ctx context.Context, input AdjustmentLineInsert) error {
	return r.queries.InsertAdjustmentLine(ctx, sqlc.InsertAdjustmentLineParams{
		AdjustmentID: input.AdjustmentID,
		ProductID:    int32(input.ProductID),
		Qty:          floatToNumeric(input.Qty),
		Note:         input.Note,
	})
}

func (r *txRepo) GetAdjustmentLines(ctx context.Context, adjustmentID int64) ([]StockAdjustmentLine, error) {
	rows, err := r.queries.GetAdjustmentLines(ctx, adjustmentID)
	if err != nil {
		return nil, err
	}
	var lines []StockAdjustmentLine
	for _, row := range rows {
		lines = append(lines, StockAdjustmentLine{
			ID:           row.ID,
			AdjustmentID: row.AdjustmentID,
			ProductID:    int64(row.ProductID),
			Qty:          numericToFloat(row.Qty),
			Note:         row.Note,
		})
	}
	return lines, nil
}

func (r *txRepo) UpdateAdjustmentStatus(ctx context.Context, update AdjustmentStatusUpdate) error {
	return r.queries.UpdateAdjustmentStatus(ctx, sqlc.UpdateAdjustmentStatusParams{
		ID:       update.ID,
		Status:   string(update.Status),
		PostedBy: pgtype.Int8{Int64: update.PostedBy, Valid: update.PostedBy != 0},
		PostedAt: pgtype.Timestamptz{Time: update.PostedAt, Valid: !update.PostedAt.IsZero()},
	})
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

func (r *Repository) GetAdjustment(ctx context.Context, id int64) (StockAdjustment, error) {
	row, err := r.queries.GetAdjustment(ctx, id)
	if err != nil {
		return StockAdjustment{}, err
	}
	adj := mapRowToAdjustment(row)
	lines, err := r.queries.GetAdjustmentLines(ctx, id)
	if err == nil {
		for _, l := range lines {
			adj.Lines = append(adj.Lines, StockAdjustmentLine{
				ID:           l.ID,
				AdjustmentID: l.AdjustmentID,
				ProductID:    int64(l.ProductID),
				ProductName:  l.ProductName,
				Qty:          numericToFloat(l.Qty),
				Note:         l.Note,
			})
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
	return r.queries.InsertAdjustmentLine(ctx, sqlc.InsertAdjustmentLineParams{
		AdjustmentID: input.AdjustmentID,
		ProductID:    int32(input.ProductID),
		Qty:          floatToNumeric(input.Qty),
		Note:         input.Note,
	})
}

func (r *Repository) GetAdjustmentLines(ctx context.Context, adjustmentID int64) ([]StockAdjustmentLine, error) {
	rows, err := r.queries.GetAdjustmentLines(ctx, adjustmentID)
	if err != nil {
		return nil, err
	}
	var res []StockAdjustmentLine
	for _, l := range rows {
		res = append(res, StockAdjustmentLine{
			ID:           l.ID,
			AdjustmentID: l.AdjustmentID,
			ProductID:    int64(l.ProductID),
			ProductName:  l.ProductName,
			Qty:          numericToFloat(l.Qty),
			Note:         l.Note,
		})
	}
	return res, nil
}

func (r *Repository) UpdateAdjustmentStatus(ctx context.Context, update AdjustmentStatusUpdate) error {
	return r.queries.UpdateAdjustmentStatus(ctx, sqlc.UpdateAdjustmentStatusParams{
		ID:       update.ID,
		Status:   string(update.Status),
		PostedBy: pgtype.Int8{Int64: update.PostedBy, Valid: update.PostedBy != 0},
		PostedAt: pgtype.Timestamptz{Time: update.PostedAt, Valid: !update.PostedAt.IsZero()},
	})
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

func parseUUID(s string) [16]byte {
	if s == "" {
		return [16]byte{}
	}
	id, err := uuid.Parse(s)
	if err != nil {
		return [16]byte{}
	}
	return id
}

func numericToFloat(n pgtype.Numeric) float64 {
	f, _ := n.Float64Value()
	return f.Float64
}

func floatToNumeric(f float64) pgtype.Numeric {
	var n pgtype.Numeric
	_ = n.Scan(fmt.Sprintf("%f", f))
	return n
}
