package projects

import (
	"cmp"
	"context"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

const pageSize = 50

const projectColumns = `p.id,p.manager_id,p.code,p.name,p.currency,p.status,COALESCE((SELECT COALESCE(NULLIF(u.name,''),u.email) FROM users u WHERE u.id=p.manager_id),''),
	(SELECT COUNT(*) FROM project_tasks t WHERE t.project_id=p.id AND t.status IN ('OPEN','IN_PROGRESS'))::int,
	(SELECT TRIM_SCALE(COALESCE(SUM(h.hours),0))::text FROM timesheets h WHERE h.project_id=p.id AND h.status IN ('APPROVED','LOCKED')),
	(SELECT MAX(t.ends_on) FROM project_tasks t WHERE t.project_id=p.id AND t.status<>'CANCELLED')`

// List returns one page of the projects of a company, and whether there are more.
func (s *Service) List(ctx context.Context, company int64, status, search string, page int) ([]Project, bool, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+projectColumns+` FROM projects p WHERE p.company_id=$1 AND ($2='' OR p.status=$2)
		AND ($3='' OR POSITION(LOWER($3) IN LOWER(p.code||' '||p.name))>0) ORDER BY p.created_at DESC,p.id DESC LIMIT $4 OFFSET $5`,
		company, status, strings.TrimSpace(search), pageSize+1, (page-1)*pageSize)
	if err != nil {
		return nil, false, err
	}
	list, err := pgx.CollectRows(rows, pgx.RowToStructByPos[Project])
	if len(list) > pageSize {
		return list[:pageSize], true, err
	}
	return list, false, err
}

// Get returns a project.
func (s *Service) Get(ctx context.Context, company, id int64) (Project, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+projectColumns+` FROM projects p WHERE p.company_id=$1 AND p.id=$2`, company, id)
	if err != nil {
		return Project{}, err
	}
	project, err := pgx.CollectExactlyOneRow(rows, pgx.RowToStructByPos[Project])
	return project, known(err)
}

// lockProject locks a project for a change and returns its status.
func lockProject(ctx context.Context, tx pgx.Tx, company, id int64) (status string, err error) {
	err = tx.QueryRow(ctx, `SELECT status FROM projects WHERE company_id=$1 AND id=$2 FOR UPDATE`, company, id).Scan(&status)
	return status, known(err)
}

// change does something to a project that takes changes, one at a time.
func (s *Service) change(ctx context.Context, actor Actor, id int64, do func(tx pgx.Tx) error) error {
	return known(pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		status, err := lockProject(ctx, tx, actor.CompanyID, id)
		if err != nil {
			return err
		}
		if ended(status) {
			return ErrClosed
		}
		return do(tx)
	}))
}

// Create adds a project. Its manager is a member of it.
func (s *Service) Create(ctx context.Context, actor Actor, in Project) (Project, error) {
	in.Code, in.Name, in.Currency = strings.TrimSpace(in.Code), strings.TrimSpace(in.Name), strings.ToUpper(strings.TrimSpace(in.Currency))
	if in.Status == "" {
		in.Status = StatusOpen
	}
	if in.Code == "" || in.Name == "" || len(in.Code) > 50 || len(in.Name) > 200 || in.Status != StatusOpen && in.Status != StatusDraft ||
		in.Currency != "" && (len(in.Currency) != 3 || strings.Trim(in.Currency, "ABCDEFGHIJKLMNOPQRSTUVWXYZ") != "") {
		return Project{}, ErrInvalid
	}
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if in.ManagerID != nil {
			if err := s.works(ctx, tx, actor.CompanyID, *in.ManagerID); err != nil {
				return err
			}
		}
		if err := tx.QueryRow(ctx, `INSERT INTO projects(company_id,code,name,currency,status,manager_id,created_by) SELECT c.id,$2,$3,COALESCE(NULLIF($4,''),c.base_currency),$5,$6,$7 FROM companies c WHERE c.id=$1 RETURNING id,currency`,
			actor.CompanyID, in.Code, in.Name, in.Currency, in.Status, in.ManagerID, actor.UserID).Scan(&in.ID, &in.Currency); err != nil {
			return err
		}
		if in.ManagerID != nil {
			if _, err := tx.Exec(ctx, `INSERT INTO project_members(project_id,user_id) VALUES($1,$2)`, in.ID, *in.ManagerID); err != nil {
				return err
			}
		}
		return s.record(ctx, tx, actor, "project.created", "project", in.ID, map[string]any{"code": in.Code})
	})
	return in, known(err)
}

// Update changes the name and the manager of a project.
func (s *Service) Update(ctx context.Context, actor Actor, id int64, name string, manager *int64) error {
	if name = strings.TrimSpace(name); name == "" || len(name) > 200 {
		return ErrInvalid
	}
	return s.change(ctx, actor, id, func(tx pgx.Tx) error {
		var before *int64
		if err := tx.QueryRow(ctx, `SELECT manager_id FROM projects WHERE id=$1`, id).Scan(&before); err != nil {
			return err
		}
		if manager != nil {
			// Somebody who has left stays until another is chosen.
			if before == nil || *before != *manager {
				if err := s.works(ctx, tx, actor.CompanyID, *manager); err != nil {
					return err
				}
			}
			if _, err := tx.Exec(ctx, `INSERT INTO project_members(project_id,user_id) VALUES($1,$2) ON CONFLICT DO NOTHING`, id, *manager); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE projects SET name=$2,manager_id=$3 WHERE id=$1`, id, name, manager); err != nil {
			return err
		}
		return s.record(ctx, tx, actor, "project.changed", "project", id, map[string]any{"name": name, "manager_id": manager, "manager_before": before})
	})
}

// SetStatus moves a project on. It is completed only when nothing in it is open.
func (s *Service) SetStatus(ctx context.Context, actor Actor, id int64, to, reason string) error {
	reason = strings.TrimSpace(reason)
	return known(pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		from, err := lockProject(ctx, tx, actor.CompanyID, id)
		if err != nil {
			return err
		}
		if !slices.Contains(next[from], to) {
			return ErrInvalidState
		}
		if reason == "" && (ended(from) || to == StatusCancelled) {
			return ErrReason
		}
		if ended(to) {
			var open bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM timesheets WHERE project_id=$1 AND status IN ('DRAFT','SUBMITTED'))
				OR $2 AND (EXISTS (SELECT 1 FROM project_tasks WHERE project_id=$1 AND status IN ('OPEN','IN_PROGRESS')) OR EXISTS (SELECT 1 FROM project_milestones WHERE project_id=$1 AND status='PENDING'))`, id, to == StatusCompleted).Scan(&open); err != nil {
				return err
			}
			if open {
				return ErrOpenWork
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE projects SET status=$2 WHERE id=$1`, id, to); err != nil {
			return err
		}
		return s.record(ctx, tx, actor, "project.status", "project", id, map[string]any{"from": from, "to": to, "reason": reason})
	}))
}

// TaskEntry is what a form says about a task.
type TaskEntry struct {
	Code, Name, Status     string
	Assignee               *int64
	Starts, Ends, Estimate string
	Duration               *string // none: the form did not ask, and it stays as it is
}

// SaveTask adds a task to a project, or changes one when task is not zero.
func (s *Service) SaveTask(ctx context.Context, actor Actor, project, task int64, in TaskEntry) (Task, error) {
	saved := Task{ProjectID: project, Code: strings.TrimSpace(in.Code), Name: strings.TrimSpace(in.Name), Status: in.Status, AssigneeID: in.Assignee}
	if saved.Status == "" {
		saved.Status = TaskStatuses[0]
	}
	if saved.Code == "" || saved.Name == "" || len(saved.Code) > 50 || len(saved.Name) > 300 || !slices.Contains(TaskStatuses, saved.Status) {
		return Task{}, ErrInvalid
	}
	if err := saved.takeDates(in.Starts, in.Ends, *cmp.Or(in.Duration, new(string))); err != nil {
		return Task{}, err
	}
	estimate, err := amount(in.Estimate, 2)
	if err != nil {
		return Task{}, err
	}
	err = s.change(ctx, actor, project, func(tx pgx.Tx) error {
		if in.Assignee != nil {
			var member bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM project_members WHERE project_id=$1 AND user_id=$2)`, project, *in.Assignee).Scan(&member); err != nil {
				return err
			}
			if !member {
				return ErrNotMember
			}
		}
		action := "project.task_changed"
		var row pgx.Row
		if task == 0 {
			action = "project.task_added"
			row = tx.QueryRow(ctx, `INSERT INTO project_tasks(project_id,code,name,assignee_id,starts_on,ends_on,duration_days,estimated_hours) VALUES($1,$2,$3,$4,$5,$6,$7,$8::numeric) RETURNING id`,
				project, saved.Code, saved.Name, saved.AssigneeID, saved.Starts, saved.Ends, saved.Duration, estimate)
		} else {
			row = tx.QueryRow(ctx, `UPDATE project_tasks SET code=$3,name=$4,assignee_id=$5,starts_on=$6,ends_on=$7,duration_days=CASE WHEN $10 THEN $8 ELSE duration_days END,estimated_hours=$9::numeric WHERE project_id=$1 AND id=$2 RETURNING id`,
				project, task, saved.Code, saved.Name, saved.AssigneeID, saved.Starts, saved.Ends, saved.Duration, estimate, in.Duration != nil)
		}
		if err := row.Scan(&saved.ID); err != nil {
			return err
		}
		if err := moveTask(ctx, tx, saved.ID, saved.Status); err != nil {
			return err
		}
		return s.record(ctx, tx, actor, action, "project", project, map[string]any{"task_id": saved.ID, "code": saved.Code, "status": saved.Status, "assignee_id": saved.AssigneeID, "starts": in.Starts, "ends": in.Ends, "duration": in.Duration})
	})
	return saved, err
}

// takeDates reads when a task is planned, of which the timetable calculates what is blank.
func (t *Task) takeDates(starts, ends, duration string) (err error) {
	if t.Starts, err = day(starts); err != nil {
		return err
	}
	if t.Ends, err = day(ends); err != nil {
		return err
	}
	if duration = strings.TrimSpace(duration); duration != "" {
		days, err := strconv.Atoi(duration)
		if err != nil || days < 1 || days > 2000 {
			return ErrInvalid
		}
		t.Duration = &days
	}
	switch {
	case t.Starts != nil && t.Ends != nil && t.Duration != nil:
		return ErrThree
	case t.Starts != nil && t.Ends != nil && t.Ends.Before(*t.Starts):
		return ErrDates
	}
	return nil
}

// moveTask gives a task another status, and keeps the days on which the work began and ended. One that is opened again
// has not ended, but has begun; a cancelled one keeps both. The caller holds the project.
func moveTask(ctx context.Context, tx pgx.Tx, task int64, status string) error {
	_, err := tx.Exec(ctx, `UPDATE project_tasks SET status=$2,started_on=CASE $2 WHEN 'IN_PROGRESS' THEN COALESCE(started_on,$3) ELSE started_on END,
		finished_on=CASE $2 WHEN 'DONE' THEN COALESCE(finished_on,GREATEST($3,started_on)) WHEN 'CANCELLED' THEN finished_on END WHERE id=$1 AND status<>$2`, task, status, shared.BusinessToday())
	return err
}

// Tasks lists the tasks of a project, by date.
func (s *Service) Tasks(ctx context.Context, company, project int64) ([]Task, error) {
	return tasksOf(ctx, s.pool, company, project)
}

func tasksOf(ctx context.Context, db querier, company, project int64) ([]Task, error) {
	rows, err := db.Query(ctx, `SELECT t.id,t.project_id,t.code,t.name,t.status,t.assignee_id,COALESCE((SELECT COALESCE(NULLIF(u.name,''),u.email) FROM users u WHERE u.id=t.assignee_id),''),t.starts_on,t.ends_on,COALESCE(TRIM_SCALE(t.estimated_hours)::text,''),
			(SELECT TRIM_SCALE(COALESCE(SUM(h.hours),0))::text FROM timesheets h WHERE h.task_id=t.id AND h.status IN ('APPROVED','LOCKED')),t.duration_days,t.milestone_id,t.started_on,t.finished_on
		FROM project_tasks t JOIN projects p ON p.id=t.project_id WHERE p.company_id=$1 AND p.id=$2 ORDER BY t.starts_on NULLS LAST,t.code,t.id`, company, project)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Task])
}

// Members lists who works on a project.
func (s *Service) Members(ctx context.Context, company, project int64) ([]Member, error) {
	rows, err := s.pool.Query(ctx, `SELECT u.id,COALESCE(NULLIF(u.name,''),u.email),TRIM_SCALE(m.billable_rate)::text,u.is_active AND `+worksHere+` FROM project_members m JOIN projects p ON p.id=m.project_id JOIN users u ON u.id=m.user_id
		WHERE p.company_id=$1 AND p.id=$2 ORDER BY 2,1`, company, project)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Member])
}

// SetMember adds somebody to a project, or changes their rate for hours booked later. A
// blank rate leaves that of a member as it is.
func (s *Service) SetMember(ctx context.Context, actor Actor, project, user int64, rate string) error {
	value, err := amount(rate, 6)
	if err != nil {
		return err
	}
	return s.change(ctx, actor, project, func(tx pgx.Tx) error {
		if err := s.works(ctx, tx, actor.CompanyID, user); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO project_members(project_id,user_id,billable_rate) VALUES($1,$2,COALESCE($3::numeric,0)) ON CONFLICT (project_id,user_id) DO UPDATE SET billable_rate=COALESCE($3::numeric,project_members.billable_rate)`, project, user, value); err != nil {
			return err
		}
		return s.record(ctx, tx, actor, "project.member_set", "project", project, map[string]any{"user_id": user, "rate": value})
	})
}

// RemoveMember takes somebody off a project and its unfinished tasks. Their hours stay;
// those that nobody has decided about yet have to be settled first.
func (s *Service) RemoveMember(ctx context.Context, actor Actor, project, user int64) error {
	return s.change(ctx, actor, project, func(tx pgx.Tx) error {
		var open, manager bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM timesheets WHERE project_id=$1 AND employee_id=$2 AND status IN ('DRAFT','SUBMITTED')),COALESCE((SELECT manager_id=$2 FROM projects WHERE id=$1),FALSE)`, project, user).Scan(&open, &manager); err != nil {
			return err
		}
		if manager {
			return ErrManager
		}
		if open {
			return ErrOpenWork
		}
		done, err := tx.Exec(ctx, `DELETE FROM project_members WHERE project_id=$1 AND user_id=$2`, project, user)
		if err != nil {
			return err
		}
		if done.RowsAffected() == 0 {
			return ErrNotFound
		}
		if _, err := tx.Exec(ctx, `UPDATE project_tasks SET assignee_id=NULL WHERE project_id=$1 AND assignee_id=$2 AND status IN ('OPEN','IN_PROGRESS')`, project, user); err != nil {
			return err
		}
		return s.record(ctx, tx, actor, "project.member_removed", "project", project, map[string]any{"user_id": user})
	})
}

// Milestones lists the milestones of a project.
func (s *Service) Milestones(ctx context.Context, company, project int64) ([]Milestone, error) {
	return milestonesOf(ctx, s.pool, company, project)
}

func milestonesOf(ctx context.Context, db querier, company, project int64) ([]Milestone, error) {
	rows, err := db.Query(ctx, `SELECT m.id,m.project_id,m.name,COALESCE(m.description,''),COALESCE(m.due_date::text,''),m.status FROM project_milestones m JOIN projects p ON p.id=m.project_id
		WHERE p.company_id=$1 AND p.id=$2 ORDER BY m.due_date NULLS LAST,m.id`, company, project)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Milestone])
}

// CreateMilestone adds a milestone.
func (s *Service) CreateMilestone(ctx context.Context, actor Actor, in Milestone) (Milestone, error) {
	in.Name, in.Status = strings.TrimSpace(in.Name), "PENDING"
	due, err := day(in.DueDate)
	if err != nil {
		return Milestone{}, err
	}
	if in.Name == "" || len(in.Name) > 255 {
		return Milestone{}, ErrInvalid
	}
	err = s.change(ctx, actor, in.ProjectID, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `INSERT INTO project_milestones(project_id,name,description,due_date,status) VALUES($1,$2,NULLIF($3,''),$4,$5) RETURNING id`, in.ProjectID, in.Name, in.Description, due, in.Status).Scan(&in.ID); err != nil {
			return err
		}
		return s.record(ctx, tx, actor, "project.milestone_added", "project", in.ProjectID, map[string]any{"milestone_id": in.ID, "name": in.Name})
	})
	return in, err
}

// SetMilestone completes, cancels or reopens a milestone.
func (s *Service) SetMilestone(ctx context.Context, actor Actor, project, milestone int64, status string) error {
	if !slices.Contains([]string{"PENDING", "COMPLETED", "CANCELLED"}, status) {
		return ErrInvalid
	}
	return s.change(ctx, actor, project, func(tx pgx.Tx) error {
		done, err := tx.Exec(ctx, `UPDATE project_milestones SET status=$3 WHERE project_id=$1 AND id=$2`, project, milestone, status)
		if err != nil {
			return err
		}
		if done.RowsAffected() == 0 {
			return ErrNotFound
		}
		return s.record(ctx, tx, actor, "project.milestone_changed", "project", project, map[string]any{"milestone_id": milestone, "status": status})
	})
}

// AllocateResource plans hours of an employee of the same company.
func (s *Service) AllocateResource(ctx context.Context, actor Actor, in ResourceAllocation) (ResourceAllocation, error) {
	if in.EmployeeID == 0 || in.AllocatedHours <= 0 {
		return ResourceAllocation{}, ErrInvalid
	}
	err := s.change(ctx, actor, in.ProjectID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `INSERT INTO project_resource_allocations(project_id,employee_id,allocated_hours,start_date,end_date)
			SELECT $1,e.id,$3,NULLIF($4,'')::date,NULLIF($5,'')::date FROM hr_employees e WHERE e.id=$2 AND e.company_id=$6 RETURNING id`, in.ProjectID, in.EmployeeID, in.AllocatedHours, in.StartDate, in.EndDate, actor.CompanyID).Scan(&in.ID)
	})
	return in, err
}

// SubmitExpense records a cost that an employee of the same company had.
func (s *Service) SubmitExpense(ctx context.Context, actor Actor, in ProjectExpense) (ProjectExpense, error) {
	if in.EmployeeID == 0 || in.Amount <= 0 {
		return ProjectExpense{}, ErrInvalid
	}
	in.Status = "SUBMITTED"
	err := s.change(ctx, actor, in.ProjectID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `INSERT INTO project_expenses(project_id,employee_id,amount,currency,description,receipt_url,status)
			SELECT p.id,e.id,$3,COALESCE(NULLIF($4,''),p.currency),$5,$6,$7 FROM projects p JOIN hr_employees e ON e.id=$2 AND e.company_id=p.company_id WHERE p.id=$1 RETURNING id,currency`,
			in.ProjectID, in.EmployeeID, in.Amount, in.Currency, in.Description, in.ReceiptURL, in.Status).Scan(&in.ID, &in.Currency)
	})
	return in, err
}

// Bar is a row of the schedule. The places are parts of a thousand of its whole length.
type Bar struct {
	Task
	Place, Length int
	Late          bool
}

// Mark is a day on the schedule.
type Mark struct {
	Date  string
	Name  string
	Place int
}

// Schedule is the plan of a project from its first day to its last.
type Schedule struct {
	From, Until  time.Time
	Bars         []Bar
	Unplanned    []Task
	Months, Days []Mark // the first days of months, and the milestones
	Today        int    // -1 when it is outside
}

const day24 = 24 * time.Hour

// Plan places tasks and milestones between the first and the last day.
func Plan(tasks []Task, milestones []Milestone, today time.Time) Schedule {
	plan := Schedule{Today: -1}
	include := func(date time.Time) {
		if plan.From.IsZero() || date.Before(plan.From) {
			plan.From = date
		}
		if date.After(plan.Until) {
			plan.Until = date
		}
	}
	for _, task := range tasks {
		if task.Status == "CANCELLED" {
			continue
		}
		starts, ends := task.Starts, task.Ends
		if starts == nil && ends == nil {
			plan.Unplanned = append(plan.Unplanned, task)
			continue
		}
		if starts == nil {
			starts = ends
		}
		if ends == nil {
			ends = starts
		}
		task.Starts, task.Ends = starts, ends
		include(*starts)
		include(*ends)
		plan.Bars = append(plan.Bars, Bar{Task: task, Late: task.Status != "DONE" && ends.Before(today)})
	}
	dues := map[int]time.Time{}
	for i, milestone := range milestones {
		if due, err := day(milestone.DueDate); err == nil && due != nil && milestone.Status != "CANCELLED" {
			dues[i] = *due
			include(*due)
		}
	}
	if plan.From.IsZero() {
		return plan
	}
	place := plan.frame(today)
	for i := range plan.Bars {
		bar := &plan.Bars[i]
		bar.Place = place(*bar.Starts)
		bar.Length = max(place(bar.Ends.Add(day24))-bar.Place, 4)
	}
	for i, milestone := range milestones {
		if due, ok := dues[i]; ok {
			plan.Days = append(plan.Days, Mark{Date: due.Format(time.DateOnly), Name: milestone.Name, Place: place(due)})
		}
	}
	return plan
}

// frame puts the months and today between the first and the last day of a schedule, and returns what places other days.
func (plan *Schedule) frame(today time.Time) func(time.Time) int {
	days := int(plan.Until.Sub(plan.From)/day24) + 1
	place := func(date time.Time) int { return int(date.Sub(plan.From)/day24) * 1000 / days }
	plan.Today = -1
	if !today.Before(plan.From) && !today.After(plan.Until) {
		plan.Today = place(today)
	}
	// Months, or for a long plan years and more: each is a line in every row.
	months := (plan.Until.Year()-plan.From.Year())*12 + int(plan.Until.Month()-plan.From.Month())
	step := 1
	for months/step > 60 {
		step = max(step*10, 12)
	}
	first := time.Date(plan.From.Year(), plan.From.Month()+1, 1, 0, 0, 0, 0, time.UTC)
	if step > 1 {
		first = time.Date(plan.From.Year()+1, 1, 1, 0, 0, 0, 0, time.UTC)
	}
	for mark := first; !mark.After(plan.Until); mark = mark.AddDate(0, step, 0) {
		plan.Months = append(plan.Months, Mark{Date: mark.Format(time.DateOnly), Place: place(mark)})
	}
	return place
}
