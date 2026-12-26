package distribution

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/inventory"
	"github.com/odyssey-erp/odyssey-erp/internal/masterdata/choices"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// The life of a transfer order. Whoever creates it changes it until somebody else approves it.
const (
	TransferDraft     = "DRAFT"
	TransferApproved  = "APPROVED"
	TransferInTransit = "IN_TRANSIT"
	TransferReceived  = "RECEIVED" // everything has arrived, or the rest was written off
	TransferCancelled = "CANCELLED"
)

var (
	// ErrTransferNotFound is also the answer about a transfer of another company.
	ErrTransferNotFound = fmt.Errorf("distribution: no such transfer: %w", shared.ErrNotFound)
	// ErrOwnTransfer refuses to approve a transfer that the approver created.
	ErrOwnTransfer = errors.New("distribution: the creator of a transfer does not approve it")
	// ErrNotYourTransfer refuses to change a transfer that somebody else created: whoever could do both would decide
	// about their own lines.
	ErrNotYourTransfer = errors.New("distribution: only the creator of a transfer changes it")
	// ErrTransferMovedOn refuses a step that comes too early or too late.
	ErrTransferMovedOn = errors.New("distribution: the transfer has another status")
)

func init() {
	for err, text := range map[error]string{
		ErrOwnTransfer:     "Transfer yang Anda buat disetujui oleh orang lain / Somebody else approves a transfer that you made",
		ErrNotYourTransfer: "Hanya pembuatnya yang dapat mengubah transfer ini / Only whoever made this transfer can change it",
		ErrTransferMovedOn: "Transfer ini sudah berubah; lihat keadaannya sekarang / This transfer has moved on; see how it is now",
	} {
		shared.RegisterUserSafeMessage(err, text)
	}
}

// StockMover takes goods out of a warehouse and brings them into another. *inventory.Service does it.
type StockMover interface {
	LockStockTx(ctx context.Context, tx pgx.Tx, keys []inventory.StockKey) error
	PostAdjustmentsTx(ctx context.Context, tx pgx.Tx, inputs []inventory.AdjustmentInput) ([]inventory.StockCardEntry, error)
	CheckLotTx(ctx context.Context, tx pgx.Tx, warehouseID, productID int64, number string, qty float64) error
	PostTransferTx(ctx context.Context, tx pgx.Tx, input inventory.TransferInput) (out, in inventory.StockCardEntry, err error)
	PiecesArriveTx(ctx context.Context, tx pgx.Tx, companyID, productID int64, code string, warehouseID int64) error
	RecordAdjustmentAudit(ctx context.Context, input inventory.AdjustmentInput)
}

// TransitBooks books the value of goods that are in no warehouse. *integration.Hooks does it.
type TransitBooks interface {
	PostGoodsInTransit(ctx context.Context, tx pgx.Tx, step inventory.TransitStep) error
}

// Transfers moves goods from one warehouse of a company to another.
type Transfers struct {
	pool  *pgxpool.Pool
	db    begins // the pool, or a transaction of somebody else, see In
	stock StockMover
	books TransitBooks
	then  *[]func(context.Context) // what waits until a transaction of somebody else is committed
}

type begins interface {
	querier
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Begin(ctx context.Context) (pgx.Tx, error)
}

// In returns the service for steps that belong to a transaction, and what to do once that is committed. A step that is
// refused leaves nothing behind in it.
func (s *Transfers) In(tx pgx.Tx) (*Transfers, func(context.Context)) {
	then := new([]func(context.Context))
	return &Transfers{pool: s.pool, db: tx, stock: s.stock, books: s.books, then: then}, func(ctx context.Context) {
		for _, do := range *then {
			do(ctx)
		}
	}
}

// NewTransfers returns the service.
func NewTransfers(pool *pgxpool.Pool, stock StockMover, books TransitBooks) *Transfers {
	return &Transfers{pool: pool, db: pool, stock: stock, books: books}
}

// Actor is who does something, and in which company.
type Actor struct{ UserID, CompanyID int64 }

// Transfer is a transfer order.
type Transfer struct {
	ID                             int64
	Number, Status                 string
	FromID, ToID                   int64
	From, To                       string
	Leaves, Arrives                *time.Time // as planned
	Left, Arrived                  *time.Time
	VehicleID, DriverID, CarrierID *int64
	Transport                      string
	CreatedBy                      int64
	Creator                        string
	CreatedAt                      time.Time
	Approver                       string
	ApprovedAt                     *time.Time
	Notes, Reason                  string
	Receipts                       int
	Late                           bool   // it should have left, or arrived, before today
	Version                        string // changes with the order; a page sends the one that it showed
	TripID                         int64  // the latest one of an own vehicle that carries it
	Trip                           string
	TripVehicle, TripDriver        int64
	LoadID                         int64 // that carries it, or did
	Load                           string
	Lines                          []TransferLine `db:"-"`
}

// Is reports whether the order has one of the statuses.
func (t Transfer) Is(statuses ...string) bool { return slices.Contains(statuses, t.Status) }

// has refuses lines of another transfer.
func (t Transfer) has(lines []int64) error {
	for _, id := range lines {
		if !slices.ContainsFunc(t.Lines, func(line TransferLine) bool { return line.ID == id }) {
			return shared.ErrInvalidInput
		}
	}
	return nil
}

// all is everything that was approved.
func (t Transfer) all() map[int64]Part {
	parts := make(map[int64]Part, len(t.Lines))
	for _, line := range t.Lines {
		parts[line.ID] = Part{Quantity: decimal(line.Asked), Lot: line.Lot}
	}
	return parts
}

// rest is everything that is still on its way.
func (t Transfer) rest() map[int64]fx.Decimal {
	rest := make(map[int64]fx.Decimal, len(t.Lines))
	for _, line := range t.Lines {
		rest[line.ID] = decimal(line.OnTheWay)
	}
	return rest
}

// TransferLine is one product of a transfer. Quantities are written as numbers without zeros at the end.
type TransferLine struct {
	ID, ProductID                 int64
	SKU, Product, Unit            string
	Batch, Serial                 bool
	Lot                           string // that somebody named
	Asked, Sent, Received, Lost   string
	Back                          string // came back to where it left
	OnTheWay, Cost, ValueOnTheWay string
	InWarehouse                   string // where it leaves from, now
}

const transferColumns = `t.id,t.transfer_number,t.status,t.from_warehouse_id,t.to_warehouse_id,f.name,w.name,t.planned_dispatch_date,t.planned_arrival_date,t.actual_dispatch_at,t.actual_arrival_at,t.vehicle_id,t.driver_id,t.carrier_id,
	COALESCE((SELECT v.license_plate||' · '||d.driver_name FROM vehicles v,drivers d WHERE v.id=t.vehicle_id AND d.id=t.driver_id),(SELECT c.carrier_name FROM carriers c WHERE c.id=t.carrier_id),''),
	t.created_by,COALESCE((SELECT COALESCE(NULLIF(u.name,''),u.email) FROM users u WHERE u.id=t.created_by),''),t.created_at,COALESCE((SELECT COALESCE(NULLIF(u.name,''),u.email) FROM users u WHERE u.id=t.approved_by),''),t.approved_at,COALESCE(t.notes,''),t.reason,t.receipts,
	COALESCE(CASE WHEN t.status='IN_TRANSIT' THEN t.planned_arrival_date<$2 WHEN t.status IN ('DRAFT','APPROVED') THEN t.planned_dispatch_date<$2 END,FALSE),EXTRACT(EPOCH FROM t.updated_at)::text,
	COALESCE(x.id,0),COALESCE(x.trip_number,''),COALESCE(x.vehicle_id,0),COALESCE(x.driver_id,0),COALESCE(d.id,0),COALESCE(d.load_number,'')
	FROM transfer_orders t JOIN warehouses f ON f.id=t.from_warehouse_id JOIN warehouses w ON w.id=t.to_warehouse_id
	LEFT JOIN LATERAL (SELECT l.id,l.load_number FROM load_documents d JOIN loads l ON l.id=d.load_id WHERE d.transfer_order_id=t.id AND d.active) d ON TRUE
	LEFT JOIN LATERAL (SELECT x.id,x.trip_number,x.vehicle_id,x.driver_id FROM trip_stops p JOIN trips x ON x.id=p.trip_id WHERE (p.transfer_order_id=t.id OR p.load_id=d.id) AND x.status<>'CANCELLED' ORDER BY x.id DESC LIMIT 1) x ON TRUE`

// querier is a pool or a transaction.
type querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

func readTransfer(ctx context.Context, db querier, company, id int64) (Transfer, error) {
	rows, err := db.Query(ctx, `SELECT `+transferColumns+` WHERE t.company_id=$1 AND t.id=$3`, company, shared.BusinessToday(), id)
	if err != nil {
		return Transfer{}, err
	}
	t, err := pgx.CollectExactlyOneRow(rows, pgx.RowToStructByPos[Transfer])
	if errors.Is(err, pgx.ErrNoRows) {
		return t, ErrTransferNotFound
	}
	if err != nil {
		return t, err
	}
	rows, err = db.Query(ctx, `SELECT l.id,l.product_id,p.sku,p.name,COALESCE(u.code,''),p.track_batch,p.track_serial,COALESCE(l.lot_number,''),TRIM_SCALE(l.quantity_requested)::text,TRIM_SCALE(COALESCE(l.quantity_shipped,0))::text,TRIM_SCALE(COALESCE(l.quantity_received,0))::text,TRIM_SCALE(COALESCE(l.quantity_lost,0))::text,TRIM_SCALE(COALESCE(l.quantity_back,0))::text,
			TRIM_SCALE(COALESCE(v.qty,0))::text,COALESCE(TRIM_SCALE(l.unit_cost)::text,''),COALESCE(v.value,0)::text,TRIM_SCALE(COALESCE((SELECT b.qty FROM inventory_balances b WHERE b.warehouse_id=t.from_warehouse_id AND b.product_id=l.product_id),0))::text
		FROM transfer_orders t JOIN transfer_order_lines l ON l.transfer_order_id=t.id JOIN products p ON p.id=l.product_id LEFT JOIN units u ON u.id=p.unit_id LEFT JOIN v_goods_in_transit v ON v.line_id=l.id
		WHERE t.company_id=$1 AND t.id=$2 ORDER BY l.id`, company, id)
	if err != nil {
		return t, err
	}
	t.Lines, err = pgx.CollectRows(rows, pgx.RowToStructByPos[TransferLine])
	return t, err
}

// Get returns a transfer with its lines.
func (s *Transfers) Get(ctx context.Context, company, id int64) (Transfer, error) {
	return readTransfer(ctx, s.db, company, id)
}

// TransferRow is a transfer in the list.
type TransferRow struct {
	ID                       int64
	Number, Status, From, To string
	Goods                    string // the first products
	Lines                    int
	Leaves, Arrives          *time.Time // Leaves: as planned, or the day on which it did
	Late, Part               bool       // Part: some of it has arrived
}

const transfersPerPage = 50

// LateTransfers asks List for those that should have left or arrived already.
const LateTransfers = "LATE"

// List returns one page of the transfers of a company, those that wait for something first, and whether there are more.
func (s *Transfers) List(ctx context.Context, company int64, status, search string, page int) ([]TransferRow, bool, error) {
	rows, err := s.db.Query(ctx, `SELECT * FROM (
			SELECT t.id,t.transfer_number,t.status,f.name AS place,w.name AS destination,(SELECT COALESCE(STRING_AGG(x.name,', '),'') FROM (SELECT p.name FROM transfer_order_lines l JOIN products p ON p.id=l.product_id WHERE l.transfer_order_id=t.id ORDER BY l.id LIMIT 3) x),(SELECT COUNT(*) FROM transfer_order_lines l WHERE l.transfer_order_id=t.id)::int,
				COALESCE((t.actual_dispatch_at AT TIME ZONE 'Asia/Jakarta')::date,t.planned_dispatch_date),t.planned_arrival_date,COALESCE(CASE WHEN t.status='IN_TRANSIT' THEN t.planned_arrival_date<$2 WHEN t.status IN ('DRAFT','APPROVED') THEN t.planned_dispatch_date<$2 END,FALSE) AS late,t.status='IN_TRANSIT' AND t.receipts>0
			FROM transfer_orders t JOIN warehouses f ON f.id=t.from_warehouse_id JOIN warehouses w ON w.id=t.to_warehouse_id WHERE t.company_id=$1) o
		WHERE ($3='' OR o.status=$3 OR $3='LATE' AND o.late)
			AND ($4='' OR POSITION(LOWER($4) IN LOWER(o.transfer_number||' '||o.place||' '||o.destination))>0 OR EXISTS (SELECT 1 FROM transfer_order_lines l JOIN products p ON p.id=l.product_id WHERE l.transfer_order_id=o.id AND POSITION(LOWER($4) IN LOWER(p.sku||' '||p.name))>0))
		ORDER BY o.status IN ('RECEIVED','CANCELLED'),o.late DESC,o.id DESC LIMIT $5 OFFSET $6`, company, shared.BusinessToday(), status, strings.TrimSpace(search), transfersPerPage+1, (page-1)*transfersPerPage)
	if err != nil {
		return nil, false, err
	}
	list, err := pgx.CollectRows(rows, pgx.RowToStructByPos[TransferRow])
	if len(list) > transfersPerPage {
		return list[:transfersPerPage], true, err
	}
	return list, false, err
}

// TransferDraftInput is what the creator writes down.
type TransferDraftInput struct {
	FromID, ToID    int64
	Leaves, Arrives *time.Time
	Notes           string
	Lines           []TransferDraftLine
}

// TransferDraftLine is a product to move.
type TransferDraftLine struct {
	ProductID int64
	Quantity  fx.Decimal
	Lot       string
}

func (in TransferDraftInput) check() error {
	switch {
	case in.FromID <= 0 || in.ToID <= 0:
		return shared.NewValidationError("", "Pilih gudang asal dan gudang tujuan / Choose the warehouse that the goods leave and the one they go to")
	case in.FromID == in.ToID:
		return shared.NewValidationError("", "Gudang asal dan tujuan harus berbeda / The goods have to go to another warehouse")
	case in.Leaves != nil && in.Arrives != nil && in.Arrives.Before(*in.Leaves):
		return shared.NewValidationError("", "Barang tidak dapat tiba sebelum dikirim / The goods cannot arrive before they leave")
	case len(in.Lines) == 0:
		return shared.NewValidationError("", "Isi paling sedikit satu baris / Fill in at least one line")
	}
	return nil
}

// store writes the lines of a draft, and refuses warehouses and products that are not the company's.
func (in TransferDraftInput) store(ctx context.Context, tx pgx.Tx, company, id int64) error {
	for _, line := range in.Lines {
		done, err := tx.Exec(ctx, `INSERT INTO transfer_order_lines(company_id,transfer_order_id,product_id,quantity_requested,lot_number)
			SELECT $1,$2,p.id,$4::text::numeric,NULLIF($5,'') FROM products p WHERE p.id=$3 AND (p.company_id=$1 OR p.company_id IS NULL)`, company, id, line.ProductID, line.Quantity.String(), line.Lot)
		if err != nil {
			return err
		}
		if done.RowsAffected() == 0 {
			return shared.ErrInvalidInput
		}
	}
	return nil
}

// Create writes a draft down.
func (s *Transfers) Create(ctx context.Context, by Actor, in TransferDraftInput) (id int64, err error) {
	if err := in.check(); err != nil {
		return 0, err
	}
	err = pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		if err := shared.FirstTime(ctx, tx); err != nil {
			return err
		}
		number, err := shared.NextDocumentNumber(ctx, tx, shared.TransferOrderNumbers, by.CompanyID, time.Now())
		if err != nil {
			return err
		}
		err = tx.QueryRow(ctx, `INSERT INTO transfer_orders(company_id,transfer_number,from_warehouse_id,to_warehouse_id,planned_dispatch_date,planned_arrival_date,notes,created_by)
			SELECT $1,$2,f.id,w.id,$5,$6,$7,$8 FROM warehouses f JOIN branches fb ON fb.id=f.branch_id AND fb.company_id=$1,warehouses w JOIN branches wb ON wb.id=w.branch_id AND wb.company_id=$1 WHERE f.id=$3 AND w.id=$4 RETURNING id`,
			by.CompanyID, number, in.FromID, in.ToID, in.Leaves, in.Arrives, in.Notes, by.UserID).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			return shared.ErrInvalidInput
		}
		if err != nil {
			return err
		}
		if err := in.store(ctx, tx, by.CompanyID, id); err != nil {
			return err
		}
		return s.record(ctx, tx, by, "created", id, map[string]any{"number": number, "lines": len(in.Lines)})
	})
	return id, err
}

// Edit replaces a draft. Only its creator does it.
func (s *Transfers) Edit(ctx context.Context, by Actor, id int64, in TransferDraftInput) error {
	if err := in.check(); err != nil {
		return err
	}
	return s.change(ctx, by, id, "", func(tx pgx.Tx, t *Transfer) error {
		if !t.Is(TransferDraft) {
			return ErrTransferMovedOn
		}
		if t.CreatedBy != by.UserID {
			return ErrNotYourTransfer
		}
		if err := shared.StillAsSeen(ctx); err != nil {
			return err
		}
		done, err := tx.Exec(ctx, `UPDATE transfer_orders t SET from_warehouse_id=f.id,to_warehouse_id=w.id,planned_dispatch_date=$5,planned_arrival_date=$6,notes=$7,updated_at=NOW()
			FROM warehouses f JOIN branches fb ON fb.id=f.branch_id,warehouses w JOIN branches wb ON wb.id=w.branch_id WHERE t.id=$1 AND t.company_id=$2 AND f.id=$3 AND w.id=$4 AND fb.company_id=$2 AND wb.company_id=$2`,
			id, by.CompanyID, in.FromID, in.ToID, in.Leaves, in.Arrives, in.Notes)
		if err != nil {
			return err
		}
		if done.RowsAffected() == 0 {
			return shared.ErrInvalidInput
		}
		if _, err := tx.Exec(ctx, `DELETE FROM transfer_order_lines WHERE transfer_order_id=$1 AND company_id=$2`, id, by.CompanyID); err != nil {
			return err
		}
		if err := in.store(ctx, tx, by.CompanyID, id); err != nil {
			return err
		}
		return s.record(ctx, tx, by, "changed", id, map[string]any{"lines": len(in.Lines)})
	})
}

// change locks a transfer and does something to it, one at a time. seen is the version that the page showed, empty for
// whoever does not say.
func (s *Transfers) change(ctx context.Context, by Actor, id int64, seen string, do func(tx pgx.Tx, t *Transfer) error) error {
	return pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		if err := shared.FirstTime(ctx, tx); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `SELECT 1 FROM transfer_orders WHERE id=$1 AND company_id=$2 FOR UPDATE`, id, by.CompanyID); err != nil {
			return err
		}
		t, err := readTransfer(ctx, tx, by.CompanyID, id)
		if err != nil {
			return err
		}
		if seen != "" && seen != t.Version {
			return ErrTransferMovedOn
		}
		return do(tx, &t)
	})
}

func (s *Transfers) record(ctx context.Context, tx pgx.Tx, by Actor, what string, id int64, meta map[string]any) error {
	return shared.RecordAudit(ctx, tx, shared.AuditLog{CompanyID: by.CompanyID, ActorID: by.UserID, Action: "distribution.transfer_" + what, Entity: "transfer_order", EntityID: strconv.FormatInt(id, 10), Meta: meta})
}

// Approve releases a transfer for dispatch. Nobody approves their own, whatever rights they hold.
func (s *Transfers) Approve(ctx context.Context, by Actor, id int64, seen string) error {
	return s.change(ctx, by, id, seen, func(tx pgx.Tx, t *Transfer) error {
		if t.CreatedBy == by.UserID {
			return ErrOwnTransfer
		}
		if !t.Is(TransferDraft) || len(t.Lines) == 0 {
			return ErrTransferMovedOn
		}
		if _, err := tx.Exec(ctx, `UPDATE transfer_orders SET status='APPROVED',approved_by=$2,approved_at=NOW(),updated_at=NOW() WHERE id=$1 AND company_id=$3`, id, by.UserID, by.CompanyID); err != nil {
			return err
		}
		return s.record(ctx, tx, by, "approved", id, nil)
	})
}

func because(reason string) (string, error) {
	if reason = strings.TrimSpace(reason); reason == "" || len(reason) > 1000 {
		return "", shared.NewValidationError("", "Tuliskan alasannya / Give a reason")
	}
	return reason, nil
}

// Cancel ends a transfer before anything has left.
func (s *Transfers) Cancel(ctx context.Context, by Actor, id int64, seen, reason string) error {
	reason, err := because(reason)
	if err != nil {
		return err
	}
	return s.change(ctx, by, id, seen, func(tx pgx.Tx, t *Transfer) error {
		if !t.Is(TransferDraft, TransferApproved) {
			return ErrTransferMovedOn
		}
		if _, err := tx.Exec(ctx, `UPDATE transfer_orders SET status='CANCELLED',reason=$2,updated_at=NOW() WHERE id=$1 AND company_id=$3`, id, reason, by.CompanyID); err != nil {
			return err
		}
		return s.record(ctx, tx, by, "cancelled", id, map[string]any{"reason": reason, "status_before": t.Status})
	})
}

// Transport is who carries the goods: a vehicle with a driver, a carrier, or nobody from the lists.
type Transport struct{ VehicleID, DriverID, CarrierID *int64 }

func (t Transport) check(ctx context.Context, tx pgx.Tx, company int64) error {
	if (t.VehicleID == nil) != (t.DriverID == nil) {
		return shared.NewValidationError("", "Pilih kendaraan bersama pengemudinya / Choose a vehicle together with its driver")
	}
	if t.VehicleID != nil && t.CarrierID != nil {
		return shared.NewValidationError("", "Pilih kendaraan sendiri atau ekspedisi, tidak keduanya / Choose your own vehicle or a carrier, not both")
	}
	var known bool
	// The same ones that transports offers.
	if err := tx.QueryRow(ctx, `SELECT ($2::bigint IS NULL OR EXISTS (SELECT 1 FROM vehicles WHERE id=$2 AND company_id=$1 AND status IN ('AVAILABLE','IN_USE'))) AND ($3::bigint IS NULL OR EXISTS (SELECT 1 FROM drivers WHERE id=$3 AND company_id=$1 AND status='ACTIVE')) AND ($4::bigint IS NULL OR EXISTS (SELECT 1 FROM carriers WHERE id=$4 AND company_id=$1 AND status='ACTIVE'))`,
		company, t.VehicleID, t.DriverID, t.CarrierID).Scan(&known); err != nil || known {
		return err
	}
	return shared.NewValidationError("", "Kendaraan, pengemudi, atau ekspedisi ini tidak dapat dipakai sekarang / This vehicle, driver or carrier cannot be used now")
}

// Part is how much of a line leaves or arrives. Lot is the one that somebody named when it leaves.
type Part struct {
	Quantity fx.Decimal
	Lot      string
}

// Departure is what leaves, by the id of the line. A line that is not in Parts stays.
type Departure struct {
	Transport Transport
	Arrives   *time.Time
	Parts     map[int64]Part
}

// codes of the movements of a line: of its goods that leave, and of those that come with a receipt.
func leftCode(line int64) string                 { return fmt.Sprintf("TO-%d-OUT", line) }
func arrivedCode(line int64, receipt int) string { return fmt.Sprintf("TO-%d-IN-%d", line, receipt) }

func (t Transfer) movement(line TransferLine, code string, by Actor) inventory.AdjustmentInput {
	// What the ledger gets is one entry for all lines, see PostGoodsInTransit.
	return inventory.AdjustmentInput{Code: code, ProductID: line.ProductID, ActorID: by.UserID, RefModule: inventory.TransferModule, RefID: uuid.NewSHA1(uuid.Nil, fmt.Appendf(nil, "TRANSFER:%d", t.ID)).String(), SkipIntegration: true}
}

func decimal(text string) fx.Decimal { return fx.MustDecimal(cmp.Or(text, "0")) }

// valueOf is what goods of a line are worth. An arrival is worth the difference that it makes to what is still on the way,
// so that nothing is left over when the last part has come, whatever was rounded.
func valueOf(quantity, cost fx.Decimal) fx.Decimal { return quantity.Mul(cost).Round(2) }

// Dispatch takes the goods of an approved transfer out of their warehouse, at what they cost there. Until they arrive
// they are in none.
func (s *Transfers) Dispatch(ctx context.Context, by Actor, id int64, seen string, d Departure) error {
	var moved []inventory.AdjustmentInput
	err := s.change(ctx, by, id, seen, func(tx pgx.Tx, t *Transfer) error {
		if !t.Is(TransferApproved) {
			return ErrTransferMovedOn
		}
		if err := t.has(slices.Collect(maps.Keys(d.Parts))); err != nil {
			return err
		}
		if err := d.Transport.check(ctx, tx, by.CompanyID); err != nil {
			return err
		}
		// Nobody else takes from this stock until the goods are gone, so what is read of it from here on holds.
		var stock []inventory.StockKey
		for _, line := range t.Lines {
			if !d.Parts[line.ID].Quantity.IsZero() {
				stock = append(stock, inventory.StockKey{WarehouseID: t.FromID, ProductID: line.ProductID})
			}
		}
		if err := s.stock.LockStockTx(ctx, tx, stock); err != nil {
			return err
		}
		now, err := readTransfer(ctx, tx, by.CompanyID, id)
		if err != nil {
			return err
		}
		t.Lines = now.Lines
		type named struct {
			product int64
			lot     string
		}
		needs, lots := map[int64]fx.Decimal{}, map[named]fx.Decimal{} // two lines may be of the same product, or lot
		var goods []string
		for _, line := range t.Lines {
			part := d.Parts[line.ID]
			if part.Quantity.IsZero() {
				continue
			}
			if part.Quantity.Cmp(decimal(line.Asked)) > 0 {
				return lineProblem(line, "paling banyak "+line.Asked+" yang disetujui", "only "+line.Asked+" were approved")
			}
			if part.Lot != "" && !line.Batch {
				return lineProblem(line, "produk ini tidak memakai nomor lot", "this product does not use lot numbers")
			}
			needs[line.ProductID] = needs[line.ProductID].Add(part.Quantity)
			if needs[line.ProductID].Cmp(decimal(line.InWarehouse)) > 0 {
				return lineProblem(line, "hanya ada "+line.InWarehouse+" di "+t.From, "there are only "+line.InWarehouse+" in "+t.From)
			}
			if part.Lot != "" {
				lot := named{line.ProductID, part.Lot}
				lots[lot] = lots[lot].Add(part.Quantity)
				if err := s.stock.CheckLotTx(ctx, tx, t.FromID, line.ProductID, part.Lot, lots[lot].Float64()); err != nil {
					return err
				}
			}
			move := t.movement(line, leftCode(line.ID), by)
			move.WarehouseID, move.Destination, move.Qty, move.LotNumber = t.FromID, t.ToID, fx.Decimal{}.Sub(part.Quantity).Float64(), part.Lot
			move.Note = fmt.Sprintf("%s ke / to %s", t.Number, t.To)
			moved, goods = append(moved, move), append(goods, line.SKU+" × "+part.Quantity.String())
		}
		if len(moved) == 0 {
			return shared.NewValidationError("", "Isi jumlah yang dikirim / Enter what leaves")
		}
		// Lines without a lot take what expires first, and must not take what another line names.
		slices.SortStableFunc(moved, func(a, b inventory.AdjustmentInput) int {
			return cmp.Compare(min(len(b.LotNumber), 1), min(len(a.LotNumber), 1))
		})
		entries, err := s.stock.PostAdjustmentsTx(ctx, tx, moved)
		if err != nil {
			return err
		}
		value := fx.Decimal{}
		for _, line := range t.Lines {
			part := d.Parts[line.ID]
			cost := fx.Decimal{}
			if i := slices.IndexFunc(entries, func(e inventory.StockCardEntry) bool { return e.TxCode == leftCode(line.ID) }); i >= 0 {
				cost = fx.Exact(entries[i].UnitCost)
				value = value.Add(valueOf(part.Quantity, cost))
			}
			if _, err := tx.Exec(ctx, `UPDATE transfer_order_lines SET quantity_shipped=$2::text::numeric,unit_cost=$3::text::numeric,lot_number=NULLIF($4,'') WHERE id=$1 AND company_id=$5`, line.ID, part.Quantity.String(), cost.String(), cmp.Or(part.Lot, line.Lot), by.CompanyID); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE transfer_orders SET status='IN_TRANSIT',vehicle_id=$2,driver_id=$3,carrier_id=$4,planned_arrival_date=$5,actual_dispatch_at=NOW(),updated_at=NOW() WHERE id=$1 AND company_id=$6`,
			id, d.Transport.VehicleID, d.Transport.DriverID, d.Transport.CarrierID, d.Arrives, by.CompanyID); err != nil {
			return err
		}
		if err := s.books.PostGoodsInTransit(ctx, tx, inventory.TransitStep{Kind: inventory.GoodsLeft, TransferID: id, Number: t.Number, From: t.FromID, To: t.ToID, Value: value, ActorID: by.UserID}); err != nil {
			return err
		}
		return s.record(ctx, tx, by, "dispatched", id, map[string]any{"goods": goods, "value": value.String()})
	})
	if err == nil {
		s.audit(ctx, moved)
	}
	return err
}

// together reads the transfers among documents that leave at once, and locks the stock that they need. One after the other
// would do it in another order than somebody else who sends the same products.
func (s *Transfers) together(ctx context.Context, tx pgx.Tx, company int64, documents []LoadDocument) (map[int64]Transfer, error) {
	transfers := map[int64]Transfer{}
	var stock []inventory.StockKey
	for _, d := range documents {
		if d.Kind != KindTransfer {
			continue
		}
		t, err := s.Get(ctx, company, d.DocumentID)
		if err != nil {
			return nil, err
		}
		transfers[t.ID] = t
		for _, line := range t.Lines {
			stock = append(stock, inventory.StockKey{WarehouseID: t.FromID, ProductID: line.ProductID})
		}
	}
	return transfers, s.stock.LockStockTx(ctx, tx, stock)
}

// audit records the movements like those of every other module, once they are there to stay.
func (s *Transfers) audit(ctx context.Context, moved []inventory.AdjustmentInput) {
	record := func(ctx context.Context) {
		for _, movement := range moved {
			s.stock.RecordAdjustmentAudit(ctx, movement)
		}
	}
	if s.then != nil {
		*s.then = append(*s.then, record)
		return
	}
	record(ctx)
}

// Receive brings what has arrived into the destination, at the cost at which it left and with its lots. The transfer is
// complete with the last part.
func (s *Transfers) Receive(ctx context.Context, by Actor, id int64, seen string, arrived map[int64]fx.Decimal) error {
	return s.bring(ctx, by, id, seen, arrived, "")
}

// ComeBack brings goods that never got there into the warehouse again that they left. When nothing at all has arrived,
// the transfer is cancelled with the last part; to send the goods again somebody makes another one.
func (s *Transfers) ComeBack(ctx context.Context, by Actor, id int64, seen, reason string, back map[int64]fx.Decimal) error {
	reason, err := because(reason)
	if err != nil {
		return err
	}
	return s.bring(ctx, by, id, seen, back, reason)
}

// bring ends the way of goods. With a reason they come back.
func (s *Transfers) bring(ctx context.Context, by Actor, id int64, seen string, arrived map[int64]fx.Decimal, reason string) error {
	var moved []inventory.AdjustmentInput
	err := s.change(ctx, by, id, seen, func(tx pgx.Tx, t *Transfer) error {
		if !t.Is(TransferInTransit) {
			return ErrTransferMovedOn
		}
		if err := t.has(slices.Collect(maps.Keys(arrived))); err != nil {
			return err
		}
		what, to, note := "received", t.ToID, t.Number+" dari / from "+t.From
		if reason != "" {
			what, to, note = "came_back", t.FromID, t.Number+" kembali / came back"
		}
		receipt := t.Receipts + 1
		value, waiting, received := fx.Decimal{}, false, reason == ""
		var goods []string
		var complete []TransferLine
		for _, line := range t.Lines {
			quantity, rest := arrived[line.ID], decimal(line.OnTheWay)
			left := rest.Sub(quantity)
			if left.Cmp(fx.Decimal{}) < 0 {
				return lineProblem(line, "paling banyak "+line.OnTheWay+" yang masih dalam perjalanan", "at most "+line.OnTheWay+" are still on the way")
			}
			waiting, received = waiting || !left.IsZero(), received || !decimal(line.Received).IsZero()
			if quantity.IsZero() {
				continue
			}
			move := t.movement(line, arrivedCode(line.ID, receipt), by)
			move.WarehouseID, move.Qty, move.CostOf, move.Note = to, quantity.Float64(), leftCode(line.ID), note
			moved, goods = append(moved, move), append(goods, line.SKU+" × "+quantity.String())
			value = value.Add(valueOf(rest, decimal(line.Cost)).Sub(valueOf(left, decimal(line.Cost))))
			// Of pieces that were named only people know which went where, unless all of them are in one place.
			elsewhere := decimal(line.Lost).Add(decimal(line.Back))
			if reason != "" {
				elsewhere = decimal(line.Lost).Add(decimal(line.Received))
			}
			if left.IsZero() && line.Serial && elsewhere.IsZero() {
				complete = append(complete, line)
			}
			if _, err := tx.Exec(ctx, `UPDATE transfer_order_lines SET quantity_received=CASE WHEN $4 THEN quantity_received ELSE COALESCE(quantity_received,0)+$2::text::numeric END,quantity_back=CASE WHEN $4 THEN COALESCE(quantity_back,0)+$2::text::numeric ELSE quantity_back END WHERE id=$1 AND company_id=$3`, line.ID, quantity.String(), by.CompanyID, reason != ""); err != nil {
				return err
			}
		}
		if len(moved) == 0 {
			return shared.NewValidationError("", "Isi jumlah yang tiba / Enter what has arrived")
		}
		if _, err := s.stock.PostAdjustmentsTx(ctx, tx, moved); err != nil {
			return err
		}
		for _, line := range complete {
			if err := s.stock.PiecesArriveTx(ctx, tx, by.CompanyID, line.ProductID, leftCode(line.ID), to); err != nil {
				return err
			}
		}
		status := TransferReceived
		if waiting {
			status = TransferInTransit
		} else if !received {
			status = TransferCancelled
		}
		if _, err := tx.Exec(ctx, `UPDATE transfer_orders SET receipts=$2,status=$3,actual_arrival_at=CASE WHEN $3='RECEIVED' THEN NOW() ELSE actual_arrival_at END,reason=CASE WHEN $5='' THEN reason ELSE $5 END,updated_at=NOW() WHERE id=$1 AND company_id=$4`, id, receipt, status, by.CompanyID, reason); err != nil {
			return err
		}
		if err := s.books.PostGoodsInTransit(ctx, tx, inventory.TransitStep{Kind: inventory.GoodsArrived, TransferID: id, Number: t.Number, Receipt: receipt, From: t.FromID, To: to, Value: value, ActorID: by.UserID}); err != nil {
			return err
		}
		meta := map[string]any{"goods": goods, "value": value.String(), "receipt": receipt, "complete": !waiting}
		if reason != "" {
			meta["reason"] = reason
		}
		return s.record(ctx, tx, by, what, id, meta)
	})
	if err == nil {
		s.audit(ctx, moved)
	}
	return err
}

// Close ends a transfer whose goods did not all arrive. What is missing is a loss.
func (s *Transfers) Close(ctx context.Context, by Actor, id int64, seen, reason string) error {
	reason, err := because(reason)
	if err != nil {
		return err
	}
	return s.change(ctx, by, id, seen, func(tx pgx.Tx, t *Transfer) error {
		if !t.Is(TransferInTransit) {
			return ErrTransferMovedOn
		}
		value := fx.Decimal{}
		var goods []string
		for _, line := range t.Lines {
			rest := decimal(line.OnTheWay)
			if rest.IsZero() {
				continue
			}
			value, goods = value.Add(valueOf(rest, decimal(line.Cost))), append(goods, line.SKU+" × "+line.OnTheWay)
			if _, err := tx.Exec(ctx, `UPDATE transfer_order_lines SET quantity_lost=$2::text::numeric WHERE id=$1 AND company_id=$3`, line.ID, rest.String(), by.CompanyID); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE transfer_orders SET status='RECEIVED',reason=$2,updated_at=NOW() WHERE id=$1 AND company_id=$3`, id, reason, by.CompanyID); err != nil {
			return err
		}
		if err := s.books.PostGoodsInTransit(ctx, tx, inventory.TransitStep{Kind: inventory.GoodsLost, TransferID: id, Number: t.Number, From: t.FromID, To: t.ToID, Value: value, ActorID: by.UserID}); err != nil {
			return err
		}
		return s.record(ctx, tx, by, "closed", id, map[string]any{"missing": goods, "value": value.String(), "reason": reason})
	})
}

func lineProblem(line TransferLine, indonesian, english string) error {
	return shared.NewValidationError("", line.Product+": "+indonesian+" / "+line.Product+": "+english)
}

// TransferMovement is goods of a transfer that left a warehouse or came into one.
type TransferMovement struct {
	At                          time.Time
	In                          bool
	SKU, Product, Warehouse     string
	Quantity, Lots, Cost, Actor string
}

// TransferEntry is an entry in the ledger.
type TransferEntry struct {
	ID     int64
	Number string
	Date   time.Time
	Memo   string
	Amount string
}

// TransferEvent is somebody's step in the life of a transfer.
type TransferEvent struct {
	At          time.Time
	Actor, What string
	Goods       []string
	Reason      string
}

// Movements lists what moved, in the order in which it did.
func (s *Transfers) Movements(ctx context.Context, company int64, t Transfer) ([]TransferMovement, error) {
	var codes []string
	for _, line := range t.Lines {
		codes = append(codes, leftCode(line.ID))
		for receipt := range t.Receipts {
			codes = append(codes, arrivedCode(line.ID, receipt+1))
		}
	}
	rows, err := s.db.Query(ctx, `SELECT x.posted_at,SUM(l.qty)>0,p.sku,p.name,w.name,TRIM_SCALE(ABS(SUM(l.qty)))::text,COALESCE(STRING_AGG(DISTINCT o.lot_number,', '),''),TRIM_SCALE(MAX(l.unit_cost))::text,COALESCE((SELECT COALESCE(NULLIF(u.name,''),u.email) FROM users u WHERE u.id=x.created_by),'')
		FROM inventory_tx x JOIN inventory_tx_lines l ON l.tx_id=x.id JOIN products p ON p.id=l.product_id JOIN warehouses w ON w.id=x.warehouse_id LEFT JOIN inventory_lots o ON o.id=l.lot_id
		WHERE x.company_id=$1 AND x.code=ANY($2) GROUP BY x.id,p.id,w.id ORDER BY x.id`, company, codes)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[TransferMovement])
}

// Entries lists what the ledger got.
func (s *Transfers) Entries(ctx context.Context, company int64, t Transfer) ([]TransferEntry, error) {
	sources := []uuid.UUID{inventory.TransitStep{Kind: inventory.GoodsLeft, TransferID: t.ID}.SourceID(), inventory.TransitStep{Kind: inventory.GoodsLost, TransferID: t.ID}.SourceID()}
	for receipt := range t.Receipts {
		sources = append(sources, inventory.TransitStep{Kind: inventory.GoodsArrived, TransferID: t.ID, Receipt: receipt + 1}.SourceID())
	}
	rows, err := s.db.Query(ctx, `SELECT e.id,e.number::text,e.date,e.memo,(SELECT COALESCE(SUM(l.debit),0) FROM journal_lines l WHERE l.je_id=e.id)::text
		FROM source_links s JOIN journal_entries e ON e.id=s.je_id WHERE s.module=$1 AND s.ref_id=ANY($2) AND e.company_id=$3 ORDER BY e.id`, inventory.TransitModule, sources, company)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[TransferEntry])
}

// History lists who did what.
func (s *Transfers) History(ctx context.Context, company, id int64) ([]TransferEvent, error) {
	rows, err := s.db.Query(ctx, `SELECT a.occurred_at,COALESCE(NULLIF(u.name,''),u.email,''),REPLACE(a.action,'distribution.transfer_',''),ARRAY(SELECT jsonb_array_elements_text(COALESCE(a.meta->'goods',a.meta->'missing','[]'))),COALESCE(a.meta->>'reason','')
		FROM audit_logs a LEFT JOIN users u ON u.id=a.actor_id WHERE a.company_id=$1 AND a.entity='transfer_order' AND a.entity_id=$2::bigint::text ORDER BY a.id`, company, id)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[TransferEvent])
}

// transports lists the carriers, vehicles and drivers that can take goods along.
func (s *Transfers) transports(ctx context.Context, company int64) (carriers, vehicles, drivers []choices.Option, err error) {
	for _, list := range []struct {
		into  *[]choices.Option
		query string
	}{
		{&carriers, `SELECT id,carrier_code,carrier_name FROM carriers WHERE company_id=$1 AND status='ACTIVE' ORDER BY carrier_name,id`},
		{&vehicles, `SELECT id,license_plate,vehicle_type FROM vehicles WHERE company_id=$1 AND status IN ('AVAILABLE','IN_USE') ORDER BY license_plate,id`},
		{&drivers, `SELECT id,driver_code,driver_name FROM drivers WHERE company_id=$1 AND status='ACTIVE' ORDER BY driver_name,id`},
	} {
		rows, err := s.db.Query(ctx, list.query, company)
		if err != nil {
			return nil, nil, nil, err
		}
		if *list.into, err = pgx.CollectRows(rows, pgx.RowToStructByPos[choices.Option]); err != nil {
			return nil, nil, nil, err
		}
	}
	return carriers, vehicles, drivers, nil
}
