package mrp

import (
	"context"
	"errors"
	"math"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/fx"
)

// Steps that a supplier does. The goods go out, come back at once or in parts, and are taken as they are or inspected
// first. What was inspected is accepted, goes back to the supplier to be done again, or is refused for good. Accepted
// goods bring their part of the agreed cost into work in progress. The invoice of the supplier comes through purchasing;
// with the number of the order for the service it settles that cost.

// SendInput sends goods of a step to a supplier.
type SendInput struct {
	CompanyID, ActorID, OperationID, SupplierID int64
	Quantity                                    float64
	Cost                                        *float64 // that was agreed; nil takes the value of the order for the service
	ServiceOrder                                string   // its number, if there is one
}

// Send writes down that goods went to a supplier.
func (e *ProductionExecutor) Send(ctx context.Context, in SendInput) (id int64, err error) {
	if units(in.Quantity) <= 0 || in.Cost != nil && (*in.Cost < 0 || math.IsNaN(*in.Cost)) {
		return 0, refuse("Isi jumlah lebih dari nol / Enter a quantity above zero")
	}
	_, err = e.ofStep(ctx, in.CompanyID, `SELECT work_order_id FROM mrp_work_order_operations WHERE id=$1 AND company_id=$2`, in.OperationID, func(tx pgx.Tx, order *WorkOrder) error {
		cost := 0.0
		if in.Cost != nil {
			cost = *in.Cost
		}
		var service int64
		if in.ServiceOrder = strings.TrimSpace(in.ServiceOrder); in.ServiceOrder != "" {
			var usable, base, used bool
			var value float64
			err := tx.QueryRow(ctx, `SELECT o.id,o.is_service AND o.supplier_id=$3 AND o.status<>'CANCELLED',UPPER(o.currency)=UPPER(c.base_currency),EXISTS (SELECT 1 FROM mrp_subcontract_operations s WHERE s.po_id=o.id),
					(SELECT COALESCE(ROUND(SUM(l.qty*l.price),2),0) FROM po_lines l WHERE l.po_id=o.id)::float8 FROM pos o JOIN companies c ON c.id=o.company_id WHERE o.company_id=$1 AND UPPER(o.number)=UPPER($2)`, in.CompanyID, in.ServiceOrder, in.SupplierID).Scan(&service, &usable, &base, &used, &value)
			if errors.Is(err, pgx.ErrNoRows) || err == nil && !usable {
				return refuse("Pesanan jasa ini tidak ada pada pemasok tersebut / That supplier has no order for a service with this number")
			}
			if err != nil {
				return err
			}
			if in.Cost == nil {
				if !base || used {
					return refuse("Isi biaya yang disepakati, dalam mata uang perusahaan / Enter the agreed cost, in the currency of the company")
				}
				cost = value
			}
		}
		err := tx.QueryRow(ctx, `INSERT INTO mrp_subcontract_operations(company_id,operation_id,supplier_id,sent_quantity,sent_cost,po_id)
			SELECT $1,op.id,s.id,$4,$5,NULLIF($6::bigint,0) FROM mrp_work_order_operations op JOIN suppliers s ON s.id=$3 AND COALESCE(s.company_id,$1)=$1
			WHERE op.id=$2 AND op.company_id=$1 AND op.status<>'COMPLETED' AND $7 IN ('RELEASED','IN_PROGRESS') RETURNING id`, in.CompanyID, in.OperationID, in.SupplierID, in.Quantity, cost, service, order.Status).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			return refuse("Pilih langkah yang belum selesai dan pemasoknya / Choose a step that is not finished and its supplier")
		}
		return err
	})
	if errors.Is(err, ErrNotFound) {
		err = refuse("Pilih langkah yang belum selesai dan pemasoknya / Choose a step that is not finished and its supplier")
	}
	return id, err
}

// ofStep runs do in a transaction that holds the order which a query finds.
func (e *ProductionExecutor) ofStep(ctx context.Context, companyID int64, query string, id int64, do func(pgx.Tx, *WorkOrder) error) (WorkOrder, error) {
	if e == nil || e.pool == nil {
		return WorkOrder{}, errors.New("mrp: production service is unavailable")
	}
	var order int64
	if err := e.pool.QueryRow(ctx, query, id, companyID).Scan(&order); err != nil {
		return WorkOrder{}, missing(err)
	}
	return e.inOrder(ctx, companyID, order, do)
}

// outside is a step at a supplier, in units.
type outside struct {
	id, operation, inspection              int64
	sent, received, inspecting, refusedFor int64
	cost                                   float64
}

func (o outside) still() int64 { return o.sent - o.received - o.refusedFor }

func (e *ProductionExecutor) atSupplier(ctx context.Context, companyID, id int64, do func(pgx.Tx, *WorkOrder, *outside) error) error {
	_, err := e.ofStep(ctx, companyID, `SELECT o.work_order_id FROM mrp_subcontract_operations s JOIN mrp_work_order_operations o ON o.id=s.operation_id WHERE s.id=$1 AND s.company_id=$2`, id, func(tx pgx.Tx, order *WorkOrder) error {
		o := outside{id: id}
		if err := tx.QueryRow(ctx, `SELECT operation_id,COALESCE(qms_inspection_id,0),(sent_quantity*10000)::bigint,(received_quantity*10000)::bigint,(inspecting_quantity*10000)::bigint,(rejected_quantity*10000)::bigint,sent_cost::float8 FROM mrp_subcontract_operations WHERE id=$1 AND company_id=$2 FOR UPDATE`, id, companyID).
			Scan(&o.operation, &o.inspection, &o.sent, &o.received, &o.inspecting, &o.refusedFor, &o.cost); err != nil {
			return missing(err)
		}
		return do(tx, order, &o)
	})
	return err
}

// keep saves the quantities, and charges the order for what has been accepted by now.
func (e *ProductionExecutor) keep(ctx context.Context, tx pgx.Tx, order *WorkOrder, actorID int64, o *outside, accepted int64) error {
	if _, err := tx.Exec(ctx, `UPDATE mrp_subcontract_operations SET received_quantity=$3,inspecting_quantity=$4,rejected_quantity=$5,qms_inspection_id=NULLIF($6::bigint,0),
			status=CASE WHEN $4::numeric>0 THEN 'INSPECTING' WHEN $3::numeric+$5::numeric<sent_quantity THEN 'SENT' WHEN $3::numeric=0 THEN 'CLOSED' ELSE 'RECEIVED' END
		WHERE id=$1 AND company_id=$2`, o.id, order.CompanyID, fromUnits(o.received), fromUnits(o.inspecting), fromUnits(o.refusedFor), o.inspection); err != nil {
		return err
	}
	c, err := e.costing(ctx, tx, order.CompanyID)
	if err != nil || accepted == 0 || !c.suppliers || order.Status == "CLOSED" || order.Status == "CANCELLED" { // what comes after an order has closed is an expense, as its invoice says
		return err
	}
	var charged float64
	if err := tx.QueryRow(ctx, `SELECT COALESCE(SUM(amount),0)::float8 FROM mrp_work_order_costs WHERE subcontract_id=$1 AND company_id=$2`, o.id, order.CompanyID).Scan(&charged); err != nil {
		return err
	}
	due := fx.Prorate(o.cost, fromUnits(o.received-o.inspecting), fromUnits(o.sent), 2)
	return e.charge(ctx, tx, order, actorID, charge{operation: o.operation, subcontract: o.id, quantity: fromUnits(accepted), amount: fx.RoundFloat(due-charged, 2)})
}

// ReceiveFromSupplier adds goods that a supplier has sent back. With inspect, or an inspection of quality, they are
// accepted later.
func (e *ProductionExecutor) ReceiveFromSupplier(ctx context.Context, companyID, actorID, id int64, quantity float64, inspect bool, inspection int64) error {
	return e.atSupplier(ctx, companyID, id, func(tx pgx.Tx, order *WorkOrder, o *outside) error {
		n := units(quantity)
		known := inspection == 0
		if !known {
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM qms_inspections WHERE id=$1 AND company_id=$2)`, inspection, companyID).Scan(&known); err != nil {
				return err
			}
		}
		if n <= 0 || n > o.still() || !known {
			return refuse("Tidak ada kiriman terbuka sebanyak itu, atau pemeriksaannya tidak ditemukan / No open delivery of that size, or its inspection was not found")
		}
		o.received += n
		if !inspect && inspection == 0 {
			return e.keep(ctx, tx, order, actorID, o, n)
		}
		o.inspecting += n
		if inspection != 0 {
			o.inspection = inspection
		}
		return e.keep(ctx, tx, order, actorID, o, 0)
	})
}

// JudgeSupplierGoods says what became of goods that were inspected: they are accepted, go back to be done again, or are
// refused for good, so that nobody pays for them. Goods with an inspection of quality are accepted when that has passed,
// or when quality has released what it held.
func (e *ProductionExecutor) JudgeSupplierGoods(ctx context.Context, companyID, actorID, id int64, accepted, back, refused float64) error {
	return e.atSupplier(ctx, companyID, id, func(tx pgx.Tx, order *WorkOrder, o *outside) error {
		yes, again, no := units(accepted), units(back), units(refused)
		if yes < 0 || again < 0 || no < 0 || yes+again+no == 0 {
			return refuse("Isi jumlah lebih dari nol / Enter a quantity above zero")
		}
		if yes+again+no > o.inspecting {
			return refuse("Tidak sebanyak itu yang sedang diperiksa / Not that much is being inspected")
		}
		if yes > 0 && o.inspection != 0 {
			var passed bool
			if err := tx.QueryRow(ctx, `SELECT i.status IN ('PASSED','CLOSED') OR i.status='HOLD' AND NOT EXISTS (SELECT 1 FROM qms_holds h WHERE h.company_id=i.company_id AND h.status='ACTIVE' AND (h.reference_module='INSPECTION' AND h.reference_id=i.id OR h.reference_module=i.reference_module AND h.reference_id=i.reference_id))
				FROM qms_inspections i WHERE i.id=$1 AND i.company_id=$2`, o.inspection, companyID).Scan(&passed); err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			if !passed {
				return refuse("Pemeriksaannya belum lulus. Selesaikan di bagian mutu, atau kirim kembali atau tolak barangnya. / Its inspection has not passed. Finish it under quality, or send the goods back or refuse them.")
			}
		}
		o.inspecting -= yes + again + no
		o.received -= again + no
		o.refusedFor += no
		if o.inspecting == 0 && again > 0 { // the next time is another inspection
			o.inspection = 0
		}
		return e.keep(ctx, tx, order, actorID, o, yes)
	})
}
