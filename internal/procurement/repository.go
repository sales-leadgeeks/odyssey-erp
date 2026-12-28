package procurement

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
	"github.com/odyssey-erp/odyssey-erp/internal/units"
)

// Repository provides PostgreSQL backed persistence.
type Repository struct {
	pool    *pgxpool.Pool
	queries *sqlc.Queries
}

// NewRepository constructs a repository.
func NewRepository(pool *pgxpool.Pool) *Repository {
	return &Repository{
		pool:    pool,
		queries: sqlc.New(pool),
	}
}

// TxRepository exposes transactional operations.
type TxRepository interface {
	CreatePR(ctx context.Context, pr PurchaseRequest) (int64, error)
	InsertPRLine(ctx context.Context, companyID int64, line PRLine) error
	// MovePRStatus refuses a request whose status is no longer that of pr.
	MovePRStatus(ctx context.Context, pr PurchaseRequest, to PRStatus) error
	CreatePO(ctx context.Context, po PurchaseOrder) (int64, error)
	InsertPOLine(ctx context.Context, companyID int64, line POLine) error
	// UpdateDraftPO replaces a draft with its lines; ErrInvalidState when it is none. Lines that
	// keep their product stay, with what refers to them.
	UpdateDraftPO(ctx context.Context, po PurchaseOrder, lines []POLine) error
	// ReadPO reads an order that this transaction has locked.
	ReadPO(ctx context.Context, companyID, id int64) (PurchaseOrder, []POLine, error)
	// CancelGRN drops a draft receipt, ErrInvalidState when it is none.
	CancelGRN(ctx context.Context, id, companyID int64) error
	// MovePOStatus locks the order and refuses one whose status is no longer that
	// of po.
	MovePOStatus(ctx context.Context, po PurchaseOrder, to POStatus) error
	SetPOApproval(ctx context.Context, companyID, id, approvedBy int64, approvedAt time.Time) error
	CreateGRN(ctx context.Context, grn GoodsReceipt) (int64, error)
	// ValidateGRNQuantities locks the purchase order and verifies that the
	// requested receipt still fits within its remaining quantity. It must run
	// before creating the GRN header so concurrent receipts cannot both consume
	// the same remaining quantity.
	ValidateGRNQuantities(ctx context.Context, poID, supplierID int64, lines []GRNLineInput) error
	InsertGRNLine(ctx context.Context, line GRNLine) error
	// ReceivedParts returns what other receipts of an order that is locked have kept.
	ReceivedParts(ctx context.Context, companyID, order, except int64) ([]ReceivedPart, error)
	// PostGRNHeader locks a draft receipt and marks it as posted,
	// ErrInvalidState when it is no draft. A second posting waits for the first.
	// The rate is the zero value for a receipt in the currency of the company.
	PostGRNHeader(ctx context.Context, id, companyID int64, rate fx.FXQuote) error
	// ProductsBookedForGRN locks the receipt and returns the products of which
	// an earlier release booked one line before it failed to post it. That
	// release may still be running, so the lock comes first.
	ProductsBookedForGRN(ctx context.Context, id, companyID int64, refs []uuid.UUID) ([]int64, error)

	// Goods return operations
	CreateGoodsReturnGRN(ctx context.Context, ret GoodsReturnGRN) (int64, error)
	InsertGoodsReturnGRNLine(ctx context.Context, line GoodsReturnGRNLine) error
	ConfirmGoodsReturnGRN(ctx context.Context, companyID, id, actorID int64) error
	CancelGoodsReturnGRN(ctx context.Context, companyID, id, actorID int64) error
	// ReturnValues returns what the lines of a return that was just confirmed had cost when they came, in the currency of
	// the company, for those of a receipt that has values. All returns of a line together come to what it was posted with.
	ReturnValues(ctx context.Context, id int64) (map[int64]fx.Decimal, error)

	// PGXTx is the transaction, for stock and ledger.
	PGXTx() pgx.Tx
}

// ReadCommittedRepositoryPort is for transactions that lock what they change
// before they read it: a receipt locks its purchase order and then counts what
// has been received, a posting locks its document and then the stock. Waiting
// for the lock has to show them what the other one did. The usual transaction
// is REPEATABLE READ and fails there instead.
type ReadCommittedRepositoryPort interface {
	WithReadCommittedTx(ctx context.Context, fn func(context.Context, TxRepository) error) error
}

type txRepo struct {
	queries *sqlc.Queries
	tx      pgx.Tx
}

// WithTx wraps callback in repeatable-read transaction.
func (r *Repository) WithTx(ctx context.Context, fn func(context.Context, TxRepository) error) error {
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
	if err != nil {
		return err
	}
	wrapper := &txRepo{
		queries: r.queries.WithTx(tx),
		tx:      tx,
	}
	if err := fn(ctx, wrapper); err != nil {
		_ = tx.Rollback(ctx)
		return err
	}
	return tx.Commit(ctx)
}

// WithReadCommittedTx implements ReadCommittedRepositoryPort.
func (r *Repository) WithReadCommittedTx(ctx context.Context, fn func(context.Context, TxRepository) error) error {
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return err
	}
	wrapper := &txRepo{
		queries: r.queries.WithTx(tx),
		tx:      tx,
	}
	if err := fn(ctx, wrapper); err != nil {
		_ = tx.Rollback(ctx)
		return err
	}
	return tx.Commit(ctx)
}

// Fetch helpers

// ofCompany is the company of a document, or none: a document of an earlier release may have
// none, and is found by companyID 0 only.
func ofCompany(companyID int64) pgtype.Int8 {
	return pgtype.Int8{Int64: companyID, Valid: companyID != 0}
}

// GetPR returns purchase request and lines.
func (r *Repository) GetPR(ctx context.Context, companyID, id int64) (PurchaseRequest, []PRLine, error) {
	row, err := r.queries.GetPR(ctx, sqlc.GetPRParams{ID: id, CompanyID: ofCompany(companyID)})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return PurchaseRequest{}, nil, ErrNotFound
		}
		return PurchaseRequest{}, nil, err
	}
	pr := PurchaseRequest{
		ID:        row.ID,
		Number:    row.Number,
		RequestBy: row.RequestBy,
		Status:    PRStatus(row.Status),
		Note:      row.Note,
	}
	if row.SupplierID.Valid {
		pr.SupplierID = row.SupplierID.Int64
	}
	if row.CompanyID.Valid {
		pr.CompanyID = row.CompanyID.Int64
	}

	lineRows, err := r.queries.GetPRLines(ctx, id)
	if err != nil {
		return PurchaseRequest{}, nil, err
	}
	var lines []PRLine
	for _, l := range lineRows {
		line := PRLine{
			ID:        l.ID,
			PRID:      l.PrID,
			ProductID: l.ProductID,
			Note:      l.Note,
		}
		if l.Qty.Valid {
			f, _ := l.Qty.Float64Value()
			line.Qty = f.Float64
		}
		lines = append(lines, line)
	}
	written, err := units.Of(ctx, r.pool, units.RequestLines, idsOf(lines, func(l PRLine) int64 { return l.ID }))
	for i := range lines {
		lines[i].Written = written[lines[i].ID]
	}
	return pr, lines, err
}

// CompanyOfOrder implements RepositoryPort.
func (r *Repository) CompanyOfOrder(ctx context.Context, id int64) (int64, error) {
	companyID, err := r.queries.CompanyOfOrder(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		err = nil
	}
	return companyID, err
}

// GetPO returns purchase order and lines.
func (r *Repository) GetPO(ctx context.Context, companyID, id int64) (PurchaseOrder, []POLine, error) {
	return readPO(ctx, r.pool, companyID, id)
}

func (tx *txRepo) ReadPO(ctx context.Context, companyID, id int64) (PurchaseOrder, []POLine, error) {
	return readPO(ctx, tx.tx, companyID, id)
}

func readPO(ctx context.Context, db sqlc.DBTX, companyID, id int64) (PurchaseOrder, []POLine, error) {
	queries := sqlc.New(db)
	row, err := queries.GetPO(ctx, sqlc.GetPOParams{ID: id, CompanyID: ofCompany(companyID)})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return PurchaseOrder{}, nil, ErrNotFound
		}
		return PurchaseOrder{}, nil, err
	}
	po := PurchaseOrder{
		ID:         row.ID,
		Number:     row.Number,
		SupplierID: row.SupplierID,
		Status:     POStatus(row.Status),
		Currency:   row.Currency,
		Note:       row.Note,
		Service:    row.IsService,
	}
	if row.ExpectedWarehouseID.Valid {
		po.ExpectedWarehouseID = row.ExpectedWarehouseID.Int64
	}
	if row.ExpectedDate.Valid {
		po.ExpectedDate = row.ExpectedDate.Time
	}
	if row.CompanyID.Valid {
		po.CompanyID = row.CompanyID.Int64
	}

	lineRows, err := queries.GetPOLines(ctx, id)
	if err != nil {
		return PurchaseOrder{}, nil, err
	}
	var lines []POLine
	for _, l := range lineRows {
		line := POLine{
			ID:        l.ID,
			POID:      l.PoID,
			ProductID: l.ProductID,
			Note:      l.Note,
		}
		if l.Qty.Valid {
			f, _ := l.Qty.Float64Value()
			line.Qty = f.Float64
		}
		if l.Price.Valid {
			f, _ := l.Price.Float64Value()
			line.Price = f.Float64
		}
		if l.TaxID.Valid {
			line.TaxID = l.TaxID.Int64
		}
		lines = append(lines, line)
	}
	written, err := units.Of(ctx, db, units.OrderLines, idsOf(lines, func(l POLine) int64 { return l.ID }))
	for i := range lines {
		lines[i].Written = written[lines[i].ID]
	}
	return po, lines, err
}

// GetGRN returns GRN and lines.
// GRNCurrencies implements RepositoryPort.
func (r *Repository) GRNCurrencies(ctx context.Context, id, companyID int64) (currency, base string, err error) {
	row, err := r.queries.GRNCurrencies(ctx, sqlc.GRNCurrenciesParams{ID: id, CompanyID: ofCompany(companyID)})
	return row.Currency, row.BaseCurrency, err
}

// GRNDocument reads a goods receipt of the company, or ErrNotFound.
func (r *Repository) GRNDocument(ctx context.Context, companyID, id int64) (GRNDocument, error) {
	var d GRNDocument
	err := r.pool.QueryRow(ctx, `SELECT g.id, COALESCE(g.company_id, 0), g.number, g.status, g.received_at, g.note, s.name, w.name, COALESCE(o.number, ''), COALESCE(o.currency, ''), COALESCE(TRIM_SCALE(g.fx_rate)::text || ' (' || g.fx_rate_source || ', ' || g.fx_rate_date || ')', '')
		FROM grns g JOIN suppliers s ON s.id=g.supplier_id JOIN warehouses w ON w.id=g.warehouse_id JOIN branches b ON b.id=w.branch_id LEFT JOIN pos o ON o.id=g.po_id
		WHERE g.id=$1 AND COALESCE(g.company_id, b.company_id)=$2`, id, companyID).
		Scan(&d.GRN.ID, &d.GRN.CompanyID, &d.GRN.Number, &d.GRN.Status, &d.GRN.ReceivedAt, &d.GRN.Note, &d.Supplier, &d.Warehouse, &d.PONumber, &d.Currency, &d.Rate)
	if errors.Is(err, pgx.ErrNoRows) {
		return GRNDocument{}, ErrNotFound
	}
	if err != nil {
		return GRNDocument{}, err
	}
	rows, err := r.pool.Query(ctx, `SELECT p.sku||' — '||p.name, TRIM_SCALE(COALESCE(l.written_qty,l.qty))::text, CASE WHEN COUNT(l.written_unit_id) OVER () > 0 THEN COALESCE(l.written_unit,u.code) ELSE '' END, ROUND(COALESCE(l.written_price,l.unit_cost),2)::text FROM grn_lines l JOIN products p ON p.id=l.product_id JOIN units u ON u.id=p.unit_id WHERE l.grn_id=$1 ORDER BY l.id`, id)
	if err != nil {
		return GRNDocument{}, err
	}
	d.Lines, err = pgx.CollectRows(rows, pgx.RowToStructByPos[GRNDocumentLine])
	return d, err
}

func (r *Repository) GetGRN(ctx context.Context, companyID, id int64) (GoodsReceipt, []GRNLine, error) {
	row, err := r.queries.GetGRN(ctx, sqlc.GetGRNParams{ID: id, CompanyID: ofCompany(companyID)})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return GoodsReceipt{}, nil, ErrNotFound
		}
		return GoodsReceipt{}, nil, err
	}
	grn := GoodsReceipt{
		ID:          row.ID,
		Number:      row.Number,
		SupplierID:  row.SupplierID,
		WarehouseID: row.WarehouseID,
		Status:      GRNStatus(row.Status),
		Note:        row.Note,
	}
	if row.PoID.Valid {
		grn.POID = row.PoID.Int64
	}
	if row.ReceivedAt.Valid {
		grn.ReceivedAt = row.ReceivedAt.Time
	}
	if row.CompanyID.Valid {
		grn.CompanyID = row.CompanyID.Int64
	}

	lineRows, err := r.pool.Query(ctx, `SELECT id, grn_id, product_id, qty, unit_cost, lot_number, expiry_date, serial_numbers, COALESCE(value::text, ''), value_typed FROM grn_lines WHERE grn_id = $1 ORDER BY id`, id)
	if err != nil {
		return GoodsReceipt{}, nil, err
	}
	defer lineRows.Close()
	var lines []GRNLine
	for lineRows.Next() {
		line := GRNLine{}
		var qty, unitCost pgtype.Numeric
		var lot pgtype.Text
		var expiry pgtype.Date
		var value string
		if err := lineRows.Scan(&line.ID, &line.GRNID, &line.ProductID, &qty, &unitCost, &lot, &expiry, &line.SerialNumbers, &value, &line.Typed); err != nil {
			return GoodsReceipt{}, nil, err
		}
		quantity, _ := qty.Float64Value()
		cost, _ := unitCost.Float64Value()
		line.Qty = quantity.Float64
		line.UnitCost = cost.Float64
		if lot.Valid {
			line.LotNumber = lot.String
		}
		if expiry.Valid {
			value := expiry.Time
			line.ExpiryDate = &value
		}
		if line.Value, err = decimalOf(value); err != nil {
			return GoodsReceipt{}, nil, err
		}
		lines = append(lines, line)
	}
	if err := lineRows.Err(); err != nil {
		return GoodsReceipt{}, nil, err
	}
	written, err := units.Of(ctx, r.pool, units.ReceiptLines, idsOf(lines, func(l GRNLine) int64 { return l.ID }))
	for i := range lines {
		lines[i].Written = written[lines[i].ID]
	}
	return grn, lines, err
}

func idsOf[L any](lines []L, id func(L) int64) []int64 {
	ids := make([]int64, len(lines))
	for i, line := range lines {
		ids[i] = id(line)
	}
	return ids
}

// decimalOf reads a number that may be missing, which is an empty text.
func decimalOf(text string) (*fx.Decimal, error) {
	if text == "" {
		return nil, nil
	}
	value, err := fx.ParseDecimal(text)
	return &value, err
}

// POExistsByNumber checks if a PO with the given number already exists.
func (r *Repository) POExistsByNumber(ctx context.Context, companyID int64, number string) (bool, error) {
	return r.queries.POExistsByNumber(ctx, sqlc.POExistsByNumberParams{Number: number, CompanyID: companyID})
}

// NextNumber implements RepositoryPort.
func (r *Repository) NextNumber(ctx context.Context, series shared.DocumentSeries, companyID int64) (string, error) {
	return shared.NextDocumentNumber(ctx, r.pool, series, companyID, time.Now())
}

// ListPOs returns purchase orders with supplier name and total.
func (r *Repository) ListPOs(ctx context.Context, limit, offset int, filters ListFilters) ([]POListItem, int, error) {
	// Count query
	countSQL := `SELECT COUNT(*) FROM pos p WHERE 1=1`
	args := []any{}
	argNum := 1

	if filters.CompanyID > 0 {
		countSQL += ` AND p.company_id = $` + itoa(argNum)
		args = append(args, filters.CompanyID)
		argNum++
	}
	if filters.Status != "" {
		countSQL += ` AND p.status = $` + itoa(argNum)
		args = append(args, filters.Status)
		argNum++
	}
	if filters.SupplierID > 0 {
		countSQL += ` AND p.supplier_id = $` + itoa(argNum)
		args = append(args, filters.SupplierID)
		argNum++
	}
	if filters.Search != "" {
		countSQL += ` AND p.number ILIKE $` + itoa(argNum)
		args = append(args, "%"+filters.Search+"%")
	}

	var total int
	if err := r.pool.QueryRow(ctx, countSQL, args...).Scan(&total); err != nil {
		return nil, 0, err
	}

	// Data query with JOIN
	dataSQL := `SELECT p.id, p.number, p.supplier_id, COALESCE(s.name, '') AS supplier_name,
		p.status, p.currency, COALESCE(p.expected_date, CURRENT_DATE), p.created_at,
		COALESCE((SELECT SUM(COALESCE(ROUND(written_qty * written_price, 2), qty * price)) FROM po_lines WHERE po_id = p.id), 0) AS total
	FROM pos p
	LEFT JOIN suppliers s ON s.id = p.supplier_id
	WHERE 1=1`

	args2 := []any{}
	argNum2 := 1
	if filters.CompanyID > 0 {
		dataSQL += ` AND p.company_id = $` + itoa(argNum2)
		args2 = append(args2, filters.CompanyID)
		argNum2++
	}
	if filters.Status != "" {
		dataSQL += ` AND p.status = $` + itoa(argNum2)
		args2 = append(args2, filters.Status)
		argNum2++
	}
	if filters.SupplierID > 0 {
		dataSQL += ` AND p.supplier_id = $` + itoa(argNum2)
		args2 = append(args2, filters.SupplierID)
		argNum2++
	}
	if filters.Search != "" {
		dataSQL += ` AND p.number ILIKE $` + itoa(argNum2)
		args2 = append(args2, "%"+filters.Search+"%")
		argNum2++
	}

	// ORDER BY with sorting
	orderBy := sortOrderPO(filters.SortBy, filters.SortDir)
	dataSQL += ` ORDER BY ` + orderBy + ` LIMIT $` + itoa(argNum2) + ` OFFSET $` + itoa(argNum2+1)
	args2 = append(args2, limit, offset)

	rows, err := r.pool.Query(ctx, dataSQL, args2...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	var items []POListItem
	for rows.Next() {
		var item POListItem
		if err := rows.Scan(&item.ID, &item.Number, &item.SupplierID, &item.SupplierName,
			&item.Status, &item.Currency, &item.ExpectedDate, &item.CreatedAt, &item.Total); err != nil {
			return nil, 0, err
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	return items, total, nil
}

// ListGRNs returns goods receipts with supplier and warehouse names.
func (r *Repository) ListGRNs(ctx context.Context, limit, offset int, filters ListFilters) ([]GRNListItem, int, error) {
	// Count query
	countSQL := `SELECT COUNT(*) FROM grns g WHERE 1=1`
	args := []any{}
	argNum := 1

	if filters.CompanyID > 0 {
		countSQL += ` AND g.company_id = $` + itoa(argNum)
		args = append(args, filters.CompanyID)
		argNum++
	}
	if filters.Status != "" {
		countSQL += ` AND g.status = $` + itoa(argNum)
		args = append(args, filters.Status)
		argNum++
	}
	if filters.SupplierID > 0 {
		countSQL += ` AND g.supplier_id = $` + itoa(argNum)
		args = append(args, filters.SupplierID)
		argNum++
	}
	if filters.Search != "" {
		countSQL += ` AND g.number ILIKE $` + itoa(argNum)
		args = append(args, "%"+filters.Search+"%")
	}

	var total int
	if err := r.pool.QueryRow(ctx, countSQL, args...).Scan(&total); err != nil {
		return nil, 0, err
	}

	// Data query with JOINs
	dataSQL := `SELECT g.id, g.number, COALESCE(g.po_id, 0), COALESCE(p.number, '') AS po_number,
		g.supplier_id, COALESCE(s.name, '') AS supplier_name,
		g.warehouse_id, COALESCE(w.name, '') AS warehouse_name,
		g.status, g.received_at, g.created_at
	FROM grns g
	LEFT JOIN pos p ON p.id = g.po_id
	LEFT JOIN suppliers s ON s.id = g.supplier_id
	LEFT JOIN warehouses w ON w.id = g.warehouse_id
	WHERE 1=1`

	args2 := []any{}
	argNum2 := 1
	if filters.CompanyID > 0 {
		dataSQL += ` AND g.company_id = $` + itoa(argNum2)
		args2 = append(args2, filters.CompanyID)
		argNum2++
	}
	if filters.Status != "" {
		dataSQL += ` AND g.status = $` + itoa(argNum2)
		args2 = append(args2, filters.Status)
		argNum2++
	}
	if filters.SupplierID > 0 {
		dataSQL += ` AND g.supplier_id = $` + itoa(argNum2)
		args2 = append(args2, filters.SupplierID)
		argNum2++
	}
	if filters.Search != "" {
		dataSQL += ` AND g.number ILIKE $` + itoa(argNum2)
		args2 = append(args2, "%"+filters.Search+"%")
		argNum2++
	}

	// ORDER BY with sorting
	orderBy := sortOrderGRN(filters.SortBy, filters.SortDir)
	dataSQL += ` ORDER BY ` + orderBy + ` LIMIT $` + itoa(argNum2) + ` OFFSET $` + itoa(argNum2+1)
	args2 = append(args2, limit, offset)

	rows, err := r.pool.Query(ctx, dataSQL, args2...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	var items []GRNListItem
	for rows.Next() {
		var item GRNListItem
		if err := rows.Scan(&item.ID, &item.Number, &item.POID, &item.PONumber,
			&item.SupplierID, &item.SupplierName, &item.WarehouseID, &item.WarehouseName,
			&item.Status, &item.ReceivedAt, &item.CreatedAt); err != nil {
			return nil, 0, err
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	return items, total, nil
}

// itoa converts int to string for dynamic query building.
func itoa(i int) string {
	return fmt.Sprintf("%d", i)
}

// numericOf converts a float64 into a pgtype.Numeric. Scanning a formatted
// finite float cannot fail, so the (impossible) error is deliberately ignored.
func numericOf(f float64) pgtype.Numeric {
	var n pgtype.Numeric
	_ = n.Scan(fmt.Sprintf("%f", f))
	return n
}

// sortOrderPO returns a safe ORDER BY clause for PO queries.
func sortOrderPO(sortBy, sortDir string) string {
	dir := "DESC"
	if sortDir == "asc" {
		dir = "ASC"
	}
	switch sortBy {
	case "number":
		return "p.number " + dir
	case "supplier":
		return "supplier_name " + dir
	case "expected_date":
		return "p.expected_date " + dir
	case "total":
		return "total " + dir
	case "status":
		return "p.status " + dir
	default:
		return "p.created_at DESC"
	}
}

// sortOrderGRN returns a safe ORDER BY clause for GRN queries.
func sortOrderGRN(sortBy, sortDir string) string {
	dir := "DESC"
	if sortDir == "asc" {
		dir = "ASC"
	}
	switch sortBy {
	case "number":
		return "g.number " + dir
	case "supplier":
		return "supplier_name " + dir
	case "received_at":
		return "g.received_at " + dir
	case "status":
		return "g.status " + dir
	default:
		return "g.created_at DESC"
	}
}

// notOurs turns "nothing was inserted" into an invalid input: the statement
// found no supplier or warehouse the company may use.
func notOurs(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrValidation
	}
	return err
}

func (tx *txRepo) CreatePR(ctx context.Context, pr PurchaseRequest) (int64, error) {
	var supplierID pgtype.Int8
	if pr.SupplierID != 0 {
		supplierID = pgtype.Int8{Int64: pr.SupplierID, Valid: true}
	}
	id, err := tx.queries.CreatePR(ctx, sqlc.CreatePRParams{
		Number:     pr.Number,
		SupplierID: supplierID,
		RequestBy:  pr.RequestBy,
		Status:     string(pr.Status),
		Note:       pr.Note,
		CompanyID:  pgtype.Int8{Int64: pr.CompanyID, Valid: pr.CompanyID > 0},
	})
	return id, notOurs(err)
}

func (tx *txRepo) InsertPRLine(ctx context.Context, companyID int64, line PRLine) error {
	qty := numericOf(line.Qty)

	id, err := tx.queries.InsertPRLine(ctx, sqlc.InsertPRLineParams{
		CompanyID: companyID,
		PrID:      line.PRID,
		ProductID: line.ProductID,
		Qty:       qty,
		Note:      line.Note,
	})
	if err != nil {
		return notOurs(err)
	}
	return units.Keep(ctx, tx.tx, units.RequestLines, id, line.Written)
}

func (tx *txRepo) MovePRStatus(ctx context.Context, pr PurchaseRequest, to PRStatus) error {
	return changedOne(tx.queries.MovePRStatus(ctx, sqlc.MovePRStatusParams{ID: pr.ID, CompanyID: pr.CompanyID, FromStatus: string(pr.Status), ToStatus: string(to)}))
}

func (tx *txRepo) CancelGRN(ctx context.Context, id, companyID int64) error {
	return changedOne(tx.queries.CancelGRN(ctx, sqlc.CancelGRNParams{ID: id, CompanyID: ofCompany(companyID)}))
}

func (tx *txRepo) UpdateDraftPO(ctx context.Context, po PurchaseOrder, lines []POLine) error {
	was, _, err := tx.ReadPO(ctx, po.CompanyID, po.ID)
	if err != nil {
		return err
	}
	if err := changedOne(tx.queries.UpdateDraftPO(ctx, sqlc.UpdateDraftPOParams{ID: po.ID, CompanyID: po.CompanyID, SupplierID: po.SupplierID, WarehouseID: po.ExpectedWarehouseID,
		Currency: po.Currency, ExpectedDate: pgtype.Date{Time: po.ExpectedDate, Valid: !po.ExpectedDate.IsZero()}, Note: po.Note, IsService: po.Service, ActorID: requestUser(ctx)})); err != nil {
		return err
	}
	_, left, err := tx.ReadPO(ctx, po.CompanyID, po.ID)
	if err != nil {
		return err
	}
	for _, line := range lines {
		i := slices.IndexFunc(left, func(was POLine) bool { return was.ProductID == line.ProductID })
		if i < 0 {
			if err := tx.InsertPOLine(ctx, po.CompanyID, line); err != nil {
				return err
			}
			continue
		}
		if err := tx.queries.UpdatePOLine(ctx, sqlc.UpdatePOLineParams{ID: left[i].ID, CompanyID: po.CompanyID, CurrencyChanged: was.Currency != po.Currency, Qty: numericOf(line.Qty), Price: numericOf(line.Price), Each: numericOf(line.Written.Or(line.Qty, line.Price).Price), UnitID: line.Written.ID, TaxID: pgtype.Int8{Int64: line.TaxID, Valid: line.TaxID != 0}, Note: line.Note}); err != nil {
			return err
		}
		if err := units.Keep(ctx, tx.tx, units.OrderLines, left[i].ID, line.Written); err != nil {
			return err
		}
		left = slices.Delete(left, i, i+1)
	}
	gone := make([]int64, len(left))
	for i, line := range left {
		gone[i] = line.ID
	}
	return tx.queries.DeletePOLines(ctx, sqlc.DeletePOLinesParams{PoID: po.ID, Lines: gone})
}

func (tx *txRepo) CreatePO(ctx context.Context, po PurchaseOrder) (int64, error) {
	var expectedDate pgtype.Date
	if !po.ExpectedDate.IsZero() {
		expectedDate = pgtype.Date{Time: po.ExpectedDate, Valid: true}
	}
	id, err := tx.queries.CreatePO(ctx, sqlc.CreatePOParams{
		Number:       po.Number,
		SupplierID:   po.SupplierID,
		Status:       string(po.Status),
		Currency:     po.Currency,
		ExpectedDate: expectedDate,
		ID:           po.ExpectedWarehouseID,
		Note:         po.Note,
		CompanyID:    pgtype.Int8{Int64: po.CompanyID, Valid: po.CompanyID > 0},
		IsService:    po.Service,
		ActorID:      requestUser(ctx),
	})
	return id, notOurs(err)
}

func (tx *txRepo) InsertPOLine(ctx context.Context, companyID int64, line POLine) error {
	qty := numericOf(line.Qty)
	price := numericOf(line.Price)
	var taxID pgtype.Int8
	if line.TaxID != 0 {
		taxID = pgtype.Int8{Int64: line.TaxID, Valid: true}
	}

	id, err := tx.queries.InsertPOLine(ctx, sqlc.InsertPOLineParams{
		CompanyID: companyID,
		PoID:      line.POID,
		ProductID: line.ProductID,
		Qty:       qty,
		Price:     price,
		TaxID:     taxID,
		Note:      line.Note,
	})
	if err != nil {
		return notOurs(err)
	}
	return units.Keep(ctx, tx.tx, units.OrderLines, id, line.Written)
}

func (tx *txRepo) MovePOStatus(ctx context.Context, po PurchaseOrder, to POStatus) error {
	return changedOne(tx.queries.MovePOStatus(ctx, sqlc.MovePOStatusParams{ID: po.ID, CompanyID: po.CompanyID, FromStatus: string(po.Status), ToStatus: string(to)}))
}

func (tx *txRepo) SetPOApproval(ctx context.Context, companyID, id, approvedBy int64, approvedAt time.Time) error {
	var appBy pgtype.Int8
	if approvedBy != 0 {
		appBy = pgtype.Int8{Int64: approvedBy, Valid: true}
	}
	var appAt pgtype.Timestamptz
	if !approvedAt.IsZero() {
		appAt = pgtype.Timestamptz{Time: approvedAt, Valid: true}
	}

	return shared.Changed(tx.queries.SetPOApproval(ctx, sqlc.SetPOApprovalParams{
		ApprovedBy: appBy,
		ApprovedAt: appAt,
		ID:         id,
		CompanyID:  ofCompany(companyID),
	}))
}

func (tx *txRepo) CreateGRN(ctx context.Context, grn GoodsReceipt) (int64, error) {
	var poID pgtype.Int8
	if grn.POID != 0 {
		poID = pgtype.Int8{Int64: grn.POID, Valid: true}
	}
	var receivedAt pgtype.Timestamptz
	if !grn.ReceivedAt.IsZero() {
		receivedAt = pgtype.Timestamptz{Time: grn.ReceivedAt, Valid: true}
	}

	return tx.queries.CreateGRN(ctx, sqlc.CreateGRNParams{
		Number:      grn.Number,
		PoID:        poID,
		SupplierID:  grn.SupplierID,
		WarehouseID: grn.WarehouseID,
		Status:      string(grn.Status),
		ReceivedAt:  receivedAt,
		Note:        grn.Note,
		CompanyID:   pgtype.Int8{Int64: grn.CompanyID, Valid: grn.CompanyID > 0},
	})
}

// ValidateGRNQuantities serializes receipt allocation on the parent purchase
// order row and compares the requested quantities with all non-cancelled GRNs.
// Draft receipts are included because their quantities are reserved as soon as
// the draft is created; cancellation releases that reservation.
func (tx *txRepo) ValidateGRNQuantities(ctx context.Context, poID, supplierID int64, lines []GRNLineInput) error {
	var status string
	var poSupplierID int64
	if err := tx.tx.QueryRow(ctx, `SELECT status, supplier_id FROM pos WHERE id = $1 FOR UPDATE`, poID).Scan(&status, &poSupplierID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		return err
	}
	if status != string(POStatusApproved) {
		return ErrInvalidState
	}
	if supplierID != poSupplierID {
		return fmt.Errorf("%w: GRN supplier does not match PO supplier", ErrValidation)
	}

	requested := make(map[int64]fx.Decimal, len(lines))
	zero := fx.MustDecimal("0")
	for _, line := range lines {
		qty, err := fx.FromLegacyFloat(line.Qty, 4)
		if line.ProductID <= 0 || err != nil || qty.Cmp(zero) <= 0 {
			return fmt.Errorf("%w: quantity for product %d must be positive", ErrValidation, line.ProductID)
		}
		requested[line.ProductID] = requested[line.ProductID].Add(qty)
	}

	rows, err := tx.tx.Query(ctx, `
		WITH ordered AS (
			SELECT product_id, SUM(qty) AS qty
			FROM po_lines
			WHERE po_id = $1
			GROUP BY product_id
		), received AS (
			-- What went back to the supplier can come again.
			SELECT gl.product_id, SUM(gl.qty - COALESCE((SELECT SUM(x.quantity_returned) FROM goods_return_grn_lines x JOIN goods_return_grns h ON h.id = x.goods_return_grn_id WHERE x.grn_line_id = gl.id AND h.status = 'CONFIRMED'), 0)) AS qty
			FROM grn_lines gl
			JOIN grns g ON g.id = gl.grn_id
			WHERE g.po_id = $1 AND g.status IN ('DRAFT', 'POSTED')
			GROUP BY gl.product_id
		)
		SELECT o.product_id, o.qty::text, COALESCE(r.qty, 0)::text
		FROM ordered o
		LEFT JOIN received r ON r.product_id = o.product_id
		ORDER BY o.product_id`, poID)
	if err != nil {
		return err
	}
	defer rows.Close()

	ordered := make(map[int64]fx.Decimal)
	received := make(map[int64]fx.Decimal)
	for rows.Next() {
		var productID int64
		var orderedText, receivedText string
		if err := rows.Scan(&productID, &orderedText, &receivedText); err != nil {
			return err
		}
		orderedQty, err := fx.ParseDecimal(orderedText)
		if err != nil {
			return fmt.Errorf("%w: invalid PO quantity for product %d", ErrValidation, productID)
		}
		receivedQty, err := fx.ParseDecimal(receivedText)
		if err != nil {
			return fmt.Errorf("%w: invalid received quantity for product %d", ErrValidation, productID)
		}
		ordered[productID] = orderedQty
		received[productID] = receivedQty
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(ordered) == 0 {
		return fmt.Errorf("%w: PO must contain at least one line", ErrValidation)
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

func (tx *txRepo) InsertGRNLine(ctx context.Context, line GRNLine) error {
	var expiry any
	if line.ExpiryDate != nil {
		expiry = *line.ExpiryDate
	}
	var value *string
	if line.Value != nil {
		text := line.Value.String()
		value = &text
	}
	var id int64
	err := tx.tx.QueryRow(ctx, `INSERT INTO grn_lines (grn_id, product_id, qty, unit_cost, lot_number, expiry_date, serial_numbers, value, value_typed)
		VALUES ($1,$2,$3,$4,NULLIF($5,''),$6,COALESCE($7::text[],'{}'),$8::text::numeric,$9) RETURNING id`, line.GRNID, line.ProductID, line.Qty, line.UnitCost, line.LotNumber, expiry, line.SerialNumbers, value, value != nil && line.Typed).Scan(&id)
	if err != nil {
		return err
	}
	return units.Keep(ctx, tx.tx, units.ReceiptLines, id, line.Written)
}

// ReceivedParts implements TxRepository. A return that is not confirmed has taken nothing yet, as in ValidateGRNQuantities.
func (tx *txRepo) ReceivedParts(ctx context.Context, companyID, order, except int64) ([]ReceivedPart, error) {
	rows, err := tx.queries.ReceivedParts(ctx, sqlc.ReceivedPartsParams{CompanyID: ofCompany(companyID), PoID: order, Besides: except})
	if err != nil {
		return nil, err
	}
	parts := make([]ReceivedPart, len(rows))
	for i, row := range rows {
		parts[i].ProductID = row.ProductID
		if parts[i].Qty, err = fx.ParseDecimal(row.Qty); err != nil {
			return nil, err
		}
		if parts[i].Value, err = decimalOf(row.Value); err != nil {
			return nil, err
		}
	}
	return parts, nil
}

// ReturnValues implements TxRepository.
func (tx *txRepo) ReturnValues(ctx context.Context, id int64) (map[int64]fx.Decimal, error) {
	if err := tx.queries.LockReturnedReceiptLines(ctx, id); err != nil {
		return nil, err
	}
	rows, err := tx.queries.ReturnValues(ctx, id)
	if err != nil {
		return nil, err
	}
	values := map[int64]fx.Decimal{}
	for _, row := range rows {
		if values[row.ID], err = fx.ParseDecimal(row.Value); err != nil {
			return nil, err
		}
	}
	return values, nil
}

// PGXTx implements TxRepository.
func (tx *txRepo) PGXTx() pgx.Tx { return tx.tx }

// changedOne turns "no row was in that state" into ErrInvalidState.
func changedOne(rows int64, err error) error {
	if err == nil && rows == 0 {
		return ErrInvalidState
	}
	return err
}

func (tx *txRepo) PostGRNHeader(ctx context.Context, id, companyID int64, rate fx.FXQuote) error {
	params := sqlc.PostGRNHeaderParams{ID: id, CompanyID: ofCompany(companyID)}
	if !rate.Rate.IsZero() {
		if err := params.FxRate.Scan(rate.Rate.String()); err != nil {
			return err
		}
		params.FxRateDate = pgtype.Date{Time: rate.RateDate, Valid: true}
		params.FxRateSource = pgtype.Text{String: rate.Source, Valid: true}
	}
	return changedOne(tx.queries.PostGRNHeader(ctx, params))
}

func (tx *txRepo) ProductsBookedForGRN(ctx context.Context, id, companyID int64, refs []uuid.UUID) ([]int64, error) {
	if _, err := tx.tx.Exec(ctx, `SELECT 1 FROM grns WHERE id=$1 FOR UPDATE`, id); err != nil {
		return nil, err
	}
	params := sqlc.ProductsBookedForGRNParams{ID: id, CompanyID: ofCompany(companyID)}
	for _, ref := range refs {
		params.Refs = append(params.Refs, pgtype.UUID{Bytes: ref, Valid: true})
	}
	return tx.queries.ProductsBookedForGRN(ctx, params)
}

func (tx *txRepo) CreateGoodsReturnGRN(ctx context.Context, ret GoodsReturnGRN) (int64, error) {
	return tx.queries.CreateGoodsReturnGRN(ctx, sqlc.CreateGoodsReturnGRNParams{
		Number:      ret.Number,
		CompanyID:   ret.CompanyID,
		SupplierID:  ret.SupplierID,
		GrnID:       ret.GRNID,
		WarehouseID: ret.WarehouseID,
		ReturnDate:  pgtype.Date{Time: ret.ReturnDate, Valid: true},
		Status:      sqlc.GoodsReturnGrnStatus(ret.Status),
		Reason:      ret.Reason,
		Notes:       toText(ret.Notes),
		CreatedBy:   ret.CreatedBy,
	})
}

func (tx *txRepo) InsertGoodsReturnGRNLine(ctx context.Context, line GoodsReturnGRNLine) error {
	id, err := tx.queries.CreateGoodsReturnGRNLine(ctx, sqlc.CreateGoodsReturnGRNLineParams{
		GoodsReturnGrnID: line.GoodsReturnGRNID,
		GrnLineID:        line.GRNLineID,
		ProductID:        line.ProductID,
		QuantityReturned: numericOf(line.QuantityReturned),
		UnitCost:         numericOf(line.UnitCost),
		Notes:            toText(line.Notes),
		LineOrder:        int32(line.LineOrder),
	})
	// The trigger adds up what other returns have, with the line of the receipt locked.
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "P0001" {
		return ErrReturnsTooMuch
	}
	if err != nil {
		return err
	}
	if err := tx.queries.ValueReturnedPart(ctx, id); err != nil { // the trigger has locked the line of the receipt
		return err
	}
	return units.Keep(ctx, tx.tx, units.ReturnLines, id, line.Written)
}

func (tx *txRepo) ConfirmGoodsReturnGRN(ctx context.Context, companyID, id, actorID int64) error {
	return changedOne(tx.queries.ConfirmGoodsReturnGRN(ctx, sqlc.ConfirmGoodsReturnGRNParams{
		CompanyID:   companyID,
		ID:          id,
		ConfirmedBy: pgtype.Int8{Int64: actorID, Valid: true},
	}))
}

func (tx *txRepo) CancelGoodsReturnGRN(ctx context.Context, companyID, id, actorID int64) error {
	return changedOne(tx.queries.CancelGoodsReturnGRN(ctx, sqlc.CancelGoodsReturnGRNParams{
		CompanyID: companyID,
		ID:        id,
		VoidedBy:  pgtype.Int8{Int64: actorID, Valid: true},
	}))
}

func (r *Repository) GetGoodsReturnGRN(ctx context.Context, companyID, id int64) (GoodsReturnGRN, []GoodsReturnGRNLine, error) {
	row, err := r.queries.GetGoodsReturnGRN(ctx, sqlc.GetGoodsReturnGRNParams{CompanyID: companyID, ID: id})
	if err != nil {
		return GoodsReturnGRN{}, nil, ErrGoodsReturnNotFound
	}
	ret := GoodsReturnGRN{
		ID:          row.ID,
		Number:      row.Number,
		CompanyID:   row.CompanyID,
		SupplierID:  row.SupplierID,
		GRNID:       row.GrnID,
		WarehouseID: row.WarehouseID,
		Status:      GoodsReturnGRNStatus(row.Status),
		Reason:      row.Reason,
		CreatedBy:   row.CreatedBy,
		CreatedAt:   safeTime(row.CreatedAt),
		UpdatedAt:   safeTime(row.UpdatedAt),
	}
	if row.ReturnDate.Valid {
		ret.ReturnDate = row.ReturnDate.Time
	}
	if row.Notes.Valid {
		v := row.Notes.String
		ret.Notes = &v
	}
	if row.ConfirmedBy.Valid {
		v := row.ConfirmedBy.Int64
		ret.ConfirmedBy = &v
	}
	if row.ConfirmedAt.Valid {
		v := row.ConfirmedAt.Time
		ret.ConfirmedAt = &v
	}
	if row.VoidedBy.Valid {
		v := row.VoidedBy.Int64
		ret.VoidedBy = &v
	}
	if row.VoidedAt.Valid {
		v := row.VoidedAt.Time
		ret.VoidedAt = &v
	}

	lineRows, err := r.queries.ListGoodsReturnGRNLines(ctx, id)
	if err != nil {
		return GoodsReturnGRN{}, nil, err
	}
	lines := make([]GoodsReturnGRNLine, len(lineRows))
	for i, l := range lineRows {
		lines[i] = GoodsReturnGRNLine{
			ID:               l.ID,
			GoodsReturnGRNID: l.GoodsReturnGrnID,
			GRNLineID:        l.GrnLineID,
			ProductID:        l.ProductID,
			QuantityReturned: numericToFloat(l.QuantityReturned),
			UnitCost:         numericToFloat(l.UnitCost),
			LineOrder:        int(l.LineOrder),
			LotNumber:        l.LotNumber,
			ReceiptCost:      numericToFloat(l.ReceiptCost),
			CreatedAt:        safeTime(l.CreatedAt),
			UpdatedAt:        safeTime(l.UpdatedAt),
		}
		if l.Notes.Valid {
			v := l.Notes.String
			lines[i].Notes = &v
		}
		if lines[i].Value, err = decimalOf(l.Value); err != nil {
			return GoodsReturnGRN{}, nil, err
		}
	}
	return ret, lines, nil
}

func (r *Repository) ListGoodsReturnGRNs(ctx context.Context) ([]GoodsReturnGRN, error) {
	rows, err := r.queries.ListGoodsReturnGRNs(ctx)
	if err != nil {
		return nil, err
	}
	items := make([]GoodsReturnGRN, len(rows))
	for i, row := range rows {
		items[i] = GoodsReturnGRN{
			ID:          row.ID,
			Number:      row.Number,
			CompanyID:   row.CompanyID,
			SupplierID:  row.SupplierID,
			GRNID:       row.GrnID,
			WarehouseID: row.WarehouseID,
			Status:      GoodsReturnGRNStatus(row.Status),
			Reason:      row.Reason,
			CreatedBy:   row.CreatedBy,
			CreatedAt:   safeTime(row.CreatedAt),
			UpdatedAt:   safeTime(row.UpdatedAt),
		}
		if row.ReturnDate.Valid {
			items[i].ReturnDate = row.ReturnDate.Time
		}
	}
	return items, nil
}

func toText(ptr *string) pgtype.Text {
	if ptr == nil {
		return pgtype.Text{}
	}
	return pgtype.Text{String: *ptr, Valid: true}
}

func numericToFloat(n pgtype.Numeric) float64 {
	f, _ := n.Float64Value()
	return f.Float64
}

func safeTime(t pgtype.Timestamptz) time.Time {
	if !t.Valid {
		return time.Time{}
	}
	return t.Time
}
