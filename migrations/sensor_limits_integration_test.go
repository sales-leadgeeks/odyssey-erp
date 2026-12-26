//go:build integration

package migrations

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestASensorKeepsItsOldestOpenAlert(t *testing.T) {
	const name = "000232_sensor_limits"
	tx, run := rewind(t, name)
	ctx := context.Background()
	exec := func(query string) error {
		_, err := tx.Exec(ctx, query)
		return err
	}
	refused := func(query, constraint string) {
		t.Helper()
		require.NoError(t, exec(`SAVEPOINT s`))
		require.ErrorContains(t, exec(query), constraint)
		require.NoError(t, exec(`ROLLBACK TO SAVEPOINT s`))
	}
	open := func() (text string) {
		t.Helper()
		require.NoError(t, tx.QueryRow(ctx, `SELECT COALESCE(STRING_AGG(description,' ' ORDER BY description) FILTER (WHERE resolved_at IS NULL),'') FROM cmms_predictive_alerts p JOIN companies c ON c.id=p.company_id WHERE c.code='M232'`).Scan(&text))
		return text
	}
	// Two models each had an open alert of the same sensor; alerts of sensors that are gone do not count.
	require.NoError(t, exec(`WITH c AS (INSERT INTO companies(code,name) VALUES('M232','x') RETURNING id), a AS (INSERT INTO assets(company_id,code,name) SELECT id,'M232','x' FROM c RETURNING id,company_id),
		s AS (INSERT INTO cmms_iot_sensors(company_id,asset_id,sensor_code,sensor_type) SELECT company_id,id,'M232','x' FROM a RETURNING id),
		m AS (INSERT INTO cmms_predictive_models(company_id,asset_type,model_name,version,accuracy) SELECT id,'x','x',v,0.5 FROM c,UNNEST(ARRAY['1','2']) v RETURNING id,version)
		INSERT INTO cmms_predictive_alerts(company_id,asset_id,sensor_id,model_id,severity,description) SELECT a.company_id,a.id,s.id,m.id,'CRITICAL','model'||m.version FROM a,s,m
		UNION ALL SELECT a.company_id,a.id,NULL,NULL,'CRITICAL','gone'||n FROM a,GENERATE_SERIES(1,2) n`))
	require.NoError(t, exec(`UPDATE cmms_predictive_alerts SET description='first' WHERE id=(SELECT MIN(id) FROM cmms_predictive_alerts WHERE description LIKE 'model%')`))
	require.NoError(t, run(name+".up.sql"))
	require.Equal(t, "first gone1 gone2", open())
	refused(`INSERT INTO cmms_predictive_alerts(company_id,asset_id,sensor_id,severity,description) SELECT company_id,asset_id,id,'WARNING','x' FROM cmms_iot_sensors WHERE sensor_code='M232'`, "uq_cmms_sensor_alert_open")
	refused(`UPDATE cmms_iot_sensors SET alarm_low=5,alarm_high=4 WHERE sensor_code='M232'`, "limits_check")
	refused(`UPDATE cmms_iot_sensors SET warning_high='NaN' WHERE sensor_code='M232'`, "finite_numbers")
	require.NoError(t, exec(`UPDATE cmms_iot_sensors SET alarm_low=1,alarm_high=4 WHERE sensor_code='M232'`))
	require.NoError(t, exec(`INSERT INTO cmms_settings(company_id,keep_readings_days) SELECT id,30 FROM companies WHERE code='M232'`))
	require.NoError(t, run(name+".down.sql"))
	require.Equal(t, "first gone1 gone2", open())
	require.NoError(t, run(name+".up.sql"), "and again")
}
