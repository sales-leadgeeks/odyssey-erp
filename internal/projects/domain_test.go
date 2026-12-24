package projects

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestThePlanPlacesTasksInTime(t *testing.T) {
	on := func(text string) *time.Time {
		date, err := day(text)
		require.NoError(t, err)
		return date
	}
	plan := Plan([]Task{
		{Code: "A", Status: "DONE", Starts: on("2026-01-01"), Ends: on("2026-01-10")},
		{Code: "B", Status: "OPEN", Starts: on("2026-01-11"), Ends: on("2026-01-31")},
		{Code: "C", Status: "OPEN", Ends: on("2026-02-10")},
		{Code: "D", Status: "OPEN"},
		{Code: "E", Status: "CANCELLED", Starts: on("2020-01-01")},
	}, []Milestone{{Name: "Launch", DueDate: "2026-04-10", Status: "PENDING"}, {Name: "Dropped", DueDate: "2030-01-01", Status: "CANCELLED"}}, *on("2026-02-05"))
	require.Equal(t, "2026-01-01 2026-04-10", plan.From.Format(time.DateOnly)+" "+plan.Until.Format(time.DateOnly))
	require.Len(t, plan.Bars, 3)
	require.Equal(t, []int{0, 100, 400}, []int{plan.Bars[0].Place, plan.Bars[1].Place, plan.Bars[2].Place}, "a hundred days")
	require.Equal(t, []int{100, 210, 10}, []int{plan.Bars[0].Length, plan.Bars[1].Length, plan.Bars[2].Length})
	require.Equal(t, []bool{false, true, false}, []bool{plan.Bars[0].Late, plan.Bars[1].Late, plan.Bars[2].Late})
	require.Equal(t, "D", plan.Unplanned[0].Code)
	require.Equal(t, []Mark{{"2026-02-01", "", 310}, {"2026-03-01", "", 590}, {"2026-04-01", "", 900}}, plan.Months)
	require.Equal(t, []Mark{{"2026-04-10", "Launch", 990}}, plan.Days)
	require.Equal(t, 350, plan.Today)
	require.Equal(t, -1, Plan(nil, nil, time.Now()).Today)

	// A long plan has no more lines than a short one.
	for _, end := range []time.Time{time.Date(2040, 1, 1, 0, 0, 0, 0, time.UTC), time.Date(9999, 12, 31, 0, 0, 0, 0, time.UTC)} {
		long := Plan([]Task{{Starts: on("2026-01-01"), Ends: &end}}, nil, time.Now())
		require.NotEmpty(t, long.Months)
		require.LessOrEqual(t, len(long.Months), 61)
	}
	_, err := day("9999-12-31")
	require.ErrorIs(t, err, ErrInvalid)
}

func TestNumbersInFormsArePlain(t *testing.T) {
	for _, text := range []string{"-1", "1.234", "NaN", "1e3", "1,5", "x"} {
		_, err := amount(text, 2)
		require.Error(t, err, text)
	}
	value, err := amount(" 7.25 ", 2)
	require.NoError(t, err)
	require.Equal(t, "7.25", *value)
	value, err = amount("  ", 2)
	require.NoError(t, err)
	require.Nil(t, value)
}
