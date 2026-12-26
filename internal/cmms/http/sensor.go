package cmmshttp

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/cmms"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// Size of the drawing of a sensor, in its own units.
const (
	chartWidth  = 600.0
	chartHeight = 160.0
)

// curve is the drawing of the latest readings of a sensor over time, between its limits.
type curve struct {
	Points      string
	Beyond      []point // readings beyond a limit
	Limits      []level
	From, Until time.Time
	Low, High   float64 // of the readings
}

type point struct {
	X, Y float64
	Text string
}

type level struct {
	Y     float64
	Alarm bool
}

// draw takes the readings with the newest first.
func draw(readings []cmms.SensorReading, limits cmms.Limits) curve {
	if len(readings) == 0 {
		return curve{}
	}
	out := curve{From: readings[len(readings)-1].At, Until: readings[0].At, Low: readings[0].Value, High: readings[0].Value}
	for _, reading := range readings {
		out.Low, out.High = min(out.Low, reading.Value), max(out.High, reading.Value)
	}
	bottom, top := out.Low, out.High
	each := []*float64{limits.AlarmLow, limits.WarningLow, limits.WarningHigh, limits.AlarmHigh}
	for _, limit := range each {
		if limit != nil {
			bottom, top = min(bottom, *limit), max(top, *limit)
		}
	}
	margin := (top - bottom) * 0.1
	if margin == 0 {
		margin = 1
	}
	tenth := func(v float64) float64 { return math.Round(v*10) / 10 }
	height := func(v float64) float64 { return tenth(chartHeight * (top + margin - v) / (top - bottom + 2*margin)) }
	span := out.Until.Sub(out.From).Seconds()
	points := make([]string, 0, len(readings))
	for i := len(readings) - 1; i >= 0; i-- {
		at := point{X: chartWidth / 2, Y: height(readings[i].Value)}
		if span > 0 {
			at.X = tenth(chartWidth * readings[i].At.Sub(out.From).Seconds() / span)
		}
		points = append(points, fmt.Sprintf("%g,%g", at.X, at.Y))
		if readings[i].Severity != "" {
			at.Text = strconv.FormatFloat(readings[i].Value, 'f', -1, 64)
			out.Beyond = append(out.Beyond, at)
		}
	}
	out.Points = strings.Join(points, " ")
	for i, limit := range each {
		if limit != nil {
			out.Limits = append(out.Limits, level{height(*limit), i == 0 || i == len(each)-1})
		}
	}
	return out
}

// limitFields are the fields of the form, in the order of the limits.
var limitFields = []string{"alarm_low", "warning_low", "warning_high", "alarm_high"}

func (h *Handler) sensor(w http.ResponseWriter, r *http.Request) {
	sensor, readings, alerts, err := h.service.Sensor(r.Context(), currentCompany(r), parseInt64(chi.URLParam(r, "id")))
	if errors.Is(err, cmms.ErrIoTSensorNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		h.failed(w, r, err)
		return
	}
	form := r.PostForm
	if r.Method == http.MethodGet {
		form = url.Values{"unit": {sensor.Unit}}
		for i, limit := range []*float64{sensor.AlarmLow, sensor.WarningLow, sensor.WarningHigh, sensor.AlarmHigh} {
			if limit != nil {
				form.Set(limitFields[i], numberText(*limit))
			}
		}
	}
	h.edit(w, r, "sensor.html", "Sensor "+sensor.Code, form, map[string]any{"Sensor": sensor, "Readings": readings, "Alerts": alerts, "Curve": draw(readings, sensor.Limits()), "Manages": h.may(r, shared.PermCMMSAssetManage)})
}

func (h *Handler) saveLimits(w http.ResponseWriter, r *http.Request) {
	id := parseInt64(chi.URLParam(r, "id"))
	var limits cmms.Limits
	var err error
	for i, limit := range []**float64{&limits.AlarmLow, &limits.WarningLow, &limits.WarningHigh, &limits.AlarmHigh} {
		raw := strings.TrimSpace(r.PostFormValue(limitFields[i]))
		if raw == "" || err != nil {
			continue
		}
		var value float64
		if value, err = shared.ParseAmount(raw); err == nil {
			*limit = &value
		}
	}
	if err != nil {
		err = errNumbers
	} else {
		err = h.service.SetLimits(r.Context(), currentCompany(r), id, currentUser(r), r.PostFormValue("unit"), limits)
	}
	h.saved(w, r, fmt.Sprintf("/cmms/sensors/%d", id), err, h.sensor)
}

func (h *Handler) keepReadings(ctx context.Context, r *http.Request, _ int64) error {
	days := 0 // for ever
	if raw := strings.TrimSpace(r.PostFormValue("days")); raw != "" {
		if days = int(parseInt64(raw)); days == 0 {
			days = -1 // refused by the service
		}
	}
	return h.service.SetKeepReadings(ctx, currentCompany(r), currentUser(r), days)
}
