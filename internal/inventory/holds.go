package inventory

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// Quality holds on goods that leave.
//
// With a HoldChecker (cmd/odyssey gives the QMS service under RELEASE_PROFILE=full only), every adjustment that takes
// goods out of a warehouse, whoever posts it, and every transfer asks whether an active hold keeps them there, in the
// same transaction and with the balance locked, and fails with a *QualityHoldError before anything moves. A hold is on
// a product, a lot, a receipt, a work order, or on so much of the goods as an inspection is about (function held_goods,
// migrations 000226 and 000257). What it does not name goes on leaving: other lots, and of a lot or of goods without
// one what is there beyond the quantity on hold. A transfer to where the
// goods stay on hold is allowed, for example into a warehouse that is itself on hold (quarantine).
//
// Not refused: stock takes, which record what is there (SkipHoldCheck) and leave no more on hold than that (GoodsCounted), and goods that arrive. Work orders on hold are
// refused by internal/mrp, which asks ActiveHoldForReference.

// HoldChecker reports active quality holds. Without a transaction it asks the pool. "No hold" is (0, "", nil).
type HoldChecker interface {
	// HeldGoods lists what active holds keep of a product in a warehouse, the oldest first, without what they keep at
	// the destination as well: goods do not come free by moving there. Destination 0 is out of the company.
	HeldGoods(ctx context.Context, tx pgx.Tx, productID, warehouseID, destination int64) ([]HeldGoods, error)
	// ActiveHoldForReference reports the active hold on (module, referenceID) in companyID.
	ActiveHoldForReference(ctx context.Context, tx pgx.Tx, companyID int64, module string, referenceID int64) (holdID int64, reason string, err error)
	// GoodsCounted hears of a count, with the balance locked and the goods booked. A hold on a quantity is on what is there: on
	// more, it would keep the goods that come next. What it lost is on hold again as soon as a count finds it.
	GoodsCounted(ctx context.Context, tx pgx.Tx, count Counted) error
}

// Counted is what somebody has counted of a product in a warehouse. Found is how many more there are than the books said, by
// lot, or "" without one. If they were Sorted, they have only changed lots: what is missing is still missing, and Before and
// After say how many there were and are in each.
type Counted struct {
	ProductID, WarehouseID, ActorID int64
	Found                           map[string]float64
	Sorted                          bool
	Before, After                   map[string]float64
}

// sorted tells holds about goods that have changed lots, by how many there were and are in each. free is the stock without.
func sorted(ctx context.Context, tx pgx.Tx, holds HoldChecker, count Counted, stock float64, before, after map[string]float64) error {
	if holds == nil {
		return nil
	}
	loose := func(lots map[string]float64) int64 {
		rest := toUnits(stock)
		for _, qty := range lots {
			rest -= toUnits(qty)
		}
		return max(rest, 0)
	}
	count.Sorted, count.Found = true, map[string]float64{}
	count.Before, count.After = maps.Clone(before), maps.Clone(after)
	count.Before[""], count.After[""] = fromUnits(loose(before)), fromUnits(loose(after))
	if more := loose(after) - loose(before); more > 0 {
		count.Found[""] = fromUnits(more)
	}
	for lot, qty := range after {
		if more := toUnits(qty) - toUnits(before[lot]); more > 0 {
			count.Found[lot] = fromUnits(more)
		}
	}
	if len(count.Found) == 0 {
		return nil
	}
	return holds.GoodsCounted(ctx, tx, count)
}

// HeldGoods is what one hold keeps: everything of the product, a lot or so much of it, or a quantity that came without a
// lot. Holds on the same document mean the same goods.
type HeldGoods struct {
	HoldID     int64
	Reason     string
	Document   string
	Everything bool
	Lot        string
	Qty        float64
}

// GoodsBack is goods in a warehouse that go back to the supplier of a receipt.
type GoodsBack struct {
	CompanyID, ActorID     int64
	ReceiptID              int64
	WarehouseID, ProductID int64
	Lot                    string
	Qty                    fx.Decimal
	Reason                 string
}

// SentBack is the document of such goods, and the movements that took them out, which the caller records in the audit trail
// after the commit.
type SentBack struct {
	ReturnID  int64
	Movements []AdjustmentInput
}

// Arrival is goods that a receipt or a production order has just brought into a warehouse. Quality may ask for an
// inspection of them, in the same transaction.
type Arrival struct {
	CompanyID, ActorID     int64
	Production             bool // else from a supplier
	DocumentID             int64
	Document               string // its number
	WarehouseID, ProductID int64
	Lot                    string
	Qty                    float64
}

// Inspected is an inspection of goods that a document brought, for its page.
type Inspected struct {
	ID           int64
	Name, Status string
	Held         bool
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

// checkHold is called with the balance locked, of which qty is about to leave, from a lot if somebody named one. keep is
// how much of the stock without a lot is on hold, in ten-thousandths: a movement takes that last. It is known as well when
// the answer is a *QualityHoldError, for a stock take, which goes on. The holds without are not asked.
func (s *Service) checkHold(ctx context.Context, tx TxRepository, balance Balance, qty float64, lot string, destination int64, without ...int64) (keep int64, err error) {
	if s.holds == nil {
		return 0, nil
	}
	holds, err := s.holds.HeldGoods(ctx, tx.PGXTx(), balance.ProductID, balance.WarehouseID, destination)
	if err != nil {
		return 0, fmt.Errorf("inventory: check quality hold: %w", err)
	}
	holds = slices.DeleteFunc(holds, func(h HeldGoods) bool { return slices.Contains(without, h.HoldID) })
	if len(holds) == 0 {
		return 0, nil
	}
	lots, err := tx.LotsToTakeFrom(ctx, balance.WarehouseID, balance.ProductID, shared.BusinessToday())
	if err != nil {
		return 0, err
	}
	stock, inLot := toUnits(balance.Qty), map[string]int64{}
	loose := stock // without a lot
	for _, l := range lots {
		inLot[l.LotNumber] = toUnits(l.QtyOnHand)
		loose -= toUnits(l.QtyOnHand)
	}
	loose = max(loose, 0)

	var first *HeldGoods // of the holds that are in the way whatever is taken, or on something that is here
	never := false
	documents, heldInLot, ofLot := map[string]bool{}, map[string]int64{}, (*HeldGoods)(nil)
	for i := range holds {
		h := &holds[i]
		here := false
		switch {
		case h.Everything || lot != "" && h.Lot == lot && h.Qty == 0:
			if !never {
				first, never = h, true
			}
			continue
		case h.Lot != "":
			here = inLot[h.Lot] > 0
			if h.Qty == 0 {
				heldInLot[h.Lot] = inLot[h.Lot]
			} else {
				heldInLot[h.Lot] = min(heldInLot[h.Lot]+toUnits(h.Qty), inLot[h.Lot])
			}
			if h.Lot == lot && ofLot == nil {
				ofLot = h
			}
		default:
			here = loose > 0
			if !documents[h.Document] { // several holds on it mean the same goods
				documents[h.Document] = true
				keep += toUnits(h.Qty)
			}
		}
		if here && first == nil {
			first = h
		}
	}
	keep = min(keep, loose)
	free, held := loose-keep, keep
	for number, units := range inLot {
		held += heldInLot[number]
		if number != lot {
			free += units - heldInLot[number]
		}
	}
	need := toUnits(qty)
	named := min(need, inLot[lot])
	if ofLot != nil && !never && named > inLot[lot]-heldInLot[lot] {
		return keep, &QualityHoldError{HoldID: ofLot.HoldID, Reason: ofLot.Reason}
	}
	need -= named
	// Lots can hold more than the books know of. What is on hold is there first.
	if never || first != nil && need > min(free, stock-held) {
		return keep, &QualityHoldError{HoldID: first.HoldID, Reason: first.Reason}
	}
	return keep, nil
}

// HeldSinceTx refuses goods that have left the books with the movements of these codes, and are still in their warehouse,
// when a hold on the product or on their lot keeps them there. A hold on a quantity without a lot keeps other goods: what
// it means is still in the stock.
func (s *Service) HeldSinceTx(ctx context.Context, tx pgx.Tx, companyID int64, codes []string) error {
	if s.holds == nil {
		return nil
	}
	rows, err := tx.Query(ctx, `SELECT DISTINCT t.warehouse_id,l.product_id,COALESCE(o.lot_number,'') FROM inventory_tx t JOIN inventory_tx_lines l ON l.tx_id=t.id LEFT JOIN inventory_lots o ON o.id=l.lot_id WHERE t.company_id=$1 AND t.code=ANY($2) ORDER BY 1,2,3`, companyID, codes)
	if err != nil {
		return err
	}
	type goods struct {
		Warehouse, Product int64
		Lot                string
	}
	left, err := pgx.CollectRows(rows, pgx.RowToStructByPos[goods])
	if err != nil {
		return err
	}
	for _, g := range left {
		held, err := s.holds.HeldGoods(ctx, tx, g.Product, g.Warehouse, 0)
		if err != nil {
			return fmt.Errorf("inventory: check quality hold: %w", err)
		}
		for _, h := range held {
			if h.Everything || h.Lot != "" && h.Lot == g.Lot {
				return &QualityHoldError{HoldID: h.HoldID, Reason: h.Reason}
			}
		}
	}
	return nil
}

// QualityHoldMessage returns the user-facing flash text "Quality hold #<id>:
// <reason>" when err carries a *QualityHoldError, in both languages if the reason is. shared.UserSafeMessage
// cannot carry the reason, so flash routes use this first.
func QualityHoldMessage(err error) (string, bool) {
	var qh *QualityHoldError
	if !errors.As(err, &qh) {
		return "", false
	}
	if indonesian, english, both := strings.Cut(qh.Reason, " / "); both {
		return fmt.Sprintf("Penahanan mutu #%d: %s / Quality hold #%d: %s", qh.HoldID, indonesian, qh.HoldID, english), true
	}
	return fmt.Sprintf("Quality hold #%d: %s", qh.HoldID, qh.Reason), true
}
