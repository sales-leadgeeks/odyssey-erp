package cmms

import (
	"math"
	"testing"
)

func some(v float64) *float64 { return &v }

func TestAReadingIsBeyondTheWorstLimitItPasses(t *testing.T) {
	all := Limits{some(-10), some(0), some(80), some(90)}
	for _, tt := range []struct {
		limits   Limits
		value    float64
		severity string
		limit    float64
	}{
		{all, -10.0001, "CRITICAL", -10},
		{all, -10, "WARNING", 0},
		{all, 0, "", 0},
		{all, 80, "", 0},
		{all, 80.0001, "WARNING", 80},
		{all, 90, "WARNING", 80},
		{all, 90.0001, "CRITICAL", 90},
		{Limits{}, 1001, "", 0}, // which was too much for every sensor before
		{Limits{AlarmLow: some(2)}, 1, "CRITICAL", 2},
		{Limits{WarningHigh: some(-5)}, -4, "WARNING", -5},
	} {
		severity, indonesian, english, limit := tt.limits.Beyond(tt.value)
		if severity != tt.severity || limit != tt.limit {
			t.Errorf("%v: %q beyond %v, want %q beyond %v", tt.value, severity, limit, tt.severity, tt.limit)
		}
		if (severity == "") != (indonesian == "") || (severity == "") != (english == "") {
			t.Errorf("%v: %q says %q, %q", tt.value, severity, indonesian, english)
		}
	}
}

func TestLimitsHaveAnOrder(t *testing.T) {
	for _, tt := range []struct {
		name   string
		limits Limits
		ok     bool
	}{
		{"none", Limits{}, true},
		{"all", Limits{some(-10), some(0), some(80), some(90)}, true},
		{"an alarm at the warning", Limits{some(0), some(0), some(80), some(80)}, true},
		{"one", Limits{WarningHigh: some(80)}, true},
		{"lower warning below the alarm", Limits{AlarmLow: some(0), WarningLow: some(-1)}, false},
		{"upper warning above the alarm", Limits{WarningHigh: some(91), AlarmHigh: some(90)}, false},
		{"nothing between", Limits{WarningLow: some(5), WarningHigh: some(5)}, false},
		{"nothing between the alarms", Limits{AlarmLow: some(5), AlarmHigh: some(5)}, false},
		{"the wrong way round", Limits{AlarmLow: some(90), AlarmHigh: some(10)}, false},
		{"no number", Limits{AlarmLow: some(math.NaN())}, false},
		{"without end", Limits{AlarmHigh: some(math.Inf(1))}, false},
		{"too large to store", Limits{AlarmHigh: some(1e12)}, false},
	} {
		if err := tt.limits.check(); (err == nil) != tt.ok {
			t.Errorf("%s: %v", tt.name, err)
		}
	}
}
