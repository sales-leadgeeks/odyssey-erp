package shared

import (
	"cmp"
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

// KeyTaken is why something with a key that was used for something else is refused: it would be lost if it counted as
// repeated.
const KeyTaken = "key belongs to another item that was sent before, and that one stays: use a new key"

// Refuse adds an item that was not stored, in the order in which they were sent.
func (d *Delivery) Refuse(position int, key, reason string) {
	at, _ := slices.BinarySearchFunc(d.Refused, position, func(r Refusal, position int) int { return cmp.Compare(r.Position, position) })
	d.Refused = slices.Insert(d.Refused, at, Refusal{position, strings.ToValidUTF8(key, "?"), reason})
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
		return "at lies in the future"
	}
	return ""
}

// DeviceText says whether a text of a device can be stored: something, of up to so many characters.
func DeviceText(text string, most int) bool {
	return strings.TrimSpace(text) != "" && utf8.RuneCountInString(text) <= most && utf8.ValidString(text) && !strings.ContainsFunc(text, unicode.IsControl)
}
