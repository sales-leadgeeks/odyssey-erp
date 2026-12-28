//go:build integration

package migrations

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestTripsKeepTheirState: one that an earlier release calls dispatched is on the road, and says since when.
func TestTripsKeepTheirState(t *testing.T) {
	const name = "000236_trips"
	tx, run := rewind(t)
	ctx := context.Background()
	exec := func(query string, args ...any) {
		t.Helper()
		_, err := tx.Exec(ctx, query, args...)
		require.NoError(t, err, query)
	}
	refused := func(query string, args ...any) {
		t.Helper()
		exec("SAVEPOINT attempt")
		_, err := tx.Exec(ctx, query, args...)
		require.Error(t, err, query)
		exec("ROLLBACK TO attempt")
	}
	text := func(query string, args ...any) (v string) {
		t.Helper()
		require.NoError(t, tx.QueryRow(ctx, query, args...).Scan(&v), query)
		return v
	}
	// Whatever a database has of this: the earlier release has no place for it.
	empty := func() {
		t.Helper()
		exec(`DELETE FROM trip_costs`)
		exec(`UPDATE trip_stops SET delivery_order_id=NULL,transfer_order_id=NULL,load_id=NULL,weight_kg=NULL`)
		exec(`UPDATE shipments SET delivery_order_id=NULL,transfer_order_id=NULL,po_id=NULL`)
		exec(`UPDATE carriers SET supplier_id=NULL`)
	}
	empty()
	withoutFreight(exec)
	exec(`DELETE FROM load_documents`)
	exec(`UPDATE planning_rules SET effect='BLOCK'`)
	exec(`UPDATE products SET volume_cbm=NULL`)
	exec(`UPDATE loads SET tracking_number='',reason=''`)
	exec(`DELETE FROM delivery_places`)
	for _, later := range []string{"000306_vat_on_advances", "000305_advances", "000299_carrier_bookings", "000262_order_of_stops", "000261_loads_and_their_documents", "000238_freight_without_readers", "000237_freight_costs", name} {
		require.NoError(t, run(later+".down.sql"), later)
	}

	exec(`WITH u AS (SELECT MIN(id) AS id FROM users), c AS (INSERT INTO companies(code,name) VALUES('TRIPS','Trips') RETURNING id),
		f AS (INSERT INTO fleets(company_id,fleet_name,fleet_code,fleet_type,created_by) SELECT c.id,'F','F','OWN',u.id FROM c,u RETURNING id,company_id),
		v AS (INSERT INTO vehicles(company_id,fleet_id,vehicle_registration,license_plate,vehicle_type,created_by) SELECT f.company_id,f.id,'V','V','VAN',u.id FROM f,u RETURNING id),
		d AS (INSERT INTO drivers(company_id,driver_code,driver_name,license_number,license_class,created_by) SELECT c.id,'D','D','D','B',u.id FROM c,u RETURNING id)
		INSERT INTO trips(company_id,trip_number,status,vehicle_id,driver_id,actual_start_at,updated_at,created_by)
			SELECT c.id,n,s,v.id,d.id,a::timestamptz,'2026-05-02 08:00+00',u.id FROM c,v,d,u,(VALUES ('T1','DISPATCHED',NULL),('T2','DISPATCHED','2026-05-01 07:00+00'),('T3','PLANNED',NULL),('T4','IN_PROGRESS','2026-05-01 09:00+00')) t(n,s,a)`)
	exec(`UPDATE vehicles SET status='IN_USE' WHERE vehicle_registration='V' AND company_id=(SELECT id FROM companies WHERE code='TRIPS')`)
	exec(`INSERT INTO vehicles(company_id,fleet_id,vehicle_registration,license_plate,vehicle_type,status,created_by) SELECT company_id,fleet_id,'W','W','VAN','IN_USE',created_by FROM vehicles WHERE vehicle_registration='V'`)
	require.NoError(t, run(name+".up.sql"))
	require.Equal(t, "V IN_USE, W AVAILABLE", text(`SELECT STRING_AGG(license_plate||' '||status,', ' ORDER BY license_plate) FROM vehicles WHERE company_id=(SELECT id FROM companies WHERE code='TRIPS')`), "only the return of a trip frees a vehicle")
	require.Equal(t, "T1 IN_PROGRESS 05-02 08:00, T2 IN_PROGRESS 05-01 07:00, T3 PLANNED -, T4 IN_PROGRESS 05-01 09:00",
		text(`SELECT STRING_AGG(trip_number||' '||status||' '||COALESCE(TO_CHAR(actual_start_at AT TIME ZONE 'UTC','MM-DD HH24:MI'),'-'),', ' ORDER BY trip_number) FROM trips WHERE company_id=(SELECT id FROM companies WHERE code='TRIPS')`))
	refused(`UPDATE trips SET status='DISPATCHED' WHERE trip_number='T1'`)
	refused(`UPDATE trips SET actual_end_at='2026-04-01' WHERE trip_number='T4'`)

	// A stop and a shipment name documents of their own company, and one at most. This company has a purchase order and a
	// load, and another one has an order, too.
	const company = `(SELECT id FROM companies WHERE code='TRIPS')`
	exec(`INSERT INTO companies(code,name) VALUES('OTHER','Other')`)
	exec(`INSERT INTO suppliers(code,name,company_id) SELECT 'S',code,id FROM companies WHERE code IN ('TRIPS','OTHER')`)
	exec(`INSERT INTO pos(number,supplier_id,status,company_id) SELECT 'P',s.id,'APPROVED',s.company_id FROM suppliers s JOIN companies c ON c.id=s.company_id WHERE c.code IN ('TRIPS','OTHER')`)
	exec(`INSERT INTO branches(code,name,company_id) SELECT 'TRIPS','B',id FROM companies WHERE code='TRIPS'`)
	exec(`INSERT INTO warehouses(code,name,branch_id) SELECT 'TRIPS'||n,'W',id FROM branches,generate_series(1,2) n WHERE code='TRIPS'`)
	exec(`INSERT INTO loads(company_id,load_number,origin_warehouse_id,created_by) SELECT ` + company + `,'L',MIN(id),(SELECT MIN(id) FROM users) FROM warehouses WHERE code LIKE 'TRIPS_'`)
	exec(`INSERT INTO transfer_orders(company_id,transfer_number,from_warehouse_id,to_warehouse_id,created_by) SELECT ` + company + `,'T',MIN(id),MAX(id),(SELECT MIN(id) FROM users) FROM warehouses WHERE code LIKE 'TRIPS_'`)
	shipment := func(columns, values string) string {
		return `INSERT INTO shipments(company_id,shipment_number,status,shipment_type,created_by,` + columns + `) SELECT ` + company + `,'S','DRAFT','DELIVERY',(SELECT MIN(id) FROM users),` + values
	}
	const order, transfer = `(SELECT id FROM pos WHERE company_id=(SELECT id FROM companies WHERE code='%s'))`, `(SELECT id FROM transfer_orders WHERE transfer_number='T')`
	refused(shipment("po_id", fmt.Sprintf(order, "OTHER")))
	refused(shipment("po_id,transfer_order_id", fmt.Sprintf(order, "TRIPS")+","+transfer))
	exec(shipment("po_id", fmt.Sprintf(order, "TRIPS")))
	stop := func(trip, columns, values string) string {
		return `INSERT INTO trip_stops(company_id,trip_id,stop_sequence,stop_type,` + columns + `) SELECT company_id,id,1,'DELIVERY',` + values + ` FROM trips WHERE trip_number='` + trip + `'`
	}
	refused(stop("T3", "transfer_order_id,load_id", transfer+",(SELECT id FROM loads WHERE load_number='L')"))
	exec(stop("T3", "transfer_order_id", transfer))

	// Costs belong to a trip of the company, and the earlier release would lose them.
	const cost = `INSERT INTO trip_costs(company_id,trip_id,kind,amount,spent_on,created_by) SELECT $1::bigint,id,'TOLL',$2::numeric,CURRENT_DATE,created_by FROM trips WHERE trip_number='T4'`
	var own int64
	require.NoError(t, tx.QueryRow(ctx, `SELECT `+company).Scan(&own))
	refused(cost, own-1, 5)
	refused(cost, own, 0)
	refused(cost, own, "NaN")
	exec(cost, own, 5)
	exec(`INSERT INTO carriers(company_id,carrier_name,carrier_code,supplier_id,created_by,updated_by) SELECT company_id,'C','C',id,(SELECT MIN(id) FROM users),(SELECT MIN(id) FROM users) FROM suppliers WHERE company_id=$1`, own)
	exec("SAVEPOINT back")
	err := run(name + ".down.sql")
	for _, lost := range []string{"trip_costs", "trip_stops", "of shipments", "suppliers of carriers"} {
		require.ErrorContains(t, err, lost)
	}
	exec("ROLLBACK TO back")
	empty()
	require.NoError(t, run(name+".down.sql"))
}
