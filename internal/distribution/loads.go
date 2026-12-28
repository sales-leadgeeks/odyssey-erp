package distribution

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/inventory"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// How a load stands, as v_loads says. It has arrived when none of its documents is open any more, on whatever page the
// last one was finished; when all goods came back it counts as cancelled.
const (
	LoadPlanned   = "PLANNED"
	LoadInTransit = "IN_TRANSIT"
	LoadDelivered = "DELIVERED"
	LoadCancelled = "CANCELLED"
	// LoadUnfinished was sent by an earlier release that never finished it. It names goods, but no document.
	LoadUnfinished = "DISPATCHED"
)

// What a load carries.
const (
	KindDelivery = "DELIVERY"
	KindTransfer = "TRANSFER"
)

// How a document of a load stands, as v_load_documents says.
const (
	DocumentWaiting = "WAITING"
	DocumentOnWay   = "IN_TRANSIT"
	DocumentArrived = "ARRIVED"
	DocumentBack    = "BACK"
)

var (
	// ErrLoadNotFound is also the answer about a load of another company.
	ErrLoadNotFound = fmt.Errorf("distribution: no such load: %w", shared.ErrNotFound)
	// ErrRuleNotFound is also the answer about a rule of another company.
	ErrRuleNotFound = fmt.Errorf("distribution: no such rule: %w", shared.ErrNotFound)
	// ErrLoadMovedOn refuses a step that comes too early or too late.
	ErrLoadMovedOn = errors.New("distribution: the load has another status")
	// ErrNotYourDocument refuses a step with a document whose own page would refuse it, too.
	ErrNotYourDocument = errors.New("distribution: no right to a document of the load")
)

func init() {
	shared.RegisterUserSafeMessage(ErrLoadMovedOn, "Muatan ini sudah berubah; lihat keadaannya sekarang / This load has moved on; see how it is now")
	shared.RegisterUserSafeMessage(ErrNotYourDocument, "Hak Anda tidak mencakup dokumen ini / Your rights do not cover this document")
}

// Deliveries is what a load does with delivery orders, in its own transaction. The delivery module does the rest.
type Deliveries interface {
	Ship(ctx context.Context, tx pgx.Tx, by Actor, id int64, vehicle, driver, tracking string) error
	Complete(ctx context.Context, tx pgx.Tx, by Actor, id int64, at time.Time) error
	ComeBack(ctx context.Context, tx pgx.Tx, by Actor, id int64, reason string) error
}

// Trips is what a load does with the trips of the company's own vehicles.
type Trips interface {
	// PutOn lets a planned trip carry a load.
	PutOn(ctx context.Context, by Actor, trip int64, load string) error
	// TakeOff takes a load off the trips that have not left.
	TakeOff(ctx context.Context, tx pgx.Tx, by Actor, load int64) error
	// EndShipments ends the shipments of a load of an earlier release.
	EndShipments(ctx context.Context, tx pgx.Tx, by Actor, load int64, arrived bool) error
}

// Loads are delivery orders and transfer orders that leave a warehouse together.
type Loads struct {
	pool       *pgxpool.Pool
	transfers  *Transfers
	deliveries Deliveries
	trips      Trips
}

// NewLoads returns the service.
func NewLoads(pool *pgxpool.Pool, transfers *Transfers, deliveries Deliveries, trips Trips) *Loads {
	return &Loads{pool: pool, transfers: transfers, deliveries: deliveries, trips: trips}
}

// Waiting is a delivery order or a transfer order that a load can carry.
type Waiting struct {
	Kind                     string
	DocumentID               int64
	Number, Status           string
	WarehouseID              int64
	Place                    string // the same for documents that go to the same place
	Party, Address, Goods    string
	Due                      *time.Time
	Quantity, Weight, Volume string
	Unweighed, Unmeasured    int  // products that have no weight or volume
	Picking                  bool // the warehouse has not picked all of it
	OnLoad                   string
	OnTrip                   string // goes with a trip by itself
}

// Label is how a form names it.
func (w Waiting) Label() string { return w.Kind + " " + w.Number }

// loadable are all documents that a load can carry, with what they come to. Its columns are those of Waiting, and the company.
const loadable = `SELECT 'DELIVERY' AS kind,o.id,o.doc_number AS number,o.status::text AS status,o.warehouse_id,'C'||o.customer_id AS place,c.name AS party,CONCAT_WS(', ',NULLIF(c.address_line1,''),NULLIF(c.city,''),NULLIF(c.postal_code,'')) AS address,g.goods,o.delivery_date AS due,g.quantity,g.weight,g.volume,g.unweighed,g.unmeasured,
		EXISTS (SELECT 1 FROM wms_pick_tasks k WHERE k.delivery_order_id=o.id AND k.status IN ('OPEN','PICKING','SHORT')) AS picking,
		COALESCE((SELECT l.load_number FROM load_documents d JOIN loads l ON l.id=d.load_id WHERE d.delivery_order_id=o.id AND d.active),'') AS on_load,
		COALESCE((SELECT t.trip_number FROM trips t JOIN trip_stops p ON p.trip_id=t.id WHERE t.status IN ('PLANNED','IN_PROGRESS') AND (p.delivery_order_id=o.id OR p.shipment_id IN (SELECT s.id FROM shipments s WHERE s.delivery_order_id=o.id)) LIMIT 1),'') AS on_trip,o.company_id
	FROM delivery_orders o JOIN customers c ON c.id=o.customer_id
	CROSS JOIN LATERAL (SELECT COALESCE(STRING_AGG(p.name||' × '||TRIM_SCALE(COALESCE(l.written_qty,l.quantity_to_deliver))||' '||COALESCE(l.written_unit,u.code),', ' ORDER BY l.line_order,l.id),'') AS goods,COALESCE(SUM(l.quantity_to_deliver),0) AS quantity,COALESCE(SUM(l.quantity_to_deliver*p.weight_kg),0) AS weight,COALESCE(SUM(l.quantity_to_deliver*p.volume_cbm),0) AS volume,(COUNT(*) FILTER (WHERE p.weight_kg IS NULL))::int AS unweighed,(COUNT(*) FILTER (WHERE p.volume_cbm IS NULL))::int AS unmeasured FROM delivery_order_lines l JOIN products p ON p.id=l.product_id JOIN units u ON u.id=p.unit_id WHERE l.delivery_order_id=o.id) g
	UNION ALL SELECT 'TRANSFER',o.id,o.transfer_number,o.status,o.from_warehouse_id,'W'||o.to_warehouse_id,w.name,w.address,g.goods,o.planned_dispatch_date,g.quantity,g.weight,g.volume,g.unweighed,g.unmeasured,FALSE,
		COALESCE((SELECT l.load_number FROM load_documents d JOIN loads l ON l.id=d.load_id WHERE d.transfer_order_id=o.id AND d.active),''),
		COALESCE((SELECT t.trip_number FROM trips t JOIN trip_stops p ON p.trip_id=t.id WHERE t.status IN ('PLANNED','IN_PROGRESS') AND (p.transfer_order_id=o.id OR p.shipment_id IN (SELECT s.id FROM shipments s WHERE s.transfer_order_id=o.id)) LIMIT 1),''),o.company_id
	FROM transfer_orders o JOIN warehouses w ON w.id=o.to_warehouse_id
	CROSS JOIN LATERAL (SELECT COALESCE(STRING_AGG(p.name||' × '||TRIM_SCALE(q.moves)||' '||u.code,', ' ORDER BY l.id),'') AS goods,COALESCE(SUM(q.moves),0) AS quantity,COALESCE(SUM(q.moves*p.weight_kg),0) AS weight,COALESCE(SUM(q.moves*p.volume_cbm),0) AS volume,(COUNT(*) FILTER (WHERE p.weight_kg IS NULL))::int AS unweighed,(COUNT(*) FILTER (WHERE p.volume_cbm IS NULL))::int AS unmeasured FROM transfer_order_lines l JOIN products p ON p.id=l.product_id JOIN units u ON u.id=p.unit_id CROSS JOIN LATERAL (SELECT COALESCE(l.quantity_shipped,l.quantity_requested) AS moves) q WHERE l.transfer_order_id=o.id) g`

const waitingColumns = `x.kind,x.id,x.number,x.status,x.warehouse_id,x.place,x.party,x.address,x.goods,x.due,TRIM_SCALE(x.quantity)::text,TRIM_SCALE(x.weight)::text,TRIM_SCALE(x.volume)::text,x.unweighed,x.unmeasured,x.picking,x.on_load,x.on_trip`

// mostWaiting is how many documents a page offers; a search finds the others.
const mostWaiting = 200

// Waiting lists what can leave a warehouse and is on no load, the most urgent first, and says whether there is more.
func (s *Loads) Waiting(ctx context.Context, company, warehouse int64, search string) ([]Waiting, bool, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+waitingColumns+` FROM (`+loadable+`) x WHERE x.company_id=$1 AND x.warehouse_id=$2 AND x.status IN ('CONFIRMED','APPROVED') AND x.on_load='' AND ($3='' OR POSITION(LOWER($3) IN LOWER(CONCAT_WS(' ',x.number,x.party,x.address,x.goods)))>0) ORDER BY x.due NULLS LAST,x.number LIMIT $4`, company, warehouse, strings.TrimSpace(search), mostWaiting+1)
	if err != nil {
		return nil, false, err
	}
	list, err := pgx.CollectRows(rows, pgx.RowToStructByPos[Waiting])
	return list[:min(len(list), mostWaiting)], len(list) > mostWaiting, err
}

// WaitingPlace is a warehouse with how many documents wait there.
type WaitingPlace struct {
	ID    int64
	Name  string
	Count int
}

// Warehouses lists those of a company.
func (s *Loads) Warehouses(ctx context.Context, company int64) ([]WaitingPlace, error) {
	rows, err := s.pool.Query(ctx, `SELECT w.id,w.name,((SELECT COUNT(*) FROM delivery_orders o WHERE o.company_id=$1 AND o.warehouse_id=w.id AND o.status='CONFIRMED' AND NOT EXISTS (SELECT 1 FROM load_documents d WHERE d.delivery_order_id=o.id AND d.active))
			+(SELECT COUNT(*) FROM transfer_orders o WHERE o.company_id=$1 AND o.from_warehouse_id=w.id AND o.status='APPROVED' AND NOT EXISTS (SELECT 1 FROM load_documents d WHERE d.transfer_order_id=o.id AND d.active)))::int
		FROM warehouses w JOIN branches b ON b.id=w.branch_id WHERE b.company_id=$1 ORDER BY w.name,w.id`, company)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[WaitingPlace])
}

// Load is what leaves a warehouse together.
type Load struct {
	ID                         int64
	Number, Status             string
	FromID                     int64
	From                       string
	CarrierID                  int64
	Carrier, Service, Tracking string
	TripID                     int64 // the latest one that was not cancelled
	Trip, TripStatus           string
	VehicleID, DriverID        *int64
	Vehicle, Type, Driver      string
	MaxWeight, MaxVolume       string
	OtherWeight, OtherVolume   string // of what else is on the trip
	Leaves                     *time.Time
	Left, Arrived              *time.Time
	Notes, Reason              string
	Route                      string // how the order of the stops came about
	Creator                    string
	CreatedAt                  time.Time
	Version                    string         // changes with the load; a page sends the one that it showed
	Documents                  []LoadDocument `db:"-"`
}

// Is reports whether the load has one of the statuses.
func (l Load) Is(statuses ...string) bool { return slices.Contains(statuses, l.Status) }

// Riding reports whether the load is on a trip that is not over.
func (l Load) Riding() bool {
	return l.TripID > 0 && l.TripStatus != "COMPLETED"
}

// Carried reports whether somebody takes it along: a carrier, or a trip. One that is over has taken a load that nobody has
// recorded as sent until now, and what did not get there with it needs another.
func (l Load) Carried() bool {
	return l.CarrierID > 0 || l.Riding() || l.TripID > 0 && l.Is(LoadPlanned)
}

// Total is what the load comes to.
func (l Load) Total() (t Total) {
	for _, d := range l.Documents {
		if d.State != DocumentBack && d.State != LoadCancelled {
			t.add(d.Waiting)
		}
	}
	return t
}

func (l Load) carriage() Carriage {
	if !l.Carried() || l.CarrierID > 0 {
		return Carriage{Company: l.Carrier}
	}
	return Carriage{Vehicle: l.Vehicle, Type: l.Type, MaxWeight: l.MaxWeight, MaxVolume: l.MaxVolume, OtherWeight: l.OtherWeight, OtherVolume: l.OtherVolume}
}

// document finds one of the load by its own id.
func (l Load) document(id int64) (LoadDocument, error) {
	if i := slices.IndexFunc(l.Documents, func(d LoadDocument) bool { return d.ID == id }); i >= 0 {
		return l.Documents[i], nil
	}
	return LoadDocument{}, ErrLoadNotFound
}

// LoadDocument is a document on a load.
type LoadDocument struct {
	Waiting
	ID      int64
	State   string
	Stop    int
	Failed  *time.Time
	Reason  string
	Arrived *time.Time
	// Tracking is the number of its own parcels, in the place of that of the load.
	Tracking string
}

// LoadStop is a place where a load goes, with what it brings there.
type LoadStop struct {
	Stop, Rank     int
	Party, Address string
	Documents      []LoadDocument
}

// Sold reports whether the load has deliveries to customers.
func (l Load) Sold() bool {
	return slices.ContainsFunc(l.Documents, func(d LoadDocument) bool { return d.Kind == KindDelivery && d.State != DocumentBack })
}

// Stops lists the places in their order.
func (l Load) Stops() (stops []LoadStop) {
	for _, d := range l.Documents {
		if len(stops) == 0 || stops[len(stops)-1].Stop != d.Stop {
			stops = append(stops, LoadStop{Stop: d.Stop, Rank: len(stops) + 1, Party: d.Party, Address: d.Address})
		}
		last := &stops[len(stops)-1]
		last.Documents = append(last.Documents, d)
	}
	return stops
}

const loadColumns = `SELECT l.id,l.load_number,v.state,l.origin_warehouse_id,w.name,COALESCE(l.carrier_id,0),COALESCE(c.carrier_name,''),COALESCE(l.carrier_service_type,''),l.tracking_number,
		COALESCE(t.id,0),COALESCE(t.trip_number,''),COALESCE(t.status,''),COALESCE(t.vehicle_id,l.vehicle_id),COALESCE(t.driver_id,l.driver_id),COALESCE(e.license_plate,''),COALESCE(e.vehicle_type,''),COALESCE(d.driver_name,''),COALESCE(TRIM_SCALE(e.max_weight_kg)::text,''),COALESCE(TRIM_SCALE(e.max_volume_cbm)::text,''),
		TRIM_SCALE(COALESCE(o.weight,0))::text,TRIM_SCALE(COALESCE(o.volume,0))::text,l.planned_pickup_date,l.actual_dispatch_at,v.arrived_at,COALESCE(l.notes,''),l.reason,l.route_basis,COALESCE((SELECT COALESCE(NULLIF(u.name,''),u.email) FROM users u WHERE u.id=l.created_by),''),l.created_at,EXTRACT(EPOCH FROM l.updated_at)::text
	FROM loads l JOIN v_loads v ON v.id=l.id JOIN warehouses w ON w.id=l.origin_warehouse_id LEFT JOIN carriers c ON c.id=l.carrier_id
	LEFT JOIN LATERAL (SELECT t.id,t.trip_number,t.status,t.vehicle_id,t.driver_id FROM trip_stops p JOIN trips t ON t.id=p.trip_id WHERE p.load_id=l.id AND t.status<>'CANCELLED' ORDER BY t.status='COMPLETED',t.id DESC LIMIT 1) t ON TRUE
	LEFT JOIN vehicles e ON e.id=COALESCE(t.vehicle_id,l.vehicle_id) LEFT JOIN drivers d ON d.id=COALESCE(t.driver_id,l.driver_id)
	LEFT JOIN LATERAL (SELECT SUM(COALESCE(p.weight_kg,q.total_weight_kg,x.total_weight_kg)) AS weight,SUM(COALESCE(q.total_volume_cbm,x.total_volume_cbm)) AS volume FROM trip_stops p LEFT JOIN loads q ON q.id=p.load_id LEFT JOIN shipments x ON x.id=p.shipment_id WHERE p.trip_id=t.id AND p.stop_type<>'PICKUP' AND p.load_id IS DISTINCT FROM l.id) o ON TRUE`

func readLoad(ctx context.Context, db querier, company, id int64) (Load, error) {
	rows, err := db.Query(ctx, loadColumns+` WHERE l.company_id=$1 AND l.id=$2`, company, id)
	if err != nil {
		return Load{}, err
	}
	l, err := pgx.CollectExactlyOneRow(rows, pgx.RowToStructByPos[Load])
	if errors.Is(err, pgx.ErrNoRows) {
		return l, ErrLoadNotFound
	}
	if err != nil {
		return l, err
	}
	rows, err = db.Query(ctx, `SELECT `+waitingColumns+`,d.id,d.state,d.stop,d.failed_at,d.reason,d.arrived_at,t.tracking_number FROM v_load_documents d JOIN load_documents t ON t.id=d.id JOIN (`+loadable+`) x ON x.kind=d.kind AND x.id=d.document_id WHERE d.company_id=$1 AND d.load_id=$2 ORDER BY d.stop,d.id`, company, id)
	if err != nil {
		return l, err
	}
	l.Documents, err = pgx.CollectRows(rows, pgx.RowToStructByPos[LoadDocument])
	return l, err
}

// Get returns a load with its documents.
func (s *Loads) Get(ctx context.Context, company, id int64) (Load, error) {
	return readLoad(ctx, s.pool, company, id)
}

// Findings is what the vehicle and the rules of the warehouse say about a load that would leave now.
func (s *Loads) Findings(ctx context.Context, company int64, l Load) ([]Finding, error) {
	return findingsOf(ctx, s.pool, company, l)
}

func findingsOf(ctx context.Context, db querier, company int64, l Load) ([]Finding, error) {
	rules, err := rulesOf(ctx, db, company, l.FromID)
	return judge(l.Total(), l.carriage(), rules, time.Now()), err
}

// LoadRow is a load in the list.
type LoadRow struct {
	ID                                int64
	Number, Status, From, To, Carries string
	Stops, Failed                     int
	Weight, Transport                 string
	Day                               *time.Time // it left, or should leave
}

const loadsPerPage = 50

// List returns one page of the loads of a company, the open ones first, and says whether there are more.
func (s *Loads) List(ctx context.Context, company int64, status, search string, page int) ([]LoadRow, bool, error) {
	rows, err := s.pool.Query(ctx, `SELECT * FROM (
			SELECT l.id,l.load_number AS number,v.state,w.name AS place,COALESCE(NULLIF(g.places,''),h.name,l.destination_city,'') AS destination,COALESCE(NULLIF(g.numbers,''),'') AS carries,COALESCE(g.stops,0)::int,v.failed,COALESCE(TRIM_SCALE(l.total_weight_kg)::text,''),
				COALESCE(c.carrier_name,t.name,'') AS transport,COALESCE((l.actual_dispatch_at AT TIME ZONE 'Asia/Jakarta')::date,l.planned_pickup_date)
			FROM loads l JOIN v_loads v ON v.id=l.id JOIN warehouses w ON w.id=l.origin_warehouse_id LEFT JOIN warehouses h ON h.id=l.destination_warehouse_id LEFT JOIN carriers c ON c.id=l.carrier_id
			LEFT JOIN LATERAL (SELECT t.trip_number||' · '||e.license_plate AS name FROM trip_stops p JOIN trips t ON t.id=p.trip_id JOIN vehicles e ON e.id=t.vehicle_id WHERE p.load_id=l.id AND t.status<>'CANCELLED' ORDER BY t.status='COMPLETED',t.id DESC LIMIT 1) t ON TRUE
			LEFT JOIN LATERAL (SELECT STRING_AGG(DISTINCT x.party,', ') AS places,STRING_AGG(x.number,', ' ORDER BY d.stop,d.id) AS numbers,COUNT(DISTINCT d.stop) AS stops FROM v_load_documents d
				JOIN LATERAL (SELECT o.doc_number AS number,c.name AS party FROM delivery_orders o JOIN customers c ON c.id=o.customer_id WHERE d.kind='DELIVERY' AND o.id=d.document_id UNION ALL SELECT o.transfer_number,w.name FROM transfer_orders o JOIN warehouses w ON w.id=o.to_warehouse_id WHERE d.kind='TRANSFER' AND o.id=d.document_id) x ON TRUE WHERE d.load_id=l.id) g ON TRUE
			WHERE l.company_id=$1) x
		WHERE ($2='' OR x.state=$2 OR $2='FAILED' AND x.failed>0) AND ($3='' OR POSITION(LOWER($3) IN LOWER(CONCAT_WS(' ',x.number,x.place,x.destination,x.carries,x.transport)))>0)
		ORDER BY x.state IN ('DELIVERED','CANCELLED'),x.failed=0,x.id DESC LIMIT $4 OFFSET $5`, company, status, strings.TrimSpace(search), loadsPerPage+1, (page-1)*loadsPerPage)
	if err != nil {
		return nil, false, err
	}
	list, err := pgx.CollectRows(rows, pgx.RowToStructByPos[LoadRow])
	return list[:min(len(list), loadsPerPage)], len(list) > loadsPerPage, err
}

// Unfinished counts the loads that an earlier release sent and never finished.
func (s *Loads) Unfinished(ctx context.Context, company int64) (count int, err error) {
	err = s.pool.QueryRow(ctx, `SELECT COUNT(*) FROM v_loads WHERE company_id=$1 AND state='DISPATCHED'`, company).Scan(&count)
	return count, err
}

// OldItem is goods on a load of an earlier release. A shipment of it can belong to an order. Then the goods move with that
// order: those of a delivery left the books when it was confirmed.
type OldItem struct {
	ID, ProductID           int64
	SKU, Product, Quantity  string
	Shipment, ShipmentState string
	Kind                    string // of the order: DELIVERY, TRANSFER or PURCHASE
	OrderID                 int64
	Order                   string
}

func oldItems(ctx context.Context, db querier, company, load int64) ([]OldItem, error) {
	rows, err := db.Query(ctx, `SELECT i.id,i.product_id,p.sku,p.name,TRIM_SCALE(i.quantity)::text,COALESCE(x.shipment_number,''),COALESCE(x.status,''),
			CASE WHEN o.id IS NOT NULL THEN 'DELIVERY' WHEN t.id IS NOT NULL THEN 'TRANSFER' WHEN b.id IS NOT NULL THEN 'PURCHASE' ELSE '' END,COALESCE(o.id,t.id,b.id,0),COALESCE(o.doc_number,t.transfer_number,b.number,'')
		FROM load_items i JOIN products p ON p.id=i.product_id LEFT JOIN shipments x ON x.id=i.shipment_id LEFT JOIN delivery_orders o ON o.id=x.delivery_order_id LEFT JOIN transfer_orders t ON t.id=x.transfer_order_id LEFT JOIN pos b ON b.id=x.po_id
		WHERE i.company_id=$1 AND i.load_id=$2 ORDER BY i.id`, company, load)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[OldItem])
}

// OldItems lists the goods of a load of an earlier release.
func (s *Loads) OldItems(ctx context.Context, company, load int64) ([]OldItem, error) {
	return oldItems(ctx, s.pool, company, load)
}

// problem says which document hinders.
func problem(number, indonesian, english string) error {
	return shared.NewValidationError("", number+": "+indonesian+" / "+number+": "+english)
}

// documentError is what a step of a document answered to its load.
type documentError struct {
	number string
	err    error
}

func (e *documentError) Error() string { return e.number + ": " + e.err.Error() }
func (e *documentError) Unwrap() error { return e.err }

// message puts the number before both languages.
func (e *documentError) message() string {
	indonesian, english, both := strings.Cut(refusal(e.err), " / ")
	if !both {
		return e.number + ": " + indonesian
	}
	return e.number + ": " + indonesian + " / " + e.number + ": " + english
}

// change does something to a load in one of the statuses, one at a time. What waits for a lock in another order would wait
// for ever, so everybody locks the trip first, then the load, then its documents and then the stock. do returns what the
// history says.
func (s *Loads) change(ctx context.Context, by Actor, id int64, seen, action string, statuses []string, do func(ctx context.Context, tx pgx.Tx, l *Load) (map[string]any, error)) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := shared.FirstTime(ctx, tx); err != nil {
			return err
		}
		ctx := shared.PartOfOnce(ctx)
		var trip int64
		err := tx.QueryRow(ctx, `SELECT t.id FROM trips t JOIN trip_stops p ON p.trip_id=t.id WHERE t.company_id=$1 AND p.load_id=$2 AND t.status IN ('PLANNED','IN_PROGRESS') LIMIT 1 FOR NO KEY UPDATE OF t`, by.CompanyID, id).Scan(&trip)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if _, err := tx.Exec(ctx, `SELECT 1 FROM loads WHERE company_id=$1 AND id=$2 FOR NO KEY UPDATE`, by.CompanyID, id); err != nil {
			return err
		}
		l, err := readLoad(ctx, tx, by.CompanyID, id)
		if err != nil {
			return err
		}
		if moved := l.Riding() && l.TripID != trip; moved || !l.Is(statuses...) || seen != "" && seen != l.Version {
			return ErrLoadMovedOn
		}
		meta, err := do(ctx, tx, &l)
		if err != nil {
			return err
		}
		return s.record(ctx, tx, by, id, action, meta)
	})
}

// record writes down what somebody did with a load, and what it weighs now, which its trip has to know.
func (s *Loads) record(ctx context.Context, tx pgx.Tx, by Actor, id int64, action string, meta map[string]any) error {
	if _, err := tx.Exec(ctx, `UPDATE loads l SET updated_at=clock_timestamp(),total_weight_kg=CASE WHEN g.documents=0 THEN l.total_weight_kg ELSE NULLIF(g.weight,0) END,total_volume_cbm=CASE WHEN g.documents=0 THEN l.total_volume_cbm ELSE NULLIF(g.volume,0) END
		FROM (SELECT COUNT(*) AS documents,SUM(x.weight) FILTER (WHERE d.state NOT IN ('BACK','CANCELLED')) AS weight,SUM(x.volume) FILTER (WHERE d.state NOT IN ('BACK','CANCELLED')) AS volume FROM v_load_documents d JOIN (`+loadable+`) x ON x.kind=d.kind AND x.id=d.document_id WHERE d.company_id=$1 AND d.load_id=$2) g WHERE l.company_id=$1 AND l.id=$2`, by.CompanyID, id); err != nil {
		return err
	}
	return shared.RecordAudit(ctx, tx, shared.AuditLog{CompanyID: by.CompanyID, ActorID: by.UserID, Action: "distribution.load_" + action, Entity: "load", EntityID: strconv.FormatInt(id, 10), Meta: meta})
}

// LoadDraft is what somebody puts together. Documents are labels of Waiting.
type LoadDraft struct {
	WarehouseID int64
	Leaves      *time.Time
	Notes       string
	Documents   []string
}

// Create makes a load of documents that wait in one warehouse.
func (s *Loads) Create(ctx context.Context, by Actor, in LoadDraft) (id int64, err error) {
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := shared.FirstTime(ctx, tx); err != nil {
			return err
		}
		number, err := shared.NextDocumentNumber(ctx, tx, shared.LoadNumbers, by.CompanyID, time.Now())
		if err != nil {
			return err
		}
		err = tx.QueryRow(ctx, `INSERT INTO loads(company_id,load_number,status,origin_warehouse_id,planned_pickup_date,notes,created_by) SELECT $1,$2,'PLANNED',w.id,$4,NULLIF($5,''),$6 FROM warehouses w JOIN branches b ON b.id=w.branch_id AND b.company_id=$1 WHERE w.id=$3 RETURNING id`,
			by.CompanyID, number, in.WarehouseID, in.Leaves, in.Notes, by.UserID).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			return shared.ErrInvalidInput
		}
		if err != nil {
			return err
		}
		if err := s.add(ctx, tx, by, Load{ID: id, FromID: in.WarehouseID}, in.Documents); err != nil {
			return err
		}
		return s.record(ctx, tx, by, id, "created", map[string]any{"goods": numbersOf(in.Documents)})
	})
	return id, err
}

// numbersOf takes the kinds off labels.
func numbersOf(labels []string) []string {
	numbers := make([]string, len(labels))
	for i, label := range labels {
		_, numbers[i], _ = strings.Cut(label, " ")
	}
	return numbers
}

// Add puts more documents on a load that has not left.
func (s *Loads) Add(ctx context.Context, by Actor, id int64, documents []string) error {
	return s.change(ctx, by, id, "", "loaded", []string{LoadPlanned}, func(ctx context.Context, tx pgx.Tx, l *Load) (map[string]any, error) {
		return map[string]any{"goods": numbersOf(documents)}, s.add(ctx, tx, by, *l, documents)
	})
}

func (s *Loads) add(ctx context.Context, tx pgx.Tx, by Actor, l Load, documents []string) error {
	if len(documents) == 0 {
		return shared.NewValidationError("", "Pilih paling sedikit satu pengiriman atau transfer / Choose at least one delivery or transfer")
	}
	numbers := map[string][]string{}
	for _, label := range documents {
		kind, number, _ := strings.Cut(label, " ")
		numbers[kind] = append(numbers[kind], number)
	}
	if len(numbers[KindDelivery])+len(numbers[KindTransfer]) != len(documents) {
		return shared.ErrInvalidInput
	}
	// Somebody else may put them on another load or a trip at this moment.
	if _, err := tx.Exec(ctx, `SELECT 1 FROM delivery_orders WHERE company_id=$1 AND doc_number=ANY($2) ORDER BY id FOR NO KEY UPDATE`, by.CompanyID, numbers[KindDelivery]); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `SELECT 1 FROM transfer_orders WHERE company_id=$1 AND transfer_number=ANY($2) ORDER BY id FOR NO KEY UPDATE`, by.CompanyID, numbers[KindTransfer]); err != nil {
		return err
	}
	rows, err := tx.Query(ctx, `SELECT `+waitingColumns+` FROM (`+loadable+`) x WHERE x.company_id=$1 AND (x.kind='DELIVERY' AND x.number=ANY($2) OR x.kind='TRANSFER' AND x.number=ANY($3))`, by.CompanyID, numbers[KindDelivery], numbers[KindTransfer])
	if err != nil {
		return err
	}
	found, err := pgx.CollectRows(rows, pgx.RowToStructByPos[Waiting])
	if err != nil {
		return err
	}
	for _, label := range documents { // in the order in which the page showed them
		i := slices.IndexFunc(found, func(w Waiting) bool { return w.Label() == label })
		if i < 0 {
			return shared.ErrInvalidInput
		}
		w := found[i]
		switch {
		case w.OnLoad != "":
			return problem(w.Number, "sudah ada di muatan "+w.OnLoad, "is on load "+w.OnLoad+" already")
		case w.Status != "CONFIRMED" && w.Status != TransferApproved:
			return problem(w.Number, "tidak menunggu pengiriman lagi", "does not wait to be sent any more")
		case w.WarehouseID != l.FromID:
			return problem(w.Number, "berada di gudang lain", "is in another warehouse")
		case w.OnTrip != "":
			return problem(w.Number, "ikut perjalanan "+w.OnTrip+" sendiri; hapus dulu dari sana", "goes with trip "+w.OnTrip+" by itself; take it off there first")
		}
		if _, err := tx.Exec(ctx, `INSERT INTO load_documents(company_id,load_id,delivery_order_id,transfer_order_id,stop) SELECT $1,$2,CASE WHEN $3='DELIVERY' THEN $4::bigint END,CASE WHEN $3='TRANSFER' THEN $4::bigint END,
				COALESCE((SELECT MIN(d.stop) FROM load_documents d LEFT JOIN delivery_orders o ON o.id=d.delivery_order_id LEFT JOIN transfer_orders t ON t.id=d.transfer_order_id WHERE d.load_id=$2 AND d.company_id=$1 AND $5=COALESCE('C'||o.customer_id,'W'||t.to_warehouse_id)),
					(SELECT COALESCE(MAX(d.stop),0)+1 FROM load_documents d WHERE d.load_id=$2 AND d.company_id=$1))`, by.CompanyID, l.ID, w.Kind, w.DocumentID, w.Place); err != nil {
			return err
		}
	}
	// New stops are at the end, wherever they are.
	_, err = tx.Exec(ctx, `UPDATE loads SET route_basis='' WHERE id=$1 AND company_id=$2`, l.ID, by.CompanyID)
	return err
}

// Remove takes a document off a load that has not left.
func (s *Loads) Remove(ctx context.Context, by Actor, id, document int64) error {
	return s.change(ctx, by, id, "", "unloaded", []string{LoadPlanned}, func(ctx context.Context, tx pgx.Tx, l *Load) (map[string]any, error) {
		d, err := l.document(document)
		if err != nil {
			return nil, err
		}
		if err := notBooked(ctx, tx, by.CompanyID, id, d.ID, false); err != nil {
			return nil, err
		}
		_, err = tx.Exec(ctx, `DELETE FROM load_documents WHERE id=$1 AND load_id=$2 AND company_id=$3`, d.ID, id, by.CompanyID)
		return map[string]any{"goods": []string{d.Number}}, err
	})
}

// Earlier lets a load go to the place of a document before the one that comes before it now.
func (s *Loads) Earlier(ctx context.Context, by Actor, id, document int64) error {
	return s.change(ctx, by, id, "", "reordered", []string{LoadPlanned}, func(ctx context.Context, tx pgx.Tx, l *Load) (map[string]any, error) {
		d, err := l.document(document)
		if err != nil {
			return nil, err
		}
		stops := l.Stops()
		i := slices.IndexFunc(stops, func(s LoadStop) bool { return s.Stop == d.Stop })
		if i > 0 {
			stops[i-1], stops[i] = stops[i], stops[i-1]
		}
		return map[string]any{"goods": []string{d.Party}}, renumber(ctx, tx, by.CompanyID, stops, RouteByHand)
	})
}

// renumber gives the places their order from now on. basis says how it came about.
func renumber(ctx context.Context, tx pgx.Tx, company int64, stops []LoadStop, basis string) error {
	for i, stop := range stops {
		for _, d := range stop.Documents {
			if _, err := tx.Exec(ctx, `UPDATE load_documents SET stop=$3 WHERE id=$1 AND company_id=$2`, d.ID, company, i+1); err != nil {
				return err
			}
		}
	}
	_, err := tx.Exec(ctx, `UPDATE loads SET route_basis=$3 WHERE company_id=$1 AND id=(SELECT d.load_id FROM load_documents d WHERE d.id=$2)`, company, stops[0].Documents[0].ID, basis)
	return err
}

// Handed says which carrier takes a load along, with what service and under what number. Carrier 0 is none.
type Handed struct {
	CarrierID         int64
	Service, Tracking string
}

// CarrierServices are the services of carriers.
func CarrierServices() []string { return []string{"STANDARD", "EXPRESS", "OVERNIGHT", "ECONOMY"} }

// HandOver gives a load to a carrier, or takes it back from one before it has left.
func (s *Loads) HandOver(ctx context.Context, by Actor, id int64, seen string, to Handed) error {
	if to.Service != "" && !slices.Contains(CarrierServices(), to.Service) {
		return shared.ErrInvalidInput
	}
	return s.change(ctx, by, id, seen, "handed_over", []string{LoadPlanned, LoadInTransit}, func(ctx context.Context, tx pgx.Tx, l *Load) (map[string]any, error) {
		if to.CarrierID != l.CarrierID {
			if err := notBooked(ctx, tx, by.CompanyID, id, 0, false); err != nil {
				return nil, err
			}
		}
		if to.CarrierID == 0 {
			if !l.Is(LoadPlanned) {
				return nil, shared.NewValidationError("", "Pilih ekspedisi / Choose a carrier")
			}
			_, err := tx.Exec(ctx, `UPDATE loads SET carrier_id=NULL,carrier_service_type=NULL,tracking_number='' WHERE id=$1 AND company_id=$2`, id, by.CompanyID)
			return nil, err
		}
		if l.Riding() {
			return nil, shared.NewValidationError("", fmt.Sprintf("Muatan ini ikut perjalanan %s; hapus dulu dari sana / This load goes with trip %s; take it off there first", l.Trip, l.Trip))
		}
		var name string
		err := tx.QueryRow(ctx, `UPDATE loads l SET carrier_id=c.id,carrier_service_type=NULLIF($4,''),tracking_number=$5,vehicle_id=NULL,driver_id=NULL FROM carriers c WHERE l.id=$1 AND l.company_id=$2 AND c.id=$3 AND c.company_id=$2 AND c.status='ACTIVE' RETURNING c.carrier_name`, id, by.CompanyID, to.CarrierID, to.Service, to.Tracking).Scan(&name)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, shared.NewValidationError("", "Ekspedisi ini tidak dapat dipakai sekarang / This carrier cannot be used now")
		}
		return map[string]any{"goods": []string{name}}, err
	})
}

// PutOnTrip lets a trip of an own vehicle that has not left carry a load.
func (s *Loads) PutOnTrip(ctx context.Context, by Actor, id, trip int64) error {
	l, err := s.Get(ctx, by.CompanyID, id)
	if err != nil {
		return err
	}
	if trip <= 0 {
		return shared.NewValidationError("", "Pilih perjalanan / Choose a trip")
	}
	return s.trips.PutOn(ctx, by, trip, l.Number)
}

// PlannedTrips lists the trips that have not left, for a form.
func (s *Loads) PlannedTrips(ctx context.Context, company int64) ([]PlannedTrip, error) {
	rows, err := s.pool.Query(ctx, `SELECT t.id,t.trip_number,v.license_plate,v.vehicle_type,d.driver_name,t.planned_start_at,COALESCE(TRIM_SCALE(v.max_weight_kg)::text,''),COALESCE(TRIM_SCALE(v.max_volume_cbm)::text,''),
			TRIM_SCALE(COALESCE((SELECT SUM(COALESCE(p.weight_kg,l.total_weight_kg,x.total_weight_kg)) FROM trip_stops p LEFT JOIN loads l ON l.id=p.load_id LEFT JOIN shipments x ON x.id=p.shipment_id WHERE p.trip_id=t.id AND p.stop_type<>'PICKUP'),0))::text
		FROM trips t JOIN vehicles v ON v.id=t.vehicle_id JOIN drivers d ON d.id=t.driver_id WHERE t.company_id=$1 AND t.status='PLANNED' ORDER BY t.planned_start_at NULLS LAST,t.id`, company)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[PlannedTrip])
}

// PlannedTrip is a trip that can take a load along.
type PlannedTrip struct {
	ID                            int64
	Number, Vehicle, Type, Driver string
	Leaves                        *time.Time
	MaxWeight, MaxVolume, Weight  string // Weight is that of what it carries already
}

// Dispatch sends a load off: every delivery order ships and every transfer goes into transit with all that was approved, or
// nothing happens and the answer names what hinders. kinds are those of documents that the person may send.
func (s *Loads) Dispatch(ctx context.Context, by Actor, id int64, seen string, kinds []string) error {
	var committed func(context.Context)
	err := s.change(ctx, by, id, seen, "dispatched", []string{LoadPlanned}, func(ctx context.Context, tx pgx.Tx, l *Load) (map[string]any, error) {
		if err := lockDocuments(ctx, tx, by.CompanyID, l); err != nil {
			return nil, err
		}
		transfers, after := s.transfers.In(tx)
		committed = after
		findings, err := findingsOf(ctx, tx, by.CompanyID, *l)
		if err != nil {
			return nil, err
		}
		if err := l.ready(findings, kinds); err != nil {
			return nil, err
		}
		if err := notBooked(ctx, tx, by.CompanyID, id, 0, true); err != nil {
			return nil, err
		}
		orders, err := transfers.together(ctx, tx, by.CompanyID, l.Documents)
		if err != nil {
			return nil, err
		}
		transport := Transport{VehicleID: l.VehicleID, DriverID: l.DriverID}
		if l.CarrierID > 0 {
			transport = Transport{CarrierID: &l.CarrierID}
		}
		var goods []string
		for _, d := range l.Documents {
			goods = append(goods, d.Number)
			if d.Kind == KindDelivery {
				err = s.deliveries.Ship(ctx, tx, by, d.DocumentID, l.Vehicle, l.Driver, cmp.Or(d.Tracking, l.Tracking))
			} else {
				t := orders[d.DocumentID]
				err = transfers.Dispatch(ctx, by, d.DocumentID, "", Departure{Transport: transport, Arrives: t.Arrives, Parts: t.all()})
			}
			if err != nil {
				return nil, &documentError{d.Number, err}
			}
		}
		_, err = tx.Exec(ctx, `UPDATE loads SET status='IN_TRANSIT',actual_dispatch_at=NOW(),vehicle_id=$3,driver_id=$4 WHERE id=$1 AND company_id=$2`, id, by.CompanyID, transport.VehicleID, transport.DriverID)
		return map[string]any{"goods": goods}, err
	})
	if err == nil {
		committed(ctx)
	}
	return err
}

// ready refuses a load that cannot leave, and says why.
func (l Load) ready(findings []Finding, kinds []string) error {
	if len(l.Documents) == 0 {
		return shared.NewValidationError("", "Muatan ini masih kosong / There is nothing on this load yet")
	}
	if !l.Carried() {
		return shared.NewValidationError("", "Pilih dulu perjalanan atau ekspedisinya / Choose its trip or its carrier first")
	}
	for _, d := range l.Documents {
		if !slices.Contains(kinds, d.Kind) {
			return &documentError{d.Number, ErrNotYourDocument}
		}
		if d.State != DocumentWaiting {
			return problem(d.Number, "tidak menunggu pengiriman lagi; hapus dari muatan ini", "does not wait to be sent any more; take it off this load")
		}
	}
	for _, f := range findings {
		if !f.Holds() {
			continue
		}
		indonesian, english, _ := strings.Cut(f.Text, " / ")
		if f.Rule == "" {
			return shared.NewValidationError("", f.Text)
		}
		return shared.NewValidationError("", fmt.Sprintf("Aturan %q: %s / Rule %q: %s", f.Rule, indonesian, f.Rule, english))
	}
	return nil
}

// lockDocuments keeps others from changing the documents of a load, and reads them again.
func lockDocuments(ctx context.Context, tx pgx.Tx, company int64, l *Load) error {
	ids := map[string][]int64{}
	for _, d := range l.Documents {
		ids[d.Kind] = append(ids[d.Kind], d.DocumentID)
	}
	if _, err := tx.Exec(ctx, `SELECT 1 FROM delivery_orders WHERE company_id=$1 AND id=ANY($2) ORDER BY id FOR NO KEY UPDATE`, company, ids[KindDelivery]); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `SELECT 1 FROM transfer_orders WHERE company_id=$1 AND id=ANY($2) ORDER BY id FOR NO KEY UPDATE`, company, ids[KindTransfer]); err != nil {
		return err
	}
	now, err := readLoad(ctx, tx, company, l.ID)
	l.Documents = now.Documents
	return err
}

// Arrive says that a document has got to its place: a delivery is complete at a time, and a transfer is received with all
// that is still on its way. kinds are those of documents for which the person may say so. A transfer of which something is
// missing is received on its own page.
func (s *Loads) Arrive(ctx context.Context, by Actor, id, document int64, at time.Time, kinds []string) error {
	var committed func(context.Context)
	err := s.change(ctx, by, id, "", "arrived", []string{LoadInTransit}, func(ctx context.Context, tx pgx.Tx, l *Load) (map[string]any, error) {
		d, err := l.onWay(document, kinds)
		if err != nil {
			return nil, err
		}
		if l.Left != nil && at.Before(*l.Left) {
			return nil, shared.NewValidationError("", "Waktu itu sebelum muatan berangkat / That is before the load left")
		}
		transfers, after := s.transfers.In(tx)
		committed = after
		if d.Kind == KindDelivery {
			err = s.deliveries.Complete(ctx, tx, by, d.DocumentID, at)
		} else {
			var t Transfer
			if t, err = transfers.Get(ctx, by.CompanyID, d.DocumentID); err == nil {
				err = transfers.Receive(ctx, by, d.DocumentID, "", t.rest())
			}
		}
		if err != nil {
			return nil, &documentError{d.Number, err}
		}
		_, err = tx.Exec(ctx, `UPDATE load_documents SET failed_at=NULL,reason='' WHERE id=$1 AND company_id=$2`, d.ID, by.CompanyID)
		return map[string]any{"goods": []string{d.Number}}, err
	})
	if err == nil {
		committed(ctx)
	}
	return err
}

// onWay finds a document of the load that has left and has not arrived.
func (l Load) onWay(document int64, kinds []string) (LoadDocument, error) {
	d, err := l.document(document)
	switch {
	case err != nil:
		return d, err
	case d.State != DocumentOnWay:
		return d, ErrLoadMovedOn
	case !slices.Contains(kinds, d.Kind):
		return d, &documentError{d.Number, ErrNotYourDocument}
	}
	return d, nil
}

// Fail says that a document did not get to its place. Either somebody tries again later, with the goods still on their way,
// or the goods came back: then the delivery waits for another load, and the transfer is over.
func (s *Loads) Fail(ctx context.Context, by Actor, id, document int64, reason string, back bool, kinds []string) error {
	reason, err := because(reason)
	if err != nil {
		return err
	}
	action := map[bool]string{false: "failed", true: "came_back"}[back]
	var committed func(context.Context)
	err = s.change(ctx, by, id, "", action, []string{LoadInTransit}, func(ctx context.Context, tx pgx.Tx, l *Load) (map[string]any, error) {
		d, err := l.onWay(document, kinds)
		if err != nil {
			return nil, err
		}
		transfers, after := s.transfers.In(tx)
		committed = after
		if back && d.Kind == KindDelivery {
			err = s.deliveries.ComeBack(ctx, tx, by, d.DocumentID, reason)
		} else if back {
			var t Transfer
			if t, err = transfers.Get(ctx, by.CompanyID, d.DocumentID); err == nil {
				err = transfers.ComeBack(ctx, by, d.DocumentID, "", reason, t.rest())
			}
		}
		if err != nil {
			return nil, &documentError{d.Number, err}
		}
		_, err = tx.Exec(ctx, `UPDATE load_documents SET failed_at=NOW(),reason=$3,active=NOT $4::boolean OR transfer_order_id IS NOT NULL WHERE id=$1 AND company_id=$2`, d.ID, by.CompanyID, reason, back)
		return map[string]any{"goods": []string{d.Number}, "reason": reason}, err
	})
	if err == nil {
		committed(ctx)
	}
	return err
}

// Cancel ends a load before anything has left. Its documents wait for another one.
func (s *Loads) Cancel(ctx context.Context, by Actor, id int64, seen, reason string) error {
	reason, err := because(reason)
	if err != nil {
		return err
	}
	return s.change(ctx, by, id, seen, "cancelled", []string{LoadPlanned}, func(ctx context.Context, tx pgx.Tx, l *Load) (map[string]any, error) {
		if err := notBooked(ctx, tx, by.CompanyID, id, 0, false); err != nil {
			return nil, err
		}
		if err := s.trips.TakeOff(ctx, tx, by, id); err != nil {
			return nil, err
		}
		if err := s.trips.EndShipments(ctx, tx, by, id, false); err != nil {
			return nil, err
		}
		if _, err := tx.Exec(ctx, `UPDATE load_documents SET active=FALSE WHERE load_id=$1 AND company_id=$2`, id, by.CompanyID); err != nil {
			return nil, err
		}
		_, err := tx.Exec(ctx, `UPDATE loads SET status='CANCELLED',reason=$3 WHERE id=$1 AND company_id=$2`, id, by.CompanyID, reason)
		return map[string]any{"reason": reason}, err
	})
}

// Finish ends a load that an earlier release sent and never finished. That release took the goods out of the stock when the
// load was delivered, so this does, but for goods of an order. Those for an own warehouse go there. If they never left, the
// stock stays as it is.
func (s *Loads) Finish(ctx context.Context, by Actor, id int64, seen string, arrived bool, reason string) error {
	if !arrived {
		var err error
		if reason, err = because(reason); err != nil {
			return err
		}
	}
	var moved []inventory.AdjustmentInput
	action := map[bool]string{true: "finished", false: "cancelled"}[arrived]
	err := s.change(ctx, by, id, seen, action, []string{LoadUnfinished}, func(ctx context.Context, tx pgx.Tx, l *Load) (map[string]any, error) {
		status, goods := LoadCancelled, []string(nil)
		if arrived {
			status = LoadDelivered
			var err error
			if moved, goods, err = s.moveOld(ctx, tx, by, l); err != nil {
				return nil, err
			}
		}
		if err := s.trips.EndShipments(ctx, tx, by, id, arrived); err != nil {
			return nil, err
		}
		_, err := tx.Exec(ctx, `UPDATE loads SET status=$3,reason=$4,actual_delivery_at=CASE WHEN $3='DELIVERED' THEN NOW() END WHERE id=$1 AND company_id=$2`, id, by.CompanyID, status, reason)
		return map[string]any{"goods": goods, "reason": reason}, err
	})
	if err == nil {
		s.transfers.audit(ctx, moved)
	}
	return err
}

func (s *Loads) moveOld(ctx context.Context, tx pgx.Tx, by Actor, l *Load) (moved []inventory.AdjustmentInput, goods []string, err error) {
	items, err := oldItems(ctx, tx, by.CompanyID, l.ID)
	if err != nil {
		return nil, nil, err
	}
	var to int64
	if err := tx.QueryRow(ctx, `SELECT COALESCE(destination_warehouse_id,0) FROM loads WHERE id=$1 AND company_id=$2`, l.ID, by.CompanyID).Scan(&to); err != nil {
		return nil, nil, err
	}
	ordered := false
	for _, item := range items {
		if item.ShipmentState == "CANCELLED" {
			continue // these goods stayed
		}
		if item.OrderID > 0 {
			ordered = true
			continue
		}
		goods = append(goods, item.SKU+" × "+item.Quantity)
		code, quantity := fmt.Sprintf("DIST-LOAD-%d-ITEM-%d", l.ID, item.ID), decimal(item.Quantity)
		moved = append(moved, inventory.AdjustmentInput{Code: code, WarehouseID: l.FromID, ProductID: item.ProductID, Qty: fx.Decimal{}.Sub(quantity).Float64(), Note: l.Number, ActorID: by.UserID, RefModule: "DISTRIBUTION", RefID: strconv.FormatInt(l.ID, 10)})
		if to > 0 && to != l.FromID {
			if _, _, err := s.transfers.stock.PostTransferTx(ctx, tx, inventory.TransferInput{Code: code, ProductID: item.ProductID, Qty: quantity.Float64(), SrcWarehouse: l.FromID, DstWarehouse: to, Note: l.Number, ActorID: by.UserID, RefModule: "DISTRIBUTION", RefID: strconv.FormatInt(l.ID, 10)}); err != nil {
				return nil, nil, &documentError{item.Product, err}
			}
		}
	}
	if len(moved) == 0 && ordered {
		return nil, nil, nil
	}
	if len(moved) == 0 {
		return nil, nil, shared.NewValidationError("", "Tidak ada barang di muatan ini; pilih bahwa ia tidak pernah berangkat / There are no goods on this load; say that it never left")
	}
	if to > 0 && to != l.FromID {
		return moved, goods, nil
	}
	_, err = s.transfers.stock.PostAdjustmentsTx(ctx, tx, moved)
	return moved, goods, err
}

// notBooked refuses a step while a carrier has been asked to carry something of the load, or one document of it. unanswered
// counts only what the carrier has not answered yet.
func notBooked(ctx context.Context, tx pgx.Tx, company, load, document int64, unanswered bool) error {
	var reference string
	err := tx.QueryRow(ctx, `SELECT b.reference FROM carrier_bookings b JOIN carrier_booking_documents d ON d.booking_id=b.id WHERE b.company_id=$1 AND b.load_id=$2 AND d.open AND ($3=0 OR d.load_document_id=$3) AND (NOT $4 OR b.state<>'BOOKED') ORDER BY b.id LIMIT 1`, company, load, document, unanswered).Scan(&reference)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return nil
	case err != nil:
		return err
	case unanswered:
		return problem(reference, "ekspedisi belum menjawab pemesanan ini; tunggu, atau katakan di bawah apa yang diketahui tentangnya", "the carrier has not answered this booking yet; wait, or say below what is known of it")
	}
	return problem(reference, "batalkan dulu pemesanan ini pada ekspedisi", "cancel this booking with the carrier first")
}

// LoadFreight is a freight charge for a load, or for a transfer that it carries.
type LoadFreight struct {
	ID                               int64
	Number, Status, Amount, Currency string
}

// Freight lists them.
func (s *Loads) Freight(ctx context.Context, company, id int64) ([]LoadFreight, error) {
	rows, err := s.pool.Query(ctx, `SELECT c.id,c.number,CASE c.status WHEN 'POSTED' THEN 'SETTLED' ELSE c.status END,ROUND(c.freight_total,2)::text,c.currency FROM freight_charges c
		WHERE c.company_id=$1 AND (c.load_id=$2 OR EXISTS (SELECT 1 FROM freight_charge_goods y JOIN load_documents d ON d.transfer_order_id=y.transfer_order_id AND d.active WHERE y.charge_id=c.id AND d.load_id=$2)) ORDER BY c.id`, company, id)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[LoadFreight])
}

// History lists who did what.
func (s *Loads) History(ctx context.Context, company, id int64) ([]TransferEvent, error) {
	rows, err := s.pool.Query(ctx, `SELECT a.occurred_at,COALESCE(NULLIF(u.name,''),u.email,''),REPLACE(a.action,'distribution.load_',''),ARRAY(SELECT jsonb_array_elements_text(COALESCE(NULLIF(a.meta->'goods','null'),'[]'))),COALESCE(a.meta->>'reason','')
		FROM audit_logs a LEFT JOIN users u ON u.id=a.actor_id WHERE a.company_id=$1 AND a.entity='load' AND a.entity_id=$2::bigint::text ORDER BY a.id`, company, id)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[TransferEvent])
}
