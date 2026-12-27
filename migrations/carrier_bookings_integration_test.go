//go:build integration

package migrations

import (
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestParcelsKeepTheReleaseFromGoingBack000299: both switches are off at first, and the way back is refused while a carrier is
// asked for parcels or has them.
func TestParcelsKeepTheReleaseFromGoingBack000299(t *testing.T) {
	const name = "000299_carrier_bookings"
	tx, run := rewind(t, name)
	id := func(query string, args ...any) (out int64) {
		t.Helper()
		require.NoError(t, tx.QueryRow(t.Context(), query, args...).Scan(&out), query)
		return out
	}
	try := func(query string, args ...any) error {
		if _, err := tx.Exec(t.Context(), `SAVEPOINT s`); err != nil {
			return err
		}
		_, err := tx.Exec(t.Context(), query, args...)
		if err != nil {
			_, undone := tx.Exec(t.Context(), `ROLLBACK TO SAVEPOINT s`)
			require.NoError(t, undone)
		}
		return err
	}
	for _, way := range []string{".up.sql", ".down.sql"} { // it waits for no lock for ever, also not for those of the tables that the new ones refer to
		text, err := os.ReadFile(name + way)
		require.NoError(t, err)
		require.Regexp(t, `(?s)^(--[^\n]*\n)+SET lock_timeout = '5s';\n.*\nRESET lock_timeout;\n$`, string(text), way)
	}
	company := id(`INSERT INTO companies(code,name) VALUES('CB299','x') RETURNING id`)
	user := id(`INSERT INTO users(email,password_hash) VALUES('cb299@example.test','x') RETURNING id`)
	branch := id(`INSERT INTO branches(company_id,code,name) VALUES($1,'CB299','x') RETURNING id`, company)
	warehouse := id(`INSERT INTO warehouses(branch_id,code,name) VALUES($1,'CB299','x') RETURNING id`, branch)
	carrier := id(`INSERT INTO carriers(company_id,carrier_name,carrier_code,created_by,updated_by) VALUES($1,'x','x',$2,$2) RETURNING id`, company, user)
	load := id(`INSERT INTO loads(company_id,load_number,origin_warehouse_id,created_by) VALUES($1,'CB299',$2,$3) RETURNING id`, company, warehouse, user)
	connection := id(`INSERT INTO connector_connections(company_id,provider,type,name,secret_ref,status) VALUES($1,'dhl','shipping','x','x','healthy') RETURNING id`, company)

	require.NoError(t, run(name+".up.sql"))
	require.NoError(t, try(`INSERT INTO carrier_settings(connection_id,company_id) VALUES($1,$2)`, connection, company))
	require.Zero(t, id(`SELECT COUNT(*) FROM carrier_settings WHERE connection_id=$1 AND (book OR follow)`, connection))
	require.ErrorContains(t, try(`UPDATE carrier_settings SET book=TRUE WHERE connection_id=$1`, connection), "carrier_settings_check")
	require.NoError(t, try(`UPDATE carrier_settings SET book=TRUE,carrier_id=$2 WHERE connection_id=$1`, connection, carrier))
	booking := id(`INSERT INTO carrier_bookings(company_id,connection_id,load_id,reference,asked,created_by) VALUES($1,$2,$3,'CB299-1','{}',$4) RETURNING id`, company, connection, load, user)
	require.ErrorContains(t, try(`UPDATE carrier_bookings SET state='BOOKED' WHERE id=$1`, booking), "carrier_bookings_check", "without a number")
	require.ErrorContains(t, try(`UPDATE carrier_bookings SET price='NaN' WHERE id=$1`, booking), "finite_numbers")
	for _, state := range []string{`state='WAITING'`, `state='UNCLEAR'`, `state='BOOKED',tracking_number='1234567890'`} {
		require.NoError(t, try(`UPDATE carrier_bookings SET `+state+` WHERE id=$1`, booking))
		_, err := tx.Exec(t.Context(), `SAVEPOINT back`)
		require.NoError(t, err)
		require.ErrorContains(t, run(name+".down.sql"), "a carrier is asked for or is carrying", state)
		_, err = tx.Exec(t.Context(), `ROLLBACK TO SAVEPOINT back`)
		require.NoError(t, err)
	}
	require.NoError(t, try(`UPDATE loads SET status='DELIVERED' WHERE id=$1`, load))
	require.NoError(t, run(name+".down.sql"))
	require.NoError(t, run(name+".up.sql"))
	require.Zero(t, id(`SELECT COUNT(*) FROM carrier_bookings`))
}
