//go:build integration

package migrations

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestMessagesOfEarlierReleasesAreEmptied000292: what people have written, and their numbers, do not stay; nothing that waited
// goes out, and other connections keep theirs. Twice, with the way back.
func TestMessagesOfEarlierReleasesAreEmptied000292(t *testing.T) {
	const name = "000292_messaging"
	tx, run := rewind(t, name)
	id := func(query string, args ...any) (out int64) {
		t.Helper()
		require.NoError(t, tx.QueryRow(t.Context(), query, args...).Scan(&out), query)
		return out
	}
	company := id(`INSERT INTO companies(code,name) VALUES('MS292','x') RETURNING id`)
	connection := func(provider, kind string) int64 {
		return id(`INSERT INTO connector_connections(company_id,provider,type,name,secret_ref,status) VALUES($1,$2,$3,'x','x','healthy') RETURNING id`, company, provider, kind)
	}
	whatsapp, dhl := connection("whatsapp", "messaging"), connection("dhl", "shipping")
	for _, one := range []struct {
		connection  int64
		kind, state string
	}{{whatsapp, "messaging.send", "pending"}, {whatsapp, "messaging.send", "completed"}, {whatsapp, "messaging.send", "dead_letter"}, {dhl, "shipment.book", "pending"}} {
		id(`INSERT INTO connector_outbox_commands(company_id,connection_id,command_type,correlation_id,payload,state,answer) VALUES($1,$2,$3,gen_random_uuid(),'{"to":"6281234567890"}',$4,'{"wa_id":"6281234567890"}') RETURNING id`, company, one.connection, one.kind, one.state)
	}
	for _, one := range []int64{whatsapp, dhl} {
		id(`INSERT INTO connector_inbox_events(company_id,connection_id,provider_event_id,raw_payload) VALUES($1,$2,'x','{"from":"6281234567890"}') RETURNING id`, company, one)
	}
	id(`INSERT INTO outbox_events(company_id,correlation_id,event_type,aggregate_type,aggregate_id,payload) VALUES($1,gen_random_uuid(),'messaging.failed','ConnectorConnection',$2,'{"from":"6281234567890"}') RETURNING id`, company, whatsapp)
	for range 2 {
		require.NoError(t, run(name+".up.sql"))
		var states string
		require.NoError(t, tx.QueryRow(t.Context(), `SELECT STRING_AGG(command_type||' '||state||' '||(payload<>'{}'),', ' ORDER BY id) FROM connector_outbox_commands WHERE company_id=$1`, company).Scan(&states))
		require.Equal(t, "messaging.send failed false, messaging.send completed false, messaging.send failed false, shipment.book pending true", states)
		require.EqualValues(t, 1, id(`SELECT COUNT(*) FROM connector_inbox_events WHERE company_id=$1 AND raw_payload<>'{}'`, company))
		require.Zero(t, id(`SELECT COUNT(*) FROM outbox_events WHERE company_id=$1 AND (published_at IS NULL OR payload<>'{}')`, company))
		require.EqualValues(t, 1, id(`INSERT INTO messaging_settings(connection_id,company_id) VALUES($1,$2) RETURNING CASE WHEN switched_on THEN 0 ELSE 1 END`, whatsapp, company), "off")
		id(`INSERT INTO notification_preferences(user_id,notification_type,whatsapp_enabled) VALUES((SELECT MIN(id) FROM users),'ms292',TRUE) ON CONFLICT (user_id,notification_type) DO UPDATE SET whatsapp_enabled=TRUE RETURNING user_id`)
		require.NoError(t, run(name+".down.sql"))
		require.Zero(t, id(`SELECT COUNT(*) FROM notification_preferences WHERE whatsapp_enabled`), "an earlier release would send to numbers that nobody has proved")
	}
}
