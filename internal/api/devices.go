package api

import (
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

func (h *Handler) takeReadings(w http.ResponseWriter, r *http.Request) {
	var sent struct {
		Readings []struct {
			Sensor string          `json:"sensor"`
			Key    string          `json:"key"`
			At     string          `json:"at"`
			Value  json.RawMessage `json:"value"`
		} `json:"readings"`
	}
	company, ok := h.fromDevice(w, r, ScopeReadings, &sent, func() int { return len(sent.Readings) })
	if !ok {
		return
	}
	readings := make([]cmms.DeviceReading, len(sent.Readings))
	for i, one := range sent.Readings {
		readings[i] = cmms.DeviceReading{Sensor: one.Sensor, Key: one.Key, At: deviceTime(one.At), Value: deviceNumber(one.Value)}
	}
	delivery, err := h.sensors.TakeReadings(r.Context(), company, readings)
	answerDevice(w, delivery, err)
}

func (h *Handler) takeResults(w http.ResponseWriter, r *http.Request) {
	var sent struct {
		Results []struct {
			Equipment int64           `json:"equipment"`
			Key       string          `json:"key"`
			At        string          `json:"at"`
			Serial    string          `json:"serial"`
			Test      string          `json:"test"`
			Pass      *bool           `json:"pass"`
			Data      json.RawMessage `json:"data"`
		} `json:"results"`
	}
	company, ok := h.fromDevice(w, r, ScopeResults, &sent, func() int { return len(sent.Results) })
	if !ok {
		return
	}
	results := make([]qms.DeviceResult, len(sent.Results))
	for i, one := range sent.Results {
		results[i] = qms.DeviceResult{Equipment: one.Equipment, Key: one.Key, At: deviceTime(one.At), Serial: one.Serial, Test: one.Test, Pass: one.Pass, Data: strings.ToValidUTF8(string(one.Data), "?")}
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

// deviceTime is zero for what is no time, and deviceNumber none for what is no number, so that one item of a delivery is
// refused and not all of them.
func deviceTime(text string) time.Time {
	at, _ := time.Parse(time.RFC3339, text)
	return at
}

func deviceNumber(raw json.RawMessage) float64 {
	var value *float64
	if err := json.Unmarshal(raw, &value); err != nil || value == nil {
		return math.NaN()
	}
	return *value
}

// deviceOperation describes a route of the devices in the API description.
func deviceOperation(scope, list, title string, required []string, fields map[string]any) map[string]any {
	fields["key"] = map[string]any{"type": "string", "maxLength": 100, "description": "Of the device, the same whenever it sends this item: stored once"}
	fields["at"] = map[string]any{"type": "string", "format": "date-time", "description": "Time of the measurement, not in the future"}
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
