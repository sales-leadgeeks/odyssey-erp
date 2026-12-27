package inventory

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
)

// Which lots and pieces left with a movement is said after it: at the counter and in the van nobody waits for a list of
// lots, and what the system assumed until then is only corrected. Stock and costs do not change.

var (
	// ErrMovementNotFound is returned for a movement that took nothing with a lot or a serial number away.
	ErrMovementNotFound = errors.New("inventory: no such movement")
	// ErrCameBack refuses to change the lots of a movement whose goods have come back to them.
	ErrCameBack = errors.New("inventory: goods of the movement have come back")
	// ErrMoreThanLeft refuses to name more of lots than a movement took.
	ErrMoreThanLeft = errors.New("inventory: lots hold more than the movement took")
)

func init() {
	for err, text := range map[error]string{
		ErrMovementNotFound: "Transaksi ini tidak ada / There is no such movement",
		ErrCameBack:         "Sebagian barang transaksi ini sudah kembali ke lotnya; hitung isi lotnya untuk mengoreksi / Goods of this movement have come back to their lots; count the lots to correct them",
		ErrMoreThanLeft:     "Jumlah semua lot melebihi barang yang keluar / The lots add up to more than what left",
	} {
		shared.RegisterUserSafeMessage(err, text)
	}
}

// LotTaken is a lot, or none, with what a movement took from it.
type LotTaken struct {
	ID      int64
	Number  string // empty for goods without a lot
	Expiry  *time.Time
	Qty     float64 // that the movement took
	Left    float64 // what the lot still holds
	Assumed bool    // nobody named it
	Expired bool    // on the day of the movement
	Held    bool
	Counted bool // since the movement, so what is there is known
}

// MovementTrace is a movement that took goods with lots or serial numbers away.
type MovementTrace struct {
	ID, ProductID, WarehouseID    int64
	Code, Product, SKU, Warehouse string
	Note                          string
	At                            time.Time
	Qty                           float64
	Batch, Serial, Returned       bool
	Lots                          []LotTaken
	Pieces                        []string // serial numbers that were named
}

// Unnamed reports whether somebody still has to say what left.
func (m MovementTrace) Unnamed() bool {
	if m.Serial {
		return float64(len(m.Pieces)) < m.Qty
	}
	return slices.ContainsFunc(m.Lots, func(l LotTaken) bool { return l.Assumed || m.Batch && l.Number == "" })
}

// Expired reports whether something of it was past its expiry date.
func (m MovementTrace) Expired() bool {
	return slices.ContainsFunc(m.Lots, func(l LotTaken) bool { return l.Expired })
}

func (r *Repository) movements(ctx context.Context, companyID, id int64, codes []string) ([]MovementTrace, error) {
	rows, err := r.queries.MovementsToTrace(ctx, sqlc.MovementsToTraceParams{CompanyID: companyID, ID: id, Codes: codes})
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	traces, places, ids := make([]MovementTrace, len(rows)), map[int64]int{}, make([]int64, len(rows))
	for i, row := range rows {
		traces[i] = MovementTrace{ID: row.ID, ProductID: row.ProductID, WarehouseID: row.WarehouseID, Code: row.Code, Product: row.ProductName, SKU: row.Sku, Warehouse: row.WarehouseName, Note: row.Note,
			At: row.PostedAt.Time, Qty: numericToFloat(row.Qty), Batch: row.TrackBatch, Serial: row.TrackSerial, Returned: row.Returned}
		places[row.ID], ids[i] = i, row.ID
	}
	lots, err := r.queries.LotsOfMovements(ctx, sqlc.LotsOfMovementsParams{CompanyID: companyID, Ids: ids})
	if err != nil {
		return nil, err
	}
	for _, lot := range lots {
		trace := &traces[places[lot.TxID]]
		trace.Lots = append(trace.Lots, LotTaken{ID: lot.LotID, Number: lot.LotNumber, Expiry: timeOf(lot.ExpiryDate), Qty: numericToFloat(lot.Qty), Assumed: lot.Assumed, Expired: lot.Expired})
	}
	pieces, err := r.queries.PiecesOfMovements(ctx, sqlc.PiecesOfMovementsParams{CompanyID: companyID, Ids: ids})
	if err != nil {
		return nil, err
	}
	for _, piece := range pieces {
		trace := &traces[places[piece.TxID]]
		trace.Pieces = append(trace.Pieces, piece.SerialNumber)
	}
	return traces, nil
}

// TracesOf returns what movements took, by their codes. Those that took nothing with a lot or a serial number are left out.
func (r *Repository) TracesOf(ctx context.Context, companyID int64, codes []string) (map[string]MovementTrace, error) {
	if len(codes) == 0 {
		return nil, nil
	}
	traces, err := r.movements(ctx, companyID, 0, codes)
	byCode := make(map[string]MovementTrace, len(traces))
	for _, trace := range traces {
		byCode[trace.Code] = trace
	}
	return byCode, err
}

// Movement returns a movement with every lot that its goods may be from.
func (r *Repository) Movement(ctx context.Context, companyID, id int64) (MovementTrace, error) {
	traces, err := r.movements(ctx, companyID, id, []string{})
	if err != nil {
		return MovementTrace{}, err
	}
	if len(traces) == 0 {
		return MovementTrace{}, ErrMovementNotFound
	}
	trace := traces[0]
	lots, err := r.queries.LotsInWarehouse(ctx, sqlc.LotsInWarehouseParams{CompanyID: companyID, WarehouseID: trace.WarehouseID, ProductID: trace.ProductID})
	if err != nil {
		return trace, err
	}
	taken := trace.Lots
	trace.Lots = trace.Lots[:0:0]
	for _, lot := range lots {
		row := LotTaken{ID: lot.ID, Number: lot.LotNumber, Expiry: timeOf(lot.ExpiryDate), Left: numericToFloat(lot.QtyOnHand), Held: lot.Held, Counted: lot.CountedAt.Valid && lot.CountedAt.Time.After(trace.At)}
		if i := slices.IndexFunc(taken, func(t LotTaken) bool { return t.ID == lot.ID }); i >= 0 {
			row.Qty, row.Assumed, row.Expired = taken[i].Qty, taken[i].Assumed, taken[i].Expired
		} else {
			row.Expired = row.Expiry != nil && row.Expiry.Format(time.DateOnly) < trace.At.Format(time.DateOnly)
		}
		if row.Qty > 0 || (row.Left > 0 || row.Counted) && !lot.ReceivedAt.Time.After(trace.At) {
			trace.Lots = append(trace.Lots, row)
		}
	}
	if i := slices.IndexFunc(taken, func(t LotTaken) bool { return t.ID == 0 }); i >= 0 {
		trace.Lots = append(trace.Lots, taken[i])
	}
	return trace, nil
}

// Suggest says which lots goods would be taken from, in the order in which they are needed. Goods without a lot have no
// number. Products without lots get nothing.
func (r *Repository) Suggest(ctx context.Context, companyID, warehouseID int64, needs []LotNeed) ([][]LotTaken, error) {
	type stock struct {
		lots  []InventoryLot
		units int64
		keep  int64 // on hold without a lot
	}
	stocks := map[int64]*stock{}
	today := shared.BusinessToday()
	answers := make([][]LotTaken, len(needs))
	for i, need := range needs {
		have, known := stocks[need.ProductID]
		if !known {
			have = &stock{}
			err := r.WithTx(ctx, func(ctx context.Context, tx TxRepository) error {
				lots, err := tx.LotsToTakeFrom(ctx, warehouseID, need.ProductID, today)
				if err != nil || len(lots) == 0 {
					return err
				}
				var qty, keep float64
				err = tx.PGXTx().QueryRow(ctx, `SELECT i.qty::float8,(SELECT COALESCE(SUM(h.qty),0) FROM (SELECT MAX(g.qty) AS qty FROM held_goods(i.warehouse_id,i.product_id) g WHERE g.lot='' GROUP BY g.document) h)::float8 FROM inventory_balances i JOIN warehouses w ON w.id=i.warehouse_id JOIN branches b ON b.id=w.branch_id WHERE i.product_id=$1 AND i.warehouse_id=$2 AND b.company_id=$3`, need.ProductID, warehouseID, companyID).Scan(&qty, &keep)
				have.lots, have.units, have.keep = lots, toUnits(qty), toUnits(keep)
				return err
			})
			if err != nil {
				return nil, err
			}
			stocks[need.ProductID] = have
		}
		if len(have.lots) == 0 {
			continue
		}
		for _, share := range takeFromLots(have.lots, have.units, toUnits(need.Qty), "", have.keep) {
			lot := share.lot
			answers[i] = append(answers[i], LotTaken{ID: lot.ID, Number: lot.LotNumber, Expiry: lot.ExpiryDate, Qty: fromUnits(share.units), Assumed: true, Expired: lot.expired(today)})
			have.units -= share.units
			for j := range have.lots { // the next line takes from what is left
				if have.lots[j].ID == lot.ID {
					have.lots[j].QtyOnHand -= fromUnits(share.units)
				}
			}
		}
	}
	return answers, nil
}

// LotNeed is a line that takes goods.
type LotNeed struct {
	ProductID int64
	Qty       float64
}

// TakenLine is a line of a document that takes goods: by the code of its movement, or before there is one by what it needs.
type TakenLine struct {
	Code      string
	Product   string
	ProductID int64
	Qty       float64
}

// Taken is what the page of a document shows of lots and serial numbers.
type Taken struct {
	Draft bool // nothing has left yet, and the lots are what the system proposes
	Rows  []MovementTrace
	Back  string // the page
	Names bool   // the user may say which lots left
}

// Expired reports whether something is past its expiry date.
func (t Taken) Expired() bool { return slices.ContainsFunc(t.Rows, MovementTrace.Expired) }

// Taken reads what the lines of a document took, or would take from a warehouse if it is given.
func (r *Repository) Taken(ctx context.Context, companyID, warehouseID int64, lines []TakenLine) (Taken, error) {
	taken := Taken{Draft: warehouseID != 0}
	if !taken.Draft {
		codes := make([]string, len(lines))
		for i, line := range lines {
			codes[i] = line.Code
		}
		traces, err := r.TracesOf(ctx, companyID, codes)
		for _, code := range codes {
			if trace, found := traces[code]; found {
				taken.Rows = append(taken.Rows, trace)
			}
		}
		return taken, err
	}
	needs := make([]LotNeed, len(lines))
	for i, line := range lines {
		needs[i] = LotNeed{line.ProductID, line.Qty}
	}
	proposed, err := r.Suggest(ctx, companyID, warehouseID, needs)
	if err != nil {
		return taken, err
	}
	for i, lots := range proposed {
		if len(lots) > 0 {
			taken.Rows = append(taken.Rows, MovementTrace{Product: lines[i].Product, Qty: lines[i].Qty, Batch: true, Lots: lots})
		}
	}
	return taken, nil
}

// NameLots says which lots the goods of a movement were from, by the id of the lot. The rest was in none.
func (r *Repository) NameLots(ctx context.Context, companyID, actorID, id int64, named map[int64]float64, holds HoldChecker) error {
	before, err := r.Movement(ctx, companyID, id)
	if err != nil {
		return err
	}
	return r.WithTx(ctx, func(ctx context.Context, repo TxRepository) error {
		tx := repo.PGXTx()
		queries := sqlc.New(tx)
		// First the movement, like whoever brings its goods back, and then the balance, which every movement holds while
		// it changes lots.
		if _, err := queries.LockMovement(ctx, sqlc.LockMovementParams{ID: id, CompanyID: companyID}); err != nil {
			return err
		}
		balance, err := repo.GetBalanceForUpdate(ctx, before.WarehouseID, before.ProductID)
		if err != nil {
			return err
		}
		returned, err := queries.MovementCameBack(ctx, sqlc.MovementCameBackParams{ID: id, CompanyID: companyID})
		if err != nil {
			return err
		}
		if returned {
			return ErrCameBack
		}
		lines, err := queries.LinesThatLeft(ctx, sqlc.LinesThatLeftParams{TxID: id, ProductID: before.ProductID})
		if err != nil {
			return err
		}
		there, err := queries.LotsInWarehouse(ctx, sqlc.LotsInWarehouseParams{CompanyID: companyID, WarehouseID: before.WarehouseID, ProductID: before.ProductID})
		if err != nil {
			return err
		}
		inLot := func(lots []sqlc.LotsInWarehouseRow) map[string]float64 {
			found := map[string]float64{}
			for _, lot := range lots {
				found[lot.LotNumber] = numericToFloat(lot.QtyOnHand)
			}
			return found
		}
		first := inLot(there)
		// A lot that was counted since holds what they found, whatever left before.
		counted := map[int64]bool{}
		for _, lot := range there {
			counted[lot.ID] = lot.CountedAt.Valid && lot.CountedAt.Time.After(before.At)
		}
		var total int64
		old, taken := make([]int64, len(lines)), map[int64]float64{}
		for i, line := range lines {
			qty := numericToFloat(line.Qty) // below zero
			total -= toUnits(qty)
			old[i], taken[line.LotID] = line.ID, taken[line.LotID]-qty
			if line.LotID != 0 && !counted[line.LotID] {
				if err := repo.TakeFromLot(ctx, line.LotID, qty); err != nil {
					return err
				}
			}
		}
		if there, err = queries.LotsInWarehouse(ctx, sqlc.LotsInWarehouseParams{CompanyID: companyID, WarehouseID: before.WarehouseID, ProductID: before.ProductID}); err != nil {
			return err
		}
		var inLots int64
		says, was := map[string]float64{}, map[string]float64{} // for the audit
		if loose := taken[0]; loose > 0 {
			was[""] = loose
		}
		move := func(lot, units int64) error {
			return queries.MoveLineToLot(ctx, sqlc.MoveLineToLotParams{Qty: floatToNumeric(-fromUnits(units)), LotID: lot, TxID: id, ProductID: before.ProductID})
		}
		rest := total
		for _, lot := range there {
			has := toUnits(numericToFloat(lot.QtyOnHand))
			inLots += has
			if qty := taken[lot.ID]; qty > 0 {
				was[lot.LotNumber] = qty
			}
			units := toUnits(named[lot.ID])
			delete(named, lot.ID)
			if units == 0 {
				continue
			}
			if units < 0 || !counted[lot.ID] && units > has || taken[lot.ID] == 0 && lot.ReceivedAt.Time.After(before.At) {
				return ErrLotShort
			}
			if rest -= units; rest < 0 {
				return ErrMoreThanLeft
			}
			says[lot.LotNumber] = fromUnits(units)
			if !counted[lot.ID] {
				inLots -= units
				if err := repo.TakeFromLot(ctx, lot.ID, fromUnits(units)); err != nil {
					return err
				}
			}
			if err := move(lot.ID, units); err != nil {
				return err
			}
		}
		if len(named) > 0 { // of another product or warehouse
			return ErrLotShort
		}
		if inLots > max(toUnits(balance.Qty), 0) {
			return ErrLotsExceedStock
		}
		if rest > 0 {
			says[""] = fromUnits(rest)
			if err := move(0, rest); err != nil {
				return err
			}
		}
		if err := queries.DropLines(ctx, old); err != nil {
			return err
		}
		if there, err = queries.LotsInWarehouse(ctx, sqlc.LotsInWarehouseParams{CompanyID: companyID, WarehouseID: before.WarehouseID, ProductID: before.ProductID}); err != nil {
			return err
		}
		if err := sorted(ctx, tx, holds, Counted{ProductID: before.ProductID, WarehouseID: before.WarehouseID, ActorID: actorID}, balance.Qty, first, inLot(there)); err != nil {
			return err
		}
		return shared.RecordAudit(ctx, tx, shared.AuditLog{CompanyID: companyID, ActorID: actorID, Action: "name_lots", Entity: "inventory_tx", EntityID: strconv.FormatInt(id, 10), Meta: map[string]any{"code": before.Code, "before": was, "lots": says}})
	})
}

// NamePieces says which pieces left with a movement, by their serial numbers.
func (r *Repository) NamePieces(ctx context.Context, companyID, actorID, id int64, numbers []string) error {
	trace, err := r.Movement(ctx, companyID, id)
	if err != nil {
		return err
	}
	slices.Sort(numbers)
	numbers = slices.Compact(numbers)
	rows, err := r.queries.SerialsByNumber(ctx, sqlc.SerialsByNumberParams{CompanyID: companyID, ProductID: trace.ProductID, Numbers: numbers})
	if err != nil {
		return err
	}
	ids := make([]int64, len(rows))
	for i, row := range rows {
		ids[i] = row.ID
		numbers = slices.DeleteFunc(numbers, func(n string) bool { return n == row.SerialNumber })
	}
	if len(numbers) > 0 {
		list := strings.Join(numbers[:min(len(numbers), 5)], ", ")
		return &shared.ValidationError{Message: "Tidak ada dalam stok: " + list + " / Not in stock: " + list}
	}
	return r.ChangeSerials(ctx, companyID, actorID, SerialChange{ProductID: trace.ProductID, Serials: ids, MovementID: id})
}

// PiecesArriveTx puts the pieces that were named for a movement where all its goods have arrived.
func (s *Service) PiecesArriveTx(ctx context.Context, tx pgx.Tx, companyID, productID int64, code string, warehouseID int64) error {
	queries := sqlc.New(tx)
	if err := queries.LockMovementByCode(ctx, sqlc.LockMovementByCodeParams{Code: code, CompanyID: companyID}); err != nil {
		return err
	}
	return queries.PiecesArrive(ctx, sqlc.PiecesArriveParams{WarehouseID: pgtype.Int8{Int64: warehouseID, Valid: true}, Code: code, CompanyID: companyID, ProductID: productID})
}

// fromPage is the page of ours that a movement was opened from, or nothing.
func fromPage(r *http.Request) string {
	if back := r.FormValue("back"); shared.OwnPage(back) {
		return back
	}
	return ""
}

func (h *Handler) showMovement(w http.ResponseWriter, r *http.Request, problem error) {
	id, _ := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	trace, err := h.lots.Movement(r.Context(), sessionCompany(r), id)
	if errors.Is(err, ErrMovementNotFound) {
		shared.WriteHTTPError(w, http.StatusNotFound, "")
		return
	}
	if err != nil {
		h.logger.Error("show the lots of a movement", slog.Any("error", err))
		shared.WriteHTTPError(w, http.StatusInternalServerError, "")
		return
	}
	granted, _ := h.rbac.Granted(r)
	data, status := map[string]any{"Movement": trace, "Edits": slices.Contains(granted, "inventory.edit"), "Back": fromPage(r), "Form": r.PostForm}, http.StatusOK
	if problem != nil {
		data["Problem"], status = shared.UserMessage(problem), http.StatusBadRequest
	}
	h.render(w, r, "pages/inventory/movement_lots.html", data, status)
}

func (h *Handler) nameLots(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	company, user := sessionCompany(r), currentUserID(shared.SessionFromContext(r.Context()))
	err := func() error {
		if err := r.ParseForm(); err != nil {
			return errQuantity
		}
		if text := strings.Fields(strings.ReplaceAll(r.PostFormValue("numbers"), ",", " ")); len(text) > 0 {
			return h.lots.NamePieces(r.Context(), company, user, id, text)
		}
		named := map[int64]float64{}
		quantities := r.PostForm["lot_qty"]
		for i, value := range r.PostForm["lot_id"] {
			lot, err := strconv.ParseInt(value, 10, 64)
			if err != nil || i >= len(quantities) {
				return errQuantity
			}
			text := strings.TrimSpace(quantities[i])
			if text == "" {
				continue
			}
			qty, err := shared.ParseAmount(text)
			if err != nil || qty < 0 {
				return errQuantity
			}
			named[lot] += qty
		}
		if len(quantities) == 0 {
			return ErrNoSerials
		}
		return h.lots.NameLots(r.Context(), company, user, id, named, h.service.holds)
	}()
	if err != nil {
		h.logger.Warn("name the lots of a movement", slog.Any("error", err), slog.Int64("movement", id))
		h.showMovement(w, r, err)
		return
	}
	h.flash(r, "success", "Lot dan nomor seri transaksi ini disimpan / The lots and serial numbers of this movement were saved")
	target := fromPage(r)
	if target == "" {
		target = "/inventory/lots/movements/" + strconv.FormatInt(id, 10)
	}
	http.Redirect(w, r, target, http.StatusSeeOther)
}
