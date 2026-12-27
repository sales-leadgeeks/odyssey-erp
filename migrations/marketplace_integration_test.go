//go:build integration

package migrations

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestOrdersThatWaitAreHeldAgain000266: an earlier release finds the news of the orders that nobody has taken over as it
// has left them, and coming back finds them again. What was taken over, or is not to be, does not come twice.
func TestOrdersThatWaitAreHeldAgain000266(t *testing.T) {
	const orders, runs = "000266_marketplace", "000267_marketplace_runs"
	tx, run := rewind(t, "000299_carrier_bookings", "000292_messaging", "000270_report_schedules", runs, orders) // parcels, messages and timetables name a connection by its company
	exec := func(query string, args ...any) {
		t.Helper()
		_, err := tx.Exec(t.Context(), query, args...)
		require.NoError(t, err, query)
	}
	id := func(query string, args ...any) (out int64) {
		t.Helper()
		require.NoError(t, tx.QueryRow(t.Context(), query, args...).Scan(&out), query)
		return out
	}
	text := func(query string, args ...any) (out string) {
		t.Helper()
		require.NoError(t, tx.QueryRow(t.Context(), query, args...).Scan(&out), query)
		return out
	}
	company := id(`INSERT INTO companies(code,name) VALUES('MP266','x') RETURNING id`)
	user := id(`INSERT INTO users(email,password_hash) VALUES('mp266@example.test','x') RETURNING id`)
	customer := id(`INSERT INTO customers(code,name,company_id,created_by) VALUES('MP266','x',$1,$2) RETURNING id`, company, user)
	connection := id(`INSERT INTO connector_connections(company_id,provider,type,name,secret_ref,status) VALUES($1,'shopify','marketplace','x','x','healthy') RETURNING id`, company)
	require.NotZero(t, id(`SELECT COUNT(*) FROM information_schema.columns WHERE table_name='connector_sync_runs'`))
	event := func(kind, order string) {
		exec(`INSERT INTO outbox_events(company_id,correlation_id,event_type,aggregate_type,aggregate_id,payload) VALUES($1,gen_random_uuid(),$2,'ConnectorConnection',$3,jsonb_build_object('id',$4::text::bigint))`, company, kind, connection, order)
	}
	for _, order := range []string{"1", "2", "3", "4"} {
		event("ecommerce.order.created", order)
	}
	event("ecommerce.order.updated", "1")
	held := func() string {
		return text(`SELECT COALESCE(STRING_AGG(event_type||' '||(payload->>'id')||' '||publish_attempts,',' ORDER BY id),'none') FROM outbox_events WHERE company_id=$1 AND published_at IS NULL`, company)
	}

	for range 2 {
		require.NoError(t, run(orders+".up.sql"))
		require.NoError(t, run(runs+".up.sql"))
		require.Zero(t, id(`SELECT COUNT(*) FROM information_schema.tables WHERE table_name='connector_sync_runs'`))
		require.Equal(t, "false false false 0.00", text(`INSERT INTO marketplace_settings(connection_id,company_id) VALUES($1,$2) RETURNING import_orders||' '||send_shipments||' '||send_stock||' '||tolerance`, connection, company), "off until somebody switches it on")
		sale := id(`INSERT INTO sales_orders(doc_number,company_id,customer_id,order_date,created_by) VALUES(gen_random_uuid(),$1,$2,'2026-12-01',$3) RETURNING id`, company, customer, user)
		for order, state := range map[string]string{"1": "WAITING", "2": "PROBLEM", "3": "SKIPPED", "4": "IMPORTED"} {
			var made any
			if state == "IMPORTED" {
				made = sale
			}
			exec(`INSERT INTO marketplace_orders(company_id,connection_id,remote_id,name,ordered_at,remote_updated_at,currency,total,snapshot,state,sales_order_id) VALUES($1,$2,$3,'x',NOW(),NOW(),'IDR',1,'{"lines":[]}',$4,$5)`, company, connection, order, state, made)
		}
		exec(`UPDATE outbox_events SET published_at=NOW(),publish_attempts=1 WHERE company_id=$1`, company) // the worker has stored them

		require.NoError(t, run(runs+".down.sql"))
		require.NoError(t, run(orders+".down.sql"))
		require.Equal(t, "ecommerce.order.created 1 0,ecommerce.order.created 2 0", held())
		require.EqualValues(t, 1, id(`SELECT COUNT(*) FROM sales_orders WHERE id=$1`, sale))
	}
	require.NoError(t, run(orders+".up.sql"))
	require.NoError(t, run(runs+".up.sql"))
	require.Equal(t, "ecommerce.order.created 1 0,ecommerce.order.created 2 0", held())

	// One row for an order, of the company of its connection.
	_, err := tx.Exec(t.Context(), `INSERT INTO marketplace_settings(connection_id,company_id) SELECT $1,MIN(id) FROM companies WHERE id<>$2`, connection, company)
	require.ErrorContains(t, err, "marketplace_settings_connection_id_company_id_fkey")
}
