package cmmshttp

import (
	"testing"
	"time"

	"github.com/odyssey-erp/odyssey-erp/internal/cmms"
)

func TestASensorIsDrawnOverTime(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	limit := 20.0
	// The newest first: 0 at the start, 30 after a quarter of the time, 10 at the end.
	drawn := draw([]cmms.SensorReading{{Value: 10, At: start.Add(4 * time.Hour)}, {Value: 30, At: start.Add(time.Hour), Severity: "CRITICAL"}, {Value: 0, At: start}}, cmms.Limits{AlarmHigh: &limit})
	if want := "0,146.7 150,13.3 600,102.2"; drawn.Points != want {
		t.Errorf("points %q, want %q", drawn.Points, want)
	}
	if len(drawn.Beyond) != 1 || drawn.Beyond[0] != (point{150, 13.3, "30"}) {
		t.Errorf("beyond a limit: %v", drawn.Beyond)
	}
	if len(drawn.Limits) != 1 || drawn.Limits[0] != (level{57.8, true}) {
		t.Errorf("limits: %v", drawn.Limits)
	}
	if drawn.Low != 0 || drawn.High != 30 || !drawn.From.Equal(start) {
		t.Errorf("from %v to %v since %v", drawn.Low, drawn.High, drawn.From)
	}
	// One value has no span, and neither time nor height may be divided by nothing.
	if drawn = draw([]cmms.SensorReading{{Value: 5, At: start}}, cmms.Limits{}); drawn.Points != "300,80" {
		t.Errorf("one value: %q", drawn.Points)
	}
	if drawn = draw(nil, cmms.Limits{}); drawn.Points != "" {
		t.Errorf("no value: %q", drawn.Points)
	}
}
