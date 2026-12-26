package inventory

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// Quality holds on outbound stock moves.
//
// When a HoldChecker is attached (SetHoldChecker; cmd/odyssey wires the QMS
// service only under RELEASE_PROFILE=full), every adjustment that reaches
// postAdjustmentMovement with Qty < 0 and without SkipHoldCheck asks the
// checker for an active hold on (product, warehouse) and fails with a
// *QualityHoldError before any movement is written. The check applies
// regardless of SkipIntegration: holds are about stock, not the GL.
//
// Gated (every PostAdjustment / PostAdjustmentTx / PostAdjustmentsTx /
// PostAdjustmentDocument caller with a negative line):
//   - inventory adjustment documents (PostAdjustmentDocument, one transaction)
//   - delivery order confirmation (delivery ReduceTx, one PostAdjustmentsTx)
//   - WMS ship (single line)
//   - POS sale (pre-checked with CheckOutboundHolds before the payment)
//   - MRP component issue (production executor, one transaction)
//   - procurement goods return (pre-checked before the return transaction)
//   - distribution load delivery (pre-checked before the item loop)
//
// A transfer is refused when a hold covers the product where it leaves and none
// covers it where it arrives: moving it there would release it. Moving held
// goods into a warehouse that is itself on hold (quarantine) stays possible;
// whoever does it names the lot, as lots on hold are otherwise the last to go.
//
// Also gated, outside this package: MRP work-order completion and operation
// reports (internal/mrp ProductionExecutor.checkWorkOrderHold) ask the same
// checker's ActiveHoldForReference for an ACTIVE WORK_ORDER hold on the work
// order; the MRP executor gets the checker under the same full-profile wiring.
//
// Not gated:
//   - stock takes (PostStockTake sets SkipHoldCheck: a count records what is
//     physically there)
//   - inbound movements and refunds (Qty > 0)
//   - GRN putaway and lot-level enforcement (deferred)
//
// With no checker attached (the bounded release profiles) nothing is called
// and behaviour is unchanged.

// HoldChecker reports active quality holds. tx may be nil (the query then runs
// on the pool). "No hold" is (0, "", nil).
type HoldChecker interface {
	// ActiveHold reports the active hold blocking an outbound move of productID
	// from warehouseID (lotID 0 = any lot). Company = warehouses.branch_id -> branches.company_id.
	ActiveHold(ctx context.Context, tx pgx.Tx, productID, warehouseID, lotID int64) (holdID int64, reason string, err error)
	// ActiveHoldForReference reports the active hold on (module, referenceID) in companyID.
	ActiveHoldForReference(ctx context.Context, tx pgx.Tx, companyID int64, module string, referenceID int64) (holdID int64, reason string, err error)
}

// ErrQualityHold matches every *QualityHoldError via errors.Is.
var ErrQualityHold = errors.New("inventory: quality hold")

// QualityHoldError carries the hold that blocked an outbound move.
type QualityHoldError struct {
	HoldID int64
	Reason string
}

func (e *QualityHoldError) Error() string {
	return fmt.Sprintf("inventory: quality hold #%d: %s", e.HoldID, e.Reason)
}

// Is makes errors.Is(err, ErrQualityHold) hold.
func (e *QualityHoldError) Is(target error) bool { return target == ErrQualityHold }

// SetHoldChecker attaches the quality-hold checker. nil detaches it.
func (s *Service) SetHoldChecker(checker HoldChecker) {
	s.holds = checker
}

// HoldCheckerConfigured reports whether outbound moves consult a checker.
func (s *Service) HoldCheckerConfigured() bool {
	return s.holds != nil
}

// CheckOutboundHolds checks every negative input, in order, on the pool and
// returns the first *QualityHoldError. Callers that post one movement per line
// in separate transactions call it over all their lines before the first
// movement so a held line 2 cannot leave line 1 moved. With no checker it
// returns nil without looking at the inputs.
func (s *Service) CheckOutboundHolds(ctx context.Context, inputs []AdjustmentInput) error {
	if s.holds == nil {
		return nil
	}
	for _, input := range inputs {
		if input.Qty >= 0 || input.SkipHoldCheck {
			continue
		}
		if err := s.checkHold(ctx, nil, input.ProductID, input.WarehouseID); err != nil {
			return err
		}
	}
	return nil
}

// checkHoldTo lets goods on hold go to a warehouse that is itself on hold; destination 0 is out of the company.
func (s *Service) checkHoldTo(ctx context.Context, tx pgx.Tx, productID, from, destination int64) error {
	if s.holds == nil {
		return nil
	}
	err := s.checkHold(ctx, tx, productID, from)
	if destination != 0 && errors.Is(err, ErrQualityHold) && errors.Is(s.checkHold(ctx, tx, productID, destination), ErrQualityHold) {
		return nil
	}
	return err
}

func (s *Service) checkHold(ctx context.Context, tx pgx.Tx, productID, warehouseID int64) error {
	holdID, reason, err := s.holds.ActiveHold(ctx, tx, productID, warehouseID, 0)
	if err != nil {
		return fmt.Errorf("inventory: check quality hold: %w", err)
	}
	if holdID != 0 {
		return &QualityHoldError{HoldID: holdID, Reason: reason}
	}
	return nil
}

// QualityHoldMessage returns the user-facing flash text "Quality hold #<id>:
// <reason>" when err carries a *QualityHoldError. shared.UserSafeMessage
// cannot carry the reason, so flash routes use this first.
func QualityHoldMessage(err error) (string, bool) {
	var qh *QualityHoldError
	if !errors.As(err, &qh) {
		return "", false
	}
	return fmt.Sprintf("Quality hold #%d: %s", qh.HoldID, qh.Reason), true
}
