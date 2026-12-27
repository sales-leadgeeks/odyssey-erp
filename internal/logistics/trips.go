package logistics

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// A trip is a vehicle of the company with its driver on the road. It says what it carries, when it left and came back, and
// what it cost. It moves no stock: the delivery, the transfer or the load does that on its own page.

// The life of a trip.
const (
	TripPlanned   = "PLANNED"
	TripOnTheRoad = "IN_PROGRESS"
	TripCompleted = "COMPLETED"
	TripCancelled = "CANCELLED"
	// LateTrips asks Trips for those that should have left or come back already.
	LateTrips = "LATE"
)

// CostKinds are what money is spent on during a trip.
var CostKinds = []string{"FUEL", "TOLL", "PARKING", "FERRY", "DRIVER", "REPAIR", "OTHER"}

var errTripMovedOn = shared.NewValidationError("", "Perjalanan ini sudah berubah; lihat keadaannya sekarang / This trip has moved on; see how it is now")

// Trip is a trip.
type Trip struct {
	ID                 int64
	Number, Status     string
	VehicleID          int64
	Vehicle            string
	MaxWeight          string // of the vehicle in kg, empty when nobody has said
	DriverID           int64
	Driver             string
	FromID             int64
	From               string
	Leaves, Returns    *time.Time // as planned
	Left, Back         *time.Time
	Distance, Fuel     string
	Notes, Reason      string
	Creator            string
	Late               bool
	Cargo              string // the numbers of its documents
	Stops              int
	Weight, Cost       string // of what it carries, and what was spent
	Heavy              bool   // it carries more than the vehicle may
	Version            string // changes with the trip; a page sends the one that it showed
	VehicleOK, DriveOK bool   // both can leave now
}

// Is reports whether the trip has one of the statuses.
func (t Trip) Is(statuses ...string) bool { return slices.Contains(statuses, t.Status) }

const trips = `SELECT t.id,t.trip_number,t.status,t.vehicle_id,v.license_plate,COALESCE(TRIM_SCALE(v.max_weight_kg)::text,''),t.driver_id,d.driver_name,COALESCE(t.origin_warehouse_id,0),COALESCE(w.name,''),t.planned_start_at,t.planned_end_at,t.actual_start_at,t.actual_end_at,
		COALESCE(TRIM_SCALE(t.total_distance_km)::text,''),COALESCE(TRIM_SCALE(t.fuel_used_liters)::text,''),COALESCE(t.notes,''),t.reason,COALESCE((SELECT COALESCE(NULLIF(u.name,''),u.email) FROM users u WHERE u.id=t.created_by),''),
		COALESCE(CASE t.status WHEN 'PLANNED' THEN t.planned_start_at<NOW() WHEN 'IN_PROGRESS' THEN t.planned_end_at<NOW() END,FALSE),
		COALESCE(s.numbers,''),COALESCE(s.stops,0)::int,TRIM_SCALE(COALESCE(s.weight,0))::text,COALESCE((SELECT SUM(c.amount) FROM trip_costs c WHERE c.trip_id=t.id),0)::text,COALESCE(s.weight>v.max_weight_kg,FALSE),EXTRACT(EPOCH FROM t.updated_at)::text,v.status='AVAILABLE',d.status='ACTIVE'
	FROM trips t JOIN vehicles v ON v.id=t.vehicle_id JOIN drivers d ON d.id=t.driver_id LEFT JOIN warehouses w ON w.id=t.origin_warehouse_id
	LEFT JOIN LATERAL (SELECT COUNT(*) AS stops,STRING_AGG(DISTINCT NULLIF(x.number,''),', ' ORDER BY NULLIF(x.number,'')) AS numbers,SUM(x.weight) FILTER (WHERE x.stop_type<>'PICKUP') AS weight FROM (` + stops + ` WHERE p.trip_id=t.id) x) s ON TRUE
	WHERE t.company_id=$1`

// Stop is where a trip goes, with what it brings there or fetches.
type Stop struct {
	ID                   int64
	Sequence             int
	Type                 string // PICKUP, DELIVERY or TRANSFER
	Place, Contact       string
	Due, Arrived         *time.Time
	Kind, Number, Status string // of the document
	DocumentID           int64
	Weight               string
	Waiting              bool // the goods are still in the warehouse, says the document
	Notes                string
}

// Where a stop has no address of its own, that of its document counts, and so does the weight.
const stops = `SELECT p.id,p.stop_sequence,p.stop_type,COALESCE(NULLIF(CONCAT_WS(', ',NULLIF(p.location_address,''),NULLIF(p.location_city,'')),''),h.name,m.name,NULLIF(CONCAT_WS(', ',NULLIF(c.name,''),NULLIF(c.address_line1,''),NULLIF(c.city,'')),''),
			NULLIF(CONCAT_WS(', ',COALESCE(q.name,g.name),NULLIF(COALESCE(x.destination_address,l.destination_address),''),NULLIF(COALESCE(x.destination_city,l.destination_city),'')),''),'') AS place,
		CONCAT_WS(' · ',NULLIF(p.contact_name,''),NULLIF(p.contact_phone,'')) AS contact,p.planned_arrival_at,p.actual_arrival_at,
		CASE WHEN p.delivery_order_id IS NOT NULL THEN 'DELIVERY' WHEN p.transfer_order_id IS NOT NULL THEN 'TRANSFER' WHEN p.load_id IS NOT NULL THEN 'LOAD' WHEN p.shipment_id IS NOT NULL THEN 'SHIPMENT' ELSE '' END AS kind,
		COALESCE(o.doc_number,f.transfer_number,l.load_number,x.shipment_number,'') AS number,COALESCE(o.status::text,f.status,vl.state,x.status,'') AS status,COALESCE(p.delivery_order_id,p.transfer_order_id,p.load_id,p.shipment_id,0) AS document_id,
		COALESCE(p.weight_kg,l.total_weight_kg,x.total_weight_kg) AS weight,COALESCE(o.status::text IN ('DRAFT','CONFIRMED') OR f.status IN ('DRAFT','APPROVED') OR vl.state='PLANNED' OR x.status IN ('DRAFT','CONFIRMED'),FALSE) AS waiting,COALESCE(p.notes,'') AS notes
	FROM trip_stops p LEFT JOIN warehouses h ON h.id=p.warehouse_id
		LEFT JOIN delivery_orders o ON o.id=p.delivery_order_id LEFT JOIN customers c ON c.id=o.customer_id
		LEFT JOIN transfer_orders f ON f.id=p.transfer_order_id LEFT JOIN warehouses m ON m.id=f.to_warehouse_id
		LEFT JOIN loads l ON l.id=p.load_id LEFT JOIN v_loads vl ON vl.id=l.id LEFT JOIN warehouses g ON g.id=l.destination_warehouse_id
		LEFT JOIN shipments x ON x.id=p.shipment_id LEFT JOIN warehouses q ON q.id=x.destination_warehouse_id`

// Trips lists them: those that wait for something first, then the latest.
func (s *Transport) Trips(ctx context.Context, company int64, f Filter) ([]Trip, bool, error) {
	return cut(many[Trip](ctx, s.pool, `SELECT * FROM (`+trips+`) t(id,number,status,vehicle_id,plate,max_weight,driver_id,driver,from_id,origin,leaves,returns,away,back,distance,fuel,notes,reason,creator,late,cargo,stops,weight,cost,heavy,version,vehicle_ok,driver_ok)
		WHERE ($2='' OR t.status=$2 OR $2='LATE' AND t.late) AND ($3='' OR POSITION(LOWER($3) IN LOWER(t.number||' '||t.plate||' '||t.driver||' '||t.cargo||' '||t.origin))>0)
		ORDER BY t.status IN ('COMPLETED','CANCELLED'),t.late DESC,t.id DESC LIMIT $4 OFFSET $5`, f.args(company)...))
}

// Trip returns one of them.
func (s *Transport) Trip(ctx context.Context, company, id int64) (Trip, error) {
	return one[Trip](ctx, s.pool, trips+` AND t.id=$2`, company, id)
}

// TripsWith lists the latest trips of a vehicle, or of a driver.
func (s *Transport) TripsWith(ctx context.Context, company, vehicle, driver int64) ([]Trip, error) {
	return many[Trip](ctx, s.pool, trips+` AND (t.vehicle_id=$2 OR t.driver_id=$3) ORDER BY t.id DESC LIMIT 20`, company, vehicle, driver)
}

// Stops lists where a trip goes.
func (s *Transport) Stops(ctx context.Context, company, trip int64) ([]Stop, error) {
	return many[Stop](ctx, s.pool, `SELECT id,stop_sequence,stop_type,place,contact,planned_arrival_at,actual_arrival_at,kind,number,status,document_id,COALESCE(TRIM_SCALE(weight)::text,''),waiting,notes FROM (`+stops+` WHERE p.company_id=$1 AND p.trip_id=$2) x ORDER BY stop_sequence,id`, company, trip)
}

// Document is something that a trip can carry, or an order of a shipment.
type Document struct {
	Kind                string
	ID                  int64
	Number, Status      string
	Party, City, Weight string
}

// Label is how a form names it.
func (d Document) Label() string { return d.Kind + " " + d.Number }

// carried are the goods on trips of company $1 that are planned or on the road, however a stop names them: a shipment is on
// a trip when its order is, or a load that it is part of.
const carried = `aboard AS (SELECT p.id,p.trip_id,p.stop_type='PICKUP' AS fetched,p.delivery_order_id,p.transfer_order_id,p.load_id,p.shipment_id,t.trip_number FROM trips t JOIN trip_stops p ON p.trip_id=t.id WHERE t.company_id=$1 AND t.status IN ('PLANNED','IN_PROGRESS')),
	carried(stop,trip,fetched,trip_number,kind,id) AS (
		SELECT id,trip_id,fetched,trip_number,'DELIVERY',delivery_order_id FROM aboard WHERE delivery_order_id IS NOT NULL
		UNION ALL SELECT id,trip_id,fetched,trip_number,'TRANSFER',transfer_order_id FROM aboard WHERE transfer_order_id IS NOT NULL
		UNION ALL SELECT id,trip_id,fetched,trip_number,'LOAD',load_id FROM aboard WHERE load_id IS NOT NULL
		UNION ALL SELECT id,trip_id,fetched,trip_number,'SHIPMENT',shipment_id FROM aboard WHERE shipment_id IS NOT NULL
		UNION ALL SELECT a.id,a.trip_id,a.fetched,a.trip_number,'SHIPMENT',s.id FROM aboard a JOIN shipments s ON s.company_id=$1 AND s.delivery_order_id=a.delivery_order_id AND s.status<>'CANCELLED'
		UNION ALL SELECT a.id,a.trip_id,a.fetched,a.trip_number,'SHIPMENT',s.id FROM aboard a JOIN shipments s ON s.company_id=$1 AND s.transfer_order_id=a.transfer_order_id AND s.status<>'CANCELLED'
		UNION ALL SELECT DISTINCT a.id,a.trip_id,a.fetched,a.trip_number,'SHIPMENT',i.shipment_id FROM aboard a JOIN load_items i ON i.load_id=a.load_id JOIN shipments s ON s.id=i.shipment_id AND s.status<>'CANCELLED')`

// sameGoods compares a document o with what is carried: by itself, and by the shipments that it stands for.
const sameGoods = `(k.kind=o.kind AND k.id=o.id OR k.kind='SHIPMENT' AND CASE o.kind WHEN 'DELIVERY' THEN EXISTS (SELECT 1 FROM shipments s WHERE s.id=k.id AND s.delivery_order_id=o.id)
	WHEN 'TRANSFER' THEN EXISTS (SELECT 1 FROM shipments s WHERE s.id=k.id AND s.transfer_order_id=o.id) WHEN 'LOAD' THEN EXISTS (SELECT 1 FROM load_items i WHERE i.shipment_id=k.id AND i.load_id=o.id) ELSE FALSE END)`

// Cargo lists what waits for a trip: goods that are to be delivered or moved, and are on no other trip. What is on a load
// goes with that.
func (s *Transport) Cargo(ctx context.Context, company int64) ([]Document, error) {
	return many[Document](ctx, s.pool, `WITH `+carried+` SELECT o.kind,o.id,o.number,o.status,o.party,o.city,COALESCE(TRIM_SCALE(o.weight)::text,'') FROM (
			SELECT 'DELIVERY' AS kind,d.id,d.doc_number AS number,d.status::text AS status,c.name AS party,COALESCE(c.city,'') AS city,NULL::numeric AS weight FROM delivery_orders d JOIN customers c ON c.id=d.customer_id WHERE d.company_id=$1 AND d.status IN ('CONFIRMED','IN_TRANSIT')
			UNION ALL SELECT 'TRANSFER',t.id,t.transfer_number,t.status,w.name,'',NULL FROM transfer_orders t JOIN warehouses w ON w.id=t.to_warehouse_id WHERE t.company_id=$1 AND t.status IN ('APPROVED','IN_TRANSIT') AND t.carrier_id IS NULL
			UNION ALL SELECT 'LOAD',l.id,l.load_number,v.state,COALESCE(w.name,(SELECT STRING_AGG(DISTINCT COALESCE(m.name,n.name),', ') FROM load_documents d LEFT JOIN delivery_orders o ON o.id=d.delivery_order_id LEFT JOIN customers m ON m.id=o.customer_id LEFT JOIN transfer_orders q ON q.id=d.transfer_order_id LEFT JOIN warehouses n ON n.id=q.to_warehouse_id WHERE d.load_id=l.id AND d.active),''),COALESCE(l.destination_city,''),l.total_weight_kg FROM loads l JOIN v_loads v ON v.id=l.id LEFT JOIN warehouses w ON w.id=l.destination_warehouse_id WHERE l.company_id=$1 AND v.state IN ('PLANNED','DISPATCHED','IN_TRANSIT') AND l.carrier_id IS NULL
			UNION ALL SELECT 'SHIPMENT',x.id,x.shipment_number,x.status,COALESCE(w.name,''),COALESCE(x.destination_city,''),x.total_weight_kg FROM shipments x LEFT JOIN warehouses w ON w.id=x.destination_warehouse_id WHERE x.company_id=$1 AND x.status IN ('CONFIRMED','DISPATCHED','IN_TRANSIT') AND x.carrier_id IS NULL AND NOT EXISTS (SELECT 1 FROM load_items i WHERE i.shipment_id=x.id)) o
		WHERE NOT EXISTS (SELECT 1 FROM carried k WHERE `+sameGoods+`) AND NOT EXISTS (SELECT 1 FROM load_documents d WHERE d.active AND (o.kind='DELIVERY' AND d.delivery_order_id=o.id OR o.kind='TRANSFER' AND d.transfer_order_id=o.id))
		ORDER BY o.kind,o.number DESC`, company)
}

// TripCost is money that was spent on a trip, in the base currency of the company.
type TripCost struct {
	ID         int64
	Kind       string
	Amount     string
	Day        time.Time
	Note, Name string
	ChargeID   int64 // the freight charge that it is part of
	Charge     string
}

// Costs lists what was spent on a trip.
func (s *Transport) Costs(ctx context.Context, company, trip int64) ([]TripCost, error) {
	return many[TripCost](ctx, s.pool, `SELECT c.id,c.kind,c.amount::text,c.spent_on,c.note,COALESCE(NULLIF(u.name,''),u.email),COALESCE(f.id,0),COALESCE(f.number,'') FROM trip_costs c JOIN users u ON u.id=c.created_by LEFT JOIN freight_charges f ON f.id=c.freight_charge_id WHERE c.company_id=$1 AND c.trip_id=$2 ORDER BY c.spent_on,c.id`, company, trip)
}

// Event is somebody's step in the life of a trip.
type Event struct {
	At                  time.Time
	Actor, What, Detail string
}

// History lists who did what.
func (s *Transport) History(ctx context.Context, company, trip int64) ([]Event, error) {
	return many[Event](ctx, s.pool, `SELECT a.occurred_at,COALESCE(NULLIF(u.name,''),u.email,''),REPLACE(a.action,'logistics.trip_',''),COALESCE(a.meta->>'about','') FROM audit_logs a LEFT JOIN users u ON u.id=a.actor_id WHERE a.company_id=$1 AND a.entity='trip' AND a.entity_id=$2::bigint::text ORDER BY a.id`, company, trip)
}

// TripPlan is what somebody plans.
type TripPlan struct {
	Number                      string // empty for the next one
	VehicleID, DriverID, FromID int64
	Leaves, Returns             *time.Time
	Notes                       string
}

// check refuses a plan that cannot come true. trip is the one that it changes, 0 for a new one.
func (p TripPlan) check(ctx context.Context, tx pgx.Tx, company, trip int64) error {
	switch {
	case p.VehicleID <= 0 || p.DriverID <= 0:
		return missing("Pilih kendaraan dan pengemudi", "Choose a vehicle and a driver")
	case p.Leaves != nil && p.Returns != nil && p.Returns.Before(*p.Leaves):
		return missing("Kendaraan tidak dapat kembali sebelum berangkat", "The vehicle cannot be back before it leaves")
	}
	var vehicle, driver bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM vehicles WHERE id=$1 AND company_id=$3 AND status<>'RETIRED'),EXISTS (SELECT 1 FROM drivers WHERE id=$2 AND company_id=$3 AND status IN ('ACTIVE','ON_LEAVE'))`, p.VehicleID, p.DriverID, company).Scan(&vehicle, &driver); err != nil {
		return err
	}
	if !vehicle || !driver {
		return missing("Kendaraan atau pengemudi ini tidak dapat dipakai lagi", "This vehicle or driver is not in use any more")
	}
	if p.Leaves != nil && p.Returns != nil {
		// Whoever plans with the same vehicle or driver at this moment comes after this plan, or before it.
		if _, err := tx.Exec(ctx, `SELECT 1 FROM vehicles WHERE id=$1 AND company_id=$2 FOR UPDATE`, p.VehicleID, company); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `SELECT 1 FROM drivers WHERE id=$1 AND company_id=$2 FOR UPDATE`, p.DriverID, company); err != nil {
			return err
		}
		var other string
		if err := tx.QueryRow(ctx, `SELECT COALESCE(MIN(trip_number),'') FROM trips WHERE company_id=$1 AND id<>$2 AND status IN ('PLANNED','IN_PROGRESS') AND (vehicle_id=$3 OR driver_id=$4) AND COALESCE(actual_start_at,planned_start_at)<$6 AND planned_end_at>$5`, company, trip, p.VehicleID, p.DriverID, p.Leaves, p.Returns).Scan(&other); err != nil {
			return err
		}
		if other != "" {
			return missing("Pada waktu itu kendaraan atau pengemudinya direncanakan untuk "+other, "At that time the vehicle or the driver is planned for "+other)
		}
	}
	return ownWarehouse(ctx, tx, company, p.FromID)
}

// PlanTrip writes a trip down.
func (s *Transport) PlanTrip(ctx context.Context, by Actor, p TripPlan) (int64, error) {
	return s.save(ctx, by, "trip", "planned", nil, func(tx pgx.Tx) (int64, error) {
		if err := p.check(ctx, tx, by.CompanyID, 0); err != nil {
			return 0, err
		}
		if p.Number == "" {
			var err error
			if p.Number, err = shared.NextDocumentNumber(ctx, tx, shared.TripNumbers, by.CompanyID, time.Now()); err != nil {
				return 0, err
			}
		}
		return written(ctx, tx, 0, `INSERT INTO trips(company_id,trip_number,vehicle_id,driver_id,fleet_id,origin_warehouse_id,planned_start_at,planned_end_at,notes,created_by) SELECT $1,$2,v.id,$4,v.fleet_id,$5,$6,$7,NULLIF($8,''),$9 FROM vehicles v WHERE v.id=$3 AND v.company_id=$1 RETURNING id`,
			by.CompanyID, p.Number, p.VehicleID, p.DriverID, optional(p.FromID), p.Leaves, p.Returns, p.Notes, by.UserID)
	})
}

// ReplanTrip changes a trip that has not left.
func (s *Transport) ReplanTrip(ctx context.Context, by Actor, id int64, p TripPlan) error {
	_, err := s.save(ctx, by, "trip", "replanned", nil, func(tx pgx.Tx) (int64, error) {
		if _, err := s.locked(ctx, tx, by, id, "", TripPlanned); err != nil {
			return id, err
		}
		if err := p.check(ctx, tx, by.CompanyID, id); err != nil {
			return id, err
		}
		return written(ctx, tx, id, `UPDATE trips t SET vehicle_id=v.id,fleet_id=v.fleet_id,driver_id=$4,origin_warehouse_id=$5,planned_start_at=$6,planned_end_at=$7,notes=NULLIF($8,''),updated_at=NOW() FROM vehicles v WHERE t.id=$1 AND t.company_id=$2 AND v.id=$3 AND v.company_id=$2 RETURNING t.id`,
			id, by.CompanyID, p.VehicleID, p.DriverID, optional(p.FromID), p.Leaves, p.Returns, p.Notes)
	})
	return err
}

// locked waits for others who change a trip and returns it, if it has one of the statuses. seen is the version that the
// page showed, empty for whoever does not say.
func (s *Transport) locked(ctx context.Context, tx pgx.Tx, by Actor, id int64, seen string, statuses ...string) (Trip, error) {
	if _, err := tx.Exec(ctx, `SELECT 1 FROM trips WHERE id=$1 AND company_id=$2 FOR UPDATE`, id, by.CompanyID); err != nil {
		return Trip{}, err
	}
	t, err := one[Trip](ctx, tx, trips+` AND t.id=$2`, by.CompanyID, id)
	if err == nil && (!t.Is(statuses...) || seen != "" && seen != t.Version) {
		err = errTripMovedOn
	}
	return t, err
}

// change does something to a trip in one of the statuses, one at a time. do returns what the history says about it.
func (s *Transport) change(ctx context.Context, by Actor, id int64, seen, action string, statuses []string, do func(tx pgx.Tx, t Trip) (string, error)) error {
	meta := map[string]any{}
	_, err := s.save(ctx, by, "trip", action, meta, func(tx pgx.Tx) (int64, error) {
		t, err := s.locked(ctx, tx, by, id, seen, statuses...)
		if err != nil {
			return id, err
		}
		about, err := do(tx, t)
		if err != nil {
			return id, err
		}
		meta["about"] = about
		return written(ctx, tx, id, `UPDATE trips SET updated_at=clock_timestamp() WHERE id=$1 AND company_id=$2 RETURNING id`, id, by.CompanyID)
	})
	return err
}

// NewStop is a place to go to. Document is the kind and number of what is brought there; without one it is a place alone.
type NewStop struct {
	Document       string
	Pickup         bool
	Address, City  string
	Contact, Phone string
	Due            *time.Time
	Weight         string
	Notes          string
}

// AddStop puts a stop at the end of a trip that has not left. A document is on one trip at a time.
func (s *Transport) AddStop(ctx context.Context, by Actor, id int64, stop NewStop) error {
	if stop.Document == "" && stop.Address == "" && stop.City == "" {
		return missing("Pilih yang dibawa, atau tulis alamatnya", "Choose what it carries, or enter an address")
	}
	return s.change(ctx, by, id, "", "stop_added", []string{TripPlanned}, func(tx pgx.Tx, _ Trip) (string, error) {
		kind, number, _ := strings.Cut(stop.Document, " ")
		document, about := int64(0), strings.Trim(stop.Address+", "+stop.City, ", ")
		if stop.Document != "" {
			var err error
			if document, err = s.free(ctx, tx, by.CompanyID, kind, number); err != nil {
				return "", err
			}
			about = number
		}
		what := "DELIVERY"
		if stop.Pickup {
			what = "PICKUP"
		} else if kind == TransferOrder {
			what = "TRANSFER"
		}
		_, err := tx.Exec(ctx, `INSERT INTO trip_stops(company_id,trip_id,stop_sequence,stop_type,delivery_order_id,transfer_order_id,load_id,shipment_id,location_address,location_city,contact_name,contact_phone,planned_arrival_at,weight_kg,notes)
			SELECT $1,$2,COALESCE((SELECT MAX(stop_sequence) FROM trip_stops WHERE trip_id=$2 AND company_id=$1),0)+1,$3,CASE WHEN $4='DELIVERY' THEN $5::bigint END,CASE WHEN $4='TRANSFER' THEN $5::bigint END,CASE WHEN $4='LOAD' THEN $5::bigint END,CASE WHEN $4='SHIPMENT' THEN $5::bigint END,
				NULLIF($6,''),NULLIF($7,''),NULLIF($8,''),NULLIF($9,''),$10,NULLIF($11,'')::numeric,NULLIF($12,'')`,
			by.CompanyID, id, what, kind, document, stop.Address, stop.City, stop.Contact, stop.Phone, stop.Due, stop.Weight, stop.Notes)
		return about, err
	})
}

// free finds a document that a trip can carry, and keeps others from taking it at the same moment. Its lock leaves the key
// alone: sending a load looks at the orders of its shipments while it holds those, for which this may wait.
func (s *Transport) free(ctx context.Context, tx pgx.Tx, company int64, kind, number string) (id int64, err error) {
	statement, ok := map[string]string{
		DeliveryOrder: `SELECT id FROM delivery_orders WHERE company_id=$1 AND doc_number=$2 AND status IN ('CONFIRMED','IN_TRANSIT') FOR NO KEY UPDATE`,
		TransferOrder: `SELECT id FROM transfer_orders WHERE company_id=$1 AND transfer_number=$2 AND status IN ('APPROVED','IN_TRANSIT') AND carrier_id IS NULL FOR NO KEY UPDATE`,
		"LOAD":        `SELECT id FROM loads l WHERE company_id=$1 AND load_number=$2 AND (SELECT state FROM v_loads v WHERE v.id=l.id) IN ('PLANNED','DISPATCHED','IN_TRANSIT') AND carrier_id IS NULL FOR NO KEY UPDATE`,
		"SHIPMENT":    `SELECT id FROM shipments WHERE company_id=$1 AND shipment_number=$2 AND status IN ('CONFIRMED','DISPATCHED','IN_TRANSIT') AND carrier_id IS NULL FOR NO KEY UPDATE`,
	}[kind]
	if !ok {
		return 0, shared.ErrInvalidInput
	}
	err = tx.QueryRow(ctx, statement, company, number).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, missing(number+" tidak menunggu kendaraan perusahaan", number+" does not wait for a vehicle of the company")
	}
	if err != nil {
		return 0, err
	}
	var load string
	err = tx.QueryRow(ctx, `SELECT l.load_number FROM load_documents d JOIN loads l ON l.id=d.load_id WHERE d.company_id=$1 AND d.active AND ($2::text='DELIVERY' AND d.delivery_order_id=$3 OR $2='TRANSFER' AND d.transfer_order_id=$3)`, company, kind, id).Scan(&load)
	if err == nil {
		return 0, missing(number+" ada di muatan "+load+"; pilih muatan itu", number+" is on load "+load+"; choose that load")
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return 0, err
	}
	// Two documents for the same goods have a shipment in common, so whoever takes either of them waits here.
	if _, err := tx.Exec(ctx, `SELECT 1 FROM shipments s WHERE s.company_id=$1 AND ($2::text='DELIVERY' AND s.delivery_order_id=$3 OR $2='TRANSFER' AND s.transfer_order_id=$3 OR $2='LOAD' AND s.id IN (SELECT i.shipment_id FROM load_items i WHERE i.load_id=$3)) ORDER BY s.id FOR UPDATE`, company, kind, id); err != nil {
		return 0, err
	}
	var other string
	err = tx.QueryRow(ctx, `WITH `+carried+` SELECT k.trip_number FROM carried k,(SELECT $2::text AS kind,$3::bigint AS id) o WHERE `+sameGoods+` LIMIT 1`, company, kind, id).Scan(&other)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return id, nil
	case err == nil:
		err = missing(number+" sudah ikut perjalanan "+other, number+" is on trip "+other+" already")
	}
	return 0, err
}

// RemoveStop takes a stop off a trip that has not left.
func (s *Transport) RemoveStop(ctx context.Context, by Actor, id, stop int64) error {
	return s.change(ctx, by, id, "", "stop_removed", []string{TripPlanned}, func(tx pgx.Tx, _ Trip) (string, error) {
		about, err := s.about(ctx, tx, by, id, stop)
		if err == nil {
			_, err = tx.Exec(ctx, `DELETE FROM trip_stops WHERE id=$1 AND trip_id=$2 AND company_id=$3`, stop, id, by.CompanyID)
		}
		return about, err
	})
}

// TakeOffLoad takes a load that will not leave off the trips that have not left either.
func (s *Transport) TakeOffLoad(ctx context.Context, tx pgx.Tx, by Actor, load int64) error {
	rows, err := tx.Query(ctx, `DELETE FROM trip_stops p USING trips t,loads l WHERE t.id=p.trip_id AND t.status='PLANNED' AND l.id=p.load_id AND p.company_id=$1 AND p.load_id=$2 RETURNING t.id,l.load_number`, by.CompanyID, load)
	if err != nil {
		return err
	}
	var trip int64
	var number string
	left := map[int64]string{}
	if _, err := pgx.ForEachRow(rows, []any{&trip, &number}, func() error { left[trip] = number; return nil }); err != nil {
		return err
	}
	for trip, number := range left {
		if _, err := tx.Exec(ctx, `UPDATE trips SET updated_at=clock_timestamp() WHERE id=$1 AND company_id=$2`, trip, by.CompanyID); err != nil {
			return err
		}
		if err := shared.RecordAudit(ctx, tx, shared.AuditLog{CompanyID: by.CompanyID, ActorID: by.UserID, Action: "logistics.trip_stop_removed", Entity: "trip", EntityID: strconv.FormatInt(trip, 10), Meta: map[string]any{"about": number}}); err != nil {
			return err
		}
	}
	return nil
}

// StopEarlier changes places with the stop before.
func (s *Transport) StopEarlier(ctx context.Context, by Actor, id, stop int64) error {
	return s.change(ctx, by, id, "", "reordered", []string{TripPlanned}, func(tx pgx.Tx, _ Trip) (string, error) {
		about, err := s.about(ctx, tx, by, id, stop)
		if err != nil {
			return "", err
		}
		// A sequence exists once for a trip at any moment, so the one before steps aside first.
		var before, place, target int64
		err = tx.QueryRow(ctx, `SELECT b.id,s.stop_sequence,b.stop_sequence FROM trip_stops s JOIN trip_stops b ON b.trip_id=s.trip_id AND b.stop_sequence<s.stop_sequence WHERE s.id=$1 AND s.trip_id=$2 AND s.company_id=$3 ORDER BY b.stop_sequence DESC LIMIT 1`, stop, id, by.CompanyID).Scan(&before, &place, &target)
		if errors.Is(err, pgx.ErrNoRows) {
			return about, nil // it is the first
		}
		for _, step := range [][2]int64{{before, -1}, {stop, target}, {before, place}} {
			if err == nil {
				_, err = tx.Exec(ctx, `UPDATE trip_stops SET stop_sequence=$2 WHERE id=$1 AND company_id=$3`, step[0], step[1], by.CompanyID)
			}
		}
		return about, err
	})
}

// about finds a stop of a trip, and says what it is.
func (s *Transport) about(ctx context.Context, tx pgx.Tx, by Actor, trip, stop int64) (text string, err error) {
	err = tx.QueryRow(ctx, `SELECT COALESCE(NULLIF(number,''),place) FROM (`+stops+` WHERE p.company_id=$1 AND p.trip_id=$2 AND p.id=$3) x`, by.CompanyID, trip, stop).Scan(&text)
	if errors.Is(err, pgx.ErrNoRows) {
		err = ErrNotFound
	}
	return text, err
}

// moment refuses a time that is still to come, or before something else happened.
func moment(at time.Time, after *time.Time) error {
	if at.After(time.Now().Add(time.Minute)) {
		return missing("Waktu itu belum terjadi", "That time is still to come")
	}
	if after != nil && at.Before(*after) {
		return missing("Waktu itu sebelum kendaraan berangkat", "That is before the vehicle left")
	}
	return nil
}

func clock(at time.Time) string { return at.In(shared.BusinessLocation).Format("2006-01-02 15:04") }

// Start sends the vehicle off. Both it and the driver are on one trip at a time.
func (s *Transport) Start(ctx context.Context, by Actor, id int64, seen string, at time.Time) error {
	return s.change(ctx, by, id, seen, "started", []string{TripPlanned}, func(tx pgx.Tx, t Trip) (string, error) {
		if err := moment(at, nil); err != nil {
			return "", err
		}
		if t.Stops == 0 {
			return "", missing("Tambahkan dahulu yang dibawa atau tujuannya", "Add what it carries or where it goes first")
		}
		if t.Heavy {
			return "", missing(fmt.Sprintf("Muatannya %s kg, kendaraan ini hanya boleh %s kg", t.Weight, t.MaxWeight), fmt.Sprintf("It carries %s kg, and this vehicle may carry %s kg", t.Weight, t.MaxWeight))
		}
		var cancelled string
		if err := tx.QueryRow(ctx, `SELECT COALESCE(STRING_AGG(x.number,', ' ORDER BY x.number),'') FROM (`+stops+` WHERE p.company_id=$1 AND p.trip_id=$2) x WHERE x.status='CANCELLED'`, by.CompanyID, id).Scan(&cancelled); err != nil {
			return "", err
		}
		if cancelled != "" {
			return "", missing("Sudah dibatalkan, hapus dari perjalanan ini: "+cancelled, "Cancelled by now, take it off this trip: "+cancelled)
		}
		var vehicle, driver, otherTrip string
		var expired bool
		if err := tx.QueryRow(ctx, `SELECT status FROM vehicles WHERE id=$1 AND company_id=$2 FOR UPDATE`, t.VehicleID, by.CompanyID).Scan(&vehicle); err != nil {
			return "", err
		}
		if err := tx.QueryRow(ctx, `SELECT status,COALESCE(license_expires_at::date<$3::date,FALSE) FROM drivers WHERE id=$1 AND company_id=$2 FOR UPDATE`, t.DriverID, by.CompanyID, shared.BusinessDate(at)).Scan(&driver, &expired); err != nil {
			return "", err
		}
		if err := tx.QueryRow(ctx, `SELECT COALESCE(MAX(trip_number),'') FROM trips WHERE company_id=$1 AND status='IN_PROGRESS' AND (vehicle_id=$2 OR driver_id=$3)`, by.CompanyID, t.VehicleID, t.DriverID).Scan(&otherTrip); err != nil {
			return "", err
		}
		// Forms have minutes, so a trip that came back within the minute is over.
		var before string
		if err := tx.QueryRow(ctx, `SELECT COALESCE((SELECT trip_number FROM trips WHERE company_id=$1 AND status='COMPLETED' AND (vehicle_id=$2 OR driver_id=$3) AND DATE_TRUNC('minute',actual_end_at)>$4 ORDER BY actual_end_at DESC LIMIT 1),'')`, by.CompanyID, t.VehicleID, t.DriverID, at).Scan(&before); err != nil {
			return "", err
		}
		switch {
		case otherTrip != "":
			return "", missing("Kendaraan atau pengemudinya masih dalam perjalanan "+otherTrip, "The vehicle or the driver is still on trip "+otherTrip)
		case before != "":
			return "", missing("Pada waktu itu kendaraan atau pengemudinya masih dalam perjalanan "+before, "At that time the vehicle or the driver was still on trip "+before)
		case vehicle != "AVAILABLE":
			return "", missing("Kendaraan ini tidak tersedia", "This vehicle is not available")
		case driver != "ACTIVE":
			return "", missing("Pengemudi ini tidak bertugas", "This driver is not at work")
		case expired:
			return "", missing("SIM pengemudi ini sudah habis masa berlakunya", "The driving licence of this driver has expired")
		}
		if _, err := tx.Exec(ctx, `UPDATE vehicles SET status='IN_USE',updated_at=NOW() WHERE id=$1 AND company_id=$2`, t.VehicleID, by.CompanyID); err != nil {
			return "", err
		}
		_, err := tx.Exec(ctx, `UPDATE trips SET status='IN_PROGRESS',actual_start_at=$2 WHERE id=$1 AND company_id=$3`, id, at, by.CompanyID)
		return clock(at), err
	})
}

// Arrive says when the vehicle was at a stop.
func (s *Transport) Arrive(ctx context.Context, by Actor, id, stop int64, at time.Time) error {
	return s.change(ctx, by, id, "", "arrived", []string{TripOnTheRoad}, func(tx pgx.Tx, t Trip) (string, error) {
		if err := moment(at, t.Left); err != nil {
			return "", err
		}
		about, err := s.about(ctx, tx, by, id, stop)
		if err == nil {
			_, err = tx.Exec(ctx, `UPDATE trip_stops SET actual_arrival_at=$3 WHERE id=$1 AND trip_id=$2 AND company_id=$4`, stop, id, at, by.CompanyID)
		}
		return about + " · " + clock(at), err
	})
}

// Finish says when the vehicle was back, how far it went and how much it used, if somebody knows.
func (s *Transport) Finish(ctx context.Context, by Actor, id int64, seen string, at time.Time, distance, fuel string) error {
	return s.change(ctx, by, id, seen, "finished", []string{TripOnTheRoad}, func(tx pgx.Tx, t Trip) (string, error) {
		if err := moment(at, t.Left); err != nil {
			return "", err
		}
		var last *time.Time
		if err := tx.QueryRow(ctx, `SELECT MAX(actual_arrival_at) FROM trip_stops WHERE trip_id=$1 AND company_id=$2`, id, by.CompanyID).Scan(&last); err != nil {
			return "", err
		}
		if last != nil && at.Before(*last) {
			return "", missing("Kendaraan tidak dapat kembali sebelum tiba di tujuan terakhir", "The vehicle cannot be back before it was at its last stop")
		}
		if _, err := tx.Exec(ctx, `UPDATE vehicles SET status='AVAILABLE',updated_at=NOW() WHERE id=$1 AND company_id=$2 AND status='IN_USE'`, t.VehicleID, by.CompanyID); err != nil {
			return "", err
		}
		_, err := tx.Exec(ctx, `UPDATE trips SET status='COMPLETED',actual_end_at=$2,total_distance_km=NULLIF($3,'')::numeric,fuel_used_liters=NULLIF($4,'')::numeric WHERE id=$1 AND company_id=$5`, id, at, distance, fuel, by.CompanyID)
		return clock(at), err
	})
}

// Cancel ends a trip that has not left. What it was to carry waits for another one.
func (s *Transport) Cancel(ctx context.Context, by Actor, id int64, seen, reason string) error {
	if reason = strings.TrimSpace(reason); reason == "" || len(reason) > 1000 {
		return missing("Tuliskan alasannya", "Give a reason")
	}
	return s.change(ctx, by, id, seen, "cancelled", []string{TripPlanned}, func(tx pgx.Tx, _ Trip) (string, error) {
		_, err := tx.Exec(ctx, `UPDATE trips SET status='CANCELLED',reason=$2 WHERE id=$1 AND company_id=$3`, id, reason, by.CompanyID)
		return reason, err
	})
}

// AddCost writes down money that was spent on a trip that has left.
func (s *Transport) AddCost(ctx context.Context, by Actor, id int64, c TripCost) error {
	if err := known(c.Kind, CostKinds); err != nil {
		return err
	}
	amount, err := fx.ParseDecimal(c.Amount)
	if err != nil || amount.Round(2).Cmp(fx.Decimal{}) <= 0 {
		return missing("Isi nilai di atas nol", "Enter an amount above zero")
	}
	if amount.Cmp(fx.MustDecimal("1000000000000")) >= 0 {
		return missing("Nilai ini terlalu besar", "This amount is too large")
	}
	return s.change(ctx, by, id, "", "cost_added", []string{TripOnTheRoad, TripCompleted}, func(tx pgx.Tx, t Trip) (string, error) {
		if c.Day.After(shared.BusinessToday()) {
			return "", missing("Tanggal itu belum tiba", "That day is still to come")
		}
		_, err := tx.Exec(ctx, `INSERT INTO trip_costs(company_id,trip_id,kind,amount,spent_on,note,created_by) VALUES($1,$2,$3,$4::text::numeric,$5,$6,$7)`, by.CompanyID, id, c.Kind, amount.Round(2).String(), c.Day, c.Note, by.UserID)
		return c.Kind + " " + amount.Round(2).String(), err
	})
}

// RemoveCost takes back a cost that was a mistake. The history keeps it.
func (s *Transport) RemoveCost(ctx context.Context, by Actor, id, cost int64) error {
	return s.change(ctx, by, id, "", "cost_removed", []string{TripOnTheRoad, TripCompleted}, func(tx pgx.Tx, _ Trip) (about string, err error) {
		var charge string
		err = tx.QueryRow(ctx, `SELECT f.number FROM trip_costs c JOIN freight_charges f ON f.id=c.freight_charge_id WHERE c.id=$1 AND c.trip_id=$2 AND c.company_id=$3`, cost, id, by.CompanyID).Scan(&charge)
		if err == nil {
			return "", missing("Biaya ini termasuk dalam "+charge, "This cost is part of "+charge)
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return "", err
		}
		err = tx.QueryRow(ctx, `DELETE FROM trip_costs WHERE id=$1 AND trip_id=$2 AND company_id=$3 RETURNING kind||' '||amount`, cost, id, by.CompanyID).Scan(&about)
		if errors.Is(err, pgx.ErrNoRows) {
			err = ErrNotFound
		}
		return about, err
	})
}
