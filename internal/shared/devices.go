package shared

import (
	"cmp"
	"log/slog"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Delivery says what became of what a device has sent.
type Delivery struct {
	Stored   int       `json:"stored"`
	Repeated int       `json:"repeated"` // stored before, with the same key
	Refused  []Refusal `json:"refused"`
}

// Refusal is an item of a delivery that was not stored. Sent again as it is, it would be refused again.
type Refusal struct {
	Position int    `json:"position"` // in the delivery, from 0
	Key      string `json:"key"`
	Reason   string `json:"reason"`
}

// KeyTaken is why something is refused whose key was used for something else at the same time: it would be lost if it
// counted as repeated.
const KeyTaken = "key and at belong to another item that was sent before, and that one stays: use a new key"

// ClockBehind is why something is refused that a device seems to have measured long ago. After a loss of power many clocks
// begin at 1970, and nothing that is measured by them would be the latest, or raise an alert.
const ClockBehind = "at is more than a year old: check the clock of the device"

// ClockAhead is why something is refused that is not measured yet.
const ClockAhead = "at lies in the future"

// Refuse adds an item that was not stored, in the order in which they were sent.
func (d *Delivery) Refuse(position int, key, reason string) {
	at, _ := slices.BinarySearchFunc(d.Refused, position, func(r Refusal, position int) int { return cmp.Compare(r.Position, position) })
	d.Refused = slices.Insert(d.Refused, at, Refusal{position, strings.ToValidUTF8(key, "?"), reason})
}

// Sent is an item of a device that was refused, for the log.
type Sent struct {
	By, Key, Reason string // the sensor or equipment, the key of the item, and why
	At              time.Time
}

// Unheard says whether a refusal belongs into the log: it is not what was measured that is wrong, but the counter or the
// clock of the device, so that nothing it sends arrives. The device is told so, too, but it may not be able to tell
// anybody.
func Unheard(reason string) bool {
	return reason == KeyTaken || reason == ClockBehind || reason == ClockAhead
}

// LogRefused writes a line for each sensor or equipment and reason.
func LogRefused(module string, companyID int64, refused []Sent) {
	type group struct{ by, reason string }
	count := map[group]int{}
	for _, item := range refused {
		count[group{item.By, item.Reason}]++
	}
	for _, item := range refused {
		of := group{item.By, item.Reason}
		if n := count[of]; n > 0 { // the first of them
			slog.Default().Warn(module+": items of a device refused", slog.Int64("company_id", companyID), slog.String("device", item.By), slog.Int("items", n), slog.String("key", item.Key), slog.Time("measured_at", item.At), slog.String("reason", item.Reason))
			delete(count, of)
		}
	}
}

// maxClockAhead is how far the clock of a device may be ahead.
const maxClockAhead = 5 * time.Minute

// CheckMeasured says what is wrong with the key and the time that a device gave to something, empty if nothing is.
func CheckMeasured(key string, at, now time.Time) string {
	switch {
	case !DeviceText(key, 100):
		return "key is required: up to 100 characters that are the same whenever this item is sent"
	case at.IsZero():
		return "at is required: the time of the measurement, such as 2026-01-31T08:00:00+07:00"
	case at.After(now.Add(maxClockAhead)):
		return ClockAhead
	case at.Before(now.AddDate(-1, 0, 0)):
		return ClockBehind
	}
	return ""
}

// DeviceText says whether a text of a device can be stored: something, of up to so many characters.
func DeviceText(text string, most int) bool {
	return strings.TrimSpace(text) != "" && utf8.RuneCountInString(text) <= most && utf8.ValidString(text) && !strings.ContainsFunc(text, unicode.IsControl)
}
