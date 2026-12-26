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
	// As if somebody had saved it long ago: the time of today is still to come.
	saved := func() {
		f.exec(`UPDATE mrp_planning_timetables SET last_slot=NOW()-INTERVAL '30 days' WHERE company_id=$1`, f.company)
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
	f.tells(f.c, "/mrp/planning-runs", nil, "Planning is done")
	require.Equal(t, "0 0 false", f.text(`SELECT new_orders||' '||new_findings||' '||(scheduled_for IS NOT NULL) FROM mrp_planning_runs WHERE company_id=$1 ORDER BY id DESC LIMIT 1`, f.company))
	require.NotContains(t, f.page(f.c, page), "Baru / New<")
	require.NotContains(t, f.page(f.stranger, page), "by the timetable")

	// Saving it again does not run what has passed today.
	f.tells(f.c, address, form, "The timetable of planning was saved")
	before := runs()
	require.Empty(t, due(time.Now()))
	require.Equal(t, before, runs())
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
