//go:build integration

package e2e

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestQMACMMSMeterPMGeneration creates a METER_BASED schedule through the
// form and checks that it is seeded from the latest reading, fires once the
// meter passes it and advances by the frequency.
func TestQMACMMSMeterPMGeneration(t *testing.T) {
	p, f := newRC11Fixture(t)
	h := newRC11CMMSHarness(t, p, f)
	now := time.Now().UTC()
	// meter_readings.reading_date is a DATE; distinct days keep "latest"
	// unambiguous for the due check.
	yesterday := now.AddDate(0, 0, -1).Format("2006-01-02")
	today := now.Format("2006-01-02")
	assetPath := fmt.Sprintf("/cmms/assets/%d", f.AssetID)
	readingsPath := assetPath + "/meter-readings"
	runDue := func() rc11Result {
		return h.post("/cmms/pm-schedules/run-due", "/cmms/pm-schedules", nil)
	}

	h.requireFlash(h.post(readingsPath, assetPath, url.Values{
		"reading_type": {"HOURS"}, "value": {"100"}, "reading_date": {yesterday},
	}), "success")

	// A meter schedule without a reading type is refused.
	refused := h.post("/cmms/pm-schedules", "/cmms/pm-schedules/new", url.Values{
		"asset_id": {strconv.FormatInt(f.AssetID, 10)}, "name": {"QMA meter PM without type"},
		"frequency_type": {"METER_BASED"}, "frequency_value": {"50"}, "active": {"true"},
	})
	h.requireFlash(refused, "danger")
	require.Zero(t, h.count(`SELECT COUNT(*) FROM pm_schedules WHERE company_id=$1 AND name='QMA meter PM without type'`, f.CompanyID))

	create := h.post("/cmms/pm-schedules", "/cmms/pm-schedules/new", url.Values{
		"asset_id": {strconv.FormatInt(f.AssetID, 10)}, "name": {"QMA meter PM"},
		"frequency_type": {"METER_BASED"}, "frequency_value": {"50"}, "meter_reading_type": {"HOURS"}, "active": {"true"},
	})
	require.Equal(t, http.StatusSeeOther, create.status)
	schedID, err := strconv.ParseInt(strings.TrimPrefix(create.location, "/cmms/pm-schedules/"), 10, 64)
	require.NoError(t, err, "create PM schedule redirect %q flash %+v", create.location, create.flash)
	require.Equal(t, "150", h.str(`SELECT COALESCE(next_due_meter::text,'NULL') FROM pm_schedules WHERE id=$1 AND company_id=$2`, schedID, f.CompanyID),
		"next_due_meter = latest reading + frequency")
	require.Equal(t, "NULL", h.str(`SELECT COALESCE(next_due_date::text,'NULL') FROM pm_schedules WHERE id=$1`, schedID))
	require.Equal(t, 1, h.count(`SELECT COUNT(*) FROM audit_logs WHERE entity='cmms_pm_schedule' AND entity_id=$1 AND action='create'
		AND (meta->>'next_due_meter')::float8 = 150`, strconv.FormatInt(schedID, 10)))

	// Not due yet: the meter is at 100.
	h.requireFlash(runDue(), "success")
	require.Zero(t, h.count(`SELECT COUNT(*) FROM work_orders WHERE pm_schedule_id=$1`, schedID))

	// The meter passes 150: exactly one preventive work order.
	h.requireFlash(h.post(readingsPath, readingsPath, url.Values{
		"reading_type": {"HOURS"}, "value": {"160"}, "reading_date": {today},
	}), "success")
	h.requireFlash(runDue(), "success")
	require.Equal(t, 1, h.count(`SELECT COUNT(*) FROM work_orders WHERE company_id=$1 AND pm_schedule_id=$2 AND category='PREVENTIVE' AND asset_id=$3`,
		f.CompanyID, schedID, f.AssetID))
	require.Equal(t, "200", h.str(`SELECT next_due_meter::text FROM pm_schedules WHERE id=$1`, schedID))

	// Run again: the meter (160) is below 200, nothing new.
	h.requireFlash(runDue(), "success")
	require.Equal(t, 1, h.count(`SELECT COUNT(*) FROM work_orders WHERE pm_schedule_id=$1`, schedID))
	require.Equal(t, "200", h.str(`SELECT next_due_meter::text FROM pm_schedules WHERE id=$1`, schedID))
}

// TestQMACMMSMeterPMBackfill runs the 000139 backfill (read from the
// migration file and executed directly; it is idempotent) over schedules
// written the old way and checks which ones it seeds.
func TestQMACMMSMeterPMBackfill(t *testing.T) {
	p, f := newRC11Fixture(t)
	h := newRC11CMMSHarness(t, p, f)
	ctx := context.Background()
	today := time.Now().UTC().Format("2006-01-02")

	files, err := filepath.Glob("../../migrations/000139_*.up.sql")
	require.NoError(t, err)
	require.Len(t, files, 1, "000139 up migration")
	backfill, err := os.ReadFile(files[0])
	require.NoError(t, err)

	_, err = p.Exec(ctx, `INSERT INTO meter_readings(asset_id,reading_type,value,reading_date,entered_by)
		VALUES($1,'HOURS',100,$2::date,$3)`, f.AssetID, today, f.AdminID)
	require.NoError(t, err)
	insert := func(name, meterType string, nextDueMeter any, active bool) int64 {
		t.Helper()
		var id int64
		require.NoError(t, p.QueryRow(ctx, `INSERT INTO pm_schedules(company_id,asset_id,name,frequency_type,frequency_value,meter_reading_type,next_due_meter,active)
			VALUES($1,$2,$3,'METER_BASED',50,NULLIF($4,''),$5,$6) RETURNING id`, f.CompanyID, f.AssetID, name, meterType, nextDueMeter, active).Scan(&id))
		return id
	}
	seededID := insert("QMA backfill seeded", "HOURS", nil, true)
	noReadingID := insert("QMA backfill no reading", "CYCLES", nil, true)
	noTypeID := insert("QMA backfill no type", "", nil, true)
	inactiveID := insert("QMA backfill inactive", "HOURS", nil, false)
	presetID := insert("QMA backfill preset", "HOURS", 999.0, true)
	meter := func(id int64) string {
		t.Helper()
		return h.str(`SELECT COALESCE(next_due_meter::text,'NULL') FROM pm_schedules WHERE id=$1`, id)
	}

	for run := 1; run <= 2; run++ {
		_, err = p.Exec(ctx, string(backfill))
		require.NoError(t, err, "backfill run %d", run)
		require.Equal(t, "150", meter(seededID), "latest reading + frequency (run %d)", run)
		require.Equal(t, "50", meter(noReadingID), "frequency alone without a reading (run %d)", run)
		require.Equal(t, "NULL", meter(noTypeID), "no meter type: left for the finder query (run %d)", run)
		require.Equal(t, "NULL", meter(inactiveID), "inactive schedules are not seeded (run %d)", run)
		require.Equal(t, "999", meter(presetID), "an existing next_due_meter is kept (run %d)", run)
	}
}
