package shared

import (
	"errors"
	"strings"
	"time"
)

// ErrInvalidDay refuses a date that is not written as 2026-12-31.
var ErrInvalidDay = errors.New("shared: invalid day")

func init() {
	RegisterUserSafeMessage(ErrInvalidDay, "Tulis tanggal sebagai 2026-12-31 / Write the date as 2026-12-31")
}

// DayOr reads a day such as 2026-12-31 from a query. Without one it is another day.
func DayOr(text string, other time.Time) (time.Time, error) {
	if text = strings.TrimSpace(text); text == "" {
		return other, nil
	}
	day, err := time.Parse(time.DateOnly, text)
	if err != nil {
		return other, ErrInvalidDay
	}
	return day, nil
}
