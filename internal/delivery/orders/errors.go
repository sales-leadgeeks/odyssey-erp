package orders

import (
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5/pgconn"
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
	ErrCannotCancel  = errors.New("cannot cancel delivery order in current status")
	// ErrStatusChanged: the document's status changed between the check and
	// the conditional status update (a concurrent action won); reload it.
	ErrStatusChanged = errors.New("delivery document status changed; reload and try again")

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

	// External service errors.
	ErrInventoryFailed = errors.New("inventory service operation failed")
)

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
