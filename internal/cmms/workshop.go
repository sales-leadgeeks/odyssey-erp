package cmms

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
)

// Step is something to do for a work order.
type Step struct {
	ID     int64
	Title  string
	Done   bool
	DoneAt *time.Time
}

// SensorRow is a sensor with its latest reading.
type SensorRow struct {
	ID          int64
	Code, Kind  string
	Asset       string
	Status      string
	Unit        string
	Limited     bool // somebody has set a limit
	LastValue   *string
	LastAt      *time.Time
	OpenAlerts  int64
	AssetID     int64
	AssetStatus string
}

// AlertRow is an alert of a sensor that nobody has dealt with.
type AlertRow struct {
	ID          int64
	Asset       string
	Sensor      string
	SensorID    int64 // 0 without one
	Severity    string
	Description string
	At          time.Time
}

// pool is the database of the service, nil when a test gives it another store.
func (s *Service) pool() *pgxpool.Pool {
	if r, ok := s.repo.(*Repository); ok {
		return r.pool
	}
	return nil
}

func rowsOf[T any](ctx context.Context, db *pgxpool.Pool, query string, args ...any) ([]T, error) {
	rows, err := db.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[T])
}

// Steps lists what is to be done for a work order.
func (s *Service) Steps(ctx context.Context, companyID, workOrderID int64) ([]Step, error) {
	return rowsOf[Step](ctx, s.pool(), `SELECT t.id,t.title,t.completed_at IS NOT NULL,t.completed_at FROM work_order_tasks t JOIN work_orders o ON o.id=t.work_order_id WHERE o.id=$1 AND o.company_id=$2 ORDER BY t.sequence,t.id`, workOrderID, companyID)
}

// openOrder is the condition that a work order o can still be worked on.
const openOrder = `o.status NOT IN ('COMPLETED','CLOSED','CANCELLED')`

// AddStep adds something to do to an open work order.
func (s *Service) AddStep(ctx context.Context, companyID, workOrderID, actorID int64, title string) error {
	if title = strings.TrimSpace(title); title == "" {
		return errNoTitle
	}
	var id int64
	err := s.pool().QueryRow(ctx, `INSERT INTO work_order_tasks(work_order_id,sequence,title,status) SELECT o.id,COALESCE((SELECT MAX(t.sequence) FROM work_order_tasks t WHERE t.work_order_id=o.id),0)+1,$3,'PLANNED'
		FROM work_orders o WHERE o.id=$1 AND o.company_id=$2 AND `+openOrder+` RETURNING id`, workOrderID, companyID, title).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrWorkOrderNotOpen
	}
	if err != nil {
		return err
	}
	s.record(ctx, actorID, AuditEntityWorkOrder, "step_add", workOrderID, map[string]any{"step_id": id, "title": title, "company_id": companyID})
	return nil
}

// FinishStep says that a step is done, or not after all.
func (s *Service) FinishStep(ctx context.Context, companyID, workOrderID, id, actorID int64, done bool) error {
	tag, err := s.pool().Exec(ctx, `UPDATE work_order_tasks t SET completed_at=CASE WHEN $4 THEN NOW() END,status=CASE WHEN $4 THEN 'COMPLETED' ELSE 'PLANNED' END,assignee_id=CASE WHEN $4 THEN $5 ELSE t.assignee_id END,updated_at=NOW()
		FROM work_orders o WHERE t.id=$1 AND o.id=t.work_order_id AND o.id=$2 AND o.company_id=$3 AND `+openOrder, id, workOrderID, companyID, done, actorID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrWorkOrderNotOpen
	}
	s.record(ctx, actorID, AuditEntityWorkOrder, "step_done", workOrderID, map[string]any{"step_id": id, "done": done, "company_id": companyID})
	return nil
}

// stepsTemplate keeps the steps of a maintenance schedule, which every work order of it starts with. The page of a
// schedule only shows their titles: what else is known about a step of the template before, nil for none, stays with it
// as long as it is called the same.
func (s *Service) stepsTemplate(ctx context.Context, companyID int64, name string, steps []string, before *int64) (*int64, error) {
	if len(steps) == 0 {
		return nil, nil
	}
	var id int64
	err := pgx.BeginFunc(ctx, s.pool(), func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `INSERT INTO task_templates(company_id,name,category,description,estimated_hours,instructions,safety_notes)
			SELECT $1::bigint,$2::text,COALESCE(t.category,'PREVENTIVE'),t.description,COALESCE(t.estimated_hours,0),t.instructions,t.safety_notes FROM (SELECT 1) one LEFT JOIN task_templates t ON t.id=$3 AND t.company_id=$1 RETURNING id`, companyID, name, before).Scan(&id); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO task_template_steps(task_template_id,sequence,title,description,estimated_hours,instructions)
			SELECT $1,s.n,s.step,b.description,COALESCE(b.estimated_hours,0),b.instructions
			FROM (SELECT n,step,ROW_NUMBER() OVER (PARTITION BY step ORDER BY n) AS nth FROM UNNEST($2::text[]) WITH ORDINALITY x(step,n)) s
			LEFT JOIN (SELECT o.*,BTRIM(o.title) AS step,ROW_NUMBER() OVER (PARTITION BY BTRIM(o.title) ORDER BY o.sequence,o.id) AS nth FROM task_template_steps o JOIN task_templates t ON t.id=o.task_template_id WHERE t.id=$3 AND t.company_id=$4) b
				ON b.step=s.step AND b.nth=s.nth`, id, steps, before, companyID)
		return err
	})
	return &id, err
}

// Sensors lists the sensors of a company, and the alerts that nobody has dealt with.
func (s *Service) Sensors(ctx context.Context, companyID int64) ([]SensorRow, []AlertRow, error) {
	sensors, err := rowsOf[SensorRow](ctx, s.pool(), `SELECT s.id,s.sensor_code,s.sensor_type,a.code||' · '||a.name,s.status,s.unit,COALESCE(s.alarm_low,s.warning_low,s.warning_high,s.alarm_high) IS NOT NULL,TRIM_SCALE(s.last_reading_value)::text,s.last_reading_at,
			(SELECT COUNT(*) FROM cmms_predictive_alerts p WHERE p.sensor_id=s.id AND p.company_id=s.company_id AND p.resolved_at IS NULL),a.id,a.status
		FROM cmms_iot_sensors s JOIN assets a ON a.id=s.asset_id WHERE s.company_id=$1 ORDER BY s.sensor_code LIMIT 500`, companyID)
	if err != nil {
		return nil, nil, err
	}
	alerts, err := rowsOf[AlertRow](ctx, s.pool(), `SELECT p.id,a.code||' · '||a.name,COALESCE(s.sensor_code,''),COALESCE(s.id,0),p.severity,COALESCE(p.description,''),p.generated_at
		FROM cmms_predictive_alerts p JOIN assets a ON a.id=p.asset_id LEFT JOIN cmms_iot_sensors s ON s.id=p.sensor_id WHERE p.company_id=$1 AND p.resolved_at IS NULL ORDER BY p.generated_at DESC LIMIT 200`, companyID)
	return sensors, alerts, err
}

// SetSensor puts a sensor in or out of use. Readings of one that is out of use are refused.
func (s *Service) SetSensor(ctx context.Context, companyID, id, actorID int64, active bool) error {
	status := map[bool]string{true: "ACTIVE", false: "INACTIVE"}[active]
	tag, err := s.pool().Exec(ctx, `UPDATE cmms_iot_sensors SET status=$3 WHERE id=$1 AND company_id=$2`, id, companyID, status)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return errNoSensor
	}
	s.record(ctx, actorID, AuditEntityIoTSensor, "status", id, map[string]any{"status": status, "company_id": companyID})
	return nil
}

// ResolveAlert deals with an alert, with a work order for the asset if asked for. It returns the id of that,
// 0 without one.
func (s *Service) ResolveAlert(ctx context.Context, companyID, id, actorID int64, workOrder bool) (int64, error) {
	var order WorkOrder
	err := pgx.BeginFunc(ctx, s.pool(), func(tx pgx.Tx) error {
		// Before the alert, as for a reading, so that none raises another one before this one has its work order.
		if _, err := tx.Exec(ctx, `SELECT 1 FROM cmms_iot_sensors s JOIN cmms_predictive_alerts p ON p.sensor_id=s.id WHERE p.id=$1 AND p.company_id=$2 FOR UPDATE OF s`, id, companyID); err != nil {
			return err
		}
		var asset int64
		var name, description string
		// Whoever is first deals with it.
		err := tx.QueryRow(ctx, `UPDATE cmms_predictive_alerts p SET resolved_at=NOW() FROM assets a WHERE p.id=$1 AND p.company_id=$2 AND p.resolved_at IS NULL AND a.id=p.asset_id RETURNING a.id,a.name,COALESCE(p.description,'')`, id, companyID).Scan(&asset, &name, &description)
		if errors.Is(err, pgx.ErrNoRows) {
			return errAlertGone
		}
		if err != nil || !workOrder {
			return err
		}
		inside := Service{repo: &Repository{queries: sqlc.New(tx)}, now: s.now}
		order, err = inside.CreateWorkOrder(ctx, CreateWorkOrderRequest{CompanyID: companyID, Title: "Periksa " + name, Description: description, AssetID: &asset, Priority: PriorityHigh, Category: "CORRECTIVE", RequesterID: actorID, ActorID: actorID})
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE cmms_predictive_alerts SET work_order_id=$3 WHERE id=$1 AND company_id=$2`, id, companyID, order.ID)
		return err
	})
	if err != nil {
		return 0, err
	}
	meta := map[string]any{"company_id": companyID}
	if workOrder {
		meta["work_order_id"] = order.ID
		s.record(ctx, actorID, AuditEntityWorkOrder, "create", order.ID, map[string]any{"number": order.Number, "company_id": companyID, "category": order.Category})
	}
	s.record(ctx, actorID, AuditEntityPredictiveAlert, "resolve", id, meta)
	return order.ID, nil
}

// Stock is what is there of a spare part.
type Stock struct {
	PartID int64
	OnHand string
	Low    bool
}

// SparePartStock reads the stock of the spare parts that are linked to a product and a warehouse.
func (s *Service) SparePartStock(ctx context.Context, companyID int64) (map[int64]Stock, error) {
	rows, err := rowsOf[Stock](ctx, s.pool(), `SELECT p.id,TRIM_SCALE(COALESCE(b.qty,0)::numeric)::text,COALESCE(b.qty,0)<=p.reorder_point AND p.reorder_point>0
		FROM spare_parts p LEFT JOIN inventory_balances b ON b.product_id=p.product_id AND b.warehouse_id=p.warehouse_id WHERE p.company_id=$1 AND p.product_id IS NOT NULL AND p.warehouse_id IS NOT NULL`, companyID)
	if err != nil {
		return nil, fmt.Errorf("cmms: stock of spare parts: %w", err)
	}
	stock := make(map[int64]Stock, len(rows))
	for _, row := range rows {
		stock[row.PartID] = row
	}
	return stock, nil
}

// IsOpen says whether the work order can still be worked on.
func (w WorkOrder) IsOpen() bool {
	return w.Status != WorkOrderStatusCompleted && w.Status != WorkOrderStatusClosed && w.Status != WorkOrderStatusCancelled
}
