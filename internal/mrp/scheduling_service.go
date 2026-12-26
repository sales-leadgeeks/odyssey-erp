package mrp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// scheduledDays is how far ahead operations get a date.
const scheduledDays = 180

type SchedulingService struct{ pool *pgxpool.Pool }

func NewSchedulingService(pool *pgxpool.Pool) *SchedulingService {
	return &SchedulingService{pool: pool}
}

// Run gives every open operation of a company a date, from today or a later day on. Those that people planned by hand
// keep theirs.
func (s *SchedulingService) Run(ctx context.Context, companyID, actorID int64, asOf time.Time) ([]ScheduleException, error) {
	if s == nil || s.pool == nil || companyID <= 0 || actorID <= 0 {
		return nil, ErrInvalidSchedule
	}
	today := shared.BusinessToday()
	if asOf = planningDay(asOf); asOf.Before(today) {
		asOf = today
	}
	asOf = here(asOf)
	var issues []ScheduleException
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('mrp-scheduling',$1))`, companyID); err != nil {
			return err
		}
		capacity, err := loadCapacity(ctx, tx, companyID, asOf, scheduledDays)
		if err != nil {
			return err
		}
		operations, err := loadSchedulableOperations(ctx, tx, companyID)
		if err != nil {
			return err
		}
		var scheduled []SchedulableOperation
		if scheduled, issues, err = ScheduleFinite(asOf, capacity, operations); err != nil {
			return err
		}
		if _, err = tx.Exec(ctx, `UPDATE mrp_schedule_exceptions SET resolved_at=NOW() WHERE company_id=$1 AND resolved_at IS NULL`, companyID); err != nil {
			return err
		}
		type slot struct {
			ID    int64      `json:"id"`
			Start *time.Time `json:"start"` // none is better than the one of an earlier run
			End   *time.Time `json:"end"`
			Place int        `json:"place"`
		}
		slots := []slot{}
		for n, op := range scheduled {
			if op.Manual {
				continue
			}
			one := slot{ID: op.ID, Place: n + 1}
			if !op.Start.IsZero() {
				one.Start, one.End = &op.Start, &op.End
			}
			slots = append(slots, one)
		}
		plan, err := json.Marshal(slots)
		if err != nil {
			return err
		}
		if _, err = tx.Exec(ctx, `UPDATE mrp_work_order_operations op SET scheduled_start_at=x.start,scheduled_end_at=x."end",schedule_sequence=x.place,scheduled_by=$2,updated_at=NOW()
			FROM jsonb_to_recordset($1::jsonb) AS x(id bigint,start timestamptz,"end" timestamptz,place int) WHERE op.id=x.id AND op.company_id=$3 AND NOT op.schedule_manual AND op.status<>'COMPLETED' AND (op.scheduled_start_at,op.scheduled_end_at,op.schedule_sequence) IS DISTINCT FROM (x.start,x."end",x.place)`, string(plan), actorID, companyID); err != nil {
			return err
		}
		found, still := make([]Exception, len(issues)), make([]string, len(issues))
		ids, kinds, details := make([]int64, len(issues)), make([]string, len(issues)), make([]string, len(issues))
		byOperation := map[int64][]int{}
		for i, issue := range issues {
			ids[i], kinds[i], details[i] = issue.OperationID, issue.Type, issue.Detail
			byOperation[issue.OperationID] = append(byOperation[issue.OperationID], i)
			kind := "MISSING_CAPACITY"
			if issue.Type == scheduleLate {
				kind = "LATE_WORK_ORDER"
			}
			detail, _ := json.Marshal(map[string]string{"reason": issue.Type, "detail": issue.Detail})
			still[i] = fmt.Sprintf("schedule:%s:%d", issue.Type, issue.OperationID)
			found[i] = Exception{CompanyID: companyID, Fingerprint: still[i], Type: kind, Severity: "HIGH", OperationID: &ids[i], Explanation: detail}
		}
		if _, err = tx.Exec(ctx, `INSERT INTO mrp_schedule_exceptions(company_id,operation_id,exception_type,detail) SELECT $1,x.id,x.kind,x.detail FROM unnest($2::bigint[],$3::text[],$4::text[]) AS x(id,kind,detail)`, companyID, ids, kinds, details); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT p.id,o.id,o.product_id,o.warehouse_id,o.planned_due_date FROM mrp_work_order_operations p JOIN mrp_work_orders o ON o.id=p.work_order_id WHERE p.id=ANY($1)`, ids)
		if err != nil {
			return err
		}
		var operation int64
		var order, product, warehouse *int64
		var due *time.Time
		if _, err := pgx.ForEachRow(rows, []any{&operation, &order, &product, &warehouse, &due}, func() error {
			for _, i := range byOperation[operation] {
				found[i].WorkOrderID, found[i].ProductID, found[i].WarehouseID, found[i].DueDate = order, product, warehouse, due
			}
			return nil
		}); err != nil {
			return err
		}
		if err := upsertExceptions(ctx, tx, companyID, found); err != nil {
			return err
		}
		return resolveOthers(ctx, tx, companyID, "schedule:", still)
	})
	return issues, err
}

// here is the beginning of a date where the company is.
func here(day time.Time) time.Time {
	return time.Date(day.Year(), day.Month(), day.Day(), 0, 0, 0, 0, shared.BusinessLocation)
}

// Reschedule plans an operation by hand. Without a start it is left to the next run again.
func (s *SchedulingService) Reschedule(ctx context.Context, companyID, actorID, operationID int64, start, end time.Time) error {
	if s == nil || s.pool == nil || companyID <= 0 || actorID <= 0 || operationID <= 0 {
		return ErrInvalidSchedule
	}
	byHand := !start.IsZero()
	if byHand && !end.After(start) {
		return refuse("Akhir harus setelah awal / The end has to be after the start")
	}
	var from, to *time.Time
	if byHand {
		from, to = &start, &end
	}
	res, err := s.pool.Exec(ctx, `UPDATE mrp_work_order_operations op SET scheduled_start_at=$1,scheduled_end_at=$2,schedule_manual=$3,scheduled_by=$4,updated_at=NOW() FROM mrp_work_orders o
		WHERE op.id=$5 AND op.company_id=$6 AND op.status<>'COMPLETED' AND o.id=op.work_order_id AND o.status IN ('DRAFT','RELEASED','IN_PROGRESS')`, from, to, byHand, actorID, operationID, companyID)
	if err != nil {
		return err
	}
	if res.RowsAffected() == 0 {
		return refuse("Langkah ini sudah selesai, atau perintah produksinya sudah ditutup / This step is finished, or its order is closed")
	}
	return nil
}

// Split moves some of the minutes of an operation into another one that can be done at the same time, at the same workplace
// or at another. What came after the operation waits for both.
func (s *SchedulingService) Split(ctx context.Context, companyID, operationID, workCenterID int64, minutes float64) (int64, error) {
	if s == nil || s.pool == nil || companyID <= 0 || operationID <= 0 || minutes <= 0 {
		return 0, refuse("Isi menit yang dipindahkan / Enter the minutes to move")
	}
	var part int64
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		// The order first, as whoever reports on its operations does.
		var order int64
		err := tx.QueryRow(ctx, `SELECT o.id FROM mrp_work_orders o WHERE o.company_id=$2 AND o.id=(SELECT work_order_id FROM mrp_work_order_operations WHERE id=$1 AND company_id=$2) FOR UPDATE`, operationID, companyID).Scan(&order)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		var sequence int
		var left float64
		var status string
		if err := tx.QueryRow(ctx, `SELECT sequence,(planned_run_minutes-actual_run_minutes)::float8,status FROM mrp_work_order_operations WHERE id=$1 FOR UPDATE`, operationID).Scan(&sequence, &left, &status); err != nil {
			return err
		}
		if status == "COMPLETED" || minutes >= left {
			return refuse("Menit yang dipindahkan harus kurang dari yang masih harus dikerjakan / The minutes to move have to be fewer than those still to do")
		}
		// (work_order_id, sequence) is unique and checked row by row, so make room by moving the later operations far away
		// first and then into place.
		for _, move := range []string{
			`UPDATE mrp_work_order_operations SET sequence=sequence+1000001 WHERE work_order_id=$1 AND company_id=$3 AND sequence>$2`,
			`UPDATE mrp_work_order_operations SET sequence=sequence-1000000 WHERE work_order_id=$1 AND company_id=$3 AND sequence>$2+1000000`,
		} {
			if _, err := tx.Exec(ctx, move, order, sequence, companyID); err != nil {
				return err
			}
		}
		err = tx.QueryRow(ctx, `INSERT INTO mrp_work_order_operations(company_id,work_order_id,routing_operation_id,work_center_id,sequence,code,name,status,planned_setup_minutes,planned_run_minutes)
			SELECT o.company_id,o.work_order_id,o.routing_operation_id,c.id,o.sequence+1,o.code||'-SPLIT',o.name||' (split)',CASE o.status WHEN 'PENDING' THEN 'PENDING' ELSE 'READY' END,0,$2
			FROM mrp_work_order_operations o JOIN mrp_work_centers c ON c.id=COALESCE(NULLIF($3::bigint,0),o.work_center_id) AND c.company_id=o.company_id WHERE o.id=$1 RETURNING id`, operationID, minutes, workCenterID).Scan(&part)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO mrp_operation_dependencies(operation_id,predecessor_operation_id)
			SELECT $2,predecessor_operation_id FROM mrp_operation_dependencies WHERE operation_id=$1 UNION SELECT operation_id,$2 FROM mrp_operation_dependencies WHERE predecessor_operation_id=$1`, operationID, part); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE mrp_work_order_operations SET planned_run_minutes=planned_run_minutes-$2,updated_at=NOW() WHERE id=$1`, operationID, minutes)
		if err == nil { // what was signed about the order had other steps
			_, err = tx.Exec(ctx, `UPDATE mrp_work_orders SET updated_at=NOW() WHERE id=$1`, order)
		}
		return err
	})
	return part, err
}

// loadCapacity reads the shifts of all workplaces. One without any works its hours per day from Monday to Friday, from
// eight o'clock on. An exception replaces the hours of its day, whichever shifts it has.
func loadCapacity(ctx context.Context, tx pgx.Tx, companyID int64, start time.Time, days int) ([]Shift, error) {
	rows, err := tx.Query(ctx, `SELECT c.id,d.day,CASE WHEN x.capacity_hours IS NULL THEN COALESCE(s.capacity_hours,CASE WHEN has.shifts OR EXTRACT(ISODOW FROM d.day)>5 THEN 0 ELSE LEAST(c.capacity_hours_per_day,999) END)
				ELSE x.capacity_hours*COALESCE(s.capacity_hours/SUM(s.capacity_hours) OVER (PARTITION BY c.id,d.day),1) END::float8,
			COALESCE(EXTRACT(EPOCH FROM s.start_time),28800)::float8,COALESCE(EXTRACT(EPOCH FROM s.end_time),28800+LEAST(c.capacity_hours_per_day,16)*3600)::float8
		FROM mrp_work_centers c CROSS JOIN (SELECT $2::date+n AS day FROM generate_series(0,$3::int-1) n) d
			CROSS JOIN LATERAL (SELECT EXISTS (SELECT 1 FROM mrp_work_center_shifts WHERE work_center_id=c.id AND active) AS shifts) has
			LEFT JOIN mrp_work_center_shifts s ON s.work_center_id=c.id AND s.active AND s.weekday=EXTRACT(DOW FROM d.day)
			LEFT JOIN mrp_work_center_calendar_exceptions x ON x.work_center_id=c.id AND x.exception_date=d.day
		WHERE c.company_id=$1 AND c.active ORDER BY c.id,d.day,s.start_time`, companyID, start.Format(time.DateOnly), days)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (shift Shift, err error) {
		var opens, closes float64
		err = row.Scan(&shift.WorkCenterID, &shift.Date, &shift.Hours, &opens, &closes)
		shift.Date, shift.Opens, shift.Closes = here(shift.Date), time.Duration(opens)*time.Second, time.Duration(closes)*time.Second
		return shift, err
	})
}

func loadSchedulableOperations(ctx context.Context, tx pgx.Tx, companyID int64) ([]SchedulableOperation, error) {
	rows, err := tx.Query(ctx, `SELECT op.id,op.work_center_id,GREATEST(op.planned_setup_minutes-op.actual_setup_minutes,0)::float8+GREATEST(op.planned_run_minutes-op.actual_run_minutes,0)::float8,o.planned_due_date,op.schedule_manual,op.scheduled_start_at,op.scheduled_end_at,
			ARRAY(SELECT d.predecessor_operation_id FROM mrp_operation_dependencies d WHERE d.operation_id=op.id ORDER BY 1)
		FROM mrp_work_order_operations op JOIN mrp_work_orders o ON o.id=op.work_order_id
		WHERE op.company_id=$1 AND op.status IN ('PENDING','READY','IN_PROGRESS') AND o.status IN ('RELEASED','IN_PROGRESS') ORDER BY o.planned_due_date NULLS LAST,o.id,op.sequence`, companyID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (op SchedulableOperation, err error) {
		var minutes float64
		var due, start, end *time.Time
		err = row.Scan(&op.ID, &op.WorkCenterID, &minutes, &due, &op.Manual, &start, &end, &op.Predecessors)
		op.DurationHours = max(minutes/60, 1.0/60)
		if due != nil {
			op.Due = here(*due).AddDate(0, 0, 1)
		}
		if start != nil && end != nil {
			op.Start, op.End = start.In(shared.BusinessLocation), end.In(shared.BusinessLocation)
		} else {
			op.Manual = false
		}
		return op, err
	})
}
