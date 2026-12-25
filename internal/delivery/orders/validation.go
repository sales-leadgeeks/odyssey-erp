package orders

import (
	"fmt"

	salesshared "github.com/odyssey-erp/odyssey-erp/internal/sales/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// smallestQuantity is what the column still stores as more than zero.
const smallestQuantity = 0.00005

// checkQuantity refuses a quantity that is not above zero (NaN included:
// NaN fails every comparison, and Postgres orders 'NaN'::numeric above every
// number, so a stored NaN would pass the column's > 0 check and then disable
// the over-delivery guard) or that NUMERIC(14,4) cannot hold (+Inf included).
func checkQuantity(q float64) error {
	if !(q >= smallestQuantity) {
		return ErrInvalidQuantity
	}
	if q > salesshared.MaxQuantity {
		return ErrQuantityTooLarge
	}
	return nil
}

// ValidateCreateRequest validates create request.
func ValidateCreateRequest(req CreateRequest) error {
	if len(req.Lines) == 0 {
		return ErrEmptyLines
	}
	for i, line := range req.Lines {
		if err := checkQuantity(line.QuantityToDeliver); err != nil {
			return fmt.Errorf("line %d: %w", i+1, err)
		}
	}
	return validateUniqueLines(req.Lines)
}

// validateUniqueLines rejects a request that names a sales order line more
// than once (ErrDuplicateLine), so the over-delivery check compares exactly
// one requested quantity per sales order line.
func validateUniqueLines(lines []CreateLineReq) error {
	seen := make(map[int64]struct{}, len(lines))
	for _, line := range lines {
		if _, dup := seen[line.SalesOrderLineID]; dup {
			return fmt.Errorf("%w: sales order line %d", ErrDuplicateLine, line.SalesOrderLineID)
		}
		seen[line.SalesOrderLineID] = struct{}{}
	}
	return nil
}

// ValidateUpdateRequest validates update request.
func ValidateUpdateRequest(req UpdateRequest) error {
	if req.DeliveryDate != nil && req.DeliveryDate.Before(shared.BusinessToday()) {
		return ErrInvalidDeliveryDate
	}
	if req.Lines != nil {
		if len(*req.Lines) == 0 {
			return ErrEmptyLines
		}
		for i, line := range *req.Lines {
			if err := checkQuantity(line.QuantityToDeliver); err != nil {
				return fmt.Errorf("line %d: %w", i+1, err)
			}
		}
		return validateUniqueLines(*req.Lines)
	}
	return nil
}

// ValidateCancelRequest validates cancel request.
func ValidateCancelRequest(req CancelRequest) error {
	if len(req.Reason) < 10 {
		return ErrReasonTooShort
	}
	return nil
}
