package wms

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// SQLRepository works on db, which is the pool or a transaction on it.
type SQLRepository struct {
	pool *pgxpool.Pool
	db   querier
}

type querier interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

func NewRepository(pool *pgxpool.Pool) *SQLRepository { return &SQLRepository{pool: pool, db: pool} }

func (r *SQLRepository) CreateBin(ctx context.Context, bin Bin) (Bin, error) {
	if r == nil || r.pool == nil {
		return Bin{}, errors.New("wms: database is required")
	}
	var out Bin
	err := r.db.QueryRow(ctx, `
		INSERT INTO wms_bins(company_id, warehouse_id, code, name, capacity, active, created_by)
		SELECT $1,w.id,$3,$4,$5,$6,$7 FROM warehouses w JOIN branches b ON b.id=w.branch_id WHERE w.id=$2 AND b.company_id=$1
		RETURNING id, company_id, warehouse_id, code, name, capacity, active`,
		bin.CompanyID, bin.WarehouseID, bin.Code, bin.Name, bin.Capacity, bin.Active, nilIfZero(bin.CreatedBy)).Scan(
		&out.ID, &out.CompanyID, &out.WarehouseID, &out.Code, &out.Name, &out.Capacity, &out.Active)
	return out, missing(err)
}

// WithTask implements Repository.
func (r *SQLRepository) WithTask(ctx context.Context, companyID, taskID int64, do func(Repository, PickTask) error) error {
	return pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		// The delivery order comes before its tasks, as where its tasks are renewed.
		if _, err := tx.Exec(ctx, `SELECT 1 FROM delivery_orders WHERE company_id=$1 AND id=(SELECT delivery_order_id FROM wms_pick_tasks WHERE company_id=$1 AND id=$2) FOR SHARE`, companyID, taskID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `SELECT 1 FROM wms_pick_tasks WHERE company_id=$1 AND id=$2 FOR UPDATE`, companyID, taskID); err != nil {
			return err
		}
		locked := &SQLRepository{pool: r.pool, db: tx}
		task, err := locked.GetPickTask(ctx, companyID, taskID)
		if err != nil {
			return err
		}
		return do(locked, task)
	})
}

func nilIfZero(id int64) any {
	if id == 0 {
		return nil
	}
	return id
}

func (r *SQLRepository) CreateBarcode(ctx context.Context, companyID int64, barcode string, productID, binID int64) error {
	result, err := r.db.Exec(ctx, `INSERT INTO wms_barcode_aliases(company_id,barcode,product_id,bin_id) SELECT $1,$2,CASE WHEN $3::bigint IS NULL THEN NULL ELSE p.id END,CASE WHEN $4::bigint IS NULL THEN NULL ELSE b.id END FROM (SELECT 1) x LEFT JOIN products p ON p.id=$3 AND COALESCE(p.company_id,$1)=$1 LEFT JOIN wms_bins b ON b.id=$4 AND b.company_id=$1 WHERE ($3::bigint IS NULL OR p.id IS NOT NULL) AND ($4::bigint IS NULL OR b.id IS NOT NULL) ON CONFLICT (company_id,barcode) DO UPDATE SET product_id=EXCLUDED.product_id,bin_id=EXCLUDED.bin_id,product_unit_id=NULL`, companyID, barcode, nilIfZero(productID), nilIfZero(binID))
	if err != nil {
		return err
	}
	if result.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (r *SQLRepository) CreatePickTask(ctx context.Context, task PickTask) (PickTask, error) {
	var out PickTask
	err := r.withWave(ctx, task.CompanyID, task.WaveID, func(tx pgx.Tx) error {
		if task.DeliveryOrderID != nil {
			if err := takes(ctx, tx, task.CompanyID, task.WaveID, *task.DeliveryOrderID); err != nil {
				return err
			}
			// One task for a product of an order, so that both can be compared.
			var free bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM delivery_order_lines WHERE delivery_order_id=$1 AND product_id=$2) AND NOT EXISTS (SELECT 1 FROM wms_pick_tasks WHERE delivery_order_id=$1 AND product_id=$2 AND status<>'CANCELLED')`, *task.DeliveryOrderID, task.ProductID).Scan(&free); err != nil {
				return err
			}
			if !free {
				return ErrNothingToPick
			}
		}
		return tx.QueryRow(ctx, `INSERT INTO wms_pick_tasks(company_id,wave_id,delivery_order_id,product_id,requested_qty,status) SELECT $1,$2,o.id,p.id,$4,'OPEN' FROM products p LEFT JOIN delivery_orders o ON o.id=$5 AND o.company_id=$1
			WHERE p.id=$3 AND COALESCE(p.company_id,$1)=$1 AND (o.id IS NOT NULL)=($5::bigint IS NOT NULL) RETURNING id,company_id,wave_id,delivery_order_id,product_id,requested_qty,picked_qty,status`, task.CompanyID, task.WaveID, task.ProductID, task.RequestedQty, task.DeliveryOrderID).
			Scan(&out.ID, &out.CompanyID, &out.WaveID, &out.DeliveryOrderID, &out.ProductID, &out.RequestedQty, &out.PickedQty, &out.Status)
	})
	return out, missing(err)
}

// withWave locks a wave that is not over, so that nobody cancels or completes it meanwhile.
func (r *SQLRepository) withWave(ctx context.Context, companyID, waveID int64, do func(tx pgx.Tx) error) error {
	return pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		var status string
		if err := tx.QueryRow(ctx, `SELECT status FROM wms_pick_waves WHERE id=$1 AND company_id=$2 FOR UPDATE`, waveID, companyID).Scan(&status); err != nil {
			return missing(err)
		}
		if status != "DRAFT" && status != "RELEASED" {
			return ErrWaveClosed
		}
		return do(tx)
	})
}

// takes locks a delivery order and says whether a wave can take it: it is open, of the same warehouse, and in
// no other wave.
func takes(ctx context.Context, tx pgx.Tx, companyID, waveID, deliveryID int64) error {
	// In a statement of its own: the next one has to see what another wave took while this waited.
	tag, err := tx.Exec(ctx, `SELECT 1 FROM delivery_orders WHERE id=$1 AND company_id=$2 FOR NO KEY UPDATE`, deliveryID, companyID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	var fits bool
	if err := tx.QueryRow(ctx, `SELECT o.status IN ('DRAFT','CONFIRMED') AND o.warehouse_id=(SELECT w.warehouse_id FROM wms_pick_waves w WHERE w.id=$2)
			AND NOT EXISTS (SELECT 1 FROM wms_pick_tasks t WHERE t.delivery_order_id=o.id AND t.status<>'CANCELLED' AND t.wave_id<>$2) FROM delivery_orders o WHERE o.id=$1 AND o.company_id=$3`, deliveryID, waveID, companyID).Scan(&fits); err != nil {
		return err
	}
	if !fits {
		return ErrNothingToPick
	}
	return nil
}

// Again says how the tasks of a delivery order follow it when it has changed.
type Again struct {
	Renew   bool   // what was not there stays out, instead of being asked for once more
	PutBack string // what was picked beyond the order and went back, as the page has shown it
}

// PickDelivery makes the tasks of a wave those of a delivery order: one for each product. Done again it
// follows what has changed in the order. A task of which more was picked stays, unless that is put back. It
// returns how many tasks have changed.
func (r *SQLRepository) PickDelivery(ctx context.Context, companyID, waveID, deliveryID int64, again Again) (int64, error) {
	var changed int64
	err := r.withWave(ctx, companyID, waveID, func(tx pgx.Tx) error {
		if err := takes(ctx, tx, companyID, waveID, deliveryID); err != nil {
			return err
		}
		if again.PutBack != "" {
			var excess string
			if err := tx.QueryRow(ctx, `SELECT COALESCE((`+beyond+`),'')`, deliveryID, waveID, companyID).Scan(&excess); err != nil {
				return err
			}
			if strings.TrimSpace(excess) != strings.TrimSpace(again.PutBack) {
				return ErrDeliveryChanged // somebody has put back something else than is too much now
			}
		}
		do := func(query string, args ...any) error {
			tag, err := tx.Exec(ctx, query, append([]any{deliveryID, waveID, companyID}, args...)...)
			changed += tag.RowsAffected()
			return err
		}
		if err := do(`UPDATE wms_pick_tasks t SET picked_qty=COALESCE(l.quantity,0),requested_qty=COALESCE(l.quantity,t.requested_qty),status=CASE WHEN l.quantity IS NULL THEN 'CANCELLED' ELSE 'PICKED' END,updated_at=NOW()
				FROM wms_pick_tasks x LEFT JOIN (`+wanted+`) l ON l.product_id=x.product_id WHERE x.id=t.id AND $4 AND t.company_id=$3 AND t.wave_id=$2 AND t.delivery_order_id=$1 AND t.status NOT IN ('SHIPPED','CANCELLED') AND t.picked_qty>COALESCE(l.quantity,0)`, again.PutBack != ""); err != nil {
			return err
		}
		if err := do(`UPDATE wms_pick_tasks t SET requested_qty=l.quantity,status=CASE WHEN t.picked_qty=l.quantity THEN 'PICKED' WHEN t.picked_qty>0 THEN 'PICKING' ELSE 'OPEN' END,updated_at=NOW()
				FROM (` + wanted + `) l WHERE t.company_id=$3 AND t.wave_id=$2 AND t.delivery_order_id=$1 AND t.product_id=l.product_id AND t.status IN ('OPEN','PICKING','SHORT','PICKED','PACKED') AND t.requested_qty<>l.quantity AND t.picked_qty<=l.quantity`); err != nil {
			return err
		}
		if err := do(`UPDATE wms_pick_tasks t SET status='CANCELLED',updated_at=NOW() WHERE t.company_id=$3 AND t.wave_id=$2 AND t.delivery_order_id=$1 AND t.status IN ('OPEN','PICKING','SHORT') AND t.picked_qty=0
				AND NOT EXISTS (SELECT 1 FROM delivery_order_lines l WHERE l.delivery_order_id=$1 AND l.product_id=t.product_id)`); err != nil {
			return err
		}
		if err := do(`INSERT INTO wms_pick_tasks(company_id,wave_id,delivery_order_id,product_id,requested_qty,status) SELECT w.company_id,w.id,$1,l.product_id,l.quantity,'OPEN' FROM wms_pick_waves w CROSS JOIN (`+wanted+`) l
				WHERE w.id=$2 AND w.company_id=$3 AND NOT EXISTS (SELECT 1 FROM wms_pick_tasks t WHERE t.wave_id=w.id AND t.delivery_order_id=$1 AND t.product_id=l.product_id AND (t.status<>'CANCELLED' OR $4 AND t.not_found AND t.requested_qty=l.quantity)) ORDER BY l.line`, again.Renew); err != nil {
			return err
		}
		if changed > 0 {
			return nil
		}
		var more bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM wms_pick_tasks t LEFT JOIN (`+wanted+`) l ON l.product_id=t.product_id WHERE t.wave_id=$2 AND t.delivery_order_id=$1 AND t.status NOT IN ('SHIPPED','CANCELLED') AND t.picked_qty>COALESCE(l.quantity,0))`, deliveryID, waveID).Scan(&more); err != nil {
			return err
		}
		if more {
			return ErrPickedMore
		}
		return ErrNothingToPick
	})
	return changed, err
}

// beyond says what was picked for delivery order $1 in wave $2 of company $3 beyond what it asks for.
const beyond = `SELECT STRING_AGG(TRIM_SCALE(t.picked_qty-COALESCE(l.quantity,0))||' × '||p.sku,', ' ORDER BY p.sku) FROM wms_pick_tasks t JOIN products p ON p.id=t.product_id LEFT JOIN (` + wanted + `) l ON l.product_id=t.product_id
	WHERE t.company_id=$3 AND t.wave_id=$2 AND t.delivery_order_id=$1 AND t.status NOT IN ('SHIPPED','CANCELLED') AND t.picked_qty>COALESCE(l.quantity,0)`

// wanted is what delivery order $1 asks for, by product.
const wanted = `SELECT product_id,SUM(quantity_to_deliver) AS quantity,MIN(line_order) AS line FROM delivery_order_lines WHERE delivery_order_id=$1 GROUP BY product_id`

func (r *SQLRepository) ResolveBarcode(ctx context.Context, companyID int64, barcode string) (BarcodeTarget, error) {
	var target BarcodeTarget
	err := r.db.QueryRow(ctx, `SELECT product_id, bin_id, unit_id, unit, num, den, base FROM (
			SELECT 1 AS rank, COALESCE(a.product_id,0) AS product_id, COALESCE(a.bin_id,0) AS bin_id, COALESCE(x.id,0) AS unit_id, COALESCE(u.code,'') AS unit, COALESCE(x.num,1) AS num, COALESCE(x.den,1) AS den, COALESCE(b.code,'') AS base
			FROM wms_barcode_aliases a LEFT JOIN product_units x ON x.id=a.product_unit_id LEFT JOIN units u ON u.id=x.unit_id LEFT JOIN products p ON p.id=a.product_id LEFT JOIN units b ON b.id=p.unit_id WHERE a.company_id=$1 AND a.barcode=$2
			UNION ALL SELECT 2, id, 0, 0, '', 1, 1, '' FROM products WHERE UPPER(sku)=UPPER($2) AND COALESCE(company_id,$1)=$1) found ORDER BY rank, product_id LIMIT 1`, companyID, barcode).
		Scan(&target.ProductID, &target.BinID, &target.Unit.ID, &target.Unit.Name, &target.Unit.Num, &target.Unit.Den, &target.Base)
	if errors.Is(err, pgx.ErrNoRows) {
		return BarcodeTarget{}, ErrNotFound
	}
	return target, err
}

func (r *SQLRepository) GetPickTask(ctx context.Context, companyID, taskID int64) (PickTask, error) {
	var task PickTask
	err := r.db.QueryRow(ctx, `SELECT t.id, t.company_id, t.wave_id, t.product_id, t.requested_qty, t.picked_qty, t.status, w.status, t.delivery_order_id, o.status::text FROM wms_pick_tasks t JOIN wms_pick_waves w ON w.id=t.wave_id LEFT JOIN delivery_orders o ON o.id=t.delivery_order_id WHERE t.company_id=$1 AND t.id=$2`, companyID, taskID).Scan(&task.ID, &task.CompanyID, &task.WaveID, &task.ProductID, &task.RequestedQty, &task.PickedQty, &task.Status, &task.WaveStatus, &task.DeliveryOrderID, &task.DeliveryStatus)
	if errors.Is(err, pgx.ErrNoRows) {
		return PickTask{}, ErrNotFound
	}
	return task, err
}

func (r *SQLRepository) HasScan(ctx context.Context, companyID, taskID int64, key string) (bool, error) {
	var found bool
	err := r.db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM wms_pick_scans WHERE company_id=$1 AND task_id=$2 AND idempotency_key=$3)`, companyID, taskID, key).Scan(&found)
	return found, err
}

func (r *SQLRepository) RecordScan(ctx context.Context, companyID, taskID int64, barcode string, quantity float64, actorID int64, key string) (int64, bool, error) {
	var id int64
	err := r.db.QueryRow(ctx, `INSERT INTO wms_pick_scans(company_id,task_id,barcode,quantity,actor_id,idempotency_key) VALUES($1,$2,$3,$4,$5,$6) ON CONFLICT (company_id,task_id,idempotency_key) DO NOTHING RETURNING id`, companyID, taskID, barcode, quantity, actorID, key).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		err = r.db.QueryRow(ctx, `SELECT id FROM wms_pick_scans WHERE company_id=$1 AND task_id=$2 AND idempotency_key=$3`, companyID, taskID, key).Scan(&id)
		return id, err == nil, err
	}
	return id, false, err
}

func (r *SQLRepository) UpdatePickTask(ctx context.Context, task PickTask) error {
	if task.PickedQty > task.RequestedQty {
		return fmt.Errorf("%w: picked quantity exceeds requested quantity", ErrInvalidQuantity)
	}
	result, err := r.db.Exec(ctx, `UPDATE wms_pick_tasks SET picked_qty=$1,status=$2,not_found=$5,updated_at=NOW() WHERE company_id=$3 AND id=$4`, task.PickedQty, task.Status, task.CompanyID, task.ID, task.NotFound)
	if err != nil {
		return err
	}
	if result.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// =============================================================================
// Advanced WMS Features (Put-away, Cross-docking, MHE)
// =============================================================================

// Finish ends a put-away or a cross-docking plan that is still pending.
func (r *SQLRepository) Finish(ctx context.Context, companyID, id, actorID int64, crossDocking bool) error {
	if crossDocking {
		return one(r.db.Exec(ctx, `UPDATE wms_cross_docking_plans SET status='EXECUTED',updated_at=NOW() WHERE company_id=$1 AND id=$2 AND status='PENDING'`, companyID, id))
	}
	return one(r.db.Exec(ctx, `UPDATE wms_putaway_tasks SET status='COMPLETED',assigned_to=$3,updated_at=NOW() WHERE company_id=$1 AND id=$2 AND status IN ('PENDING','IN_PROGRESS')`, companyID, id, actorID))
}

// SetEquipment says whether a machine can be used.
func (r *SQLRepository) SetEquipment(ctx context.Context, companyID, id int64, status string) error {
	return one(r.db.Exec(ctx, `UPDATE wms_mhe_equipment SET status=$3 WHERE company_id=$1 AND id=$2`, companyID, id, status))
}

func one(tag pgconn.CommandTag, err error) error {
	if err == nil && tag.RowsAffected() == 0 {
		return ErrInvalidState
	}
	return err
}

// CreatePutAwayTask returns ErrNotFound for a bin or product that the company
// does not have.
func (r *SQLRepository) CreatePutAwayTask(ctx context.Context, task PutAwayTask) (PutAwayTask, error) {
	err := r.db.QueryRow(ctx, `INSERT INTO wms_putaway_tasks (company_id, product_id, bin_id, quantity, status)
		SELECT b.company_id, p.id, b.id, $4, $5 FROM wms_bins b JOIN products p ON p.id = $2 AND COALESCE(p.company_id, b.company_id) = b.company_id
		WHERE b.id = $3 AND b.company_id = $1 RETURNING id`,
		task.CompanyID, task.ProductID, task.BinID, task.Quantity, task.Status).Scan(&task.ID)
	return task, missing(err)
}

// CreateCrossDockingPlan returns ErrNotFound for a receipt, sales order or
// product that the company does not have. A receipt that carries no company is
// nobody's.
func (r *SQLRepository) CreateCrossDockingPlan(ctx context.Context, plan CrossDockingPlan) (CrossDockingPlan, error) {
	err := r.db.QueryRow(ctx, `INSERT INTO wms_cross_docking_plans (company_id, product_id, source_receipt_id, target_order_id, quantity, status)
		SELECT o.company_id, p.id, g.id, o.id, $5, $6 FROM sales_orders o JOIN grns g ON g.id = $3 AND g.company_id = o.company_id
		JOIN products p ON p.id = $2 AND COALESCE(p.company_id, o.company_id) = o.company_id
		WHERE o.id = $4 AND o.company_id = $1 RETURNING id`,
		plan.CompanyID, plan.ProductID, plan.SourceReceiptID, plan.TargetOrderID, plan.Quantity, plan.Status).Scan(&plan.ID)
	return plan, missing(err)
}

func missing(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	return err
}

func (r *SQLRepository) CreateMHEEquipment(ctx context.Context, equip MHEEquipment) (MHEEquipment, error) {
	err := r.db.QueryRow(ctx, `INSERT INTO wms_mhe_equipment (company_id, name, type, status) VALUES ($1, $2, $3, $4) RETURNING id`,
		equip.CompanyID, equip.Name, equip.Type, equip.Status).Scan(&equip.ID)
	return equip, err
}

var _ Repository = (*SQLRepository)(nil)
