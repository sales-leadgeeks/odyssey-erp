package mrp

import (
	"cmp"
	"errors"
	"slices"
	"time"
)

var ErrInvalidSchedule = errors.New("mrp: invalid schedule")

// Shift is what a workplace can do in one stretch of a day: Hours of work between Opens and Closes, times of
// the day. Two machines in a shift of eight hours have 16; one piece of work after the other uses both.
type Shift struct {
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

// ScheduleFinite finds times for all operations that nobody has planned by hand, those of the most urgent
// order first. An operation uses the free hours of its workplace from when what comes before it ends;
// predecessors that are not in the list are finished. It is pure to keep scheduling repeatable and testable.
func ScheduleFinite(asOf time.Time, shifts []Shift, operations []SchedulableOperation) ([]SchedulableOperation, []ScheduleException, error) {
	if asOf.IsZero() {
		return nil, nil, ErrInvalidSchedule
	}
	s := scheduler{asOf: asOf, free: map[int64][]window{}, byID: map[int64]*SchedulableOperation{}, state: map[int64]int{}, ends: map[int64]time.Time{}}
	for _, shift := range shifts {
		if shift.WorkCenterID <= 0 || shift.Hours < 0 || shift.Date.IsZero() {
			return nil, nil, ErrInvalidSchedule
		}
		if shift.Closes <= shift.Opens {
			shift.Closes = shift.Opens + 24*time.Hour - shift.Opens%(24*time.Hour)
		}
		day := dayStart(shift.Date)
		w := window{from: day.Add(shift.Opens), to: day.Add(shift.Closes), rate: shift.Hours / (shift.Closes - shift.Opens).Hours()}
		if w.from.Before(asOf) {
			w.from = asOf
		}
		if w.rate > 0 && w.to.After(w.from) {
			s.free[shift.WorkCenterID] = append(s.free[shift.WorkCenterID], w)
		}
	}
	for workCenter, shifts := range s.free {
		s.free[workCenter] = together(shifts)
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
	// What people have decided has its hours before the rest, and before what is left of a time that has passed.
	for _, passed := range []bool{false, true} {
		for i := range operations {
			if op := &operations[i]; op.Manual && passed == !op.End.After(asOf) {
				s.keep(op)
			}
		}
	}
	for i := range operations {
		s.place(&operations[i])
	}
	return operations, s.issues, nil
}

// window is time in which a workplace is free, and the hours of work that it does in an hour.
type window struct {
	from, to time.Time
	rate     float64
}

// together makes one list of windows, none of which overlap, from shifts that may: where they do, all of them work.
func together(shifts []window) (windows []window) {
	var times []time.Time
	for _, shift := range shifts {
		times = append(times, shift.from, shift.to)
	}
	slices.SortFunc(times, time.Time.Compare)
	for i := 1; i < len(times); i++ {
		w := window{from: times[i-1], to: times[i]}
		for _, shift := range shifts {
			if !shift.from.After(w.from) && !shift.to.Before(w.to) {
				w.rate += shift.rate
			}
		}
		if w.rate > 0 && w.to.After(w.from) {
			windows = append(windows, w)
		}
	}
	return windows
}

type scheduler struct {
	asOf   time.Time
	free   map[int64][]window // of each workplace, by when they begin
	byID   map[int64]*SchedulableOperation
	state  map[int64]int
	ends   map[int64]time.Time // when what comes after an operation can begin
	issues []ScheduleException
}

func (s *scheduler) issue(op *SchedulableOperation, kind, detail string) {
	s.issues = append(s.issues, ScheduleException{op.ID, kind, detail})
}

// use takes hours of work out of the free time of a workplace, from a moment on and not after another one, if that is
// given. It says when the work begins and ends, and how many hours have found no place.
func (s *scheduler) use(workCenter int64, from, until time.Time, hours float64) (start, end time.Time, left float64) {
	free := s.free[workCenter]
	var after []window // what is left of the time that was free
	for i, w := range free {
		if hours < 1e-9 || !until.IsZero() && !w.from.Before(until) {
			after = append(after, free[i:]...)
			break
		}
		begins, closes := w.from, w.to
		if begins.Before(from) {
			begins = from
		}
		if !until.IsZero() && closes.After(until) {
			closes = until
		}
		if !closes.After(begins) {
			after = append(after, w)
			continue
		}
		// Whole minutes, so that nothing overlaps.
		stops := begins.Add(time.Duration(hours / w.rate * float64(time.Hour)))
		if rest := stops.Sub(stops.Truncate(time.Minute)); rest > time.Millisecond {
			stops = stops.Truncate(time.Minute).Add(time.Minute)
		} else {
			stops = stops.Truncate(time.Minute)
		}
		if stops.Before(closes) {
			hours = 0
		} else {
			hours = max(hours-closes.Sub(begins).Hours()*w.rate, 0)
			stops = closes
		}
		if start.IsZero() || begins.Before(start) {
			start = begins
		}
		if stops.After(end) {
			end = stops
		}
		if begins.After(w.from) {
			after = append(after, window{w.from, begins, w.rate})
		}
		if w.to.After(stops) {
			after = append(after, window{stops, w.to, w.rate})
		}
	}
	s.free[workCenter] = after
	return start, end, hours
}

const visiting, placed = 1, 2

// keep takes the hours of an operation that somebody has planned by hand. What is left of one whose time has passed is
// still to be done: it takes the next free hours, and what comes after it waits for them.
func (s *scheduler) keep(op *SchedulableOperation) {
	s.state[op.ID] = placed
	s.ends[op.ID] = op.End
	if !op.End.After(s.asOf) {
		if _, end, left := s.use(op.WorkCenterID, s.asOf, time.Time{}, op.DurationHours); left < 1e-9 {
			s.ends[op.ID] = end
		} else {
			s.ends[op.ID] = time.Time{}
		}
		s.issue(op, scheduleLate, "Waktu yang dipilih sudah lewat, tetapi pekerjaannya belum selesai / The time that was chosen has passed, and the work is not finished")
		return
	}
	if _, _, left := s.use(op.WorkCenterID, op.Start, op.End, op.DurationHours); left > 0.01 {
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
		ends := s.ends[id]
		if ends.IsZero() {
			s.issue(op, scheduleDependency, "Langkah sebelumnya belum punya jadwal / What comes before it has no date")
			return
		}
		if ends.After(from) {
			from = ends
		}
	}
	before := s.free[op.WorkCenterID]
	start, end, left := s.use(op.WorkCenterID, from, time.Time{}, op.DurationHours)
	if start.IsZero() || left > 1e-9 {
		s.free[op.WorkCenterID] = before // others can use the hours
		s.issue(op, scheduleNoCapacity, "Tempat kerja ini tidak punya jam kosong dalam jangka waktu penjadwalan / This workplace has no free hours in the days that are scheduled")
		return
	}
	op.Start, op.End, s.ends[op.ID] = start, end, end
	s.late(op)
}

func dayStart(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, t.Location())
}
