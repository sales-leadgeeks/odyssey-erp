package logistics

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
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/masterdata/choices"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// ErrNotFound is also the answer about a record of another company.
var ErrNotFound = fmt.Errorf("logistics: no such record: %w", shared.ErrNotFound)

// Transport has the carriers, fleets, vehicles and drivers of a company, and its trips. Loads, transfers, freight charges
// and rate cards name them from the same tables.
type Transport struct{ pool *pgxpool.Pool }

// NewTransport returns the service.
func NewTransport(pool *pgxpool.Pool) *Transport { return &Transport{pool: pool} }

// Actor is who does something, and in which company.
type Actor struct{ UserID, CompanyID int64 }

// querier is a pool or a transaction.
type querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

func one[T any](ctx context.Context, db querier, sql string, args ...any) (T, error) {
	rows, err := db.Query(ctx, sql, args...)
	if err != nil {
		var none T
		return none, err
	}
	row, err := pgx.CollectExactlyOneRow(rows, pgx.RowToStructByPos[T])
	if errors.Is(err, pgx.ErrNoRows) {
		err = ErrNotFound
	}
	return row, err
}

func many[T any](ctx context.Context, db querier, sql string, args ...any) ([]T, error) {
	rows, err := db.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[T])
}

const perPage = 50

// cut takes the row off a page that only says that there is another one.
func cut[T any](rows []T, err error) ([]T, bool, error) {
	if len(rows) > perPage {
		return rows[:perPage], true, err
	}
	return rows, false, err
}

// Filter is what a list shows.
type Filter struct {
	Status, Search string
	Page           int
}

func (f Filter) args(company int64) []any {
	return []any{company, f.Status, strings.TrimSpace(f.Search), perPage + 1, (max(f.Page, 1) - 1) * perPage}
}

// save changes a record in a transaction with its line in the audit trail. do returns the id.
func (s *Transport) save(ctx context.Context, by Actor, entity, action string, meta map[string]any, do func(tx pgx.Tx) (int64, error)) (id int64, err error) {
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := shared.FirstTime(ctx, tx); err != nil {
			return err
		}
		if err := shared.StillAsSeen(ctx); err != nil {
			return err
		}
		if id, err = do(tx); err != nil {
			return err
		}
		return shared.RecordAudit(ctx, tx, shared.AuditLog{CompanyID: by.CompanyID, ActorID: by.UserID, Action: "logistics." + entity + "_" + action, Entity: entity, EntityID: strconv.FormatInt(id, 10), Meta: meta})
	})
	var refused *pgconn.PgError
	if errors.As(err, &refused) && refused.Code == "23505" {
		err = shared.NewValidationError("", "Kode atau nomor ini sudah dipakai / This code or number is already used")
	}
	return id, err
}

// written runs a statement that inserts or changes one record and returns its id. No row is a record, or something it
// refers to, that the company does not have.
func written(ctx context.Context, tx pgx.Tx, id int64, sql string, args ...any) (int64, error) {
	err := tx.QueryRow(ctx, sql, args...).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return id, ErrNotFound
	}
	return id, err
}

func missing(indonesian, english string) error {
	return shared.NewValidationError("", indonesian+" / "+english)
}

func known(value string, list []string) error {
	if !slices.Contains(list, value) {
		return shared.ErrInvalidInput
	}
	return nil
}

// optional is a number that may be missing: nil for 0.
func optional(id int64) *int64 {
	if id <= 0 {
		return nil
	}
	return &id
}

// ---------------------------------------------------------------- carriers

// Statuses of carriers. One that is suspended or inactive gets no new loads or transfers.
var CarrierStatuses = []string{"ACTIVE", "SUSPENDED", "INACTIVE"}

// Carrier brings goods for the company.
type Carrier struct {
	ID                    int64
	Code, Name, Status    string
	SupplierID            int64 // who sends its invoices
	Supplier              string
	Contact, Email, Phone string
	Insurer, Policy       string
	InsuredUntil          *time.Time
	Uninsured             bool // the insurance has ended
	UnderWay              int  // loads and transfers that it carries now
}

const carriers = `SELECT c.id,c.carrier_code,c.carrier_name,c.status,COALESCE(c.supplier_id,0),COALESCE(s.name,''),COALESCE(c.contact_name,''),COALESCE(c.contact_email,''),COALESCE(c.contact_phone,''),COALESCE(c.insurance_provider,''),COALESCE(c.insurance_policy_number,''),
		c.insurance_expires_at,COALESCE(c.insurance_expires_at::date<CURRENT_DATE,FALSE),
		((SELECT COUNT(*) FROM loads l JOIN v_loads v ON v.id=l.id WHERE l.carrier_id=c.id AND v.state IN ('DISPATCHED','IN_TRANSIT'))+(SELECT COUNT(*) FROM transfer_orders t WHERE t.carrier_id=c.id AND t.status='IN_TRANSIT'))::int
	FROM carriers c LEFT JOIN suppliers s ON s.id=c.supplier_id WHERE c.company_id=$1`

// Carriers lists them by name.
func (s *Transport) Carriers(ctx context.Context, company int64, f Filter) ([]Carrier, bool, error) {
	return cut(many[Carrier](ctx, s.pool, carriers+` AND ($2='' OR c.status=$2) AND ($3='' OR POSITION(LOWER($3) IN LOWER(c.carrier_code||' '||c.carrier_name||' '||COALESCE(s.name,'')))>0) ORDER BY c.status<>'ACTIVE',c.carrier_name,c.id LIMIT $4 OFFSET $5`, f.args(company)...))
}

// Carrier returns one of them.
func (s *Transport) Carrier(ctx context.Context, company, id int64) (Carrier, error) {
	return one[Carrier](ctx, s.pool, carriers+` AND c.id=$2`, company, id)
}

// Job is something that a carrier or a vehicle has carried.
type Job struct {
	Kind, Number, Status string
	ID                   int64
	From, To             string
	Day                  *time.Time
}

// CarrierJobs lists the latest loads and transfers of a carrier.
func (s *Transport) CarrierJobs(ctx context.Context, company, id int64) ([]Job, error) {
	return many[Job](ctx, s.pool, `SELECT * FROM (
			SELECT 'LOAD' AS kind,l.load_number,v.state,l.id,w.name,COALESCE(d.name,l.destination_city,''),COALESCE(l.actual_dispatch_at::date,l.planned_pickup_date) AS day FROM loads l JOIN v_loads v ON v.id=l.id JOIN warehouses w ON w.id=l.origin_warehouse_id LEFT JOIN warehouses d ON d.id=l.destination_warehouse_id WHERE l.company_id=$1 AND l.carrier_id=$2
			UNION ALL SELECT 'TRANSFER',t.transfer_number,t.status,t.id,w.name,d.name,COALESCE(t.actual_dispatch_at::date,t.planned_dispatch_date) FROM transfer_orders t JOIN warehouses w ON w.id=t.from_warehouse_id JOIN warehouses d ON d.id=t.to_warehouse_id WHERE t.company_id=$1 AND t.carrier_id=$2) jobs
		ORDER BY day DESC NULLS FIRST,id DESC LIMIT 20`, company, id)
}

// SaveCarrier writes a carrier down, or changes the one with the id.
func (s *Transport) SaveCarrier(ctx context.Context, by Actor, c Carrier) (int64, error) {
	if c.Code == "" || c.Name == "" {
		return c.ID, missing("Isi kode dan nama", "Enter a code and a name")
	}
	if err := known(c.Status, CarrierStatuses); err != nil {
		return c.ID, err
	}
	return s.save(ctx, by, "carrier", "saved", map[string]any{"code": c.Code, "status": c.Status, "supplier_id": c.SupplierID}, func(tx pgx.Tx) (int64, error) {
		if c.SupplierID > 0 {
			var offered bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM suppliers WHERE id=$1 AND (company_id=$2 OR company_id IS NULL))`, c.SupplierID, by.CompanyID).Scan(&offered); err != nil || !offered {
				return c.ID, cmp.Or(err, error(shared.ErrInvalidInput))
			}
		}
		if c.ID == 0 {
			return written(ctx, tx, 0, `INSERT INTO carriers(company_id,carrier_code,carrier_name,status,supplier_id,contact_name,contact_email,contact_phone,insurance_provider,insurance_policy_number,insurance_expires_at,created_by,updated_by)
				VALUES($1,$2,$3,$4,$5,NULLIF($6,''),NULLIF($7,''),NULLIF($8,''),NULLIF($9,''),NULLIF($10,''),$11,$12,$12) RETURNING id`,
				by.CompanyID, c.Code, c.Name, c.Status, optional(c.SupplierID), c.Contact, c.Email, c.Phone, c.Insurer, c.Policy, c.InsuredUntil, by.UserID)
		}
		return written(ctx, tx, c.ID, `UPDATE carriers SET carrier_code=$3,carrier_name=$4,status=$5,supplier_id=$6,contact_name=NULLIF($7,''),contact_email=NULLIF($8,''),contact_phone=NULLIF($9,''),insurance_provider=NULLIF($10,''),insurance_policy_number=NULLIF($11,''),insurance_expires_at=$12,updated_by=$13,updated_at=NOW()
			WHERE id=$1 AND company_id=$2 RETURNING id`, c.ID, by.CompanyID, c.Code, c.Name, c.Status, optional(c.SupplierID), c.Contact, c.Email, c.Phone, c.Insurer, c.Policy, c.InsuredUntil, by.UserID)
	})
}

// ---------------------------------------------------------------- fleets

// FleetTypes and FleetStatuses are what a form offers.
var (
	FleetTypes    = []string{"OWN", "CONTRACTED", "MIXED"}
	FleetStatuses = []string{"ACTIVE", "INACTIVE", "RETIRED"}
)

// Fleet is a group of vehicles.
type Fleet struct {
	ID                       int64
	Code, Name, Type, Status string
	WarehouseID              int64 // where it stands
	Warehouse, City, Notes   string
	Vehicles, Busy           int
}

const fleets = `SELECT f.id,f.fleet_code,f.fleet_name,f.fleet_type,f.status,COALESCE(f.warehouse_id,0),COALESCE(w.name,''),COALESCE(f.home_city,''),COALESCE(f.notes,''),
		(SELECT COUNT(*) FROM vehicles v WHERE v.fleet_id=f.id AND v.status<>'RETIRED')::int,(SELECT COUNT(*) FROM vehicles v WHERE v.fleet_id=f.id AND v.status='IN_USE')::int
	FROM fleets f LEFT JOIN warehouses w ON w.id=f.warehouse_id WHERE f.company_id=$1`

// Fleets lists them by name.
func (s *Transport) Fleets(ctx context.Context, company int64) ([]Fleet, error) {
	return many[Fleet](ctx, s.pool, fleets+` ORDER BY f.status<>'ACTIVE',f.fleet_name,f.id`, company)
}

// Fleet returns one of them.
func (s *Transport) Fleet(ctx context.Context, company, id int64) (Fleet, error) {
	return one[Fleet](ctx, s.pool, fleets+` AND f.id=$2`, company, id)
}

// SaveFleet writes a fleet down, or changes the one with the id.
func (s *Transport) SaveFleet(ctx context.Context, by Actor, f Fleet) (int64, error) {
	if f.Code == "" || f.Name == "" {
		return f.ID, missing("Isi kode dan nama", "Enter a code and a name")
	}
	if err := errors.Join(known(f.Type, FleetTypes), known(f.Status, FleetStatuses)); err != nil {
		return f.ID, err
	}
	return s.save(ctx, by, "fleet", "saved", map[string]any{"code": f.Code, "status": f.Status}, func(tx pgx.Tx) (int64, error) {
		return writeFleet(ctx, tx, by, f)
	})
}

func writeFleet(ctx context.Context, tx pgx.Tx, by Actor, f Fleet) (int64, error) {
	if err := ownWarehouse(ctx, tx, by.CompanyID, f.WarehouseID); err != nil {
		return f.ID, err
	}
	if f.ID == 0 {
		return written(ctx, tx, 0, `INSERT INTO fleets(company_id,fleet_code,fleet_name,fleet_type,status,warehouse_id,home_city,notes,created_by) VALUES($1,$2,$3,$4,$5,$6,NULLIF($7,''),NULLIF($8,''),$9) RETURNING id`,
			by.CompanyID, f.Code, f.Name, f.Type, f.Status, optional(f.WarehouseID), f.City, f.Notes, by.UserID)
	}
	return written(ctx, tx, f.ID, `UPDATE fleets SET fleet_code=$3,fleet_name=$4,fleet_type=$5,status=$6,warehouse_id=$7,home_city=NULLIF($8,''),notes=NULLIF($9,''),updated_at=NOW() WHERE id=$1 AND company_id=$2 RETURNING id`,
		f.ID, by.CompanyID, f.Code, f.Name, f.Type, f.Status, optional(f.WarehouseID), f.City, f.Notes)
}

func ownWarehouse(ctx context.Context, tx pgx.Tx, company, id int64) error {
	if id <= 0 {
		return nil
	}
	var own bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM warehouses w JOIN branches b ON b.id=w.branch_id WHERE w.id=$1 AND b.company_id=$2)`, id, company).Scan(&own); err != nil || own {
		return err
	}
	return shared.ErrInvalidInput
}

// ---------------------------------------------------------------- vehicles

// Vehicle types and statuses. IN_USE is set by the trips.
var (
	VehicleTypes    = []string{"TRUCK", "LORRY", "VAN", "CAR", "BIKE"}
	VehicleStatuses = []string{"AVAILABLE", "MAINTENANCE", "RETIRED"}
)

// Vehicle belongs to a fleet.
type Vehicle struct {
	ID                                int64
	Code, Plate, Type, Status         string
	FleetID                           int64
	Fleet                             string
	Make, Model, VIN                  string
	Year                              int
	MaxWeight, MaxVolume              string // kg and cubic metres, empty when nobody has said
	Serviced, ServiceDue, InsuredTill *time.Time
	Tracker, Notes                    string
	Uninsured, Overdue                bool // the insurance has ended, or the maintenance is due
	TripID                            int64
	Trip                              string // the one that it is on
}

const vehicles = `SELECT v.id,v.vehicle_registration,v.license_plate,v.vehicle_type,v.status,v.fleet_id,f.fleet_name,COALESCE(v.make,''),COALESCE(v.model,''),COALESCE(v.vin,''),COALESCE(v.year_manufactured,0),COALESCE(TRIM_SCALE(v.max_weight_kg)::text,''),COALESCE(TRIM_SCALE(v.max_volume_cbm)::text,''),
		v.last_maintenance_at,v.next_maintenance_due,v.insurance_expires_at,COALESCE(v.gps_device_id,''),COALESCE(v.notes,''),COALESCE(v.insurance_expires_at::date<CURRENT_DATE,FALSE),COALESCE(v.next_maintenance_due<=CURRENT_DATE,FALSE),COALESCE(t.id,0),COALESCE(t.trip_number,'')
	FROM vehicles v JOIN fleets f ON f.id=v.fleet_id LEFT JOIN LATERAL (SELECT t.id,t.trip_number FROM trips t WHERE t.vehicle_id=v.id AND t.status='IN_PROGRESS' ORDER BY t.id DESC LIMIT 1) t ON TRUE WHERE v.company_id=$1`

// Vehicles lists them by plate.
func (s *Transport) Vehicles(ctx context.Context, company int64, f Filter) ([]Vehicle, bool, error) {
	return cut(many[Vehicle](ctx, s.pool, vehicles+` AND ($2='' AND v.status<>'RETIRED' OR v.status=$2) AND ($3='' OR POSITION(LOWER($3) IN LOWER(v.vehicle_registration||' '||v.license_plate||' '||f.fleet_name||' '||COALESCE(v.make,'')||' '||COALESCE(v.model,'')))>0) ORDER BY v.license_plate,v.id LIMIT $4 OFFSET $5`, f.args(company)...))
}

// Choice is a vehicle or a driver to choose from.
type Choice struct {
	ID   int64
	Name string
}

// ForTrips lists all vehicles and drivers that a trip can have, and those of a trip that has others.
func (s *Transport) ForTrips(ctx context.Context, company, vehicle, driver int64) (vehicles, drivers []Choice, err error) {
	if vehicles, err = many[Choice](ctx, s.pool, `SELECT id,license_plate||' · '||vehicle_registration FROM vehicles WHERE company_id=$1 AND (status<>'RETIRED' OR id=$2) ORDER BY license_plate,id`, company, vehicle); err != nil {
		return nil, nil, err
	}
	drivers, err = many[Choice](ctx, s.pool, `SELECT id,driver_name||' · '||driver_code FROM drivers WHERE company_id=$1 AND (status IN ('ACTIVE','ON_LEAVE') OR id=$2) ORDER BY driver_name,id`, company, driver)
	return vehicles, drivers, err
}

// VehicleCounts says how many of the vehicles of a company are free, on the road and in maintenance.
type VehicleCounts struct{ All, Available, InUse, Maintenance int }

// CountVehicles counts those that are not retired.
func (s *Transport) CountVehicles(ctx context.Context, company int64) (VehicleCounts, error) {
	return one[VehicleCounts](ctx, s.pool, `SELECT COUNT(*)::int,(COUNT(*) FILTER (WHERE status='AVAILABLE'))::int,(COUNT(*) FILTER (WHERE status='IN_USE'))::int,(COUNT(*) FILTER (WHERE status='MAINTENANCE'))::int FROM vehicles WHERE company_id=$1 AND status<>'RETIRED'`, company)
}

// Vehicle returns one of them.
func (s *Transport) Vehicle(ctx context.Context, company, id int64) (Vehicle, error) {
	return one[Vehicle](ctx, s.pool, vehicles+` AND v.id=$2`, company, id)
}

// SaveVehicle writes a vehicle down, or changes the one with the id. newFleet is the name of a fleet that is made with it,
// for a company that has none.
func (s *Transport) SaveVehicle(ctx context.Context, by Actor, v Vehicle, newFleet string) (int64, error) {
	if v.Code == "" || v.Plate == "" {
		return v.ID, missing("Isi kode dan pelat nomor", "Enter a code and the plate number")
	}
	if v.FleetID == 0 && newFleet == "" {
		return v.ID, missing("Pilih armada, atau tulis nama armada baru", "Choose a fleet, or enter the name of a new one")
	}
	if err := known(v.Type, VehicleTypes); err != nil {
		return v.ID, err
	}
	return s.save(ctx, by, "vehicle", "saved", map[string]any{"code": v.Code, "plate": v.Plate, "status": v.Status}, func(tx pgx.Tx) (int64, error) {
		// Only a trip says that a vehicle is on the road, and that it is back. The form may be from before that.
		before := struct{ Status string }{}
		if v.ID != 0 {
			var err error
			if before, err = one[struct{ Status string }](ctx, tx, `SELECT status FROM vehicles WHERE id=$1 AND company_id=$2 FOR UPDATE`, v.ID, by.CompanyID); err != nil {
				return v.ID, err
			}
		}
		if before.Status == "IN_USE" || before.Status != "" && v.Status == "IN_USE" {
			v.Status = before.Status
		} else if err := known(v.Status, VehicleStatuses); err != nil {
			return v.ID, err
		}
		if v.FleetID == 0 {
			var err error
			if v.FleetID, err = writeFleet(ctx, tx, by, Fleet{Code: strings.ToUpper(shared.CleanText(newFleet, 40)), Name: newFleet, Type: "OWN", Status: "ACTIVE"}); err != nil {
				return v.ID, err
			}
		}
		if v.ID == 0 {
			return written(ctx, tx, 0, `INSERT INTO vehicles(company_id,fleet_id,vehicle_registration,license_plate,vehicle_type,status,make,model,vin,year_manufactured,max_weight_kg,max_volume_cbm,last_maintenance_at,next_maintenance_due,insurance_expires_at,gps_device_id,notes,created_by)
				SELECT $1,f.id,$3,$4,$5,$6,NULLIF($7,''),NULLIF($8,''),NULLIF($9,''),NULLIF($10::int,0),NULLIF($11,'')::numeric,NULLIF($12,'')::numeric,$13,$14,$15,NULLIF($16,''),NULLIF($17,''),$18 FROM fleets f WHERE f.id=$2 AND f.company_id=$1 RETURNING id`,
				by.CompanyID, v.FleetID, v.Code, v.Plate, v.Type, v.Status, v.Make, v.Model, v.VIN, v.Year, v.MaxWeight, v.MaxVolume, v.Serviced, v.ServiceDue, v.InsuredTill, v.Tracker, v.Notes, by.UserID)
		}
		return written(ctx, tx, v.ID, `UPDATE vehicles v SET fleet_id=f.id,vehicle_registration=$4,license_plate=$5,vehicle_type=$6,status=$7,make=NULLIF($8,''),model=NULLIF($9,''),vin=NULLIF($10,''),year_manufactured=NULLIF($11::int,0),max_weight_kg=NULLIF($12,'')::numeric,max_volume_cbm=NULLIF($13,'')::numeric,last_maintenance_at=$14,next_maintenance_due=$15,insurance_expires_at=$16,gps_device_id=NULLIF($17,''),notes=NULLIF($18,''),updated_at=NOW()
			FROM fleets f WHERE v.id=$1 AND v.company_id=$2 AND f.id=$3 AND f.company_id=$2 RETURNING v.id`,
			v.ID, by.CompanyID, v.FleetID, v.Code, v.Plate, v.Type, v.Status, v.Make, v.Model, v.VIN, v.Year, v.MaxWeight, v.MaxVolume, v.Serviced, v.ServiceDue, v.InsuredTill, v.Tracker, v.Notes)
	})
}

// ---------------------------------------------------------------- drivers

// Driver statuses and classes of licences. BI, BII and so on count as the letter that they begin with.
var (
	DriverStatuses = []string{"ACTIVE", "ON_LEAVE", "INACTIVE", "TERMINATED"}
	LicenceClasses = []string{"A", "B", "C", "D", "E"}
)

// Driver takes vehicles on trips.
type Driver struct {
	ID                        int64
	Code, Name, Status        string
	Email, Phone              string
	Licence, Class            string
	LicenceTill               *time.Time
	Expired                   bool
	Emergency, EmergencyPhone string
	Notes                     string
	TripID                    int64
	Trip                      string // the one that they are on
}

const drivers = `SELECT d.id,d.driver_code,d.driver_name,d.status,COALESCE(d.email,''),COALESCE(d.phone,''),d.license_number,COALESCE(d.license_class,''),d.license_expires_at,COALESCE(d.license_expires_at::date<CURRENT_DATE,FALSE),COALESCE(d.emergency_contact_name,''),COALESCE(d.emergency_contact_phone,''),COALESCE(d.notes,''),COALESCE(t.id,0),COALESCE(t.trip_number,'')
	FROM drivers d LEFT JOIN LATERAL (SELECT t.id,t.trip_number FROM trips t WHERE t.driver_id=d.id AND t.status='IN_PROGRESS' ORDER BY t.id DESC LIMIT 1) t ON TRUE WHERE d.company_id=$1`

// Drivers lists them by name.
func (s *Transport) Drivers(ctx context.Context, company int64, f Filter) ([]Driver, bool, error) {
	return cut(many[Driver](ctx, s.pool, drivers+` AND ($2='' OR d.status=$2) AND ($3='' OR POSITION(LOWER($3) IN LOWER(d.driver_code||' '||d.driver_name||' '||d.license_number))>0) ORDER BY d.status NOT IN ('ACTIVE','ON_LEAVE'),d.driver_name,d.id LIMIT $4 OFFSET $5`, f.args(company)...))
}

// Driver returns one of them.
func (s *Transport) Driver(ctx context.Context, company, id int64) (Driver, error) {
	return one[Driver](ctx, s.pool, drivers+` AND d.id=$2`, company, id)
}

// SaveDriver writes a driver down, or changes the one with the id.
func (s *Transport) SaveDriver(ctx context.Context, by Actor, d Driver) (int64, error) {
	if d.Code == "" || d.Name == "" || d.Licence == "" {
		return d.ID, missing("Isi kode, nama, dan nomor SIM", "Enter a code, a name and the number of the driving licence")
	}
	if err := errors.Join(known(d.Status, DriverStatuses), known(d.Class, LicenceClasses)); err != nil {
		return d.ID, err
	}
	return s.save(ctx, by, "driver", "saved", map[string]any{"code": d.Code, "status": d.Status}, func(tx pgx.Tx) (int64, error) {
		if d.ID == 0 {
			return written(ctx, tx, 0, `INSERT INTO drivers(company_id,driver_code,driver_name,status,email,phone,license_number,license_class,license_expires_at,emergency_contact_name,emergency_contact_phone,notes,created_by) VALUES($1,$2,$3,$4,NULLIF($5,''),NULLIF($6,''),$7,$8,$9,NULLIF($10,''),NULLIF($11,''),NULLIF($12,''),$13) RETURNING id`,
				by.CompanyID, d.Code, d.Name, d.Status, d.Email, d.Phone, d.Licence, d.Class, d.LicenceTill, d.Emergency, d.EmergencyPhone, d.Notes, by.UserID)
		}
		return written(ctx, tx, d.ID, `UPDATE drivers SET driver_code=$3,driver_name=$4,status=$5,email=NULLIF($6,''),phone=NULLIF($7,''),license_number=$8,license_class=$9,license_expires_at=$10,emergency_contact_name=NULLIF($11,''),emergency_contact_phone=NULLIF($12,''),notes=NULLIF($13,''),updated_at=NOW() WHERE id=$1 AND company_id=$2 RETURNING id`,
			d.ID, by.CompanyID, d.Code, d.Name, d.Status, d.Email, d.Phone, d.Licence, d.Class, d.LicenceTill, d.Emergency, d.EmergencyPhone, d.Notes)
	})
}

// ---------------------------------------------------------------- shipments

// ShipmentRow is a shipment of a load with the order that it belongs to.
type ShipmentRow struct {
	ID                        int64
	Number, Status            string
	From, To                  string
	By                        string // the carrier, or the vehicle and its driver
	OrderKind, Order          string
	OrderID                   int64
	Load                      string
	Leaves, Left, Due, Landed *time.Time
	Weight                    string
	Goods                     string
	Notes                     string
}

const shipments = `SELECT x.id,x.shipment_number,x.status,COALESCE(w.name,''),COALESCE(d.name,NULLIF(CONCAT_WS(', ',NULLIF(x.destination_address,''),NULLIF(x.destination_city,'')),''),''),COALESCE(c.carrier_name,v.license_plate||' · '||r.driver_name,''),
		CASE WHEN o.id IS NOT NULL THEN 'DELIVERY' WHEN t.id IS NOT NULL THEN 'TRANSFER' WHEN p.id IS NOT NULL THEN 'PURCHASE' ELSE '' END,COALESCE(o.doc_number,t.transfer_number,p.number,''),COALESCE(o.id,t.id,p.id,0),
		COALESCE((SELECT l.load_number FROM load_items i JOIN loads l ON l.id=i.load_id WHERE i.shipment_id=x.id ORDER BY i.id LIMIT 1),''),x.planned_dispatch_at,x.actual_dispatch_at,x.planned_delivery_at,x.actual_delivery_at,COALESCE(TRIM_SCALE(x.total_weight_kg)::text,''),
		COALESCE((SELECT STRING_AGG(g.name||' × '||TRIM_SCALE(q.quantity),', ' ORDER BY q.id) FROM shipment_lines q JOIN products g ON g.id=q.product_id WHERE q.shipment_id=x.id),''),COALESCE(x.notes,'')
	FROM shipments x LEFT JOIN warehouses w ON w.id=x.origin_warehouse_id LEFT JOIN warehouses d ON d.id=x.destination_warehouse_id LEFT JOIN carriers c ON c.id=x.carrier_id LEFT JOIN vehicles v ON v.id=x.vehicle_id LEFT JOIN drivers r ON r.id=x.driver_id
		LEFT JOIN delivery_orders o ON o.id=x.delivery_order_id LEFT JOIN transfer_orders t ON t.id=x.transfer_order_id LEFT JOIN pos p ON p.id=x.po_id WHERE x.company_id=$1`

// Shipments lists them, the latest first.
func (s *Transport) Shipments(ctx context.Context, company int64, f Filter) ([]ShipmentRow, bool, error) {
	return cut(many[ShipmentRow](ctx, s.pool, shipments+` AND ($2='' OR x.status=$2) AND ($3='' OR POSITION(LOWER($3) IN LOWER(CONCAT_WS(' ',x.shipment_number,x.destination_city,c.carrier_name,o.doc_number,t.transfer_number,p.number)))>0) ORDER BY x.id DESC LIMIT $4 OFFSET $5`, f.args(company)...))
}

// Shipment returns one of them.
func (s *Transport) Shipment(ctx context.Context, company, id int64) (ShipmentRow, error) {
	return one[ShipmentRow](ctx, s.pool, shipments+` AND x.id=$2`, company, id)
}

// EndShipments ends the shipments of a load of an earlier release: they have arrived, or they never left.
func (s *Transport) EndShipments(ctx context.Context, tx pgx.Tx, by Actor, load int64, arrived bool) error {
	_, err := tx.Exec(ctx, `UPDATE shipments SET status=CASE WHEN $3::boolean THEN 'DELIVERED' ELSE 'CANCELLED' END,actual_delivery_at=CASE WHEN $3 THEN COALESCE(actual_delivery_at,NOW()) END,updated_at=NOW()
		WHERE company_id=$1 AND status NOT IN ('DELIVERED','CANCELLED') AND id IN (SELECT i.shipment_id FROM load_items i WHERE i.company_id=$1 AND i.load_id=$2)`, by.CompanyID, load, arrived)
	return err
}

// Orders that a shipment can belong to, by the word before their number in the form.
const (
	DeliveryOrder = "DELIVERY"
	TransferOrder = "TRANSFER"
	PurchaseOrder = "PURCHASE"
)

// Orders lists those that a shipment can belong to: what is delivered, moved, or bought and not here yet.
func (s *Transport) Orders(ctx context.Context, company int64) ([]Document, error) {
	return many[Document](ctx, s.pool, `(SELECT 'DELIVERY',d.id,d.doc_number,d.status::text,c.name,COALESCE(c.city,''),'' FROM delivery_orders d JOIN customers c ON c.id=d.customer_id WHERE d.company_id=$1 AND d.status IN ('CONFIRMED','IN_TRANSIT') ORDER BY d.id DESC)
		UNION ALL (SELECT 'TRANSFER',t.id,t.transfer_number,t.status,w.name,'','' FROM transfer_orders t JOIN warehouses w ON w.id=t.to_warehouse_id WHERE t.company_id=$1 AND t.status IN ('APPROVED','IN_TRANSIT') ORDER BY t.id DESC)
		UNION ALL (SELECT 'PURCHASE',p.id,p.number,p.status::text,s.name,'','' FROM pos p JOIN suppliers s ON s.id=p.supplier_id WHERE p.company_id=$1 AND p.status='APPROVED' AND NOT p.is_service ORDER BY p.id DESC)`, company)
}

// LinkShipment says which order a shipment belongs to: its kind and number, or nothing for none.
func (s *Transport) LinkShipment(ctx context.Context, by Actor, id int64, order string) error {
	kind, number, _ := strings.Cut(order, " ")
	if order != "" && !slices.Contains([]string{DeliveryOrder, TransferOrder, PurchaseOrder}, kind) {
		return shared.ErrInvalidInput
	}
	_, err := s.save(ctx, by, "shipment", "linked", map[string]any{"order": order}, func(tx pgx.Tx) (int64, error) {
		found := int64(0)
		if order != "" {
			// Locked before the shipment, and in the same way, as by whoever puts the order on a trip.
			err := tx.QueryRow(ctx, map[string]string{
				DeliveryOrder: `SELECT id FROM delivery_orders WHERE doc_number=$1 AND company_id=$2 FOR NO KEY UPDATE`,
				TransferOrder: `SELECT id FROM transfer_orders WHERE transfer_number=$1 AND company_id=$2 FOR NO KEY UPDATE`,
				PurchaseOrder: `SELECT id FROM pos WHERE number=$1 AND company_id=$2`,
			}[kind], number, by.CompanyID).Scan(&found)
			if errors.Is(err, pgx.ErrNoRows) {
				return id, missing("Dokumen itu tidak ada", "There is no such document")
			}
			if err != nil {
				return id, err
			}
		}
		if _, err := written(ctx, tx, id, `UPDATE shipments SET delivery_order_id=CASE WHEN $3='DELIVERY' THEN $4::bigint END,transfer_order_id=CASE WHEN $3='TRANSFER' THEN $4::bigint END,po_id=CASE WHEN $3='PURCHASE' THEN $4::bigint END,updated_at=NOW()
			WHERE id=$1 AND company_id=$2 RETURNING id`, id, by.CompanyID, kind, found); err != nil {
			return id, err
		}
		// Now that they are the same goods, one trip carries them, and once.
		var trips string
		var twice bool
		if err := tx.QueryRow(ctx, `WITH `+carried+` SELECT COALESCE(STRING_AGG(DISTINCT trip_number,', '),''),COUNT(DISTINCT trip)>1 OR COUNT(DISTINCT stop) FILTER (WHERE NOT fetched)>1 FROM carried WHERE kind='SHIPMENT' AND id=$2`, by.CompanyID, id).Scan(&trips, &twice); err != nil {
			return id, err
		}
		if twice {
			return id, missing("Kiriman ini dan pesanannya sudah ikut perjalanan masing-masing: "+trips, "This shipment and its order are on trips already, each by itself: "+trips)
		}
		return id, nil
	})
	return err
}

// offers are the suppliers and warehouses that forms show.
func (s *Transport) offers() *choices.Service { return choices.NewService(s.pool) }

// decimal reads a number that may be missing.
func decimal(text string) fx.Decimal { return fx.MustDecimal(cmp.Or(text, "0")) }
