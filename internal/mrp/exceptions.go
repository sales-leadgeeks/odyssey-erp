package mrp

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type Exception struct {
	ID, CompanyID                                                      int64
	Fingerprint, Type, Severity, Status, ResolvedAction, Comment       string
	ProductID, WarehouseID, WorkOrderID, OperationID, RecommendationID *int64
	DueDate                                                            *time.Time
	Explanation                                                        json.RawMessage
	OwnerID, ResolvedBy                                                *int64
	ResolvedAt                                                         *time.Time
}
type ExceptionService struct{ pool *pgxpool.Pool }

func NewExceptionService(pool *pgxpool.Pool) *ExceptionService { return &ExceptionService{pool: pool} }

// upsertExceptions stores what was found about a company, each fingerprint once.
func upsertExceptions(ctx context.Context, tx pgx.Tx, companyID int64, found []Exception) error {
	type row struct {
		Fingerprint      string          `json:"fingerprint"`
		Type             string          `json:"kind"`
		Severity         string          `json:"severity"`
		ProductID        *int64          `json:"product_id"`
		WarehouseID      *int64          `json:"warehouse_id"`
		WorkOrderID      *int64          `json:"work_order_id"`
		OperationID      *int64          `json:"operation_id"`
		RecommendationID *int64          `json:"recommendation_id"`
		DueDate          *time.Time      `json:"due_date"`
		Explanation      json.RawMessage `json:"explanation"`
	}
	rows := make([]row, len(found))
	for i, e := range found {
		if e.CompanyID != companyID || companyID <= 0 || e.Fingerprint == "" || e.Type == "" || e.Severity == "" {
			return ErrInvalidState
		}
		if len(e.Explanation) == 0 {
			e.Explanation = []byte("{}")
		}
		rows[i] = row{e.Fingerprint, e.Type, e.Severity, e.ProductID, e.WarehouseID, e.WorkOrderID, e.OperationID, e.RecommendationID, e.DueDate, json.RawMessage(e.Explanation)}
	}
	list, err := json.Marshal(rows)
	if err != nil {
		return err
	}
	// What somebody has dismissed stays so until it goes away; it comes back when it is found anew after that.
	_, err = tx.Exec(ctx, `INSERT INTO mrp_exceptions(company_id,fingerprint,exception_type,severity,product_id,warehouse_id,work_order_id,operation_id,recommendation_id,due_date,explanation)
		SELECT $1,x.fingerprint,x.kind,x.severity,x.product_id,x.warehouse_id,x.work_order_id,x.operation_id,x.recommendation_id,x.due_date,x.explanation
		FROM jsonb_to_recordset($2::jsonb) AS x(fingerprint text,kind text,severity text,product_id bigint,warehouse_id bigint,work_order_id bigint,operation_id bigint,recommendation_id bigint,due_date date,explanation jsonb)
		WHERE NOT EXISTS (SELECT 1 FROM mrp_exceptions d WHERE d.company_id=$1 AND d.fingerprint=x.fingerprint AND d.status='DISMISSED')
		ON CONFLICT(company_id,fingerprint) WHERE status IN ('OPEN','ASSIGNED') DO UPDATE SET severity=EXCLUDED.severity,due_date=EXCLUDED.due_date,explanation=EXCLUDED.explanation,recommendation_id=EXCLUDED.recommendation_id,updated_at=NOW()`,
		companyID, string(list))
	return err
}

// resolveOthers ends the exceptions of one kind that were not found again. What was dismissed is resolved, too, so that
// it is reported when it comes back; a supply that is left out stays so.
func resolveOthers(ctx context.Context, tx pgx.Tx, companyID int64, prefix string, still []string) error {
	_, err := tx.Exec(ctx, `UPDATE mrp_exceptions SET status='RESOLVED',resolved_action=COALESCE(resolved_action,'gone'),resolved_at=COALESCE(resolved_at,NOW()),updated_at=NOW()
		WHERE company_id=$1 AND starts_with(fingerprint,$2) AND status IN ('OPEN','ASSIGNED','DISMISSED') AND COALESCE(resolved_action,'')<>'leave_out' AND NOT EXISTS (SELECT 1 FROM unnest($3::text[]) AS found(fingerprint) WHERE found.fingerprint=mrp_exceptions.fingerprint)`, companyID, prefix, append([]string{}, still...))
	return err
}

func (s *ExceptionService) List(ctx context.Context, companyID int64, status, severity string) ([]Exception, error) {
	rows, err := s.pool.Query(ctx, `SELECT id,company_id,fingerprint,exception_type,severity,status,COALESCE(resolved_action,''),comment,product_id,warehouse_id,work_order_id,operation_id,recommendation_id,due_date::timestamptz,explanation::text,owner_id,resolved_by,resolved_at FROM mrp_exceptions WHERE company_id=$1 AND ($2='' OR status=$2) AND ($3='' OR severity=$3) ORDER BY CASE severity WHEN 'CRITICAL' THEN 1 WHEN 'HIGH' THEN 2 WHEN 'MEDIUM' THEN 3 ELSE 4 END,due_date NULLS LAST,id DESC`, companyID, status, severity)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Exception
	for rows.Next() {
		var e Exception
		var explanation string
		if err := rows.Scan(&e.ID, &e.CompanyID, &e.Fingerprint, &e.Type, &e.Severity, &e.Status, &e.ResolvedAction, &e.Comment, &e.ProductID, &e.WarehouseID, &e.WorkOrderID, &e.OperationID, &e.RecommendationID, &e.DueDate, &explanation, &e.OwnerID, &e.ResolvedBy, &e.ResolvedAt); err != nil {
			return nil, err
		}
		e.Explanation = []byte(explanation)
		out = append(out, e)
	}
	return out, rows.Err()
}

// What somebody can do about an exception. Those that are about an operation or an order are settled there, and are
// gone after the next run.
const (
	actionAssign   = "assign"
	actionDismiss  = "dismiss"
	actionFirm     = "firm"
	actionLeaveOut = "leave_out" // planning does not count the supply any more
	actionCount    = "count"     // it does again
)

// Act does something about an exception. Firming makes the order that the exception asks for.
func (s *ExceptionService) Act(ctx context.Context, companyID, actorID, id int64, action, comment string, ownerID *int64) error {
	var status, taken, fingerprint string
	var recommendation *int64
	err := s.pool.QueryRow(ctx, `SELECT status,COALESCE(resolved_action,''),fingerprint,recommendation_id FROM mrp_exceptions WHERE id=$1 AND company_id=$2`, id, companyID).Scan(&status, &taken, &fingerprint, &recommendation)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	overdue := strings.HasPrefix(fingerprint, "planning:"+ReasonOverdue+":")
	next := map[string]string{actionAssign: "ASSIGNED", actionDismiss: "DISMISSED", actionFirm: "RESOLVED", actionLeaveOut: "DISMISSED", actionCount: "OPEN"}[action]
	switch {
	case next == "":
		return refuse("Tindakan ini tidak ada di sini. Ubah jadwal, bagi, atau tutup perintah produksinya; pengecualian ini hilang pada perhitungan berikutnya. / There is no such action here. Reschedule, split or close the production order; the exception is gone after the next run.")
	case action == actionCount && taken != actionLeaveOut || action != actionCount && status != "OPEN" && status != "ASSIGNED":
		return refuse("Pengecualian ini sudah selesai / This exception is settled")
	case action == actionLeaveOut && !overdue:
		return refuse("Hanya pasokan yang terlambat datang dapat diabaikan / Only a supply that is overdue can be left out")
	case action == actionFirm:
		if recommendation == nil {
			return refuse("Pengecualian ini tidak punya rekomendasi untuk dijadikan pesanan / This exception has no recommendation to make an order of")
		}
		if _, err := NewPlanningRunService(s.pool).FirmRecommendation(ctx, companyID, actorID, *recommendation); err != nil {
			return err
		}
	}
	res, err := s.pool.Exec(ctx, `UPDATE mrp_exceptions SET status=$1,owner_id=COALESCE($2,owner_id),resolved_action=CASE WHEN $1='OPEN' THEN NULL ELSE $3 END,comment=$4,resolved_by=CASE WHEN $1 IN ('RESOLVED','DISMISSED') THEN $5::bigint END,resolved_at=CASE WHEN $1 IN ('RESOLVED','DISMISSED') THEN NOW() END,updated_at=NOW()
		WHERE id=$6 AND company_id=$7 AND status=$8 AND NOT EXISTS (SELECT 1 FROM mrp_exceptions o WHERE $1='OPEN' AND o.company_id=$7 AND o.fingerprint=$9 AND o.status IN ('OPEN','ASSIGNED'))`, next, ownerID, action, comment, actorID, id, companyID, status, fingerprint)
	if err != nil {
		return err
	}
	if res.RowsAffected() == 0 {
		return refuse("Pengecualian ini baru saja diubah orang lain / Somebody else has just changed this exception")
	}
	return nil
}

// PlanningException is what planning reports about a product. One finding has one fingerprint, whatever its quantity.
func PlanningException(companyID int64, issue PlanningIssue) Exception {
	kind := map[string]string{ReasonNoRule: "INVALID_MASTER_DATA", ReasonNoRecipe: "INVALID_MASTER_DATA", ReasonCircular: "INVALID_MASTER_DATA", ReasonNoWarehouse: "INVALID_MASTER_DATA",
		ReasonLateSupply: "LATE_SUPPLY", ReasonOverdue: "LATE_SUPPLY", ReasonNotNeeded: "EXCESS_RECOMMENDATION", ReasonLateOrder: "MATERIAL_SHORTAGE"}[issue.Reason]
	severity := map[string]string{"INVALID_MASTER_DATA": "HIGH", "LATE_SUPPLY": "HIGH", "EXCESS_RECOMMENDATION": "LOW", "MATERIAL_SHORTAGE": "HIGH"}[kind]
	if issue.Reason == ReasonNoWarehouse {
		severity = "LOW"
	}
	// What it is about, and not a day: that of a need without one of its own moves with the run, and what was dismissed
	// would come back every morning.
	about := issue.SupplyRef
	if about == "" {
		about = issue.SourceRef
	}
	if len(about) > 200 { // it is part of an index
		about = fmt.Sprintf("%x", sha256.Sum256([]byte(about)))
	}
	x, _ := json.Marshal(map[string]any{"reason": issue.Reason, "quantity": issue.Quantity, "demand_source": issue.SourceRef, "supply": issue.SupplyRef, "available_date": issue.AvailableDate, "due_date": issue.DueDate})
	e := Exception{CompanyID: companyID, Fingerprint: fmt.Sprintf("planning:%s:%d:%d:%s", issue.Reason, issue.ProductID, issue.WarehouseID, about), Type: kind, Severity: severity, ProductID: &issue.ProductID, DueDate: &issue.DueDate, Explanation: x}
	if issue.WarehouseID != 0 {
		e.WarehouseID = &issue.WarehouseID
	}
	return e
}
