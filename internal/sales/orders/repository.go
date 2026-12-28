package orders

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/odyssey-erp/odyssey-erp/internal/platform/db"
	"github.com/odyssey-erp/odyssey-erp/internal/sales/prices"
	"github.com/odyssey-erp/odyssey-erp/internal/sales/quotations"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
	"github.com/odyssey-erp/odyssey-erp/internal/units"
)

var (
	ErrNotFound = errors.New("record not found")
	// ErrProductNotAvailable reports a line product that is neither shared
	// (products.company_id IS NULL) nor owned by the order's company.
	ErrProductNotAvailable = errors.New("product is not available to this company")
	// ErrWarehouseNotAvailable reports a fulfillment warehouse whose branch
	// belongs to another company (or that does not exist).
	ErrWarehouseNotAvailable = errors.New("fulfillment warehouse is not available to this company")
)

type Repository interface {
	WithTx(ctx context.Context, fn func(context.Context, Repository) error) error
	// WithTxIsolation runs fn in one transaction at the given isolation level.
	WithTxIsolation(ctx context.Context, level pgx.TxIsoLevel, fn func(context.Context, Repository) error) error
	Get(ctx context.Context, companyID, id int64) (*SalesOrder, error)
	GetByDocNumber(ctx context.Context, companyID int64, docNumber string) (*SalesOrder, error)
	List(ctx context.Context, req ListSalesOrdersRequest) ([]SalesOrderWithDetails, int, error)
	Create(ctx context.Context, order SalesOrder) (int64, error)
	Update(ctx context.Context, companyID, id int64, updates map[string]interface{}) error
	InsertLine(ctx context.Context, companyID int64, line SalesOrderLine) (int64, error)
	// UpdateStatus moves the order to `to` only while its status is one of
	// `from`: ErrNotFound when the order is not the company's, ErrInvalidStatus
	// when its status is not in `from`.
	UpdateStatus(ctx context.Context, companyID, id int64, from []SalesOrderStatus, to SalesOrderStatus, userID int64, reason *string) error
	// LockLines takes the shared first lock (LockSalesOrderLines).
	LockLines(ctx context.Context, orderID int64) error
	// CountOpenDeliveries counts the order's delivery orders that are not CANCELLED.
	CountOpenDeliveries(ctx context.Context, companyID, orderID int64) (int64, error)
	// CountPendingDeliveries counts those that have not arrived yet.
	CountPendingDeliveries(ctx context.Context, companyID, orderID int64) (int64, error)
	// DeliveredQuantity sums quantity_delivered over the order's lines.
	DeliveredQuantity(ctx context.Context, orderID int64) (float64, error)
	UpdateQuotationStatus(ctx context.Context, companyID, quotationID int64, status quotations.QuotationStatus) error
	WarehouseBelongsToCompany(ctx context.Context, companyID, warehouseID int64) (bool, error)
	DeleteLines(ctx context.Context, orderID int64) error
	GenerateNumber(ctx context.Context, companyID int64, date time.Time) (string, error)
	// CreateOrderMapping records that sales order orderID of companyID is the
	// remote object m names (connector_object_mappings, local entity type
	// "sales_order"). A second mapping for the same remote object fails with
	// the unique violation of MarketplaceRemoteMappingConstraint.
	CreateOrderMapping(ctx context.Context, companyID, orderID int64, m ExternalOrderMapping) error
	// CreditTerms returns what a customer may owe and owes, without one of their orders.
	CreditTerms(ctx context.Context, companyID, customerID, exceptOrder int64, day time.Time) (CreditTerms, error)
	// LockCredit makes other orders of the customer, and changes of this one, wait until the
	// transaction ends.
	LockCredit(ctx context.Context, companyID, customerID, orderID int64) error
	Audit(ctx context.Context, log shared.AuditLog) error
}

type dbtx interface {
	Exec(context.Context, string, ...interface{}) (pgconn.CommandTag, error)
	Query(context.Context, string, ...interface{}) (pgx.Rows, error)
	QueryRow(context.Context, string, ...interface{}) pgx.Row
}

type repository struct {
	db      dbtx
	queries *sqlc.Queries
	pool    *pgxpool.Pool
}

func NewRepository(pool *pgxpool.Pool) Repository {
	return &repository{
		db:      pool,
		queries: sqlc.New(pool),
		pool:    pool,
	}
}

func (r *repository) WithTx(ctx context.Context, fn func(context.Context, Repository) error) error {
	return db.WithTx(ctx, r.pool, func(tx pgx.Tx) error {
		repoTx := &repository{
			db:      tx,
			queries: r.queries.WithTx(tx),
			pool:    r.pool,
		}
		return fn(ctx, repoTx)
	})
}

func (r *repository) WithTxIsolation(ctx context.Context, level pgx.TxIsoLevel, fn func(context.Context, Repository) error) error {
	return db.WithTxIsolation(ctx, r.pool, level, func(tx pgx.Tx) error {
		return fn(ctx, &repository{db: tx, queries: r.queries.WithTx(tx), pool: r.pool})
	})
}

// LockLines takes the shared first lock of the order (see
// sql/queries/sales.sql LockSalesOrderLines). It must run inside a
// transaction to hold anything.
func (r *repository) LockLines(ctx context.Context, orderID int64) error {
	if _, err := r.queries.LockSalesOrderLines(ctx, orderID); err != nil {
		return fmt.Errorf("lock sales order lines: %w", err)
	}
	return nil
}

func (r *repository) CountOpenDeliveries(ctx context.Context, companyID, orderID int64) (int64, error) {
	return r.queries.CountOpenDeliveriesForOrder(ctx, sqlc.CountOpenDeliveriesForOrderParams{SalesOrderID: orderID, CompanyID: companyID})
}

func (r *repository) CountPendingDeliveries(ctx context.Context, companyID, orderID int64) (int64, error) {
	return r.queries.CountPendingDeliveriesForOrder(ctx, sqlc.CountPendingDeliveriesForOrderParams{SalesOrderID: orderID, CompanyID: companyID})
}

func (r *repository) DeliveredQuantity(ctx context.Context, orderID int64) (float64, error) {
	return r.queries.SumDeliveredForOrder(ctx, orderID)
}

// statusMismatchError explains a conditional write that touched 0 rows: the
// order is not the company's (or does not exist) -> ErrNotFound, otherwise its
// status was not the expected one -> ErrInvalidStatus. The probe is scoped by
// company, so another company's order is indistinguishable from an unknown id.
func (r *repository) statusMismatchError(ctx context.Context, companyID, id int64) error {
	var exists bool
	if err := r.db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM sales_orders WHERE id = $1 AND company_id = $2)`, id, companyID).Scan(&exists); err != nil {
		return fmt.Errorf("check sales order: %w", err)
	}
	if !exists {
		return ErrNotFound
	}
	return ErrInvalidStatus
}

func (r *repository) Get(ctx context.Context, companyID, id int64) (*SalesOrder, error) {
	row, err := r.queries.GetSalesOrder(ctx, sqlc.GetSalesOrderParams{ID: id, CompanyID: companyID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	o := mapOrderFromSqlc(row)

	lineRows, err := r.queries.GetSalesOrderLines(ctx, id)
	if err != nil {
		return nil, err
	}
	if o.Lines, err = r.written(ctx, mapLinesFromSqlc(lineRows)); err != nil {
		return nil, err
	}

	return &o, nil
}

func (r *repository) GetByDocNumber(ctx context.Context, companyID int64, docNumber string) (*SalesOrder, error) {
	row, err := r.queries.GetSalesOrderByDocNumber(ctx, sqlc.GetSalesOrderByDocNumberParams{DocNumber: docNumber, CompanyID: companyID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	o := mapOrderFromSqlc(row)
	lineRows, err := r.queries.GetSalesOrderLines(ctx, o.ID)
	if err != nil {
		return nil, err
	}
	if o.Lines, err = r.written(ctx, mapLinesFromSqlc(lineRows)); err != nil {
		return nil, err
	}
	return &o, nil
}

func (r *repository) List(ctx context.Context, req ListSalesOrdersRequest) ([]SalesOrderWithDetails, int, error) {
	var conditions []string
	var args []interface{}
	argPos := 1

	conditions = append(conditions, fmt.Sprintf("so.company_id = $%d", argPos))
	args = append(args, req.CompanyID)
	argPos++

	if req.CustomerID != nil {
		conditions = append(conditions, fmt.Sprintf("so.customer_id = $%d", argPos))
		args = append(args, *req.CustomerID)
		argPos++
	}
	if req.Status != nil {
		conditions = append(conditions, fmt.Sprintf("so.status = $%d", argPos))
		args = append(args, *req.Status)
		argPos++
	}
	if req.DateFrom != nil {
		conditions = append(conditions, fmt.Sprintf("so.order_date >= $%d", argPos))
		args = append(args, *req.DateFrom)
		argPos++
	}
	if req.DateTo != nil {
		conditions = append(conditions, fmt.Sprintf("so.order_date <= $%d", argPos))
		args = append(args, *req.DateTo)
		argPos++
	}

	whereClause := "WHERE " + conditions[0]
	for i := 1; i < len(conditions); i++ {
		whereClause += " AND " + conditions[i]
	}

	countQuery := fmt.Sprintf("SELECT COUNT(*) FROM sales_orders so %s", whereClause)
	var total int
	err := r.db.QueryRow(ctx, countQuery, args...).Scan(&total)
	if err != nil {
		return nil, 0, err
	}

	// Sort
	orderBy := sortOrderSalesOrders(req.SortBy, req.SortDir)

	query := fmt.Sprintf(`
		SELECT so.id, so.doc_number, so.company_id, so.customer_id, so.quotation_id,
		       so.order_date, so.expected_delivery_date, so.status, so.currency,
		       so.subtotal, so.tax_amount, so.total_amount, so.notes,
		       so.created_by, so.confirmed_by, so.confirmed_at,
		       so.cancelled_by, so.cancelled_at, so.cancellation_reason,
		       so.created_at, so.updated_at,
		       c.name as customer_name,
		       COALESCE(NULLIF(u1.name, ''), u1.email) as created_by_name,
		       COALESCE(NULLIF(u2.name, ''), u2.email) as confirmed_by_name,
		       COALESCE(NULLIF(u3.name, ''), u3.email) as cancelled_by_name
		FROM sales_orders so
		JOIN customers c ON so.customer_id = c.id
		JOIN users u1 ON so.created_by = u1.id
		LEFT JOIN users u2 ON so.confirmed_by = u2.id
		LEFT JOIN users u3 ON so.cancelled_by = u3.id
		%s
		ORDER BY %s
		LIMIT $%d OFFSET $%d
	`, whereClause, orderBy, argPos, argPos+1)

	args = append(args, req.Limit, req.Offset)
	rows, err := r.db.Query(ctx, query, args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	var orders []SalesOrderWithDetails
	for rows.Next() {
		var o SalesOrderWithDetails
		var quotationID, confirmedBy, cancelledBy pgtype.Int8
		var expectedDelivery, confirmedAt, cancelledAt pgtype.Timestamptz
		var orderDatePG pgtype.Date
		var notes, cancellationReason, confirmedByName, cancelledByName pgtype.Text
		var subtotal, taxAmount, totalAmount pgtype.Numeric
		var createdAt, updatedAt pgtype.Timestamptz

		err := rows.Scan(
			&o.ID, &o.DocNumber, &o.CompanyID, &o.CustomerID, &quotationID,
			&orderDatePG, &expectedDelivery, &o.Status, &o.Currency,
			&subtotal, &taxAmount, &totalAmount, &notes,
			&o.CreatedBy, &confirmedBy, &confirmedAt,
			&cancelledBy, &cancelledAt, &cancellationReason,
			&createdAt, &updatedAt,
			&o.CustomerName, &o.CreatedByName, &confirmedByName, &cancelledByName,
		)
		if err != nil {
			return nil, 0, err
		}

		if quotationID.Valid {
			o.QuotationID = &quotationID.Int64
		}
		if orderDatePG.Valid {
			o.OrderDate = orderDatePG.Time
		}
		if expectedDelivery.Valid {
			o.ExpectedDeliveryDate = &expectedDelivery.Time
		}
		if subtotal.Valid {
			f, _ := subtotal.Float64Value()
			o.Subtotal = f.Float64
		}
		if taxAmount.Valid {
			f, _ := taxAmount.Float64Value()
			o.TaxAmount = f.Float64
		}
		if totalAmount.Valid {
			f, _ := totalAmount.Float64Value()
			o.TotalAmount = f.Float64
		}
		if notes.Valid {
			o.Notes = &notes.String
		}
		if confirmedBy.Valid {
			o.ConfirmedBy = &confirmedBy.Int64
		}
		if confirmedAt.Valid {
			o.ConfirmedAt = &confirmedAt.Time
		}
		if cancelledBy.Valid {
			o.CancelledBy = &cancelledBy.Int64
		}
		if cancelledAt.Valid {
			o.CancelledAt = &cancelledAt.Time
		}
		if cancellationReason.Valid {
			o.CancellationReason = &cancellationReason.String
		}
		if createdAt.Valid {
			o.CreatedAt = createdAt.Time
		}
		if updatedAt.Valid {
			o.UpdatedAt = updatedAt.Time
		}
		if confirmedByName.Valid {
			o.ConfirmedByName = &confirmedByName.String
		}
		if cancelledByName.Valid {
			o.CancelledByName = &cancelledByName.String
		}

		orders = append(orders, o)
	}

	return orders, total, rows.Err()
}

func (r *repository) Create(ctx context.Context, o SalesOrder) (int64, error) {
	var quotationID pgtype.Int8
	if o.QuotationID != nil {
		quotationID = pgtype.Int8{Int64: *o.QuotationID, Valid: true}
	}
	var expectedDelivery pgtype.Date
	if o.ExpectedDeliveryDate != nil {
		expectedDelivery = pgtype.Date{Time: *o.ExpectedDeliveryDate, Valid: true}
	}
	var subtotal, taxAmount, totalAmount pgtype.Numeric
	subtotal = numericOf(o.Subtotal)
	taxAmount = numericOf(o.TaxAmount)
	totalAmount = numericOf(o.TotalAmount)

	var orderDate pgtype.Date
	if !o.OrderDate.IsZero() {
		orderDate = pgtype.Date{Time: o.OrderDate, Valid: true}
	}

	return r.queries.CreateSalesOrder(ctx, sqlc.CreateSalesOrderParams{
		DocNumber:            o.DocNumber,
		CompanyID:            o.CompanyID,
		CustomerID:           o.CustomerID,
		QuotationID:          quotationID,
		OrderDate:            orderDate,
		ExpectedDeliveryDate: expectedDelivery,
		Status:               sqlc.SalesOrderStatus(o.Status),
		Currency:             o.Currency,
		Subtotal:             subtotal,
		TaxAmount:            taxAmount,
		TotalAmount:          totalAmount,
		Notes:                pgtype.Text{String: getString(o.Notes), Valid: o.Notes != nil},
		CreatedBy:            o.CreatedBy,
	})
}

func (r *repository) Update(ctx context.Context, companyID, id int64, updates map[string]interface{}) error {
	query := "UPDATE sales_orders SET updated_at = NOW()"
	var args []interface{}
	argPos := 1

	if v, ok := updates["order_date"]; ok {
		query += fmt.Sprintf(", order_date = $%d", argPos)
		args = append(args, v)
		argPos++
	}
	if v, ok := updates["expected_delivery_date"]; ok {
		query += fmt.Sprintf(", expected_delivery_date = $%d", argPos)
		args = append(args, v)
		argPos++
	}
	if v, ok := updates["notes"]; ok {
		query += fmt.Sprintf(", notes = $%d", argPos)
		args = append(args, v)
		argPos++
	}
	if v, ok := updates["filled_in_by"]; ok {
		query += fmt.Sprintf(", filled_in_by = CASE WHEN $%[1]d::bigint = ANY(filled_in_by) THEN filled_in_by ELSE filled_in_by || $%[1]d::bigint END", argPos)
		args = append(args, v)
		argPos++
	}
	if v, ok := updates["subtotal"]; ok {
		query += fmt.Sprintf(", subtotal = $%d", argPos)
		args = append(args, v)
		argPos++
	}
	if v, ok := updates["tax_amount"]; ok {
		query += fmt.Sprintf(", tax_amount = $%d", argPos)
		args = append(args, v)
		argPos++
	}
	if v, ok := updates["total_amount"]; ok {
		query += fmt.Sprintf(", total_amount = $%d", argPos)
		args = append(args, v)
		argPos++
	}

	// Only a DRAFT order has an editable header; the predicate makes the
	// service's DRAFT pre-check race-free.
	query += fmt.Sprintf(" WHERE id = $%d AND company_id = $%d AND status = 'DRAFT'", argPos, argPos+1)
	args = append(args, id, companyID)

	tag, err := r.db.Exec(ctx, query, args...)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return r.statusMismatchError(ctx, companyID, id)
	}
	return nil
}

func (r *repository) InsertLine(ctx context.Context, companyID int64, line SalesOrderLine) (int64, error) {
	if line.FulfillmentWarehouseID == nil || *line.FulfillmentWarehouseID <= 0 {
		return 0, errors.New("fulfillment warehouse is required")
	}
	var quantity, unitPrice, discountPercent, discountAmount, taxPercent, taxAmount, lineTotal pgtype.Numeric
	quantity = numericOf(line.Quantity)
	unitPrice = numericOf(line.UnitPrice)
	discountPercent = numericOf(line.DiscountPercent)
	discountAmount = numericOf(line.DiscountAmount)
	taxPercent = numericOf(line.TaxPercent)
	taxAmount = numericOf(line.TaxAmount)
	lineTotal = numericOf(line.LineTotal)

	var id int64
	err := r.db.QueryRow(ctx, `
		INSERT INTO sales_order_lines (
			sales_order_id,product_id,description,quantity,uom,unit_price,
			discount_percent,discount_amount,tax_percent,tax_amount,line_total,
			notes,line_order,fulfillment_warehouse_id,price_source,price_list_period_id,price_listed,price_reason
		)
		SELECT $1,p.id,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,w.id,NULLIF($16,''),$17,$18::float8::numeric,$19
		FROM sales_orders so
		JOIN products p ON p.id=$2 AND (p.company_id IS NULL OR p.company_id=so.company_id)
		JOIN warehouses w ON w.id=$14
		JOIN branches b ON b.id=w.branch_id AND b.company_id=so.company_id
		WHERE so.id=$1 AND so.company_id=$15
		RETURNING id`,
		line.SalesOrderID, line.ProductID, pgtype.Text{String: getString(line.Description), Valid: line.Description != nil}, quantity, line.UOM, unitPrice,
		discountPercent, discountAmount, taxPercent, taxAmount, lineTotal, pgtype.Text{String: getString(line.Notes), Valid: line.Notes != nil}, line.LineOrder, *line.FulfillmentWarehouseID, companyID,
		line.Source, line.PeriodID, line.Listed, line.Reason,
	).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, r.lineReferenceError(ctx, companyID, line)
	}
	if err != nil {
		return 0, err
	}
	return id, units.Keep(ctx, r.db, units.SalesLines, id, line.Written)
}

// lineReferenceError names the reference that made InsertLine select no row:
// the product (neither shared nor the order company's) or else the
// fulfillment warehouse (its branch belongs to another company). An unknown
// order answers ErrNotFound. INSERT ... SELECT of no row is not an error, so
// the probes run in the same transaction.
func (r *repository) lineReferenceError(ctx context.Context, companyID int64, line SalesOrderLine) error {
	var orderExists, productOK bool
	err := r.db.QueryRow(ctx, `
		SELECT EXISTS(SELECT 1 FROM sales_orders WHERE id=$1 AND company_id=$3),
		       EXISTS(SELECT 1 FROM sales_orders so
		              JOIN products p ON p.id=$2 AND (p.company_id IS NULL OR p.company_id=so.company_id)
		              WHERE so.id=$1 AND so.company_id=$3)`, line.SalesOrderID, line.ProductID, companyID).Scan(&orderExists, &productOK)
	if err != nil {
		return fmt.Errorf("check sales order line references: %w", err)
	}
	switch {
	case !orderExists:
		return ErrNotFound
	case !productOK:
		return ErrProductNotAvailable
	default:
		return ErrWarehouseNotAvailable
	}
}

func (r *repository) UpdateStatus(ctx context.Context, companyID, id int64, from []SalesOrderStatus, status SalesOrderStatus, userID int64, reason *string) error {
	var confirmedBy, cancelledBy pgtype.Int8
	var confirmedAt, cancelledAt pgtype.Timestamptz
	var cancellationReason pgtype.Text

	switch status {
	case SalesOrderStatusConfirmed:
		confirmedBy = pgtype.Int8{Int64: userID, Valid: true}
		confirmedAt = pgtype.Timestamptz{Time: time.Now(), Valid: true}
	case SalesOrderStatusCancelled, SalesOrderStatusCompleted: // completed by hand: the rest was cancelled
		cancelledBy = pgtype.Int8{Int64: userID, Valid: true}
		cancelledAt = pgtype.Timestamptz{Time: time.Now(), Valid: true}
		if reason != nil {
			cancellationReason = pgtype.Text{String: *reason, Valid: true}
		}
	}

	rows, err := r.queries.UpdateSalesOrderStatus(ctx, sqlc.UpdateSalesOrderStatusParams{
		Status:             sqlc.SalesOrderStatus(status),
		ID:                 id,
		CompanyID:          companyID,
		FromStatuses:       fromStrings(from),
		ConfirmedBy:        confirmedBy,
		ConfirmedAt:        confirmedAt,
		CancelledBy:        cancelledBy,
		CancelledAt:        cancelledAt,
		CancellationReason: cancellationReason,
	})
	if err != nil {
		return err
	}
	if rows == 0 {
		return r.statusMismatchError(ctx, companyID, id)
	}
	return nil
}

func (r *repository) UpdateQuotationStatus(ctx context.Context, companyID, quotationID int64, status quotations.QuotationStatus) error {
	cmdTag, err := r.db.Exec(ctx, `
		UPDATE quotations
		SET status = $1, updated_at = NOW()
		WHERE id = $2 AND company_id = $3 AND status = 'APPROVED'
	`, status, quotationID, companyID)
	if err != nil {
		return err
	}
	if cmdTag.RowsAffected() == 0 {
		return errors.New("quotation not approved or already converted")
	}
	return nil
}

// WarehouseBelongsToCompany reports whether the warehouse's branch belongs to
// the company (internal/delivery/orders/repository.go has the same check).
func (r *repository) WarehouseBelongsToCompany(ctx context.Context, companyID, warehouseID int64) (bool, error) {
	var ok bool
	err := r.db.QueryRow(ctx, `SELECT EXISTS(
		SELECT 1 FROM warehouses w JOIN branches b ON b.id = w.branch_id
		WHERE w.id = $1 AND b.company_id = $2)`, warehouseID, companyID).Scan(&ok)
	return ok, err
}

func (r *repository) DeleteLines(ctx context.Context, orderID int64) error {
	return r.queries.DeleteSalesOrderLines(ctx, orderID)
}

func (r *repository) GenerateNumber(ctx context.Context, companyID int64, date time.Time) (string, error) {
	return shared.NextDocumentNumber(ctx, r.db, shared.SalesOrderNumbers, companyID, date)
}

func (r *repository) CreateOrderMapping(ctx context.Context, companyID, orderID int64, m ExternalOrderMapping) error {
	_, err := r.queries.CreateObjectMapping(ctx, sqlc.CreateObjectMappingParams{
		CompanyID:        companyID,
		ConnectionID:     m.ConnectionID,
		LocalEntityType:  SalesOrderMappingEntityType,
		LocalEntityID:    orderID,
		RemoteEntityType: m.RemoteEntityType,
		RemoteEntityID:   m.RemoteEntityID,
	})
	if err != nil {
		return fmt.Errorf("create order mapping: %w", err)
	}
	if m.Note != nil {
		return m.Note(ctx, r.db, orderID)
	}
	return nil
}

func mapOrderFromSqlc(row sqlc.SalesOrder) SalesOrder {
	o := SalesOrder{
		ID:         row.ID,
		DocNumber:  row.DocNumber,
		FilledInBy: row.FilledInBy,
		CompanyID:  row.CompanyID,
		CustomerID: row.CustomerID,
		Status:     SalesOrderStatus(row.Status),
		Currency:   row.Currency,
		CreatedBy:  row.CreatedBy,
		CreatedAt:  row.CreatedAt.Time,
		UpdatedAt:  row.UpdatedAt.Time,
	}
	if row.QuotationID.Valid {
		val := row.QuotationID.Int64
		o.QuotationID = &val
	}
	if row.OrderDate.Valid {
		o.OrderDate = row.OrderDate.Time
	}
	if row.ExpectedDeliveryDate.Valid {
		val := row.ExpectedDeliveryDate.Time
		o.ExpectedDeliveryDate = &val
	}
	if row.Subtotal.Valid {
		f, _ := row.Subtotal.Float64Value()
		o.Subtotal = f.Float64
	}
	if row.TaxAmount.Valid {
		f, _ := row.TaxAmount.Float64Value()
		o.TaxAmount = f.Float64
	}
	if row.TotalAmount.Valid {
		f, _ := row.TotalAmount.Float64Value()
		o.TotalAmount = f.Float64
	}
	if row.Notes.Valid {
		val := row.Notes.String
		o.Notes = &val
	}
	if row.ConfirmedBy.Valid {
		val := row.ConfirmedBy.Int64
		o.ConfirmedBy = &val
	}
	if row.ConfirmedAt.Valid {
		val := row.ConfirmedAt.Time
		o.ConfirmedAt = &val
	}
	if row.CancelledBy.Valid {
		val := row.CancelledBy.Int64
		o.CancelledBy = &val
	}
	if row.CancelledAt.Valid {
		val := row.CancelledAt.Time
		o.CancelledAt = &val
	}
	if row.CancellationReason.Valid {
		val := row.CancellationReason.String
		o.CancellationReason = &val
	}
	return o
}

// written adds the units that lines were written in.
func (r *repository) written(ctx context.Context, lines []SalesOrderLine) ([]SalesOrderLine, error) {
	ids := make([]int64, len(lines))
	for i, line := range lines {
		ids[i] = line.ID
	}
	of, err := units.Of(ctx, r.db, units.SalesLines, ids)
	for i := range lines {
		lines[i].Written = of[lines[i].ID]
	}
	return lines, err
}

func mapLinesFromSqlc(rows []sqlc.GetSalesOrderLinesRow) []SalesOrderLine {
	var lines []SalesOrderLine
	for _, l := range rows {
		line := SalesOrderLine{
			ID:           l.ID,
			SalesOrderID: l.SalesOrderID,
			ProductID:    l.ProductID,
			UOM:          l.Uom,
			LineOrder:    int(l.LineOrder),
			ProductSKU:   l.ProductSku,
			ProductName:  l.ProductName,
			Warehouse:    l.WarehouseName,
			Basis:        prices.Stored(l.PriceSource, l.PriceListPeriodID, l.PriceList, l.PriceListed, l.PriceReason),
		}
		if l.FulfillmentWarehouseID.Valid {
			value := l.FulfillmentWarehouseID.Int64
			line.FulfillmentWarehouseID = &value
		}
		if l.Description.Valid {
			val := l.Description.String
			line.Description = &val
		}
		if l.Quantity.Valid {
			f, _ := l.Quantity.Float64Value()
			line.Quantity = f.Float64
		}
		if l.UnitPrice.Valid {
			f, _ := l.UnitPrice.Float64Value()
			line.UnitPrice = f.Float64
		}
		if l.DiscountPercent.Valid {
			f, _ := l.DiscountPercent.Float64Value()
			line.DiscountPercent = f.Float64
		}
		if l.DiscountAmount.Valid {
			f, _ := l.DiscountAmount.Float64Value()
			line.DiscountAmount = f.Float64
		}
		if l.TaxPercent.Valid {
			f, _ := l.TaxPercent.Float64Value()
			line.TaxPercent = f.Float64
		}
		if l.TaxAmount.Valid {
			f, _ := l.TaxAmount.Float64Value()
			line.TaxAmount = f.Float64
		}
		if l.LineTotal.Valid {
			f, _ := l.LineTotal.Float64Value()
			line.LineTotal = f.Float64
		}
		if l.Notes.Valid {
			val := l.Notes.String
			line.Notes = &val
		}
		lines = append(lines, line)
	}
	return lines
}

func getString(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// numericOf converts a float64 into a pgtype.Numeric. Scanning a formatted
// finite float cannot fail, so the (impossible) error is deliberately ignored.
func numericOf(f float64) pgtype.Numeric {
	var n pgtype.Numeric
	_ = n.Scan(fmt.Sprintf("%f", f))
	return n
}

func sortOrderSalesOrders(sortBy, sortDir string) string {
	dir := "ASC"
	if sortDir == "desc" {
		dir = "DESC"
	}

	switch sortBy {
	case "doc_number":
		return "so.doc_number " + dir
	case "customer_name":
		return "c.name " + dir
	case "order_date":
		return "so.order_date " + dir
	case "expected_delivery_date":
		return "so.expected_delivery_date " + dir
	case "total_amount":
		return "so.total_amount " + dir
	case "status":
		return "so.status " + dir
	default:
		return "so.order_date DESC, so.id DESC" // Default fallback
	}
}

func fromStrings(from []SalesOrderStatus) []string {
	out := make([]string, 0, len(from))
	for _, f := range from {
		out = append(out, string(f))
	}
	return out
}
