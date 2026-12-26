package orders

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
)

// CreateDeliveryOrder creates a new delivery order.
func (t *txRepository) CreateDeliveryOrder(ctx context.Context, do DeliveryOrder) (int64, error) {
	return t.queries.CreateDeliveryOrder(ctx, sqlc.CreateDeliveryOrderParams{
		DocNumber:      do.DocNumber,
		CompanyID:      do.CompanyID,
		SalesOrderID:   do.SalesOrderID,
		WarehouseID:    do.WarehouseID,
		CustomerID:     do.CustomerID,
		DeliveryDate:   pgtype.Date{Time: do.DeliveryDate, Valid: true},
		Status:         sqlc.DeliveryOrderStatus(do.Status),
		DriverName:     pointerToText(do.DriverName),
		VehicleNumber:  pointerToText(do.VehicleNumber),
		TrackingNumber: pointerToText(do.TrackingNumber),
		Notes:          pointerToText(do.Notes),
		CreatedBy:      do.CreatedBy,
	})
}

// InsertLine inserts a delivery order line.
func (t *txRepository) InsertLine(ctx context.Context, line Line) (int64, error) {
	return t.queries.InsertLine(ctx, sqlc.InsertLineParams{
		DeliveryOrderID:   line.DeliveryOrderID,
		SalesOrderLineID:  line.SalesOrderLineID,
		ProductID:         line.ProductID,
		QuantityToDeliver: floatToNumeric(line.QuantityToDeliver),
		QuantityDelivered: floatToNumeric(line.QuantityDelivered),
		Uom:               line.UOM,
		UnitPrice:         floatToNumeric(line.UnitPrice),
		Notes:             pointerToText(line.Notes),
		LineOrder:         int32(line.LineOrder),
	})
}

// UpdateDeliveryOrder updates delivery order fields.
// NOTE: Kept as dynamic update to support partial updates via map.
func (t *txRepository) UpdateDeliveryOrder(ctx context.Context, id int64, updates map[string]interface{}) error {
	if len(updates) == 0 {
		return nil
	}

	var setClauses []string
	var args []interface{}
	argPos := 1

	for field, value := range updates {
		setClauses = append(setClauses, fmt.Sprintf("%s = $%d", field, argPos))
		args = append(args, value)
		argPos++
	}

	setClauses = append(setClauses, fmt.Sprintf("updated_at = $%d", argPos))
	args = append(args, time.Now())
	argPos++

	args = append(args, id)

	query := fmt.Sprintf(`
		UPDATE delivery_orders
		SET %s
		WHERE id = $%d
	`, strings.Join(setClauses, ", "), argPos)

	cmdTag, err := t.tx.Exec(ctx, query, args...)
	if err != nil {
		return err
	}
	if cmdTag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// UpdateStatus moves the delivery order to `to` with additional fields, only
// while its status is one of `from` (a conditional UPDATE, which also takes
// the delivery order row lock). No row matched: ErrStatusChanged.
func (t *txRepository) UpdateStatus(ctx context.Context, id int64, from []Status, to Status, updates map[string]interface{}) error {
	fromText := make([]string, len(from))
	for i, st := range from {
		fromText[i] = string(st)
	}
	setClauses := []string{"status = $3", "updated_at = NOW()"}
	args := []interface{}{id, fromText, string(to)}
	setClauses, args = appendSetClauses(setClauses, args, updates)

	// status::text on both sides: pgx has no codec for arrays of the enum.
	query := fmt.Sprintf("UPDATE delivery_orders SET %s WHERE id = $1 AND status::text = ANY($2::text[])", strings.Join(setClauses, ", "))
	cmdTag, err := t.tx.Exec(ctx, query, args...)
	if err != nil {
		return err
	}
	if cmdTag.RowsAffected() == 0 {
		return ErrStatusChanged
	}
	return nil
}

// appendedLine is an update value that appends a line to a text column
// instead of overwriting it (the previous text is kept; an empty column
// takes the line as is).
type appendedLine string

// appendSetClauses adds "column = $n" for each update, in column order so
// the statement text is stable. Columns are code constants, never input.
func appendSetClauses(setClauses []string, args []interface{}, updates map[string]interface{}) ([]string, []interface{}) {
	columns := make([]string, 0, len(updates))
	for column := range updates {
		columns = append(columns, column)
	}
	sort.Strings(columns)
	for _, column := range columns {
		args = append(args, updates[column])
		n := len(args)
		if line, ok := updates[column].(appendedLine); ok {
			args[n-1] = string(line)
			setClauses = append(setClauses, fmt.Sprintf("%[1]s = CASE WHEN %[1]s IS NULL OR %[1]s = '' THEN $%[2]d ELSE %[1]s || E'\\n' || $%[2]d END", column, n))
			continue
		}
		setClauses = append(setClauses, fmt.Sprintf("%s = $%d", column, n))
	}
	return setClauses, args
}

// DeleteLines removes all lines for a delivery order.
func (t *txRepository) DeleteLines(ctx context.Context, deliveryOrderID int64) error {
	return t.queries.DeleteLines(ctx, deliveryOrderID)
}

// UpdateLineQuantity updates delivered quantity on a line.
func (t *txRepository) UpdateLineQuantity(ctx context.Context, lineID int64, quantityDelivered float64) error {
	return t.queries.UpdateLineQuantity(ctx, sqlc.UpdateLineQuantityParams{
		QuantityDelivered: floatToNumeric(quantityDelivered),
		UpdatedAt:         pgtype.Timestamptz{Time: time.Now(), Valid: true},
		ID:                lineID,
	})
}

// GetSalesOrderDetails reads the sales order through the transaction.
func (t *txRepository) GetSalesOrderDetails(ctx context.Context, companyID, salesOrderID int64) (*SalesOrderInfo, error) {
	return getSalesOrderDetails(ctx, t.queries, companyID, salesOrderID)
}

// GetDeliverableSOLines reads the deliverable lines through the transaction.
func (t *txRepository) GetDeliverableSOLines(ctx context.Context, salesOrderID int64) ([]DeliverableSOLine, error) {
	return getDeliverableSOLines(ctx, t.queries, salesOrderID)
}

// GetLines reads the delivery order's lines through the transaction.
func (t *txRepository) GetLines(ctx context.Context, deliveryOrderID int64) ([]Line, error) {
	return getLines(ctx, t.queries, deliveryOrderID)
}

// OpenDeliveryQuantities sums, per line of the sales order, what the open
// delivery orders other than excludeDeliveryOrderID reserve. Callers hold
// LockSalesOrderLines first, so the sum is stable until they commit.
func (t *txRepository) OpenDeliveryQuantities(ctx context.Context, salesOrderID, excludeDeliveryOrderID int64) ([]OpenDeliveryQuantity, error) {
	rows, err := t.queries.OpenDeliveryQuantities(ctx, sqlc.OpenDeliveryQuantitiesParams{SalesOrderID: salesOrderID, ID: excludeDeliveryOrderID})
	if err != nil {
		return nil, fmt.Errorf("open delivery quantities: %w", err)
	}
	out := make([]OpenDeliveryQuantity, 0, len(rows))
	for _, r := range rows {
		out = append(out, OpenDeliveryQuantity{
			SalesOrderLineID:  r.SalesOrderLineID,
			Quantity:          numericToFloat(r.Quantity),
			QuantityDelivered: numericToFloat(r.QuantityDelivered),
			OpenQuantity:      numericToFloat(r.OpenQuantity),
		})
	}
	return out, nil
}

// LockDeliveryOrderLines locks the delivery order's lines in id order.
func (t *txRepository) LockDeliveryOrderLines(ctx context.Context, deliveryOrderID int64) error {
	if _, err := t.queries.LockDeliveryOrderLines(ctx, deliveryOrderID); err != nil {
		return fmt.Errorf("lock delivery order lines: %w", err)
	}
	return nil
}

// ReturnedQuantities reads, per line of the delivery order, the delivered
// quantity and what returns that are not CANCELLED take back. Callers hold
// LockDeliveryOrderLines first, so the sums are stable until they commit.
func (t *txRepository) ReturnedQuantities(ctx context.Context, deliveryOrderID int64) ([]ReturnedQuantity, error) {
	rows, err := t.queries.ReturnedQuantities(ctx, deliveryOrderID)
	if err != nil {
		return nil, fmt.Errorf("returned quantities: %w", err)
	}
	out := make([]ReturnedQuantity, 0, len(rows))
	for _, r := range rows {
		out = append(out, ReturnedQuantity{
			DeliveryOrderLineID: r.DeliveryOrderLineID,
			QuantityDelivered:   numericToFloat(r.QuantityDelivered),
			QuantityReturned:    numericToFloat(r.QuantityReturned),
		})
	}
	return out, nil
}

// LockReturnDeliveryOrder locks the return row and returns its status.
func (t *txRepository) LockReturnDeliveryOrder(ctx context.Context, companyID, id int64) (ReturnStatus, error) {
	row, err := t.queries.LockReturnDeliveryOrder(ctx, sqlc.LockReturnDeliveryOrderParams{CompanyID: companyID, ID: id})
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("lock return delivery order: %w", err)
	}
	return ReturnStatus(row.Status), nil
}

// HasCreditNoteForReturn reports, through the transaction, whether a credit
// note that is not VOID references the return.
func (t *txRepository) HasCreditNoteForReturn(ctx context.Context, returnDeliveryOrderID int64) (bool, error) {
	var exists bool
	err := t.tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM ar_credit_notes WHERE return_delivery_order_id = $1 AND status <> 'VOID')`, returnDeliveryOrderID).Scan(&exists)
	if err != nil {
		return false, fmt.Errorf("check return credit note: %w", err)
	}
	return exists, nil
}
