package reporting

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

func TestTimetables(t *testing.T) {
	const layout = "2006-01-02 15:04"
	moment := func(text string) time.Time {
		t.Helper()
		at, err := time.ParseInLocation(layout, text, shared.BusinessLocation)
		require.NoError(t, err)
		return at
	}
	day, week, month := Timetable{Every: EveryDay, At: "07:00"}, Timetable{Every: EveryWeek, Weekday: 1, At: "23:58"}, Timetable{Every: EveryMonth, MonthDay: 31, At: "05:30"}
	for _, c := range []struct {
		table           Timetable
		now, last, next string
	}{
		{day, "2026-03-04 07:00", "2026-03-04 07:00", "2026-03-05 07:00"},
		{day, "2026-03-01 06:59", "2026-02-28 07:00", "2026-03-01 07:00"},
		{day, "2027-01-01 00:03", "2026-12-31 07:00", "2027-01-01 07:00"},
		{week, "2026-03-03 00:01", "2026-03-02 23:58", "2026-03-09 23:58"}, // the worker comes just after midnight
		{week, "2026-03-02 23:57", "2026-02-23 23:58", "2026-03-02 23:58"},
		{month, "2026-03-05 12:00", "2026-02-28 05:30", "2026-03-31 05:30"}, // February has no 31st
		{month, "2028-03-01 00:00", "2028-02-29 05:30", "2028-03-31 05:30"},
		{month, "2026-04-30 05:30", "2026-04-30 05:30", "2026-05-31 05:30"},
		{month, "2026-03-31 05:29", "2026-02-28 05:30", "2026-03-31 05:30"},
		{Timetable{Every: EveryMonth, MonthDay: 1, At: "00:00"}, "2026-03-31 23:59", "2026-03-01 00:00", "2026-04-01 00:00"},
	} {
		// The time is that of the business, wherever the server is.
		now := moment(c.now).UTC()
		require.Equal(t, c.last, c.table.Slot(now).In(shared.BusinessLocation).Format(layout), "%+v at %s", c.table, c.now)
		require.Equal(t, c.next, c.table.Next(now).In(shared.BusinessLocation).Format(layout), "%+v at %s", c.table, c.now)
	}
	require.True(t, Timetable{Every: EveryDay, At: "x"}.Slot(moment("2026-03-04 07:00")).IsZero())
}
