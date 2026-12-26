package orders

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/odyssey-erp/odyssey-erp/internal/ar"
)

// InvoicingAdapter loads delivery data for AR invoicing.
type InvoicingAdapter struct {
	pool *pgxpool.Pool
}

func NewInvoicingAdapter(pool *pgxpool.Pool) *InvoicingAdapter {
	return &InvoicingAdapter{pool: pool}
}

func (a *InvoicingAdapter) GetReturnForCreditNote(ctx context.Context, companyID, id int64) (*ar.ReturnDeliveryInfo, error) {
	const headerSQL = `
		SELECT id, company_id, original_delivery_order_id, customer_id, status
		FROM return_delivery_orders WHERE id = $1 AND company_id = $2`
	info := ar.ReturnDeliveryInfo{}
	if err := a.pool.QueryRow(ctx, headerSQL, id, companyID).Scan(&info.ID, &info.CompanyID, &info.OriginalDeliveryOrderID, &info.CustomerID, &info.Status); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ar.ErrReturnNotFound
		}
		return nil, err
	}

	const lineSQL = `
		SELECT id, delivery_order_line_id, product_id, quantity_returned
		FROM return_delivery_order_lines WHERE return_delivery_order_id = $1 ORDER BY line_order, id`
	rows, err := a.pool.Query(ctx, lineSQL, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var line ar.ReturnDeliveryLineInfo
		var quantity pgtype.Numeric
		if err := rows.Scan(&line.ID, &line.DeliveryOrderLineID, &line.ProductID, &quantity); err != nil {
			return nil, err
		}
		line.Quantity = numericToFloat(quantity)
		info.Lines = append(info.Lines, line)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(info.Lines) == 0 {
		return nil, errors.New("return delivery order has no lines")
	}
	return &info, nil
}

func (a *InvoicingAdapter) GetDeliveryOrderForInvoicing(ctx context.Context, companyID, id int64) (*ar.DeliveryOrderInfo, error) {
	const headerSQL = `
		SELECT d.id, d.company_id, d.doc_number, d.customer_id, c.name, d.sales_order_id,
		       d.warehouse_id, d.status, so.currency
		FROM delivery_orders d
		INNER JOIN customers c ON c.id = d.customer_id
		INNER JOIN sales_orders so ON so.id = d.sales_order_id
		WHERE d.id = $1 AND d.company_id = $2
	`

	var status string
	info := ar.DeliveryOrderInfo{}
	if err := a.pool.QueryRow(ctx, headerSQL, id, companyID).Scan(
		&info.ID,
		&info.CompanyID,
		&info.DocNumber,
		&info.CustomerID,
		&info.CustomerName,
		&info.SalesOrderID,
		&info.WarehouseID,
		&status,
		&info.Currency,
	); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ar.ErrDeliveryOrderNotFound
		}
		return nil, err
	}

	if status != string(StatusDelivered) {
		return nil, fmt.Errorf("delivery order must be DELIVERED, got: %s", status)
	}

	const lineSQL = `
		SELECT dol.id, dol.product_id, p.name, dol.quantity_delivered, dol.unit_price,
		       sol.discount_percent, sol.tax_percent
		FROM delivery_order_lines dol
		INNER JOIN products p ON p.id = dol.product_id
		INNER JOIN sales_order_lines sol ON sol.id = dol.sales_order_line_id
		WHERE dol.delivery_order_id = $1
		ORDER BY dol.line_order, dol.id
	`

	rows, err := a.pool.Query(ctx, lineSQL, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	for rows.Next() {
		var (
			line                        ar.DeliveryLineInfo
			qty, unitPrice              pgtype.Numeric
			discountPercent, taxPercent pgtype.Numeric
		)
		if err := rows.Scan(
			&line.ID,
			&line.ProductID,
			&line.ProductName,
			&qty,
			&unitPrice,
			&discountPercent,
			&taxPercent,
		); err != nil {
			return nil, err
		}
		line.Quantity = numericToFloat(qty)
		line.UnitPrice = numericToFloat(unitPrice)
		line.DiscountPct = numericToFloat(discountPercent)
		line.TaxPct = numericToFloat(taxPercent)
		info.Lines = append(info.Lines, line)
	}

	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(info.Lines) == 0 {
		return nil, errors.New("delivery order has no lines")
	}

	return &info, nil
}
