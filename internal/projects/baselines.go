package projects

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// Baseline is the timetable of a project as it was on a day. It never changes.
type Baseline struct {
	ID          int64
	Number      int
	Name        string
	CountedFrom time.Time
	Ends        time.Time
	WorkDays    []int16
	Holidays    []time.Time // from CountedFrom to Ends
	TakenBy     string
	TakenAt     time.Time
	Active      bool
}

// Activation says that a baseline became the active one, in the place of which other, and why.
type Activation struct {
	Number   int
	Replaces *int
	Reason   string
	By       string
	At       time.Time
}

// Moved is a task or a milestone in a baseline and now. Days is how many working days later it ends now, as the calendar of
// the project counts them today; nil when it is missing on one side.
type Moved struct {
	ID          int64
	Code, Name  string
	From, Until *time.Time // in the baseline
	Now         *time.Time // the end now
	Days        *int
	Critical    bool // in the baseline
	Float       *int
}

// Comparison is a baseline against the timetable now.
type Comparison struct {
	Baseline
	Days              int // by which the project ends later
	Tasks, Milestones []Moved
}

// Early is by how many working days the project ends earlier.
func (c Comparison) Early() int { return -c.Days }

// Baselines lists the baselines of a project, the newest first.
func (s *Service) Baselines(ctx context.Context, company, project int64) ([]Baseline, error) {
	rows, err := s.pool.Query(ctx, `SELECT b.id,b.number,b.name,b.counted_from,b.ends_on,b.work_days,b.holidays,COALESCE(NULLIF(u.name,''),u.email),b.taken_at,
			b.id IS NOT DISTINCT FROM (SELECT a.baseline_id FROM project_baseline_activations a WHERE a.project_id=b.project_id ORDER BY a.id DESC LIMIT 1)
		FROM project_baselines b JOIN users u ON u.id=b.taken_by WHERE b.company_id=$1 AND b.project_id=$2 ORDER BY b.number DESC`, company, project)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Baseline])
}

// Activations lists which baselines were active, the last first.
func (s *Service) Activations(ctx context.Context, company, project int64) ([]Activation, error) {
	rows, err := s.pool.Query(ctx, `SELECT b.number,r.number,a.reason,COALESCE(NULLIF(u.name,''),u.email),a.activated_at FROM project_baseline_activations a JOIN project_baselines b ON b.id=a.baseline_id
			LEFT JOIN project_baselines r ON r.id=a.replaces_id JOIN users u ON u.id=a.activated_by WHERE a.company_id=$1 AND a.project_id=$2 ORDER BY a.id DESC`, company, project)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Activation])
}

// Compare holds a baseline against the timetable now.
func (s *Service) Compare(ctx context.Context, company int64, baseline Baseline, table Timetable, in Basis) (Comparison, error) {
	days := newCalendar(in.WorkDays, in.Holidays)
	all := Comparison{Baseline: baseline, Days: days.between(baseline.Ends, table.Ends)}
	tasks, milestones := map[int64]time.Time{}, map[int64]time.Time{}
	for _, task := range table.Tasks {
		tasks[task.ID] = task.Until
	}
	for _, milestone := range table.Milestones {
		if end := cmp.Or(milestone.On, milestone.Due); end != nil {
			milestones[milestone.ID] = *end
		}
	}
	read := func(ends map[int64]time.Time, query string) ([]Moved, error) {
		rows, err := s.pool.Query(ctx, query, company, baseline.ID)
		if err != nil {
			return nil, err
		}
		list, err := pgx.CollectRows(rows, pgx.RowToStructByPos[Moved])
		for i := range list {
			row := &list[i]
			if now, there := ends[row.ID]; there {
				row.Now = &now
				if row.Until != nil {
					later := days.between(*row.Until, now)
					row.Days = &later
				}
			}
		}
		return list, err
	}
	var err error
	if all.Tasks, err = read(tasks, `SELECT task_id,code,name,starts_on,ends_on,NULL::date,NULL::int,critical,float_days FROM project_baseline_tasks WHERE company_id=$1 AND baseline_id=$2 ORDER BY starts_on,ends_on,code`); err != nil {
		return all, err
	}
	all.Milestones, err = read(milestones, `SELECT milestone_id,'',name,NULL::date,COALESCE(expected_on,due_on),NULL::date,NULL::int,FALSE,NULL::int FROM project_baseline_milestones WHERE company_id=$1 AND baseline_id=$2 ORDER BY 5 NULLS LAST,name`)
	for _, task := range table.Tasks { // planned since
		if !slices.ContainsFunc(all.Tasks, func(was Moved) bool { return was.ID == task.ID }) {
			all.Tasks = append(all.Tasks, Moved{ID: task.ID, Code: task.Code, Name: task.Name, Now: &task.Until})
		}
	}
	return all, err
}

// TakeBaseline keeps the timetable as it is now. The first of a project is the active one from then on.
func (s *Service) TakeBaseline(ctx context.Context, actor Actor, project int64, name string) (id int64, err error) {
	if name = strings.TrimSpace(name); name == "" || len(name) > 200 {
		return 0, ErrInvalid
	}
	holidays, err := s.holidays(ctx, actor.CompanyID)
	if err != nil {
		return 0, err
	}
	err = s.change(ctx, actor, project, func(tx pgx.Tx) error {
		if err := shared.FirstTime(ctx, tx); err != nil {
			return err
		}
		in, err := basisOf(ctx, tx, actor.CompanyID, project, holidays)
		if err != nil {
			return err
		}
		table, err := Calculate(in)
		if err != nil {
			return err
		}
		if len(table.Tasks) == 0 {
			return ErrNoPlan
		}
		first := table.Tasks[0].From
		if table.From.Before(first) {
			first = table.From
		}
		off := []time.Time{}
		for _, day := range holidays {
			if !day.Before(first) && !day.After(table.Ends) {
				off = append(off, day)
			}
		}
		if err := tx.QueryRow(ctx, `INSERT INTO project_baselines(company_id,project_id,number,name,counted_from,ends_on,work_days,holidays,taken_by)
			SELECT $1,$2,COALESCE(MAX(number),0)+1,$3,$4,$5,$6,$7,$8 FROM project_baselines WHERE company_id=$1 AND project_id=$2 RETURNING id`,
			actor.CompanyID, project, name, table.From, table.Ends, in.WorkDays, off, actor.UserID).Scan(&id); err != nil {
			return err
		}
		if _, err := tx.CopyFrom(ctx, pgx.Identifier{"project_baseline_tasks"}, []string{"company_id", "project_id", "baseline_id", "task_id", "code", "name", "starts_on", "ends_on", "duration_days", "float_days", "critical"},
			pgx.CopyFromSlice(len(table.Tasks), func(i int) ([]any, error) {
				task := table.Tasks[i]
				float := &task.Float
				if task.Over {
					float = nil
				}
				return []any{actor.CompanyID, project, id, task.ID, task.Code, task.Name, task.From, task.Until, task.Days, float, task.Critical}, nil
			})); err != nil {
			return err
		}
		if _, err := tx.CopyFrom(ctx, pgx.Identifier{"project_baseline_milestones"}, []string{"company_id", "project_id", "baseline_id", "milestone_id", "name", "due_on", "expected_on"},
			pgx.CopyFromSlice(len(table.Milestones), func(i int) ([]any, error) {
				milestone := table.Milestones[i]
				return []any{actor.CompanyID, project, id, milestone.ID, milestone.Name, milestone.Due, milestone.On}, nil
			})); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO project_baseline_activations(company_id,project_id,baseline_id,activated_by) SELECT $1,$2,$3,$4 WHERE NOT EXISTS (SELECT 1 FROM project_baseline_activations WHERE company_id=$1 AND project_id=$2)`,
			actor.CompanyID, project, id, actor.UserID); err != nil {
			return err
		}
		return s.record(ctx, tx, actor, "project.baseline_taken", "project", project, map[string]any{"baseline_id": id, "name": name, "ends": table.Ends.Format(time.DateOnly)})
	})
	return id, err
}

// ActivateBaseline puts a baseline in the place of the active one, which is the one that the actor saw.
func (s *Service) ActivateBaseline(ctx context.Context, actor Actor, project, baseline, seen int64, reason string) error {
	if reason = strings.TrimSpace(reason); reason == "" {
		return ErrReason
	}
	if len(reason) > 500 {
		return ErrInvalid
	}
	return s.change(ctx, actor, project, func(tx pgx.Tx) error {
		var active int64
		if err := tx.QueryRow(ctx, `SELECT a.baseline_id FROM project_baselines b JOIN project_baseline_activations a ON a.company_id=b.company_id AND a.project_id=b.project_id WHERE b.company_id=$1 AND b.project_id=$2 AND b.id=$3 ORDER BY a.id DESC LIMIT 1`,
			actor.CompanyID, project, baseline).Scan(&active); err != nil {
			return err
		}
		switch active {
		case baseline:
			return ErrActive
		case seen:
		default:
			return shared.ErrChangedMeanwhile
		}
		if _, err := tx.Exec(ctx, `INSERT INTO project_baseline_activations(company_id,project_id,baseline_id,replaces_id,reason,activated_by) VALUES($1,$2,$3,$4,$5,$6)`,
			actor.CompanyID, project, baseline, active, reason, actor.UserID); err != nil {
			return err
		}
		return s.record(ctx, tx, actor, "project.baseline_activated", "project", project, map[string]any{"baseline_id": baseline, "replaces_id": active, "reason": reason})
	})
}
