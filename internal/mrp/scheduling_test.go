package mrp

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// week gives a workplace eight hours a day, from eight to four.
func week(workCenter int64, days int) (list []Shift) {
	for i := range days {
		list = append(list, Shift{WorkCenterID: workCenter, Date: in(i), Hours: 8, Opens: 8 * time.Hour, Closes: 16 * time.Hour})
	}
	return list
}

func schedule(t *testing.T, asOf time.Time, capacity []Shift, operations ...SchedulableOperation) (map[int64]string, map[int64]string) {
	t.Helper()
	list, found, err := ScheduleFinite(asOf, capacity, operations)
	require.NoError(t, err)
	times, issues := map[int64]string{}, map[int64]string{}
	for _, op := range list {
		if !op.Start.IsZero() {
			times[op.ID] = op.Start.Format("2 15:04") + " - " + op.End.Format("2 15:04")
		}
	}
	for _, issue := range found {
		issues[issue.OperationID] += issue.Type
	}
	return times, issues
}

func TestScheduleFiniteRespectsCapacityAndDependencies(t *testing.T) {
	times, issues := schedule(t, planned, append(week(1, 5), week(2, 5)...),
		SchedulableOperation{ID: 3, WorkCenterID: 1, DurationHours: 2, Due: in(9)},
		SchedulableOperation{ID: 2, WorkCenterID: 2, DurationHours: 4, Due: in(3), Predecessors: []int64{1}},
		SchedulableOperation{ID: 1, WorkCenterID: 1, DurationHours: 10, Due: in(3)})
	require.Empty(t, issues)
	require.Equal(t, map[int64]string{1: "3 08:00 - 4 10:00", 2: "4 10:00 - 4 14:00", 3: "4 10:00 - 4 12:00"}, times)
}

// A finished operation is not in the list; it does not stop the others.
func TestScheduleGoesOnAfterAFinishedOperation(t *testing.T) {
	times, issues := schedule(t, planned, week(1, 5), SchedulableOperation{ID: 2, WorkCenterID: 1, DurationHours: 1, Predecessors: []int64{1}})
	require.Empty(t, issues)
	require.Equal(t, map[int64]string{2: "3 08:00 - 3 09:00"}, times)
}

func TestScheduleKeepsWhatPeopleDecided(t *testing.T) {
	byHand := SchedulableOperation{ID: 1, WorkCenterID: 1, DurationHours: 6, Manual: true, Start: in(1).Add(8 * time.Hour), End: in(1).Add(14 * time.Hour)}
	times, issues := schedule(t, planned, week(1, 5), byHand, SchedulableOperation{ID: 2, WorkCenterID: 1, DurationHours: 12, Due: in(1)})
	require.Equal(t, map[int64]string{1: "4 08:00 - 4 14:00", 2: "3 08:00 - 5 10:00"}, times)
	require.Equal(t, map[int64]string{2: scheduleLate}, issues)

	byHand.DurationHours = 9
	_, issues = schedule(t, planned, week(1, 5), byHand)
	require.Equal(t, map[int64]string{1: scheduleOverload}, issues)
}

// Time that has passed does no work: what is left of it is done next, and what waits for it waits on.
func TestScheduleFinishesWhatWasPlannedByHandBefore(t *testing.T) {
	byHand := SchedulableOperation{ID: 1, WorkCenterID: 1, DurationHours: 12, Manual: true, Start: in(1).Add(8 * time.Hour), End: in(1).Add(14 * time.Hour)}
	// Another one that was planned by hand for the days to come keeps its hours.
	ahead := SchedulableOperation{ID: 4, WorkCenterID: 1, DurationHours: 8, Manual: true, Due: in(9), Start: in(3).Add(8 * time.Hour), End: in(3).Add(16 * time.Hour)}
	byHand.Due = in(1)
	times, issues := schedule(t, in(3), week(1, 9), byHand, ahead)
	require.Equal(t, map[int64]string{1: "4 08:00 - 4 14:00", 4: "6 08:00 - 6 16:00"}, times)
	require.Equal(t, map[int64]string{1: scheduleLate}, issues)
	byHand.Due = time.Time{}
	times, issues = schedule(t, in(3), append(week(1, 9), week(2, 9)...), byHand,
		SchedulableOperation{ID: 2, WorkCenterID: 2, DurationHours: 1, Predecessors: []int64{1}}, SchedulableOperation{ID: 3, WorkCenterID: 1, DurationHours: 1})
	require.Equal(t, map[int64]string{1: "4 08:00 - 4 14:00", 2: "7 12:00 - 7 13:00", 3: "7 12:00 - 7 13:00"}, times)
	require.Equal(t, map[int64]string{1: scheduleLate}, issues)
}

// A workplace does one thing after the other, whatever has to wait for what, and uses the time in between.
func TestScheduleDoesNotBookTheSameHoursTwice(t *testing.T) {
	at := func(hour int) time.Time { return planned.Add(time.Duration(hour) * time.Hour) }
	shifts := append(week(1, 2), week(2, 2)...)
	first := SchedulableOperation{ID: 1, WorkCenterID: 2, DurationHours: 6, Due: in(1)} // until two o'clock
	times, _ := schedule(t, planned, shifts, first, SchedulableOperation{ID: 2, WorkCenterID: 1, DurationHours: 2, Due: in(2), Predecessors: []int64{1}},
		SchedulableOperation{ID: 3, WorkCenterID: 1, DurationHours: 2, Due: in(3), Predecessors: []int64{1}}, SchedulableOperation{ID: 4, WorkCenterID: 1, DurationHours: 7, Due: in(4)})
	require.Equal(t, map[int64]string{1: "3 08:00 - 3 14:00", 2: "3 14:00 - 3 16:00", 3: "4 08:00 - 4 10:00", 4: "3 08:00 - 4 11:00"}, times)

	times, issues := schedule(t, planned, week(1, 2), SchedulableOperation{ID: 1, WorkCenterID: 1, DurationHours: 4, Manual: true, Start: at(12), End: at(16)}, SchedulableOperation{ID: 2, WorkCenterID: 1, DurationHours: 5})
	require.Equal(t, map[int64]string{1: "3 12:00 - 3 16:00", 2: "3 08:00 - 4 09:00"}, times)
	require.Empty(t, issues)
	_, issues = schedule(t, planned, week(1, 2), SchedulableOperation{ID: 1, WorkCenterID: 1, DurationHours: 4, Manual: true, Start: at(12), End: at(16)}, SchedulableOperation{ID: 2, WorkCenterID: 1, DurationHours: 3, Manual: true, Start: at(11), End: at(14)})
	require.Equal(t, map[int64]string{2: scheduleOverload}, issues, "two by hand at once")
}

// Two shifts that overlap for an hour are two crews in that hour, on one piece of work after the other.
func TestScheduleOfShiftsThatOverlap(t *testing.T) {
	shifts := []Shift{{WorkCenterID: 1, Date: planned, Hours: 8, Opens: 14 * time.Hour, Closes: 22 * time.Hour}, {WorkCenterID: 1, Date: planned, Hours: 8, Opens: 7 * time.Hour, Closes: 15 * time.Hour}}
	at := func(hour int) time.Time { return planned.Add(time.Duration(hour) * time.Hour) }
	times, issues := schedule(t, planned, shifts, SchedulableOperation{ID: 1, WorkCenterID: 1, DurationHours: 8, Due: in(1)}, SchedulableOperation{ID: 2, WorkCenterID: 1, DurationHours: 3, Due: in(2)})
	require.Empty(t, issues)
	require.Equal(t, map[int64]string{1: "3 07:00 - 3 14:30", 2: "3 14:30 - 3 17:00"}, times)
	_, issues = schedule(t, planned, shifts, SchedulableOperation{ID: 1, WorkCenterID: 1, DurationHours: 2, Manual: true, Start: at(14), End: at(16)}, SchedulableOperation{ID: 2, WorkCenterID: 1, DurationHours: 1, Manual: true, Start: at(10), End: at(11)})
	require.Empty(t, issues)
	_, issues = schedule(t, planned, shifts, SchedulableOperation{ID: 1, WorkCenterID: 1, DurationHours: 16}, SchedulableOperation{ID: 2, WorkCenterID: 1, DurationHours: 1})
	require.Equal(t, map[int64]string{2: scheduleNoCapacity}, issues)
}

// Nobody works between two shifts.
func TestScheduleOfANightShift(t *testing.T) {
	night := []Shift{{WorkCenterID: 1, Date: planned, Hours: 6, Closes: 6 * time.Hour}, {WorkCenterID: 1, Date: planned, Hours: 2, Opens: 22 * time.Hour, Closes: 24 * time.Hour}, {WorkCenterID: 1, Date: in(1), Hours: 6, Closes: 6 * time.Hour}}
	times, issues := schedule(t, planned.Add(5*time.Hour), night, SchedulableOperation{ID: 1, WorkCenterID: 1, DurationHours: 2, Due: in(1)}, SchedulableOperation{ID: 2, WorkCenterID: 1, DurationHours: 1.5, Due: in(2)})
	require.Empty(t, issues)
	require.Equal(t, map[int64]string{1: "3 05:00 - 3 23:00", 2: "3 23:00 - 4 00:30"}, times)
}

func TestScheduleSaysWhyThereIsNoDate(t *testing.T) {
	times, issues := schedule(t, planned, week(1, 1),
		SchedulableOperation{ID: 1, WorkCenterID: 9, DurationHours: 1},
		SchedulableOperation{ID: 2, WorkCenterID: 1, DurationHours: 1, Predecessors: []int64{1}},
		SchedulableOperation{ID: 3, WorkCenterID: 1, DurationHours: 1, Predecessors: []int64{4}},
		SchedulableOperation{ID: 4, WorkCenterID: 1, DurationHours: 1, Predecessors: []int64{3}},
		SchedulableOperation{ID: 5, WorkCenterID: 1, DurationHours: 9},
		SchedulableOperation{ID: 6, WorkCenterID: 1, DurationHours: 8})
	require.Equal(t, map[int64]string{6: "3 08:00 - 3 16:00"}, times)
	require.Equal(t, map[int64]string{1: scheduleNoCapacity, 2: scheduleDependency, 3: scheduleDependency, 4: scheduleDependency, 5: scheduleNoCapacity}, issues)
}

// Two machines do sixteen hours between eight and four.
func TestScheduleOfTwoMachines(t *testing.T) {
	capacity := []Shift{{WorkCenterID: 1, Date: planned, Hours: 16, Opens: 8 * time.Hour, Closes: 16 * time.Hour}}
	times, _ := schedule(t, planned, capacity, SchedulableOperation{ID: 1, WorkCenterID: 1, DurationHours: 4, Due: in(1)}, SchedulableOperation{ID: 2, WorkCenterID: 1, DurationHours: 12, Due: in(2)})
	require.Equal(t, map[int64]string{1: "3 08:00 - 3 10:00", 2: "3 10:00 - 3 16:00"}, times)
}

func TestScheduleRefusesWhatIsNoInput(t *testing.T) {
	_, _, err := ScheduleFinite(time.Time{}, nil, nil)
	require.ErrorIs(t, err, ErrInvalidSchedule)
	_, _, err = ScheduleFinite(planned, nil, []SchedulableOperation{{ID: 1}})
	require.ErrorIs(t, err, ErrInvalidSchedule)
}
