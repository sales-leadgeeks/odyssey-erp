//go:build integration

package migrations

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestReadingsWithoutAKeyStayAsTheyAre(t *testing.T) {
	const name = "000231_device_readings"
	tx, run := rewind(t, name)
	ctx := context.Background()
	exec := func(query string) error {
		_, err := tx.Exec(ctx, query)
		return err
	}
	stored := func() (text string) {
		t.Helper()
		require.NoError(t, tx.QueryRow(ctx, `SELECT (SELECT STRING_AGG(TRIM_SCALE(r.value)::text,' ' ORDER BY r.id) FROM cmms_iot_readings r JOIN cmms_iot_sensors s ON s.id=r.sensor_id WHERE s.sensor_code='M231')||' / '||
			(SELECT COUNT(*) FROM qms_ate_test_results WHERE product_serial='M231')`).Scan(&text))
		return text
	}
	// The same moment and value twice is no mistake that anybody could tell from two measurements.
	require.NoError(t, exec(`WITH c AS (INSERT INTO companies(code,name) VALUES('M231','x') RETURNING id), a AS (INSERT INTO assets(company_id,code,name) SELECT id,'M231','x' FROM c RETURNING id,company_id),
		s AS (INSERT INTO cmms_iot_sensors(company_id,asset_id,sensor_code,sensor_type) SELECT company_id,id,'M231','x' FROM a RETURNING id), r AS (INSERT INTO cmms_iot_readings(sensor_id,value,timestamp) SELECT s.id,v,'2026-01-01' FROM s,UNNEST(ARRAY[1.5,1.5,2]) v),
		e AS (INSERT INTO qms_ate_integrations(company_id,equipment_name,ip_address,protocol,status) SELECT id,'x','x','x','ONLINE' FROM c RETURNING id,company_id)
		INSERT INTO qms_ate_test_results(company_id,equipment_id,product_serial,test_sequence,pass,raw_data) SELECT company_id,id,'M231','x',TRUE,'' FROM e,GENERATE_SERIES(1,2)`))
	require.NoError(t, run(name+".up.sql"))
	require.Equal(t, "1.5 1.5 2 / 2", stored())
	insert := `INSERT INTO cmms_iot_readings(sensor_id,value,device_key) SELECT id,3,'k' FROM cmms_iot_sensors WHERE sensor_code='M231'`
	require.NoError(t, exec(insert))
	// The counter of a device begins again: the same key, at another time.
	require.NoError(t, exec(`INSERT INTO cmms_iot_readings(sensor_id,value,device_key,timestamp) SELECT id,4,'k',NOW()-INTERVAL '1 day' FROM cmms_iot_sensors WHERE sensor_code='M231'`))
	require.NoError(t, exec(`SAVEPOINT s`))
	require.ErrorContains(t, exec(insert), "uq_cmms_iot_readings_device_key")
	require.NoError(t, exec(`ROLLBACK TO SAVEPOINT s`))
	require.NoError(t, run(name+".down.sql"))
	require.Equal(t, "1.5 1.5 2 3 4 / 2", stored())
}
