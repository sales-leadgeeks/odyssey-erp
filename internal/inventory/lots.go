package inventory

import (
	"context"
	"errors"
	"math"
	"slices"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
)

// Lots. Together they hold no more than the balance; the rest of it is stock without a lot. They
// change only in postMovement, under the lock of the balance. When nobody names the lot, the
// system assumes that people take what expires first, marks the line as assumed and the lots as
// estimated. No movement is refused because of lots: the goods in somebody's hands are right, and
// the books may be wrong. Only a company that wants it sells nothing out of an expired lot.

var (
	// ErrLotShort refuses a line that names a lot which is not there, or not enough of it.
	ErrLotShort = errors.New("inventory: lot does not hold the quantity")
	// ErrNoLotTracking refuses a lot for a product without lots.
	ErrNoLotTracking = errors.New("inventory: product does not use lot tracking")
	// ErrSerialKnown refuses to receive a piece that is in stock.
	ErrSerialKnown = errors.New("inventory: serial number is in stock")
	// ErrLotExpired refuses to sell goods of an expired lot, in a company that wants it so.
	ErrLotExpired = errors.New("inventory: only expired lots are left")
)

func init() {
	shared.RegisterUserSafeMessage(ErrLotShort, "Lot ini tidak ada di gudang tersebut, atau isinya kurang dari jumlah itu / This lot is not in that warehouse, or holds less than that")
	shared.RegisterUserSafeMessage(ErrLotExpired, "Sisa barang ini hanya ada di lot kedaluwarsa, dan perusahaan ini tidak menjualnya; periksa daftar lot / What is left of these goods is in expired lots, and this company does not sell them; see the list of lots")
	shared.RegisterUserSafeMessage(ErrNoLotTracking, "Produk ini tidak memakai nomor lot / This product does not use lot numbers")
	shared.RegisterUserSafeMessage(ErrSerialKnown, "Nomor seri ini sudah ada di stok, atau milik perusahaan lain / This serial number is in stock already, or another company had it")
}

func (l InventoryLot) expired(day time.Time) bool {
	return l.ExpiryDate != nil && l.ExpiryDate.Format(time.DateOnly) < day.Format(time.DateOnly)
}

// lotShare is the part of a movement that belongs to a lot, or to none when the lot has no number.
type lotShare struct {
	lot     InventoryLot
	units   int64
	assumed bool
}

// Quantities are shared out in ten-thousandths, the decimals of the tables, so that shares add up.
func toUnits(qty float64) int64     { return int64(math.Round(qty * 1e4)) }
func fromUnits(units int64) float64 { return float64(units) / 1e4 }

// takeFromLots says which lots goods are taken from. First the lot that somebody named;
// then stock without a lot, which is mostly older; then lots in their order. keep is how much of the
// stock without a lot is on hold. That, and what is on hold of a lot, is taken only when nothing else is left.
func takeFromLots(lots []InventoryLot, stock, need int64, number string, keep int64) []lotShare {
	loose := stock
	for _, lot := range lots {
		loose -= toUnits(lot.QtyOnHand)
	}
	loose = max(loose, 0)
	var shares []lotShare
	take := func(lot InventoryLot, has int64, assumed bool) {
		if qty := min(need, has); qty > 0 {
			need -= qty
			for i := range shares {
				if shares[i].lot.LotNumber == lot.LotNumber {
					shares[i].units += qty
					return
				}
			}
			shares = append(shares, lotShare{lot: lot, units: qty, assumed: assumed})
		}
	}
	var others []InventoryLot
	left, sources := loose, 0
	for _, lot := range lots {
		if number != "" && lot.LotNumber == number {
			take(lot, toUnits(lot.QtyOnHand), false)
			continue
		}
		others = append(others, lot)
		left += toUnits(lot.QtyOnHand)
		sources++
	}
	if loose > 0 {
		sources++
	}
	assumed := number != "" || sources > 1 && need < left
	take(InventoryLot{}, loose-min(keep, loose), assumed)
	for _, lot := range others {
		take(lot, toUnits(lot.QtyOnHand-lot.Held), assumed)
	}
	for _, lot := range others {
		take(lot, toUnits(min(lot.Held, lot.QtyOnHand)), assumed)
	}
	take(InventoryLot{}, min(keep, loose), assumed)
	return withoutLot(shares, need) // more than there is, where negative stock is allowed
}

// returnToLots says which lots goods come back to: those that they left from, as far as they have
// not come back already.
func returnToLots(left []lotShare, qty int64) []lotShare {
	var total int64
	open := left[:0:0]
	for _, share := range left {
		if share.units > 0 {
			open = append(open, share)
			total += share.units
		}
	}
	var shares []lotShare
	some := len(open) > 1 && qty < total
	for _, share := range open {
		share.assumed = share.assumed || some
		if share.units = min(share.units, qty); share.units > 0 {
			shares = append(shares, share)
			qty -= share.units
		}
	}
	return withoutLot(shares, qty)
}

// withoutLot adds goods that are in no lot, to the share that has such goods already.
func withoutLot(shares []lotShare, units int64) []lotShare {
	if units == 0 && len(shares) > 0 {
		return shares
	}
	for i := range shares {
		if shares[i].lot.LotNumber == "" {
			shares[i].units += units
			return shares
		}
	}
	return append(shares, lotShare{units: units})
}

// moveLots updates the lots for a movement and returns its lines. The balance is as it was before.
func (s *Service) moveLots(ctx context.Context, tx TxRepository, balance Balance, params movementParams, line TransactionLine) ([]TransactionLine, []lotShare, error) {
	units := toUnits(params.QtyChange)
	shares := params.lots
	if units < 0 {
		lots, err := tx.LotsToTakeFrom(ctx, params.WarehouseID, params.ProductID, shared.BusinessToday())
		if err != nil {
			return nil, nil, err
		}
		shares = takeFromLots(lots, toUnits(balance.Qty), -units, params.LotNumber, params.keep)
		if sale := params.RefModule == "DELIVERY" || params.RefModule == "POS"; sale && slices.ContainsFunc(shares, func(share lotShare) bool { return share.lot.expired(shared.BusinessToday()) }) {
			refuses, err := tx.RefusesExpiredLots(ctx, params.WarehouseID)
			if err != nil {
				return nil, nil, err
			}
			if refuses {
				return nil, nil, ErrLotExpired
			}
		}
	} else if len(shares) == 0 {
		shares = []lotShare{{units: units}}
	}

	// Below zero there were goods that the books did not know: only what is there now is in a lot.
	room := units
	if balance.Qty < 0 {
		room = max(units+toUnits(balance.Qty), 0)
	}
	lines := make([]TransactionLine, 0, len(shares))
	assumed := false
	for _, share := range shares {
		part := line
		// A movement of one line keeps its quantity as it is.
		if len(shares) > 1 {
			part.Qty = math.Copysign(fromUnits(share.units), params.QtyChange)
		}
		part.LotAssumed = share.assumed
		assumed = assumed || share.assumed
		switch {
		case share.lot.LotNumber == "":
		case units < 0:
			part.LotID = share.lot.ID
			if err := tx.TakeFromLot(ctx, share.lot.ID, fromUnits(share.units)); err != nil {
				return nil, nil, err
			}
		default:
			lot := share.lot
			lot.ProductID, lot.WarehouseID = params.ProductID, params.WarehouseID
			lot.QtyOnHand = fromUnits(min(share.units, room))
			lot.Estimated = share.assumed
			room -= min(share.units, room)
			if lot.ReceivedAt.IsZero() {
				lot.ReceivedAt = params.at
			}
			if lot.ReceivedAt.IsZero() {
				lot.ReceivedAt = time.Now()
			}
			id, err := tx.AddToLot(ctx, lot)
			if err != nil {
				return nil, nil, err
			}
			part.LotID = id
		}
		lines = append(lines, part)
	}
	if assumed && units < 0 {
		if err := tx.EstimateLots(ctx, params.WarehouseID, params.ProductID); err != nil {
			return nil, nil, err
		}
	}
	return lines, shares, nil
}

// arriving is a lot that all goods of a movement belong to.
func arriving(number string, expiry *time.Time, qty, unitCost float64) []lotShare {
	if number == "" {
		return nil
	}
	return []lotShare{{lot: InventoryLot{LotNumber: number, ExpiryDate: expiry, UnitCost: unitCost}, units: toUnits(qty)}}
}

func dateOf(t *time.Time) pgtype.Date {
	if t == nil {
		return pgtype.Date{}
	}
	return pgtype.Date{Time: *t, Valid: true}
}

func timeOf(d pgtype.Date) *time.Time {
	if !d.Valid {
		return nil
	}
	return &d.Time
}

func (r *txRepo) LotsToTakeFrom(ctx context.Context, warehouseID, productID int64, today time.Time) ([]InventoryLot, error) {
	rows, err := r.queries.LotsToTakeFrom(ctx, sqlc.LotsToTakeFromParams{WarehouseID: warehouseID, ProductID: productID, Today: dateOf(&today)})
	if err != nil {
		return nil, err
	}
	lots := make([]InventoryLot, 0, len(rows))
	for _, row := range rows {
		lots = append(lots, InventoryLot{
			ID: row.ID, ProductID: productID, WarehouseID: warehouseID, LotNumber: row.LotNumber, ExpiryDate: timeOf(row.ExpiryDate), ReceivedAt: row.ReceivedAt.Time,
			QtyOnHand: numericToFloat(row.QtyOnHand), UnitCost: numericToFloat(row.UnitCost), Held: numericToFloat(row.Held),
		})
	}
	return lots, nil
}

func (r *txRepo) TakeFromLot(ctx context.Context, lotID int64, qty float64) error {
	return r.queries.TakeFromLot(ctx, sqlc.TakeFromLotParams{ID: lotID, Qty: floatToNumeric(qty)})
}

func (r *txRepo) AddToLot(ctx context.Context, lot InventoryLot) (int64, error) {
	return r.queries.AddToLot(ctx, sqlc.AddToLotParams{
		ProductID: lot.ProductID, WarehouseID: lot.WarehouseID, LotNumber: lot.LotNumber, ExpiryDate: dateOf(lot.ExpiryDate),
		ReceivedAt: pgtype.Timestamptz{Time: lot.ReceivedAt, Valid: true}, QtyOnHand: floatToNumeric(lot.QtyOnHand), UnitCost: floatToNumeric(lot.UnitCost), Estimated: lot.Estimated,
	})
}

func (r *txRepo) EstimateLots(ctx context.Context, warehouseID, productID int64) error {
	return r.queries.EstimateLots(ctx, sqlc.EstimateLotsParams{WarehouseID: warehouseID, ProductID: productID})
}

func (r *txRepo) HoldMovements(ctx context.Context, warehouseIDs []int64, codes []string) error {
	return r.queries.HoldMovements(ctx, sqlc.HoldMovementsParams{Codes: codes, WarehouseIds: warehouseIDs})
}

func (r *txRepo) RefusesExpiredLots(ctx context.Context, warehouseID int64) (bool, error) {
	return r.queries.RefusesExpiredLots(ctx, warehouseID)
}

func (r *txRepo) LotsThatLeft(ctx context.Context, warehouseID int64, code string, productID int64) ([]lotShare, int64, error) {
	rows, err := r.queries.LotsThatLeft(ctx, sqlc.LotsThatLeftParams{WarehouseID: warehouseID, Code: code, ProductID: productID})
	if err != nil {
		return nil, 0, err
	}
	var movement int64
	shares := make([]lotShare, 0, len(rows))
	for _, row := range rows {
		movement = row.TxID
		shares = append(shares, lotShare{
			lot:   InventoryLot{LotNumber: row.LotNumber, ExpiryDate: timeOf(row.ExpiryDate), ReceivedAt: row.ReceivedAt.Time, UnitCost: numericToFloat(row.UnitCost)},
			units: toUnits(numericToFloat(row.Qty)), assumed: row.Assumed,
		})
	}
	return shares, movement, nil
}

func (r *txRepo) ReceiveSerial(ctx context.Context, productID, warehouseID int64, lotNumber, serialNumber string) error {
	stored, err := r.queries.ReceiveSerial(ctx, sqlc.ReceiveSerialParams{ProductID: productID, WarehouseID: pgtype.Int8{Int64: warehouseID, Valid: true}, LotNumber: lotNumber, SerialNumber: serialNumber})
	if err == nil && stored == 0 {
		return ErrSerialKnown
	}
	return err
}
