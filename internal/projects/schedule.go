package projects

import (
	"context"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/hr/schedule"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// holidays are those of the company, which personnel keeps.
func (s *Service) holidays(ctx context.Context, company int64) ([]time.Time, error) {
	return schedule.NewService(s.pool, nil).HolidaysBetween(ctx, company, time.Date(1970, 1, 1, 0, 0, 0, 0, time.UTC), time.Date(2200, 1, 1, 0, 0, 0, 0, time.UTC))
}

// basisOf reads what the timetable of a project is calculated from, all of it in one transaction.
func basisOf(ctx context.Context, tx pgx.Tx, company, project int64, holidays []time.Time) (Basis, error) {
	in := Basis{Holidays: holidays, Today: shared.BusinessToday()}
	if err := tx.QueryRow(ctx, `SELECT work_days,plan_starts_on,created_at FROM projects WHERE company_id=$1 AND id=$2`, company, project).Scan(&in.WorkDays, &in.StartsOn, &in.Created); err != nil {
		return in, known(err)
	}
	in.Created = shared.BusinessDate(in.Created)
	var err error
	if in.Tasks, err = tasksOf(ctx, tx, company, project); err != nil {
		return in, err
	}
	if in.Milestones, err = milestonesOf(ctx, tx, company, project); err != nil {
		return in, err
	}
	in.Links, err = linksOf(ctx, tx, company, project)
	return in, err
}

func linksOf(ctx context.Context, tx pgx.Tx, company, project int64) ([]Link, error) {
	rows, err := tx.Query(ctx, `SELECT id,before_id,after_id,kind,lag_days FROM project_task_dependencies WHERE company_id=$1 AND project_id=$2 ORDER BY id`, company, project)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Link])
}

// Timetable calculates the timetable of a project as it is now, and returns it with what it comes from.
func (s *Service) Timetable(ctx context.Context, company, project int64) (table Timetable, in Basis, err error) {
	holidays, err := s.holidays(ctx, company)
	if err != nil {
		return table, in, err
	}
	err = pgx.BeginTxFunc(ctx, s.pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		in, err = basisOf(ctx, tx, company, project, holidays)
		return err
	})
	if err != nil {
		return table, in, err
	}
	table, err = Calculate(in)
	return table, in, err
}

// SetCalendar says on which days of the week a project is worked on, and from which day its plan counts. Blank is the
// first date of a task, or the day on which the project was created.
func (s *Service) SetCalendar(ctx context.Context, actor Actor, project int64, workDays []int16, startsOn string) error {
	from, err := day(startsOn)
	if err != nil {
		return err
	}
	workDays = slices.Compact(slices.Sorted(slices.Values(workDays)))
	if len(workDays) == 0 {
		return ErrWeek
	}
	return s.change(ctx, actor, project, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE projects SET work_days=$2,plan_starts_on=$3 WHERE id=$1`, project, workDays, from); err != nil {
			return err
		}
		return s.record(ctx, tx, actor, "project.calendar_changed", "project", project, map[string]any{"work_days": workDays, "starts": startsOn})
	})
}

// PlanEntry is what a form says about when a task is done.
type PlanEntry struct {
	Starts, Ends, Duration string
	Milestone              *int64
	Started, Finished      string
}

// PlanTask changes when a task is planned, the milestone that it leads to, and when it really began and ended.
func (s *Service) PlanTask(ctx context.Context, actor Actor, project, task int64, in PlanEntry) error {
	var planned Task
	if err := planned.takeDates(in.Starts, in.Ends, in.Duration); err != nil {
		return err
	}
	started, err := day(in.Started)
	if err != nil {
		return err
	}
	finished, err := day(in.Finished)
	if err != nil {
		return err
	}
	tomorrow := shared.BusinessToday().Add(day24) // it may be tomorrow where they are
	switch {
	case started != nil && started.After(tomorrow) || finished != nil && finished.After(tomorrow):
		return ErrNotYet
	case started != nil && finished != nil && finished.Before(*started):
		return ErrDates
	}
	return s.change(ctx, actor, project, func(tx pgx.Tx) error {
		var ended, milestone bool
		if err := tx.QueryRow(ctx, `SELECT status IN ('DONE','CANCELLED'),$3::bigint IS NULL OR EXISTS (SELECT 1 FROM project_milestones WHERE project_id=$1 AND id=$3) FROM project_tasks WHERE project_id=$1 AND id=$2`, project, task, in.Milestone).Scan(&ended, &milestone); err != nil {
			return err
		}
		switch {
		case !milestone:
			return ErrNotFound
		case finished != nil && !ended:
			return ErrNotYet
		}
		if _, err := tx.Exec(ctx, `UPDATE project_tasks SET starts_on=$3,ends_on=$4,duration_days=$5,milestone_id=$6,started_on=$7,finished_on=$8 WHERE project_id=$1 AND id=$2`,
			project, task, planned.Starts, planned.Ends, planned.Duration, in.Milestone, started, finished); err != nil {
			return err
		}
		return s.record(ctx, tx, actor, "project.task_planned", "project", project, map[string]any{"task_id": task, "starts": in.Starts, "ends": in.Ends, "duration": in.Duration, "milestone_id": in.Milestone, "started": in.Started, "finished": in.Finished})
	})
}

// AddLink makes a task wait for another of the same project. Whoever adds one holds the project, so that two people do not
// close a circle with a half each.
func (s *Service) AddLink(ctx context.Context, actor Actor, project int64, in Link) error {
	if in.Before == in.After {
		return ErrSelf
	}
	if !slices.Contains(Kinds, in.Kind) || in.Lag < -1000 || in.Lag > 1000 {
		return ErrInvalid
	}
	return s.change(ctx, actor, project, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT id FROM project_tasks WHERE project_id=$1`, project)
		if err != nil {
			return err
		}
		tasks, err := pgx.CollectRows(rows, pgx.RowTo[int64])
		if err != nil {
			return err
		}
		if !slices.Contains(tasks, in.Before) || !slices.Contains(tasks, in.After) {
			return ErrNotFound
		}
		links, err := linksOf(ctx, tx, actor.CompanyID, project)
		if err != nil {
			return err
		}
		if _, ok := inOrder(tasks, append(links, in)); !ok {
			return ErrCircle
		}
		added, err := tx.Exec(ctx, `INSERT INTO project_task_dependencies(company_id,project_id,before_id,after_id,kind,lag_days,created_by) VALUES($1,$2,$3,$4,$5,$6,$7) ON CONFLICT DO NOTHING`,
			actor.CompanyID, project, in.Before, in.After, in.Kind, in.Lag, actor.UserID)
		if err != nil {
			return err
		}
		if added.RowsAffected() == 0 {
			return ErrLinked
		}
		return s.record(ctx, tx, actor, "project.link_added", "project", project, map[string]any{"before_id": in.Before, "after_id": in.After, "kind": in.Kind, "lag": in.Lag})
	})
}

// RemoveLink takes away what a task waits for, and returns the task.
func (s *Service) RemoveLink(ctx context.Context, actor Actor, project, link int64) (task int64, err error) {
	err = s.change(ctx, actor, project, func(tx pgx.Tx) error {
		was := Link{ID: link}
		if err := tx.QueryRow(ctx, `DELETE FROM project_task_dependencies WHERE company_id=$1 AND project_id=$2 AND id=$3 RETURNING before_id,after_id,kind,lag_days`,
			actor.CompanyID, project, link).Scan(&was.Before, &was.After, &was.Kind, &was.Lag); err != nil {
			return err
		}
		task = was.After
		return s.record(ctx, tx, actor, "project.link_removed", "project", project, map[string]any{"before_id": was.Before, "after_id": was.After, "kind": was.Kind, "lag": was.Lag})
	})
	return task, err
}
