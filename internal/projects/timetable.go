package projects

import (
	"cmp"
	"slices"
	"time"
)

// Kinds are the kinds of links between two tasks: what of the one before has to come before what of the one after, its
// start or its finish.
var Kinds = []string{"FS", "SS", "FF", "SF"}

// Link says that a task waits for another. Lag is in working days, and negative when they may overlap.
type Link struct {
	ID, Before, After int64
	Kind              string
	Lag               int
}

// Basis is what a timetable is calculated from.
type Basis struct {
	WorkDays   []int16 // 1 is Monday
	Holidays   []time.Time
	StartsOn   *time.Time // from which the plan counts
	Created    time.Time
	Today      time.Time
	Tasks      []Task
	Links      []Link
	Milestones []Milestone
}

// Planned is a task in its place.
type Planned struct {
	Task
	From, Until         time.Time
	LateFrom, LateUntil time.Time // the latest at which it moves neither the end of the project nor a fixed date
	Days, Float         int       // working days
	Fixed               bool      // by a date that somebody has entered
	NoDuration          bool      // it counts as one day
	Over                bool      // its float means nothing any more
	Critical, Late      bool

	s, f, ls, lf int // the number of its first working day, and that after its last; the same at the latest
	free         bool
}

// Expected is a milestone, and the last end of the tasks that lead to it.
type Expected struct {
	Milestone
	Due, On *time.Time
}

// Conflict is what does not go together with a date that somebody has entered. Nothing moves because of it.
type Conflict struct {
	Task      Planned
	Before    Planned   // with a link that is broken
	Link      Link      //
	DayOff    time.Time // or the entered day on which nobody works
	Milestone *Expected // or the milestone that its tasks miss
	Days      int       // working days that are missing
}

// Timetable is the calculated schedule of a project.
type Timetable struct {
	From       time.Time // from which tasks without a date count
	FromWhat   string    // why: plan, task or created
	Ends       time.Time // zero when nothing is planned
	Tasks      []Planned
	Unplanned  []Task
	Milestones []Expected
	Conflicts  []Conflict
}

// Calculate places the tasks of a project. Dates that somebody has entered stay, and so does what has happened; everything
// else is as early as its links allow. It refuses links that go in a circle.
func Calculate(in Basis) (Timetable, error) {
	days := newCalendar(in.WorkDays, in.Holidays)
	table := Timetable{From: in.Created, FromWhat: "created"}
	at := map[int64]int{}
	var tasks []Planned
	for _, task := range in.Tasks {
		if task.Status != "CANCELLED" {
			at[task.ID] = len(tasks)
			tasks = append(tasks, Planned{Task: task})
		}
	}
	before, after := make([][]Link, len(tasks)), make([][]Link, len(tasks))
	for _, link := range in.Links {
		a, one := at[link.Before]
		b, other := at[link.After]
		if one && other { // neither is cancelled
			after[a], before[b] = append(after[a], link), append(before[b], link)
		}
	}
	for _, task := range tasks {
		for _, date := range []*time.Time{task.Starts, task.Ends} {
			if date != nil && (table.FromWhat == "created" || date.Before(table.From)) {
				table.From, table.FromWhat = *date, "task"
			}
		}
	}
	if in.StartsOn != nil {
		table.From, table.FromWhat = *in.StartsOn, "plan"
	}

	ids := make([]int64, len(tasks))
	for i, task := range tasks {
		ids[i] = task.ID
	}
	order, ok := inOrder(ids, in.Links)
	if !ok {
		return Timetable{}, ErrCircle
	}
	origin, end := days.number(table.From), 0
	counts := make([]bool, len(tasks))
	some := false
	for _, id := range order {
		i := at[id]
		task := &tasks[i]
		if task.Starts == nil && task.Ends == nil && task.Started == nil && task.Finished == nil && task.Duration == nil && len(before[i])+len(after[i]) == 0 {
			table.Unplanned = append(table.Unplanned, task.Task)
			continue
		}
		counts[i] = true
		task.place(days)
		if task.free {
			task.s, task.f = origin, origin+task.Days
			for _, link := range before[i] {
				if missing := link.missing(tasks[at[link.Before]], *task); missing > 0 {
					task.s, task.f = task.s+missing, task.f+missing
				}
			}
			task.From, task.Until = days.date(task.s), days.date(task.f-1)
		}
		if !some || task.f > end {
			end = task.f
		}
		if task.Until.After(table.Ends) {
			table.Ends = task.Until
		}
		some = true
		task.Late = !task.Over && task.Until.Before(in.Today)
	}
	for _, id := range slices.Backward(order) {
		i := at[id]
		task := &tasks[i]
		if !counts[i] {
			continue
		}
		task.lf = end
		for _, link := range after[i] {
			next := tasks[at[link.After]]
			if next.happened(link.Kind) {
				continue
			}
			if next.free {
				next.s, next.f = next.ls, next.lf
			}
			at := *task
			at.s, at.f = task.lf-(task.f-task.s), task.lf
			task.lf -= max(link.missing(at, next), 0)
		}
		task.ls = task.lf - (task.f - task.s)
		task.LateFrom = days.date(task.ls)
		task.LateUntil = later(days.date(task.lf-1), task.LateFrom)
		task.Float = task.lf - task.f
		task.Critical = !task.Over && task.Float <= 0
	}

	for i, task := range tasks {
		if !counts[i] {
			continue
		}
		table.Tasks = append(table.Tasks, task)
		if task.free || task.Over {
			continue
		}
		for _, link := range before[i] {
			if first := tasks[at[link.Before]]; !task.happened(link.Kind) && link.missing(first, task) > 0 {
				table.Conflicts = append(table.Conflicts, Conflict{Task: task, Before: first, Link: link, Days: link.missing(first, task)})
			}
		}
		for _, date := range []*time.Time{task.Starts, task.Ends} {
			if date != nil && !days.works(*date) && task.Started == nil {
				table.Conflicts = append(table.Conflicts, Conflict{Task: task, DayOff: *date})
			}
		}
	}
	for _, milestone := range in.Milestones {
		if milestone.Status == "CANCELLED" {
			continue
		}
		expected := Expected{Milestone: milestone}
		if due, err := time.Parse(time.DateOnly, milestone.DueDate); err == nil {
			expected.Due = &due
		}
		for _, task := range table.Tasks {
			if task.MilestoneID != nil && *task.MilestoneID == milestone.ID && (expected.On == nil || task.Until.After(*expected.On)) {
				expected.On = &task.Until
			}
		}
		table.Milestones = append(table.Milestones, expected)
		if expected.Due != nil && expected.On != nil && expected.On.After(*expected.Due) && milestone.Status == "PENDING" {
			table.Conflicts = append(table.Conflicts, Conflict{Milestone: &expected, Days: days.between(*expected.Due, *expected.On)})
		}
	}
	slices.SortFunc(table.Tasks, func(a, b Planned) int {
		return cmp.Or(a.From.Compare(b.From), a.Until.Compare(b.Until), cmp.Compare(a.Code, b.Code))
	})
	return table, nil
}

// place puts a task where its dates say. One without any is free, and has only its days.
func (t *Planned) place(days calendar) {
	t.Over = t.Status == "DONE"
	t.Days, t.NoDuration = 1, t.Duration == nil
	starts, ends := t.Starts, t.Ends
	t.Fixed = starts != nil || ends != nil
	if t.Duration != nil {
		t.Days = *t.Duration
	} else if starts != nil && ends != nil {
		t.Days, t.NoDuration = days.number(ends.Add(day24))-days.number(*starts), false
	}
	// What has happened counts more than what was planned.
	if t.Started != nil {
		if starts = t.Started; ends != nil && ends.Before(*starts) {
			ends = nil
		}
	}
	if t.Finished != nil {
		if ends = t.Finished; starts != nil && starts.After(*ends) {
			starts = nil
		}
	}
	switch {
	case starts != nil:
		t.s = days.number(*starts)
		t.f = t.s + t.Days
		if ends != nil {
			t.f = days.number(ends.Add(day24))
		}
	case ends != nil:
		t.f = days.number(ends.Add(day24))
		t.s = t.f - t.Days
	default:
		t.free = true
		return
	}
	t.Days = t.f - t.s
	if starts != nil {
		t.From = *starts
	} else {
		t.From = days.date(t.s)
	}
	if ends != nil {
		t.Until = *ends
	} else {
		t.Until = later(days.date(t.f-1), t.From)
	}
}

// happened says that what a link of this kind waits with has been done already.
func (t Planned) happened(kind string) bool {
	return t.Over || t.Started != nil && (kind == "FS" || kind == "SS")
}

// missing is by how many working days the second of two tasks is too early.
func (l Link) missing(before, after Planned) int {
	from, to := before.f, after.s
	if l.Kind == "SS" || l.Kind == "SF" {
		from = before.s
	}
	if l.Kind == "FF" || l.Kind == "SF" {
		to = after.f
	}
	return from + l.Lag - to
}

// inOrder sorts tasks so that each comes after those that it waits for. It fails when links go in a circle.
func inOrder(tasks []int64, links []Link) ([]int64, bool) {
	waits := make(map[int64]int, len(tasks))
	for _, id := range tasks {
		waits[id] = 0
	}
	next := map[int64][]int64{}
	for _, link := range links {
		_, one := waits[link.Before]
		_, other := waits[link.After]
		if one && other {
			next[link.Before] = append(next[link.Before], link.After)
			waits[link.After]++
		}
	}
	sorted := make([]int64, 0, len(tasks))
	for _, id := range tasks {
		if waits[id] == 0 {
			sorted = append(sorted, id)
		}
	}
	for i := 0; i < len(sorted); i++ {
		for _, id := range next[sorted[i]] {
			if waits[id]--; waits[id] == 0 {
				sorted = append(sorted, id)
			}
		}
	}
	return sorted, len(sorted) == len(tasks)
}

func later(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

// calendar numbers the working days, so that lags and durations are sums.
type calendar struct {
	week     []int // the working days of a week, 0 is Monday
	before   [8]int
	holidays []int // on days of the week that would be worked, as days since monday
}

var monday = time.Date(1970, 1, 5, 0, 0, 0, 0, time.UTC)

func newCalendar(workDays []int16, holidays []time.Time) calendar {
	var c calendar
	for weekday := range 7 {
		c.before[weekday] = len(c.week)
		if slices.Contains(workDays, int16(weekday+1)) {
			c.week = append(c.week, weekday)
		}
	}
	c.before[7] = len(c.week)
	for _, holiday := range holidays {
		day := int(holiday.Sub(monday) / day24)
		if _, weekday := split(day, 7); slices.Contains(c.week, weekday) {
			c.holidays = append(c.holidays, day)
		}
	}
	slices.Sort(c.holidays)
	c.holidays = slices.Compact(c.holidays)
	return c
}

// split divides, and rounds down also before zero.
func split(n, by int) (times, rest int) {
	if times, rest = n/by, n%by; rest < 0 {
		times, rest = times-1, rest+by
	}
	return times, rest
}

// number counts the working days before a date; the first of them on or after it has this number.
func (c calendar) number(date time.Time) int {
	day := int(date.Sub(monday) / day24)
	weeks, weekday := split(day, 7)
	off, _ := slices.BinarySearch(c.holidays, day)
	return weeks*len(c.week) + c.before[weekday] - off
}

// date is the working day with a number.
func (c calendar) date(number int) time.Time {
	for off := 0; ; {
		weeks, rest := split(number+off, len(c.week))
		day := weeks*7 + c.week[rest]
		holidays, _ := slices.BinarySearch(c.holidays, day+1)
		if holidays == off {
			return monday.AddDate(0, 0, day)
		}
		off = holidays
	}
}

func (c calendar) works(date time.Time) bool {
	return c.number(date.Add(day24)) > c.number(date)
}

// between is how many working days later the second of two days ends.
func (c calendar) between(one, other time.Time) int {
	return c.number(other.Add(day24)) - c.number(one.Add(day24))
}
