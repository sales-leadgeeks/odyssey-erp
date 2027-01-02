package projects

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func on(text string) time.Time {
	date, err := time.Parse(time.DateOnly, text)
	if err != nil {
		panic(err)
	}
	return date
}

func when(text string) *time.Time { date := on(text); return &date }

func lasts(days int) *int { return &days }

func said(task Planned) string {
	return task.From.Format("Mon 2") + " - " + task.Until.Format("Mon 2")
}

var fiveDays = []int16{1, 2, 3, 4, 5}

// TestEveryKindOfLink has the days of January 2026 worked out by hand. Tuesday 13 is a holiday, so the working days are
//
//	Thu 1, Fri 2 | Mon 5, Tue 6, Wed 7, Thu 8, Fri 9 | Mon 12, Wed 14, Thu 15, Fri 16 | Mon 19, Tue 20
//
// A takes three of them from Thursday 8: Thu 8, Fri 9 and Mon 12. B takes two and has no date.
func TestEveryKindOfLink(t *testing.T) {
	for _, test := range []struct {
		kind string
		lag  int
		want string
		why  string
	}{
		{"FS", 0, "Wed 14 - Thu 15", "the day after Monday 12 is the holiday, so B begins on Wednesday"},
		{"FS", 2, "Fri 16 - Mon 19", "Wed 14 and Thu 15 pass, B begins on Friday and goes over the weekend"},
		{"FS", -2, "Fri 9 - Mon 12", "two working days before Wed 14 are Mon 12 and Fri 9"},
		{"SS", 0, "Thu 8 - Fri 9", "B begins with A"},
		{"SS", 2, "Mon 12 - Wed 14", "Thu 8 and Fri 9 pass; Tuesday in between is the holiday"},
		{"SS", -2, "Tue 6 - Wed 7", "two working days before Thu 8"},
		{"FF", 0, "Fri 9 - Mon 12", "B ends with A, on Monday 12"},
		{"FF", 2, "Wed 14 - Thu 15", "two working days after Monday 12 without the holiday is Thursday 15"},
		{"FF", -2, "Wed 7 - Thu 8", "two working days before Monday 12 is Thursday 8"},
		{"SF", 0, "Tue 6 - Wed 7", "B is done when A begins, so its last day is the one before Thursday 8"},
		{"SF", 2, "Thu 8 - Fri 9", "two working days after Wednesday 7 is Friday 9"},
		{"SF", -2, "Fri 2 - Mon 5", "two working days before Wednesday 7 is Monday 5; B goes over the weekend"},
	} {
		t.Run(fmt.Sprint(test.kind, test.lag), func(t *testing.T) {
			table, err := Calculate(Basis{WorkDays: fiveDays, Holidays: []time.Time{on("2026-01-13")}, StartsOn: when("2026-01-01"),
				Tasks: []Task{{ID: 1, Code: "A", Starts: when("2026-01-08"), Duration: lasts(3)}, {ID: 2, Code: "B", Duration: lasts(2)}},
				Links: []Link{{Before: 1, After: 2, Kind: test.kind, Lag: test.lag}}})
			require.NoError(t, err)
			require.Empty(t, table.Conflicts)
			for _, task := range table.Tasks {
				if task.Code == "A" {
					require.Equal(t, "Thu 8 - Mon 12", said(task))
				} else {
					require.Equal(t, test.want, said(task), test.why)
				}
			}
		})
	}
}

// find returns a task of a timetable by its code.
func find(t *testing.T, table Timetable, code string) Planned {
	t.Helper()
	i := slices.IndexFunc(table.Tasks, func(task Planned) bool { return task.Code == code })
	require.GreaterOrEqual(t, i, 0, code)
	return table.Tasks[i]
}

// TestFloatAndTheCriticalPath: A (5 days) and then B (3) make the end, Wed 14 January without holidays; C (2) after A has
// one day to spare.
func TestFloatAndTheCriticalPath(t *testing.T) {
	in := Basis{WorkDays: fiveDays, StartsOn: when("2026-01-05"), Today: on("2026-01-14"),
		Tasks: []Task{{ID: 1, Code: "A", Duration: lasts(5)}, {ID: 2, Code: "B", Duration: lasts(3)}, {ID: 3, Code: "C", Duration: lasts(2)}, {ID: 4, Code: "D"}},
		Links: []Link{{Before: 1, After: 2, Kind: "FS"}, {Before: 1, After: 3, Kind: "FS"}}}
	table, err := Calculate(in)
	require.NoError(t, err)
	require.Equal(t, on("2026-01-14"), table.Ends)
	a, b, c := find(t, table, "A"), find(t, table, "B"), find(t, table, "C")
	require.Equal(t, "Mon 5 - Fri 9 true 0", fmt.Sprint(said(a), " ", a.Critical, " ", a.Float))
	require.Equal(t, "Mon 12 - Wed 14 true 0", fmt.Sprint(said(b), " ", b.Critical, " ", b.Float))
	require.Equal(t, "Mon 12 - Tue 13 false 1", fmt.Sprint(said(c), " ", c.Critical, " ", c.Float))
	require.Equal(t, "Tue 13 - Wed 14", c.LateFrom.Format("Mon 2")+" - "+c.LateUntil.Format("Mon 2"))
	require.Equal(t, []bool{true, false, true}, []bool{a.Late, b.Late, c.Late}, "what ends today is not late")
	require.Equal(t, "D", table.Unplanned[0].Code)

	// A fixed date after A leaves A the days until it. What is fixed moves for nobody, and says what it breaks.
	in.Tasks[1] = Task{ID: 2, Code: "B", Starts: when("2026-01-08"), Duration: lasts(3)}
	table, err = Calculate(in)
	require.NoError(t, err)
	a, b = find(t, table, "A"), find(t, table, "B")
	require.Equal(t, "Thu 8 - Mon 12", said(b))
	require.True(t, b.Fixed)
	require.Equal(t, -2, a.Float, "A ends on Friday and should end on Wednesday")
	require.True(t, a.Critical)
	require.Equal(t, 1, b.Float, "the project ends on Tuesday 13 with C")
	require.Len(t, table.Conflicts, 1)
	require.Equal(t, "B A 2", fmt.Sprint(table.Conflicts[0].Task.Code, " ", table.Conflicts[0].Before.Code, " ", table.Conflicts[0].Days))

	// A cancelled task holds up nobody, also not through others.
	in.Tasks[0].Status = "CANCELLED"
	table, err = Calculate(in)
	require.NoError(t, err)
	require.Empty(t, table.Conflicts)
	require.Equal(t, "Mon 5 - Tue 6", said(find(t, table, "C")))

	in.Links = append(in.Links, Link{Before: 3, After: 1, Kind: "SS"})
	_, err = Calculate(in)
	require.NoError(t, err, "the circle goes through a cancelled task")
	in.Tasks[0].Status = "OPEN"
	_, err = Calculate(in)
	require.ErrorIs(t, err, ErrCircle)
}

// TestDatesThatAreThere: what people entered before there was a calculation stays as it was.
func TestDatesThatAreThere(t *testing.T) {
	milestone, reached := int64(7), int64(10)
	table, err := Calculate(Basis{WorkDays: fiveDays, Created: on("2025-12-01"), Tasks: []Task{
		{ID: 2, Code: "start", Starts: when("2026-01-08"), MilestoneID: &reached},
		{ID: 1, Code: "both", Starts: when("2026-01-05"), Ends: when("2026-01-20")},
		{ID: 3, Code: "end", Ends: when("2026-01-07"), Duration: lasts(2), MilestoneID: &milestone},
		{ID: 4, Code: "weekend", Starts: when("2026-01-10"), Ends: when("2026-01-11")},
		{ID: 5, Code: "sunday", Starts: when("2026-01-11"), Duration: lasts(2)},
		{ID: 6, Code: "linked"}, {ID: 7, Code: "nothing"},
	}, Links: []Link{{Before: 1, After: 6, Kind: "FS"}},
		Milestones: []Milestone{{ID: 7, Name: "M", DueDate: "2026-01-05", Status: "PENDING"}, {ID: 8, Name: "N", DueDate: "2026-02-01"}, {ID: 9, Status: "CANCELLED"}, {ID: 10, DueDate: "2026-01-02", Status: "COMPLETED"}}})
	require.NoError(t, err)
	require.Equal(t, "2026-01-05 task", table.From.Format(time.DateOnly)+" "+table.FromWhat)
	for code, want := range map[string]string{"both": "Mon 5 - Tue 20 12", "start": "Thu 8 - Thu 8 1", "end": "Tue 6 - Wed 7 2", "weekend": "Sat 10 - Sun 11 0", "sunday": "Sun 11 - Tue 13 2", "linked": "Wed 21 - Wed 21 1"} {
		task := find(t, table, code)
		require.Equal(t, want, fmt.Sprint(said(task), " ", task.Days), code)
		require.Equal(t, code == "start" || code == "linked", task.NoDuration, code)
		require.False(t, task.LateUntil.Before(task.LateFrom), code)
	}
	require.Len(t, table.Unplanned, 1)
	require.Len(t, table.Milestones, 3)
	require.Equal(t, on("2026-01-07"), *table.Milestones[0].On)
	require.Nil(t, table.Milestones[1].On)
	var shown []string
	for _, conflict := range table.Conflicts {
		switch {
		case conflict.Milestone != nil:
			shown = append(shown, fmt.Sprint(conflict.Milestone.Name, " ", conflict.Days))
		default:
			shown = append(shown, conflict.Task.Code+" "+conflict.DayOff.Format("Mon"))
		}
	}
	require.Equal(t, []string{"weekend Sat", "weekend Sun", "sunday Sun", "M 2"}, shown)

	table, err = Calculate(Basis{WorkDays: fiveDays, Created: on("2026-01-03"), Tasks: []Task{{ID: 1, Code: "A", Duration: lasts(1)}}})
	require.NoError(t, err)
	require.Equal(t, "created Mon 5 - Mon 5", table.FromWhat+" "+said(table.Tasks[0]), "the first working day after it was created")
}

// TestWhatHasHappened counts more than the plan: work that is under way or done does not move with what it waited for.
func TestWhatHasHappened(t *testing.T) {
	in := Basis{WorkDays: fiveDays, StartsOn: when("2026-01-05"), Today: on("2026-02-01"),
		Tasks: []Task{
			{ID: 1, Code: "A", Duration: lasts(5)},
			{ID: 2, Code: "B", Duration: lasts(3), Status: "IN_PROGRESS", Started: when("2026-01-07")},
			{ID: 3, Code: "C", Starts: when("2026-01-05"), Ends: when("2026-01-06"), Status: "DONE", Finished: when("2026-01-08")},
			{ID: 4, Code: "D", Duration: lasts(1)},
			{ID: 5, Code: "E", Ends: when("2026-01-06"), Duration: lasts(2), Status: "IN_PROGRESS", Started: when("2026-01-07")},
			{ID: 6, Code: "F", Starts: when("2026-01-12"), Duration: lasts(2), Status: "DONE", Finished: when("2026-01-08")},
			{ID: 7, Code: "G", Starts: when("2026-01-05"), Duration: lasts(1), Status: "DONE"},
		},
		Links: []Link{{Before: 1, After: 2, Kind: "FS"}, {Before: 1, After: 3, Kind: "FS"}, {Before: 3, After: 4, Kind: "FS"}, {Before: 1, After: 7, Kind: "FF"}}}
	table, err := Calculate(in)
	require.NoError(t, err)
	require.Empty(t, table.Conflicts, "nobody can change what has been done")
	for code, want := range map[string]string{"B": "Wed 7 - Fri 9", "C": "Mon 5 - Thu 8", "D": "Fri 9 - Fri 9", "E": "Wed 7 - Thu 8", "F": "Wed 7 - Thu 8", "G": "Mon 5 - Mon 5"} {
		require.Equal(t, want, said(find(t, table, code)), code)
	}
	c := find(t, table, "C")
	require.Equal(t, "true false false", fmt.Sprint(c.Over, c.Critical, c.Late))
	require.Zero(t, find(t, table, "A").Float, "A ends with the project; nothing waits for it any more")
	in.Links = []Link{{Before: 1, After: 2, Kind: "FF", Lag: 2}}
	table, err = Calculate(in)
	require.NoError(t, err)
	require.Len(t, table.Conflicts, 1, "the end of B is still to come")
}

// slowDays are working days found by looking at each day.
type slowDays []time.Time

func (d slowDays) from(date time.Time) int {
	for i, day := range d {
		if !day.Before(date) {
			return i
		}
	}
	panic("no such day")
}

type span struct {
	s, f  int
	fixed bool
}

// broken says, in the words of each kind, whether B is too early for A.
func broken(link Link, a, b span) bool {
	switch link.Kind {
	case "FS":
		return b.s < a.f+link.Lag
	case "SS":
		return b.s < a.s+link.Lag
	case "FF":
		return b.f < a.f+link.Lag
	default:
		return b.f < a.s+link.Lag
	}
}

// push moves tasks a day at a time for as long as something is too early.
func push(at map[int64]span, links []Link) {
	for moved := true; moved; {
		moved = false
		for _, link := range links {
			a, one := at[link.Before]
			b, other := at[link.After]
			if one && other && !b.fixed && broken(link, a, b) {
				at[link.After], moved = span{b.s + 1, b.f + 1, false}, true
			}
		}
	}
}

// TestAgainstASlowCalculation compares many projects with one that only looks at days one after another.
func TestAgainstASlowCalculation(t *testing.T) {
	seed := uint64(time.Now().UnixNano())
	t.Logf("seed %d", seed)
	random := rand.New(rand.NewPCG(seed, 1))
	first := on("2025-06-01")
	var late, broke int
	for round := range 1500 {
		week := []int16{1, 2, 3, 4, 5, 6, 7}
		random.Shuffle(7, func(i, j int) { week[i], week[j] = week[j], week[i] })
		week = week[:2+random.IntN(6)]
		var holidays []time.Time
		for range random.IntN(25) {
			holidays = append(holidays, first.AddDate(0, 0, 180+random.IntN(150)))
		}
		var days slowDays
		for day := first; day.Before(on("2029-01-01")); day = day.AddDate(0, 0, 1) {
			weekday := int16(day.Weekday())
			if weekday == 0 {
				weekday = 7
			}
			if slices.Contains(week, weekday) && !slices.Contains(holidays, day) {
				days = append(days, day)
			}
		}
		start := first.AddDate(0, 0, 200+random.IntN(20))
		in := Basis{WorkDays: week, Holidays: holidays, StartsOn: &start}
		at := map[int64]span{}
		for id := range int64(2 + random.IntN(8)) {
			task := Task{ID: id + 1}
			length, date := 1+random.IntN(6), start.AddDate(0, 0, random.IntN(40))
			s := days.from(date)
			switch random.IntN(8) {
			case 0:
				task.Starts, task.Duration = &date, &length
				at[task.ID] = span{s, s + length, true}
			case 1:
				task.Ends, task.Duration = &date, &length
				after := days.from(date.AddDate(0, 0, 1))
				at[task.ID] = span{after - length, after, true}
			case 2:
				end := date.AddDate(0, 0, random.IntN(9))
				task.Starts, task.Ends = &date, &end
				at[task.ID] = span{s, days.from(end.AddDate(0, 0, 1)), true}
			case 3:
				task.Status, task.Duration = "CANCELLED", &length
			default:
				task.Duration = &length
				at[task.ID] = span{days.from(start), days.from(start) + length, false}
			}
			in.Tasks = append(in.Tasks, task)
		}
		for range random.IntN(12) {
			a, b := 1+random.Int64N(int64(len(in.Tasks))), 1+random.Int64N(int64(len(in.Tasks)))
			if a < b {
				in.Links = append(in.Links, Link{Before: a, After: b, Kind: Kinds[random.IntN(4)], Lag: random.IntN(9) - 4})
			}
		}
		push(at, in.Links)
		end := 0
		for _, task := range at {
			end = max(end, task.f)
		}
		random.Shuffle(len(in.Tasks), func(i, j int) { in.Tasks[i], in.Tasks[j] = in.Tasks[j], in.Tasks[i] })
		table, err := Calculate(in)
		require.NoError(t, err)
		require.Len(t, table.Tasks, len(at))
		wrong := 0
		for _, link := range in.Links {
			a, one := at[link.Before]
			b, other := at[link.After]
			if one && other && broken(link, a, b) {
				wrong++
			}
		}
		links := 0
		for _, conflict := range table.Conflicts {
			if conflict.DayOff.IsZero() {
				links++
			}
		}
		require.Equal(t, wrong, links, "round %d", round)
		broke += wrong

		// The float of a task: how far it can go, with all that it pushes, before the end or a fixed date gives way.
		fits := func(id int64, by int) bool {
			moved := map[int64]span{id: {at[id].s + by, at[id].f + by, true}}
			for range at { // what waits for it, as early as it lets them
				for _, link := range in.Links {
					next, counted := at[link.After]
					_, known := moved[link.After]
					if _, pushed := moved[link.Before]; pushed && counted && !known {
						if !next.fixed {
							next.s, next.f = 0, next.f-next.s
						}
						moved[link.After] = next
					}
				}
			}
			push(moved, in.Links)
			for _, task := range moved {
				if task.f > end {
					return false
				}
			}
			for _, link := range in.Links {
				a, one := moved[link.Before]
				b, other := moved[link.After]
				// Only what the task reaches through tasks that are not fixed counts.
				if one && other && link.After != id && broken(link, a, b) && reaches(id, link.Before, at, in.Links) {
					return false
				}
			}
			return true
		}
		for _, task := range table.Tasks {
			want := at[task.ID]
			require.Equal(t, [2]int{want.s, want.f}, [2]int{days.from(task.From), days.from(task.Until.AddDate(0, 0, 1))}, "round %d, seed %d, task %d", round, seed, task.ID)
			spare := 60
			for spare > -60 && !fits(task.ID, spare) {
				spare--
			}
			if spare > -60 && spare < 60 {
				require.Equal(t, spare, task.Float, "round %d, seed %d, task %d", round, seed, task.ID)
			}
			if task.Float > 0 {
				late++
			}
		}
	}
	require.Greater(t, late, 1000)
	require.Greater(t, broke, 200)
}

// reaches says whether delaying a task delays another.
func reaches(from, to int64, at map[int64]span, links []Link) bool {
	if from == to {
		return true
	}
	for _, link := range links {
		if next, counted := at[link.After]; link.Before == from && counted && !next.fixed && reaches(link.After, to, at, links) {
			return true
		}
	}
	return false
}

// TestACalendarWithManyHolidays numbers each day as counting them does, also before its beginning.
func TestACalendarWithManyHolidays(t *testing.T) {
	holidays := []time.Time{on("1969-12-30"), on("1970-01-05"), on("1970-01-06"), on("1970-01-06"), on("1970-01-11"), on("2026-12-25")}
	days := newCalendar([]int16{2, 1, 6}, holidays)
	n := days.number(on("1969-12-01"))
	for day := on("1969-12-01"); day.Before(on("2027-01-10")); day = day.AddDate(0, 0, 1) {
		require.Equal(t, n, days.number(day), day)
		works := slices.Contains([]time.Weekday{time.Monday, time.Tuesday, time.Saturday}, day.Weekday()) && !slices.Contains(holidays, day)
		require.Equal(t, works, days.works(day), day)
		if works {
			require.Equal(t, day, days.date(n))
			n++
		}
	}
}

func BenchmarkCalculate(b *testing.B) {
	in := Basis{WorkDays: fiveDays, StartsOn: when("2026-01-05")}
	for year := 2020; year < 2040; year++ {
		for month := 1; month <= 12; month++ {
			in.Holidays = append(in.Holidays, time.Date(year, time.Month(month), 17, 0, 0, 0, 0, time.UTC))
		}
	}
	random := rand.New(rand.NewPCG(1, 2))
	for id := range int64(2000) {
		in.Tasks = append(in.Tasks, Task{ID: id + 1, Code: fmt.Sprint("T", id+1), Duration: lasts(1 + random.IntN(10))})
	}
	for len(in.Links) < 4000 {
		after := 2 + random.Int64N(1999)
		in.Links = append(in.Links, Link{Before: 1 + random.Int64N(after-1), After: after, Kind: Kinds[random.IntN(4)], Lag: random.IntN(5) - 2})
	}
	for b.Loop() {
		if _, err := Calculate(in); err != nil {
			b.Fatal(err)
		}
	}
}
