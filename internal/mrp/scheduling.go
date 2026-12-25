package mrp

import (
	"cmp"
	"errors"
	"slices"
	"time"
)

var ErrInvalidSchedule = errors.New("mrp: invalid schedule")

// CapacityDay is what a workplace can do on a day: Hours of work between Opens and Closes, times of the
// day. Two machines in one shift of eight hours have 16.
type CapacityDay struct {
	WorkCenterID  int64
	Date          time.Time
	Hours         float64
	Opens, Closes time.Duration
}

// SchedulableOperation is work that is not finished. DurationHours is what remains of it, and Due the end of
// the day on which its order has to be ready.
type SchedulableOperation struct {
	ID, WorkCenterID int64
	DurationHours    float64
	Due              time.Time
	Predecessors     []int64
	Manual           bool
	Start, End       time.Time
}

type ScheduleException struct {
	OperationID  int64
	Type, Detail string
}

// What scheduling can find wrong with an operation.
const (
	scheduleLate       = "LATE"
	scheduleOverload   = "OVERLOAD"
	scheduleNoCapacity = "MISSING_CAPACITY"
	scheduleDependency = "DEPENDENCY"
)

// ScheduleFinite finds days for all operations that nobody has planned by hand, those of the most urgent
// order first. An operation uses the free hours of its workplace from the day on which what comes before
// it ends; predecessors that are not in the list are finished. It is pure to keep scheduling repeatable
// and testable.
func ScheduleFinite(asOf time.Time, capacity []CapacityDay, operations []SchedulableOperation) ([]SchedulableOperation, []ScheduleException, error) {
	if asOf.IsZero() {
		return nil, nil, ErrInvalidSchedule
	}
	s := scheduler{asOf: asOf, days: map[capacityKey]*capacityDay{}, byID: map[int64]*SchedulableOperation{}, state: map[int64]int{}}
	for _, day := range capacity {
		if day.WorkCenterID <= 0 || day.Hours < 0 || day.Date.IsZero() {
			return nil, nil, ErrInvalidSchedule
		}
		if day.Closes <= day.Opens {
			day.Closes = day.Opens + 24*time.Hour - day.Opens%(24*time.Hour)
		}
		s.days[keyOf(day.WorkCenterID, day.Date)] = &capacityDay{CapacityDay: day, free: day.Hours}
		if day.Date.After(s.last) {
			s.last = day.Date
		}
	}
	slices.SortStableFunc(operations, func(a, b SchedulableOperation) int {
		if a.Due.IsZero() != b.Due.IsZero() { // what nobody waits for comes last
			return cmp.Compare(b.Due.Unix(), a.Due.Unix())
		}
		return a.Due.Compare(b.Due)
	})
	for i := range operations {
		if operations[i].ID <= 0 || operations[i].WorkCenterID <= 0 || operations[i].DurationHours < 0 {
			return nil, nil, ErrInvalidSchedule
		}
		s.byID[operations[i].ID] = &operations[i]
	}
	for i := range operations { // what people have decided has its hours before the rest
		if operations[i].Manual {
			s.keep(&operations[i])
		}
	}
	for i := range operations {
		s.place(&operations[i])
	}
	return operations, s.issues, nil
}

type capacityKey struct {
	workCenter int64
	day        string
}

func keyOf(workCenter int64, day time.Time) capacityKey {
	return capacityKey{workCenter, day.Format(time.DateOnly)}
}

type capacityDay struct {
	CapacityDay
	free float64
}

// clock is the time at which so many hours of a day are used.
func (d *capacityDay) clock(used float64) time.Time {
	opens := dayStart(d.Date).Add(d.Opens)
	if d.Hours <= 0 {
		return opens
	}
	return opens.Add(time.Duration(float64(d.Closes-d.Opens) * used / d.Hours)).Truncate(time.Minute)
}

type scheduler struct {
	asOf, last time.Time
	days       map[capacityKey]*capacityDay
	byID       map[int64]*SchedulableOperation
	state      map[int64]int
	issues     []ScheduleException
}

func (s *scheduler) issue(op *SchedulableOperation, kind, detail string) {
	s.issues = append(s.issues, ScheduleException{op.ID, kind, detail})
}

func (s *scheduler) keep(op *SchedulableOperation) {
	const placed = 2
	s.state[op.ID] = placed
	remaining := op.DurationHours
	for day := dayStart(op.Start); !op.Start.IsZero() && !day.After(op.End) && remaining > 0; day = day.AddDate(0, 0, 1) {
		if d := s.days[keyOf(op.WorkCenterID, day)]; d != nil {
			take := min(d.free, remaining)
			d.free -= take
			remaining -= take
		}
	}
	// Days before today have no hours any more; that is no overload.
	if remaining > 0.01 && !op.Start.Before(s.asOf) {
		s.issue(op, scheduleOverload, "Hari yang dipilih tidak punya cukup jam / The days that were chosen do not have enough hours")
	}
	s.late(op)
}

func (s *scheduler) late(op *SchedulableOperation) {
	if !op.Due.IsZero() && op.End.After(op.Due) {
		s.issue(op, scheduleLate, "Selesai setelah tanggal yang diminta / Ends after the day on which it is due")
	}
}

func (s *scheduler) place(op *SchedulableOperation) {
	const visiting, placed = 1, 2
	if s.state[op.ID] != 0 {
		return
	}
	s.state[op.ID] = visiting
	defer func() { s.state[op.ID] = placed }()
	op.Start, op.End = time.Time{}, time.Time{} // of an earlier run
	from := s.asOf
	for _, id := range op.Predecessors {
		before := s.byID[id]
		if before == nil {
			continue
		}
		s.place(before)
		if before.End.IsZero() {
			s.issue(op, scheduleDependency, "Langkah sebelumnya belum punya jadwal / What comes before it has no date")
			return
		}
		if before.End.After(from) {
			from = before.End
		}
	}
	remaining := op.DurationHours
	var taken []func()
	for day := dayStart(from); !day.After(s.last); day = day.AddDate(0, 0, 1) {
		d := s.days[keyOf(op.WorkCenterID, day)]
		if d == nil || d.free <= 0 {
			continue
		}
		start, free := d.clock(d.Hours-d.free), d.free
		if start.Before(from) { // the hours before it can begin are lost to it
			start = from
			free = min(free, d.Hours*float64(dayStart(d.Date).Add(d.Closes).Sub(from))/float64(d.Closes-d.Opens))
		}
		if free <= 0 {
			continue
		}
		take := min(free, remaining)
		if op.Start.IsZero() {
			op.Start = start
		}
		d.free -= take
		taken = append(taken, func() { d.free += take })
		remaining -= take
		if remaining < 1e-9 {
			op.End = start.Add(d.clock(take).Sub(d.clock(0)))
			s.late(op)
			return
		}
	}
	for _, giveBack := range taken { // others can use the hours
		giveBack()
	}
	op.Start = time.Time{}
	s.issue(op, scheduleNoCapacity, "Tempat kerja ini tidak punya jam kosong dalam jangka waktu penjadwalan / This workplace has no free hours in the days that are scheduled")
}

func dayStart(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, t.Location())
}
