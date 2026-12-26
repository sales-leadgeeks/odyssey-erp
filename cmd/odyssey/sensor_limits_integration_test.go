//go:build integration

package main

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/hibiken/asynq"
	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/cmms"
	"github.com/odyssey-erp/odyssey-erp/jobs"
)

// TestReadingsBeyondALimitRaiseTheAlert: limits are set on the page of the sensor, and what a device sends beyond one of
// them is an alert at once: one for a sensor, that says which limit and value, and can become a work order.
func TestReadingsBeyondALimitRaiseTheAlert(t *testing.T) {
	f := newHTTPSuiteFor(t, "full")
	company, _, _ := f.company("A")
	other, _, _ := f.company("B")
	all := []string{"cmms.asset.view", "cmms.asset.manage", "cmms.work_order.view", "cmms.work_order.execute", "cmms.work_order.close", "cmms.request.create"}
	mechanic := f.user("mechanic", company, all...)
	f.user("viewer", company, "cmms.asset.view", "cmms.work_order.view")
	f.user("stranger", other, all...)
	c, viewer, stranger := f.signIn("mechanic"), f.signIn("viewer"), f.signIn("stranger")
	asset := f.id(`INSERT INTO assets(company_id,code,name) VALUES($1,'KMP','Kompresor') RETURNING id`, company)
	_, said := c.tell("/cmms/sensors", url.Values{"code": {"T-1"}, "kind": {"suhu"}, "asset_id": {fmt.Sprint(asset)}})
	require.Contains(t, said, "No limits")
	sensor := f.id(`SELECT id FROM cmms_iot_sensors WHERE company_id=$1`, company)
	page := fmt.Sprintf("/cmms/sensors/%d", sensor)
	press := f.device(company, "press", "cmms.readings.write")
	start, n := time.Now().Add(-3*time.Hour).Truncate(time.Second), 0
	// measure sends values one minute after the other, in one delivery.
	measure := func(values ...string) {
		t.Helper()
		items := make([]string, len(values))
		for i, value := range values {
			n++
			items[i] = measured("T-1", fmt.Sprint(n), start.Add(time.Duration(n)*time.Minute).Format(time.RFC3339), value)
		}
		status, delivery, body := press.send(readings, list("readings", items...))
		require.Equal(t, http.StatusOK, status, body)
		require.Equal(t, len(values), delivery.Stored)
	}
	alerts := func() string {
		return f.text(`SELECT COALESCE(STRING_AGG(CASE WHEN resolved_at IS NULL THEN 'open' ELSE 'done' END||' '||severity||' '||SPLIT_PART(description,' / ',2),'; ' ORDER BY id),'') FROM cmms_predictive_alerts WHERE sensor_id=$1`, sensor)
	}

	// Without limits nothing is too much, and nobody else sets them.
	measure("5000")
	require.Empty(t, alerts())
	limits := url.Values{"alarm_low": {"-5"}, "warning_low": {"0.5"}, "warning_high": {"80"}, "alarm_high": {"90"}, "unit": {"°C"}}
	require.Equal(t, http.StatusForbidden, viewer.do(http.MethodPost, page, limits, nil).Code)
	require.Equal(t, http.StatusNotFound, stranger.do(http.MethodPost, page, limits, nil).Code)
	require.Equal(t, http.StatusNotFound, stranger.do(http.MethodGet, page, nil, nil).Code)
	require.NotContains(t, viewer.do(http.MethodGet, page, nil, nil).Body.String(), `name="alarm_high"`)
	for want, wrong := range map[string]url.Values{"The order of the limits": {"alarm_high": {"70"}, "warning_high": {"80"}}, "Enter proper numbers": {"alarm_high": {"NaN"}}} {
		status, said := c.tell(page, wrong)
		require.Equal(t, http.StatusBadRequest, status)
		require.Contains(t, said, want)
		require.Contains(t, said, `value="`+wrong.Get("alarm_high")+`"`, "what was typed stays")
	}

	// The latest reading is beyond the new limits: that is said at once, and once.
	_, said = c.tell(page, limits)
	require.Contains(t, said, "Saved")
	require.Contains(t, said, "Changed by")
	require.Equal(t, "-5 0.5 80 90 °C", f.text(`SELECT CONCAT_WS(' ',TRIM_SCALE(alarm_low),TRIM_SCALE(warning_low),TRIM_SCALE(warning_high),TRIM_SCALE(alarm_high),unit) FROM cmms_iot_sensors WHERE id=$1 AND limits_changed_by=$2 AND limits_changed_at IS NOT NULL`, sensor, mechanic))
	require.Equal(t, "- - - -  > -5 0.5 80 90 °C", f.text(`SELECT (meta->>'from')||' > '||(meta->>'to') FROM audit_logs WHERE entity='cmms_iot_sensor' AND action='limits' AND entity_id=$1 AND actor_id=$2 AND company_id=$3`, fmt.Sprint(sensor), mechanic, company))
	require.Equal(t, "open CRITICAL T-1: 5000 °C is above the alarm limit 90 °C", alerts())
	measure("5001", "-6")
	require.Equal(t, "open CRITICAL T-1: 5000 °C is above the alarm limit 90 °C", alerts(), "one for a sensor")

	resolve := func(order bool) {
		t.Helper()
		id := f.id(`SELECT id FROM cmms_predictive_alerts WHERE sensor_id=$1 AND resolved_at IS NULL`, sensor)
		_, said := c.tell(fmt.Sprintf("/cmms/sensors/alerts/%d/resolve", id), url.Values{"work_order": {fmt.Sprint(order)}})
		require.NotContains(t, said, `data-flash-kind="danger"`)
	}
	now := func() { start = time.Now().Add(-time.Duration(n) * time.Minute) } // what follows is measured from now on

	// Somebody has dealt with it. What was measured before that comes late and is no news; what is measured then is.
	resolve(false)
	measure("95")
	require.NotContains(t, alerts(), "open")
	now()
	measure("80", "0.5")
	require.NotContains(t, alerts(), "open", "at a limit is within")
	measure("81.25", "82")
	require.Contains(t, alerts(), "open WARNING T-1: 81.25 °C is above the warning limit 80 °C")

	// As a work order: another warning waits for it, but an alarm does not.
	resolve(true)
	order := f.id(`SELECT o.id FROM work_orders o JOIN cmms_predictive_alerts p ON p.work_order_id=o.id WHERE p.sensor_id=$1 AND o.asset_id=$2 AND o.description LIKE 'T-1: 81.25 °C di atas batas peringatan 80 °C / %'`, sensor, asset)
	now()
	measure("0.4")
	require.NotContains(t, alerts(), "open")
	measure("-5.5")
	require.Contains(t, alerts(), "open CRITICAL T-1: -5.5 °C is below the alarm limit -5 °C")
	resolve(false)
	f.exec(`UPDATE work_orders SET status='COMPLETED' WHERE id=$1`, order)
	now()
	measure("0.25")
	require.Contains(t, alerts(), "open WARNING T-1: 0.25 °C is below the warning limit 0.5 °C", "the work is done, and it did not help")
	measure("91")
	require.Contains(t, alerts(), "open CRITICAL T-1: 91 °C is above the alarm limit 90 °C", "it got worse")
	require.EqualValues(t, 4, f.id(`SELECT COUNT(*) FROM cmms_predictive_alerts WHERE sensor_id=$1`, sensor), "the same alert")

	// What the page shows, and nothing of all this in the audit trail but what people did.
	html := viewer.do(http.MethodGet, page, nil, nil).Body.String()
	require.Contains(t, html, "<polyline")
	require.Contains(t, html, "5.000 <span data-verbatim>°C</span>")
	require.Contains(t, html, fmt.Sprintf(`<a href="/cmms/work-orders/%d">`, order))
	require.Contains(t, viewer.do(http.MethodGet, "/cmms/sensors", nil, nil).Body.String(), `<a href="`+page+`">T-1</a>`)
	require.Zero(t, f.id(`SELECT COUNT(*) FROM audit_logs WHERE entity='cmms_iot_reading'`))
	require.Equal(t, "create,limits,resolve", f.text(`SELECT STRING_AGG(DISTINCT action,',' ORDER BY action) FROM audit_logs WHERE entity IN ('cmms_iot_sensor','cmms_predictive_alert') AND company_id=$1`, company))
}

// TestOldReadingsAreRemoved: when a company says so, and only its own.
func TestOldReadingsAreRemoved(t *testing.T) {
	f := newHTTPSuiteFor(t, "full")
	company, _, _ := f.company("A")
	other, _, _ := f.company("B")
	f.user("boss", company, "cmms.asset.view", "cmms.admin")
	f.user("mechanic", company, "cmms.asset.view", "cmms.asset.manage")
	boss, mechanic := f.signIn("boss"), f.signIn("mechanic")
	sensors := map[int64]int64{}
	for _, owner := range []int64{company, other} {
		asset := f.id(`INSERT INTO assets(company_id,code,name) VALUES($1,'A','A') RETURNING id`, owner)
		sensors[owner] = f.id(`INSERT INTO cmms_iot_sensors(company_id,asset_id,sensor_code,sensor_type,last_reading_value,last_reading_at) VALUES($1,$2,'S','x',1,NOW()) RETURNING id`, owner, asset)
		f.exec(`INSERT INTO cmms_iot_readings(sensor_id,value,timestamp) SELECT $1,n,NOW()-MAKE_INTERVAL(days => n) FROM UNNEST(ARRAY[0,29,31,400]) n`, sensors[owner])
	}
	kept := func(company int64) string {
		return f.text(`SELECT COALESCE(STRING_AGG(TRIM_SCALE(value)::text,' ' ORDER BY value),'') FROM cmms_iot_readings WHERE sensor_id=$1`, sensors[company])
	}
	service := cmms.NewService(cmms.NewRepository(f.pool))
	night := func() {
		require.NoError(t, jobs.HandleCMMSOldReadings(slog.New(slog.DiscardHandler), service.RemoveOldReadings)(context.Background(), asynq.NewTask(jobs.TaskCMMSOldReadings, nil)))
	}
	night()
	require.Equal(t, "0 29 31 400", kept(company), "for ever, unless somebody decides")

	keep := func(days string) url.Values { return url.Values{"days": {days}} }
	require.Equal(t, http.StatusForbidden, mechanic.do(http.MethodPost, "/cmms/sensors/keep", keep("30"), nil).Code)
	require.NotContains(t, mechanic.do(http.MethodGet, "/cmms/sensors", nil, nil).Body.String(), "/cmms/sensors/keep")
	for _, wrong := range []string{"0", "-1", "x", "99999"} {
		_, said := boss.tell("/cmms/sensors/keep", keep(wrong))
		require.Contains(t, said, "number of days from 1", wrong)
	}
	_, said := boss.tell("/cmms/sensors/keep", keep("30"))
	require.Contains(t, said, "Days kept:</span> 30")
	night()
	require.Equal(t, "0 29", kept(company))
	require.Equal(t, "0 29 31 400", kept(other))
	require.Equal(t, "1", f.text(`SELECT TRIM_SCALE(last_reading_value)::text FROM cmms_iot_sensors WHERE id=$1`, sensors[company]))
	_, said = boss.tell("/cmms/sensors/keep", keep(""))
	require.Contains(t, said, "kept for ever")
	require.Equal(t, "0 30,30 0", f.text(`SELECT STRING_AGG((meta->>'from_days')||' '||(meta->>'to_days'),',' ORDER BY id) FROM audit_logs WHERE entity='cmms_settings' AND company_id=$1`, company))
}
