package mrp

import (
	"context"
	"errors"
	"math"
	"strings"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/qms"
)

// Steps that a supplier does. The goods go out, come back at once or in parts, and each delivery is taken as it is or
// inspected first. What was inspected is accepted, goes back to the supplier to be done again, or is refused for good.
// Accepted goods bring their part of the agreed cost into work in progress, and take it out again if they turn out to be
// bad. The invoice of the supplier comes through purchasing; with the number of the order for the service it settles that
// cost. Whatever has the key of a request that was done before is not done again.

// SendInput sends goods of a step to a supplier.
type SendInput struct {
	CompanyID, ActorID, OperationID, SupplierID int64
	Quantity                                    float64
	Cost                                        *float64 // that was agreed; nil takes the value of the order for the service
	ServiceOrder                                string   // its number, if there is one
	IdempotencyKey                              string
}

// Send writes down that goods went to a supplier.
func (e *ProductionExecutor) Send(ctx context.Context, in SendInput) (id int64, err error) {
	if units(in.Quantity) <= 0 || in.Cost != nil && (*in.Cost < 0 || math.IsNaN(*in.Cost)) {
		return 0, refuse("Isi jumlah lebih dari nol / Enter a quantity above zero")
	}
	key := strings.TrimSpace(in.IdempotencyKey)
	_, err = e.ofStep(ctx, in.CompanyID, `SELECT work_order_id FROM mrp_work_order_operations WHERE id=$1 AND company_id=$2`, in.OperationID, func(tx pgx.Tx, order *WorkOrder) error {
		if id, err = doneBefore(ctx, tx, key, `SELECT s.id,(s.supplier_id,s.sent_quantity,UPPER(COALESCE(p.number,'')))=($3::bigint,ROUND($4::numeric,4),UPPER(TRIM($5::text))) AND COALESCE(s.sent_cost=ROUND($6::numeric,2),TRUE)
			FROM mrp_subcontract_operations s LEFT JOIN pos p ON p.id=s.po_id WHERE s.idempotency_key=$1 AND s.operation_id=$2 AND s.company_id=$7`, in.OperationID, in.SupplierID, in.Quantity, in.ServiceOrder, in.Cost, in.CompanyID); err != nil || id != 0 {
			return err
		}
		cost := 0.0
		if in.Cost != nil {
			cost = *in.Cost
		}
		var service int64
		if in.ServiceOrder = strings.TrimSpace(in.ServiceOrder); in.ServiceOrder != "" {
			var usable, base, used bool
			var value float64
			err := tx.QueryRow(ctx, `SELECT o.id,o.is_service AND o.supplier_id=$3 AND o.status<>'CANCELLED',UPPER(o.currency)=UPPER(c.base_currency),EXISTS (SELECT 1 FROM mrp_subcontract_operations s WHERE s.po_id=o.id),
					(SELECT COALESCE(ROUND(SUM(COALESCE(l.written_qty*l.written_price,l.qty*l.price)),2),0) FROM po_lines l WHERE l.po_id=o.id)::float8 FROM pos o JOIN companies c ON c.id=o.company_id WHERE o.company_id=$1 AND UPPER(o.number)=UPPER($2)`, in.CompanyID, in.ServiceOrder, in.SupplierID).Scan(&service, &usable, &base, &used, &value)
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
		err := tx.QueryRow(ctx, `INSERT INTO mrp_subcontract_operations(company_id,operation_id,supplier_id,sent_quantity,sent_cost,po_id,idempotency_key)
			SELECT $1,op.id,s.id,$4,$5,NULLIF($6::bigint,0),NULLIF($8,'') FROM mrp_work_order_operations op JOIN suppliers s ON s.id=$3 AND COALESCE(s.company_id,$1)=$1
			WHERE op.id=$2 AND op.company_id=$1 AND op.status<>'COMPLETED' AND $7 IN ('RELEASED','IN_PROGRESS') RETURNING id`, in.CompanyID, in.OperationID, in.SupplierID, in.Quantity, cost, service, order.Status, key).Scan(&id)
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

// doneBefore finds what a request with the same key has made. A key belongs to one request: query, which begins with the
// key, also says whether the two are the same.
func doneBefore(ctx context.Context, tx pgx.Tx, key, query string, args ...any) (id int64, err error) {
	if key == "" {
		return 0, nil
	}
	var same bool
	err = tx.QueryRow(ctx, query, append([]any{key}, args...)...).Scan(&id, &same)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	}
	if err == nil && !same {
		err = errKeyReused
	}
	return id, err
}

// outside is a step at a supplier, in units.
type outside struct {
	id, operation                          int64
	sent, received, inspecting, refusedFor int64
	cost                                   float64
}

func (o outside) still() int64 { return o.sent - o.received - o.refusedFor }

func (e *ProductionExecutor) atSupplier(ctx context.Context, companyID, id int64, do func(pgx.Tx, *WorkOrder, *outside) error) error {
	_, err := e.ofStep(ctx, companyID, `SELECT o.work_order_id FROM mrp_subcontract_operations s JOIN mrp_work_order_operations o ON o.id=s.operation_id WHERE s.id=$1 AND s.company_id=$2`, id, func(tx pgx.Tx, order *WorkOrder) error {
		o := outside{id: id}
		if err := tx.QueryRow(ctx, `SELECT operation_id,(sent_quantity*10000)::bigint,(received_quantity*10000)::bigint,(inspecting_quantity*10000)::bigint,(rejected_quantity*10000)::bigint,sent_cost::float8 FROM mrp_subcontract_operations WHERE id=$1 AND company_id=$2 FOR UPDATE`, id, companyID).
			Scan(&o.operation, &o.sent, &o.received, &o.inspecting, &o.refusedFor, &o.cost); err != nil {
			return missing(err)
		}
		return do(tx, order, &o)
	})
	return err
}

// keep saves the quantities, and charges the order for what was accepted of a delivery. What was accepted while there was
// no account for it costs nothing, as minutes from before cost nothing, and gives nothing back.
func (e *ProductionExecutor) keep(ctx context.Context, tx pgx.Tx, order *WorkOrder, actorID int64, o *outside, delivery, accepted int64) error {
	if _, err := tx.Exec(ctx, `UPDATE mrp_subcontract_operations SET received_quantity=$3,inspecting_quantity=$4,rejected_quantity=$5,
			status=CASE WHEN $4::numeric>0 THEN 'INSPECTING' WHEN $3::numeric+$5::numeric<sent_quantity THEN 'SENT' WHEN $3::numeric=0 THEN 'CLOSED' ELSE 'RECEIVED' END
		WHERE id=$1 AND company_id=$2`, o.id, order.CompanyID, fromUnits(o.received), fromUnits(o.inspecting), fromUnits(o.refusedFor)); err != nil {
		return err
	}
	c, err := e.costing(ctx, tx, order.CompanyID)
	if err != nil || !c.suppliers || order.Status == "CLOSED" || order.Status == "CANCELLED" { // what comes after an order has closed is an expense, as its invoice says
		return err
	}
	if accepted > 0 {
		if _, err := tx.Exec(ctx, `UPDATE mrp_subcontract_deliveries SET charged_quantity=charged_quantity+$3 WHERE id=$1 AND company_id=$2`, delivery, order.CompanyID, fromUnits(accepted)); err != nil {
			return err
		}
	}
	var charged float64
	var pieces, before int64
	if err := tx.QueryRow(ctx, `SELECT COALESCE(SUM(amount),0)::float8,COALESCE((SUM(quantity)*10000)::bigint,0),(SELECT COALESCE((SUM(charged_quantity)*10000)::bigint,0) FROM mrp_subcontract_deliveries WHERE subcontract_id=$1) FROM mrp_work_order_costs WHERE subcontract_id=$1 AND company_id=$2`, o.id, order.CompanyID).Scan(&charged, &before, &pieces); err != nil {
		return err
	}
	due := fx.Prorate(o.cost, fromUnits(pieces), fromUnits(o.sent), 2)
	return e.charge(ctx, tx, order, actorID, charge{operation: o.operation, subcontract: o.id, quantity: fromUnits(pieces - before), amount: fx.RoundFloat(due-charged, 2)})
}

// ReceiveInput are goods that a supplier has sent back. With Inspect, or an inspection of quality, they are accepted later.
type ReceiveInput struct {
	CompanyID, ActorID, ID int64
	Quantity               float64
	Inspect                bool
	InspectionID           int64
	IdempotencyKey         string
}

// ReceiveFromSupplier adds a delivery. Its inspection is one of this order, and of no other delivery.
func (e *ProductionExecutor) ReceiveFromSupplier(ctx context.Context, in ReceiveInput) error {
	return e.atSupplier(ctx, in.CompanyID, in.ID, func(tx pgx.Tx, order *WorkOrder, o *outside) error {
		key, inspect := strings.TrimSpace(in.IdempotencyKey), in.Inspect || in.InspectionID != 0
		if id, err := doneBefore(ctx, tx, key, `SELECT id,(quantity,inspected,COALESCE(qms_inspection_id,0))=(ROUND($3::numeric,4),$4::boolean,$5::bigint) FROM mrp_subcontract_deliveries WHERE idempotency_key=$1 AND subcontract_id=$2 AND company_id=$6`, o.id, in.Quantity, inspect, in.InspectionID, in.CompanyID); err != nil || id != 0 {
			return err
		}
		n := units(in.Quantity)
		known := in.InspectionID == 0
		if !known { // v0.10-core takes any of the company, as it was certified; nothing is accepted by it there
			err := tx.QueryRow(ctx, `SELECT NOT $4 OR reference_module=$5 AND reference_id=$3 AND NOT EXISTS (SELECT 1 FROM mrp_subcontract_deliveries d WHERE d.qms_inspection_id=i.id) FROM qms_inspections i WHERE id=$1 AND company_id=$2 FOR UPDATE`,
				in.InspectionID, in.CompanyID, order.ID, e.costs, qms.HoldModuleWorkOrder).Scan(&known)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
		}
		if n <= 0 || n > o.still() || !known {
			return refuse("Tidak ada kiriman terbuka sebanyak itu, atau pemeriksaannya tidak ditemukan untuk barang ini / No open delivery of that size, or its inspection was not found for these goods")
		}
		o.received += n
		accepted := n
		if inspect {
			o.inspecting, accepted = o.inspecting+n, 0
		}
		var delivery int64
		if err := tx.QueryRow(ctx, `INSERT INTO mrp_subcontract_deliveries(company_id,subcontract_id,quantity,accepted_quantity,inspected,qms_inspection_id,idempotency_key,received_by) VALUES($1,$2,$3,$4,$5,NULLIF($6::bigint,0),NULLIF($7,''),$8) RETURNING id`,
			in.CompanyID, o.id, fromUnits(n), fromUnits(accepted), inspect, in.InspectionID, key, in.ActorID).Scan(&delivery); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE mrp_subcontract_operations SET received_at=NOW() WHERE id=$1 AND company_id=$2`, o.id, in.CompanyID); err != nil {
			return err
		}
		return e.keep(ctx, tx, order, in.ActorID, o, delivery, accepted)
	})
}

// OutcomeInput says what became of goods of a delivery. Without DeliveryID it is the only one that it can be.
type OutcomeInput struct {
	CompanyID, ActorID, ID, DeliveryID int64
	Accepted, Back, Refused            float64
	Reason                             string // to take back what was accepted
	IdempotencyKey                     string
}

// JudgeSupplierGoods says what became of goods that were inspected: they are accepted, go back to be done again, or are
// refused for good, so that nobody pays for them. Goods with an inspection of quality are accepted when that has passed,
// or when quality has released what it held.
func (e *ProductionExecutor) JudgeSupplierGoods(ctx context.Context, in OutcomeInput) error {
	yes, again, no := units(in.Accepted), units(in.Back), units(in.Refused)
	if yes < 0 || again < 0 || no < 0 || yes+again+no == 0 {
		return refuse("Isi jumlah lebih dari nol / Enter a quantity above zero")
	}
	in.Reason = ""
	return e.outcome(ctx, in, yes, again, no, func(tx pgx.Tx, order *WorkOrder, o *outside) error {
		d, err := deliveryOf(ctx, tx, o.id, in.DeliveryID, false)
		if err != nil {
			return err
		}
		if yes+again+no > d.quantity {
			return refuse("Tidak sebanyak itu yang sedang diperiksa / Not that much is being inspected")
		}
		if yes > 0 && d.inspection != 0 {
			var passed bool
			if err := tx.QueryRow(ctx, `SELECT i.reference_module=$3 AND i.reference_id=$4 AND (i.status IN ('PASSED','CLOSED') OR i.status='HOLD' AND NOT EXISTS (SELECT 1 FROM qms_holds h WHERE h.company_id=i.company_id AND h.status='ACTIVE' AND (h.reference_module='INSPECTION' AND h.reference_id=i.id OR h.reference_module=i.reference_module AND h.reference_id=i.reference_id)))
				FROM qms_inspections i WHERE i.id=$1 AND i.company_id=$2`, d.inspection, in.CompanyID, qms.HoldModuleWorkOrder, order.ID).Scan(&passed); err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			if !passed {
				return refuse("Pemeriksaannya belum lulus. Selesaikan di bagian mutu, atau kirim kembali atau tolak barangnya. / Its inspection has not passed. Finish it under quality, or send the goods back or refuse them.")
			}
		}
		o.inspecting -= yes + again + no
		return e.write(ctx, tx, order, in, o, d.id, yes, again, no)
	})
}

// TakeBackSupplierGoods is for goods that were accepted and turn out to be bad, or that were received by mistake. They go
// back to the supplier, where they are open again, or are refused. The order gets back what they have cost.
func (e *ProductionExecutor) TakeBackSupplierGoods(ctx context.Context, in OutcomeInput) error {
	again, no := units(in.Back), units(in.Refused)
	if again < 0 || no < 0 || again+no == 0 {
		return refuse("Isi jumlah lebih dari nol / Enter a quantity above zero")
	}
	if in.Reason = strings.TrimSpace(in.Reason); in.Reason == "" || utf8.RuneCountInString(in.Reason) > 500 {
		return refuse("Tulis alasannya, paling banyak 500 huruf / Write the reason, at most 500 letters")
	}
	return e.outcome(ctx, in, -again-no, again, no, func(tx pgx.Tx, order *WorkOrder, o *outside) error {
		if order.Status != "RELEASED" && order.Status != "IN_PROGRESS" {
			return refuse("Perintah produksi ini sudah berakhir. Minta nota debit untuk tagihan pemasoknya di pembelian. / This order has ended. Ask for a debit note on the invoice of the supplier under purchasing.")
		}
		d, err := deliveryOf(ctx, tx, o.id, in.DeliveryID, true)
		if err != nil {
			return err
		}
		if again+no > d.quantity {
			return refuse("Tidak sebanyak itu yang diterima baik dari kiriman ini / Not that much of this delivery was accepted")
		}
		return e.write(ctx, tx, order, in, o, d.id, -again-no, again, no)
	})
}

// outcome does something about the goods of a delivery once for each key.
func (e *ProductionExecutor) outcome(ctx context.Context, in OutcomeInput, accepted, back, refused int64, do func(pgx.Tx, *WorkOrder, *outside) error) error {
	return e.atSupplier(ctx, in.CompanyID, in.ID, func(tx pgx.Tx, order *WorkOrder, o *outside) error {
		id, err := doneBefore(ctx, tx, strings.TrimSpace(in.IdempotencyKey), `SELECT x.id,(x.accepted,x.returned,x.rejected,x.reason)=($3::numeric,$4::numeric,$5::numeric,$6::text) AND $7::bigint IN (0,d.id) FROM mrp_subcontract_outcomes x JOIN mrp_subcontract_deliveries d ON d.id=x.delivery_id WHERE x.idempotency_key=$1 AND d.subcontract_id=$2 AND d.company_id=$8`,
			o.id, fromUnits(accepted), fromUnits(back), fromUnits(refused), in.Reason, in.DeliveryID, in.CompanyID)
		if err != nil || id != 0 {
			return err
		}
		return do(tx, order, o)
	})
}

// delivery is one from a supplier, with the quantity that something can be said about.
type delivery struct{ id, inspection, quantity int64 }

// deliveryOf finds a delivery of a step at a supplier with goods that were accepted, or that are still being inspected.
func deliveryOf(ctx context.Context, tx pgx.Tx, outside, id int64, accepted bool) (delivery, error) {
	rows, err := tx.Query(ctx, `SELECT d.id,COALESCE(d.qms_inspection_id,0),(q.quantity*10000)::bigint
		FROM mrp_subcontract_deliveries d,LATERAL (SELECT CASE WHEN $3::boolean THEN d.accepted_quantity ELSE d.quantity-d.accepted_quantity-d.returned_quantity-d.rejected_quantity END AS quantity) q
		WHERE d.subcontract_id=$1 AND $2::bigint IN (0,d.id) AND q.quantity>0 ORDER BY d.id LIMIT 2`, outside, id, accepted)
	if err != nil {
		return delivery{}, err
	}
	var found []delivery
	var d delivery
	if _, err := pgx.ForEachRow(rows, []any{&d.id, &d.inspection, &d.quantity}, func() error { found = append(found, d); return nil }); err != nil {
		return delivery{}, err
	}
	switch len(found) {
	case 0:
		return delivery{}, nil // nothing is always too little
	case 1:
		return found[0], nil
	}
	return delivery{}, refuse("Ada beberapa kiriman; pilih yang mana / There are several deliveries; choose which one")
}

// write saves what was said about goods of a delivery. Of those that go, the ones that have cost nothing go first.
func (e *ProductionExecutor) write(ctx context.Context, tx pgx.Tx, order *WorkOrder, in OutcomeInput, o *outside, delivery, accepted, back, refused int64) error {
	o.received -= back + refused
	o.refusedFor += refused
	if _, err := tx.Exec(ctx, `INSERT INTO mrp_subcontract_outcomes(company_id,delivery_id,accepted,returned,rejected,reason,idempotency_key,decided_by) VALUES($1,$2,$3,$4,$5,$6,NULLIF($7,''),$8)`,
		in.CompanyID, delivery, fromUnits(accepted), fromUnits(back), fromUnits(refused), in.Reason, strings.TrimSpace(in.IdempotencyKey), in.ActorID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE mrp_subcontract_deliveries SET accepted_quantity=accepted_quantity+$3,charged_quantity=LEAST(charged_quantity,accepted_quantity+$3),returned_quantity=returned_quantity+$4,rejected_quantity=rejected_quantity+$5 WHERE id=$1 AND company_id=$2`,
		delivery, in.CompanyID, fromUnits(accepted), fromUnits(back), fromUnits(refused)); err != nil {
		return err
	}
	return e.keep(ctx, tx, order, in.ActorID, o, delivery, accepted)
}
