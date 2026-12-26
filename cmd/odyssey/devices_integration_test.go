//go:build integration

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	apihttp "github.com/odyssey-erp/odyssey-erp/internal/api"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// device sends to the API with a key, as a machine does: without a session, a cookie or a token.
type device struct {
	f   *httpSuite
	key string
}

func (f *httpSuite) device(company int64, name string, scopes ...string) device {
	key := name + f.suffix
	id := f.id(`INSERT INTO api_keys(company_id,name,key_hash,created_by) SELECT $1,$2,$3,MIN(id) FROM users RETURNING id`, company, name, apihttp.HashKey(key))
	f.exec(`INSERT INTO api_key_scopes(api_key_id,scope) SELECT $1,UNNEST($2::text[])`, id, scopes)
	return device{f, key}
}

func (d device) send(path, body string) (int, shared.Delivery, string) {
	d.f.t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	if d.key != "" {
		req.Header.Set("X-API-Key", d.key)
	}
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	d.f.router.ServeHTTP(w, req)
	var delivery shared.Delivery
	if w.Code != http.StatusForbidden {
		require.NoError(d.f.t, json.Unmarshal(w.Body.Bytes(), &delivery), w.Body.String())
	}
	return w.Code, delivery, w.Body.String()
}

const readings = "/api/v1/cmms/readings"

func measured(sensor, key, at, value string) string {
	return fmt.Sprintf(`{"sensor":%q,"key":%q,"at":%q,"value":%s}`, sensor, key, at, value)
}

func list(name string, items ...string) string {
	return fmt.Sprintf(`{%q:[%s]}`, name, strings.Join(items, ","))
}

// TestDevicesSendReadings: with a key of the company and no session, each reading once, and what is wrong is refused
// without holding up the rest.
func TestDevicesSendReadings(t *testing.T) {
	f := newHTTPSuiteFor(t, "full")
	company, _, _ := f.company("A")
	other, _, _ := f.company("B")
	f.user("mechanic", company, "cmms.asset.view", "cmms.asset.manage")
	f.user("viewer", company, "cmms.asset.view")
	c := f.signIn("mechanic")
	sensor := func(company int64, code string) int64 {
		asset := f.id(`INSERT INTO assets(company_id,code,name) VALUES($1,$2,$2) RETURNING id`, company, code)
		return f.id(`INSERT INTO cmms_iot_sensors(company_id,asset_id,sensor_code,sensor_type) VALUES($1,$2,$3,'suhu') RETURNING id`, company, asset, code)
	}
	ours, broken, theirs := sensor(company, "T-1"), sensor(company, "T-2"), sensor(other, "T-9")
	f.exec(`UPDATE cmms_iot_sensors SET status='INACTIVE' WHERE id=$1`, broken)
	press := f.device(company, "press", "cmms.readings.write")
	stored := func() int64 {
		return f.id(`SELECT COUNT(*) FROM cmms_iot_readings WHERE sensor_id=ANY($1)`, []int64{ours, broken, theirs})
	}
	latest := func() string {
		return f.text(`SELECT TRIM_SCALE(last_reading_value)||' '||(last_reading_at AT TIME ZONE 'UTC') FROM cmms_iot_sensors WHERE id=$1`, ours)
	}

	// Who may not.
	day := time.Now().AddDate(0, 0, -30).Format(time.DateOnly) // what is more than a year old is refused
	good := list("readings", measured("T-1", "1", day+"T08:00:00+07:00", "71.5"))
	status, _, _ := device{f, ""}.send(readings, good)
	require.Equal(t, http.StatusForbidden, status, "without a key it is a page that lacks its token")
	status, _, _ = device{f, "odk_x"}.send(readings, good)
	require.Equal(t, http.StatusUnauthorized, status)
	status, _, _ = f.device(company, "reader", "api.read", "projects.write", "qms.results.write").send(readings, good)
	require.Equal(t, http.StatusForbidden, status, "another scope")
	revoked := f.device(company, "revoked", "cmms.readings.write")
	f.exec(`UPDATE api_keys SET revoked_at=NOW() WHERE key_hash=$1`, apihttp.HashKey(revoked.key))
	status, _, _ = revoked.send(readings, good)
	require.Equal(t, http.StatusUnauthorized, status)
	status, delivery, _ := f.device(other, "elsewhere", "cmms.readings.write").send(readings, good)
	require.Equal(t, http.StatusUnprocessableEntity, status, "the sensor of another company is not known")
	require.Contains(t, delivery.Refused[0].Reason, "not known")
	require.Zero(t, stored())

	// The same delivery twice, also at once, and one that comes late.
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() { press.send(readings, good) })
	}
	wg.Wait()
	require.EqualValues(t, 1, stored())
	status, delivery, _ = press.send(readings, list("readings", measured("T-1", "1", day+"T08:00:00+07:00", "71.5"), measured("T-1", "0", day+"T07:00:00+07:00", "70"), measured("T-1", "0", day+"T07:00:00+07:00", "70")))
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, shared.Delivery{Stored: 1, Repeated: 2, Refused: []shared.Refusal{}}, delivery)
	require.Equal(t, "71.5 "+day+" 01:00:00", latest(), "the latest one is not the last to come")

	// What is wrong is refused by itself.
	soon, later := time.Now().Add(2*time.Minute).Format(time.RFC3339), time.Now().Add(time.Hour).Format(time.RFC3339)
	past := day + "T09:00:00Z"
	status, delivery, body := press.send(readings, list("readings",
		measured("T-1", "a", past, "1e999"), measured("T-1", "b", past, `"NaN"`), measured("T-1", "c", past, "null"), measured("T-1", "d", past, "1e12"),
		measured("T-1", "e", later, "1"), measured("T-1", "f", "yesterday", "1"), measured("T-1", " ", past, "1"), `{"sensor":"T-1","key":"\u0000","at":"`+past+`","value":1}`,
		measured("T-1", strings.Repeat("k", 101), past, "1"), measured("T-2", "g", past, "1"), measured("T-9", "h", past, "1"), measured("T-1", "ok", soon, "72.25")))
	require.Equal(t, http.StatusOK, status, body)
	require.Equal(t, 1, delivery.Stored, body)
	var reasons []string
	for i, refused := range delivery.Refused {
		require.Equal(t, i, refused.Position)
		reasons = append(reasons, strings.Fields(refused.Reason)[0]+" "+refused.Reason[strings.LastIndex(refused.Reason, " ")+1:])
	}
	require.Equal(t, []string{"value number", "value number", "value number", "value large", "at future", "at 2026-01-31T08:00:00+07:00", "key sent", "key sent", "key sent", "sensor use", "sensor sensors"}, reasons)
	require.EqualValues(t, 3, stored())
	require.Contains(t, latest(), "72.25")

	// So is what rounds to more than can be stored, what is of another kind, and a key that something else has at the same
	// time. At another time it is another reading.
	status, delivery, body = press.send(readings, list("readings",
		measured("T-1", "ok", soon, "72.25"), measured("T-1", "ok", soon, "72.26"), measured("T-1", "ok", past, "72.25"),
		measured("T-1", "big", past, "99999999999.99999"), `{"sensor":5,"key":"g","at":"`+past+`","value":1}`, `{"sensor":"T-1","key":{},"at":"`+past+`","value":1}`, `{"sensor":"T-1","key":"h","at":1769850000,"value":1}`, `"T-1"`,
		`{"sensor":"T-1","key":17,"at":"`+past+`","value":1.00001}`, measured("T-1", "17", past, "1"), measured("T-1", "17", past, "2"), measured("T-1", "most", past, "99999999999.9999")))
	require.Equal(t, http.StatusOK, status, body)
	require.Equal(t, "3 stored, 2 repeated", fmt.Sprintf("%d stored, %d repeated", delivery.Stored, delivery.Repeated), body)
	reasons = nil
	for _, refused := range delivery.Refused {
		reasons = append(reasons, fmt.Sprintf("%d %s %s", refused.Position, refused.Key, strings.Join(strings.Fields(refused.Reason)[:2], " ")))
	}
	require.Equal(t, []string{"1 ok key and", "3 big value is", "4 g sensor is", "5  key is", "6 h at is", "7  sensor is", "10 17 key and"}, reasons)
	require.Equal(t, "1", f.text(`SELECT TRIM_SCALE(value)::text FROM cmms_iot_readings WHERE sensor_id=$1 AND device_key='17'`, ours), "the first one stays")
	require.EqualValues(t, 6, stored())

	// Sizes.
	many := make([]string, 501)
	for i := range many {
		many[i] = measured("T-1", fmt.Sprint("m", i), past, "1")
	}
	for body, want := range map[string]int{
		list("readings"): http.StatusBadRequest, `[1]`: http.StatusBadRequest, `{"readings":`: http.StatusBadRequest,
		list("readings", many...): http.StatusBadRequest, `{"readings":[],"x":"` + strings.Repeat("x", 300<<10) + `"}`: http.StatusRequestEntityTooLarge,
	} {
		status, _, answer := press.send(readings, body)
		require.Equal(t, want, status, answer)
	}
	require.EqualValues(t, 6, stored())
	status, delivery, _ = f.device(company, "whole", "cmms.readings.write").send(readings, list("readings", many[:500]...))
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, 500, delivery.Stored)

	// And how often: other keys go on.
	eager := f.device(company, "eager", "cmms.readings.write")
	refused := 0
	for range 40 {
		if status, _, _ := eager.send(readings, good); status == http.StatusTooManyRequests {
			refused++
		}
	}
	require.Greater(t, refused, 10)
	status, _, _ = f.device(company, "calm", "cmms.readings.write").send(readings, good)
	require.Equal(t, http.StatusOK, status)

	// The page says how, to those who look after the sensors.
	require.Contains(t, c.do(http.MethodGet, "/cmms/sensors", nil, nil).Body.String(), "POST /api/v1/cmms/readings")
	require.NotContains(t, f.signIn("viewer").do(http.MethodGet, "/cmms/sensors", nil, nil).Body.String(), "POST /api/v1/cmms/readings")
	for at, want := range map[string]string{later: "This reading lies in the future", time.Now().AddDate(-1, 0, -1).Format(time.RFC3339): "check the clock of the device"} { // nor does a person
		answer := c.sendJSON(http.MethodPost, "/cmms/iot/readings", fmt.Sprintf(`{"SensorID":%d,"Value":1,"Timestamp":%q}`, ours, at))
		require.NotEqual(t, http.StatusCreated, answer.Code)
		require.Contains(t, answer.Body.String(), want)
	}
}

// logged returns what do writes to the log.
func logged(t *testing.T, do func()) string {
	t.Helper()
	var lines bytes.Buffer
	before := slog.Default()
	defer slog.SetDefault(before)
	slog.SetDefault(slog.New(slog.NewTextHandler(&lines, nil)))
	do()
	return lines.String()
}

// TestADeviceThatStartsAgain: after a loss of power its counter begins at 1 and its clock at 1970. What it measures then
// is not taken for what it measured before.
func TestADeviceThatStartsAgain(t *testing.T) {
	f := newHTTPSuiteFor(t, "full")
	company, _, _ := f.company("A")
	asset := f.id(`INSERT INTO assets(company_id,code,name) VALUES($1,'P','Press') RETURNING id`, company)
	sensor := f.id(`INSERT INTO cmms_iot_sensors(company_id,asset_id,sensor_code,sensor_type,alarm_high) VALUES($1,$2,'T-1','suhu',90) RETURNING id`, company, asset)
	bench := f.id(`INSERT INTO qms_ate_integrations(company_id,equipment_name,ip_address,protocol,status) VALUES($1,'x','x','x','ONLINE') RETURNING id`, company)
	press := f.device(company, "press", "cmms.readings.write", "qms.results.write")
	at := func(ago time.Duration) string { return time.Now().Add(-ago).UTC().Format(time.RFC3339) }
	old := []string{at(72 * time.Hour), at(71 * time.Hour)}
	status, _, body := press.send(readings, list("readings", measured("T-1", "1", old[0], "60"), measured("T-1", "2", old[1], "61")))
	require.Equal(t, http.StatusOK, status, body)

	// The same keys with new times are new readings, once, and the alarm goes off.
	again := list("readings", measured("T-1", "1", at(2*time.Minute), "99"), measured("T-1", "2", at(time.Minute), "98"))
	for i, want := range []shared.Delivery{{Stored: 2, Refused: []shared.Refusal{}}, {Repeated: 2, Refused: []shared.Refusal{}}} {
		status, delivery, body := press.send(readings, again)
		require.Equal(t, http.StatusOK, status, body)
		require.Equal(t, want, delivery, "delivery %d", i)
	}
	require.Equal(t, "98 CRITICAL", f.text(`SELECT TRIM_SCALE(s.last_reading_value)||' '||(SELECT STRING_AGG(severity,',') FROM cmms_predictive_alerts a WHERE a.sensor_id=s.id AND a.resolved_at IS NULL) FROM cmms_iot_sensors s WHERE id=$1`, sensor))

	// Only another value for the same key and time is refused, and the log says so, once for the sensor.
	refusedAs := func(reason, key string, send func() (int, shared.Delivery, string), items int, device string) {
		t.Helper()
		lines := logged(t, func() {
			status, delivery, body := send()
			require.Equal(t, http.StatusUnprocessableEntity, status, body)
			require.Len(t, delivery.Refused, items)
			require.Equal(t, shared.Refusal{Key: key, Reason: reason}, delivery.Refused[0])
		})
		require.Equal(t, 1, strings.Count(lines, "items of a device refused"), lines)
		require.Contains(t, lines, fmt.Sprintf("company_id=%d device=%s items=%d key=%s ", company, device, items, key))
		require.Contains(t, lines, fmt.Sprintf("reason=%q", reason))
	}
	refused := func(send func() (int, shared.Delivery, string), items int, device string) {
		t.Helper()
		refusedAs(shared.KeyTaken, "1", send, items, device)
	}
	refused(func() (int, shared.Delivery, string) {
		return press.send(readings, list("readings", measured("T-1", "1", old[0], "99"), measured("T-1", "2", old[1], "98")))
	}, 2, "T-1")
	require.EqualValues(t, 4, f.id(`SELECT COUNT(*) FROM cmms_iot_readings WHERE sensor_id=$1`, sensor))

	// Test equipment, the same.
	const results = "/api/v1/qms/results"
	result := func(key, at, pass string) string {
		return fmt.Sprintf(`{"equipment":%d,"key":%q,"at":%q,"serial":"SN","test":"FINAL","pass":%s}`, bench, key, at, pass)
	}
	now := at(time.Minute)
	for _, want := range []shared.Delivery{{Stored: 2, Refused: []shared.Refusal{}}, {Repeated: 2, Refused: []shared.Refusal{}}} {
		status, delivery, body := press.send(results, list("results", result("1", old[0], "true"), result("1", now, "false")))
		require.Equal(t, http.StatusOK, status, body)
		require.Equal(t, want, delivery)
	}
	refused(func() (int, shared.Delivery, string) {
		return press.send(results, list("results", result("1", now, "true")))
	}, 1, fmt.Sprint(bench))
	require.Equal(t, "true,false", f.text(`SELECT STRING_AGG(pass::text,',' ORDER BY id) FROM qms_ate_test_results WHERE equipment_id=$1`, bench))

	// A clock that has not been set, or runs ahead. Nothing that the device sends arrives, so the log says that as well.
	for late, reason := range map[string]string{"1970-01-01T00:07:00Z": shared.ClockBehind, time.Now().AddDate(-1, 0, -1).Format(time.RFC3339): shared.ClockBehind, at(-time.Hour): shared.ClockAhead} {
		refusedAs(reason, "3", func() (int, shared.Delivery, string) {
			return press.send(readings, list("readings", measured("T-1", "3", late, "99"), measured("T-1", "4", late, "99")))
		}, 2, "T-1")
		refusedAs(reason, "3", func() (int, shared.Delivery, string) {
			return press.send(results, list("results", result("3", late, "true")))
		}, 1, fmt.Sprint(bench))
	}
	quiet := logged(t, func() {
		press.send(readings, list("readings", measured("T-9", "3", "1970-01-01T00:07:00Z", "99"), measured("T-1", "3", at(0), "1e999")))
	})
	require.NotContains(t, quiet, "refused", "a sensor that nobody knows can be anybody's text")
	require.Contains(t, shared.ClockBehind, "clock of the device")
	status, delivery, body := press.send(readings, list("readings", measured("T-1", "3", time.Now().AddDate(-1, 0, 1).Format(time.RFC3339), "1")))
	require.Equal(t, http.StatusOK, status, body)
	require.Equal(t, 1, delivery.Stored)
}

// TestDevicesSendResults: test equipment, the same way.
func TestDevicesSendResults(t *testing.T) {
	f := newHTTPSuiteFor(t, "full")
	company, _, _ := f.company("A")
	other, _, _ := f.company("B")
	f.user("inspector", company, "qms.inspection.view", "qms.specification.manage", "qms.inspection.execute", "qms.admin")
	c := f.signIn("inspector")
	_, said := c.tell("/qms/measurements/equipment", url.Values{"name": {"Penguji"}, "address": {"10.0.0.9"}, "protocol": {"REST"}})
	require.Contains(t, said, "POST /api/v1/qms/results")
	bench := f.id(`SELECT id FROM qms_ate_integrations WHERE company_id=$1`, company)
	theirs := f.id(`INSERT INTO qms_ate_integrations(company_id,equipment_name,ip_address,protocol,status) VALUES($1,'x','x','x','ONLINE') RETURNING id`, other)
	const results = "/api/v1/qms/results"
	result := func(equipment int64, key, at, rest string) string {
		return fmt.Sprintf(`{"equipment":%d,"key":%q,"at":%q%s}`, equipment, key, at, rest)
	}
	const all = `,"serial":"SN-1","test":"FINAL","pass":false,"data":{"volts":3.3}`
	past := time.Now().Add(-time.Hour).Format(time.RFC3339)
	status, _, _ := f.device(company, "sensor", "cmms.readings.write").send(results, list("results", result(bench, "1", past, all)))
	require.Equal(t, http.StatusForbidden, status)
	tester := f.device(company, "tester", "qms.results.write")
	for i, want := range []shared.Delivery{{Stored: 1, Refused: []shared.Refusal{}}, {Repeated: 1, Refused: []shared.Refusal{}}} {
		status, delivery, _ := tester.send(results, list("results", result(bench, "1", past, all)))
		require.Equal(t, http.StatusOK, status)
		require.Equal(t, want, delivery, "delivery %d", i)
	}
	status, delivery, body := tester.send(results, list("results", result(theirs, "1", past, all), result(bench, "2", past, `,"serial":"SN-1","test":"FINAL"`), result(bench, "3", past, `,"test":"FINAL","pass":true`),
		result(bench, "4", past, `,"serial":"SN-1","pass":true`), result(bench, "5", time.Now().Add(time.Hour).Format(time.RFC3339), all)))
	require.Equal(t, http.StatusUnprocessableEntity, status, body)
	require.Len(t, delivery.Refused, 5)
	// The key of another result, and fields of another kind.
	status, delivery, body = tester.send(results, list("results", result(bench, "1", past, `,"serial":"SN-1","test":"FINAL","pass":true,"data":{"volts":3.3}`), result(bench, "1", past, `,"serial":"SN-1","test":"FINAL","pass":false,"data":{ "volts": 3.3 }`),
		result(bench, "6", past, `,"serial":"SN-1","test":"FINAL","pass":"yes"`), `{"equipment":"one","key":7,"at":"`+past+`"}`))
	require.Equal(t, http.StatusOK, status, body)
	require.Equal(t, 1, delivery.Repeated, "blanks make no other result")
	require.Equal(t, []shared.Refusal{{Position: 0, Key: "1", Reason: shared.KeyTaken}, {Position: 2, Key: "6", Reason: "pass is required: true or false"}, {Position: 3, Key: "7", Reason: "equipment is not known: it is the number on the page of the measurements"}}, delivery.Refused)
	require.Equal(t, `SN-1 FINAL false {"volts":3.3}`, f.text(`SELECT STRING_AGG(product_serial||' '||test_sequence||' '||pass||' '||raw_data,',') FROM qms_ate_test_results WHERE company_id=$1`, company))
	require.Zero(t, f.id(`SELECT COUNT(*) FROM qms_ate_test_results WHERE company_id=$1`, other))
	require.Contains(t, c.do(http.MethodGet, "/qms/measurements", nil, nil).Body.String(), "SN-1 · FAIL")
}
