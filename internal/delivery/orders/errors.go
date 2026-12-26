package orders

import (
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// Domain errors for delivery orders.
var (
	// ErrNotFound indicates the requested delivery order was not found.
	ErrNotFound = errors.New("delivery order not found")
	// ErrOrderNotFound is an alias for ErrNotFound (backward compat).
	ErrOrderNotFound = ErrNotFound

	// Status transition errors.
	ErrCannotEdit    = errors.New("cannot edit delivery order in current status")
	ErrCannotConfirm = errors.New("cannot confirm delivery order in current status")
	ErrCannotShip    = errors.New("cannot ship delivery order in current status")
	ErrCannotDeliver = errors.New("cannot deliver order in current status")

	// ErrArrivedBefore and ErrArrivesLater refuse a day of arrival that cannot be.
	ErrArrivedBefore = errors.New("goods arrived before the delivery was confirmed")
	ErrArrivesLater  = errors.New("goods arrive on a day that has not come")
	ErrCannotCancel  = errors.New("cannot cancel delivery order in current status")
	// ErrStatusChanged: the document's status changed between the check and
	// the conditional status update (a concurrent action won); reload it.
	ErrStatusChanged = errors.New("delivery document status changed; reload and try again")
	// ErrEdited: somebody saved the draft after the page of this request was opened.
	ErrEdited = errors.New("delivery order was edited after it was opened")

	// Validation errors.
	ErrEmptyLines          = errors.New("at least one line is required")
	ErrInvalidQuantity     = errors.New("quantity must be greater than zero")
	ErrQuantityTooLarge    = errors.New("quantity is too large")
	ErrInvalidDeliveryDate = errors.New("delivery date cannot be in the past")
	ErrReasonTooShort      = errors.New("cancellation reason must be at least 10 characters")
	ErrSOLineNotFound      = errors.New("sales order line not found or fully delivered")
	ErrQuantityExceeds     = errors.New("requested quantity exceeds remaining")
	ErrProductMismatch     = errors.New("product ID mismatch")
	// ErrDuplicateLine: a request names the same sales order line twice;
	// each sales order line appears at most once per delivery order, so the
	// over-delivery check compares one requested quantity per line.
	ErrDuplicateLine = errors.New("sales order line appears more than once")
	// ErrOverDelivery: the requested quantity exceeds what is left on the
	// sales order line after what was delivered and what other open
	// (DRAFT, CONFIRMED, IN_TRANSIT) delivery orders reserve.
	ErrOverDelivery = errors.New("quantity exceeds the sales order line's open remaining quantity")
	// ErrReturnExceedsDelivered: a return would take back more than was
	// delivered on a delivery order line, counting the returns that are not
	// CANCELLED. The text is the message of the database trigger
	// enforce_return_delivery_quantity (migration 000040), which raises it
	// as SQLSTATE P0001 and which mapReturnQuantityError maps here.
	ErrReturnExceedsDelivered = errors.New("cumulative returned quantity exceeds delivered quantity")

	// Business rule errors.
	ErrNoDeliverableLines = errors.New("no deliverable lines found for sales order")
	ErrSONotDeliverable   = errors.New("sales order must be CONFIRMED or PROCESSING")
	ErrCompanyMismatch    = errors.New("sales order belongs to different company")
	ErrWarehouseNotFound  = errors.New("warehouse not found")
	// ErrRestockWarehouse: a return line names a restock warehouse outside
	// the return's company.
	ErrRestockWarehouse = errors.New("restock warehouse not found in this company")
	ErrNoLines          = errors.New("cannot confirm without lines")
	// ErrStock: the warehouse has less than the delivery asks for.
	ErrStock = errors.New("insufficient stock")
	// ErrNotDelivered: only delivered goods come back.
	ErrNotDelivered = errors.New("original delivery order must be delivered")
	// ErrReturnLine: a return names a line that the delivery order does not have.
	ErrReturnLine = errors.New("line is not one of the delivery order")
	// ErrReturnStatus: the return is no longer in a status for this action.
	ErrReturnStatus = errors.New("return is not in a status for this")
	// ErrCreditNote: a return whose credit note counts cannot be cancelled.
	ErrCreditNote = errors.New("cannot cancel a return delivery order with an active credit note")
	// ErrOtherWarehouse: a delivery order takes goods from one warehouse only.
	ErrOtherWarehouse = errors.New("line belongs to another warehouse")

	// External service errors.
	ErrInventoryFailed = errors.New("inventory service operation failed")
)

// LineError is what is wrong with one line of a delivery.
type LineError struct {
	SalesOrderLineID int64
	Err              error
}

func (e *LineError) Error() string {
	return fmt.Sprintf("sales order line %d: %v", e.SalesOrderLineID, e.Err)
}
func (e *LineError) Unwrap() error { return e.Err }

// explain tells the user what is wrong, and with which product. products holds the names
// by sales order line.
func explain(err error, products map[int64]string) string {
	message := shared.UserSafeMessage(err)
	var line *LineError
	if !errors.As(err, &line) || products[line.SalesOrderLineID] == "" {
		return message
	}
	product := products[line.SalesOrderLineID]
	if indonesian, english, both := strings.Cut(message, " / "); both {
		return fmt.Sprintf("%s: %s / %s: %s", product, indonesian, product, english)
	}
	return product + ": " + message
}

func init() {
	const stale = "Statusnya sudah berubah; muat ulang halaman / Its status has changed; reload the page"
	for err, text := range map[error]string{
		ErrCannotEdit:             "Hanya draf yang dapat diubah / Only a draft can be changed",
		ErrCannotConfirm:          stale,
		ErrCannotShip:             stale,
		ErrCannotDeliver:          stale,
		ErrArrivedBefore:          "Tanggal tiba lebih awal daripada konfirmasi pengiriman ini / The goods cannot have arrived before this delivery was confirmed",
		ErrArrivesLater:           "Tanggal tiba belum terjadi; catat setelah barang tiba / That day has not come yet; record it when the goods have arrived",
		ErrCannotCancel:           stale,
		ErrStatusChanged:          stale,
		ErrEdited:                 "Surat jalan ini sudah diubah sejak halaman ini dibuka; buka lagi dan ulangi perubahan Anda / This delivery order was changed after you opened this page; open it again and repeat your change",
		ErrEmptyLines:             "Masukkan jumlah untuk setidaknya satu baris / Enter a quantity for at least one line",
		ErrNoLines:                "Surat jalan ini tidak memiliki baris / This delivery order has no lines",
		ErrInvalidQuantity:        "Jumlah harus lebih besar dari nol / A quantity has to be more than zero",
		ErrQuantityTooLarge:       "Jumlah terlalu besar / A quantity is too large",
		ErrReasonTooShort:         "Tuliskan alasan dengan sedikitnya 10 huruf / Enter a reason of at least 10 characters",
		ErrSOLineNotFound:         "Salah satu baris sudah terkirim seluruhnya; muat ulang halaman / One of the lines has been delivered already; reload the page",
		ErrDuplicateLine:          "Baris yang sama muncul dua kali / The same line appears twice",
		ErrOverDelivery:           "Jumlah melebihi sisa pesanan, termasuk yang dipesan oleh surat jalan lain / A quantity is more than what is left of the order, with what other delivery orders reserve",
		ErrProductMismatch:        "Barang tidak sesuai dengan pesanan; muat ulang halaman / The product is not that of the order; reload the page",
		ErrReturnExceedsDelivered: "Jumlah retur melebihi yang dikirim / More is returned than was delivered",
		ErrNoDeliverableLines:     "Pesanan ini sudah terkirim seluruhnya / This order has been delivered in full",
		ErrSONotDeliverable:       "Hanya pesanan penjualan yang sudah dikonfirmasi dan belum selesai yang dapat dikirim / Only a sales order that is confirmed and not finished can be delivered",
		ErrCompanyMismatch:        "Pesanan penjualan tidak ditemukan di perusahaan ini / The sales order was not found in this company",
		ErrWarehouseNotFound:      "Gudang tidak ditemukan di perusahaan ini / The warehouse was not found in this company",
		ErrRestockWarehouse:       "Gudang penerima tidak ditemukan di perusahaan ini / The receiving warehouse was not found in this company",
		ErrStock:                  "Stok gudang tidak cukup / The warehouse does not have enough stock",
		ErrNotDelivered:           "Hanya barang yang sudah terkirim dapat diretur / Only delivered goods can be returned",
		ErrReturnLine:             "Baris retur tidak sesuai dengan surat jalan; muat ulang halaman / A line does not belong to this delivery order; reload the page",
		ErrReturnStatus:           stale,
		ErrCreditNote:             "Batalkan nota kreditnya dahulu / Void its credit note first",
		ErrOtherWarehouse:         "Setiap surat jalan mengambil barang dari satu gudang / A delivery order takes goods from one warehouse",
	} {
		shared.RegisterUserSafeMessage(err, text)
	}
}

// mapReturnQuantityError maps the over-return error of the database trigger
// enforce_return_delivery_quantity to ErrReturnExceedsDelivered; any other
// error is returned unchanged.
func mapReturnQuantityError(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "P0001" && pgErr.Message == ErrReturnExceedsDelivered.Error() {
		return fmt.Errorf("%w (database check)", ErrReturnExceedsDelivered)
	}
	return err
}
