package inventory

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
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

var (
	// ErrLotsExceedStock refuses a count that leaves more in lots than there is.
	ErrLotsExceedStock = errors.New("inventory: lots would hold more than the stock")
	// ErrSerialsNotThere refuses to move pieces that are not where they have to be.
	ErrSerialsNotThere = errors.New("inventory: serial numbers are not in stock, or are no longer")
	// ErrTooManySerials refuses to name more pieces than a movement took away.
	ErrTooManySerials = errors.New("inventory: more serial numbers than pieces left")
	// ErrSerialNote refuses to write a piece off without saying why.
	ErrSerialNote = errors.New("inventory: a note is required")
	// ErrNoMovement refuses pieces that left with a movement nobody chose.
	ErrNoMovement = errors.New("inventory: no movement was chosen")
	// ErrNoSerials refuses a form on which no piece was chosen.
	ErrNoSerials = errors.New("inventory: no serial number was chosen")
)

func init() {
	for err, text := range map[error]string{
		ErrLotsExceedStock: "Semua lot bersama akan melebihi stok di gudang ini; koreksi lot lain dahulu / All lots together would hold more than the stock of this warehouse; correct the other lots first",
		ErrSerialsNotThere: "Sebagian nomor seri sudah tidak dalam keadaan itu; buka lagi halaman ini / Some of the serial numbers are no longer in that state; open the page again",
		ErrTooManySerials:  "Lebih banyak nomor seri daripada barang yang keluar dengan transaksi ini dan belum kembali / More serial numbers than pieces that left with this movement and have not come back",
		ErrSerialNote:      "Tuliskan apa yang terjadi dengan barang ini / Say what happened to these pieces",
		ErrNoMovement:      "Pilih transaksi yang mengeluarkan barang ini / Choose the movement that these pieces left with",
		ErrNoSerials:       "Pilih setidaknya satu nomor seri / Choose at least one serial number",
	} {
		shared.RegisterUserSafeMessage(err, text)
	}
}

const lotRows = 500 // of a list; the queries read one more

// LotFilter narrows the page of lots.
type LotFilter struct {
	ProductID, WarehouseID int64
	Search, Lot            string
	Within                 string // days until the expiry date, 0 for expired lots
}

// Traces is what the page of lots shows.
type Traces struct {
	Lots      []LotRow
	Gaps      []TraceGap
	Movements []sqlc.LotMovementsRow // of one product, as what follows
	Serials   []sqlc.ListSerialsRow
	Left      []sqlc.MovementsWithoutSerialsRow
	More      bool // there are more lots or serial numbers
}

// LotRow is a lot on the page.
type LotRow struct {
	sqlc.ListLotsRow
	Expiry   *time.Time
	Qty      float64
	DaysLeft int
}

// TraceGap is stock that is not in a lot, or whose serial numbers do not match the stock.
type TraceGap struct {
	sqlc.StockAndTracesRow
	Stock, Loose float64
}

// Traces reads the lots and serial numbers of a company.
func (r *Repository) Traces(ctx context.Context, companyID int64, f LotFilter) (Traces, error) {
	var t Traces
	today := shared.BusinessToday()
	var until pgtype.Date
	if days, err := strconv.Atoi(f.Within); err == nil {
		if days == 0 {
			days = -1 // a lot can be used on its last day
		}
		until = pgtype.Date{Time: today.AddDate(0, 0, days), Valid: true}
	}
	lots, err := r.queries.ListLots(ctx, sqlc.ListLotsParams{CompanyID: companyID, ProductID: f.ProductID, WarehouseID: f.WarehouseID, Search: f.Search, Until: until})
	if err != nil {
		return t, err
	}
	t.More = len(lots) > lotRows
	for _, lot := range lots[:min(len(lots), lotRows)] {
		row := LotRow{ListLotsRow: lot, Expiry: timeOf(lot.ExpiryDate), Qty: numericToFloat(lot.QtyOnHand)}
		if row.Expiry != nil {
			row.DaysLeft = int(row.Expiry.Sub(today).Hours() / 24)
		}
		t.Lots = append(t.Lots, row)
	}
	gaps, err := r.queries.StockAndTraces(ctx, sqlc.StockAndTracesParams{CompanyID: companyID, ProductID: f.ProductID, WarehouseID: f.WarehouseID})
	if err != nil {
		return t, err
	}
	for _, gap := range gaps[:min(len(gaps), lotRows)] {
		stock := numericToFloat(gap.Qty)
		t.Gaps = append(t.Gaps, TraceGap{StockAndTracesRow: gap, Stock: stock, Loose: fromUnits(max(toUnits(stock), 0) - toUnits(numericToFloat(gap.Lots)))})
	}
	if f.ProductID != 0 || f.Search != "" {
		if t.Serials, err = r.queries.ListSerials(ctx, sqlc.ListSerialsParams{CompanyID: companyID, ProductID: f.ProductID, Search: f.Search}); err != nil {
			return t, err
		}
		if len(t.Serials) > lotRows {
			t.Serials, t.More = t.Serials[:lotRows], true
		}
	}
	if f.ProductID == 0 {
		return t, nil
	}
	if t.Movements, err = r.queries.LotMovements(ctx, sqlc.LotMovementsParams{CompanyID: companyID, ProductID: f.ProductID, LotNumber: f.Lot}); err != nil {
		return t, err
	}
	t.Left, err = r.queries.MovementsWithoutSerials(ctx, sqlc.MovementsWithoutSerialsParams{CompanyID: companyID, ProductID: f.ProductID})
	return t, err
}

// CountLot stores what somebody counted of a lot, and its expiry date. The stock does not change.
func (r *Repository) CountLot(ctx context.Context, companyID, actorID, id int64, qty float64, expiry *time.Time, holds HoldChecker) error {
	return r.WithTx(ctx, func(ctx context.Context, repo TxRepository) error {
		tx := repo.PGXTx()
		queries := sqlc.New(tx)
		read := sqlc.LotToCountParams{ID: id, CompanyID: companyID}
		lot, err := queries.LotToCount(ctx, read)
		if err != nil {
			return err
		}
		// Every movement holds the balance while it changes lots.
		balance, err := repo.GetBalanceForUpdate(ctx, lot.WarehouseID, lot.ProductID)
		if err != nil {
			return err
		}
		now, err := queries.LotToCount(ctx, read)
		if err != nil {
			return err
		}
		if toUnits(qty)+toUnits(numericToFloat(now.Others)) > max(toUnits(balance.Qty), 0) && toUnits(qty) > toUnits(numericToFloat(now.QtyOnHand)) {
			return ErrLotsExceedStock
		}
		if err := queries.CountLot(ctx, sqlc.CountLotParams{ID: id, Qty: floatToNumeric(qty), ExpiryDate: dateOf(expiry)}); err != nil {
			return err
		}
		// What is on hold for an inspection stays so in the lot in which it was found, or without one.
		if err := sorted(ctx, tx, holds, Counted{ProductID: lot.ProductID, WarehouseID: lot.WarehouseID, ActorID: actorID}, balance.Qty-numericToFloat(now.Others),
			map[string]float64{now.LotNumber: numericToFloat(now.QtyOnHand)}, map[string]float64{now.LotNumber: qty}); err != nil {
			return err
		}
		day := func(t *time.Time) string {
			if t == nil {
				return ""
			}
			return t.Format(time.DateOnly)
		}
		return shared.RecordAudit(ctx, tx, shared.AuditLog{CompanyID: companyID, ActorID: actorID, Action: "count", Entity: "inventory_lot", EntityID: strconv.FormatInt(id, 10), Meta: map[string]any{
			"lot": now.LotNumber, "qty_before": numericToFloat(now.QtyOnHand), "qty": qty, "expiry_before": day(timeOf(now.ExpiryDate)), "expiry": day(expiry),
		}})
	})
}

// SerialChange says what happened to pieces of a product: they left with a movement, or without
// one that says so, or they are in a warehouse.
type SerialChange struct {
	ProductID   int64
	Serials     []int64
	MovementID  int64
	WarehouseID int64
	Note        string
}

// sold are the modules whose movements take goods to a customer.
var sold = map[string]bool{"DELIVERY": true, "POS": true, "WMS": true, "DISTRIBUTION": true}

// ChangeSerials stores what happened to pieces. The stock does not change.
func (r *Repository) ChangeSerials(ctx context.Context, companyID, actorID int64, change SerialChange) error {
	if len(change.Serials) == 0 {
		return ErrNoSerials
	}
	return r.WithTx(ctx, func(ctx context.Context, repo TxRepository) error {
		return changeSerials(ctx, repo.PGXTx(), companyID, actorID, change)
	})
}

// NameSerialsTx names the pieces that movements of the same transaction have taken from a lot, or from goods without one:
// at most as many as they took.
func NameSerialsTx(ctx context.Context, tx pgx.Tx, companyID, actorID int64, from StockKey, lot string, movements []AdjustmentInput, serials []int64) error {
	queries := sqlc.New(tx)
	there, err := queries.PiecesOfGoods(ctx, sqlc.PiecesOfGoodsParams{CompanyID: companyID, ProductID: from.ProductID, WarehouseID: from.WarehouseID, Lot: lot})
	if err != nil {
		return err
	}
	serials = slices.Compact(slices.Sorted(slices.Values(serials)))
	for _, serial := range serials {
		if !slices.ContainsFunc(there, func(s sqlc.PiecesOfGoodsRow) bool { return s.ID == serial }) {
			return ErrSerialsNotThere
		}
	}
	for _, m := range movements {
		many := min(int(toUnits(-m.Qty)/toUnits(1)), len(serials))
		if many <= 0 {
			continue
		}
		id, err := queries.MovementByCode(ctx, sqlc.MovementByCodeParams{Code: m.Code, CompanyID: companyID})
		if err != nil {
			return err
		}
		if err := changeSerials(ctx, tx, companyID, actorID, SerialChange{ProductID: from.ProductID, Serials: serials[:many], MovementID: id, Note: m.Note}); err != nil {
			return err
		}
		serials = serials[many:]
	}
	if len(serials) > 0 {
		return ErrTooManySerials
	}
	return nil
}

func changeSerials(ctx context.Context, tx pgx.Tx, companyID, actorID int64, change SerialChange) error {
	queries := sqlc.New(tx)
	pieces, err := queries.LockSerials(ctx, sqlc.LockSerialsParams{Ids: change.Serials, ProductID: change.ProductID, CompanyID: companyID})
	if err != nil {
		return err
	}
	numbers := make([]string, 0, len(pieces))
	for _, piece := range pieces {
		if change.WarehouseID == 0 && piece.Status != "IN_STOCK" && piece.Status != "RESERVED" {
			return ErrSerialsNotThere
		}
		numbers = append(numbers, piece.SerialNumber)
	}
	if len(pieces) != len(change.Serials) {
		return ErrSerialsNotThere
	}
	status := "VOID"
	switch {
	case change.WarehouseID != 0:
		status = "IN_STOCK"
		err = queries.SerialsFound(ctx, sqlc.SerialsFoundParams{Ids: change.Serials, WarehouseID: pgtype.Int8{Int64: change.WarehouseID, Valid: true}, Note: change.Note})
	case change.MovementID != 0:
		movement, readErr := queries.LockMovementOfSerials(ctx, sqlc.LockMovementOfSerialsParams{ID: change.MovementID, CompanyID: companyID})
		if readErr != nil {
			return readErr
		}
		away, readErr := queries.PiecesAway(ctx, sqlc.PiecesAwayParams{ID: change.MovementID, ProductID: change.ProductID, CompanyID: companyID})
		if readErr != nil {
			return readErr
		}
		named, readErr := queries.SerialsNamedFor(ctx, pgtype.Int8{Int64: change.MovementID, Valid: true})
		if readErr != nil {
			return readErr
		}
		if toUnits(float64(named)+float64(len(pieces))) > toUnits(numericToFloat(away)) {
			return ErrTooManySerials
		}
		if sold[movement.RefModule] {
			status = "SOLD"
		}
		err = queries.SerialsLeft(ctx, sqlc.SerialsLeftParams{Ids: change.Serials, Status: status, LeftTxID: pgtype.Int8{Int64: change.MovementID, Valid: true}, WarehouseID: movement.WarehouseID, Note: change.Note})
	case change.Note == "":
		return ErrSerialNote
	default:
		err = queries.SerialsLeft(ctx, sqlc.SerialsLeftParams{Ids: change.Serials, Status: status, Note: change.Note})
	}
	if err != nil {
		return err
	}
	return shared.RecordAudit(ctx, tx, shared.AuditLog{CompanyID: companyID, ActorID: actorID, Action: "serials", Entity: "product", EntityID: strconv.FormatInt(change.ProductID, 10), Meta: map[string]any{
		"serials": numbers, "status": status, "movement_id": change.MovementID, "warehouse_id": change.WarehouseID, "note": change.Note,
	}})
}

// OfferLots serves the page of lots and serial numbers.
func (h *Handler) OfferLots(lots *Repository) { h.lots = lots }

func (h *Handler) showLots(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	filter := LotFilter{Search: strings.TrimSpace(q.Get("search")), Lot: strings.TrimSpace(q.Get("lot")), Within: q.Get("within")}
	filter.ProductID, _ = strconv.ParseInt(q.Get("product_id"), 10, 64)
	filter.WarehouseID, _ = strconv.ParseInt(q.Get("warehouse_id"), 10, 64)
	traces, err := h.lots.Traces(r.Context(), sessionCompany(r), filter)
	var warehouses, products []map[string]any
	if err == nil {
		warehouses, err = h.getWarehouses(r.Context(), sessionCompany(r))
	}
	if err == nil {
		products, err = h.tracedProducts(r.Context(), sessionCompany(r))
	}
	if err != nil {
		h.logger.Error("list lots", slog.Any("error", err))
		http.Error(w, "Gagal memuat lot / The lots could not be read", http.StatusInternalServerError)
		return
	}
	var product map[string]any
	for _, p := range products {
		if p["ID"] == filter.ProductID {
			product = p
		}
	}
	granted, _ := h.rbac.Granted(r)
	h.render(w, r, "pages/inventory/lots.html", map[string]any{
		"Traces": traces, "Filter": filter, "Warehouses": warehouses, "Products": products, "Product": product, "Edits": slices.Contains(granted, "inventory.edit"), "Holds": slices.Contains(granted, shared.PermQMSHoldManage),
	}, http.StatusOK)
}

// tracedProducts lists the products of a company that have lots or serial numbers.
func (h *Handler) tracedProducts(ctx context.Context, companyID int64) ([]map[string]any, error) {
	rows, err := h.pool.Query(ctx, `SELECT p.id,p.name,p.sku FROM products p WHERE (p.company_id=$1 OR p.company_id IS NULL) AND (p.track_batch OR p.track_serial
		OR EXISTS (SELECT 1 FROM inventory_lots l JOIN warehouses w ON w.id=l.warehouse_id JOIN branches b ON b.id=w.branch_id WHERE l.product_id=p.id AND b.company_id=$1)) ORDER BY p.name,p.id`, companyID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (map[string]any, error) {
		var id int64
		var name, sku string
		err := row.Scan(&id, &name, &sku)
		return map[string]any{"ID": id, "Name": name, "SKU": sku}, err
	})
}

// backToLots tells how a form ended, on the page that it came from.
func (h *Handler) backToLots(w http.ResponseWriter, r *http.Request, done string, err error) {
	if err != nil {
		h.logger.Warn("change lots or serial numbers", slog.Any("error", err))
		h.flash(r, "error", shared.UserSafeMessage(err))
	} else {
		h.flash(r, "success", done)
	}
	target := "/inventory/lots"
	if product, _ := strconv.ParseInt(r.PostFormValue("product_id"), 10, 64); product > 0 {
		target += "?" + url.Values{"product_id": {strconv.FormatInt(product, 10)}}.Encode()
	}
	http.Redirect(w, r, target, http.StatusSeeOther)
}

func (h *Handler) countLot(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	err := func() error {
		qty, err := shared.ParseAmount(r.PostFormValue("qty"))
		if err != nil || qty < 0 {
			return errQuantity
		}
		expiry, err := expiryDate(r)
		if err != nil {
			return err
		}
		return h.lots.CountLot(r.Context(), sessionCompany(r), currentUserID(shared.SessionFromContext(r.Context())), id, qty, expiry, h.service.holds)
	}()
	h.backToLots(w, r, "Isi lot disimpan / The count of the lot was saved", err)
}

// expiryDate is the expiry date of a form, nil when it was left empty.
func expiryDate(r *http.Request) (*time.Time, error) {
	day, err := shared.DayOr(r.PostFormValue("expiry_date"), time.Time{})
	if err != nil || day.IsZero() {
		return nil, err
	}
	return &day, nil
}

func (h *Handler) changeSerials(w http.ResponseWriter, r *http.Request) {
	err := func() error {
		if err := r.ParseForm(); err != nil {
			return ErrNoSerials
		}
		change := SerialChange{Note: strings.TrimSpace(r.PostFormValue("note"))}
		change.ProductID, _ = strconv.ParseInt(r.PostFormValue("product_id"), 10, 64)
		for _, value := range r.PostForm["serial_id"] {
			id, err := strconv.ParseInt(value, 10, 64)
			if err != nil {
				return ErrSerialsNotThere
			}
			change.Serials = append(change.Serials, id)
		}
		switch r.PostFormValue("what") {
		case "left":
			if change.MovementID, _ = strconv.ParseInt(r.PostFormValue("movement_id"), 10, 64); change.MovementID == 0 {
				return ErrNoMovement
			}
		case "found":
			if change.WarehouseID, _ = strconv.ParseInt(r.PostFormValue("warehouse_id"), 10, 64); change.WarehouseID == 0 {
				return errUnavailable
			}
			if err := h.usable(r, change.ProductID, change.WarehouseID); err != nil {
				return err
			}
		}
		return h.lots.ChangeSerials(r.Context(), sessionCompany(r), currentUserID(shared.SessionFromContext(r.Context())), change)
	}()
	h.backToLots(w, r, "Nomor seri disimpan / The serial numbers were saved", err)
}
