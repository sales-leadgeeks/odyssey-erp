//go:build integration

package main

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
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
	require.Zero(t, f.id(`SELECT COUNT(*) FROM audit_logs WHERE entity='cmms_iot_reading' AND company_id=$1`, company), "a device sent them")
	require.Equal(t, "create,limits,resolve", f.text(`SELECT STRING_AGG(DISTINCT action,',' ORDER BY action) FROM audit_logs WHERE entity IN ('cmms_iot_sensor','cmms_predictive_alert') AND company_id=$1`, company))
}

// watched is a sensor that raises alerts above 80 and 90, with somebody who looks after it and its device.
type watched struct {
	*httpSuite
	sensor  int64
	page    string
	keeper  *sweepClient
	machine device
	sent    int
}

func newWatched(t *testing.T) *watched {
	f := newHTTPSuiteFor(t, "full")
	company, _, _ := f.company("A")
	f.user("keeper", company, "cmms.asset.view", "cmms.asset.manage", "cmms.work_order.execute")
	asset := f.id(`INSERT INTO assets(company_id,code,name) VALUES($1,'KMP','Kompresor') RETURNING id`, company)
	sensor := f.id(`INSERT INTO cmms_iot_sensors(company_id,asset_id,sensor_code,sensor_type,warning_high,alarm_high) VALUES($1,$2,'T-1','suhu',80,90) RETURNING id`, company, asset)
	return &watched{httpSuite: f, sensor: sensor, page: fmt.Sprintf("/cmms/sensors/%d", sensor), keeper: f.signIn("keeper"), machine: f.device(company, "machine", "cmms.readings.write")}
}

// at is a reading so long from now.
func (w *watched) at(from time.Duration, value string) string {
	w.sent++
	return measured("T-1", fmt.Sprint(w.sent), time.Now().Add(from).Format(time.RFC3339Nano), value)
}

func (w *watched) delivers(items ...string) {
	w.t.Helper()
	status, delivery, body := w.machine.send(readings, list("readings", items...))
	require.Equal(w.t, http.StatusOK, status, body)
	require.Equal(w.t, len(items), delivery.Stored, body)
}

// open is the open alert of the sensor in short, empty without one.
func (w *watched) open() string {
	return w.text(`SELECT COALESCE((SELECT severity||' '||SPLIT_PART(description,' ',2) FROM cmms_predictive_alerts WHERE sensor_id=$1 AND resolved_at IS NULL),'')`, w.sensor)
}

func (w *watched) resolves() {
	w.t.Helper()
	alert := w.id(`SELECT id FROM cmms_predictive_alerts WHERE sensor_id=$1 AND resolved_at IS NULL`, w.sensor)
	_, said := w.keeper.tell(fmt.Sprintf("/cmms/sensors/alerts/%d/resolve", alert), url.Values{"work_order": {"false"}})
	require.Contains(w.t, said, "The alert was dealt with")
}

// TestWhatIsMeasuredAfterAnAlertWasDealtWithIsNews, whatever else comes with it from before.
func TestWhatIsMeasuredAfterAnAlertWasDealtWithIsNews(t *testing.T) {
	const before, after = -time.Hour, 2 * time.Second // the clock of the device may be ahead
	w := newWatched(t)
	for _, tt := range []struct {
		name  string
		items []string
		want  string
	}{
		{"an alarm before, a warning after", []string{w.at(before, "95"), w.at(after, "81")}, "WARNING 81"},
		{"a warning before, another after", []string{w.at(before, "82"), w.at(after, "83")}, "WARNING 83"},
		{"a backlog across the moment", []string{w.at(before, "96"), w.at(before+time.Minute, "85"), w.at(after, "70"), w.at(after, "84"), w.at(after, "97")}, "CRITICAL 97"},
		{"only from before", []string{w.at(before, "95"), w.at(before, "81")}, ""},
	} {
		w.delivers(w.at(-time.Second, "99"))
		require.Equal(t, "CRITICAL 99", w.open(), tt.name)
		w.resolves()
		w.delivers(tt.items...)
		require.Equal(t, tt.want, w.open(), tt.name)
		w.exec(`DELETE FROM cmms_predictive_alerts WHERE sensor_id=$1`, w.sensor)
	}

	// Limits that somebody changes afterwards are looked at anew, but the same limits are not, nor another unit.
	w.delivers(w.at(10*time.Second, "75"), w.at(-time.Second, "99"))
	w.resolves()
	same := url.Values{"warning_high": {"80"}, "alarm_high": {"90"}, "unit": {"°C"}}
	w.exec(`UPDATE cmms_iot_sensors SET last_reading_at=NOW()-INTERVAL '1 hour',last_reading_value=88 WHERE id=$1`, w.sensor)
	_, said := w.keeper.tell(w.page, same)
	require.Contains(t, said, "Saved")
	require.Empty(t, w.open())
	same.Set("alarm_high", "87")
	_, said = w.keeper.tell(w.page, same)
	require.Contains(t, said, "Saved")
	require.Equal(t, "CRITICAL 88", w.open())
}

// TestALateReadingIsNotTheLatest, also when those after it have been removed.
func TestALateReadingIsNotTheLatest(t *testing.T) {
	w := newWatched(t)
	latest := func() string {
		return w.text(`SELECT TRIM_SCALE(last_reading_value)::text FROM cmms_iot_sensors WHERE id=$1`, w.sensor)
	}
	w.delivers(w.at(-48*time.Hour, "70"))
	w.exec(`DELETE FROM cmms_iot_readings WHERE sensor_id=$1`, w.sensor)
	w.delivers(w.at(-72*time.Hour, "60"))
	require.Equal(t, "70", latest())
	w.delivers(w.at(-24*time.Hour, "50"))
	require.Equal(t, "50", latest())
}

// TestASensorIsReadAndChangedAtTheSameMoment: whoever is second waits for the first, and goes by what they did.
func TestASensorIsReadAndChangedAtTheSameMoment(t *testing.T) {
	w := newWatched(t)
	deliver := func(items ...string) <-chan int {
		answer := make(chan int, 1)
		req := httptest.NewRequest(http.MethodPost, readings, strings.NewReader(list("readings", items...)))
		req.Header.Set("X-API-Key", w.machine.key)
		go func() {
			recorder := httptest.NewRecorder()
			w.router.ServeHTTP(recorder, req)
			answer <- recorder.Code
		}()
		return answer
	}

	// Somebody saves stricter limits. The reading is beyond them, and those who save them do not see it yet.
	commit := w.hold(`UPDATE cmms_iot_sensors SET warning_high=60,alarm_high=70 WHERE id=$1`, w.sensor)
	answer := deliver(w.at(-time.Minute, "75"))
	w.waitForLock()
	commit()
	require.Equal(t, http.StatusOK, <-answer)
	require.Equal(t, "CRITICAL 75", w.open())

	// Two deliveries, the newer one first: one alert, the worse one, and the latest reading is the newer one.
	w.exec(`DELETE FROM cmms_predictive_alerts WHERE sensor_id=$1`, w.sensor)
	commit = w.hold(`SELECT 1 FROM cmms_iot_sensors WHERE id=$1 FOR UPDATE`, w.sensor)
	newer, older := w.at(time.Second, "65"), w.at(-time.Second, "77")
	first := deliver(newer)
	w.waitForLock()
	second := deliver(older)
	w.waitForLocks(2)
	commit()
	require.Equal(t, http.StatusOK, <-first)
	require.Equal(t, http.StatusOK, <-second)
	require.Equal(t, "CRITICAL 77", w.open())
	require.Equal(t, "65", w.text(`SELECT TRIM_SCALE(last_reading_value)::text FROM cmms_iot_sensors WHERE id=$1`, w.sensor))
	require.EqualValues(t, 1, w.id(`SELECT COUNT(*) FROM cmms_predictive_alerts WHERE sensor_id=$1`, w.sensor))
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
