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
		for n, op := range scheduled {
			if op.Manual {
				continue
			}
			var start, end *time.Time // none is better than the one of an earlier run
			if !op.Start.IsZero() {
				start, end = &op.Start, &op.End
			}
			if _, err = tx.Exec(ctx, `UPDATE mrp_work_order_operations SET scheduled_start_at=$1,scheduled_end_at=$2,schedule_sequence=$3,scheduled_by=$4,updated_at=NOW() WHERE id=$5 AND company_id=$6 AND NOT schedule_manual AND status<>'COMPLETED'`, start, end, n+1, actorID, op.ID, companyID); err != nil {
				return err
			}
		}
		var still []string
		for _, issue := range issues {
			if _, err = tx.Exec(ctx, `INSERT INTO mrp_schedule_exceptions(company_id,operation_id,exception_type,detail) VALUES($1,$2,$3,$4)`, companyID, issue.OperationID, issue.Type, issue.Detail); err != nil {
				return err
			}
			kind := "MISSING_CAPACITY"
			if issue.Type == scheduleLate {
				kind = "LATE_WORK_ORDER"
			}
			detail, _ := json.Marshal(map[string]string{"reason": issue.Type, "detail": issue.Detail})
			e := Exception{CompanyID: companyID, Fingerprint: fmt.Sprintf("schedule:%s:%d", issue.Type, issue.OperationID), Type: kind, Severity: "HIGH", OperationID: &issue.OperationID, Explanation: detail}
			if err := tx.QueryRow(ctx, `SELECT o.id,o.product_id,o.warehouse_id,o.planned_due_date FROM mrp_work_order_operations p JOIN mrp_work_orders o ON o.id=p.work_order_id WHERE p.id=$1`, issue.OperationID).Scan(&e.WorkOrderID, &e.ProductID, &e.WarehouseID, &e.DueDate); err != nil {
				return err
			}
			if err := upsertException(ctx, tx, e); err != nil {
				return err
			}
			still = append(still, e.Fingerprint)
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
			`UPDATE mrp_work_order_operations SET sequence=sequence+1000001 WHERE work_order_id=$1 AND sequence>$2`,
			`UPDATE mrp_work_order_operations SET sequence=sequence-1000000 WHERE work_order_id=$1 AND sequence>$2+1000000`,
		} {
			if _, err := tx.Exec(ctx, move, order, sequence); err != nil {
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
		return err
	})
	return part, err
}

// loadCapacity reads the hours of all workplaces. One without shifts works its hours per day from Monday to Friday, from
// eight o'clock on. An exception replaces the hours of its day.
func loadCapacity(ctx context.Context, tx pgx.Tx, companyID int64, start time.Time, days int) ([]CapacityDay, error) {
	rows, err := tx.Query(ctx, `SELECT c.id,d.day,COALESCE(x.capacity_hours,s.hours,CASE WHEN has.shifts OR EXTRACT(ISODOW FROM d.day)>5 THEN 0 ELSE LEAST(c.capacity_hours_per_day,999) END)::float8,
			COALESCE(EXTRACT(EPOCH FROM s.opens),28800)::float8,COALESCE(EXTRACT(EPOCH FROM s.closes),28800+LEAST(c.capacity_hours_per_day,16)*3600)::float8
		FROM mrp_work_centers c CROSS JOIN (SELECT $2::date+n AS day FROM generate_series(0,$3::int-1) n) d
			CROSS JOIN LATERAL (SELECT EXISTS (SELECT 1 FROM mrp_work_center_shifts WHERE work_center_id=c.id AND active) AS shifts) has
			LEFT JOIN LATERAL (SELECT SUM(capacity_hours) AS hours,MIN(start_time) AS opens,MAX(end_time) AS closes FROM mrp_work_center_shifts WHERE work_center_id=c.id AND active AND weekday=EXTRACT(DOW FROM d.day)) s ON TRUE
			LEFT JOIN mrp_work_center_calendar_exceptions x ON x.work_center_id=c.id AND x.exception_date=d.day
		WHERE c.company_id=$1 AND c.active ORDER BY c.id,d.day`, companyID, start.Format(time.DateOnly), days)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (day CapacityDay, err error) {
		var opens, closes float64
		err = row.Scan(&day.WorkCenterID, &day.Date, &day.Hours, &opens, &closes)
		day.Date, day.Opens, day.Closes = here(day.Date), time.Duration(opens)*time.Second, time.Duration(closes)*time.Second
		return day, err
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
