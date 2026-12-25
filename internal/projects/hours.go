package projects

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

const sheetColumns = `h.id,h.company_id,h.project_id,h.task_id,h.employee_id,h.work_date::text,TRIM_SCALE(h.hours)::text,COALESCE(h.description,''),h.billable,TRIM_SCALE(h.billable_rate)::text,h.status,
	p.currency,COALESCE(h.base_currency,c.base_currency),COALESCE(TRIM_SCALE(h.base_amount),0)::text,COALESCE(TRIM_SCALE(h.fx_rate),0)::text,COALESCE(h.fx_rate_source,''),COALESCE(h.fx_rate_locked_at::text,''),
	p.code||' '||p.name,t.code||' '||t.name,COALESCE(NULLIF(u.name,''),u.email),COALESCE(h.decision_note,''),COALESCE((SELECT COALESCE(NULLIF(d.name,''),d.email) FROM users d WHERE d.id=h.decided_by),'')`

const sheetTables = ` FROM timesheets h JOIN projects p ON p.id=h.project_id AND p.company_id=h.company_id JOIN project_tasks t ON t.id=h.task_id JOIN companies c ON c.id=h.company_id JOIN users u ON u.id=h.employee_id `

func scanSheet(row pgx.CollectableRow) (Timesheet, error) {
	var h Timesheet
	var hours, rate, base, fxRate string
	err := row.Scan(&h.ID, &h.CompanyID, &h.ProjectID, &h.TaskID, &h.EmployeeID, &h.WorkDate, &hours, &h.Description, &h.Billable, &rate, &h.Status,
		&h.Currency, &h.BaseCurrency, &base, &fxRate, &h.FXRateSource, &h.FXRateLockedAt, &h.Project, &h.Task, &h.Person, &h.Note, &h.DecidedBy)
	h.Hours, h.BillableRate, h.BaseAmount, h.FXRate = json.Number(hours), json.Number(rate), json.Number(base), json.Number(fxRate)
	return h, err
}

type querier interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}

func sheet(ctx context.Context, db querier, company, id int64) (Timesheet, error) {
	rows, err := db.Query(ctx, `SELECT `+sheetColumns+sheetTables+`WHERE h.company_id=$1 AND h.id=$2`, company, id)
	if err != nil {
		return Timesheet{}, err
	}
	h, err := pgx.CollectExactlyOneRow(rows, scanSheet)
	return h, known(err)
}

// OwnHours lists what somebody booked last, and whether there is more.
func (s *Service) OwnHours(ctx context.Context, actor Actor, page int) ([]Timesheet, bool, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+sheetColumns+sheetTables+`WHERE h.company_id=$1 AND h.employee_id=$2 ORDER BY h.work_date DESC,h.id DESC LIMIT $3 OFFSET $4`, actor.CompanyID, actor.UserID, pageSize+1, (page-1)*pageSize)
	if err != nil {
		return nil, false, err
	}
	list, err := pgx.CollectRows(rows, scanSheet)
	if len(list) > pageSize {
		return list[:pageSize], true, err
	}
	return list, false, err
}

// decides is the condition that user $2 decides about hours h of project p: its manager,
// or, for the hours of the manager and in projects without one, whoever manages projects,
// which the parameter manages says. Nobody decides about their own.
func decides(manages string) string {
	return `(h.employee_id<>$2 AND COALESCE(p.manager_id=$2 OR ` + manages + ` AND p.manager_id=h.employee_id, ` + manages + `))`
}

// Decides reports whether somebody decides about any hours of the company.
func (s *Service) Decides(ctx context.Context, actor Actor) (bool, error) {
	if actor.Manages {
		return true, nil
	}
	var any bool
	err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM projects WHERE company_id=$1 AND manager_id=$2)`, actor.CompanyID, actor.UserID).Scan(&any)
	return any, err
}

// HoursIn lists hours of the company in a status, oldest first: those the actor decides
// about, or all of them for who manages projects. The second result says whether there
// are more.
func (s *Service) HoursIn(ctx context.Context, actor Actor, status string, all bool) ([]Timesheet, bool, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+sheetColumns+`,`+decides("$4::boolean")+sheetTables+`WHERE h.company_id=$1 AND h.status=$3 AND ($5 OR `+decides("$4::boolean")+`) ORDER BY h.work_date,h.id LIMIT 201`,
		actor.CompanyID, actor.UserID, status, actor.Manages, all && actor.Manages)
	if err != nil {
		return nil, false, err
	}
	list, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (Timesheet, error) {
		var mine bool
		h, err := scanSheet(lastColumn{row, &mine})
		h.Mine = mine
		return h, err
	})
	if len(list) > 200 {
		return list[:200], true, err
	}
	return list, false, err
}

// lastColumn scans one column more than the row is asked for.
type lastColumn struct {
	pgx.CollectableRow
	last any
}

func (r lastColumn) Scan(dest ...any) error { return r.CollectableRow.Scan(append(dest, r.last)...) }

// Choice is a task somebody can book hours on.
type Choice struct {
	Task    int64
	Project string
	Name    string
}

// Choices lists the tasks of open projects that somebody works on.
func (s *Service) Choices(ctx context.Context, actor Actor) ([]Choice, error) {
	rows, err := s.pool.Query(ctx, `SELECT t.id,p.code||' '||p.name,t.code||' '||t.name FROM project_tasks t JOIN projects p ON p.id=t.project_id JOIN project_members m ON m.project_id=p.id AND m.user_id=$2
		WHERE p.company_id=$1 AND p.status='OPEN' AND t.status<>'CANCELLED' ORDER BY p.code,t.status='DONE',t.code`, actor.CompanyID, actor.UserID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Choice])
}

// SaveHours books hours of the actor as a draft, or changes a draft or rejected entry of
// theirs when in.ID is not zero. The rate is that of the member when the hours were
// booked first, or again after they were rejected; a caller who manages projects may
// give another in in.BillableRate.
func (s *Service) SaveHours(ctx context.Context, actor Actor, in Timesheet) (Timesheet, error) {
	hours, err := amount(in.Hours.String(), 2)
	if err != nil {
		return Timesheet{}, err
	}
	rate, err := amount(in.BillableRate.String(), 6)
	if err != nil {
		return Timesheet{}, err
	}
	date, err := day(in.WorkDate)
	if err != nil {
		return Timesheet{}, err
	}
	if date == nil {
		today := shared.BusinessToday()
		date = &today
	}
	if date.After(shared.BusinessToday().Add(day24)) { // it may be tomorrow where they are
		return Timesheet{}, ErrFuture
	}
	if in.TaskID <= 0 || hours == nil || len(in.Description) > 1000 {
		return Timesheet{}, ErrInvalid
	}
	var saved Timesheet
	err = known(pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		// One entry of a person at a time, for the sum of the day.
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, fmt.Sprint("hours:", actor.UserID)); err != nil {
			return err
		}
		var project int64
		var status string
		var member, exists bool
		if err := tx.QueryRow(ctx, `SELECT p.id,p.status,m.user_id IS NOT NULL,$4::bigint=0 OR EXISTS (SELECT 1 FROM timesheets h WHERE h.id=$4 AND h.company_id=$1 AND h.employee_id=$3)
			FROM project_tasks t JOIN projects p ON p.id=t.project_id LEFT JOIN project_members m ON m.project_id=p.id AND m.user_id=$3
			WHERE p.company_id=$1 AND t.id=$2 AND t.status<>'CANCELLED' AND ($5::bigint=0 OR p.id=$5) FOR SHARE OF p`, actor.CompanyID, in.TaskID, actor.UserID, in.ID, in.ProjectID).Scan(&project, &status, &member, &exists); err != nil {
			return err
		}
		switch {
		case !exists:
			return ErrNotFound
		case !member:
			return ErrNotMember
		case status != StatusOpen:
			return ErrClosed
		}
		id := in.ID
		var row pgx.Row
		if id == 0 {
			row = tx.QueryRow(ctx, `INSERT INTO timesheets(company_id,project_id,task_id,employee_id,work_date,hours,description,billable,billable_rate,status)
				SELECT $1,$2,$3,$4,$5,$6::numeric,NULLIF($7,''),$8,COALESCE(NULLIF($9::numeric,0),m.billable_rate),'DRAFT' FROM project_members m WHERE m.project_id=$2 AND m.user_id=$4 RETURNING id`,
				actor.CompanyID, project, in.TaskID, actor.UserID, date, hours, strings.TrimSpace(in.Description), in.Billable, rate)
		} else {
			row = tx.QueryRow(ctx, `UPDATE timesheets h SET project_id=$2,task_id=$3,work_date=$5,hours=$6::numeric,description=NULLIF($7,''),billable=$8,billable_rate=COALESCE(NULLIF($9::numeric,0),CASE WHEN h.status='DRAFT' AND h.project_id=$2 THEN NULLIF(h.billable_rate,0) END,m.billable_rate),status='DRAFT'
				FROM project_members m WHERE m.project_id=$2 AND m.user_id=$4 AND h.id=$10 AND h.company_id=$1 AND h.employee_id=$4 AND h.status IN ('DRAFT','REJECTED') RETURNING h.id`,
				actor.CompanyID, project, in.TaskID, actor.UserID, date, hours, strings.TrimSpace(in.Description), in.Billable, rate, id)
		}
		if err := row.Scan(&id); err != nil {
			if in.ID != 0 && known(err) == ErrNotFound {
				return ErrInvalidState // submitted meanwhile
			}
			return err
		}
		var tooMany bool
		if err := tx.QueryRow(ctx, `SELECT SUM(hours)>24 FROM timesheets WHERE employee_id=$1 AND work_date=$2 AND status<>'REJECTED'`, actor.UserID, date).Scan(&tooMany); err != nil {
			return err
		}
		if tooMany {
			return ErrDay
		}
		if saved, err = sheet(ctx, tx, actor.CompanyID, id); err != nil {
			return err
		}
		return s.record(ctx, tx, actor, "timesheet.saved", "timesheet", id, map[string]any{"project_id": project, "hours": saved.Hours, "date": saved.WorkDate})
	}))
	return saved, err
}

// RemoveHours deletes a draft or rejected entry of the actor.
func (s *Service) RemoveHours(ctx context.Context, actor Actor, id int64) error {
	return known(pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		done, err := tx.Exec(ctx, `DELETE FROM timesheets WHERE id=$1 AND company_id=$2 AND employee_id=$3 AND status IN ('DRAFT','REJECTED')`, id, actor.CompanyID, actor.UserID)
		if err != nil {
			return err
		}
		if done.RowsAffected() == 0 {
			return ErrInvalidState
		}
		return s.record(ctx, tx, actor, "timesheet.removed", "timesheet", id, nil)
	}))
}

// steps are the changes of status of hours, by what is asked for. Rejecting also takes
// back what was approved but is not locked yet, and drafts, which nobody else could
// settle when their owner has left; both only for who saw them as such, see Move.
var steps = map[string]struct {
	from []string
	to   string
}{
	"submit":  {[]string{"DRAFT"}, "SUBMITTED"},
	"approve": {[]string{"SUBMITTED"}, "APPROVED"},
	"reject":  {[]string{"SUBMITTED", "DRAFT", "APPROVED"}, "REJECTED"},
	"lock":    {[]string{"APPROVED"}, "LOCKED"},
}

// Move takes hours one step further, all of them or none. Their owner submits them, and
// see decides for who does the rest. Approving fixes what they are worth in the currency
// of the company, at the rate of the day of work. seen is the status in which the actor
// saw the hours, blank for the first of the step: whoever rejects what was submitted does
// not take back what somebody else has approved meanwhile.
func (s *Service) Move(ctx context.Context, actor Actor, action, seen string, ids []int64, note string) ([]Timesheet, error) {
	step, ok := steps[action]
	if !ok {
		return nil, ErrInvalid
	}
	if seen == "" {
		seen = step.from[0]
	}
	if !slices.Contains(step.from, seen) {
		return nil, ErrInvalidState
	}
	note = strings.TrimSpace(note)
	ids = slices.Compact(slices.Sorted(slices.Values(ids))) // everybody locks in this order
	switch {
	case len(ids) == 0:
		return nil, ErrNothing
	case len(ids) > 500 || len(note) > 1000:
		return nil, ErrInvalid
	case action == "reject" && note == "":
		return nil, ErrReason
	}
	quotes := map[string]fx.FXQuote{}
	if action == "approve" {
		var err error
		if quotes, err = s.quotes(ctx, actor, ids); err != nil {
			return nil, err
		}
	}
	moved := make([]Timesheet, 0, len(ids))
	err := known(pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		for _, id := range ids {
			var status string
			var own, mine, member, open bool
			err := tx.QueryRow(ctx, `SELECT h.status,h.employee_id=$2,`+decides("$4::boolean")+`,EXISTS (SELECT 1 FROM project_members m WHERE m.project_id=p.id AND m.user_id=h.employee_id),p.status='OPEN'
				FROM timesheets h JOIN projects p ON p.id=h.project_id WHERE h.company_id=$1 AND h.id=$3 FOR UPDATE OF h FOR SHARE OF p`, actor.CompanyID, actor.UserID, id, actor.Manages).Scan(&status, &own, &mine, &member, &open)
			if err != nil {
				return err
			}
			switch {
			case action == "submit" && !own:
				return ErrNotFound
			case action != "submit" && own:
				return ErrOwnHours
			case action != "submit" && !mine:
				return ErrApprover
			case status != seen:
				return fmt.Errorf("%w: hours are %s", ErrInvalidState, status)
			case action == "submit" && !member:
				return ErrNotMember
			case (action == "submit" || action == "reject" && status == "APPROVED") && !open:
				return ErrClosed
			}
			if action == "submit" {
				if _, err := tx.Exec(ctx, `UPDATE timesheets SET status=$2,decided_by=NULL,decided_at=NULL,decision_note=NULL WHERE id=$1`, id, step.to); err != nil {
					return err
				}
			} else if _, err := tx.Exec(ctx, `UPDATE timesheets SET status=$2,decided_by=$3,decided_at=NOW(),decision_note=COALESCE(NULLIF($4,''),decision_note) WHERE id=$1`, id, step.to, actor.UserID, note); err != nil {
				return err
			}
			if action == "reject" {
				if _, err := tx.Exec(ctx, `UPDATE timesheets SET base_currency=NULL,base_amount=NULL,fx_rate=NULL,fx_rate_source=NULL,fx_rate_locked_at=NULL WHERE id=$1`, id); err != nil {
					return err
				}
			}
			h, err := sheet(ctx, tx, actor.CompanyID, id)
			if err != nil {
				return err
			}
			if action == "approve" {
				if err := value(ctx, tx, h, quotes); err != nil {
					return err
				}
				if h, err = sheet(ctx, tx, actor.CompanyID, id); err != nil {
					return err
				}
			}
			if err := s.record(ctx, tx, actor, "timesheet."+strings.ToLower(step.to), "timesheet", id, map[string]any{"project_id": h.ProjectID, "hours": h.Hours, "from": status, "note": note}); err != nil {
				return err
			}
			moved = append(moved, h)
		}
		return nil
	}))
	if err != nil {
		return nil, err
	}
	return moved, nil
}

func quoteKey(currency, date string) string { return currency + " " + date }

// quotes finds the rates for hours in a foreign currency that the actor decides about,
// before anything is locked.
func (s *Service) quotes(ctx context.Context, actor Actor, ids []int64) (map[string]fx.FXQuote, error) {
	rows, err := s.pool.Query(ctx, `SELECT DISTINCT c.base_currency,p.currency,h.work_date::text FROM timesheets h JOIN projects p ON p.id=h.project_id JOIN companies c ON c.id=h.company_id WHERE h.company_id=$1 AND h.id=ANY($3) AND p.currency<>c.base_currency AND `+decides("$4::boolean"), actor.CompanyID, actor.UserID, ids, actor.Manages)
	if err != nil {
		return nil, err
	}
	needed, err := pgx.CollectRows(rows, pgx.RowToStructByPos[struct{ Base, Currency, Date string }])
	if err != nil {
		return nil, err
	}
	found := map[string]fx.FXQuote{}
	for _, n := range needed {
		date, err := day(n.Date)
		if err != nil {
			return nil, err
		}
		if s.rates == nil {
			return nil, fx.ErrRateNotFound
		}
		if found[quoteKey(n.Currency, n.Date)], err = s.rates.Resolve(ctx, n.Base, n.Currency, *date); err != nil {
			return nil, err
		}
	}
	return found, nil
}

// value fixes what approved hours are worth in the currency of the company.
func value(ctx context.Context, tx pgx.Tx, h Timesheet, quotes map[string]fx.FXQuote) error {
	rate, source := "1", "INTERNAL"
	if h.Currency != h.BaseCurrency {
		quote, ok := quotes[quoteKey(h.Currency, h.WorkDate)]
		if !ok {
			return ErrInvalidState // the entry has changed meanwhile
		}
		rate, source = quote.Rate.String(), quote.Source
	}
	_, err := tx.Exec(ctx, `UPDATE timesheets SET base_currency=$2,fx_rate=$3::numeric,fx_rate_source=$4,fx_rate_locked_at=NOW(),base_amount=CASE WHEN billable THEN ROUND(hours*billable_rate*$3::numeric,6) ELSE 0 END WHERE id=$1`, h.ID, h.BaseCurrency, rate, source)
	return err
}

// Totals are the hours of a project in one status.
type Totals struct {
	Status, Hours, Amount string // Amount is in the currency of the project
}

// Summary adds up the hours of a project.
func (s *Service) Summary(ctx context.Context, company, project int64) ([]Totals, error) {
	rows, err := s.pool.Query(ctx, `SELECT status,TRIM_SCALE(SUM(hours))::text,ROUND(SUM(CASE WHEN billable THEN hours*billable_rate ELSE 0 END),2)::text FROM timesheets WHERE company_id=$1 AND project_id=$2
		GROUP BY status ORDER BY ARRAY_POSITION(ARRAY['DRAFT','SUBMITTED','REJECTED','APPROVED','LOCKED'],status)`, company, project)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Totals])
}
