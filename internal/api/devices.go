package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/odyssey-erp/odyssey-erp/internal/cmms"
	"github.com/odyssey-erp/odyssey-erp/internal/qms"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// Devices have a key of the API for the company that they stand in, with one of these scopes and nothing else.
const (
	ScopeReadings = "cmms.readings.write" // sensors of machines
	ScopeResults  = "qms.results.write"   // test equipment
)

// What a device may send at once, and how often. The pages of the sensors and the measurements say so as well.
const (
	maxDeviceBody     = 256 << 10
	maxDeviceItems    = 500
	deviceCallsPerSec = 5
	deviceCallsBurst  = 20
)

// TakeFromDevices says who stores what devices measure.
func (h *Handler) TakeFromDevices(sensors *cmms.Service, equipment *qms.Service) {
	h.sensors, h.equipment = sensors, equipment
}

// Each item is read by itself, and each of its fields: what is of another kind than it should be is missing, so that one
// item is refused, with its position and key, and not all of them.
type (
	readingItem struct {
		Sensor json.RawMessage `json:"sensor"`
		Key    json.RawMessage `json:"key"`
		At     json.RawMessage `json:"at"`
		Value  json.RawMessage `json:"value"`
	}
	resultItem struct {
		Equipment json.RawMessage `json:"equipment"`
		Key       json.RawMessage `json:"key"`
		At        json.RawMessage `json:"at"`
		Serial    json.RawMessage `json:"serial"`
		Test      json.RawMessage `json:"test"`
		Pass      json.RawMessage `json:"pass"`
		Data      json.RawMessage `json:"data"`
	}
)

func (h *Handler) takeReadings(w http.ResponseWriter, r *http.Request) {
	var sent struct {
		Readings []json.RawMessage `json:"readings"`
	}
	company, ok := h.fromDevice(w, r, ScopeReadings, &sent, func() int { return len(sent.Readings) })
	if !ok {
		return
	}
	readings := make([]cmms.DeviceReading, len(sent.Readings))
	for i, raw := range sent.Readings {
		one := field[readingItem](raw)
		readings[i] = cmms.DeviceReading{Sensor: field[string](one.Sensor), Key: deviceKey(one.Key), At: deviceTime(one.At), Value: math.NaN()}
		if value := field[*float64](one.Value); value != nil {
			readings[i].Value = *value
		}
	}
	delivery, err := h.sensors.TakeReadings(r.Context(), company, readings)
	answerDevice(w, delivery, err)
}

func (h *Handler) takeResults(w http.ResponseWriter, r *http.Request) {
	var sent struct {
		Results []json.RawMessage `json:"results"`
	}
	company, ok := h.fromDevice(w, r, ScopeResults, &sent, func() int { return len(sent.Results) })
	if !ok {
		return
	}
	results := make([]qms.DeviceResult, len(sent.Results))
	for i, raw := range sent.Results {
		one := field[resultItem](raw)
		var data bytes.Buffer // without blanks, which make no other result of it
		_ = json.Compact(&data, one.Data)
		results[i] = qms.DeviceResult{Equipment: field[int64](one.Equipment), Key: deviceKey(one.Key), At: deviceTime(one.At), Serial: field[string](one.Serial), Test: field[string](one.Test), Pass: field[*bool](one.Pass), Data: strings.ToValidUTF8(data.String(), "?")}
	}
	delivery, err := h.equipment.TakeResults(r.Context(), company, results)
	answerDevice(w, delivery, err)
}

// fromDevice reads what a device sends and returns the company of its key. If it returns false, it has answered.
func (h *Handler) fromDevice(w http.ResponseWriter, r *http.Request, scope string, into any, items func() int) (int64, bool) {
	key, err := h.authenticate(r, scope)
	if err != nil {
		apiError(w, err)
		return 0, false
	}
	// By key and not by address: a key that is known costs little to count, and devices of a site share an address.
	if !h.devices.getLimiter(strconv.FormatInt(key.ID, 10)).Allow() {
		w.Header().Set("Retry-After", "1")
		refuseDevice(w, http.StatusTooManyRequests, "too many calls with this key; put several items into one")
		return 0, false
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxDeviceBody)).Decode(into); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			refuseDevice(w, http.StatusRequestEntityTooLarge, "the body is larger than 256 KB")
			return 0, false
		}
		refuseDevice(w, http.StatusBadRequest, "the body is not the JSON that /api/v1/openapi.json describes")
		return 0, false
	}
	if n := items(); n == 0 || n > maxDeviceItems {
		refuseDevice(w, http.StatusBadRequest, "send between 1 and 500 items")
		return 0, false
	}
	return key.CompanyID, true
}

func refuseDevice(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]any{"error": map[string]string{"code": http.StatusText(status), "message": message}})
}

// answerDevice tells a device what became of its items. Only if all of them were refused, the status says so too.
func answerDevice(w http.ResponseWriter, delivery shared.Delivery, err error) {
	if err != nil {
		apiError(w, err)
		return
	}
	status := http.StatusOK
	if delivery.Stored+delivery.Repeated == 0 {
		status = http.StatusUnprocessableEntity
	}
	writeJSON(w, status, delivery)
}

// field reads a value of JSON, and is empty for one of another kind.
func field[T any](raw json.RawMessage) T {
	var value T
	if err := json.Unmarshal(raw, &value); err != nil {
		var none T
		return none
	}
	return value
}

// deviceKey is a text. A counter may come as a number, and is the text of it then.
func deviceKey(raw json.RawMessage) string {
	if number := field[json.Number](raw); number != "" && raw[0] != '"' {
		return number.String()
	}
	return field[string](raw)
}

func deviceTime(raw json.RawMessage) time.Time {
	at, _ := time.Parse(time.RFC3339, field[string](raw)) // zero for what is no time
	return at
}

// deviceOperation describes a route of the devices in the API description.
func deviceOperation(scope, list, title string, required []string, fields map[string]any) map[string]any {
	fields["key"] = map[string]any{"oneOf": []map[string]any{{"type": "string", "maxLength": 100}, {"type": "number"}}, "description": "Of the device. The same key and at are stored once, however often they are sent. A number is the text of it. With other content, the item is refused"}
	fields["at"] = map[string]any{"type": "string", "format": "date-time", "description": "Time of the measurement, also when the item is sent again; not in the future, and not more than a year old"}
	answer := func(text string) map[string]string { return map[string]string{"description": text} }
	return map[string]any{"post": map[string]any{
		"summary": title + ", with a key that has the scope " + scope,
		"requestBody": map[string]any{"required": true, "content": map[string]any{"application/json": map[string]any{"schema": map[string]any{"type": "object", "required": []string{list}, "properties": map[string]any{
			list: map[string]any{"type": "array", "minItems": 1, "maxItems": maxDeviceItems, "items": map[string]any{"type": "object", "required": required, "properties": fields}},
		}}}}},
		"responses": map[string]any{
			"200": answer("How many were stored or had been before, and which were refused and why"),
			"400": answer("Not the JSON described here, or not between 1 and 500 items"), "401": answer("Unknown, expired or revoked key"), "403": answer("The key has not the scope"),
			"413": answer("Larger than 256 KB"), "422": answer("All items were refused"), "429": answer("More than 5 calls a second with this key"),
		},
	}}
}
