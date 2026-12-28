package units

import (
	"context"

	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
)

// Table is a table of lines that can be written in a further unit.
type Table string

// The tables of purchasing.
const (
	RequestLines   Table = "pr_lines"
	OrderLines     Table = "po_lines"
	AskedLines     Table = "rfq_lines"
	ReceiptLines   Table = "grn_lines"
	ReturnLines    Table = "goods_return_grn_lines"
	BillLines      Table = "ap_invoice_lines"
	DebitNoteLines Table = "ap_debit_note_lines"
)

// The tables of sales.
const (
	QuotationLines  Table = "quotation_lines"
	SalesLines      Table = "sales_order_lines"
	DeliveryLines   Table = "delivery_order_lines"
	SentBackLines   Table = "return_delivery_order_lines"
	InvoiceLines    Table = "ar_invoice_lines"
	CreditNoteLines Table = "ar_credit_note_lines"
	TicketLines     Table = "pos_ticket_lines"
)

// tooLarge is more than the columns hold.
const tooLarge = 1e10

// Write is a quantity of the unit, and the price for one of it, as a line has them: in the base unit, the price with that
// many decimals, and as they were written.
func (u Unit) Write(quantity, price float64, base string, decimals int) (float64, float64, Written, error) {
	of, err := u.ToBase(quantity, base)
	if err != nil {
		return 0, 0, Written{}, err
	}
	if u.Base() {
		return quantity, price, Written{}, nil
	}
	each := Unit{}.PriceFrom(u, fx.Exact(price), decimals).Float64()
	if of >= tooLarge || each >= tooLarge {
		return 0, 0, Written{}, shared.NewValidationError("", "Jumlah atau harga dalam "+base+" terlalu besar / The quantity or the price in "+base+" is too large")
	}
	return of, each, Written{Unit: u, Quantity: quantity, Price: price}, nil
}

// Keep writes down in what unit a line was written that the caller has just stored in the base unit. The database compares
// the two.
func Keep(ctx context.Context, db sqlc.DBTX, table Table, line int64, w Written) error {
	if w.Base() {
		return nil
	}
	_, err := db.Exec(ctx, "UPDATE "+string(table)+` SET written_unit_id=$2, written_unit=$3, written_num=$4, written_den=$5, written_qty=$6::text::numeric, written_price=$7::text::numeric WHERE id=$1`,
		line, w.ID, w.Name, w.Num, w.Den, fx.Exact(w.Quantity).String(), fx.Exact(w.Price).String())
	return Refused(err)
}

type reader interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// written names every table, so that it is checked against the schema like other statements. Only the one asked for is read.
const written = `SELECT id, written_unit_id, written_unit, written_num, written_den, written_qty::float8, COALESCE(written_price, 0)::float8 FROM (
	SELECT 'pr_lines' AS source, id, written_unit_id, written_unit, written_num, written_den, written_qty, written_price FROM pr_lines
	UNION ALL SELECT 'po_lines' AS source, id, written_unit_id, written_unit, written_num, written_den, written_qty, written_price FROM po_lines
	UNION ALL SELECT 'rfq_lines' AS source, id, written_unit_id, written_unit, written_num, written_den, written_qty, written_price FROM rfq_lines
	UNION ALL SELECT 'grn_lines' AS source, id, written_unit_id, written_unit, written_num, written_den, written_qty, written_price FROM grn_lines
	UNION ALL SELECT 'goods_return_grn_lines' AS source, id, written_unit_id, written_unit, written_num, written_den, written_qty, written_price FROM goods_return_grn_lines
	UNION ALL SELECT 'ap_invoice_lines' AS source, id, written_unit_id, written_unit, written_num, written_den, written_qty, written_price FROM ap_invoice_lines
	UNION ALL SELECT 'ap_debit_note_lines' AS source, id, written_unit_id, written_unit, written_num, written_den, written_qty, written_price FROM ap_debit_note_lines
	UNION ALL SELECT 'quotation_lines' AS source, id, written_unit_id, written_unit, written_num, written_den, written_qty, written_price FROM quotation_lines
	UNION ALL SELECT 'sales_order_lines' AS source, id, written_unit_id, written_unit, written_num, written_den, written_qty, written_price FROM sales_order_lines
	UNION ALL SELECT 'delivery_order_lines' AS source, id, written_unit_id, written_unit, written_num, written_den, written_qty, written_price FROM delivery_order_lines
	UNION ALL SELECT 'return_delivery_order_lines' AS source, id, written_unit_id, written_unit, written_num, written_den, written_qty, written_price FROM return_delivery_order_lines
	UNION ALL SELECT 'ar_invoice_lines' AS source, id, written_unit_id, written_unit, written_num, written_den, written_qty, written_price FROM ar_invoice_lines
	UNION ALL SELECT 'ar_credit_note_lines' AS source, id, written_unit_id, written_unit, written_num, written_den, written_qty, written_price FROM ar_credit_note_lines
	UNION ALL SELECT 'pos_ticket_lines' AS source, id, written_unit_id, written_unit, written_num, written_den, written_qty, written_price FROM pos_ticket_lines
) l WHERE source = $1::text AND id = ANY($2) AND written_unit_id IS NOT NULL`

// Of returns those of the lines that were written in a further unit.
func Of(ctx context.Context, db reader, table Table, lines []int64) (map[int64]Written, error) {
	rows, err := db.Query(ctx, written, string(table), lines)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	of := map[int64]Written{}
	for rows.Next() {
		var line int64
		var w Written
		if err := rows.Scan(&line, &w.ID, &w.Name, &w.Num, &w.Den, &w.Quantity, &w.Price); err != nil {
			return nil, err
		}
		of[line] = w
	}
	return of, rows.Err()
}

// Or is the line as it was written, which is this quantity at this price where that was in the base unit.
func (w Written) Or(quantity, price float64) Written {
	if w.Base() {
		w.Quantity, w.Price = quantity, price
	}
	return w
}

// Value is what a line costs before tax and discount: the quantity times the price that stand on it.
func (w Written) Value(quantity, price float64) fx.Decimal {
	if !w.Base() {
		quantity, price = w.Quantity, w.Price
	}
	return fx.Exact(quantity).Mul(fx.Exact(price)).Round(2)
}
