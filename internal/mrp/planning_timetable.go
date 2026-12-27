package mrp

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// PlanningTimetable says when the worker plans a company: on some days of the week, at a time where the business is.
type PlanningTimetable struct {
	Active   bool
	Weekdays []int // 0 is Sunday
	At       time.Time
}

// PlanningNews is what a run by the timetable has found that the run before did not know.
type PlanningNews struct {
	CompanyID, RunID int64
	For              time.Time // the time in the timetable
	Orders, Findings int
}

// planningTries is how often a run is tried for one time.
const planningTries = 3

// SaveTimetable sets when a company is planned from now on. A time that has passed today waits for its next day.
func (s *PlanningRunService) SaveTimetable(ctx context.Context, companyID, actorID int64, t PlanningTimetable) error {
	slices.Sort(t.Weekdays)
	t.Weekdays = slices.Compact(t.Weekdays)
	if len(t.Weekdays) == 0 || t.Weekdays[0] < 0 || t.Weekdays[len(t.Weekdays)-1] > 6 {
		return refuse("Pilih paling sedikit satu hari / Choose at least one day")
	}
	_, err := s.pool.Exec(ctx, `INSERT INTO mrp_planning_timetables(company_id,active,weekdays,runs_at,last_slot,updated_by) VALUES($1,$2,$3,$4::time,NOW(),$5)
		ON CONFLICT (company_id) DO UPDATE SET active=EXCLUDED.active,weekdays=EXCLUDED.weekdays,runs_at=EXCLUDED.runs_at,last_slot=NOW(),failures=0,failed_at=NULL,updated_by=EXCLUDED.updated_by,updated_at=NOW()`,
		companyID, t.Active, t.Weekdays, t.At.Format("15:04:05"), actorID)
	return err
}

// slot is the last time that a timetable had by now, on whichever day: the worker comes round every few minutes, so it may
// come for a time shortly before midnight, or for the next try, on the day after. One that was away catches up once.
func (t PlanningTimetable) slot(now time.Time) time.Time {
	now = now.In(shared.BusinessLocation)
	for days := range 8 { // the time of today may be to come, on the only day of the week
		at := time.Date(now.Year(), now.Month(), now.Day()-days, t.At.Hour(), t.At.Minute(), 0, 0, shared.BusinessLocation)
		if slices.Contains(t.Weekdays, int(at.Weekday())) && !at.After(now) {
			return at
		}
	}
	return time.Time{}
}

// RunDue plans the companies whose time has come, each time once, however many workers there are. One company that
// cannot be planned does not keep the others waiting; it is tried again when the worker comes round, a few times.
func (s *PlanningRunService) RunDue(ctx context.Context, now time.Time, systemUser int64) ([]PlanningNews, error) {
	rows, err := s.pool.Query(ctx, `SELECT company_id,weekdays,('2000-01-01'::date+runs_at)::timestamp,COALESCE(last_slot,'epoch') FROM mrp_planning_timetables WHERE active AND company_uses(company_id,'mrp') ORDER BY company_id`)
	if err != nil {
		return nil, err
	}
	type due struct {
		company int64
		slot    time.Time
	}
	var waiting []due
	var company int64
	var table PlanningTimetable
	var last time.Time
	if _, err := pgx.ForEachRow(rows, []any{&company, &table.Weekdays, &table.At, &last}, func() error {
		if at := table.slot(now); at.After(last) {
			waiting = append(waiting, due{company, at})
		}
		table.Weekdays = nil
		return nil
	}); err != nil {
		return nil, err
	}
	var news []PlanningNews
	var failed error
	for _, d := range waiting {
		run, err := s.run(ctx, d.company, systemUser, now.In(shared.BusinessLocation), d.slot)
		if errors.Is(err, errSlotTaken) {
			continue
		}
		if err == nil {
			news = append(news, PlanningNews{CompanyID: d.company, RunID: run.ID, For: d.slot, Orders: run.newOrders, Findings: run.newFindings})
			continue
		}
		failed = errors.Join(failed, err)
		const failures = `(CASE WHEN failed_for=$2 THEN failures ELSE 0 END+1)` // those for an earlier time do not count
		if _, err := s.pool.Exec(ctx, `UPDATE mrp_planning_timetables SET failed_at=NOW(),failed_for=$2,failures=CASE WHEN `+failures+`<$3 THEN `+failures+` ELSE 0 END,last_slot=CASE WHEN `+failures+`<$3 THEN last_slot ELSE $2 END WHERE company_id=$1 AND last_slot<$2`, d.company, d.slot, planningTries); err != nil {
			failed = errors.Join(failed, err)
		}
	}
	return news, failed
}

var errSlotTaken = errors.New("mrp: planned for this time already")

// takeSlot marks a time as done in the transaction that plans for it.
func takeSlot(ctx context.Context, tx pgx.Tx, companyID int64, slot time.Time) error {
	tag, err := tx.Exec(ctx, `UPDATE mrp_planning_timetables SET last_slot=$2,failures=0,failed_at=NULL WHERE company_id=$1 AND active AND last_slot<$2`, companyID, slot)
	if err == nil && tag.RowsAffected() == 0 {
		err = errSlotTaken
	}
	return err
}

// inRunBefore says that a recommendation r was in the run before that of r, for the same need and not for less. What was
// ordered since is not compared: if the need is still there, it is a new one.
const inRunBefore = `EXISTS (SELECT 1 FROM mrp_planning_recommendations b WHERE b.run_id=(SELECT MAX(x.id) FROM mrp_planning_runs x WHERE x.company_id=$1 AND x.id<r.run_id)
	AND b.status<>'FIRMED' AND b.product_id=r.product_id AND b.warehouse_id=r.warehouse_id AND b.order_type=r.order_type AND b.demand_source_ref=r.demand_source_ref AND b.quantity>=r.quantity)`

// countNews writes down how much of a run is new. Findings that are new begin in the transaction of the run.
func countNews(ctx context.Context, tx pgx.Tx, run *PlanningRun) error {
	return tx.QueryRow(ctx, `UPDATE mrp_planning_runs u SET new_orders=(SELECT COUNT(*) FROM mrp_planning_recommendations r WHERE r.run_id=u.id AND NOT `+inRunBefore+`),
			new_findings=(SELECT COUNT(*) FROM mrp_exceptions e WHERE e.company_id=$1 AND starts_with(e.fingerprint,'planning:') AND e.status='OPEN' AND e.created_at=NOW())
		WHERE u.id=$2 AND u.company_id=$1 RETURNING new_orders,new_findings`, run.CompanyID, run.ID).Scan(&run.newOrders, &run.newFindings)
}

// planningKept is for how many days runs are kept that nobody has ordered anything from.
const planningKept = 90

// RemoveOldRuns removes the runs of planning that are older, with what they have proposed and the figures that they were
// worked out from. Those stay from which something was ordered, and the last two of each company: the page shows the one
// and compares it with the other. What people have noted about a finding stays, without the way to its proposal.
func (s *PlanningRunService) RemoveOldRuns(ctx context.Context) (removed int64, err error) {
	rows, err := s.pool.Query(ctx, `SELECT DISTINCT company_id FROM mrp_planning_runs WHERE created_at<NOW()-MAKE_INTERVAL(days=>$1) ORDER BY 1`, planningKept)
	if err != nil {
		return 0, err
	}
	companies, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return 0, err
	}
	for _, company := range companies {
		for gone := int64(1); gone > 0; removed += gone {
			if err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
				if err := lockPlanning(ctx, tx, company); err != nil {
					return err
				}
				rows, err := tx.Query(ctx, `SELECT x.id FROM mrp_planning_runs x WHERE x.company_id=$1 AND x.created_at<NOW()-MAKE_INTERVAL(days=>$2)
						AND x.id<(SELECT MIN(last.id) FROM (SELECT id FROM mrp_planning_runs WHERE company_id=$1 ORDER BY id DESC LIMIT 2) last)
						AND NOT EXISTS (SELECT 1 FROM mrp_planning_recommendations r WHERE r.run_id=x.id AND (r.status='FIRMED' OR r.firmed_work_order_id IS NOT NULL OR r.firmed_pr_id IS NOT NULL
							OR EXISTS (SELECT 1 FROM mrp_work_orders o WHERE o.planning_recommendation_id=r.id) OR EXISTS (SELECT 1 FROM mrp_exceptions e WHERE e.recommendation_id=r.id AND e.status IN ('OPEN','ASSIGNED'))))
					ORDER BY x.id LIMIT 100`, company, planningKept)
				if err != nil {
					return err
				}
				runs, err := pgx.CollectRows(rows, pgx.RowTo[int64])
				if err != nil {
					return err
				}
				if _, err := tx.Exec(ctx, `UPDATE mrp_exceptions e SET recommendation_id=NULL FROM mrp_planning_recommendations r WHERE r.id=e.recommendation_id AND r.run_id=ANY($1) AND e.company_id=$2`, runs, company); err != nil {
					return err
				}
				tag, err := tx.Exec(ctx, `DELETE FROM mrp_planning_runs WHERE id=ANY($1) AND company_id=$2`, runs, company)
				gone = tag.RowsAffected()
				return err
			}); err != nil {
				return removed, err
			}
		}
	}
	return removed, nil
}
