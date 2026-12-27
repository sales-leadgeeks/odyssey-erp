package mrp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/inventory"
	"github.com/odyssey-erp/odyssey-erp/internal/qms"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// CompletionInput identifies one retry-safe finished-goods receipt. The goods are of the lot ProducedLotID, or of
// LotNumber, which begins with them when it is new.
type CompletionInput struct {
	CompanyID                       int64
	ActorID                         int64
	WorkOrderID                     int64
	Quantity                        float64
	IdempotencyKey                  string
	ProducedLotID, ProducedSerialID int64
	LotNumber                       string
	ExpiryDate                      *time.Time
}

type OperationReportInput struct {
	CompanyID, ActorID, WorkOrderID, OperationID          int64
	SetupMinutes, RunMinutes, GoodQuantity, ScrapQuantity float64
	Complete                                              bool
	Seen                                                  string // what was reported before, as the page had it
	IdempotencyKey                                        string // of a program, which has no page
}

type MaterialMovementInput struct {
	CompanyID, ActorID, WorkOrderID, OperationID, ProductID int64
	Quantity                                                float64
	IdempotencyKey                                          string
	Return                                                  bool
	LotID, SerialID                                         int64
	LotNumber                                               string // instead of LotID
}

// ProductionExecutor owns the transaction that records production and its
// corresponding inventory movements. Keeping this outside the HTTP handler
// makes retries and rollbacks consistent for every caller.
type ProductionExecutor struct {
	pool       *pgxpool.Pool
	stock      *inventory.Service
	accounting ManufacturingAccounting
	holds      inventory.HoldChecker
	quality    *qms.Service
	gates      bool // some steps wait for a decision, if the company says so
	costs      bool // work and suppliers are part of the cost, if the company has rates and accounts for them
}

// ManufacturingAccounting posts on the transaction of the production, so that
// neither exists without the other.
type ManufacturingAccounting interface {
	// PostMaterialToWIP takes a negative amount for material that goes back.
	PostMaterialToWIP(ctx context.Context, tx pgx.Tx, movementID, actorID int64, amount float64) error
	// PostWIPUsedUp is for material that an order used up without making anything of it.
	PostWIPUsedUp(ctx context.Context, tx pgx.Tx, movementID, actorID int64, amount float64) error
	PostWIPToFinishedGoods(ctx context.Context, tx pgx.Tx, eventID, actorID int64, amount float64) error
	// ProductionCosts says for what else a company has accounts.
	ProductionCosts(ctx context.Context, tx pgx.Tx, companyID int64) (work, suppliers, differences bool, err error)
	// PostWorkToWIP takes a negative amount for what is taken back.
	PostWorkToWIP(ctx context.Context, tx pgx.Tx, costID, actorID int64, amount float64, supplier bool) error
	// PostProductionVariance is for what an order has left there when it closes.
	PostProductionVariance(ctx context.Context, tx pgx.Tx, orderID, actorID int64, amount float64) error
}

func NewProductionExecutor(pool *pgxpool.Pool, stock *inventory.Service) *ProductionExecutor {
	return &ProductionExecutor{pool: pool, stock: stock}
}
func (e *ProductionExecutor) SetAccounting(accounting ManufacturingAccounting) {
	e.accounting = accounting
}

// SetInspections lets quality ask for inspections after steps and of finished goods. Without it nobody does.
func (e *ProductionExecutor) SetInspections(quality *qms.Service) { e.quality = quality }

// SetHoldChecker attaches the quality-hold checker that gates Complete and
// ReportOperation on an ACTIVE qms_holds row for the work order
// (reference_module WORK_ORDER). nil detaches it: no gate.
func (e *ProductionExecutor) SetHoldChecker(checker inventory.HoldChecker) {
	e.holds = checker
}

// decided refuses what the company wants to have decided first. plan is what a draft is about to get.
func (e *ProductionExecutor) decided(ctx context.Context, tx pgx.Tx, order *WorkOrder, event string, plan *releasePlan) error {
	if !e.gates {
		return nil
	}
	return passGate(ctx, tx, order.CompanyID, event, order.ID, plan)
}

// noMoreDecisions ends what somebody still waits for although it cannot happen to the order any more.
func (e *ProductionExecutor) noMoreDecisions(ctx context.Context, tx pgx.Tx, order *WorkOrder, actorID int64) error {
	if !e.gates {
		return nil
	}
	return endDecisions(ctx, tx, order.CompanyID, actorID, "WORK_ORDER", order.ID, order.Status)
}

// refuse is ErrInvalidState with words for the person who asked.
func refuse(text string) error {
	return fmt.Errorf("%w: %w", ErrInvalidState, shared.NewValidationError("", text))
}

var errKeyReused = refuse("Permintaan ini memakai kunci dari permintaan lain. Muat ulang halamannya. / This request has the key of another one. Load the page again.")

// inOrder runs do in a transaction that holds a production order. Whatever changes one takes it first, so
// that two people who work on the same order follow each other.
func (e *ProductionExecutor) inOrder(ctx context.Context, companyID, orderID int64, do func(pgx.Tx, *WorkOrder) error) (WorkOrder, error) {
	if e == nil || e.pool == nil {
		return WorkOrder{}, errors.New("mrp: production service is unavailable")
	}
	var order WorkOrder
	err := pgx.BeginFunc(ctx, e.pool, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `SELECT id,company_id,number,product_id,COALESCE(bom_id,0),COALESCE(warehouse_id,0),planned_qty::float8,completed_qty::float8,status,created_by,planned_start_date,planned_due_date
			FROM mrp_work_orders WHERE id=$1 AND company_id=$2 FOR UPDATE`, orderID, companyID).Scan(&order.ID, &order.CompanyID, &order.Number, &order.ProductID, &order.BOMID, &order.WarehouseID, &order.PlannedQty, &order.CompletedQty, &order.Status, &order.CreatedBy, &order.PlannedStart, &order.PlannedDue)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		return do(tx, &order)
	})
	if err != nil {
		return WorkOrder{}, err
	}
	return order, nil
}

// setStatus is for a transaction that holds the order.
func setStatus(ctx context.Context, tx pgx.Tx, order *WorkOrder, status string) error {
	order.Status = status
	_, err := tx.Exec(ctx, `UPDATE mrp_work_orders SET status=$1,updated_at=NOW() WHERE id=$2`, status, order.ID)
	return err
}

// Release gives an order the recipe that is in force on the day on which it starts, and the steps of the routing.
func (e *ProductionExecutor) Release(ctx context.Context, companyID, actorID, orderID int64) (WorkOrder, error) {
	return e.inOrder(ctx, companyID, orderID, func(tx pgx.Tx, order *WorkOrder) error {
		if order.Status != "DRAFT" {
			return refuse("Hanya draf yang dapat dirilis / Only a draft can be released")
		}
		// Chosen once: what was decided about has to be what the order gets.
		plan, err := planRelease(ctx, tx, companyID, order.ID)
		if err != nil {
			return err
		}
		if err := e.decided(ctx, tx, order, EventOrderRelease, plan); err != nil {
			return err
		}
		if plan.BOM == 0 {
			return errNoRecipe
		}
		if plan.Routing == 0 {
			return refuse("Produk ini belum punya langkah kerja (routing) / This product has no steps (routing) yet")
		}
		order.BOMID = plan.BOM
		routing := plan.Routing
		// An operation that loses some pieces has to do more of them.
		steps, err := tx.Exec(ctx, `INSERT INTO mrp_work_order_operations(company_id,work_order_id,routing_operation_id,work_center_id,sequence,code,name,status,planned_setup_minutes,planned_run_minutes)
			SELECT $1,$2,id,work_center_id,sequence,code,name,CASE WHEN sequence=MIN(sequence) OVER () THEN 'READY' ELSE 'PENDING' END,setup_minutes,LEAST(CASE WHEN per_piece THEN run_minutes*$4*100/yield_pct ELSE run_minutes END,99999999)
			FROM mrp_routing_operations WHERE routing_id=$3 ORDER BY sequence`, companyID, order.ID, routing, order.PlannedQty)
		if err != nil {
			return err
		}
		if steps.RowsAffected() == 0 {
			return refuse("Routing produk ini tidak punya langkah / The routing of this product has no steps")
		}
		if _, err := tx.Exec(ctx, `INSERT INTO mrp_operation_dependencies(operation_id,predecessor_operation_id) SELECT id,before FROM (SELECT id,LAG(id) OVER (ORDER BY sequence) AS before FROM mrp_work_order_operations WHERE work_order_id=$1) s WHERE before IS NOT NULL`, order.ID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE mrp_work_orders SET bom_id=$1,routing_id=$2 WHERE id=$3`, order.BOMID, routing, order.ID); err != nil {
			return err
		}
		if err := setStatus(ctx, tx, order, "RELEASED"); err != nil {
			return err
		}
		return e.noMoreDecisions(ctx, tx, order, actorID)
	})
}

// Start says that people are working on an order.
func (e *ProductionExecutor) Start(ctx context.Context, companyID, orderID int64) (WorkOrder, error) {
	return e.inOrder(ctx, companyID, orderID, func(tx pgx.Tx, order *WorkOrder) error {
		if order.Status != "RELEASED" {
			return refuse("Hanya perintah produksi yang sudah dirilis dapat dimulai / Only an order that was released can be started")
		}
		return setStatus(ctx, tx, order, "IN_PROGRESS")
	})
}

// checkWorkOrderHold refuses a work order that carries an ACTIVE WORK_ORDER
// hold in companyID. The error wraps both ErrInvalidState (so the handlers map
// it as before) and an *inventory.QualityHoldError (errors.Is(err,
// inventory.ErrQualityHold) and errors.As expose the hold). A WORK_ORDER hold
// blocks completion and every operation report of the work order; the old
// per-operation MRP holds (their operation_id) are not carried over.
// With no checker attached the gate is open.
func (e *ProductionExecutor) checkWorkOrderHold(ctx context.Context, tx pgx.Tx, companyID, workOrderID int64) error {
	if e.holds == nil {
		return nil
	}
	holdID, reason, err := e.holds.ActiveHoldForReference(ctx, tx, companyID, qms.HoldModuleWorkOrder, workOrderID)
	if err != nil {
		return fmt.Errorf("mrp: check work order hold: %w", err)
	}
	if holdID == 0 {
		return nil
	}
	return fmt.Errorf("%w: %w", ErrInvalidState, &inventory.QualityHoldError{HoldID: holdID, Reason: reason})
}

// units counts in the four decimals that stock has.
func units(quantity float64) int64 { return int64(math.Round(quantity * 10000)) }

func fromUnits(n int64) float64 { return float64(n) / 10000 }

// holding is material of a product that an order has in a WIP warehouse: what was issued, less what went back or was
// used. Its lots are those that came with it, as far as they are still there.
type holding struct {
	warehouse, product, units int64
	lots                      []part
}

// part is material of one lot in one warehouse, or of none that is known.
type part struct {
	warehouse int64
	lot       string
	units     int64
}

func heldMaterial(ctx context.Context, tx pgx.Tx, orderID int64) ([]holding, error) {
	rows, err := tx.Query(ctx, `SELECT warehouse_id,product_id,(SUM(quantity)*10000)::bigint FROM (
			SELECT CASE WHEN movement_type='ISSUE' THEN destination_warehouse_id ELSE source_warehouse_id END AS warehouse_id,product_id,CASE WHEN movement_type='ISSUE' THEN quantity ELSE -quantity END AS quantity,id FROM mrp_material_movements WHERE work_order_id=$1
			UNION ALL SELECT COALESCE(c.wip_warehouse_id,(SELECT m.destination_warehouse_id FROM mrp_material_movements m WHERE m.work_order_id=$1 AND m.product_id=c.component_product_id AND m.movement_type='ISSUE' ORDER BY m.id LIMIT 1)),c.component_product_id,-ROUND(c.quantity,4),NULL
				FROM mrp_production_receipt_costs c JOIN mrp_production_events e ON e.id=c.production_event_id WHERE e.work_order_id=$1) moved
		WHERE warehouse_id IS NOT NULL GROUP BY 1,2 HAVING SUM(quantity)>0 ORDER BY MIN(id) NULLS LAST,1,2`, orderID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (h holding, err error) {
		err = row.Scan(&h.warehouse, &h.product, &h.units)
		return h, err
	})
}

// findLots says of which lots held material is. The caller holds the balances, so that nobody takes them meanwhile.
func findLots(ctx context.Context, tx pgx.Tx, orderID int64, held []holding) error {
	rows, err := tx.Query(ctx, `WITH codes AS (
			SELECT CASE movement_type WHEN 'ISSUE' THEN 'MRP-ISSUE-'||id||'-IN' WHEN 'RETURN' THEN 'MRP-RETURN-'||id||'-OUT' ELSE 'MRP-SCRAP-'||id END AS code FROM mrp_material_movements WHERE work_order_id=$1
			UNION ALL SELECT 'MRP-WIP-CONSUME-'||$1::text||'-'||c.production_event_id||'-'||c.component_product_id||CASE WHEN c.part>1 THEN '-'||c.part ELSE '' END FROM mrp_production_receipt_costs c JOIN mrp_production_events e ON e.id=c.production_event_id WHERE e.work_order_id=$1)
		SELECT x.warehouse_id,x.product_id,x.lot_number,LEAST(SUM(l.qty),x.qty_on_hand)*10000 FROM codes c JOIN inventory_tx t ON t.code=c.code JOIN inventory_tx_lines l ON l.tx_id=t.id JOIN inventory_lots x ON x.id=l.lot_id
		GROUP BY x.id HAVING LEAST(SUM(l.qty),x.qty_on_hand)>0 ORDER BY x.expiry_date NULLS LAST,x.id`, orderID)
	if err != nil {
		return err
	}
	var warehouse, product int64
	var lot string
	var quantity float64
	_, err = pgx.ForEachRow(rows, []any{&warehouse, &product, &lot, &quantity}, func() error {
		for i := range held {
			if held[i].warehouse == warehouse && held[i].product == product {
				held[i].lots = append(held[i].lots, part{warehouse, lot, int64(quantity)})
			}
		}
		return nil
	})
	return err
}

// take picks so much of a product from what an order holds, and says how much is missing. Material of no known lot comes
// first, as stock takes it. If somebody has named a lot, it takes that one only.
func take(held []holding, product, need int64, lot string) (parts []part, missing int64) {
	for i := range held {
		h := &held[i]
		if h.product != product || need == 0 {
			continue
		}
		here := min(need, h.units)
		if lot != "" {
			named := int64(0)
			for j := range h.lots {
				if h.lots[j].lot == lot {
					some := min(h.lots[j].units, here-named)
					h.lots[j].units -= some
					named += some
				}
			}
			if named > 0 {
				parts = append(parts, part{h.warehouse, lot, named})
				h.units -= named
				need -= named
			}
			continue
		}
		need -= here
		h.units -= here
		known := int64(0)
		for _, lot := range h.lots {
			known += lot.units
		}
		if loose := min(max(h.units+here-known, 0), here); loose > 0 {
			parts = append(parts, part{h.warehouse, "", loose})
			here -= loose
		}
		for j := range h.lots {
			if some := min(h.lots[j].units, here); some > 0 {
				parts = append(parts, part{h.warehouse, h.lots[j].lot, some})
				h.lots[j].units -= some
				here -= some
			}
		}
	}
	return parts, need
}

// component is a line of the recipe of an order.
type component struct {
	product        int64
	sku            string
	perPiece       float64
	scrap, inBatch float64
}

func (c component) need(pieces float64) int64 {
	return units(materialQuantity(pieces, c.perPiece, c.inBatch, c.scrap))
}

func componentsOf(ctx context.Context, tx pgx.Tx, bomID int64) ([]component, error) {
	rows, err := tx.Query(ctx, `SELECT l.component_product_id,p.sku,l.quantity::float8,l.scrap_pct::float8,b.scrap_pct::float8 FROM mrp_bom_lines l JOIN mrp_boms b ON b.id=l.bom_id JOIN products p ON p.id=l.component_product_id WHERE l.bom_id=$1 ORDER BY l.id`, bomID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (c component, err error) {
		err = row.Scan(&c.product, &c.sku, &c.perPiece, &c.scrap, &c.inBatch)
		return c, err
	})
}

// Complete receives finished goods. They cost what the material did that the recipe needs for them, and their part of the
// work.
func (e *ProductionExecutor) Complete(ctx context.Context, input CompletionInput) (WorkOrder, error) {
	if err := validateCompletionInput(input); err != nil {
		return WorkOrder{}, err
	}
	if e == nil || e.stock == nil {
		return WorkOrder{}, errors.New("mrp: production inventory service is unavailable")
	}
	var known *WorkOrder
	order, err := e.inOrder(ctx, input.CompanyID, input.WorkOrderID, func(tx pgx.Tx, order *WorkOrder) error {
		key := strings.TrimSpace(input.IdempotencyKey)
		var eventID int64
		err := tx.QueryRow(ctx, `INSERT INTO mrp_production_events(company_id,work_order_id,event_type,idempotency_key,quantity,created_by) VALUES($1,$2,'COMPLETE',$3,$4,$5)
			ON CONFLICT (company_id,work_order_id,event_type,idempotency_key) DO NOTHING RETURNING id`, input.CompanyID, order.ID, key, input.Quantity, input.ActorID).Scan(&eventID)
		if errors.Is(err, pgx.ErrNoRows) {
			var stored []byte
			var quantity float64
			if err := tx.QueryRow(ctx, `SELECT response,quantity::float8 FROM mrp_production_events WHERE company_id=$1 AND work_order_id=$2 AND event_type='COMPLETE' AND idempotency_key=$3`, input.CompanyID, order.ID, key).Scan(&stored, &quantity); err != nil {
				return err
			}
			if units(quantity) != units(input.Quantity) {
				return errKeyReused
			}
			known = &WorkOrder{}
			if err := json.Unmarshal(stored, known); err != nil || known.ID == 0 {
				return fmt.Errorf("mrp: invalid stored completion response")
			}
			return nil
		}
		if err != nil {
			return err
		}
		return e.receive(ctx, tx, order, eventID, input)
	})
	if err != nil {
		return WorkOrder{}, err
	}
	if known != nil {
		return *known, nil
	}
	return order, nil
}

func (e *ProductionExecutor) receive(ctx context.Context, tx pgx.Tx, order *WorkOrder, eventID int64, input CompletionInput) error {
	switch {
	case order.Status != "IN_PROGRESS":
		return refuse("Mulai perintah produksi ini dulu; yang sudah selesai tidak menerima barang lagi / Start this order first; one that is finished takes no more goods")
	case order.WarehouseID == 0 || order.BOMID == 0:
		return refuse("Perintah produksi ini tidak punya gudang atau resep / This order has no warehouse or no recipe")
	case units(order.CompletedQty)+units(input.Quantity) > units(order.PlannedQty):
		return refuse("Jumlah ini lebih dari yang masih harus dibuat / That is more than what is still to be made")
	}
	if err := e.checkWorkOrderHold(ctx, tx, input.CompanyID, order.ID); err != nil {
		return err
	}
	if err := e.decided(ctx, tx, order, EventOrderReceive, nil); err != nil {
		return err
	}
	if e.quality != nil {
		if err := e.quality.StepsBeforeReceipt(ctx, tx, order.CompanyID, order.ID, fx.Exact(order.CompletedQty).Add(fx.Exact(input.Quantity)).Round(4)); err != nil {
			return err
		}
	}
	lot, err := e.producedLot(ctx, tx, order, input)
	if err != nil {
		return err
	}
	components, err := componentsOf(ctx, tx, order.BOMID)
	if err != nil {
		return err
	}
	if len(components) == 0 {
		return refuse("Resepnya kosong / The recipe is empty")
	}
	held, err := heldMaterial(ctx, tx, order.ID)
	if err != nil {
		return err
	}
	// What the pieces made so far should have used, less what they did, so that roundings do not add up.
	used := map[int64]int64{}
	rows, err := tx.Query(ctx, `SELECT c.component_product_id,(SUM(ROUND(c.quantity,4))*10000)::bigint FROM mrp_production_receipt_costs c JOIN mrp_production_events e ON e.id=c.production_event_id WHERE e.work_order_id=$1 GROUP BY 1`, order.ID)
	if err != nil {
		return err
	}
	var product, quantity int64
	if _, err := pgx.ForEachRow(rows, []any{&product, &quantity}, func() error { used[product] = quantity; return nil }); err != nil {
		return err
	}
	stock := []inventory.StockKey{{WarehouseID: order.WarehouseID, ProductID: order.ProductID}}
	for _, h := range held {
		stock = append(stock, inventory.StockKey{WarehouseID: h.warehouse, ProductID: h.product})
	}
	if err := e.stock.LockStockTx(ctx, tx, stock); err != nil {
		return err
	}
	if _, err := asCounted(ctx, tx, held); err != nil {
		return err
	}
	if err := findLots(ctx, tx, order.ID, held); err != nil {
		return err
	}
	materialCost := 0.0
	for _, line := range components {
		need := line.need(order.CompletedQty+input.Quantity) - used[line.product]
		if need <= 0 { // rounded up before
			continue
		}
		parts, missing := take(held, line.product, need, "")
		if missing > 0 {
			return refuse(fmt.Sprintf("Bahan %s kurang %v di perintah produksi ini; keluarkan dulu / Material %s: %v more has to be issued to this order first", line.sku, fromUnits(missing), line.sku, fromUnits(missing)))
		}
		for i, p := range parts {
			code := fmt.Sprintf("MRP-WIP-CONSUME-%d-%d-%d", order.ID, eventID, line.product)
			if i > 0 {
				code += fmt.Sprintf("-%d", i+1)
			}
			entry, err := e.stock.PostAdjustmentTx(ctx, tx, inventory.AdjustmentInput{Code: code, WarehouseID: p.warehouse, ProductID: line.product, LotNumber: p.lot, Qty: -fromUnits(p.units), Note: "MRP WIP material consumption", ActorID: input.ActorID, RefModule: "MRP", SkipIntegration: true})
			if err != nil {
				return err
			}
			cost := fx.Product(entry.UnitCost, fromUnits(p.units), 6)
			materialCost = fx.RoundFloat(materialCost+cost, 6)
			if _, err = tx.Exec(ctx, `INSERT INTO mrp_production_receipt_costs(company_id,production_event_id,component_product_id,quantity,unit_cost,extended_amount,wip_warehouse_id,part) VALUES($1,$2,$3,$4,$5,$6,$7,$8)`, input.CompanyID, eventID, line.product, fromUnits(p.units), entry.UnitCost, cost, p.warehouse, i+1); err != nil {
				return err
			}
		}
	}
	work, err := e.workFor(ctx, tx, order, input.Quantity, materialCost)
	if err != nil {
		return err
	}
	cost := fx.RoundFloat(materialCost+work, 6)
	if _, err := e.stock.PostAdjustmentTx(ctx, tx, inventory.AdjustmentInput{Code: fmt.Sprintf("MRP-RECEIPT-%d-%d", order.ID, eventID), WarehouseID: order.WarehouseID, ProductID: order.ProductID, LotNumber: lot, ExpiryDate: input.ExpiryDate, Qty: input.Quantity, UnitCost: fx.Prorate(cost, 1, input.Quantity, 6),
		Note: "MRP finished goods receipt", ActorID: input.ActorID, RefModule: "MRP", SkipIntegration: true}); err != nil {
		return err
	}
	if e.quality != nil {
		if err := e.quality.GoodsArrived(ctx, tx, []inventory.Arrival{{CompanyID: order.CompanyID, ActorID: input.ActorID, Production: true, DocumentID: order.ID, Document: order.Number, WarehouseID: order.WarehouseID, ProductID: order.ProductID, Lot: lot, Qty: input.Quantity}}); err != nil {
			return err
		}
	}
	if lot != "" || input.ProducedSerialID > 0 {
		if _, err = tx.Exec(ctx, `INSERT INTO mrp_genealogy(company_id,work_order_id,component_product_id,produced_lot_id,produced_serial_id,quantity)
			SELECT $1,$2,l.component_product_id,(SELECT id FROM inventory_lots WHERE product_id=$4 AND warehouse_id=$5 AND lot_number=$6 AND $6<>''),NULLIF($7::bigint,0),$8 FROM mrp_bom_lines l WHERE l.bom_id=$3 ORDER BY l.id`,
			input.CompanyID, order.ID, order.BOMID, order.ProductID, order.WarehouseID, lot, input.ProducedSerialID, input.Quantity); err != nil {
			return err
		}
	}

	order.CompletedQty = fromUnits(units(order.CompletedQty) + units(input.Quantity))
	if units(order.CompletedQty) == units(order.PlannedQty) {
		order.Status = "COMPLETED"
	}
	if _, err := tx.Exec(ctx, `UPDATE mrp_work_orders SET completed_qty=$1,status=$2,updated_at=NOW() WHERE id=$3`, order.CompletedQty, order.Status, order.ID); err != nil {
		return err
	}
	if err := e.noMoreDecisions(ctx, tx, order, input.ActorID); err != nil {
		return err
	}
	response, err := json.Marshal(order)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE mrp_production_events SET response=$1::jsonb,work_cost=$3 WHERE id=$2`, string(response), eventID, work); err != nil {
		return err
	}
	if e.accounting == nil {
		return nil
	}
	if err := e.inCents(ctx, tx, order.CompanyID, order.ID, -1, cost); err != nil {
		return err
	}
	return e.accounting.PostWIPToFinishedGoods(ctx, tx, eventID, input.ActorID, cost)
}

// producedLot is the number of the lot that finished goods are of, empty for none.
func (e *ProductionExecutor) producedLot(ctx context.Context, tx pgx.Tx, order *WorkOrder, input CompletionInput) (string, error) {
	lot := strings.TrimSpace(input.LotNumber)
	if lot == "" {
		return lotNumber(ctx, tx, input.ProducedLotID, order.ProductID)
	}
	var tracked bool
	if err := tx.QueryRow(ctx, `SELECT track_batch FROM products WHERE id=$1`, order.ProductID).Scan(&tracked); err != nil {
		return "", err
	}
	if !tracked {
		return "", inventory.ErrNoLotTracking
	}
	return lot, nil
}

// lotNumber is the number of a lot that somebody named, which has to be one of the product.
func lotNumber(ctx context.Context, tx pgx.Tx, lotID, productID int64) (string, error) {
	if lotID == 0 {
		return "", nil
	}
	var number string
	err := tx.QueryRow(ctx, `SELECT lot_number FROM inventory_lots WHERE id=$1 AND product_id=$2`, lotID, productID).Scan(&number)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", refuse("Lot ini bukan dari produk tersebut / That lot is not one of the product")
	}
	return number, err
}

func materialQuantity(completedQty, quantityPerUnit, bomScrapPct, lineScrapPct float64) float64 {
	return completedQty * quantityPerUnit * (1 + bomScrapPct/100) * (1 + lineScrapPct/100)
}

// ReportOperation adds what somebody did on a step. When it is finished, those that waited for it only are ready.
func (e *ProductionExecutor) ReportOperation(ctx context.Context, in OperationReportInput) (WorkOrderOperation, error) {
	if in.CompanyID <= 0 || in.ActorID <= 0 || in.WorkOrderID <= 0 || in.OperationID <= 0 || in.SetupMinutes < 0 || in.RunMinutes < 0 || in.GoodQuantity < 0 || in.ScrapQuantity < 0 || in.SetupMinutes+in.RunMinutes+in.GoodQuantity+in.ScrapQuantity == 0 && !in.Complete {
		return WorkOrderOperation{}, refuse("Isi menit atau jumlah / Enter minutes or a quantity")
	}
	var out WorkOrderOperation
	_, err := e.inOrder(ctx, in.CompanyID, in.WorkOrderID, func(tx pgx.Tx, order *WorkOrder) error {
		if again, err := reportedBefore(ctx, tx, in); err != nil {
			return err
		} else if again {
			return missing(scanOperation(tx.QueryRow(ctx, `SELECT `+operationFields+` FROM mrp_work_order_operations op WHERE op.id=$1 AND op.work_order_id=$2`, in.OperationID, order.ID), &out))
		}
		if order.Status != "RELEASED" && order.Status != "IN_PROGRESS" {
			return refuse("Perintah produksi ini tidak sedang dikerjakan / Nobody is working on this order")
		}
		if err := e.checkWorkOrderHold(ctx, tx, in.CompanyID, in.WorkOrderID); err != nil {
			return err
		}
		// The page says what was reported when it was made. The same report sent twice, or that of two people at once,
		// would count twice.
		if in.Seen != "" {
			var now string
			if err := tx.QueryRow(ctx, `SELECT `+reportedSoFar+` FROM mrp_work_order_operations s WHERE s.id=$1 AND s.work_order_id=$2`, in.OperationID, order.ID).Scan(&now); err != nil {
				return missing(err)
			}
			if now != in.Seen {
				return refuse("Langkah ini baru saja dilaporkan. Periksa angkanya, lalu laporkan lagi bila perlu. / Somebody has just reported on this step. Look at its figures, and report again if you have to.")
			}
		}
		err := scanOperation(tx.QueryRow(ctx, `UPDATE mrp_work_order_operations op SET status=CASE WHEN $4 THEN 'COMPLETED' ELSE 'IN_PROGRESS' END,actual_setup_minutes=actual_setup_minutes+$5,actual_run_minutes=actual_run_minutes+$6,good_quantity=good_quantity+$7,scrap_quantity=scrap_quantity+$8,operator_id=$3,started_at=COALESCE(started_at,NOW()),completed_at=CASE WHEN $4 THEN NOW() END,updated_at=NOW()
			WHERE op.id=$1 AND op.work_order_id=$2 AND op.status IN ('READY','IN_PROGRESS')
			RETURNING `+operationFields, in.OperationID, order.ID, in.ActorID, in.Complete, in.SetupMinutes, in.RunMinutes, in.GoodQuantity, in.ScrapQuantity), &out)
		if errors.Is(err, pgx.ErrNoRows) {
			return refuse("Langkah ini sudah selesai, atau menunggu langkah sebelumnya / This step is finished, or waits for the one before it")
		}
		if err != nil {
			return err
		}
		if in.Complete {
			if _, err := tx.Exec(ctx, `UPDATE mrp_work_order_operations op SET status='READY',updated_at=NOW() WHERE op.work_order_id=$1 AND op.status='PENDING'
				AND NOT EXISTS (SELECT 1 FROM mrp_operation_dependencies d JOIN mrp_work_order_operations p ON p.id=d.predecessor_operation_id WHERE d.operation_id=op.id AND p.status<>'COMPLETED')
				AND (EXISTS (SELECT 1 FROM mrp_operation_dependencies d WHERE d.operation_id=op.id) OR NOT EXISTS (SELECT 1 FROM mrp_work_order_operations p WHERE p.work_order_id=$1 AND p.sequence<op.sequence AND p.status<>'COMPLETED'))`, order.ID); err != nil {
				return err
			}
		}
		if err := e.report(ctx, tx, order, in, out.WorkCenterID); err != nil {
			return err
		}
		if in.Complete && e.quality != nil {
			if err := e.quality.StepFinished(ctx, tx, qms.StepDone{By: qms.By{CompanyID: in.CompanyID, UserID: in.ActorID}, OrderID: order.ID, Order: order.Number, OperationID: out.ID, Step: int32(out.Sequence), Name: out.Name, ProductID: order.ProductID}); err != nil { // #nosec G115 -- an INTEGER column
				return err
			}
		}
		// The steps are part of what is signed about an order, so it is another version of it now.
		return setStatus(ctx, tx, order, "IN_PROGRESS")
	})
	return out, err
}

const operationFields = `op.id,op.company_id,op.work_order_id,COALESCE(op.routing_operation_id,0),op.work_center_id,op.sequence,op.code,op.name,op.status,op.planned_setup_minutes::float8,op.planned_run_minutes::float8,op.actual_setup_minutes::float8,op.actual_run_minutes::float8,op.good_quantity::float8,op.scrap_quantity::float8,op.operator_id`

func scanOperation(row pgx.Row, out *WorkOrderOperation) error {
	return row.Scan(&out.ID, &out.CompanyID, &out.WorkOrderID, &out.RoutingOperationID, &out.WorkCenterID, &out.Sequence, &out.Code, &out.Name, &out.Status, &out.PlannedSetupMinutes, &out.PlannedRunMinutes, &out.ActualSetupMinutes, &out.ActualRunMinutes, &out.GoodQuantity, &out.ScrapQuantity, &out.OperatorID)
}

// reportedSoFar is what the page of an order remembers of a step.
const reportedSoFar = `s.status||'/'||TRIM_SCALE(s.actual_setup_minutes)||'/'||TRIM_SCALE(s.actual_run_minutes)||'/'||TRIM_SCALE(s.good_quantity)||'/'||TRIM_SCALE(s.scrap_quantity)`

// MoveMaterial issues material to an order, or takes it back.
func (e *ProductionExecutor) MoveMaterial(ctx context.Context, in MaterialMovementInput) error {
	return e.MoveMaterials(ctx, in.CompanyID, in.ActorID, in.WorkOrderID, []MaterialMovementInput{in})
}

// move is one movement of material: its row, and what it does to stock.
type move struct {
	MaterialMovementInput
	kind      string // ISSUE, RETURN or SCRAP
	key       string
	part      part // the WIP warehouse, the lot and the quantity
	from, to  int64
	id        int64
	costs     float64
	genealogy bool
}

// MoveMaterials moves several materials of one order, all or none. Each line has a key of its own; a line that was
// moved before is left out.
func (e *ProductionExecutor) MoveMaterials(ctx context.Context, companyID, actorID, orderID int64, lines []MaterialMovementInput) error {
	if e == nil || e.stock == nil || companyID <= 0 || actorID <= 0 || orderID <= 0 || len(lines) == 0 {
		return ErrInvalidState
	}
	_, err := e.inOrder(ctx, companyID, orderID, func(tx pgx.Tx, order *WorkOrder) error {
		var held []holding
		var moves []move
		for _, line := range lines {
			line.IdempotencyKey = strings.TrimSpace(line.IdempotencyKey)
			if line.ProductID <= 0 || units(line.Quantity) <= 0 || line.IdempotencyKey == "" {
				return refuse("Isi jumlah lebih dari nol / Enter a quantity above zero")
			}
			line.CompanyID, line.ActorID, line.WorkOrderID = companyID, actorID, orderID
			m := move{MaterialMovementInput: line, kind: "ISSUE", key: line.IdempotencyKey, genealogy: true}
			if line.Return {
				m.kind = "RETURN"
			}
			again, err := m.known(ctx, tx)
			if err != nil {
				return err
			}
			if again {
				continue
			}
			if m.part.lot = strings.TrimSpace(line.LotNumber); m.part.lot == "" {
				if m.part.lot, err = lotNumber(ctx, tx, line.LotID, line.ProductID); err != nil {
					return err
				}
			}
			m.part.units = units(line.Quantity)
			if !line.Return {
				if order.Status != "RELEASED" && order.Status != "IN_PROGRESS" {
					return refuse("Bahan hanya keluar untuk perintah produksi yang dirilis dan belum selesai / Material is issued to orders that are released and not finished")
				}
				if m.part.warehouse, err = wipWarehouse(ctx, tx, order, line); err != nil {
					return err
				}
				m.from, m.to = order.WarehouseID, m.part.warehouse
				moves = append(moves, m)
				continue
			}
			if order.Status != "RELEASED" && order.Status != "IN_PROGRESS" && order.Status != "COMPLETED" {
				return refuse("Perintah produksi ini sudah ditutup / This order is closed")
			}
			if held == nil {
				if held, err = heldMaterial(ctx, tx, orderID); err != nil {
					return err
				}
				if _, err := e.lockHeld(ctx, tx, order, held); err != nil {
					return err
				}
				if err := findLots(ctx, tx, orderID, held); err != nil {
					return err
				}
			}
			parts, missing := take(held, line.ProductID, m.part.units, m.part.lot)
			if missing > 0 && m.part.lot != "" {
				return refuse("Perintah produksi ini tidak punya lot itu sebanyak itu / This order does not have that much of that lot")
			}
			if missing > 0 {
				return refuse("Perintah produksi ini tidak punya bahan sebanyak itu untuk dikembalikan / This order does not have that much material to give back")
			}
			moves = append(moves, m.split(parts, order.WarehouseID)...)
		}
		return e.post(ctx, tx, moves)
	})
	return err
}

// split makes one movement for each part.
func (m move) split(parts []part, store int64) (moves []move) {
	for i, p := range parts {
		next := m
		next.part, next.from, next.to, next.Quantity = p, p.warehouse, store, fromUnits(p.units)
		if i > 0 {
			next.key = fmt.Sprintf("%s/%d", m.key, i+1)
		}
		moves = append(moves, next)
	}
	return moves
}

// known says that a movement with this key was made before; a key belongs to one product and quantity.
func (m move) known(ctx context.Context, tx pgx.Tx) (bool, error) {
	var product, quantity int64
	err := tx.QueryRow(ctx, `SELECT COALESCE(MIN(product_id),0),COALESCE((SUM(quantity)*10000)::bigint,0) FROM mrp_material_movements WHERE company_id=$1 AND work_order_id=$2 AND movement_type=$3 AND (idempotency_key=$4 OR starts_with(idempotency_key,$4||'/'))`,
		m.CompanyID, m.WorkOrderID, m.kind, m.key).Scan(&product, &quantity)
	if err != nil || product == 0 {
		return false, err
	}
	if product != m.ProductID || quantity != units(m.Quantity) {
		return false, errKeyReused
	}
	return true, nil
}

// wipWarehouse is where issued material waits: at the workplace of the operation it is for, or of the first one.
func wipWarehouse(ctx context.Context, tx pgx.Tx, order *WorkOrder, line MaterialMovementInput) (int64, error) {
	var inRecipe, inOrder bool
	var warehouse int64
	err := tx.QueryRow(ctx, `WITH op AS (SELECT id,work_center_id FROM mrp_work_order_operations WHERE work_order_id=$1 AND ($2=0 OR id=$2) ORDER BY sequence LIMIT 1)
		SELECT EXISTS (SELECT 1 FROM mrp_bom_lines WHERE bom_id=$3 AND component_product_id=$4),$2=0 OR EXISTS (SELECT 1 FROM op),
			COALESCE((SELECT l.wip_warehouse_id FROM mrp_wip_locations l WHERE l.company_id=$5 AND l.warehouse_id=$6 AND l.active AND (l.work_center_id IS NULL OR l.work_center_id=(SELECT work_center_id FROM op)) ORDER BY (l.work_center_id IS NOT NULL) DESC LIMIT 1),0)`,
		order.ID, line.OperationID, order.BOMID, line.ProductID, order.CompanyID, order.WarehouseID).Scan(&inRecipe, &inOrder, &warehouse)
	switch {
	case err != nil:
		return 0, err
	case !inRecipe:
		return 0, refuse("Bahan ini tidak ada dalam resep perintah produksi / This material is not in the recipe of the order")
	case !inOrder:
		return 0, refuse("Langkah ini bukan dari perintah produksi tersebut / That step is not one of the order")
	case warehouse == 0:
		return 0, refuse("Tentukan dulu gudang barang dalam proses untuk gudang ini, pada halaman tempat kerja / First say on the page of workplaces which warehouse holds the work in progress of this one")
	}
	return warehouse, nil
}

// lockHeld holds the stock that an order has, and says how much of it is not there any more.
func (e *ProductionExecutor) lockHeld(ctx context.Context, tx pgx.Tx, order *WorkOrder, held []holding) ([]holding, error) {
	var stock []inventory.StockKey
	for _, h := range held {
		stock = append(stock, inventory.StockKey{WarehouseID: h.warehouse, ProductID: h.product}, inventory.StockKey{WarehouseID: order.WarehouseID, ProductID: h.product})
	}
	if err := e.stock.LockStockTx(ctx, tx, stock); err != nil {
		return nil, err
	}
	return asCounted(ctx, tx, held)
}

// asCounted leaves an order no more than there is: a stock count, or an earlier release, may have taken some of what it
// was issued. It returns what is gone. The caller holds the balances.
func asCounted(ctx context.Context, tx pgx.Tx, held []holding) (gone []holding, err error) {
	for i := range held {
		h := &held[i]
		var there int64
		if err := tx.QueryRow(ctx, `SELECT COALESCE((SELECT FLOOR(GREATEST(qty,0)*10000)::bigint FROM inventory_balances WHERE warehouse_id=$1 AND product_id=$2),0)`, h.warehouse, h.product).Scan(&there); err != nil {
			return nil, err
		}
		if there < h.units {
			gone = append(gone, holding{warehouse: h.warehouse, product: h.product, units: h.units - there})
			h.units = there
		}
	}
	return gone, nil
}

// post makes movements: all balances are locked in the order of every posting, stock moves, and then the ledger follows,
// whose lock on the period comes last.
func (e *ProductionExecutor) post(ctx context.Context, tx pgx.Tx, moves []move) error {
	var stock []inventory.StockKey
	for _, m := range moves {
		stock = append(stock, inventory.StockKey{WarehouseID: m.from, ProductID: m.ProductID}, inventory.StockKey{WarehouseID: m.to, ProductID: m.ProductID})
	}
	if err := e.stock.LockStockTx(ctx, tx, stock); err != nil {
		return err
	}
	for i := range moves {
		m := &moves[i]
		if err := tx.QueryRow(ctx, `INSERT INTO mrp_material_movements(company_id,work_order_id,operation_id,product_id,source_warehouse_id,destination_warehouse_id,quantity,movement_type,idempotency_key,created_by) VALUES($1,$2,NULLIF($3::bigint,0),$4,$5,$6,$7,$8,$9,$10) RETURNING id`,
			m.CompanyID, m.WorkOrderID, m.OperationID, m.ProductID, m.from, m.to, m.Quantity, m.kind, m.key, m.ActorID).Scan(&m.id); err != nil {
			return err
		}
		if m.kind == "ISSUE" && m.part.lot != "" { // no other one in its place
			if err := e.stock.CheckLotTx(ctx, tx, m.from, m.ProductID, m.part.lot, m.Quantity); err != nil {
				return err
			}
		}
		code, note, ref := fmt.Sprintf("MRP-%s-%d", m.kind, m.id), "MRP material "+strings.ToLower(m.kind), fmt.Sprint(m.WorkOrderID)
		var entry inventory.StockCardEntry
		var err error
		if m.kind == "SCRAP" {
			entry, err = e.stock.PostAdjustmentTx(ctx, tx, inventory.AdjustmentInput{Code: code, WarehouseID: m.from, ProductID: m.ProductID, LotNumber: m.part.lot, Qty: -m.Quantity, Note: note, ActorID: m.ActorID, RefModule: "MRP", RefID: ref, SkipIntegration: true})
		} else {
			entry, _, err = e.stock.PostTransferTx(ctx, tx, inventory.TransferInput{Code: code, LotNumber: m.part.lot, ProductID: m.ProductID, Qty: m.Quantity, SrcWarehouse: m.from, DstWarehouse: m.to, Note: note, ActorID: m.ActorID, RefModule: "MRP", RefID: ref})
		}
		if err != nil {
			return err
		}
		m.costs = fx.Product(entry.UnitCost, m.Quantity, 6)
		if m.genealogy && (m.LotID > 0 || m.SerialID > 0) {
			quantity := m.Quantity
			if m.kind == "RETURN" { // what came back was not used
				quantity = -quantity
			}
			if _, err := tx.Exec(ctx, `INSERT INTO mrp_genealogy(company_id,work_order_id,operation_id,component_product_id,consumed_lot_id,consumed_serial_id,quantity) VALUES($1,$2,NULLIF($3::bigint,0),$4,NULLIF($5::bigint,0),NULLIF($6::bigint,0),$7)`, m.CompanyID, m.WorkOrderID, m.OperationID, m.ProductID, m.LotID, m.SerialID, quantity); err != nil {
				return err
			}
		}
	}
	if e.accounting == nil {
		return nil
	}
	for _, m := range moves {
		var err error
		switch m.kind {
		case "ISSUE":
			err = e.accounting.PostMaterialToWIP(ctx, tx, m.id, m.ActorID, m.costs)
		case "RETURN":
			err = e.accounting.PostMaterialToWIP(ctx, tx, m.id, m.ActorID, -m.costs)
		default:
			err = e.accounting.PostWIPUsedUp(ctx, tx, m.id, m.ActorID, m.costs)
		}
		if err != nil {
			return err
		}
		sign := -1
		if m.kind == "ISSUE" {
			sign = 1
		}
		if err := e.inCents(ctx, tx, m.CompanyID, m.WorkOrderID, sign, m.costs); err != nil {
			return err
		}
	}
	return nil
}

// What became of the material that is left when an order is closed.
const (
	LeftoverReturned = "returned"
	LeftoverUsed     = "used"
)

// Close ends an order that will make no more. One that made nothing is cancelled. Material that is left went back to the
// store or was used up. Cents of rounding, and work that no goods have taken, become a difference.
func (e *ProductionExecutor) Close(ctx context.Context, companyID, actorID, orderID int64, leftover string) (WorkOrder, error) {
	return e.inOrder(ctx, companyID, orderID, func(tx pgx.Tx, order *WorkOrder) error {
		if order.Status == "CLOSED" || order.Status == "CANCELLED" {
			return refuse("Perintah produksi ini sudah ditutup / This order is closed")
		}
		if order.Status != "DRAFT" { // a draft that nobody wants, or that was refused, is simply cancelled
			if err := e.decided(ctx, tx, order, EventOrderClose, nil); err != nil {
				return err
			}
		}
		if err := e.lockRoundings(ctx, tx, companyID); err != nil {
			return err
		}
		held, err := heldMaterial(ctx, tx, order.ID)
		if err != nil {
			return err
		}
		if len(held) > 0 {
			if e.stock == nil {
				return errors.New("mrp: production inventory service is unavailable")
			}
			if leftover != LeftoverReturned && leftover != LeftoverUsed {
				return refuse("Masih ada bahan di perintah produksi ini. Pilih apakah bahan itu kembali atau habis terpakai. / This order still has material. Say whether it went back or was used up.")
			}
			gone, err := e.lockHeld(ctx, tx, order, held)
			if err != nil {
				return err
			}
			for _, h := range gone { // the count has booked it
				if err := shared.RecordAudit(ctx, tx, shared.AuditLog{CompanyID: companyID, ActorID: actorID, Action: "mrp.material.missing", Entity: "mrp_work_order", EntityID: fmt.Sprint(order.ID),
					Meta: map[string]any{"order": order.Number, "product_id": h.product, "warehouse_id": h.warehouse, "quantity": fromUnits(h.units)}}); err != nil {
					return err
				}
			}
			if err := findLots(ctx, tx, order.ID, held); err != nil {
				return err
			}
			var moves []move
			for _, h := range held {
				parts, _ := take([]holding{h}, h.product, h.units, "")
				m := move{MaterialMovementInput: MaterialMovementInput{CompanyID: companyID, ActorID: actorID, WorkOrderID: orderID, ProductID: h.product}, kind: "RETURN", key: fmt.Sprintf("close-%d-%d", h.warehouse, h.product)}
				if leftover == LeftoverUsed {
					m.kind = "SCRAP"
				}
				for _, next := range m.split(parts, order.WarehouseID) {
					if m.kind == "SCRAP" {
						next.to = next.from
					}
					moves = append(moves, next)
				}
			}
			if err := e.post(ctx, tx, moves); err != nil {
				return err
			}
		}
		if err := e.settle(ctx, tx, order, actorID); err != nil {
			return err
		}
		if e.quality != nil {
			if err := e.quality.OrderEnded(ctx, tx, qms.By{CompanyID: companyID, UserID: actorID}, order.ID); err != nil {
				return err
			}
		}
		status := "CLOSED"
		if units(order.CompletedQty) == 0 {
			status = "CANCELLED"
		}
		if err := setStatus(ctx, tx, order, status); err != nil {
			return err
		}
		return e.noMoreDecisions(ctx, tx, order, actorID)
	})
}
