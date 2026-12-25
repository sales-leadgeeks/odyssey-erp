package mrp

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// week gives a workplace eight hours a day, from eight to four.
func week(workCenter int64, days int) (list []CapacityDay) {
	for i := range days {
		list = append(list, CapacityDay{WorkCenterID: workCenter, Date: in(i), Hours: 8, Opens: 8 * time.Hour, Closes: 16 * time.Hour})
	}
	return list
}

func schedule(t *testing.T, asOf time.Time, capacity []CapacityDay, operations ...SchedulableOperation) (map[int64]string, map[int64]string) {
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
	_, issues = schedule(t, in(3), week(1, 5), byHand)
	require.Empty(t, issues, "a day that has passed")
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
	capacity := []CapacityDay{{WorkCenterID: 1, Date: planned, Hours: 16, Opens: 8 * time.Hour, Closes: 16 * time.Hour}}
	times, _ := schedule(t, planned, capacity, SchedulableOperation{ID: 1, WorkCenterID: 1, DurationHours: 4, Due: in(1)}, SchedulableOperation{ID: 2, WorkCenterID: 1, DurationHours: 12, Due: in(2)})
	require.Equal(t, map[int64]string{1: "3 08:00 - 3 10:00", 2: "3 10:00 - 3 16:00"}, times)
}

func TestScheduleRefusesWhatIsNoInput(t *testing.T) {
	_, _, err := ScheduleFinite(time.Time{}, nil, nil)
	require.ErrorIs(t, err, ErrInvalidSchedule)
	_, _, err = ScheduleFinite(planned, nil, []SchedulableOperation{{ID: 1}})
	require.ErrorIs(t, err, ErrInvalidSchedule)
}
