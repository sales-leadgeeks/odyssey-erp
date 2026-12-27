//go:build integration

package main

import (
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hibiken/asynq"
	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/app"
	"github.com/odyssey-erp/odyssey-erp/internal/mrp"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/jobs"
)

// TestPlanningByATimetable: off until somebody switches it on, once for each time, and it says what is new.
func TestPlanningByATimetable(t *testing.T) {
	f := newPlanner(t, "full")
	f.sells(3, 9)
	system := f.id(`INSERT INTO users(email,password_hash,name) VALUES($1,'x','System') RETURNING id`, f.email("system"))
	planner := mrp.NewPlanningRunService(f.pool)
	// at is a time today, with as many days added.
	at := func(days, hour, minute int) time.Time {
		today := shared.BusinessToday()
		return time.Date(today.Year(), today.Month(), today.Day()+days, hour, minute, 0, 0, shared.BusinessLocation)
	}
	due := func(now time.Time) (mine []mrp.PlanningNews) {
		t.Helper()
		news, err := planner.RunDue(t.Context(), now, system)
		require.NoError(t, err)
		for _, n := range news {
			if n.CompanyID == f.company {
				mine = append(mine, n)
			}
		}
		return mine
	}
	runs := func() int64 { return f.id(`SELECT COUNT(*) FROM mrp_planning_runs WHERE company_id=$1`, f.company) }
	// As if somebody had saved it yesterday: the time of today is still to come.
	saved := func() {
		f.exec(`UPDATE mrp_planning_timetables SET last_slot=$2 WHERE company_id=$1`, f.company, at(-1, 12, 0))
	}
	const page, address = "/mrp/exceptions", "/mrp/planning-timetable"
	require.Empty(t, due(at(0, 23, 59)))
	require.Contains(t, f.page(f.c, page), "Tidak aktif / Off")

	form := url.Values{"active": {"true"}, "start": {"05:30"}}
	require.Equal(t, http.StatusForbidden, f.operator.do(http.MethodPost, address, form, nil).Code)
	f.tells(f.c, address, form, "Choose at least one day")
	form["weekday"] = []string{"7"}
	f.tells(f.c, address, form, "Choose at least one day")
	form["weekday"] = nil
	for _, day := range []int{0, 2} { // today, and the day after tomorrow
		form.Add("weekday", strconv.Itoa(int(at(day, 12, 0).Weekday())))
	}
	form.Set("start", "soon")
	f.tells(f.c, address, form, "Write a time like 08:00")
	form.Set("start", "05:30")
	form.Del("active")
	f.tells(f.c, address, form, "The timetable of planning was saved")
	saved()
	require.Empty(t, due(at(0, 23, 59)), "it is off")
	form.Set("active", "true")
	f.tells(f.c, address, form, "The timetable of planning was saved")
	saved()

	require.Empty(t, due(at(0, 5, 29)))
	// Two workers come round at the same moment.
	var both sync.WaitGroup
	found := make([][]mrp.PlanningNews, 2)
	for i := range found {
		both.Go(func() { found[i], _ = planner.RunDue(t.Context(), at(0, 5, 30), system) })
	}
	both.Wait()
	require.EqualValues(t, 1, runs())
	news := due(at(0, 5, 35))
	require.Empty(t, news, "once")
	d := newDesk(f.httpSuite, app.ReleaseProfileFull)
	d.soon()
	d.hears("boss", "planning_news: Hasil perencanaan / What planning has found | Perlu dipesan: 3, perlu dilihat: 0 / To order: 3, to look at: 0")
	d.hears("reader")
	d.hears("stranger")
	require.Equal(t, "3 0 true "+strconv.FormatInt(system, 10), f.text(`SELECT new_orders||' '||new_findings||' '||(scheduled_for=$2)||' '||created_by FROM mrp_planning_runs WHERE company_id=$1`, f.company, at(0, 5, 30)), "tables, legs and paint")
	shown := f.page(f.reader, page)
	require.Contains(t, shown, "by the timetable")
	require.NotContains(t, shown, "Save the rule")
	require.NotContains(t, shown, "Baru / New<", "there is nothing to compare it with")

	// Tomorrow is not one of its days. On the next one a sale has come, and a product that nobody can plan.
	require.Empty(t, due(at(1, 12, 0)))
	f.sells(2, 9)
	f.exec(`UPDATE mrp_product_planning_policies SET active=FALSE WHERE company_id=$1 AND product_id=$2`, f.company, f.paint)
	news = due(at(2, 9, 0)) // the worker was away at half past five
	require.Len(t, news, 1)
	require.Equal(t, at(2, 5, 30).Unix(), news[0].For.Unix())
	require.Equal(t, []int{2, 2}, []int{news[0].Orders, news[0].Findings}, "tables and legs for the second sale, and no rule for the paint of both")
	shown = f.page(f.c, page)
	require.Contains(t, shown, "2 to order, 2 to look at")
	require.Equal(t, 4, strings.Count(shown, "Baru / New<"))

	// Somebody presses the button: what has not changed is not new.
	d.soon()
	d.hears("boss", "To order: 2, to look at: 2")
	f.tells(f.c, "/mrp/planning-runs", nil, "Planning is done")
	d.soon()
	d.hears("boss")
	require.Equal(t, "0 0 false", f.text(`SELECT new_orders||' '||new_findings||' '||(scheduled_for IS NOT NULL) FROM mrp_planning_runs WHERE company_id=$1 ORDER BY id DESC LIMIT 1`, f.company))
	require.NotContains(t, f.page(f.c, page), "Baru / New<")
	require.NotContains(t, f.page(f.stranger, page), "by the timetable")

	// Saving it again does not run what has passed today.
	f.tells(f.c, address, form, "The timetable of planning was saved")
	before := runs()
	require.Empty(t, due(time.Now()))
	require.Equal(t, before, runs())
}

// TestPlanningShortlyBeforeMidnight: the worker comes round every five minutes, for the last ones of a day on the next. A
// time that failed keeps its tries, too.
func TestPlanningShortlyBeforeMidnight(t *testing.T) {
	f := newPlanner(t, "full")
	f.sells(3, 9)
	at := func(days, hour, minute int) time.Time {
		today := shared.BusinessToday()
		return time.Date(today.Year(), today.Month(), today.Day()+days, hour, minute, 0, 0, shared.BusinessLocation)
	}
	comes := func(now time.Time) error {
		_, err := mrp.NewPlanningRunService(f.pool).RunDue(t.Context(), now, f.boss)
		return err
	}
	const done = `SELECT COUNT(*)||' '||COALESCE(STRING_AGG(TO_CHAR(scheduled_for AT TIME ZONE 'Asia/Jakarta','DD HH24:MI')||' '||as_of_date,', ' ORDER BY id),'') FROM mrp_planning_runs WHERE company_id=$1`
	planned := func(days int) string {
		return at(0, 23, 58).Format("02 15:04") + " " + at(days, 0, 0).Format(time.DateOnly)
	}
	// On one day of the week only: nothing is due on the day after.
	f.tells(f.c, "/mrp/planning-timetable", url.Values{"active": {"true"}, "start": {"23:58"}, "weekday": {strconv.Itoa(int(at(0, 12, 0).Weekday()))}}, "The timetable of planning was saved")
	before := func() {
		f.exec(`UPDATE mrp_planning_timetables SET last_slot=$2,failures=0 WHERE company_id=$1`, f.company, at(-1, 0, 0))
		f.exec(`DELETE FROM mrp_exceptions WHERE company_id=$1`, f.company)
		f.exec(`DELETE FROM mrp_planning_runs WHERE company_id=$1`, f.company)
	}
	before()
	for now := at(0, 23, 45); now.Before(at(1, 0, 30)); now = now.Add(5 * time.Minute) {
		require.NoError(t, comes(now))
	}
	require.Equal(t, "1 "+planned(1), f.text(done, f.company), "for the day on which people read it")

	// It fails twice, and works at the third try.
	before()
	f.exec(`ALTER TABLE mrp_planning_runs ADD CONSTRAINT broken_` + f.suffix + ` CHECK (company_id<>` + strconv.FormatInt(f.company, 10) + `)`)
	mend := func() {
		f.exec(`ALTER TABLE mrp_planning_runs DROP CONSTRAINT IF EXISTS broken_` + f.suffix)
	}
	t.Cleanup(mend)
	require.ErrorContains(t, comes(at(1, 0, 0)), "broken")
	require.ErrorContains(t, comes(at(1, 0, 5)), "broken")
	mend()
	require.NoError(t, comes(at(1, 0, 10)))
	require.NoError(t, comes(at(1, 0, 15)))
	require.Equal(t, "1 "+planned(1), f.text(done, f.company))

	// The tries of a time that nobody could plan for are not those of the next.
	f.exec(`UPDATE mrp_planning_timetables SET weekdays='{0,1,2,3,4,5,6}' WHERE company_id=$1`, f.company)
	before()
	f.exec(`ALTER TABLE mrp_planning_runs ADD CONSTRAINT broken_` + f.suffix + ` CHECK (company_id<>` + strconv.FormatInt(f.company, 10) + `)`)
	for _, now := range []time.Time{at(1, 0, 0), at(1, 0, 5), at(2, 0, 0), at(2, 0, 5)} { // away in between
		require.ErrorContains(t, comes(now), "broken")
	}
	mend()
	require.NoError(t, comes(at(2, 0, 10)))
	require.Equal(t, "1 "+at(1, 23, 58).Format("02 15:04")+" "+at(2, 0, 0).Format(time.DateOnly), f.text(done, f.company))
	f.exec(`UPDATE mrp_planning_timetables SET weekdays=ARRAY[$2::int] WHERE company_id=$1`, f.company, int(at(0, 12, 0).Weekday()))

	// A worker that was away for days catches up once.
	before()
	require.NoError(t, comes(at(3, 9, 0)))
	require.NoError(t, comes(at(3, 9, 5)))
	require.Equal(t, "1 "+planned(3), f.text(done, f.company))
}

// TestOldPlansAreRemoved at night, but not what somebody has ordered from, nor what the page shows.
func TestOldPlansAreRemoved(t *testing.T) {
	f, g := newPlanner(t, "full"), newPlanner(t, "full")
	night := func() {
		t.Helper()
		handle := jobs.HandleProductionDecisions(slog.New(slog.DiscardHandler), mrp.NewDecisionService(f.pool, nil), mrp.NewPlanningRunService(f.pool), f.boss)
		require.NoError(t, handle(t.Context(), asynq.NewTask(jobs.TaskProductionDecisions, nil)))
	}
	plans := func(f *factory, days int) string { // so many days ago
		t.Helper()
		f.plans()
		return f.text(`UPDATE mrp_planning_runs SET created_at=NOW()-MAKE_INTERVAL(days=>$2) WHERE id=(SELECT MAX(id) FROM mrp_planning_runs WHERE company_id=$1) RETURNING id::text`, f.company, days)
	}
	left := func(f *factory) string {
		return f.text(`SELECT COALESCE(STRING_AGG(id::text,' ' ORDER BY id),'') FROM mrp_planning_runs WHERE company_id=$1`, f.company)
	}
	f.sells(3, 9)
	firmed := plans(f, 200)
	f.tells(f.c, "/mrp/planning-recommendations/"+f.text(`SELECT MIN(r.id)::text FROM mrp_planning_recommendations r WHERE r.run_id=$1::bigint AND r.product_id=$2`, firmed, f.table)+"/firm", nil, "The order was made as a draft")
	hurry, _ := f.sells(5, 0) // cannot be on time
	plans(f, 150)
	f.exec(`UPDATE sales_orders SET status='CANCELLED' WHERE id=$1`, hurry)
	plans(f, 91)
	recent, one, two := plans(f, 89), plans(f, 1), plans(f, 0)
	noted := `SELECT COUNT(*)||' '||COUNT(recommendation_id) FROM mrp_exceptions WHERE company_id=$1 AND status='RESOLVED'`
	require.Regexp(t, `^[1-9]\d* [1-9]`, f.text(noted, f.company))
	findings := f.text(`SELECT COUNT(*)::text FROM mrp_exceptions WHERE company_id=$1`, f.company)

	g.sells(3, 9)
	plans(g, 300)
	shown, compared := plans(g, 299), plans(g, 298)
	night()
	require.Equal(t, strings.Join([]string{firmed, recent, one, two}, " "), left(f))
	require.Equal(t, shown+" "+compared, left(g), "nobody has planned since")
	require.Equal(t, findings, f.text(`SELECT COUNT(*)::text FROM mrp_exceptions WHERE company_id=$1`, f.company))
	require.Regexp(t, `^[1-9]\d* 0$`, f.text(noted, f.company), "what was found stays")
	night()
	require.Equal(t, shown+" "+compared, left(g))
	require.Contains(t, g.page(g.c, "/mrp/exceptions"), "TABLE"+g.suffix)
}

// TestAPlanThatFailsDoesNotStopOthers: it is tried a few times, and the page says so.
func TestAPlanThatFailsDoesNotStopOthers(t *testing.T) {
	f, g := newPlanner(t, "full"), newPlanner(t, "full")
	quiet := slog.New(slog.DiscardHandler)
	form := url.Values{"active": {"true"}, "start": {"00:00"}, "weekday": {"0", "1", "2", "3", "4", "5", "6"}}
	for _, factory := range []*factory{f, g} {
		factory.tells(factory.c, "/mrp/planning-timetable", form, "The timetable of planning was saved")
		factory.exec(`UPDATE mrp_planning_timetables SET last_slot=NOW()-INTERVAL '30 days' WHERE company_id=$1`, factory.company)
	}
	// Something is wrong with the data of the first company.
	f.exec(`CREATE FUNCTION refuse_plans_` + f.suffix + `() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'broken'; END $$`)
	f.exec(`CREATE TRIGGER refuse_plans_` + f.suffix + ` BEFORE INSERT ON mrp_planning_runs FOR EACH ROW WHEN (NEW.company_id=` + strconv.FormatInt(f.company, 10) + `) EXECUTE FUNCTION refuse_plans_` + f.suffix + `()`)
	mend := func() { f.exec(`DROP FUNCTION IF EXISTS refuse_plans_` + f.suffix + `() CASCADE`) }
	t.Cleanup(mend)
	comes := func() error {
		return jobs.HandleProductionPlanning(quiet, mrp.NewPlanningRunService(f.pool), f.boss)(t.Context(), asynq.NewTask(jobs.TaskProductionPlanning, nil))
	}
	state := func(f *factory) string {
		return f.text(`SELECT failures||' '||(failed_at IS NOT NULL)||' '||(last_slot>NOW()-INTERVAL '2 days')||' '||(SELECT COUNT(*) FROM mrp_planning_runs r WHERE r.company_id=t.company_id) FROM mrp_planning_timetables t WHERE company_id=$1`, f.company)
	}
	require.ErrorContains(t, comes(), "broken")
	require.Equal(t, "1 true false 0", state(f))
	require.Equal(t, "0 false true 1", state(g))
	require.Contains(t, f.page(f.c, "/mrp/exceptions"), "Planning by the timetable failed")
	require.ErrorContains(t, comes(), "broken")
	require.ErrorContains(t, comes(), "broken")
	require.Equal(t, "0 true true 0", state(f), "given up for today")
	require.NoError(t, comes())

	mend()
	f.tells(f.c, "/mrp/planning-runs", nil, "Planning is done")
	require.NotContains(t, f.page(f.c, "/mrp/exceptions"), "Planning by the timetable failed")
	f.exec(`UPDATE mrp_planning_timetables SET last_slot=NOW()-INTERVAL '30 days' WHERE company_id=$1`, f.company)
	require.NoError(t, comes())
	require.Equal(t, "0 false true 2", state(f))
}
