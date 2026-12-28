package shared

import (
	"cmp"
	"context"
	"time"
)

// DocumentSeries names a kind of numbered document: its table and column, and
// the letters its numbers start with. Digits is 5 when it is zero.
type DocumentSeries struct {
	Table, Column, Prefix string
	Digits                int
	// Suffix is what the stored code has after the number.
	Suffix string
}

// The series numbered by NextDocumentNumber. Deliveries and returns call SQL
// functions that count with the same one, and QMS counts
// in the same document_sequences table.
var (
	QuotationNumbers       = DocumentSeries{Table: "quotations", Column: "doc_number", Prefix: "QT", Digits: 4}
	SalesOrderNumbers      = DocumentSeries{Table: "sales_orders", Column: "doc_number", Prefix: "SO", Digits: 4}
	PurchaseRequestNumbers = DocumentSeries{Table: "prs", Column: "number", Prefix: "PR"}
	PurchaseOrderNumbers   = DocumentSeries{Table: "pos", Column: "number", Prefix: "PO"}
	GoodsReceiptNumbers    = DocumentSeries{Table: "grns", Column: "number", Prefix: "GRN"}
	RFQNumbers             = DocumentSeries{Table: "rfqs", Column: "number", Prefix: "RFQ"}
	ContractNumbers        = DocumentSeries{Table: "supplier_contracts", Column: "number", Prefix: "CTR"}
	GoodsReturnNumbers     = DocumentSeries{Table: "goods_return_grns", Column: "number", Prefix: "GRN-RET"}
	StockAdjustmentNumbers = DocumentSeries{Table: "inventory_adjustments", Column: "number", Prefix: "ADJ"}
	StockTakeNumbers       = DocumentSeries{Table: "inventory_stock_takes", Column: "number", Prefix: "ST"}
	ProductionOrderNumbers = DocumentSeries{Table: "mrp_work_orders", Column: "number", Prefix: "MO"}
	ReceivableNumbers      = DocumentSeries{Table: "ar_invoices", Column: "number", Prefix: "INV"}
	ReceiptNumbers         = DocumentSeries{Table: "ar_payments", Column: "number", Prefix: "PAY"}
	CustomerAdvanceNumbers = DocumentSeries{Table: "ar_payments", Column: "number", Prefix: "ADV"}
	CreditNoteNumbers      = DocumentSeries{Table: "ar_credit_notes", Column: "number", Prefix: "CN"}
	PayableNumbers         = DocumentSeries{Table: "ap_invoices", Column: "number", Prefix: "BILL"}
	PaymentNumbers         = DocumentSeries{Table: "ap_payments", Column: "number", Prefix: "APPAY"}
	SupplierAdvanceNumbers = DocumentSeries{Table: "ap_payments", Column: "number", Prefix: "APADV"}
	DebitNoteNumbers       = DocumentSeries{Table: "ap_debit_notes", Column: "number", Prefix: "DN"}
	PaymentBatchNumbers    = DocumentSeries{Table: "treasury_payment_batches", Column: "reference_code", Prefix: "PB"}
	TransferOrderNumbers   = DocumentSeries{Table: "transfer_orders", Column: "transfer_number", Prefix: "TO"}
	LoadNumbers            = DocumentSeries{Table: "loads", Column: "load_number", Prefix: "LD"}
	TripNumbers            = DocumentSeries{Table: "trips", Column: "trip_number", Prefix: "TRP"}
	FreightChargeNumbers   = DocumentSeries{Table: "freight_charges", Column: "number", Prefix: "FRC"}
	StockTransferNumbers   = DocumentSeries{Table: "inventory_tx", Column: "code", Prefix: "TRF", Suffix: "-OUT"}
)

// NextDocumentNumber returns the next number of a series for the month of the
// date, for example PO-2612-00001. Company 0 counts for the installation, for
// tables that do not name a company. Called with a transaction, the next caller
// waits until that has ended; called with a pool, a number is lost when the
// document is not stored after all. In a REPEATABLE READ transaction a
// simultaneous caller fails instead of waiting, so take the number before.
func NextDocumentNumber(ctx context.Context, db RowQuerier, series DocumentSeries, companyID int64, date time.Time) (string, error) {
	var number string
	err := db.QueryRow(ctx, `SELECT next_document_number($1::text::regclass, $2, NULLIF($3::bigint, 0), $4, $5, $6, $7)`,
		series.Table, series.Column, companyID, series.Prefix, date.Format("0601"), cmp.Or(series.Digits, 5), series.Suffix).Scan(&number)
	return number, err
}
