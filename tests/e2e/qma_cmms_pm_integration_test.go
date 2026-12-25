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
	"sync"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/cmms"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// TestQMACMMSMeterPMGeneration creates a METER_BASED schedule through the
// form and checks that it is seeded from the latest reading, fires once the
// meter passes it and advances by the frequency.
func TestQMACMMSMeterPMGeneration(t *testing.T) {
	p, f := newRC11Fixture(t)
	h := newRC11CMMSHarness(t, p, f)
	now := shared.BusinessToday()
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
	today := shared.BusinessToday().Format("2006-01-02")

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

// qmaDueCalendarSchedule inserts an active MONTHLY schedule on the fixture
// asset that fell due yesterday and returns its id.
func qmaDueCalendarSchedule(t *testing.T, h *rc11CMMSHarness, name string) int64 {
	t.Helper()
	var id int64
	require.NoError(t, h.pool.QueryRow(context.Background(), `INSERT INTO pm_schedules(company_id,asset_id,name,frequency_type,frequency_value,next_due_date,active)
		VALUES($1,$2,$3,'MONTHLY',1,CURRENT_DATE - 1,true) RETURNING id`, h.f.CompanyID, h.f.AssetID, name).Scan(&id))
	return id
}

// TestQMACMMSPMGenerationRace runs two overlapping due scans for one due
// calendar schedule: the compare-and-set on the schedule lets exactly one of
// them create the work order, and neither returns an error.
func TestQMACMMSPMGenerationRace(t *testing.T) {
	p, f := newRC11Fixture(t)
	h := newRC11CMMSHarness(t, p, f)
	ctx := context.Background()
	schedID := qmaDueCalendarSchedule(t, h, "QMA PM race "+f.Suffix)
	before := h.str(`SELECT next_due_date::text FROM pm_schedules WHERE id=$1`, schedID)

	const workers = 2
	conns := make([]*pgxpool.Conn, 0, workers)
	for i := 0; i < workers; i++ {
		c, err := p.Acquire(ctx)
		require.NoError(t, err)
		conns = append(conns, c)
	}
	for _, c := range conns {
		c.Release()
	}

	var (
		wg    sync.WaitGroup
		start = make(chan struct{})
		errs  = make([]error, workers)
	)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			_, errs[i] = h.svc.GenerateDuePMWorkOrders(ctx, f.CompanyID, f.AdminID)
		}(i)
	}
	close(start)
	wg.Wait()

	for i := 0; i < workers; i++ {
		require.NoError(t, errs[i], "scan %d", i)
	}
	require.Equal(t, 1, h.count(`SELECT COUNT(*) FROM work_orders WHERE company_id=$1 AND pm_schedule_id=$2`, f.CompanyID, schedID))
	require.NotEqual(t, before, h.str(`SELECT next_due_date::text FROM pm_schedules WHERE id=$1`, schedID), "schedule advanced")
}

// TestQMACMMSPMGenerationStaleExpected generates a schedule's work order once
// and then retries with the schedule as first loaded (stale next_due_date):
// the compare-and-set refuses it with ErrPMScheduleAdvanced before inserting
// a second work order, and the schedule keeps its advanced due date.
func TestQMACMMSPMGenerationStaleExpected(t *testing.T) {
	p, f := newRC11Fixture(t)
	h := newRC11CMMSHarness(t, p, f)
	ctx := context.Background()
	repo := cmms.NewRepository(p)
	schedID := qmaDueCalendarSchedule(t, h, "QMA PM stale "+f.Suffix)

	sched, err := repo.GetPMSchedule(ctx, schedID, f.CompanyID)
	require.NoError(t, err)
	require.NotNil(t, sched.NextDueDate)
	next := sched.NextDueDate.AddDate(0, 1, 0)
	req := func(title string) cmms.CreateWorkOrderRequest {
		assetID := f.AssetID
		return cmms.CreateWorkOrderRequest{
			CompanyID: f.CompanyID, Title: title, AssetID: &assetID, Priority: cmms.PriorityMedium,
			Category: "PREVENTIVE", RequesterID: f.AdminID, ActorID: f.AdminID,
		}
	}

	wo, err := repo.GeneratePMWorkOrderTx(ctx, req("QMA stale first"), "WO-QMA-S1-"+f.Suffix, sched, next, 0)
	require.NoError(t, err)
	require.Equal(t, 1, h.count(`SELECT COUNT(*) FROM work_orders WHERE id=$1 AND pm_schedule_id=$2`, wo.ID, schedID))
	advanced := h.str(`SELECT next_due_date::text || '|' || updated_at::text FROM pm_schedules WHERE id=$1`, schedID)
	require.True(t, strings.HasPrefix(advanced, next.Format("2006-01-02")+"|"), "advanced to %s: %s", next.Format("2006-01-02"), advanced)

	_, err = repo.GeneratePMWorkOrderTx(ctx, req("QMA stale second"), "WO-QMA-S2-"+f.Suffix, sched, next.AddDate(0, 1, 0), 0)
	require.ErrorIs(t, err, cmms.ErrPMScheduleAdvanced)
	require.Equal(t, 1, h.count(`SELECT COUNT(*) FROM work_orders WHERE company_id=$1 AND pm_schedule_id=$2`, f.CompanyID, schedID))
	require.Zero(t, h.count(`SELECT COUNT(*) FROM work_orders WHERE company_id=$1 AND number=$2`, f.CompanyID, "WO-QMA-S2-"+f.Suffix))
	require.Equal(t, advanced, h.str(`SELECT next_due_date::text || '|' || updated_at::text FROM pm_schedules WHERE id=$1`, schedID), "schedule unchanged")
}
