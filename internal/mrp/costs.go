package mrp

import (
	"context"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/inventory"
	"github.com/odyssey-erp/odyssey-erp/internal/qms"
)

// What a production order costs besides its material: the minutes that people report, at the rate of the workplace, and
// what suppliers do at a step. Each amount is posted to work in progress in the transaction that brings it about. Finished
// goods take their part with every receipt, and what is left when the order closes is a difference. Without a rate, or
// without the accounts, nothing of this happens.

// costing says what a company books.
type costing struct{ work, suppliers, differences bool }

func (e *ProductionExecutor) costing(ctx context.Context, tx pgx.Tx, companyID int64) (c costing, err error) {
	if !e.costs || e.accounting == nil {
		return c, nil
	}
	c.work, c.suppliers, c.differences, err = e.accounting.ProductionCosts(ctx, tx, companyID)
	return c, err
}

// charge is an amount that enters work in progress, or leaves it again if it is negative.
type charge struct {
	operation           int64
	report, subcontract int64 // one of them
	quantity            float64
	amount              float64
	reverses            int64
}

func (e *ProductionExecutor) charge(ctx context.Context, tx pgx.Tx, order *WorkOrder, actorID int64, c charge) error {
	if c.amount == 0 {
		return nil
	}
	var id int64
	if err := tx.QueryRow(ctx, `INSERT INTO mrp_work_order_costs(company_id,work_order_id,operation_id,report_id,subcontract_id,quantity,amount,reverses,created_by) VALUES($1,$2,$3,NULLIF($4::bigint,0),NULLIF($5::bigint,0),NULLIF($6::numeric,0),$7,NULLIF($8::bigint,0),$9) RETURNING id`,
		order.CompanyID, order.ID, c.operation, c.report, c.subcontract, c.quantity, c.amount, c.reverses, actorID).Scan(&id); err != nil {
		return err
	}
	return e.accounting.PostWorkToWIP(ctx, tx, id, actorID, c.amount, c.subcontract != 0)
}

// workFor is the part of the work so far that goods take which are received now, besides a material cost. A step that has
// reported more good pieces than were received has worked for later ones, too; one that has reported minutes only has
// worked for the whole order. The last piece takes the rest, so that nothing is left of an order that made all of them.
// Minutes that were taken back after goods had taken them come off the next goods, as far as those cost anything.
func (e *ProductionExecutor) workFor(ctx context.Context, tx pgx.Tx, order *WorkOrder, quantity, materialCost float64) (float64, error) {
	if !e.costs {
		return 0, nil
	}
	received := fromUnits(units(order.CompletedQty) + units(quantity))
	last := units(received) == units(order.PlannedQty)
	var part float64
	err := tx.QueryRow(ctx, `WITH steps AS (SELECT s.id,COALESCE(s.routing_operation_id,-s.id) AS step,s.good_quantity FROM mrp_work_order_operations s WHERE s.work_order_id=$1),
			work AS (SELECT s.step,SUM(s.good_quantity) AS pieces,SUM(COALESCE((SELECT SUM(c.amount) FROM mrp_work_order_costs c WHERE c.operation_id=s.id AND c.report_id IS NOT NULL),0)) AS cost FROM steps s GROUP BY 1),
			suppliers AS (SELECT s.step,SUM(c.quantity) AS pieces,SUM(c.amount) AS cost FROM mrp_work_order_costs c JOIN steps s ON s.id=c.operation_id WHERE c.subcontract_id IS NOT NULL GROUP BY 1)
		SELECT (GREATEST(ROUND(COALESCE(SUM(CASE WHEN $4 THEN cost ELSE cost*$2::numeric/GREATEST(COALESCE(NULLIF(pieces,0),$3::numeric),$2::numeric) END),0),2)-COALESCE((SELECT SUM(work_cost) FROM mrp_production_events WHERE work_order_id=$1),0),-TRUNC($5::numeric,2)))::float8
		FROM (SELECT * FROM work UNION ALL SELECT * FROM suppliers) x`, order.ID, received, order.PlannedQty, last, materialCost).Scan(&part)
	return part, err
}

// inCents adds to the rounding of an order what the journal of an amount leaves in work in progress beyond it. sign is
// 1 for what goes in, and -1 for what comes out.
func (e *ProductionExecutor) inCents(ctx context.Context, tx pgx.Tx, companyID, orderID int64, sign int, amounts ...float64) error {
	if !e.costs || e.accounting == nil {
		return nil
	}
	var more fx.Decimal
	for _, amount := range amounts {
		more = more.Add(fx.Exact(fx.RoundFloat(amount, 2)).Sub(fx.Exact(amount)))
	}
	if sign < 0 {
		more = fx.Decimal{}.Sub(more)
	}
	_, err := tx.Exec(ctx, `INSERT INTO mrp_work_order_roundings(work_order_id,company_id,rounding) VALUES($1,$2,$3) ON CONFLICT (work_order_id) DO UPDATE SET rounding=mrp_work_order_roundings.rounding+EXCLUDED.rounding`, orderID, companyID, more.Round(6).Float64())
	return err
}

// lockRoundings makes orders of a company that close follow each other: each takes the cents that the ones before have
// left. It comes before any journal, whose locks would otherwise be taken in another order.
func (e *ProductionExecutor) lockRoundings(ctx context.Context, tx pgx.Tx, companyID int64) error {
	if !e.costs || e.accounting == nil {
		return nil
	}
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('mrp-roundings',$1))`, companyID)
	return err
}

// settle takes out of work in progress what is left there of an order that closes.
func (e *ProductionExecutor) settle(ctx context.Context, tx pgx.Tx, order *WorkOrder, actorID int64) error {
	c, err := e.costing(ctx, tx, order.CompanyID)
	if err != nil || !e.costs || e.accounting == nil {
		return err
	}
	var left, cents float64
	if err := tx.QueryRow(ctx, `INSERT INTO mrp_work_order_roundings(work_order_id,company_id,work_left,closed_at)
		SELECT $1,$2,COALESCE((SELECT SUM(amount) FROM mrp_work_order_costs WHERE work_order_id=$1),0)-COALESCE((SELECT SUM(work_cost) FROM mrp_production_events WHERE work_order_id=$1),0),NOW()
		ON CONFLICT (work_order_id) DO UPDATE SET work_left=EXCLUDED.work_left,closed_at=NOW() RETURNING work_left::float8`, order.ID, order.CompanyID).Scan(&left); err != nil {
		return err
	}
	if c.differences { // else the cents wait for an order that closes when there is an account for them
		if err := tx.QueryRow(ctx, `WITH counts AS (UPDATE mrp_count_roundings SET taken_by=$1 WHERE company_id=$2 AND taken_by IS NULL RETURNING rounding),
				orders AS (UPDATE mrp_work_order_roundings SET taken_by=$1 WHERE company_id=$2 AND closed_at IS NOT NULL AND taken_by IS NULL AND work_order_id<>$1 RETURNING rounding-settled AS rounding),
				open AS (SELECT COALESCE(SUM(rounding),0) AS cents FROM (SELECT * FROM counts UNION ALL SELECT * FROM orders) x)
			UPDATE mrp_work_order_roundings r SET rounding=r.rounding+open.cents,settled=ROUND(r.rounding+open.cents,2) FROM open WHERE r.work_order_id=$1 RETURNING r.settled::float8`, order.ID, order.CompanyID).Scan(&cents); err != nil {
			return err
		}
	}
	amount := fx.RoundFloat(left+cents, 2)
	if amount == 0 {
		return nil
	}
	return e.accounting.PostProductionVariance(ctx, tx, order.ID, actorID, amount)
}

// report writes down what somebody has reported on a step, and what it costs.
func (e *ProductionExecutor) report(ctx context.Context, tx pgx.Tx, order *WorkOrder, in OperationReportInput, workCenterID int64) error {
	c, err := e.costing(ctx, tx, order.CompanyID)
	if err != nil {
		return err
	}
	var id int64
	var rate *float64
	if err := tx.QueryRow(ctx, `INSERT INTO mrp_operation_reports(company_id,work_order_id,operation_id,setup_minutes,run_minutes,good_quantity,scrap_quantity,finished,hourly_rate,idempotency_key,reported_by)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8,CASE WHEN $9 THEN (SELECT hourly_rate FROM mrp_work_centers WHERE id=$10 AND company_id=$1) END,NULLIF($11,''),$12) RETURNING id,hourly_rate::float8`,
		order.CompanyID, order.ID, in.OperationID, in.SetupMinutes, in.RunMinutes, in.GoodQuantity, in.ScrapQuantity, in.Complete, c.work, workCenterID, strings.TrimSpace(in.IdempotencyKey), in.ActorID).Scan(&id, &rate); err != nil {
		return err
	}
	if rate == nil {
		return nil
	}
	var minutes float64 // as they are kept
	if err := tx.QueryRow(ctx, `SELECT (setup_minutes+run_minutes)::float8 FROM mrp_operation_reports WHERE id=$1 AND company_id=$2`, id, order.CompanyID).Scan(&minutes); err != nil {
		return err
	}
	return e.charge(ctx, tx, order, in.ActorID, charge{operation: in.OperationID, report: id, amount: fx.Prorate(*rate, minutes, 60, 2)})
}

// reportedBefore says that a program has sent this report before.
func reportedBefore(ctx context.Context, tx pgx.Tx, in OperationReportInput) (bool, error) {
	id, err := doneBefore(ctx, tx, strings.TrimSpace(in.IdempotencyKey), `SELECT id,(setup_minutes,run_minutes,good_quantity,scrap_quantity,finished)=(ROUND($4::numeric,2),ROUND($5::numeric,2),ROUND($6::numeric,4),ROUND($7::numeric,4),$8::boolean) FROM mrp_operation_reports WHERE idempotency_key=$1 AND operation_id=$2 AND company_id=$3`,
		in.OperationID, in.CompanyID, in.SetupMinutes, in.RunMinutes, in.GoodQuantity, in.ScrapQuantity, in.Complete)
	return id != 0, err
}

// afterStep are the steps that wait for the step $2 of the order $1, as ReportOperation finds them.
const afterStep = `op.work_order_id=$1 AND (EXISTS (SELECT 1 FROM mrp_operation_dependencies d WHERE d.operation_id=op.id AND d.predecessor_operation_id=$2)
	OR NOT EXISTS (SELECT 1 FROM mrp_operation_dependencies d WHERE d.operation_id=op.id) AND op.sequence>(SELECT sequence FROM mrp_work_order_operations WHERE id=$2 AND work_order_id=$1))`

// decidedAbout says that somebody has decided about pieces that the report t is on, or that it is what the decision wrote.
const decidedAbout = `EXISTS (SELECT 1 FROM qms_goods_decisions d JOIN qms_inspections i ON i.id=d.inspection_id AND i.company_id=d.company_id WHERE d.company_id=t.company_id AND i.operation_id=t.operation_id AND (d.report_id=t.id OR t.reported_at<=i.created_at))`

// MayDoAgain says whether pieces of a step can be made again: somebody works on the order, no later step has begun, and no
// goods were received, which counts as one.
func (e *ProductionExecutor) MayDoAgain(ctx context.Context, tx pgx.Tx, companyID, orderID, operationID int64) (may bool, err error) {
	err = tx.QueryRow(ctx, `SELECT o.status IN ('RELEASED','IN_PROGRESS') AND o.completed_qty=0 AND NOT EXISTS (SELECT 1 FROM mrp_work_order_operations op WHERE `+afterStep+` AND op.status IN ('IN_PROGRESS','COMPLETED')) FROM mrp_work_orders o WHERE o.id=$1 AND o.company_id=$3`, orderID, operationID, companyID).Scan(&may)
	return may, err
}

// TakeFromStepTx takes pieces from the good ones of a step after somebody has decided about an inspection that failed: they are
// lost, or made again, for which the step is open once more. The caller holds the order. It returns the report that says so.
func (e *ProductionExecutor) TakeFromStepTx(ctx context.Context, tx pgx.Tx, companyID, actorID, operationID int64, quantity fx.Decimal, again bool) (report int64, err error) {
	var order WorkOrder
	var enough, may bool
	if err := tx.QueryRow(ctx, `SELECT o.id,o.status,op.good_quantity-$3::text::numeric>=o.completed_qty FROM mrp_work_order_operations op JOIN mrp_work_orders o ON o.id=op.work_order_id AND o.company_id=op.company_id
		WHERE op.id=$1 AND op.company_id=$2 FOR UPDATE OF op`, operationID, companyID, quantity.String()).Scan(&order.ID, &order.Status, &enough); err != nil {
		return 0, missing(err)
	}
	if again {
		if may, err = e.MayDoAgain(ctx, tx, companyID, order.ID, operationID); err != nil {
			return 0, err
		}
	}
	switch {
	case order.Status != "RELEASED" && order.Status != "IN_PROGRESS":
		return 0, refuse("Perintah produksi ini tidak sedang dikerjakan / Nobody is working on this order")
	case !enough:
		return 0, refuse("Di langkah ini tidak ada lagi barang baik sebanyak itu / There are not so many good pieces on this step any more")
	case again && !may:
		return 0, refuse("Langkah sesudahnya sudah dikerjakan, jadi langkah ini tidak dapat diulang / The step after it has been worked on, so this one cannot be done again")
	}
	if err := tx.QueryRow(ctx, `INSERT INTO mrp_operation_reports(company_id,work_order_id,operation_id,setup_minutes,run_minutes,good_quantity,scrap_quantity,finished,reported_by)
		VALUES($1,$2,$3,0,0,-$4::text::numeric,CASE WHEN $5 THEN 0 ELSE $4::text::numeric END,FALSE,$6) RETURNING id`, companyID, order.ID, operationID, quantity.String(), again, actorID).Scan(&report); err != nil {
		return 0, err
	}
	if again {
		if _, err := tx.Exec(ctx, `UPDATE mrp_work_order_operations op SET status='PENDING',updated_at=NOW() WHERE `+afterStep+` AND op.status='READY'`, order.ID, operationID); err != nil {
			return 0, err
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE mrp_work_order_operations op SET good_quantity=op.good_quantity+r.good_quantity,scrap_quantity=op.scrap_quantity+r.scrap_quantity,
			status=CASE WHEN $3 THEN 'IN_PROGRESS' ELSE op.status END,completed_at=CASE WHEN NOT $3 THEN op.completed_at END,updated_at=NOW() FROM mrp_operation_reports r WHERE r.id=$1 AND r.company_id=$2 AND op.id=r.operation_id`, report, companyID, again); err != nil {
		return 0, err
	}
	return report, setStatus(ctx, tx, &order, order.Status) // another version of it
}

// TakeBackReport undoes a report on a step with what it has cost. Whoever wrote it does so, or somebody who manages
// production. A step that it had finished is open again, and what waits for that step waits again.
func (e *ProductionExecutor) TakeBackReport(ctx context.Context, companyID, actorID, orderID, reportID int64, reason string, manages bool) (WorkOrder, error) {
	if reason = strings.TrimSpace(reason); reason == "" || utf8.RuneCountInString(reason) > 500 {
		return WorkOrder{}, refuse("Tulis alasannya, paling banyak 500 huruf / Write the reason, at most 500 letters")
	}
	return e.inOrder(ctx, companyID, orderID, func(tx pgx.Tx, order *WorkOrder) error {
		var step, by int64
		var finished bool
		var reversed *time.Time
		err := tx.QueryRow(ctx, `SELECT operation_id,reported_by,finished,reversed_at FROM mrp_operation_reports WHERE id=$1 AND work_order_id=$2 AND company_id=$3 FOR UPDATE`, reportID, order.ID, companyID).Scan(&step, &by, &finished, &reversed)
		switch {
		case err != nil:
			return missing(err)
		case reversed != nil:
			return refuse("Laporan ini sudah ditarik kembali / This report has been taken back already")
		case by != actorID && !manages:
			return refuse("Hanya yang melaporkan, atau pengelola produksi, yang menariknya kembali / Only whoever reported, or somebody who manages production, takes it back")
		case order.Status != "RELEASED" && order.Status != "IN_PROGRESS":
			return refuse("Perintah produksi ini tidak sedang dikerjakan / Nobody is working on this order")
		}
		// What somebody has decided about pieces of a step stays, and so does the report on them.
		var decided bool
		if err := tx.QueryRow(ctx, `SELECT `+decidedAbout+` FROM mrp_operation_reports t WHERE t.id=$1 AND t.company_id=$2`, reportID, companyID).Scan(&decided); err != nil {
			return err
		}
		if decided {
			return refuse("Sudah ada keputusan mutu atas barang dari langkah ini, jadi laporannya tidak dapat ditarik kembali / Quality has decided about pieces of this step, so the report on them cannot be taken back")
		}
		// An inspection that nobody has made yet does not keep a wrong report as it is.
		if e.quality != nil {
			if hold, why, err := e.quality.LockSteps(ctx, tx, companyID, order.ID); err != nil {
				return err
			} else if hold != 0 {
				return fmt.Errorf("%w: %w", ErrInvalidState, &inventory.QualityHoldError{HoldID: hold, Reason: why})
			}
		} else if err := e.checkWorkOrderHold(ctx, tx, companyID, order.ID); err != nil {
			return err
		}
		if finished {
			var begun bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM mrp_work_order_operations op WHERE `+afterStep+` AND op.status IN ('IN_PROGRESS','COMPLETED'))`, order.ID, step).Scan(&begun); err != nil {
				return err
			}
			if begun {
				return refuse("Langkah sesudahnya sudah dikerjakan; tarik kembali laporannya dulu / The step after it has been worked on; take its report back first")
			}
			if _, err := tx.Exec(ctx, `UPDATE mrp_work_order_operations op SET status='PENDING',updated_at=NOW() WHERE `+afterStep+` AND op.status='READY'`, order.ID, step); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE mrp_operation_reports SET reversed_by=$3,reversed_at=NOW(),reversed_reason=$4 WHERE id=$1 AND company_id=$2`, reportID, companyID, actorID, reason); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE mrp_work_order_operations op SET actual_setup_minutes=op.actual_setup_minutes-r.setup_minutes,actual_run_minutes=op.actual_run_minutes-r.run_minutes,good_quantity=op.good_quantity-r.good_quantity,scrap_quantity=op.scrap_quantity-r.scrap_quantity,
				status=CASE WHEN op.status='COMPLETED' AND NOT r.finished THEN op.status WHEN left_over.any THEN 'IN_PROGRESS' ELSE 'READY' END,completed_at=CASE WHEN NOT r.finished THEN op.completed_at END,started_at=CASE WHEN left_over.any THEN op.started_at END,updated_at=NOW()
			FROM mrp_operation_reports r,LATERAL (SELECT EXISTS (SELECT 1 FROM mrp_operation_reports o WHERE o.operation_id=r.operation_id AND o.reversed_at IS NULL) AS any) left_over WHERE r.id=$1 AND r.company_id=$2 AND op.id=r.operation_id`, reportID, companyID); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT id,amount::float8 FROM mrp_work_order_costs WHERE report_id=$1 AND company_id=$2 AND reverses IS NULL`, reportID, companyID)
		if err != nil {
			return err
		}
		type cost struct {
			ID     int64
			Amount float64
		}
		costs, err := pgx.CollectRows(rows, pgx.RowToStructByPos[cost])
		if err != nil {
			return err
		}
		for _, c := range costs {
			if err := e.charge(ctx, tx, order, actorID, charge{operation: step, report: reportID, amount: -c.Amount, reverses: c.ID}); err != nil {
				return err
			}
		}
		if e.quality != nil {
			if err := e.quality.StepTakenBack(ctx, tx, qms.StepDone{By: qms.By{CompanyID: companyID, UserID: actorID}, OrderID: order.ID, OperationID: step}, finished); err != nil {
				return err
			}
		}
		return setStatus(ctx, tx, order, order.Status) // another version of it
	})
}
