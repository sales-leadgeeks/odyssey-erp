//go:build integration

package main

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/logistics"
)

// ownedLookup is a method of a repository that takes the id of a record of table together
// with the company it is wanted for.
type ownedLookup struct {
	name, table string
	where       string // of the record to take, when not every one will do
	insert      string // makes a record of company $1 when the demo data has none
	call        func(ctx context.Context, company, id int64) error
	changes     bool // the record; without an error when it is another company's
}

// TestRealisticRecordsAreFoundInTheirCompanyOnly asks the repositories for a record of one
// company on behalf of another. recordAccess refuses such a request before a module sees
// it; here nothing stands before the queries.
func TestRealisticRecordsAreFoundInTheirCompanyOnly(t *testing.T) {
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, os.Getenv("PG_DSN"))
	require.NoError(t, err)
	t.Cleanup(pool.Close)

	for _, c := range ownedLookups(pool) {
		t.Run(strings.ReplaceAll(c.name, " ", "_"), func(t *testing.T) {
			var id, owner, other int64
			record := `SELECT id, company_id FROM ` + c.table + ` WHERE company_id IS NOT NULL`
			if c.where != "" {
				record += ` AND ` + c.where
			}
			if err := pool.QueryRow(ctx, record+` ORDER BY id LIMIT 1`).Scan(&id, &owner); err != nil {
				require.ErrorIs(t, err, pgx.ErrNoRows, record)
				require.NotEmpty(t, c.insert, "the demo data has no record of "+c.table)
				require.NoError(t, pool.QueryRow(ctx, `SELECT company_id FROM sales_orders ORDER BY id LIMIT 1`).Scan(&owner))
				require.NoError(t, pool.QueryRow(ctx, c.insert, owner).Scan(&id))
			}
			require.NoError(t, pool.QueryRow(ctx, `SELECT id FROM companies WHERE id <> $1 ORDER BY id LIMIT 1`, owner).Scan(&other))

			state := func() (row string) {
				t.Helper()
				require.NoError(t, pool.QueryRow(ctx, `SELECT to_jsonb(t)::text FROM `+c.table+` t WHERE id=$1`, id).Scan(&row), "the record is gone")
				return row
			}
			before := state()
			err := c.call(ctx, other, id)
			require.Equal(t, before, state(), "another company has changed the record")
			if c.changes {
				return
			}
			require.Error(t, err, "another company finds the record")
			require.NoError(t, c.call(ctx, owner, id), "its own company does not find it")
		})
	}
}

func ownedLookups(pool *pgxpool.Pool) []ownedLookup {
	var all []ownedLookup
	for _, module := range [][]ownedLookup{
		logisticsLookups(pool),
	} {
		all = append(all, module...)
	}
	return all
}

func logisticsLookups(pool *pgxpool.Pool) []ownedLookup {
	r := logistics.NewRepository(pool)
	one := int64(1)
	express := logistics.CarrierServiceExpress
	now := time.Now()
	const job = `INSERT INTO logistics_route_optimization_jobs(company_id, trip_id, status, engine) SELECT $1, MIN(id), 'PROCESSING', 'suite' FROM trips RETURNING id`
	return []ownedLookup{
		{name: "carrier", table: "carriers", call: func(ctx context.Context, company, id int64) error {
			_, err := r.GetCarrier(ctx, company, id)
			return err
		}},
		{name: "carrier status", table: "carriers", changes: true, call: func(ctx context.Context, company, id int64) error {
			return r.UpdateCarrierStatus(ctx, company, id, logistics.CarrierStatusInactive)
		}},
		{name: "fleet", table: "fleets", call: func(ctx context.Context, company, id int64) error {
			_, err := r.GetFleet(ctx, company, id)
			return err
		}},
		{name: "fleet status", table: "fleets", changes: true, call: func(ctx context.Context, company, id int64) error {
			return r.UpdateFleetStatus(ctx, company, id, logistics.FleetStatusInactive)
		}},
		{name: "vehicle", table: "vehicles", call: func(ctx context.Context, company, id int64) error {
			_, err := r.GetVehicle(ctx, company, id)
			return err
		}},
		{name: "vehicle status", table: "vehicles", changes: true, call: func(ctx context.Context, company, id int64) error {
			return r.UpdateVehicleStatus(ctx, company, id, logistics.VehicleStatusMaintenance)
		}},
		{name: "driver", table: "drivers", call: func(ctx context.Context, company, id int64) error {
			_, err := r.GetDriver(ctx, company, id)
			return err
		}},
		{name: "driver status", table: "drivers", changes: true, call: func(ctx context.Context, company, id int64) error {
			return r.UpdateDriverStatus(ctx, company, id, logistics.DriverStatusInactive)
		}},
		{name: "shipment", table: "shipments", call: func(ctx context.Context, company, id int64) error {
			_, err := r.GetShipment(ctx, company, id)
			return err
		}},
		{name: "shipment status", table: "shipments", changes: true, call: func(ctx context.Context, company, id int64) error {
			return r.UpdateShipmentStatus(ctx, company, id, logistics.ShipmentStatusCancelled)
		}},
		{name: "shipment with a vehicle", table: "shipments", changes: true, call: func(ctx context.Context, company, id int64) error {
			return r.UpdateShipmentDispatch(ctx, company, id, &one, &one, nil, nil)
		}},
		{name: "shipment with a carrier", table: "shipments", changes: true, call: func(ctx context.Context, company, id int64) error {
			return r.UpdateShipmentDispatch(ctx, company, id, nil, nil, &one, &express)
		}},
		{name: "trip", table: "trips", call: func(ctx context.Context, company, id int64) error {
			_, err := r.GetTrip(ctx, company, id)
			return err
		}},
		{name: "trip status", table: "trips", changes: true, call: func(ctx context.Context, company, id int64) error {
			return r.UpdateTripStatus(ctx, company, id, logistics.TripStatusCancelled)
		}},
		{name: "trip status at a time", table: "trips", changes: true, call: func(ctx context.Context, company, id int64) error {
			return r.UpdateTripStatusAt(ctx, company, id, logistics.TripStatusCompleted, now)
		}},
		{name: "route optimization job", table: "logistics_route_optimization_jobs", insert: job, call: func(ctx context.Context, company, id int64) error {
			_, err := r.GetRouteOptimizationJob(ctx, company, id)
			return err
		}},
		{name: "route optimization job status", table: "logistics_route_optimization_jobs", insert: job, changes: true, call: func(ctx context.Context, company, id int64) error {
			return r.UpdateRouteOptimizationJobStatus(ctx, company, id, "FAILED", "suite", &now)
		}},
	}
}
