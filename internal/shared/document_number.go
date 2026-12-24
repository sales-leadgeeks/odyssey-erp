package shared

import (
	"context"
	"time"
)

// DocumentSeries names a kind of numbered document: its table and column, and
// the letters its numbers start with.
type DocumentSeries struct{ Table, Column, Prefix string }

// The series numbered by NextDocumentNumber. Sales orders, quotations,
// deliveries, returns and receivables have generators of their own in
// the same document_sequences table.
var (
	PurchaseRequestNumbers = DocumentSeries{"prs", "number", "PR"}
	PurchaseOrderNumbers   = DocumentSeries{"pos", "number", "PO"}
	GoodsReceiptNumbers    = DocumentSeries{"grns", "number", "GRN"}
	RFQNumbers             = DocumentSeries{"rfqs", "number", "RFQ"}
	GoodsReturnNumbers     = DocumentSeries{"goods_return_grns", "number", "GRN-RET"}
	StockAdjustmentNumbers = DocumentSeries{"inventory_adjustments", "number", "ADJ"}
	StockTakeNumbers       = DocumentSeries{"inventory_stock_takes", "number", "ST"}
	StockTransferNumbers   = DocumentSeries{"inventory_tx", "code", "TRF"}
)

// NextDocumentNumber returns the next number of a series for the month of the
// date, for example PO-2612-00001. Company 0 counts for the installation, for
// tables that do not name a company. Called with a transaction, the next caller
// waits until that has ended; called with a pool, a number is lost when the
// document is not stored after all. In a REPEATABLE READ transaction a
// simultaneous caller fails instead of waiting, so take the number before.
func NextDocumentNumber(ctx context.Context, db RowQuerier, series DocumentSeries, companyID int64, date time.Time) (string, error) {
	var number string
	err := db.QueryRow(ctx, `SELECT next_document_number($1::text::regclass, $2, NULLIF($3::bigint, 0), $4, $5, 5)`,
		series.Table, series.Column, companyID, series.Prefix, date.Format("0601")).Scan(&number)
	return number, err
}
