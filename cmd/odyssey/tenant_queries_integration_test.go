//go:build integration

package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/accounting/journals"
	"github.com/odyssey-erp/odyssey-erp/internal/accounting/mappings"
	"github.com/odyssey-erp/odyssey-erp/internal/accounting/periods"
	"github.com/odyssey-erp/odyssey-erp/internal/ap"
	"github.com/odyssey-erp/odyssey-erp/internal/app"
	"github.com/odyssey-erp/odyssey-erp/internal/approvals"
	"github.com/odyssey-erp/odyssey-erp/internal/ar"
	"github.com/odyssey-erp/odyssey-erp/internal/boardpack"
	periodclose "github.com/odyssey-erp/odyssey-erp/internal/close"
	"github.com/odyssey-erp/odyssey-erp/internal/connectors"
	"github.com/odyssey-erp/odyssey-erp/internal/crm"
	"github.com/odyssey-erp/odyssey-erp/internal/delivery/orders"
	"github.com/odyssey-erp/odyssey-erp/internal/distribution"
	"github.com/odyssey-erp/odyssey-erp/internal/documents"
	"github.com/odyssey-erp/odyssey-erp/internal/elimination"
	"github.com/odyssey-erp/odyssey-erp/internal/finance/automation"
	"github.com/odyssey-erp/odyssey-erp/internal/finance/bankfeeds"
	"github.com/odyssey-erp/odyssey-erp/internal/finance/credits"
	"github.com/odyssey-erp/odyssey-erp/internal/finance/forecasting"
	"github.com/odyssey-erp/odyssey-erp/internal/finance/treasury"
	"github.com/odyssey-erp/odyssey-erp/internal/freight"
	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/integration"
	"github.com/odyssey-erp/odyssey-erp/internal/inventory"
	"github.com/odyssey-erp/odyssey-erp/internal/logistics"
	"github.com/odyssey-erp/odyssey-erp/internal/masterdata/branches"
	"github.com/odyssey-erp/odyssey-erp/internal/masterdata/categories"
	"github.com/odyssey-erp/odyssey-erp/internal/masterdata/products"
	mdshared "github.com/odyssey-erp/odyssey-erp/internal/masterdata/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/masterdata/suppliers"
	"github.com/odyssey-erp/odyssey-erp/internal/payroll"
	"github.com/odyssey-erp/odyssey-erp/internal/procurement"
	"github.com/odyssey-erp/odyssey-erp/internal/procurement/sourcing"
	"github.com/odyssey-erp/odyssey-erp/internal/qms"
	"github.com/odyssey-erp/odyssey-erp/internal/reporting"
	salesorders "github.com/odyssey-erp/odyssey-erp/internal/sales/orders"
	"github.com/odyssey-erp/odyssey-erp/internal/sales/quotations"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/signin"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
	"github.com/odyssey-erp/odyssey-erp/internal/tax"
	"github.com/odyssey-erp/odyssey-erp/internal/variance"
)

// ownedLookup is a method of a repository that takes the id of a record of table together
// with the company it is wanted for.
type ownedLookup struct {
	name, table string
	where       string // of the record to take, when not every one will do
	insert      string // makes a record when the demo data has none
	prepare     string // what else the record needs, and keeps
	call        func(ctx context.Context, company, id int64) error
	owner       string // whose the record is, when its table does not say it
	changes     bool   // the record
	shows       string // what of the record $1 changes, unless it is its own row
	missing     error  // what another company is told, when it could fail for other reasons as well
	silent      string // why it is no error that nothing has changed
}

// found is a lookup of which only the error counts.
func found[T any](get func(ctx context.Context, company, id int64) (T, error)) func(context.Context, int64, int64) error {
	return func(ctx context.Context, company, id int64) error {
		_, err := get(ctx, company, id)
		return err
	}
}

// some is a lookup that finds nothing without an error.
func some[T comparable](get func(ctx context.Context, company, id int64) (T, error)) func(context.Context, int64, int64) error {
	return func(ctx context.Context, company, id int64) error {
		var none T
		if found, err := get(ctx, company, id); err != nil || found != none {
			return err
		}
		return pgx.ErrNoRows
	}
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
			// The id of a record is not that of its company, or parameters in the wrong order would find it as well.
			_, err := pool.Exec(ctx, `SELECT setval(s, GREATEST(nextval(s), 1000)) FROM (SELECT pg_get_serial_sequence($1, 'id')::regclass AS s) x WHERE s IS NOT NULL`, c.table)
			require.NoError(t, err)
			if c.prepare != "" {
				_, err := pool.Exec(ctx, c.prepare)
				require.NoError(t, err)
			}
			whose := cmp.Or(c.owner, "company_id")
			record := `SELECT id, ` + whose + ` FROM ` + c.table + ` WHERE ` + whose + ` <> id`
			if c.where != "" {
				record += ` AND ` + c.where
			}
			if err := pool.QueryRow(ctx, record+` ORDER BY id LIMIT 1`).Scan(&id, &owner); err != nil {
				require.ErrorIs(t, err, pgx.ErrNoRows, record)
				require.NotEmpty(t, c.insert, "the demo data has no record of "+c.table)
				require.NoError(t, pool.QueryRow(ctx, c.insert+` RETURNING id, `+whose).Scan(&id, &owner))
				t.Cleanup(func() { _, _ = pool.Exec(ctx, `DELETE FROM `+c.table+` WHERE id=$1`, id) })
			}
			require.NoError(t, pool.QueryRow(ctx, `SELECT id FROM companies WHERE id NOT IN ($1, $2) ORDER BY id LIMIT 1`, owner, id).Scan(&other))

			state := func() (row string) {
				t.Helper()
				err := pool.QueryRow(ctx, cmp.Or(c.shows, `SELECT to_jsonb(t)::text FROM `+c.table+` t WHERE id=$1`), id).Scan(&row)
				if errors.Is(err, pgx.ErrNoRows) {
					return "gone"
				}
				require.NoError(t, err)
				return row
			}
			before := state()
			require.NotEqual(t, "gone", before)
			err = c.call(ctx, other, id)
			require.Equal(t, before, state(), "another company has changed the record")
			if c.silent == "" {
				require.Error(t, err, "another company finds the record")
				if c.missing != nil {
					require.ErrorIs(t, err, c.missing)
				}
			}
			require.NoError(t, c.call(ctx, owner, id), "its own company does not find it")
			if c.changes {
				require.NotEqual(t, before, state(), "its own company has not changed the record")
			}
		})
	}
}

func ownedLookups(pool *pgxpool.Pool) []ownedLookup {
	var all []ownedLookup
	for _, module := range [][]ownedLookup{
		logisticsLookups(pool),
		freightLookups(pool),
		forecastLookups(pool),
		periodLookups(pool),
		connectionLookups(pool),
		closingLookups(pool),
		masterDataLookups(pool),
		documentLookups(pool),
		treasuryLookups(pool),
		payableLookups(pool),
		purchaseLookups(pool),
		sourcingLookups(pool),
		supplierLookups(pool),
		deliveryLookups(pool),
		receivableLookups(pool),
		taxLookups(pool),
		moneyLookups(pool),
		payrollLookups(pool),
		approvalLookups(pool),
		sellingLookups(pool),
		belongingLookups(pool),
		stockDocumentLookups(pool),
		queuedLookups(pool),
		transferLookups(pool),
		loadLookups(pool),
	} {
		all = append(all, module...)
	}
	return all
}

func logisticsLookups(pool *pgxpool.Pool) []ownedLookup {
	transport := logistics.NewTransport(pool)
	now := time.Now()
	by := func(company int64) logistics.Actor { return logistics.Actor{UserID: 1, CompanyID: company} }
	const (
		// A trip that has not left, with two stops, and one on the road.
		planned = `WITH f AS (SELECT company_id, id, 'SUITE-' || clock_timestamp() AS name FROM fleets ORDER BY id DESC LIMIT 1),
			v AS (INSERT INTO vehicles(company_id, fleet_id, vehicle_registration, license_plate, vehicle_type, created_by) SELECT company_id, id, name, name, 'VAN', 1 FROM f RETURNING id, company_id),
			d AS (INSERT INTO drivers(company_id, driver_code, driver_name, license_number, license_class, created_by) SELECT company_id, name, name, name, 'B', 1 FROM f RETURNING id),
			t AS (INSERT INTO trips(company_id, trip_number, vehicle_id, driver_id, created_by) SELECT v.company_id, f.name, v.id, d.id, 1 FROM f, v, d RETURNING id, company_id)
			INSERT INTO trip_stops(company_id, trip_id, stop_sequence, stop_type, location_city) SELECT t.company_id, t.id, n, 'DELIVERY', 'Bogor' FROM t, generate_series(1, 2) n`
		leaves  = "status = 'PLANNED' AND trip_number LIKE 'SUITE-%'"
		road    = "status = 'IN_PROGRESS'"
		stop    = `SELECT MAX(id) FROM trip_stops WHERE trip_id = $1`
		spent   = `WITH c AS (INSERT INTO trip_costs(company_id, trip_id, kind, amount, spent_on, created_by) SELECT company_id, id, 'TOLL', 5, CURRENT_DATE, 1 FROM trips WHERE status = 'IN_PROGRESS' LIMIT 1 RETURNING id) SELECT id FROM c`
		waiting = "status = 'DRAFT'"
	)
	// with is a call about something that belongs to the trip.
	with := func(find string, do func(ctx context.Context, by logistics.Actor, trip, part int64) error) func(ctx context.Context, company, id int64) error {
		return func(ctx context.Context, company, id int64) error {
			var part int64
			if err := pool.QueryRow(ctx, find, id).Scan(&part); err != nil {
				return nil // fails the test
			}
			return do(ctx, by(company), id, part)
		}
	}
	return []ownedLookup{
		{name: "carrier", table: "carriers", call: found(transport.Carrier)},
		{name: "carrier changed", table: "carriers", changes: true, call: func(ctx context.Context, company, id int64) error {
			_, err := transport.SaveCarrier(ctx, by(company), logistics.Carrier{ID: id, Code: "SUITE", Name: "Suite", Status: "INACTIVE"})
			return err
		}},
		{name: "fleet", table: "fleets", call: found(transport.Fleet)},
		{name: "fleet changed", table: "fleets", changes: true, call: func(ctx context.Context, company, id int64) error {
			_, err := transport.SaveFleet(ctx, by(company), logistics.Fleet{ID: id, Code: "SUITE", Name: "Suite", Type: "OWN", Status: "INACTIVE"})
			return err
		}},
		{name: "vehicle", table: "vehicles", call: found(transport.Vehicle)},
		{name: "vehicle changed", table: "vehicles", where: "status = 'AVAILABLE'", changes: true, call: func(ctx context.Context, company, id int64) error {
			var fleet int64
			if err := pool.QueryRow(ctx, `SELECT COALESCE(MIN(id), 0) FROM fleets WHERE company_id = $1`, company).Scan(&fleet); err != nil {
				return err
			}
			_, err := transport.SaveVehicle(ctx, by(company), logistics.Vehicle{ID: id, FleetID: fleet, Code: "SUITE", Plate: "SUITE", Type: "VAN", Status: "MAINTENANCE"}, "Suite")
			return err
		}},
		{name: "driver", table: "drivers", call: found(transport.Driver)},
		{name: "driver changed", table: "drivers", changes: true, call: func(ctx context.Context, company, id int64) error {
			_, err := transport.SaveDriver(ctx, by(company), logistics.Driver{ID: id, Code: "SUITE", Name: "Suite", Licence: "SUITE", Class: "B", Status: "ON_LEAVE"})
			return err
		}},
		{name: "shipment", table: "shipments", call: found(transport.Shipment)},
		{name: "shipment without an order", table: "shipments", where: waiting, changes: true, call: func(ctx context.Context, company, id int64) error {
			return transport.LinkShipment(ctx, by(company), id, "")
		}},
		{name: "trip", table: "trips", call: found(transport.Trip)},
		{name: "trip planned anew", table: "trips", where: leaves, prepare: planned, changes: true, call: func(ctx context.Context, company, id int64) error {
			var vehicle, driver int64
			if err := pool.QueryRow(ctx, `SELECT COALESCE((SELECT MAX(id) FROM vehicles WHERE company_id = $1), 0), COALESCE((SELECT MAX(id) FROM drivers WHERE company_id = $1), 0)`, company).Scan(&vehicle, &driver); err != nil {
				return err
			}
			return transport.ReplanTrip(ctx, by(company), id, logistics.TripPlan{VehicleID: vehicle, DriverID: driver, Notes: "suite"})
		}},
		{name: "trip with one more stop", table: "trips", where: leaves, prepare: planned, changes: true, call: func(ctx context.Context, company, id int64) error {
			return transport.AddStop(ctx, by(company), id, logistics.NewStop{City: "Solo"})
		}},
		{name: "trip in another order", table: "trips", where: leaves, prepare: planned, changes: true, call: with(stop, transport.StopEarlier)},
		{name: "trip with one stop less", table: "trips", where: leaves, prepare: planned, changes: true, call: with(stop, transport.RemoveStop)},
		{name: "trip that leaves", table: "trips", where: leaves, prepare: planned, changes: true, call: func(ctx context.Context, company, id int64) error {
			return transport.Start(ctx, by(company), id, "", now)
		}},
		{name: "trip cancelled", table: "trips", where: leaves, prepare: planned, changes: true, call: func(ctx context.Context, company, id int64) error {
			return transport.Cancel(ctx, by(company), id, "", "suite")
		}},
		{name: "trip that arrives", table: "trips", where: road, changes: true, call: with(stop, func(ctx context.Context, by logistics.Actor, trip, stop int64) error {
			return transport.Arrive(ctx, by, trip, stop, now)
		})},
		{name: "trip that costs something", table: "trips", where: road, changes: true, call: func(ctx context.Context, company, id int64) error {
			return transport.AddCost(ctx, by(company), id, logistics.TripCost{Kind: "TOLL", Amount: "5", Day: shared.BusinessToday()})
		}},
		{name: "trip that costs less", table: "trips", where: road, prepare: spent, changes: true, call: with(`SELECT MAX(id) FROM trip_costs WHERE trip_id = $1`, transport.RemoveCost)},
		{name: "trip that is back", table: "trips", where: road, changes: true, call: func(ctx context.Context, company, id int64) error {
			return transport.Finish(ctx, by(company), id, "", now, "", "")
		}},
	}
}

func freightLookups(pool *pgxpool.Pool) []ownedLookup {
	r, charges := freight.NewPostgresRepository(sqlc.New(pool)), freightCharges(pool)
	by := func(company int64) freight.Actor { return freight.Actor{UserID: 1, CompanyID: company} }
	step := func(do func(ctx context.Context, by freight.Actor, id int64, seen, reason string) error) func(context.Context, int64, int64) error {
		return func(ctx context.Context, company, id int64) error { return do(ctx, by(company), id, "", "suite") }
	}
	const waits = "status = 'CALCULATED' AND po_id IS NOT NULL"
	return []ownedLookup{
		{name: "freight charge", table: "freight_charges", missing: freight.ErrChargeNotFound, call: found(charges.Get)},
		{name: "goods of a freight charge", table: "freight_charges", where: waits, call: func(ctx context.Context, company, id int64) error {
			_, err := charges.Shares(ctx, freight.Charge{ID: id, Status: "CALCULATED", Purpose: freight.ForGoods, Basis: freight.ByValue, Amount: "5", Currency: "IDR"}, company)
			return err
		}},
		{name: "freight charge posted", table: "freight_charges", where: waits, changes: true, missing: freight.ErrChargeNotFound, call: func(ctx context.Context, company, id int64) error {
			return charges.Post(ctx, by(company), id, "")
		}},
		{name: "freight charge undone", table: "freight_charges", where: "status = 'POSTED'", changes: true, missing: freight.ErrChargeNotFound, call: step(charges.Undo)},
		{name: "freight charge set aside", table: "freight_charges", where: waits, changes: true, missing: freight.ErrChargeNotFound, call: step(charges.SetAside)},
		{name: "freight charge taken up", table: "freight_charges", where: "status = 'CANCELLED'", changes: true, missing: freight.ErrChargeNotFound, call: func(ctx context.Context, company, id int64) error {
			return charges.TakeUp(ctx, by(company), id, "")
		}},
		{name: "freight charge changed", table: "freight_charges", where: waits, changes: true, missing: freight.ErrChargeNotFound, call: func(ctx context.Context, company, id int64) error {
			_, err := charges.Save(ctx, by(company), id, freight.Draft{Source: freight.SourceBill, Purpose: freight.AsExpense, Basis: freight.ByValue, Amount: "7", Currency: "IDR"})
			return err
		}},
		{name: "what an order has led to", table: "pos", missing: freight.ErrChargeNotFound, call: found(charges.Trace)},
		{name: "surcharge deleted", table: "rate_surcharges", changes: true, insert: `WITH c AS (INSERT INTO rate_cards(company_id, carrier_id, origin_city, origin_country, destination_city, destination_country, service_level, base_rate, effective_date, created_by)
				SELECT company_id, id, 'Bogor', 'ID', 'Solo', 'ID', 'STANDARD', 1, CURRENT_DATE, 1 FROM carriers LIMIT 1 RETURNING id, company_id)
			INSERT INTO rate_surcharges(company_id, rate_card_id, surcharge_type, surcharge_name, surcharge_amount, effective_date) SELECT company_id, id, 'FUEL', 'suite', 1, CURRENT_DATE FROM c`, call: r.DeleteRateSurcharge},
	}
}

// freightCharges is the service with the stock and the ledger of the program.
func freightCharges(pool *pgxpool.Pool) *freight.Charges {
	hooks := integration.NewHooks(journals.NewService(journals.NewRepository(pool), nil, nil), periods.NewRepository(pool), mappings.NewRepository(pool))
	return freight.NewCharges(slog.Default(), pool, inventory.NewService(inventory.NewRepository(pool), nil, nil, inventory.ServiceConfig{}, hooks), hooks, nil, freight.NewPostgresRepository(sqlc.New(pool)))
}

func forecastLookups(pool *pgxpool.Pool) []ownedLookup {
	r := forecasting.NewPGRepository(pool)
	return []ownedLookup{
		{name: "forecast run status", table: "forecast_runs", changes: true, insert: `WITH s AS (INSERT INTO forecast_scenarios(company_id, name, policy_version) VALUES (1, 'suite', '1') RETURNING id, company_id)
			INSERT INTO forecast_runs(company_id, scenario_id, status) SELECT company_id, id, 'PENDING' FROM s`, call: func(ctx context.Context, company, id int64) error {
			return r.Fail(ctx, forecasting.ForecastRun{CompanyID: company, ID: id}, "x", time.Now())
		}},
	}
}

// keptByBoth is a month that the company which must not find the row keeps as well.
const keptByBoth = `EXISTS (SELECT 1 FROM accounting_periods own WHERE own.period_id = accounting_periods.period_id
	AND own.company_id = (SELECT MIN(id) FROM companies WHERE id <> accounting_periods.company_id))`

func periodLookups(pool *pgxpool.Pool) []ownedLookup {
	rules, runs := variance.NewRepository(pool), elimination.NewRepository(pool)
	return []ownedLookup{
		{name: "variance rule", table: "variance_rules", call: found(rules.GetRule)},
		{name: "month of a variance", table: "accounting_periods", where: keptByBoth, call: found(rules.LoadAccountingPeriod)},
		{name: "month of an elimination", table: "accounting_periods", where: keptByBoth, call: found(runs.LoadAccountingPeriod)},
	}
}

func connectionLookups(pool *pgxpool.Pool) []ownedLookup {
	commands, feeds := connectors.NewRepository(pool), bankfeeds.NewPGRepository(pool)
	const (
		command = `WITH c AS (INSERT INTO connector_connections(company_id, provider, type, name, secret_ref, status) VALUES (1, 'suite', 'payment', 'suite', '', 'healthy') RETURNING id, company_id)
			INSERT INTO connector_outbox_commands(company_id, connection_id, command_type, correlation_id, payload) SELECT company_id, id, 'suite', 'suite', '{}' FROM c`
		letter = `WITH c AS (INSERT INTO connector_connections(company_id, provider, type, name, secret_ref, status) VALUES (1, 'suite', 'payment', 'letter', '', 'healthy') RETURNING id, company_id),
			command AS (INSERT INTO connector_outbox_commands(company_id, connection_id, command_type, correlation_id, payload, state) SELECT company_id, id, 'suite', 'letter', '{}', 'dead_letter' FROM c RETURNING id, company_id, connection_id)
			INSERT INTO connector_dead_letter_events(command_id, company_id, connection_id, command_type, correlation_id, attempts, error_message) SELECT id, company_id, connection_id, 'suite', 'letter', 5, 'suite' FROM command`
		feed = `INSERT INTO bank_connections(company_id, provider_id, connection_ref) VALUES (1, 'suite', 'suite')`
	)
	return []ownedLookup{
		{name: "command claimed", table: "connector_outbox_commands", insert: command, call: found(commands.ClaimOutboxCommand)},
		{name: "command state", table: "connector_outbox_commands", insert: command, call: func(ctx context.Context, company, id int64) error {
			return commands.UpdateOutboxCommandState(ctx, connectors.OutboxCommandStateUpdate{CompanyID: company, ID: id, State: "completed", NextAttempt: time.Now()})
		}},
		{name: "letter that somebody was told about", table: "connector_dead_letter_events", insert: letter, changes: true, silent: "somebody may have sent it again meanwhile", call: func(ctx context.Context, company, id int64) error {
			return commands.MarkConnectorDeadLetterAlerted(ctx, company, id, time.Now())
		}},
		{name: "bank connection", table: "bank_connections", insert: feed, call: found(feeds.GetBankConnection)},
		{name: "bank connection status", table: "bank_connections", insert: feed, changes: true, call: func(ctx context.Context, company, id int64) error {
			return feeds.UpdateBankConnectionStatus(ctx, bankfeeds.UpdateBankConnectionStatusInput{CompanyID: company, ID: id, Status: "DISABLED", HealthStatus: "UNKNOWN"})
		}},
		{name: "bank account of a feed", table: "bank_accounts", call: found(feeds.GetBankAccount)},
	}
}

func closingLookups(pool *pgxpool.Pool) []ownedLookup {
	runs, packs := periodclose.NewRepository(pool), boardpack.NewRepository(pool)
	// inTx runs what needs a transaction in one of its own, and keeps it, so that a change shows.
	inTx := func(call func(ctx context.Context, tx pgx.Tx, company, id int64) error) func(context.Context, int64, int64) error {
		return func(ctx context.Context, company, id int64) error {
			return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error { return call(ctx, tx, company, id) })
		}
	}
	return []ownedLookup{
		{name: "month", table: "accounting_periods", call: found(runs.LoadPeriod)},
		{name: "month locked", table: "accounting_periods", call: inTx(func(ctx context.Context, tx pgx.Tx, company, id int64) error {
			_, err := runs.LoadPeriodForUpdate(ctx, tx, company, id)
			return err
		})},
		{name: "month closed", table: "accounting_periods", where: "status = 'OPEN'", changes: true, call: inTx(func(ctx context.Context, tx pgx.Tx, company, id int64) error {
			return runs.UpdatePeriodStatus(ctx, tx, company, id, periodclose.PeriodStatusSoftClosed, 1)
		})},
		{name: "close run", table: "period_close_runs", call: found(runs.LoadCloseRunWithChecklist)},
		{name: "close run locked", table: "period_close_runs", call: inTx(func(ctx context.Context, tx pgx.Tx, company, id int64) error {
			_, err := runs.LoadCloseRunForUpdate(ctx, tx, company, id)
			return err
		})},
		{name: "close run status", table: "period_close_runs", changes: true, call: inTx(func(ctx context.Context, tx pgx.Tx, company, id int64) error {
			return runs.UpdateRunStatus(ctx, tx, company, id, periodclose.RunStatusCompleted)
		})},
		{name: "board pack", table: "board_packs", call: found(packs.GetBoardPack)},
		{name: "board pack begun", table: "board_packs", insert: boardPack, where: "status = 'PENDING'", changes: true, silent: "a second attempt goes on with one that is in progress", call: packs.MarkInProgress},
		{name: "board pack ready", table: "board_packs", changes: true, call: func(ctx context.Context, company, id int64) error {
			return packs.MarkReady(ctx, company, id, "/suite.pdf", 1, nil, time.Now(), nil)
		}},
		{name: "board pack failed", table: "board_packs", changes: true, call: func(ctx context.Context, company, id int64) error {
			return packs.MarkFailed(ctx, company, id, "suite")
		}},
		{name: "month of a board pack", table: "accounting_periods", call: found(packs.GetPeriod)},
		{name: "balances of the month of a board pack", table: "accounting_periods", where: "end_date = (SELECT MAX(end_date) FROM accounting_periods)", call: func(ctx context.Context, company, id int64) error {
			balances, err := packs.AggregateAccountBalances(ctx, company, id)
			if err == nil && len(balances) == 0 {
				return pgx.ErrNoRows
			}
			return err
		}},
	}
}

// masterDataLookups ask in the name of the owner of the record: for anybody else shared.Find,
// which reads the scope of the request, refuses before the query runs.
func masterDataLookups(pool *pgxpool.Pool) []ownedLookup {
	asOwner := func(table string, call func(ctx context.Context, company, id int64) error) func(context.Context, int64, int64) error {
		return func(ctx context.Context, company, id int64) error {
			var owner int64
			if err := pool.QueryRow(ctx, `SELECT company_id FROM `+table+` WHERE id=$1`, id).Scan(&owner); err != nil {
				return nil // fails the test
			}
			return call(mdshared.WithScope(ctx, mdshared.Scope{CompanyID: owner, Companies: []int64{owner}}), company, id)
		}
	}
	branch, category, supplier := branches.NewRepository(pool), categories.NewRepository(pool), suppliers.NewRepository(pool)
	const own = `INSERT INTO categories(company_id, code, name) VALUES (1, 'SUITE', 'Suite')`
	return []ownedLookup{
		{name: "branch", table: "branches", call: asOwner("branches", found(branch.Get))},
		{name: "branch changed", table: "branches", changes: true, call: asOwner("branches", func(ctx context.Context, company, id int64) error {
			return branch.Update(ctx, id, branches.Branch{CompanyID: company, Code: "X", Name: "X"})
		})},
		{name: "category", table: "categories", insert: own, call: asOwner("categories", found(category.Get))},
		{name: "category changed", table: "categories", insert: own, changes: true, call: asOwner("categories", func(ctx context.Context, company, id int64) error {
			return category.Update(ctx, company, id, categories.Category{Code: "X", Name: "X"})
		})},
		{name: "supplier", table: "suppliers", call: asOwner("suppliers", found(supplier.Get))},
		{name: "supplier changed", table: "suppliers", changes: true, call: asOwner("suppliers", func(ctx context.Context, company, id int64) error {
			return supplier.Update(ctx, company, id, suppliers.Supplier{Code: "X", Name: "X"})
		})},
	}
}

func documentLookups(pool *pgxpool.Pool) []ownedLookup {
	r := documents.NewRepository(pool)
	texts := documents.NewService(r, &watchedStore{})
	texts.ReadTexts(func(context.Context, int64, int64, int) error { return nil })
	reviewed := documents.NewService(r, nil)
	reviewed.Control(&signin.Checker{}, true)
	// somebody who may review the version of a step, and is not its author
	reviewer := func(ctx context.Context, step int64) (version, person int64, err error) {
		var company int64
		if err = pool.QueryRow(ctx, `SELECT document_version_id, company_id FROM document_review_steps WHERE id = $1`, step).Scan(&version, &company); err != nil {
			return 0, 0, err
		}
		people, err := reviewed.Reviewers(ctx, company, version)
		if err != nil || len(people) == 0 {
			return 0, 0, errors.Join(errors.New("nobody may review it"), err)
		}
		return version, people[0].ID, nil
	}
	const (
		newest = `NOT EXISTS (SELECT 1 FROM document_versions n WHERE n.document_id = document_versions.document_id AND n.version_number > document_versions.version_number)
			AND EXISTS (SELECT 1 FROM documents d WHERE d.id = document_versions.document_id AND d.status <> 'ARCHIVED') AND disposed_at IS NULL`
		draft     = newest + ` AND NOT EXISTS (SELECT 1 FROM document_reviews r WHERE r.document_version_id = document_versions.id)`
		open      = `UPDATE document_versions SET status = 'UNDER_REVIEW' WHERE id = (SELECT id FROM document_versions WHERE ` + newest + ` ORDER BY id LIMIT 1)`
		waits     = `INSERT INTO document_review_steps(company_id, document_version_id, step_order, name, reviewer_user_id, turn) SELECT company_id, id, 90 + (SELECT COUNT(*) FROM document_review_steps), 'suite', created_by, 1 FROM document_versions WHERE status = 'UNDER_REVIEW' ORDER BY id LIMIT 1`
		remark    = `INSERT INTO document_comments(company_id, document_version_id, body, written_by) SELECT company_id, id, 'suite', 1 FROM document_versions WHERE ` + newest + ` ORDER BY id LIMIT 1`
		step      = `INSERT INTO document_review_steps(company_id, document_version_id, step_order, name) SELECT company_id, id, 9, 'suite' FROM document_versions LIMIT 1`
		job       = `INSERT INTO doc_ocr_jobs(company_id, document_version_id, blob_id, status) SELECT company_id, id, blob_id, 'PENDING' FROM document_versions LIMIT 1`
		session   = `INSERT INTO doc_collaboration_sessions(company_id, document_version_id, session_token, host_user_id, expires_at) SELECT company_id, id, 'suite', 1, NOW() FROM document_versions LIMIT 1`
		challenge = `INSERT INTO document_signature_challenges(challenge_id, company_id, document_version_id, signer_id, meaning, policy_version, expiry) SELECT gen_random_uuid(), company_id, id, 1, 'suite', 1, NOW() FROM document_versions LIMIT 1`
		link      = `INSERT INTO document_links(company_id, document_version_id, target_module, target_id, target_company_id, link_type, created_by) SELECT company_id, id, 'SUITE', 1, company_id, 'REFERENCE', 1 FROM document_versions LIMIT 1`
	)
	return []ownedLookup{
		{name: "document classification", table: "document_classifications", call: found(r.GetClassification)},
		{name: "document category", table: "document_categories", call: found(r.GetCategory)},
		{name: "document", table: "documents", call: found(r.GetDocument)},
		{name: "document changed", table: "documents", changes: true, call: func(ctx context.Context, company, id int64) error {
			_, err := r.UpdateDocument(ctx, company, id, documents.UpdateDocumentRequest{Title: "X", ClassificationID: &id, OwnerID: &id, ActorID: 1})
			return err
		}},
		{name: "document archived", table: "documents", where: "status <> 'ARCHIVED'", changes: true, call: func(ctx context.Context, company, id int64) error {
			return r.DeleteDocument(ctx, company, id, 1)
		}},
		{name: "current version of a document", table: "documents", changes: true, call: func(ctx context.Context, company, id int64) error {
			return r.SetCurrentVersion(ctx, company, id, id)
		}},
		{name: "document version", table: "document_versions", call: found(r.GetDocumentVersion)},
		{name: "latest version of a document", table: "documents", where: "EXISTS (SELECT 1 FROM document_versions v WHERE v.document_id = documents.id)", call: found(r.GetLatestVersion)},
		{name: "time for which a version is kept", table: "document_versions", prepare: `INSERT INTO retention_policies(company_id, code, name, retention_period_days, trigger_event, active, created_by) SELECT company_id, 'SUITE', 'Suite', 1, 'CREATION', TRUE, 1 FROM document_versions ORDER BY id LIMIT 1`, call: documents.NewService(r, nil).ApplyRetention},
		{name: "signature begun", table: "document_signature_challenges", insert: challenge, call: func(ctx context.Context, company, id int64) error {
			var challenge string
			if err := pool.QueryRow(ctx, `SELECT challenge_id::text FROM document_signature_challenges WHERE id = $1`, id).Scan(&challenge); err != nil {
				return err
			}
			_, err := r.GetSignatureChallenge(ctx, company, challenge)
			return err
		}},
		{name: "document version locked", table: "document_versions", call: func(ctx context.Context, company, id int64) error {
			_, _, err := r.LockVersionStatus(ctx, company, id)
			return err
		}},
		{name: "document version status", table: "document_versions", changes: true, call: func(ctx context.Context, company, id int64) error {
			_, err := r.SetVersionStatus(ctx, company, id, documents.StatusRejected, 1)
			return err
		}},
		{name: "blob", table: "storage_blobs", call: found(r.GetBlob)},
		{name: "document link", table: "document_links", insert: link, changes: true, call: r.DeleteLink},
		{name: "review step", table: "document_review_steps", insert: step, call: found(r.GetReviewStep)},
		{name: "review step status", table: "document_review_steps", insert: step, changes: true, call: func(ctx context.Context, company, id int64) error {
			return r.UpdateReviewStepStatus(ctx, company, id, "APPROVED", 1)
		}},
		{name: "review asked for", table: "document_versions", where: draft + ` AND status = 'DRAFT'`, prepare: `UPDATE document_versions SET status = 'DRAFT' WHERE id = (SELECT id FROM document_versions WHERE ` + draft + ` ORDER BY id LIMIT 1)`, changes: true, call: func(ctx context.Context, company, id int64) error {
			return reviewed.AskForReview(ctx, company, id, 1, documents.ReviewPlan{})
		}},
		{name: "review of a version", table: "document_versions", call: func(ctx context.Context, company, id int64) error {
			_, err := reviewed.ReviewOf(ctx, documents.Viewer{UserID: 1, CompanyID: company}, documents.DocumentVersion{ID: id})
			return err
		}},
		{name: "review passed on", table: "document_review_steps", where: "turn = 1 AND status = 'PENDING'", prepare: open, insert: waits, changes: true, call: func(ctx context.Context, company, id int64) error {
			version, person, err := reviewer(ctx, id)
			if err != nil {
				return err
			}
			return reviewed.PassOn(ctx, documents.Viewer{UserID: 1, CompanyID: company, Admin: true}, version, id, person, "")
		}},
		{name: "review decided", table: "document_review_steps", where: "status = 'PENDING' AND name = 'anybody'", prepare: open, insert: strings.Replace(waits, "'suite', created_by, 1", "'anybody', NULL, 1", 1), changes: true, call: func(ctx context.Context, company, id int64) error {
			version, person, err := reviewer(ctx, id)
			if err != nil {
				return err
			}
			_, err = reviewed.RecordReviewDecision(ctx, documents.ReviewDecisionRequest{CompanyID: company, DocumentVersionID: version, StepID: id, ReviewerID: person, Decision: "REJECTED", Comments: "suite"})
			return err
		}},
		{name: "comment added", table: "document_versions", where: newest, changes: true, shows: `SELECT COUNT(*)::text FROM document_comments WHERE document_version_id = $1`, call: func(ctx context.Context, company, id int64) error {
			return reviewed.Comment(ctx, company, id, 1, documents.NewComment{Body: "suite"})
		}},
		{name: "comment settled", table: "document_comments", insert: remark, changes: true, call: func(ctx context.Context, company, id int64) error {
			var document int64
			if err := pool.QueryRow(ctx, `SELECT v.document_id FROM document_comments c JOIN document_versions v ON v.id = c.document_version_id WHERE c.id = $1`, id).Scan(&document); err != nil {
				return err
			}
			_, err := reviewed.Settle(ctx, company, document, id, 1, true)
			return err
		}},
		{name: "comments on a version", table: "document_versions", where: "EXISTS (SELECT 1 FROM document_comments c WHERE c.document_version_id = document_versions.id AND c.settled_at IS NULL)", prepare: remark, call: func(ctx context.Context, company, id int64) error {
			open, _, err := reviewed.CommentsOn(ctx, company, id)
			if err == nil && len(open) == 0 {
				err = documents.ErrCommentGone
			}
			return err
		}},
		{name: "recognition job", table: "doc_ocr_jobs", insert: job, call: found(r.GetOCRJob)},
		{name: "recognition job carried out", table: "doc_ocr_jobs", insert: job, changes: true, call: func(ctx context.Context, company, id int64) error {
			return texts.ProcessOCRJob(ctx, company, id, true)
		}},
		{name: "text of a version asked for", table: "document_versions", where: "blob_id IS NOT NULL AND disposed_at IS NULL", changes: true, shows: `SELECT COUNT(*)::text FROM doc_ocr_jobs WHERE document_version_id = $1`, call: func(ctx context.Context, company, id int64) error {
			_, err := texts.InitiateOCRJob(ctx, company, id, 1)
			return err
		}},
		{name: "text of a version", table: "document_versions", prepare: `INSERT INTO doc_search_indices(document_id, document_version_id, title, content) SELECT document_id, id, 'suite', 'suite' FROM document_versions ON CONFLICT DO NOTHING`, call: func(ctx context.Context, company, id int64) error {
			pages, err := texts.TextOf(ctx, company, id, 1, 1, "", "", "")
			if err == nil && len(pages) == 0 {
				err = documents.ErrDocumentVersionNotFound
			}
			return err
		}},
		{name: "collaboration session", table: "doc_collaboration_sessions", insert: session, call: found(r.GetCollaborationSession)},
	}
}

func treasuryLookups(pool *pgxpool.Pool) []ownedLookup {
	somebody := int64(1) // the trail names who did it
	r := treasury.NewPGRepository(pool)
	batch := func(status string) string {
		return `INSERT INTO treasury_payment_batches(company_id, reference_code, currency, proposed_by, status) VALUES (1, 'suite', 'IDR', 1, '` + status + `')`
	}
	const (
		account = `INSERT INTO treasury_supplier_bank_accounts(company_id, supplier_id, bank_name, account_number, currency, effective_from, created_by)
			SELECT company_id, id, 'suite', '1', 'IDR', NOW(), 1 FROM suppliers WHERE company_id IS NOT NULL LIMIT 1`
	)
	return []ownedLookup{
		{name: "account of a supplier", table: "treasury_supplier_bank_accounts", insert: account, call: found(r.GetSupplierBankAccount)},
		{name: "account of a supplier verified", table: "treasury_supplier_bank_accounts", insert: account, changes: true, call: func(ctx context.Context, company, id int64) error {
			_, err := r.ChangeSupplierBankAccount(ctx, treasury.SupplierBankAccountChange{Was: treasury.SupplierBankAccount{ID: id, CompanyID: company, VerificationStatus: "UNVERIFIED", HoldPayments: true}, VerificationStatus: "VERIFIED"})
			return err
		}},
		{name: "payment batch", table: "treasury_payment_batches", insert: batch("DRAFT"), call: found(r.GetPaymentBatch)},
		{name: "payment batch status", table: "treasury_payment_batches", insert: batch("DRAFT"), changes: true, call: func(ctx context.Context, company, id int64) error {
			_, err := r.UpdatePaymentBatchStatus(ctx, treasury.PaymentBatchStatusUpdate{CompanyID: company, ID: id, Was: "DRAFT", Revision: 1, Status: "PENDING_APPROVAL"})
			return err
		}},
		{name: "payment batch released", table: "treasury_payment_batches", insert: batch("PROCESSING"), changes: true, silent: "a batch of which something went out stays as it is", call: r.ReleasePaymentBatch},
		{name: "payment batch total", table: "treasury_payment_batches", insert: batch("DRAFT"), changes: true, call: func(ctx context.Context, company, id int64) error {
			_, err := r.UpdatePaymentBatchTotal(ctx, treasury.PaymentBatchTotalUpdate{CompanyID: company, ID: id, TotalAmount: treasury.MustParseAmount("1")})
			return err
		}},
		{name: "payment batch exported", table: "treasury_payment_batches", insert: batch("APPROVED"), changes: true, call: func(ctx context.Context, company, id int64) error {
			_, err := r.UpdatePaymentBatchExport(ctx, treasury.PaymentBatchExportUpdate{CompanyID: company, ID: id, ExportedFileHash: "suite", ExportedBy: &somebody, ExpectedRevisionNumber: 1})
			return err
		}},
		{name: "payment batch settled", table: "treasury_payment_batches", insert: batch("EXPORTED"), changes: true, call: func(ctx context.Context, company, id int64) error {
			_, err := r.UpdatePaymentBatchSettlement(ctx, treasury.PaymentBatchSettlementUpdate{CompanyID: company, ID: id, SettledBy: &somebody})
			return err
		}},
	}
}

func payableLookups(pool *pgxpool.Pool) []ownedLookup {
	r := ap.NewRepository(pool)
	inTx := func(call func(ctx context.Context, tx ap.TxRepository, company, id int64) error) func(context.Context, int64, int64) error {
		return func(ctx context.Context, company, id int64) error {
			return r.WithTx(ctx, func(ctx context.Context, tx ap.TxRepository) error { return call(ctx, tx, company, id) })
		}
	}
	return []ownedLookup{
		{name: "invoice of a supplier", table: "ap_invoices", call: found(r.GetAPInvoice)},
		{name: "invoice of a supplier with its lines", table: "ap_invoices", call: found(r.GetAPInvoiceWithDetails)},
		{name: "payment to a supplier", table: "ap_payments", call: found(r.GetAPPaymentWithDetails)},
		{name: "standing of an invoice", table: "ap_invoices", where: "EXISTS (SELECT 1 FROM ap_matching_runs m WHERE m.ap_invoice_id = ap_invoices.id)", prepare: `INSERT INTO ap_matching_runs(ap_invoice_id, status, invoice_total, action_recommended) SELECT id, 'MATCHED', total, 'POST' FROM ap_invoices WHERE id <> company_id ORDER BY id LIMIT 1`, call: some(r.Standing)},
		{name: "invoice of a supplier posted", table: "ap_invoices", insert: supplierInvoice, where: "status = 'DRAFT'", changes: true, call: inTx(func(ctx context.Context, tx ap.TxRepository, company, id int64) error {
			return tx.PostAPInvoice(ctx, ap.PostAPInvoiceInput{CompanyID: company, InvoiceID: id, PostedBy: 1})
		})},
		{name: "invoice of a supplier void", table: "ap_invoices", insert: supplierInvoice, where: "status = 'DRAFT'", changes: true, call: inTx(func(ctx context.Context, tx ap.TxRepository, company, id int64) error {
			return tx.VoidAPInvoice(ctx, ap.VoidAPInvoiceInput{CompanyID: company, InvoiceID: id, VoidedBy: 1, VoidReason: "suite"})
		})},
		{name: "invoice of a supplier paid", table: "ap_invoices", insert: supplierInvoice, where: "status = 'DRAFT'", changes: true, call: inTx(func(ctx context.Context, tx ap.TxRepository, company, id int64) error {
			return tx.UpdateAPStatus(ctx, company, id, ap.APStatusPaid)
		})},
	}
}

func purchaseLookups(pool *pgxpool.Pool) []ownedLookup {
	r := procurement.NewRepository(pool)
	inTx := func(call func(ctx context.Context, tx procurement.TxRepository, company, id int64) error) func(context.Context, int64, int64) error {
		return func(ctx context.Context, company, id int64) error {
			return r.WithTx(ctx, func(ctx context.Context, tx procurement.TxRepository) error { return call(ctx, tx, company, id) })
		}
	}
	const (
		receipt = `INSERT INTO grns(company_id, number, supplier_id, warehouse_id, status, received_at) SELECT company_id, 'SUITE', supplier_id, warehouse_id, 'DRAFT', NOW() FROM grns WHERE company_id IS NOT NULL LIMIT 1`
		back    = `INSERT INTO goods_return_grns(company_id, number, supplier_id, grn_id, warehouse_id, return_date, status, reason, created_by) SELECT company_id, 'SUITE', supplier_id, id, warehouse_id, CURRENT_DATE, 'DRAFT', 'suite', 1 FROM grns WHERE company_id IS NOT NULL LIMIT 1`
	)
	return []ownedLookup{
		{name: "purchase request", table: "prs", call: func(ctx context.Context, company, id int64) error {
			_, _, err := r.GetPR(ctx, company, id)
			return err
		}},
		{name: "purchase order", table: "pos", call: func(ctx context.Context, company, id int64) error {
			_, _, err := r.GetPO(ctx, company, id)
			return err
		}},
		{name: "purchase order approved", table: "pos", changes: true, call: inTx(func(ctx context.Context, tx procurement.TxRepository, company, id int64) error {
			return tx.SetPOApproval(ctx, company, id, 1, time.Now())
		})},
		{name: "receipt", table: "grns", call: func(ctx context.Context, company, id int64) error {
			_, _, err := r.GetGRN(ctx, company, id)
			return err
		}},
		{name: "currency of a receipt", table: "grns", call: func(ctx context.Context, company, id int64) error {
			_, _, err := r.GRNCurrencies(ctx, id, company)
			return err
		}},
		{name: "receipt cancelled", table: "grns", where: "status = 'DRAFT'", insert: receipt, changes: true, call: inTx(func(ctx context.Context, tx procurement.TxRepository, company, id int64) error {
			return tx.CancelGRN(ctx, id, company)
		})},
		{name: "receipt posted", table: "grns", where: "status = 'DRAFT'", insert: receipt, changes: true, call: inTx(func(ctx context.Context, tx procurement.TxRepository, company, id int64) error {
			return tx.PostGRNHeader(ctx, id, company, fx.FXQuote{})
		})},
		{name: "return to a supplier", table: "goods_return_grns", call: func(ctx context.Context, company, id int64) error {
			_, _, err := r.GetGoodsReturnGRN(ctx, company, id)
			return err
		}},
		{name: "return to a supplier confirmed", table: "goods_return_grns", where: "status = 'DRAFT'", insert: back, changes: true, call: inTx(func(ctx context.Context, tx procurement.TxRepository, company, id int64) error {
			return tx.ConfirmGoodsReturnGRN(ctx, company, id, 1)
		})},
		{name: "return to a supplier cancelled", table: "goods_return_grns", where: "status = 'DRAFT'", insert: back, changes: true, call: inTx(func(ctx context.Context, tx procurement.TxRepository, company, id int64) error {
			return tx.CancelGoodsReturnGRN(ctx, company, id, 1)
		})},
	}
}

func sourcingLookups(pool *pgxpool.Pool) []ownedLookup {
	r, s := procurement.NewContractRepository(pool), procurement.NewSourcingRepository(pool)
	const (
		contract  = `INSERT INTO supplier_contracts(company_id, supplier_id, number, version, status, currency, effective_from, created_by) SELECT company_id, id, 'SUITE' || gen_random_uuid(), 99, '%s', 'IDR', CURRENT_DATE, 1 FROM suppliers WHERE company_id IS NOT NULL ORDER BY id LIMIT 1`
		scorecard = `INSERT INTO supplier_scorecards(company_id, supplier_id, version, period_start, period_end, status, created_by) SELECT company_id, id, 99, CURRENT_DATE - 30, CURRENT_DATE, 'DRAFT', 1 FROM suppliers WHERE company_id IS NOT NULL ORDER BY id LIMIT 1`
		variance  = `INSERT INTO po_contract_variances(company_id, po_id, po_line_id, variance_type, variance_reason) SELECT o.company_id, o.id, l.id, 'NO_CONTRACT', 'suite' FROM pos o JOIN po_lines l ON l.po_id = o.id WHERE o.company_id IS NOT NULL ORDER BY l.id LIMIT 1`
		rfq       = `INSERT INTO rfqs(company_id, number, status, currency, response_due_at, created_by) SELECT id, 'SUITE' || gen_random_uuid(), '%s', 'IDR', NOW(), 1 FROM companies ORDER BY id LIMIT 1`
		asked     = `WITH rfq AS (` + rfq + ` RETURNING id, company_id) `
		bid       = asked + `INSERT INTO rfq_bids(rfq_id, supplier_id, company_id, currency, fx_rate, fx_rate_date, status, created_by) SELECT r.id, s.id, r.company_id, 'IDR', 1, CURRENT_DATE, 'DRAFT', 1 FROM rfq r JOIN LATERAL (SELECT id FROM suppliers WHERE company_id = r.company_id OR company_id IS NULL ORDER BY id LIMIT 1) s ON TRUE`
		award     = asked + `INSERT INTO rfq_awards(rfq_id, company_id, expected_warehouse_id, status, note, created_by) SELECT r.id, r.company_id, w.id, '%s', '', 1 FROM rfq r JOIN LATERAL (SELECT w.id FROM warehouses w JOIN branches b ON b.id = w.branch_id WHERE b.company_id = r.company_id ORDER BY w.id LIMIT 1) w ON TRUE`
	)
	awarded := `WITH rfq AS (` + fmt.Sprintf(rfq, "CLOSED") + ` RETURNING id, company_id),
		asked AS (INSERT INTO rfq_lines(rfq_id, product_id, quantity) SELECT r.id, (SELECT MIN(id) FROM products WHERE company_id IS NULL), 1 FROM rfq r RETURNING id),
		bid AS (INSERT INTO rfq_bids(rfq_id, supplier_id, company_id, currency, fx_rate, fx_rate_date, status, created_by) SELECT r.id, (SELECT MIN(id) FROM suppliers WHERE company_id = r.company_id OR company_id IS NULL), r.company_id, 'IDR', 1, CURRENT_DATE, 'SUBMITTED', 1 FROM rfq r RETURNING id, supplier_id),
		offered AS (INSERT INTO rfq_bid_lines(bid_id, rfq_line_id, quantity, unit_price, unit_price_base) SELECT bid.id, asked.id, 1, 1, 1 FROM bid, asked RETURNING id),
		award AS (INSERT INTO rfq_awards(rfq_id, company_id, expected_warehouse_id, status, note, created_by) SELECT r.id, r.company_id, (SELECT MIN(w.id) FROM warehouses w JOIN branches b ON b.id = w.branch_id WHERE b.company_id = r.company_id), 'APPROVED', '', 1 FROM rfq r RETURNING id)
		INSERT INTO rfq_award_lines(award_id, rfq_line_id, bid_line_id, supplier_id, quantity, unit_price) SELECT award.id, asked.id, offered.id, bid.supplier_id, 1, 1 FROM award, asked, offered, bid`
	return []ownedLookup{
		{name: "contract", table: "supplier_contracts", insert: fmt.Sprintf(contract, "DRAFT"), call: found(r.GetContract)},
		{name: "contract status", table: "supplier_contracts", where: "status = 'DRAFT'", insert: fmt.Sprintf(contract, "DRAFT"), changes: true, call: func(ctx context.Context, company, id int64) error {
			return r.UpdateContractStatus(ctx, company, id, procurement.ContractStatusDraft, procurement.ContractStatusApproval)
		}},
		{name: "contract approved", table: "supplier_contracts", where: "status = 'APPROVAL'", insert: fmt.Sprintf(contract, "APPROVAL"), changes: true, call: func(ctx context.Context, company, id int64) error {
			return r.ApproveContract(ctx, company, id, 1)
		}},
		{name: "contract ended", table: "supplier_contracts", where: "status = 'ACTIVE' AND version = 99", insert: fmt.Sprintf(contract, "ACTIVE"), changes: true, call: r.TerminateContract},
		{name: "scorecard", table: "supplier_scorecards", insert: scorecard, call: found(r.GetScorecard)},
		{name: "scorecard published", table: "supplier_scorecards", insert: scorecard, changes: true, call: func(ctx context.Context, company, id int64) error {
			return r.PublishScorecard(ctx, company, id, 1)
		}},
		{name: "difference from a contract", table: "po_contract_variances", insert: variance, call: found(r.GetPOVariance)},
		{name: "difference from a contract approved", table: "po_contract_variances", insert: variance, changes: true, call: func(ctx context.Context, company, id int64) error {
			return r.ApprovePOVariance(ctx, company, id, 1)
		}},
		{name: "request for prices", table: "rfqs", insert: fmt.Sprintf(rfq, "DRAFT"), call: found(s.GetRFQ)},
		{name: "request for prices issued", table: "rfqs", insert: fmt.Sprintf(rfq, "DRAFT"), changes: true, call: func(ctx context.Context, company, id int64) error {
			return s.UpdateRFQStatus(ctx, company, id, procurement.RFQStatusDraft, procurement.RFQStatusIssued)
		}},
		{name: "bid submitted", table: "rfq_bids", insert: fmt.Sprintf(bid, "ISSUED"), changes: true, call: func(ctx context.Context, company, id int64) error {
			return s.UpdateBidStatus(ctx, company, id, procurement.BidStatusDraft, procurement.BidStatusSubmitted)
		}},
		{name: "award", table: "rfq_awards", insert: fmt.Sprintf(award, "CLOSED", "DRAFT"), call: found(s.GetAward)},
		{name: "award submitted", table: "rfq_awards", insert: fmt.Sprintf(award, "CLOSED", "DRAFT"), changes: true, call: func(ctx context.Context, company, id int64) error {
			return s.SubmitAward(ctx, company, id, func(pgx.Tx) error { return nil })
		}},
		{name: "award rejected", table: "rfq_awards", where: "status = 'APPROVAL'", insert: fmt.Sprintf(award, "CLOSED", "APPROVAL"), changes: true, call: func(ctx context.Context, company, id int64) error {
			return s.UpdateAwardStatus(ctx, company, id, procurement.AwardStatusApproval, procurement.AwardStatusRejected, 1)
		}},
		{name: "award ordered", table: "rfq_awards", where: "status = 'APPROVED'", prepare: awarded, changes: true, shows: `SELECT COUNT(*)::text FROM rfq_award_lines WHERE award_id = $1 AND po_line_id IS NOT NULL`, call: s.GenerateAwardPOs},
	}
}

// supplierLookups are those of the pages of contracts, requests for quotation and scorecards.
func supplierLookups(pool *pgxpool.Pool) []ownedLookup {
	s := sourcing.NewService(pool, nil)
	const (
		contract = `INSERT INTO supplier_contracts(company_id, supplier_id, number, status, currency, effective_from, created_by) SELECT company_id, id, 'SUITE' || gen_random_uuid(), '%s', 'IDR', CURRENT_DATE, 1 FROM suppliers WHERE company_id IS NOT NULL AND is_active ORDER BY id LIMIT 1`
		request  = `INSERT INTO rfqs(company_id, number, status, currency, response_due_at, created_by) SELECT id, 'SUITE' || gen_random_uuid(), '%s', 'IDR', NOW() + INTERVAL '3 days', 1 FROM companies ORDER BY id LIMIT 1`
		monthly  = `INSERT INTO supplier_scorecards(company_id, supplier_id, version, period_start, period_end, month) SELECT company_id, id, 98, '2020-01-01', '2020-01-31', '2020-01-01' FROM suppliers WHERE company_id IS NOT NULL ORDER BY id LIMIT 1`
		waiting  = `INSERT INTO po_contract_variances(company_id, po_id, po_line_id, variance_type, variance_reason) SELECT o.company_id, o.id, l.id, 'NO_CONTRACT', 'suite' FROM pos o JOIN po_lines l ON l.po_id = o.id WHERE o.company_id IS NOT NULL AND o.status = 'APPROVAL' ORDER BY l.id LIMIT 1`
	)
	by := func(company int64) sourcing.Actor { return sourcing.Actor{UserID: 1, CompanyID: company} }
	asked := func(do func(ctx context.Context, by sourcing.Actor, id int64, was string) error) func(context.Context, int64, int64) error {
		return func(ctx context.Context, company, id int64) error {
			var was string
			if err := pool.QueryRow(ctx, `SELECT (EXTRACT(EPOCH FROM updated_at) * 1000000)::bigint::text FROM rfqs WHERE id = $1`, id).Scan(&was); err != nil {
				return err
			}
			return do(ctx, by(company), id, was)
		}
	}
	scored := func(do func(ctx context.Context, by sourcing.Actor, id int64, was string) error) func(context.Context, int64, int64) error {
		return func(ctx context.Context, company, id int64) error {
			var was string
			if err := pool.QueryRow(ctx, `SELECT (EXTRACT(EPOCH FROM updated_at) * 1000000)::bigint::text FROM supplier_scorecards WHERE id = $1`, id).Scan(&was); err != nil {
				return err
			}
			return do(ctx, by(company), id, was)
		}
	}
	step := func(name string) func(context.Context, int64, int64) error {
		return func(ctx context.Context, company, id int64) error {
			var was string
			if err := pool.QueryRow(ctx, `SELECT (EXTRACT(EPOCH FROM updated_at) * 1000000)::bigint::text FROM supplier_contracts WHERE id = $1`, id).Scan(&was); err != nil {
				return err
			}
			return s.MoveContract(ctx, by(company), id, name, was, "suite")
		}
	}
	return []ownedLookup{
		{name: "contract on its page", table: "supplier_contracts", insert: fmt.Sprintf(contract, "DRAFT"), call: found(s.Contract), missing: sourcing.ErrNotFound},
		{name: "contract cancelled on its page", table: "supplier_contracts", where: "status = 'DRAFT'", insert: fmt.Sprintf(contract, "DRAFT"), changes: true, call: step("cancel"), missing: sourcing.ErrNotFound},
		{name: "contract with a new version", table: "supplier_contracts", where: "status = 'ACTIVE' AND number LIKE 'SUITE%'", insert: fmt.Sprintf(contract, "ACTIVE"), changes: true, shows: `SELECT COUNT(*)::text FROM supplier_contracts WHERE replaces_id = $1`, missing: sourcing.ErrNotFound, call: func(ctx context.Context, company, id int64) error {
			_, _, err := s.NewVersion(ctx, by(company), id)
			return err
		}},
		{name: "contract ended on its page", table: "supplier_contracts", where: "status = 'ACTIVE'", insert: fmt.Sprintf(contract, "ACTIVE"), changes: true, call: step("terminate"), missing: sourcing.ErrNotFound},
		{name: "request for quotation on its page", table: "rfqs", insert: fmt.Sprintf(request, "ISSUED"), call: found(s.Request), missing: sourcing.ErrNotFound},
		{name: "request for quotation issued", table: "rfqs", where: "status = 'DRAFT' AND response_due_at > NOW()", insert: fmt.Sprintf(request, "DRAFT"), changes: true, missing: sourcing.ErrNotFound, call: asked(s.Issue)},
		{name: "request for quotation called off", table: "rfqs", where: "status = 'ISSUED'", insert: fmt.Sprintf(request, "ISSUED"), changes: true, missing: sourcing.ErrNotFound, call: asked(func(ctx context.Context, by sourcing.Actor, id int64, was string) error {
			return s.CallOff(ctx, by, id, was, "suite")
		})},
		{name: "scorecard on its page", table: "supplier_scorecards", where: "month IS NOT NULL", insert: monthly, call: found(s.Scorecard), missing: sourcing.ErrNotFound},
		{name: "scorecard judged", table: "supplier_scorecards", where: "month IS NOT NULL AND status = 'DRAFT'", insert: monthly, changes: true, missing: sourcing.ErrNotFound, call: scored(func(ctx context.Context, by sourcing.Actor, id int64, was string) error {
			return s.Judge(ctx, by, id, was, "50", "suite")
		})},
		{name: "scorecard published on its page", table: "supplier_scorecards", where: "month IS NOT NULL AND status = 'DRAFT'", insert: monthly, changes: true, missing: sourcing.ErrNotFound, call: scored(s.PublishScore)},
		{name: "order against its contracts", table: "pos", call: found(s.About), missing: procurement.ErrNoOrder},
		{name: "difference accepted on its page", table: "po_contract_variances", where: "approval_status = 'PENDING' AND EXISTS (SELECT 1 FROM pos o WHERE o.id = po_id AND o.status = 'APPROVAL')", insert: waiting, changes: true, missing: sourcing.ErrNotFound, call: func(ctx context.Context, company, id int64) error {
			var order int64
			if err := pool.QueryRow(ctx, `SELECT po_id FROM po_contract_variances WHERE id = $1`, id).Scan(&order); err != nil {
				return err
			}
			return s.AcceptDifferences(ctx, by(company), order, "suite")
		}},
	}
}

func deliveryLookups(pool *pgxpool.Pool) []ownedLookup {
	r, billed := orders.NewRepository(pool), orders.NewInvoicingAdapter(pool)
	inTx := func(call func(ctx context.Context, tx orders.TxRepository, company, id int64) error) func(context.Context, int64, int64) error {
		return func(ctx context.Context, company, id int64) error {
			return r.WithTx(ctx, func(ctx context.Context, tx orders.TxRepository) error { return call(ctx, tx, company, id) })
		}
	}
	const back = `INSERT INTO return_delivery_orders(company_id, number, customer_id, original_delivery_order_id, warehouse_id, return_date, status, created_by) SELECT company_id, 'SUITE', customer_id, id, warehouse_id, CURRENT_DATE, 'DRAFT', 1 FROM delivery_orders LIMIT 1`
	return []ownedLookup{
		{name: "delivery order", table: "delivery_orders", call: found(r.GetByID)},
		{name: "delivery order with its names", table: "delivery_orders", call: found(r.GetWithDetails)},
		{name: "sales order to deliver", table: "sales_orders", call: found(r.GetSalesOrderDetails)},
		{name: "sales order to deliver in a transaction", table: "sales_orders", call: inTx(func(ctx context.Context, tx orders.TxRepository, company, id int64) error {
			_, err := tx.GetSalesOrderDetails(ctx, company, id)
			return err
		})},
		{name: "return of a delivery", table: "return_delivery_orders", insert: back, call: found(r.GetReturnByID)},
		{name: "delivery order locked", table: "delivery_orders", call: inTx(func(ctx context.Context, tx orders.TxRepository, company, id int64) error {
			_, err := tx.LockDeliveryOrder(ctx, company, id)
			return err
		})},
		{name: "delivery order as it was seen", table: "delivery_orders", call: inTx(func(ctx context.Context, tx orders.TxRepository, company, id int64) error {
			var seen time.Time
			if err := tx.PGXTx().QueryRow(ctx, `SELECT updated_at FROM delivery_orders WHERE id = $1`, id).Scan(&seen); err != nil {
				return err
			}
			return tx.UnchangedSince(ctx, company, id, seen)
		})},
		{name: "delivery order status", table: "delivery_orders", changes: true, call: inTx(func(ctx context.Context, tx orders.TxRepository, company, id int64) error {
			return tx.UpdateStatus(ctx, company, id, []orders.Status{orders.StatusDraft, orders.StatusConfirmed, orders.StatusInTransit, orders.StatusDelivered}, orders.StatusCancelled, nil)
		})},
		{name: "return of a delivery status", table: "return_delivery_orders", changes: true, call: inTx(func(ctx context.Context, tx orders.TxRepository, company, id int64) error {
			return tx.UpdateReturnStatus(ctx, company, id, []orders.ReturnStatus{orders.ReturnStatusDraft, orders.ReturnStatusConfirmed}, orders.ReturnStatusCancelled, nil)
		})},
		{name: "delivery order to invoice", table: "delivery_orders", where: "status = 'DELIVERED'", call: found(billed.GetDeliveryOrderForInvoicing)},
		{name: "return to credit", table: "return_delivery_orders", where: "EXISTS (SELECT 1 FROM return_delivery_order_lines l WHERE l.return_delivery_order_id = return_delivery_orders.id)", call: found(billed.GetReturnForCreditNote)},
		{name: "return of a delivery locked", table: "return_delivery_orders", insert: back, call: inTx(func(ctx context.Context, tx orders.TxRepository, company, id int64) error {
			_, err := tx.LockReturnDeliveryOrder(ctx, company, id)
			return err
		})},
	}
}

func receivableLookups(pool *pgxpool.Pool) []ownedLookup {
	r := ar.NewRepository(pool)
	const draft = `INSERT INTO ar_credit_notes(number, customer_id, ar_invoice_id, currency, reason, subtotal, tax_amount, total, status, created_by) SELECT 'SUITE', customer_id, id, currency, 'suite', 1, 0, 1, 'DRAFT', 1 FROM ar_invoices LIMIT 1`
	return []ownedLookup{
		{name: "invoice of a customer", table: "ar_invoices", call: found(r.GetARInvoice)},
		{name: "invoice of a customer with its lines", table: "ar_invoices", call: found(r.GetARInvoiceWithDetails)},
		{name: "balance of an invoice", table: "ar_invoices", call: func(ctx context.Context, company, id int64) error {
			_, _, _, err := r.GetInvoiceBalance(ctx, company, id)
			return err
		}},
		{name: "left to credit of an invoice", table: "ar_invoices", call: found(r.GetInvoiceCreditAvailable)},
		{name: "invoice of a delivery", table: "delivery_orders", where: "EXISTS (SELECT 1 FROM ar_invoices i WHERE i.delivery_order_id = delivery_orders.id AND i.status IN ('POSTED', 'PAID'))", call: found(r.GetARInvoiceByDelivery)},
		{name: "invoices of a delivery", table: "delivery_orders", where: "EXISTS (SELECT 1 FROM ar_invoices i WHERE i.delivery_order_id = delivery_orders.id AND i.status <> 'VOID')", call: some(r.CountInvoicesByDelivery)},
		{name: "credit note", table: "ar_credit_notes", call: found(r.GetARCreditNote)},
		{name: "credit note with its lines", table: "ar_credit_notes", call: found(r.GetARCreditNoteWithDetails)},
		{name: "credit note void", table: "ar_credit_notes", where: "status = 'DRAFT'", insert: draft, changes: true, call: func(ctx context.Context, company, id int64) error {
			return r.VoidARCreditNote(ctx, company, id, 1, "suite")
		}},
	}
}

func taxLookups(pool *pgxpool.Pool) []ownedLookup {
	r := tax.NewRepository(pool)
	// A document that is found may still lack a setting.
	recorded := func(capture func(ctx context.Context, company, id, actor int64) (tax.Document, error)) func(context.Context, int64, int64) error {
		return func(ctx context.Context, company, id int64) error {
			if _, err := capture(ctx, company, id, 1); err != nil && !errors.Is(err, tax.ErrConfiguration) {
				return err
			}
			return nil
		}
	}
	const (
		note   = `INSERT INTO ap_debit_notes(number, supplier_id, ap_invoice_id, currency, reason, subtotal, tax_amount, total, status, created_by) SELECT 'SUITE', supplier_id, id, currency, 'suite', 1, 0, 1, 'POSTED', 1 FROM ap_invoices LIMIT 1`
		credit = `INSERT INTO ar_credit_notes(number, customer_id, ar_invoice_id, currency, reason, subtotal, tax_amount, total, status, created_by) SELECT 'SUITE', customer_id, id, currency, 'suite', 1, 0, 1, 'POSTED', 1 FROM ar_invoices LIMIT 1`
	)
	const (
		issued   = "source_number LIKE 'SUITE%' AND EXISTS (SELECT 1 FROM v_tax_document_status d WHERE d.id = tax_documents.id AND d.status = 'ISSUED')"
		document = `WITH d AS (INSERT INTO tax_documents(company_id, tax_period_id, source_type, source_id, source_number, source_posted_at, document_kind, direction, issue_date, counterparty_name, counterparty_tax_id, taxable_base, vat_amount, gross_amount, sign, rule_version_id, source_hash, created_by)
				SELECT company_id, id, 'AR_CREDIT_NOTE', -(SELECT COUNT(*) + 1 FROM tax_documents), 'SUITE', NOW(), 'CREDIT_NOTE', 'OUTPUT', CURRENT_DATE, 'suite', '', 100, 11, 111, -1, (SELECT MIN(id) FROM tax_rule_versions), 'suite', 1 FROM tax_periods WHERE status = 'OPEN' ORDER BY id LIMIT 1 RETURNING id, company_id, tax_period_id, source_type, source_id)
			INSERT INTO tax_ledger_entries(company_id, tax_period_id, category, tax_document_id, account_id, source_type, source_id, source_date, taxable_base, tax_amount, sign)
				SELECT company_id, tax_period_id, 'VAT_OUTPUT', id, (SELECT MIN(id) FROM accounts), source_type, source_id, CURRENT_DATE, 100, 11, -1 FROM d`
	)
	sale := `WITH terminal AS (INSERT INTO pos_terminals(company_id, code, name) SELECT id, 'SUITE' || gen_random_uuid(), 'suite' FROM companies ORDER BY id LIMIT 1 RETURNING id, company_id),
		session AS (INSERT INTO pos_sessions(company_id, terminal_id, cashier_id) SELECT company_id, id, 1 FROM terminal RETURNING id, company_id),
		ticket AS (INSERT INTO pos_tickets(company_id, session_id, number, status, completed_at, created_by) SELECT company_id, id, 'SUITE' || gen_random_uuid(), 'REFUNDED', NOW(), 1 FROM session RETURNING id, session_id),
		line AS (INSERT INTO pos_ticket_lines(ticket_id, product_id, quantity, unit_price) SELECT t.id, (SELECT MIN(id) FROM products), 1, 100 FROM ticket t RETURNING id),
		refund AS (INSERT INTO pos_refunds(ticket_id, session_id, cash_amount, reason, created_by) SELECT id, session_id, 100, 'suite', 1 FROM ticket RETURNING id)
		INSERT INTO pos_refund_lines(refund_id, ticket_line_id, quantity, amount, tax_amount) SELECT refund.id, line.id, 1, 100, 0 FROM refund, line`
	return []ownedLookup{
		{name: "tax of an invoice", table: "ar_invoices", where: "status = 'POSTED'", call: recorded(r.CaptureARInvoice)},
		{name: "tax of a credit note", table: "ar_credit_notes", where: "status = 'POSTED'", insert: credit, call: recorded(r.CaptureARCreditNote)},
		{name: "tax of an invoice of a supplier", table: "ap_invoices", where: "status = 'POSTED'", call: recorded(r.CaptureAPInvoice)},
		{name: "tax of a debit note", table: "ap_debit_notes", where: "status = 'POSTED'", insert: note, call: recorded(r.CaptureAPDebitNote)},
		{name: "tax of a refund at the till", table: "pos_tickets", where: "EXISTS (SELECT 1 FROM pos_refunds f WHERE f.ticket_id = pos_tickets.id)", prepare: sale, call: recorded(func(ctx context.Context, company, id, actor int64) (tax.Document, error) {
			var refund int64
			if err := pool.QueryRow(ctx, `SELECT id FROM pos_refunds WHERE ticket_id = $1`, id).Scan(&refund); err != nil {
				return tax.Document{}, err
			}
			return r.CaptureRefund(ctx, company, refund, actor)
		})},
		{name: "tax document cancelled", table: "tax_documents", where: issued, prepare: document, changes: true, shows: `SELECT COALESCE(STRING_AGG(event_type, ' '), '') FROM tax_document_events WHERE tax_document_id = $1`, missing: tax.ErrNotIssued, call: func(ctx context.Context, company, id int64) error {
			return r.CancelDocument(ctx, company, id, 1, "suite")
		}},
		{name: "tax document replaced", table: "tax_documents", where: issued, prepare: document, changes: true, shows: `SELECT COALESCE(STRING_AGG(event_type, ' '), '') FROM tax_document_events WHERE tax_document_id = $1`, missing: tax.ErrNotIssued, call: func(ctx context.Context, company, id int64) error {
			return r.ReplaceDocument(ctx, company, id, id, 1, "suite")
		}},
		{name: "tax of a sale at the till", table: "pos_tickets", where: "completed_at IS NOT NULL AND status IN ('COMPLETED', 'REFUNDED')", prepare: sale, call: recorded(r.CaptureTicket)},
	}
}

func moneyLookups(pool *pgxpool.Pool) []ownedLookup {
	outbox, free := automation.NewOutboxRepository(pool), credits.NewService(pool, nil, nil)
	const command = `INSERT INTO finance_automation_outbox(company_id, topic, aggregate_type, aggregate_id, operation, correlation_id, idempotency_key, status, locked_at, locked_by) SELECT id, 'suite', 'suite', '1', 'suite', 'suite', 'suite', 'PROCESSING', NOW(), 'suite' FROM companies ORDER BY id LIMIT 1`
	return []ownedLookup{
		{name: "command completed", table: "finance_automation_outbox", insert: command, changes: true, call: func(ctx context.Context, company, id int64) error {
			return outbox.Complete(ctx, company, id, "suite")
		}},
		{name: "command failed", table: "finance_automation_outbox", insert: command, changes: true, call: func(ctx context.Context, company, id int64) error {
			_, err := outbox.Fail(ctx, company, id, "suite", errors.New("suite"), time.Now())
			return err
		}},
		{name: "command given up", table: "finance_automation_outbox", insert: command, changes: true, call: func(ctx context.Context, company, id int64) error {
			return outbox.DeadLetter(ctx, company, id, "suite", errors.New("suite"))
		}},
		{name: "free money of a customer", table: "ar_payments", where: "id IN (SELECT id FROM payment_credits WHERE side = 'ar')", call: func(ctx context.Context, company, id int64) error {
			_, err := free.Detail(ctx, credits.Receivable, company, id)
			return err
		}},
		{name: "free money at a supplier", table: "ap_payments", where: "id IN (SELECT id FROM payment_credits WHERE side = 'ap')", call: func(ctx context.Context, company, id int64) error {
			_, err := free.Detail(ctx, credits.Payable, company, id)
			return err
		}},
	}
}

func payrollLookups(pool *pgxpool.Pool) []ownedLookup {
	r := payroll.NewRepository(pool)
	const (
		draft = `WITH period AS (INSERT INTO payroll_periods(company_id, code, starts_on, ends_on, pay_date) SELECT company_id, 'SUITE' || gen_random_uuid(), DATE '2026-09-01', DATE '2026-09-30', DATE '2026-09-25' FROM payroll_runs ORDER BY id LIMIT 1 RETURNING id, company_id)
			INSERT INTO payroll_runs(run_uuid, company_id, period_id, tax_rule_version_id, bpjs_rule_version_id, company_policy_id, status, created_by) SELECT gen_random_uuid(), p.company_id, p.id, o.tax_rule_version_id, o.bpjs_rule_version_id, o.company_policy_id, '%s', 1 FROM period p, (SELECT * FROM payroll_runs ORDER BY id LIMIT 1) o`
		paid = "status = 'POSTED'"
	)
	// calculated makes the run of its own company ready; the periods of the lookups before count as done. Nothing happens
	// for another company.
	calculated := func(ctx context.Context, company, id int64, status string) (string, error) {
		own, err := pool.Exec(ctx, `UPDATE payroll_periods p SET status = CASE WHEN p.id = r.period_id THEN 'OPEN' ELSE 'CLOSED' END FROM payroll_runs r WHERE r.id = $1 AND r.company_id = $2 AND p.company_id = $2 AND p.code LIKE 'SUITE%'`, id, company)
		if err != nil || own.RowsAffected() == 0 {
			return "", err
		}
		if _, err := pool.Exec(ctx, `UPDATE payroll_runs SET status = 'DRAFT' WHERE id = $1`, id); err != nil {
			return "", err
		}
		if _, err := r.Calculate(ctx, company, id); err != nil {
			return "", err
		}
		if _, err := pool.Exec(ctx, `UPDATE payroll_runs SET status = $2 WHERE id = $1`, id, status); err != nil {
			return "", err
		}
		return r.Figures(ctx, id)
	}
	return []ownedLookup{
		{name: "payroll", table: "payroll_runs", call: found(r.GetRun)},
		{name: "payroll with its lines", table: "payroll_runs", call: func(ctx context.Context, company, id int64) error {
			_, err := r.Detail(ctx, company, id, "")
			return err
		}},
		{name: "payments of a payroll", table: "payroll_runs", where: paid, call: func(ctx context.Context, company, id int64) error {
			lines, err := r.PaymentInstructions(ctx, company, id)
			if err == nil && len(lines) == 0 {
				return pgx.ErrNoRows
			}
			return err
		}},
		{name: "payslip", table: "payroll_runs", where: paid, call: func(ctx context.Context, company, id int64) error {
			var slip int64
			if err := pool.QueryRow(ctx, `SELECT MIN(s.id) FROM payroll_payslips s JOIN payroll_run_lines l ON l.id = s.run_line_id WHERE l.run_id = $1`, id).Scan(&slip); err != nil {
				return err
			}
			if _, err := r.Payslip(ctx, company, slip, 1, true); errors.Is(err, payroll.ErrUnauthorized) {
				return err
			}
			return nil // the figures of the demo data are not complete
		}},
		{name: "payroll calculated", table: "payroll_runs", where: "status = 'DRAFT'", insert: fmt.Sprintf(draft, "DRAFT"), changes: true, missing: pgx.ErrNoRows, call: func(ctx context.Context, company, id int64) error {
			_, err := r.Calculate(ctx, company, id)
			return err
		}},
		{name: "payroll discarded", table: "payroll_runs", where: "status = 'DRAFT'", insert: fmt.Sprintf(draft, "DRAFT"), changes: true, missing: pgx.ErrNoRows, call: func(ctx context.Context, company, id int64) error {
			return r.Discard(ctx, company, id, 1)
		}},
		{name: "payroll submitted", table: "payroll_runs", where: "status = 'DRAFT'", insert: fmt.Sprintf(draft, "DRAFT"), changes: true, missing: pgx.ErrNoRows, call: func(ctx context.Context, company, id int64) error {
			seen, err := calculated(ctx, company, id, "DRAFT")
			if err != nil {
				return err
			}
			return r.Submit(ctx, company, id, seen, func(tx pgx.Tx, _ payroll.Run) (request int64, err error) {
				err = tx.QueryRow(ctx, `WITH policy AS (INSERT INTO approval_policies(name, module, created_by) VALUES ('Suite', 'PAYROLL', 1) RETURNING id)
					INSERT INTO approval_requests(policy_id, module, document_id, company_id, amount, requester_id, current_step, status) SELECT id, 'PAYROLL', $1, $2, 1, 1, 1, 'PENDING' FROM policy RETURNING id`, id, company).Scan(&request)
				return request, err
			})
		}},
		{name: "payroll rejected", table: "payroll_runs", where: "status = 'APPROVAL'", insert: fmt.Sprintf(draft, "APPROVAL"), changes: true, call: func(ctx context.Context, company, id int64) error {
			return r.ResetRejected(ctx, company, id, 1, "suite")
		}},
		{name: "payroll posted", table: "payroll_runs", where: "status = 'APPROVAL'", insert: fmt.Sprintf(draft, "APPROVAL"), changes: true, missing: pgx.ErrNoRows, call: func(ctx context.Context, company, id int64) error {
			if _, err := calculated(ctx, company, id, "APPROVAL"); err != nil {
				return err
			}
			var entry int64
			if err := pool.QueryRow(ctx, `SELECT MIN(e.id) FROM journal_entries e JOIN payroll_runs r ON r.company_id = e.company_id WHERE r.id = $1`, id).Scan(&entry); err != nil {
				return nil // fails the test
			}
			_, _, err := r.Post(ctx, company, id, func(pgx.Tx, payroll.Posting) (int64, error) { return entry, nil })
			return err
		}},
	}
}

func approvalLookups(pool *pgxpool.Pool) []ownedLookup {
	r := approvals.NewRepository(pool)
	const asked = `WITH policy AS (INSERT INTO approval_policies(name, module, created_by) VALUES ('Suite', 'SUITE', 1) RETURNING id)
		INSERT INTO approval_requests(policy_id, module, document_id, company_id, amount, requester_id, current_step, status) SELECT p.id, 'SUITE', 1, (SELECT MIN(id) FROM companies), 1, 1, 1, '%s' FROM policy p`
	of := func(find func(ctx context.Context, company int64, module string, document int64) (approvals.Request, error)) func(context.Context, int64, int64) error {
		return func(ctx context.Context, company, _ int64) error {
			_, err := find(ctx, company, "SUITE", 1)
			return err
		}
	}
	return []ownedLookup{
		{name: "approval asked for", table: "approval_requests", where: "module = 'SUITE'", insert: fmt.Sprintf(asked, "PENDING"), call: of(r.FindPendingRequest)},
		{name: "approval given", table: "approval_requests", where: "module = 'SUITE'", insert: fmt.Sprintf(asked, "APPROVED"), call: of(r.FindDecidedRequest)},
		{name: "approval applied", table: "approval_requests", where: "module = 'SUITE'", insert: fmt.Sprintf(asked, "APPROVED"), changes: true, silent: "it may have been applied before", call: func(ctx context.Context, company, id int64) error {
			return r.MarkApplied(ctx, approvals.Request{ID: id, CompanyID: &company})
		}},
	}
}

func sellingLookups(pool *pgxpool.Pool) []ownedLookup {
	quotes, sales, prospects := quotations.NewRepository(pool), salesorders.NewRepository(pool), crm.NewRepository(pool)
	anyOf := func(ctx context.Context, query string, id int64) (found int64, err error) {
		err = pool.QueryRow(ctx, query, id).Scan(&found)
		return found, err
	}
	const (
		product   = `SELECT p.id FROM products p JOIN %s o ON o.id = $1 AND (p.company_id = o.company_id OR p.company_id IS NULL) ORDER BY p.id LIMIT 1`
		warehouse = `SELECT w.id FROM warehouses w JOIN branches b ON b.id = w.branch_id JOIN sales_orders o ON o.id = $1 AND o.company_id = b.company_id ORDER BY w.id LIMIT 1`
	)
	return []ownedLookup{
		{name: "line of a quotation", table: "quotations", missing: quotations.ErrNotFound, call: func(ctx context.Context, company, id int64) error {
			product, err := anyOf(ctx, fmt.Sprintf(product, "quotations"), id)
			if err != nil {
				return err
			}
			_, err = quotes.InsertLine(ctx, company, quotations.QuotationLine{QuotationID: id, ProductID: product, Quantity: 1, UOM: "EA", UnitPrice: 1, LineTotal: 1, LineOrder: 99})
			return err
		}},
		{name: "line of a sales order", table: "sales_orders", missing: salesorders.ErrNotFound, call: func(ctx context.Context, company, id int64) error {
			product, err := anyOf(ctx, fmt.Sprintf(product, "sales_orders"), id)
			if err != nil {
				return err
			}
			warehouse, err := anyOf(ctx, warehouse, id)
			if err != nil {
				return err
			}
			_, err = sales.InsertLine(ctx, company, salesorders.SalesOrderLine{SalesOrderID: id, ProductID: product, FulfillmentWarehouseID: &warehouse, Quantity: 1, UOM: "EA", UnitPrice: 1, LineTotal: 1, LineOrder: 99})
			return err
		}},
		{name: "reminder sent", table: "crm_activities", changes: true, call: func(ctx context.Context, company, id int64) error {
			return prospects.MarkReminder(ctx, company, id, true, time.Now())
		}},
		{name: "reminder again", table: "crm_activities", changes: true, call: func(ctx context.Context, company, id int64) error {
			return prospects.RetryReminder(ctx, company, id, time.Now())
		}},
		{name: "product changed", table: "products", changes: true, missing: mdshared.ErrNotFound, call: func(ctx context.Context, company, id int64) error {
			return products.NewRepository(pool).Update(mdshared.WithScope(ctx, mdshared.Scope{CompanyID: company, Companies: []int64{company}}), id, products.Product{Code: "SUITE", Name: "Suite", CategoryID: 1, UnitID: 1, CostMethod: "AVG"})
		}},
	}
}

// belongingLookups ask for what belongs to a record, by the id or the number of that record.
func belongingLookups(pool *pgxpool.Pool) []ownedLookup {
	transport, rates, statements := logistics.NewTransport(pool), freight.NewPostgresRepository(sqlc.New(pool)), ar.NewRepository(pool)
	charges, payables := freightCharges(pool), ap.NewRepository(pool)
	packs, snapshots, runs, closing := boardpack.NewRepository(pool), variance.NewRepository(pool), elimination.NewRepository(pool), periodclose.NewRepository(pool)
	buying, sales, quality, stock := procurement.NewRepository(pool), salesorders.NewRepository(pool), qms.NewRepository(pool), inventory.NewRepository(pool)
	// of asks for what a record leads to, such as the snapshot of a rule.
	of := func(query string, call func(ctx context.Context, company, id int64) error) func(context.Context, int64, int64) error {
		return func(ctx context.Context, company, record int64) error {
			var id int64
			if err := pool.QueryRow(ctx, query, record).Scan(&id); err != nil {
				return nil // fails the test
			}
			return call(ctx, company, id)
		}
	}
	any := func(there bool, err error) error {
		if err == nil && !there {
			return pgx.ErrNoRows
		}
		return err
	}
	closed := func(call func(ctx context.Context, tx pgx.Tx, company, id int64) (bool, error)) func(context.Context, int64, int64) error {
		return func(ctx context.Context, company, id int64) error {
			return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error { return any(call(ctx, tx, company, id)) })
		}
	}
	bought := func(call func(ctx context.Context, tx procurement.TxRepository, company, id, product int64) error) func(context.Context, int64, int64) error {
		return func(ctx context.Context, company, id int64) error {
			return buying.WithTx(ctx, func(ctx context.Context, tx procurement.TxRepository) error {
				var product int64
				if err := tx.PGXTx().QueryRow(ctx, `SELECT id FROM products WHERE company_id IS NULL ORDER BY id LIMIT 1`).Scan(&product); err != nil {
					return nil // fails the test
				}
				return call(ctx, tx, company, id, product)
			})
		}
	}
	// moved asks for a movement of stock from a warehouse of the company.
	moved := func(call func(ctx context.Context, tx inventory.TxRepository, warehouse int64, code string, product int64) (bool, error)) func(context.Context, int64, int64) error {
		return func(ctx context.Context, company, id int64) error {
			return stock.WithTx(ctx, func(ctx context.Context, tx inventory.TxRepository) error {
				var warehouse, product int64
				var code string
				if err := tx.PGXTx().QueryRow(ctx, `SELECT (SELECT MIN(w.id) FROM warehouses w JOIN branches b ON b.id = w.branch_id WHERE b.company_id = $2), t.code, l.product_id
					FROM inventory_tx t JOIN inventory_tx_lines l ON l.tx_id = t.id WHERE t.id = $1 LIMIT 1`, id, company).Scan(&warehouse, &code, &product); err != nil {
					return nil // fails the test
				}
				return any(call(ctx, tx, warehouse, code, product))
			})
		}
	}
	const (
		moves  = "code = 'SUITE'"
		moving = `WITH t AS (INSERT INTO inventory_tx(code, tx_type, warehouse_id, company_id) SELECT 'SUITE', 'OUT', w.id, b.company_id FROM warehouses w JOIN branches b ON b.id = w.branch_id ORDER BY w.id LIMIT 1 ON CONFLICT DO NOTHING RETURNING id, warehouse_id)
			INSERT INTO inventory_tx_lines(tx_id, product_id, qty, unit_cost, src_warehouse_id) SELECT t.id, (SELECT MIN(id) FROM products), -1, 5, t.warehouse_id FROM t`
		snapshot  = `SELECT id FROM variance_snapshots WHERE rule_id = $1 LIMIT 1`
		eliminate = `SELECT id FROM elimination_runs WHERE period_id = $1 AND journal_entry_id IS NOT NULL LIMIT 1`
		elsewhere = "EXISTS (SELECT 1 FROM elimination_runs r JOIN elimination_rules u ON u.id = r.rule_id WHERE r.period_id = accounting_periods.id AND r.journal_entry_id IS NOT NULL AND accounting_periods.company_id IN (u.source_company_id, u.target_company_id) AND (SELECT MIN(id) FROM companies) NOT IN (u.source_company_id, u.target_company_id))"
	)
	return []ownedLookup{
		{name: "stops of a trip", table: "trips", where: "EXISTS (SELECT 1 FROM trip_stops s WHERE s.trip_id = trips.id)", call: func(ctx context.Context, company, id int64) error {
			stops, err := transport.Stops(ctx, company, id)
			return any(len(stops) > 0, err)
		}},
		{name: "goods that a freight charge names", table: "freight_charges", prepare: `UPDATE freight_charges SET po_id = (SELECT MIN(o.id) FROM pos o WHERE o.company_id = freight_charges.company_id) WHERE po_id IS NULL AND shipment_id IS NULL AND load_id IS NULL`, where: "po_id IS NOT NULL", call: func(ctx context.Context, company, id int64) error {
			labels, err := charges.Labels(ctx, company, id)
			return any(len(labels) > 0, err)
		}},
		{name: "freight of an order", table: "pos", where: "EXISTS (SELECT 1 FROM freight_charges c WHERE c.po_id = pos.id)", call: func(ctx context.Context, company, id int64) error {
			of, err := charges.OfOrder(ctx, company, id)
			return any(len(of) > 0, err)
		}},
		{name: "freight for an invoice", table: "freight_charges", call: func(ctx context.Context, company, id int64) error {
			return payables.WithTx(ctx, func(ctx context.Context, tx ap.TxRepository) error {
				held, err := tx.HoldFreight(ctx, company, []int64{id})
				return any(len(held) > 0, err)
			})
		}},
		{name: "freight of an invoice", table: "ap_invoices", prepare: `UPDATE ap_invoice_lines SET freight_charge_id = c.id FROM (SELECT f.id, MAX(l.id) AS line FROM freight_charges f JOIN ap_invoices i ON i.company_id = f.company_id JOIN ap_invoice_lines l ON l.ap_invoice_id = i.id GROUP BY f.id ORDER BY f.id LIMIT 1) c WHERE ap_invoice_lines.id = c.line`,
			where: "EXISTS (SELECT 1 FROM ap_invoice_lines l WHERE l.ap_invoice_id = ap_invoices.id AND l.freight_charge_id IS NOT NULL)", call: func(ctx context.Context, company, id int64) error {
				facts, err := payables.FreightFacts(ctx, company, id)
				return any(len(facts) > 0, err)
			}},
		{name: "costs of a trip", table: "trips", where: "EXISTS (SELECT 1 FROM trip_costs c WHERE c.trip_id = trips.id)", call: func(ctx context.Context, company, id int64) error {
			costs, err := transport.Costs(ctx, company, id)
			return any(len(costs) > 0, err)
		}},
		{name: "trips of a vehicle", table: "vehicles", where: "EXISTS (SELECT 1 FROM trips t WHERE t.vehicle_id = vehicles.id)", call: func(ctx context.Context, company, id int64) error {
			found, err := transport.TripsWith(ctx, company, id, 0)
			return any(len(found) > 0, err)
		}},
		{name: "jobs of a carrier", table: "carriers", where: "EXISTS (SELECT 1 FROM transfer_orders t WHERE t.carrier_id = carriers.id)", prepare: `WITH w AS (SELECT w.id, b.company_id FROM warehouses w JOIN branches b ON b.id = w.branch_id)
			INSERT INTO transfer_orders(company_id, transfer_number, from_warehouse_id, to_warehouse_id, carrier_id, created_by) SELECT c.company_id, 'SUITE', (SELECT MIN(id) FROM w WHERE company_id = c.company_id), (SELECT MAX(id) FROM w WHERE company_id = c.company_id), c.id, 1 FROM (SELECT * FROM carriers ORDER BY id DESC LIMIT 1) c`, call: func(ctx context.Context, company, id int64) error {
			jobs, err := transport.CarrierJobs(ctx, company, id)
			return any(len(jobs) > 0, err)
		}},
		{name: "surcharges of a rate card", table: "rate_cards", where: "EXISTS (SELECT 1 FROM rate_surcharges s WHERE s.rate_card_id = rate_cards.id)", prepare: `WITH c AS (INSERT INTO rate_cards(company_id, carrier_id, origin_city, origin_country, destination_city, destination_country, service_level, base_rate, effective_date, created_by)
				SELECT company_id, id, 'Bogor', 'ID', 'Tegal', 'ID', 'STANDARD', 1, CURRENT_DATE, 1 FROM carriers LIMIT 1 RETURNING id, company_id)
			INSERT INTO rate_surcharges(company_id, rate_card_id, surcharge_type, surcharge_name, surcharge_amount, effective_date) SELECT company_id, id, 'FUEL', 'suite', 1, CURRENT_DATE FROM c`, call: func(ctx context.Context, company, id int64) error {
			surcharges, err := rates.ListRateSurcharges(ctx, company, id)
			return any(len(surcharges) > 0, err)
		}},
		{name: "statement of a customer", table: "customers", where: "EXISTS (SELECT 1 FROM ar_invoices i JOIN ar_payments p ON p.ar_invoice_id = i.id WHERE i.customer_id = customers.id AND i.status IN ('POSTED', 'PAID'))", call: func(ctx context.Context, company, id int64) error {
			found, err := statements.Statements(ctx, company, id, time.Now().AddDate(-10, 0, 0), time.Now().AddDate(1, 0, 0))
			return any(len(found) > 0, err)
		}},
		{name: "snapshot of a variance", table: "variance_rules", where: "EXISTS (SELECT 1 FROM variance_snapshots s WHERE s.rule_id = variance_rules.id)", missing: variance.ErrSnapshotNotFound, call: of(snapshot, found(snapshots.GetSnapshot))},
		{name: "snapshot for a board pack", table: "variance_rules", where: "EXISTS (SELECT 1 FROM variance_snapshots s WHERE s.rule_id = variance_rules.id)", call: of(snapshot, found(packs.GetVarianceSnapshot))},
		{name: "board packs of a month", table: "accounting_periods", where: "EXISTS (SELECT 1 FROM board_packs p WHERE p.period_id = accounting_periods.id)", call: func(ctx context.Context, company, id int64) error {
			listed, err := packs.ListBoardPacks(ctx, boardpack.ListFilter{CompanyID: company, PeriodID: id})
			return any(len(listed) > 0, err)
		}},
		{name: "close that is under way", table: "accounting_periods", where: "EXISTS (SELECT 1 FROM period_close_runs r WHERE r.period_id = accounting_periods.id AND r.status <> 'CANCELLED')", call: closed(closing.PeriodHasActiveRun)},
		{name: "close cancelled for another", table: "period_close_runs", where: "status <> 'CANCELLED'", changes: true, call: closed(func(ctx context.Context, tx pgx.Tx, company, id int64) (bool, error) {
			var month int64
			if err := tx.QueryRow(ctx, `SELECT period_id FROM period_close_runs WHERE id = $1`, id).Scan(&month); err != nil {
				return true, nil // fails the test
			}
			cancelled, err := closing.CancelOtherRuns(ctx, tx, company, month, 0)
			return cancelled > 0, err
		})},
		{name: "month of the ledger", table: "accounting_periods", call: closed(func(ctx context.Context, tx pgx.Tx, company, id int64) (bool, error) {
			touched, err := sqlc.New(tx).TouchLedgerMonth(ctx, sqlc.TouchLedgerMonthParams{ID: id, CompanyID: company})
			return touched > 0, err
		})},
		{name: "month of an elimination run", table: "accounting_periods", where: elsewhere, missing: elimination.ErrPeriodNotFound, call: of(eliminate, found(runs.RunPeriod))},
		{name: "journal of an elimination run", table: "accounting_periods", where: elsewhere, call: of(eliminate, func(ctx context.Context, company, id int64) error {
			_, _, err := runs.Source(ctx, company, id)
			return err
		})},
		{name: "line of a purchase request", table: "prs", missing: procurement.ErrValidation, call: bought(func(ctx context.Context, tx procurement.TxRepository, company, id, product int64) error {
			return tx.InsertPRLine(ctx, company, procurement.PRLine{PRID: id, ProductID: product, Qty: 1})
		})},
		{name: "line of a purchase order", table: "pos", missing: procurement.ErrValidation, call: bought(func(ctx context.Context, tx procurement.TxRepository, company, id, product int64) error {
			return tx.InsertPOLine(ctx, company, procurement.POLine{POID: id, ProductID: product, Qty: 1, Price: 1})
		})},
		{name: "what is still to come", table: "pos", where: "EXISTS (SELECT 1 FROM po_lines l WHERE l.po_id = pos.id) AND NOT EXISTS (SELECT 1 FROM grns g WHERE g.po_id = pos.id)", call: func(ctx context.Context, company, id int64) error {
			lines, err := buying.StillToCome(ctx, company, id)
			return any(len(lines) > 0, err)
		}},
		{name: "credits of a return", table: "goods_return_grns", where: "EXISTS (SELECT 1 FROM ap_debit_notes d WHERE d.goods_return_grn_id = goods_return_grns.id)", call: func(ctx context.Context, company, id int64) error {
			credits, err := sqlc.New(pool).CreditsOfReturn(ctx, sqlc.CreditsOfReturnParams{ReturnID: id, CompanyID: company})
			return any(len(credits) > 0, err)
		}},
		{name: "deliveries of an order", table: "sales_orders", where: "EXISTS (SELECT 1 FROM delivery_orders d WHERE d.sales_order_id = sales_orders.id AND d.status <> 'CANCELLED')", call: some(sales.CountOpenDeliveries)},
		{name: "deliveries under way", table: "sales_orders", where: "EXISTS (SELECT 1 FROM delivery_orders d WHERE d.sales_order_id = sales_orders.id AND d.status IN ('DRAFT', 'CONFIRMED', 'IN_TRANSIT'))", call: some(sales.CountPendingDeliveries)},
		{name: "hold on a product", table: "qms_holds", where: "reason = 'suite'", insert: `INSERT INTO qms_holds(company_id, reference_module, reference_id, product_id, reason, created_by) SELECT 2, 'PRODUCT', id, id, 'suite', 1 FROM products ORDER BY id LIMIT 1`, call: func(ctx context.Context, company, id int64) error {
			var warehouse, product int64
			if err := pool.QueryRow(ctx, `SELECT w.id, h.product_id FROM qms_holds h, warehouses w JOIN branches b ON b.id = w.branch_id WHERE h.id = $1 AND b.company_id = $2 ORDER BY w.id LIMIT 1`, id, company).Scan(&warehouse, &product); err != nil {
				return nil // fails the test
			}
			held, err := quality.HeldGoods(ctx, nil, product, warehouse, 0)
			return any(slices.ContainsFunc(held, func(goods inventory.HeldGoods) bool { return goods.HoldID == id }), err)
		}},
		{name: "cost of a movement", table: "inventory_tx", where: moves, prepare: moving, call: moved(func(ctx context.Context, tx inventory.TxRepository, warehouse int64, code string, product int64) (bool, error) {
			_, known, err := tx.MovementCost(ctx, warehouse, code, product)
			return known, err
		})},
		{name: "lots of a movement", table: "inventory_tx", where: moves, prepare: moving, call: moved(func(ctx context.Context, tx inventory.TxRepository, warehouse int64, code string, product int64) (bool, error) {
			_, movement, err := tx.LotsThatLeft(ctx, warehouse, code, product)
			return movement != 0, err
		})},
		{name: "movement held", table: "inventory_tx", where: moves, prepare: moving, call: moved(func(ctx context.Context, tx inventory.TxRepository, warehouse int64, code string, _ int64) (held bool, err error) {
			if err = tx.HoldMovements(ctx, []int64{warehouse}, []string{code}); err == nil {
				err = tx.PGXTx().QueryRow(ctx, `SELECT xmax = pg_current_xact_id()::xid FROM inventory_tx WHERE code = $1`, code).Scan(&held)
			}
			return held, err
		})},
	}
}

// stockDocumentLookups are of a company through their warehouse.
func stockDocumentLookups(pool *pgxpool.Pool) []ownedLookup {
	r := inventory.NewRepository(pool)
	service := inventory.NewService(r, nil, nil, inventory.ServiceConfig{AllowNegativeStock: true}, nil)
	const (
		owner = `(SELECT b.company_id FROM warehouses w JOIN branches b ON b.id = w.branch_id WHERE w.id = warehouse_id)`
		draft = `INSERT INTO %s(number, warehouse_id, status, created_by) SELECT 'SUITE' || gen_random_uuid(), MIN(id), 'DRAFT', 1 FROM warehouses`
		lines = `SELECT COUNT(*)::text FROM %s_lines WHERE %s = $1`
	)
	adjustments, counts := ownedLookup{table: "inventory_adjustments", owner: owner, where: "status = 'DRAFT'", insert: fmt.Sprintf(draft, "inventory_adjustments")}, ownedLookup{table: "inventory_stock_takes", owner: owner, where: "status = 'DRAFT'", insert: fmt.Sprintf(draft, "inventory_stock_takes")}
	named := func(l ownedLookup, name, shows string, changes bool, missing error, call func(ctx context.Context, company, id int64) error) ownedLookup {
		l.name, l.shows, l.changes, l.missing, l.call = name, shows, changes, missing, call
		return l
	}
	one, added := 1.0, fmt.Sprintf(lines, "inventory_adjustment", "adjustment_id")
	adjust := func(ctx context.Context, company, id int64) error {
		return service.AddAdjustmentLine(ctx, company, id, inventory.AddAdjustmentLineInput{ProductID: 1, Qty: 1, UnitCost: &one})
	}
	count := func(ctx context.Context, company, id int64) error {
		return service.AddStockTakeLine(ctx, inventory.AddStockTakeLineInput{CompanyID: company, StockTakeID: id, ProductID: 1, PhysicalQty: 1, UnitCost: &one})
	}
	return []ownedLookup{
		named(adjustments, "stock adjustment", "", false, pgx.ErrNoRows, found(service.GetAdjustment)),
		named(adjustments, "line of a stock adjustment", added, true, inventory.ErrNotDraft, adjust),
		named(adjustments, "stock adjustment posted", "", true, inventory.ErrNotDraft, func(ctx context.Context, company, id int64) error {
			if err := adjust(ctx, company, id); err != nil {
				return err
			}
			return service.PostAdjustmentDocument(ctx, company, id, 1)
		}),
		named(adjustments, "header of a stock adjustment", "", true, inventory.ErrNotDraft, func(ctx context.Context, company, id int64) error {
			return r.WithTx(ctx, func(ctx context.Context, tx inventory.TxRepository) error {
				return tx.PostAdjustmentHeader(ctx, inventory.DocumentPosting{CompanyID: company, ID: id, PostedBy: 1, PostedAt: time.Now()})
			})
		}),
		named(counts, "stock count", "", false, pgx.ErrNoRows, found(service.GetStockTake)),
		named(counts, "line of a stock count", fmt.Sprintf(lines, "inventory_stock_take", "stock_take_id"), true, pgx.ErrNoRows, count),
		named(counts, "line of a stock count replaced", fmt.Sprintf(lines, "inventory_stock_take", "stock_take_id"), true, inventory.ErrNotDraft, func(ctx context.Context, company, id int64) error {
			return r.WithTx(ctx, func(ctx context.Context, tx inventory.TxRepository) error {
				return tx.ReplaceStockTakeLine(ctx, inventory.StockTakeLineInsert{CompanyID: company, StockTakeID: id, ProductID: 2, PhysicalQty: 1, UnitCost: &one})
			})
		}),
		named(counts, "stock count posted", "", true, inventory.ErrNotDraft, func(ctx context.Context, company, id int64) error {
			return service.PostStockTake(ctx, company, id, 1)
		}),
	}
}

// transferLookups go through the life of a transfer order. The one who asks is not the one who made it.
func transferLookups(pool *pgxpool.Pool) []ownedLookup {
	service := distribution.NewTransfers(pool, inventory.NewService(inventory.NewRepository(pool), nil, nil, inventory.ServiceConfig{AllowNegativeStock: true}, nil), (*integration.Hooks)(nil))
	const (
		last  = `id = (SELECT MAX(id) FROM transfer_orders)`
		lines = `SELECT STRING_AGG(l::text, ' ') FROM transfer_order_lines l WHERE transfer_order_id = $1`
		asked = `WITH place AS (SELECT MIN(w.id) AS from_id, MAX(w.id) AS to_id, b.company_id FROM warehouses w JOIN branches b ON b.id = w.branch_id GROUP BY b.company_id HAVING COUNT(*) > 1 ORDER BY 3 LIMIT 1),
			stock AS (INSERT INTO inventory_balances(warehouse_id, product_id, qty, avg_cost) SELECT from_id, 1, 1000, 1 FROM place ON CONFLICT (warehouse_id, product_id) DO UPDATE SET qty = 1000),
			t AS (INSERT INTO transfer_orders(company_id, transfer_number, from_warehouse_id, to_warehouse_id, status, created_by) SELECT company_id, 'SUITE' || gen_random_uuid(), from_id, to_id, '%s', 1 FROM place RETURNING id, company_id)
			INSERT INTO transfer_order_lines(company_id, transfer_order_id, product_id, quantity_requested, quantity_shipped, unit_cost) SELECT company_id, id, 1, 1, %s, 1 FROM t`
	)
	of := func(name, status, shows string, do func(ctx context.Context, by distribution.Actor, id int64, line int64) error) ownedLookup {
		sent := "NULL"
		if status == distribution.TransferInTransit {
			sent = "1"
		}
		return ownedLookup{name: name, table: "transfer_orders", where: last, prepare: fmt.Sprintf(asked, status, sent), shows: shows, changes: do != nil, missing: distribution.ErrTransferNotFound, call: func(ctx context.Context, company, id int64) error {
			if do == nil {
				_, err := service.Get(ctx, company, id)
				return err
			}
			var line int64
			if err := pool.QueryRow(ctx, `SELECT id FROM transfer_order_lines WHERE transfer_order_id = $1`, id).Scan(&line); err != nil {
				return err
			}
			return do(ctx, distribution.Actor{UserID: 2, CompanyID: company}, id, line)
		}}
	}
	one := fx.MustDecimal("1")
	return []ownedLookup{
		of("transfer", distribution.TransferDraft, "", nil),
		of("transfer approved", distribution.TransferDraft, "", func(ctx context.Context, by distribution.Actor, id, _ int64) error {
			return service.Approve(ctx, by, id, "")
		}),
		of("transfer cancelled", distribution.TransferApproved, "", func(ctx context.Context, by distribution.Actor, id, _ int64) error {
			return service.Cancel(ctx, by, id, "", "suite")
		}),
		of("transfer dispatched", distribution.TransferApproved, lines, func(ctx context.Context, by distribution.Actor, id, line int64) error {
			return service.Dispatch(ctx, by, id, "", distribution.Departure{Parts: map[int64]distribution.Part{line: {Quantity: one}}})
		}),
		of("transfer closed", distribution.TransferInTransit, lines, func(ctx context.Context, by distribution.Actor, id, _ int64) error {
			return service.Close(ctx, by, id, "", "suite")
		}),
		of("transfer edited", distribution.TransferDraft, lines, func(ctx context.Context, by distribution.Actor, id, _ int64) error {
			var in distribution.TransferDraftInput
			if err := pool.QueryRow(ctx, `SELECT from_warehouse_id, to_warehouse_id, created_by FROM transfer_orders WHERE id = $1`, id).Scan(&in.FromID, &in.ToID, &by.UserID); err != nil {
				return err
			}
			return service.Edit(ctx, by, id, distribution.TransferDraftInput{FromID: in.FromID, ToID: in.ToID, Lines: []distribution.TransferDraftLine{{ProductID: 1, Quantity: fx.MustDecimal("2")}}})
		}),
	}
}

// loadLookups go through the life of a load with a transfer on it.
func loadLookups(pool *pgxpool.Pool) []ownedLookup {
	transfers := distribution.NewTransfers(pool, inventory.NewService(inventory.NewRepository(pool), nil, nil, inventory.ServiceConfig{AllowNegativeStock: true}, nil), (*integration.Hooks)(nil))
	service := distribution.NewLoads(pool, transfers, nil, app.LoadTrips{Transport: logistics.NewTransport(pool)})
	const (
		last  = `id = (SELECT MAX(id) FROM loads)`
		parts = `SELECT COALESCE(STRING_AGG(d::text, ' ' ORDER BY id), 'empty') FROM load_documents d WHERE load_id = $1`
		laden = `WITH place AS (SELECT MIN(w.id) AS from_id, MAX(w.id) AS to_id, b.company_id FROM warehouses w JOIN branches b ON b.id = w.branch_id GROUP BY b.company_id HAVING COUNT(*) > 2 ORDER BY 3 LIMIT 1),
			stock AS (INSERT INTO inventory_balances(warehouse_id, product_id, qty, avg_cost) SELECT from_id, 1, 1000, 1 FROM place ON CONFLICT (warehouse_id, product_id) DO UPDATE SET qty = 1000),
			map AS (INSERT INTO delivery_places(company_id, warehouse_id, latitude, longitude, updated_by) SELECT p.company_id, w.id, w.id, w.id, 1 FROM place p JOIN branches b ON b.company_id = p.company_id JOIN warehouses w ON w.branch_id = b.id ON CONFLICT DO NOTHING),
			t AS (INSERT INTO transfer_orders(company_id, transfer_number, from_warehouse_id, to_warehouse_id, status, created_by) SELECT p.company_id, 'SUITE' || gen_random_uuid(), p.from_id, w.id, '%s', 1 FROM place p JOIN branches b ON b.company_id = p.company_id JOIN warehouses w ON w.branch_id = b.id AND w.id <> p.from_id ORDER BY w.id LIMIT 2 RETURNING id, company_id),
			lines AS (INSERT INTO transfer_order_lines(company_id, transfer_order_id, product_id, quantity_requested, quantity_shipped, unit_cost) SELECT company_id, id, 1, 1, %s, 1 FROM t),
			c AS (INSERT INTO carriers(company_id, carrier_code, carrier_name, created_by, updated_by) SELECT company_id, 'SUITE' || gen_random_uuid(), 'Suite', 1, 1 FROM place RETURNING id),
			l AS (INSERT INTO loads(company_id, load_number, status, origin_warehouse_id, carrier_id, created_by) SELECT p.company_id, 'SUITE' || gen_random_uuid(), '%s', p.from_id, c.id, 1 FROM place p, c RETURNING id, company_id)
			INSERT INTO load_documents(company_id, load_id, transfer_order_id, stop) SELECT l.company_id, l.id, t.id, ROW_NUMBER() OVER (ORDER BY t.id) FROM l, t WHERE '%[3]s' <> 'DISPATCHED'`
	)
	both := []string{distribution.KindDelivery, distribution.KindTransfer}
	of := func(name, status, shows string, do func(ctx context.Context, by distribution.Actor, id, document int64) error) ownedLookup {
		transfer, sent := distribution.TransferApproved, "NULL"
		if status == distribution.LoadInTransit {
			transfer, sent = distribution.TransferInTransit, "1"
		}
		return ownedLookup{name: name, table: "loads", where: last, prepare: fmt.Sprintf(laden, transfer, sent, status), shows: shows, changes: true, missing: distribution.ErrLoadNotFound, call: func(ctx context.Context, company, id int64) error {
			var document int64 // the last one
			if err := pool.QueryRow(ctx, `SELECT COALESCE(MAX(id), 0) FROM load_documents WHERE load_id = $1`, id).Scan(&document); err != nil {
				return err
			}
			return do(ctx, distribution.Actor{UserID: 2, CompanyID: company}, id, document)
		}}
	}
	return []ownedLookup{
		{name: "load", table: "loads", where: last, prepare: fmt.Sprintf(laden, distribution.TransferApproved, "NULL", distribution.LoadPlanned), missing: distribution.ErrLoadNotFound, call: found(service.Get)},
		of("load with less on it", distribution.LoadPlanned, parts, service.Remove),
		of("load in another order", distribution.LoadPlanned, parts, service.Earlier),
		of("load in a suggested order", distribution.LoadPlanned, "", func(ctx context.Context, by distribution.Actor, id, _ int64) error {
			return service.Suggest(ctx, by, id)
		}),
		of("where a load goes", distribution.LoadPlanned, `SELECT COALESCE(STRING_AGG(p::text, ' '), 'nowhere') FROM delivery_places p WHERE $1 > 0`, func(ctx context.Context, by distribution.Actor, id, _ int64) error {
			l, err := service.Get(ctx, by.CompanyID, id)
			if err != nil {
				return err
			}
			return service.SayWhere(ctx, by, id, map[string]string{l.Documents[0].Place: "-6.6, 106.8"})
		}),
		of("load without its carrier", distribution.LoadPlanned, "", func(ctx context.Context, by distribution.Actor, id, _ int64) error {
			return service.HandOver(ctx, by, id, "", distribution.Handed{})
		}),
		of("load that leaves", distribution.LoadPlanned, "", func(ctx context.Context, by distribution.Actor, id, _ int64) error {
			return service.Dispatch(ctx, by, id, "", both)
		}),
		of("load cancelled", distribution.LoadPlanned, parts, func(ctx context.Context, by distribution.Actor, id, _ int64) error {
			return service.Cancel(ctx, by, id, "", "suite")
		}),
		of("load that arrives", distribution.LoadInTransit, "", func(ctx context.Context, by distribution.Actor, id, document int64) error {
			return service.Arrive(ctx, by, id, document, time.Now(), both)
		}),
		of("load that does not arrive", distribution.LoadInTransit, parts, func(ctx context.Context, by distribution.Actor, id, document int64) error {
			return service.Fail(ctx, by, id, document, "suite", true, both)
		}),
		of("load of an earlier release", distribution.LoadUnfinished, "", func(ctx context.Context, by distribution.Actor, id, _ int64) error {
			return service.Finish(ctx, by, id, "", false, "suite")
		}),
		{name: "rule for loads", table: "planning_rules", changes: true, insert: `INSERT INTO planning_rules(company_id, warehouse_id, rule_name, rule_type, max_items_per_load, created_by) SELECT b.company_id, w.id, 'suite', 'CAPACITY', 5, 1 FROM warehouses w JOIN branches b ON b.id = w.branch_id ORDER BY b.company_id, w.id LIMIT 1`, missing: distribution.ErrRuleNotFound, call: func(ctx context.Context, company, id int64) error {
			return service.SwitchRule(ctx, distribution.Actor{UserID: 2, CompanyID: company}, id, false)
		}},
	}
}

// queuedLookups are records that a task of the worker names.
func queuedLookups(pool *pgxpool.Pool) []ownedLookup {
	slips, feeds := payroll.NewRepository(pool), bankfeeds.NewPGRepository(pool)
	const (
		ofRun        = `(SELECT r.company_id FROM payroll_run_lines l JOIN payroll_runs r ON r.id = l.run_id WHERE l.id = run_line_id)`
		ofConnection = `(SELECT c.company_id FROM bank_connections c WHERE c.id = connection_id)`
		connection   = `INSERT INTO bank_connections(company_id, provider_id, connection_ref) VALUES (1, 'suite', gen_random_uuid()::text)`
		event        = `INSERT INTO bank_feed_events(connection_id, provider_id, event_type, payload, payload_hash, occurred_at) SELECT MAX(id), 'suite', 'suite', '{}', 'suite', NOW() FROM bank_connections`
		slip         = `WITH period AS (INSERT INTO payroll_periods(company_id, code, starts_on, ends_on, pay_date, status) SELECT company_id, 'SUITE' || gen_random_uuid(), DATE '2019-01-01', DATE '2019-01-31', DATE '2019-01-25', 'CLOSED' FROM payroll_runs ORDER BY id LIMIT 1 RETURNING id, company_id),
			run AS (INSERT INTO payroll_runs(run_uuid, company_id, period_id, tax_rule_version_id, bpjs_rule_version_id, company_policy_id, status, created_by) SELECT gen_random_uuid(), p.company_id, p.id, o.tax_rule_version_id, o.bpjs_rule_version_id, o.company_policy_id, 'APPROVAL', 1 FROM period p, (SELECT * FROM payroll_runs ORDER BY id LIMIT 1) o RETURNING id),
			line AS (INSERT INTO payroll_run_lines(run_id, employee_id, ptkp_code, ter_category, base_salary, gross, net_pay, breakdown) SELECT run.id, l.employee_id, l.ptkp_code, l.ter_category, 1, 1, 1, '{}' FROM run, (SELECT * FROM payroll_run_lines ORDER BY id LIMIT 1) l RETURNING id)
			INSERT INTO payroll_payslips(run_line_id, document_key, checksum) SELECT id, 'suite' || id, '' FROM line`
	)
	return []ownedLookup{
		{name: "payslip delivered", table: "payroll_payslips", owner: ofRun, where: "delivered_at IS NULL AND id = (SELECT MAX(id) FROM payroll_payslips)", prepare: slip, changes: true, missing: payroll.ErrPayslipNotFound, call: func(ctx context.Context, company, id int64) error {
			_, err := slips.DeliverPayslipOnce(ctx, company, id, func(context.Context, payroll.PayslipRecord) error { return nil })
			return err
		}},
		{name: "event of a bank", table: "bank_feed_events", owner: ofConnection, prepare: connection, insert: event, call: found(feeds.GetBankFeedEvent)},
		{name: "event of a bank claimed", table: "bank_feed_events", owner: ofConnection, prepare: connection, insert: event, changes: true, call: some(feeds.ClaimBankFeedEvent)},
		{name: "event of a bank processed", table: "bank_feed_events", owner: ofConnection, prepare: connection, insert: event, changes: true, call: func(ctx context.Context, company, id int64) error {
			return feeds.UpdateBankFeedEventStatus(ctx, bankfeeds.UpdateBankFeedEventStatusInput{CompanyID: company, ID: id, Status: "PROCESSED"})
		}},
	}
}

const (
	supplierInvoice = `INSERT INTO ap_invoices(company_id, number, supplier_id, total, due_at, status) SELECT company_id, 'SUITE', id, 1, CURRENT_DATE, 'DRAFT' FROM suppliers WHERE company_id IS NOT NULL LIMIT 1`
	boardPack       = `INSERT INTO board_packs(company_id, period_id, template_id) SELECT p.company_id, p.id, t.id FROM accounting_periods p, board_pack_templates t LIMIT 1`
)

// TestRealisticMonthsOfOthersServeACompanyWithoutThem: a company that keeps no months compares
// and eliminates the months of the ledger that others keep, and is offered no more than it can
// choose.
func TestRealisticMonthsOfOthersServeACompanyWithoutThem(t *testing.T) {
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, os.Getenv("PG_DSN"))
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	rules, runs := variance.NewRepository(pool), elimination.NewRepository(pool)
	rows, err := pool.Query(ctx, `SELECT id FROM companies ORDER BY EXISTS (SELECT 1 FROM accounting_periods p WHERE p.company_id = companies.id), id`)
	require.NoError(t, err)
	companies, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	require.NoError(t, err)
	for _, company := range companies {
		compared, err := rules.ListPeriods(ctx, company)
		require.NoError(t, err)
		require.NotEmpty(t, compared)
		for _, period := range compared {
			_, err := rules.LoadAccountingPeriod(ctx, company, period.ID)
			require.NoError(t, err, "company %d is offered %s", company, period.Name)
		}
		eliminated, err := runs.ListRecentPeriods(ctx, company, 12)
		require.NoError(t, err)
		require.NotEmpty(t, eliminated)
		for _, period := range eliminated {
			_, err := runs.LoadAccountingPeriod(ctx, company, period.ID)
			require.NoError(t, err, "company %d is offered %s", company, period.Name)
		}
	}
}

// TestRealisticReportRunIsFinishedInItsCompanyOnly: the runs of reports are the ones with an
// id that is no number.
func TestRealisticReportRunIsFinishedInItsCompanyOnly(t *testing.T) {
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, os.Getenv("PG_DSN"))
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	r := reporting.NewRepository(pool)
	var dataset uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO reporting_datasets(company_id, key) VALUES (1, 'suite-' || gen_random_uuid()) RETURNING id`).Scan(&dataset))
	run, err := r.CreateReportRun(ctx, reporting.ReportRunCreateInput{CompanyID: 1, DatasetID: dataset, ActorID: 1, Status: "RUNNING"})
	require.NoError(t, err)
	for i, want := range []string{"RUNNING", "COMPLETED"} { // for the other company, then for its own
		company := int64(2 - i)
		require.NoError(t, r.UpdateReportRunStatus(ctx, reporting.ReportRunStatusUpdate{CompanyID: company, ID: run, Status: "COMPLETED", StartedAt: time.Now(), CompletedAt: time.Now()}))
		var status string
		require.NoError(t, pool.QueryRow(ctx, `SELECT status FROM report_runs WHERE id=$1`, run).Scan(&status))
		require.Equal(t, want, status)
	}
}
