package orders

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"

	salesshared "github.com/odyssey-erp/odyssey-erp/internal/sales/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
)

// InventoryItem represents an item for inventory reduction.
type InventoryItem struct {
	WarehouseID int64
	ProductID   int64
	Quantity    float64
	CostOf      string // code of the movement whose goods come back
	Code        string
	Note        string
	ActorID     int64
	RefModule   string
	RefID       string
}

// InventoryClient provides inventory operations. ReduceTx and RestockTx run
// on the caller's transaction (stock movements and their GL postings commit
// or roll back with the delivery status change); AuditReduce and
// AuditRestock record the audit of items whose transaction has committed.
type InventoryClient interface {
	ReduceTx(ctx context.Context, tx pgx.Tx, items []InventoryItem) error
	RestockTx(ctx context.Context, tx pgx.Tx, items []InventoryItem) error
	AuditReduce(ctx context.Context, items []InventoryItem)
	AuditRestock(ctx context.Context, items []InventoryItem)
	// StillFreeTx refuses goods that ReduceTx took when a quality hold keeps them in their warehouse since then.
	StillFreeTx(ctx context.Context, tx pgx.Tx, companyID int64, items []InventoryItem) error
	CheckAvailability(ctx context.Context, warehouseID, productID int64) (float64, error)
}

// Service provides business logic for delivery orders.
type Service struct {
	repo      Repository
	inventory InventoryClient
}

// NewService creates a new service.
func NewService(repo Repository) *Service {
	return &Service{repo: repo}
}

// SetInventory sets the inventory client for stock operations.
func (s *Service) SetInventory(inv InventoryClient) {
	s.inventory = inv
}

// In returns the service for work that belongs to a transaction of somebody else, READ COMMITTED like those of its own.
// What it does is there once that is committed.
func (s *Service) In(tx pgx.Tx) *Service {
	return &Service{inventory: s.inventory, repo: &repository{pool: tx, queries: sqlc.New(tx), begin: func(_ context.Context, _ pgx.TxIsoLevel, do func(pgx.Tx) error) error { return do(tx) }}}
}

// Create creates a new delivery order from a sales order.
func (s *Service) Create(ctx context.Context, req CreateRequest, createdBy int64) (*DeliveryOrder, error) {
	if err := validateUniqueLines(req.Lines); err != nil {
		return nil, err
	}
	if req.SalesOrderID <= 0 {
		return nil, ErrCompanyMismatch
	}

	// Validate SO exists and is in correct status (early feedback; the
	// transaction re-checks it under the sales order line locks)
	soDetails, err := s.repo.GetSalesOrderDetails(ctx, req.CompanyID, req.SalesOrderID)
	if errors.Is(err, ErrNotFound) {
		return nil, ErrCompanyMismatch
	}
	if err != nil {
		return nil, fmt.Errorf("get sales order: %w", err)
	}

	if soDetails.Status != "CONFIRMED" && soDetails.Status != "PROCESSING" {
		return nil, fmt.Errorf("%w, got: %s", ErrSONotDeliverable, soDetails.Status)
	}

	// The warehouse must be one of the order's company; a missing and a
	// foreign warehouse get the same error, so the response does not tell
	// whether the id exists in another company.
	ownWarehouse, err := s.repo.WarehouseBelongsToCompany(ctx, req.WarehouseID, req.CompanyID)
	if err != nil {
		return nil, fmt.Errorf("check warehouse: %w", err)
	}
	if !ownWarehouse {
		return nil, ErrWarehouseNotFound
	}

	// Validate lines against deliverable quantities (early feedback; the
	// transaction re-checks them against the open delivery orders)
	deliverableLines, err := s.repo.GetDeliverableSOLines(ctx, req.SalesOrderID)
	if err != nil {
		return nil, fmt.Errorf("get deliverable lines: %w", err)
	}

	if len(deliverableLines) == 0 {
		return nil, ErrNoDeliverableLines
	}

	deliverableMap := make(map[int64]*DeliverableSOLine)
	for i := range deliverableLines {
		deliverableMap[deliverableLines[i].SalesOrderLineID] = &deliverableLines[i]
	}

	for _, reqLine := range req.Lines {
		deliverable, exists := deliverableMap[reqLine.SalesOrderLineID]
		if err := validateDeliveryLine(reqLine, deliverable, exists, req.WarehouseID, false); err != nil {
			return nil, err
		}

		// Check stock availability if inventory client is set
		if s.inventory != nil {
			avail, err := s.inventory.CheckAvailability(ctx, req.WarehouseID, reqLine.ProductID)
			if err != nil {
				return nil, fmt.Errorf("check stock availability: %w", err)
			}
			if !(avail >= reqLine.QuantityToDeliver) {
				return nil, &LineError{reqLine.SalesOrderLineID, fmt.Errorf("%w: product %d requests %.2f, available %.2f", ErrStock, reqLine.ProductID, reqLine.QuantityToDeliver, avail)}
			}
		}
	}

	// Generate document number
	docNumber, err := s.repo.GenerateDocNumber(ctx, req.CompanyID, req.DeliveryDate)
	if err != nil {
		return nil, fmt.Errorf("generate doc number: %w", err)
	}

	requested := make(map[int64]float64, len(req.Lines))
	for _, reqLine := range req.Lines {
		requested[reqLine.SalesOrderLineID] += reqLine.QuantityToDeliver
	}

	// Create in one READ COMMITTED transaction in the global lock order: the
	// sales order lines first, so a concurrent Create, Update, Confirm or
	// sales order Cancel is serialized; then the sales order status and the
	// open quantities are read under that lock (DRAFT delivery orders
	// reserve too) before the delivery order and its lines are inserted.
	var doID int64
	err = s.repo.WithTxIsolation(ctx, pgx.ReadCommitted, func(ctx context.Context, tx TxRepository) error {
		if err := tx.LockSalesOrderLines(ctx, req.SalesOrderID); err != nil {
			return err
		}
		if err := requireDeliverableSalesOrder(ctx, tx, req.CompanyID, req.SalesOrderID); err != nil {
			return err
		}
		if err := checkOpenQuantities(ctx, tx, req.SalesOrderID, 0, requested); err != nil {
			return err
		}

		do := DeliveryOrder{
			DocNumber:      docNumber,
			CompanyID:      req.CompanyID,
			SalesOrderID:   req.SalesOrderID,
			WarehouseID:    req.WarehouseID,
			CustomerID:     soDetails.CustomerID,
			DeliveryDate:   req.DeliveryDate,
			Status:         StatusDraft,
			DriverName:     req.DriverName,
			VehicleNumber:  req.VehicleNumber,
			TrackingNumber: req.TrackingNumber,
			Notes:          req.Notes,
			CreatedBy:      createdBy,
		}

		id, err := tx.CreateDeliveryOrder(ctx, do)
		if err != nil {
			return fmt.Errorf("create delivery order: %w", err)
		}
		doID = id

		for _, reqLine := range req.Lines {
			deliverable := deliverableMap[reqLine.SalesOrderLineID]
			line := Line{
				DeliveryOrderID:   doID,
				SalesOrderLineID:  reqLine.SalesOrderLineID,
				ProductID:         reqLine.ProductID,
				QuantityToDeliver: reqLine.QuantityToDeliver,
				QuantityDelivered: 0,
				UOM:               deliverable.UOM,
				UnitPrice:         deliverable.UnitPrice,
				Notes:             reqLine.Notes,
				LineOrder:         reqLine.LineOrder,
			}
			if _, err := tx.InsertLine(ctx, line); err != nil {
				return fmt.Errorf("insert line: %w", err)
			}
		}

		return nil
	})

	if err != nil {
		return nil, err
	}

	return s.repo.GetByID(ctx, req.CompanyID, doID)
}

// Update updates a DRAFT delivery order of the company.
func (s *Service) Update(ctx context.Context, id, companyID int64, req UpdateRequest) (*DeliveryOrder, error) {
	existing, err := s.orderForCompany(ctx, id, companyID)
	if err != nil {
		return nil, err
	}

	if !existing.Status.CanEdit() {
		return nil, fmt.Errorf("%w: %s", ErrCannotEdit, existing.Status)
	}
	if req.Lines != nil {
		if err := validateUniqueLines(*req.Lines); err != nil {
			return nil, err
		}
	}

	updates := make(map[string]interface{})
	if req.DeliveryDate != nil {
		updates["delivery_date"] = *req.DeliveryDate
	}
	for column, value := range map[string]*string{"driver_name": req.DriverName, "vehicle_number": req.VehicleNumber, "tracking_number": req.TrackingNumber, "notes": req.Notes} {
		if value != nil { // a blank text clears the column
			updates[column] = optional(*value)
		}
	}

	// One READ COMMITTED transaction in the global lock order: the sales
	// order lines, then the delivery order row through a conditional update
	// that only matches a DRAFT (a concurrent Confirm or Cancel that won
	// makes it ErrStatusChanged before any line is deleted), then the lines,
	// validated against deliverable and open quantities read under the locks.
	err = s.repo.WithTxIsolation(ctx, pgx.ReadCommitted, func(ctx context.Context, tx TxRepository) error {
		if err := tx.LockSalesOrderLines(ctx, existing.SalesOrderID); err != nil {
			return err
		}
		if req.Seen != nil {
			if err := tx.UnchangedSince(ctx, companyID, id, *req.Seen); err != nil {
				return err
			}
		}
		if err := tx.UpdateStatus(ctx, companyID, id, []Status{StatusDraft}, StatusDraft, updates); err != nil {
			return err
		}

		if req.Lines != nil {
			before, err := tx.GetLines(ctx, id)
			if err != nil {
				return fmt.Errorf("get lines: %w", err)
			}
			kept := make(map[int64]bool, len(before))
			for _, line := range before {
				kept[line.SalesOrderLineID] = true
			}
			deliverableLines, err := tx.GetDeliverableSOLines(ctx, existing.SalesOrderID)
			if err != nil {
				return fmt.Errorf("get deliverable lines: %w", err)
			}

			deliverableMap := make(map[int64]*DeliverableSOLine)
			for i := range deliverableLines {
				deliverableMap[deliverableLines[i].SalesOrderLineID] = &deliverableLines[i]
			}

			requested := make(map[int64]float64, len(*req.Lines))
			for _, reqLine := range *req.Lines {
				deliverable, exists := deliverableMap[reqLine.SalesOrderLineID]
				if err := validateDeliveryLine(reqLine, deliverable, exists, existing.WarehouseID, kept[reqLine.SalesOrderLineID]); err != nil {
					return err
				}
				requested[reqLine.SalesOrderLineID] += reqLine.QuantityToDeliver
			}
			// This order's own lines are being replaced, so they are not
			// counted as reserved.
			if err := checkOpenQuantities(ctx, tx, existing.SalesOrderID, id, requested); err != nil {
				return err
			}

			if err := tx.DeleteLines(ctx, id); err != nil {
				return fmt.Errorf("delete lines: %w", err)
			}
			for _, reqLine := range *req.Lines {
				deliverable := deliverableMap[reqLine.SalesOrderLineID]
				line := Line{
					DeliveryOrderID:   id,
					SalesOrderLineID:  reqLine.SalesOrderLineID,
					ProductID:         reqLine.ProductID,
					QuantityToDeliver: reqLine.QuantityToDeliver,
					QuantityDelivered: 0,
					UOM:               deliverable.UOM,
					UnitPrice:         deliverable.UnitPrice,
					Notes:             reqLine.Notes,
					LineOrder:         reqLine.LineOrder,
				}
				if _, err := tx.InsertLine(ctx, line); err != nil {
					return fmt.Errorf("insert line: %w", err)
				}
			}
		}

		return nil
	})

	if err != nil {
		return nil, err
	}

	return s.repo.GetByID(ctx, companyID, id)
}

// validateDeliveryLine checks one line against its sales order line. kept is a line that
// the draft had already: it may stay, although orders from before warehouses were chosen
// per line name none.
func validateDeliveryLine(reqLine CreateLineReq, deliverable *DeliverableSOLine, exists bool, warehouseID int64, kept bool) error {
	refuse := func(err error) error { return &LineError{reqLine.SalesOrderLineID, err} }
	if !exists {
		return refuse(ErrSOLineNotFound)
	}
	if !kept && (deliverable.FulfillmentWarehouseID == nil || *deliverable.FulfillmentWarehouseID != warehouseID) {
		return refuse(fmt.Errorf("%w: it is assigned to a different fulfillment warehouse", ErrOtherWarehouse))
	}
	if err := checkQuantity(reqLine.QuantityToDeliver); err != nil {
		return refuse(err)
	}
	// Written as !(<=) so a NaN remaining quantity refuses too.
	if !(reqLine.QuantityToDeliver <= deliverable.RemainingQuantity) {
		return refuse(fmt.Errorf("%w: qty %.2f exceeds remaining %.2f", ErrOverDelivery, reqLine.QuantityToDeliver, deliverable.RemainingQuantity))
	}
	if reqLine.ProductID != deliverable.ProductID {
		return refuse(ErrProductMismatch)
	}
	return nil
}

// requireDeliverableSalesOrder re-reads the sales order's status through the
// transaction, after LockSalesOrderLines: a sales order Cancel takes the
// same first lock, so a status read here cannot change before commit.
func requireDeliverableSalesOrder(ctx context.Context, tx TxRepository, companyID, salesOrderID int64) error {
	so, err := tx.GetSalesOrderDetails(ctx, companyID, salesOrderID)
	if err != nil {
		return fmt.Errorf("get sales order: %w", err)
	}
	if so.Status != "CONFIRMED" && so.Status != "PROCESSING" {
		return fmt.Errorf("%w, got: %s", ErrSONotDeliverable, so.Status)
	}
	return nil
}

// overDeliveryTolerance absorbs float64 rounding in the quantity
// comparison (quantities are NUMERIC in the database).
const overDeliveryTolerance = 1e-9

// checkOpenQuantities rejects a requested quantity per sales order line
// (requested: sales order line id -> quantity) above what the line has left:
// quantity - quantity_delivered - what the open delivery orders other than
// excludeDeliveryOrderID reserve. DRAFT delivery orders reserve too. It runs
// after LockSalesOrderLines in the same READ COMMITTED transaction (lock
// first, then sum), so every writer that held the lock before is counted.
//
// Returns never reduce sales_order_lines.quantity_delivered: returned goods
// are not re-deliverable from the same line (existing behavior, unchanged).
func checkOpenQuantities(ctx context.Context, tx TxRepository, salesOrderID, excludeDeliveryOrderID int64, requested map[int64]float64) error {
	rows, err := tx.OpenDeliveryQuantities(ctx, salesOrderID, excludeDeliveryOrderID)
	if err != nil {
		return err
	}
	byLine := make(map[int64]OpenDeliveryQuantity, len(rows))
	for _, row := range rows {
		byLine[row.SalesOrderLineID] = row
	}
	lineIDs := make([]int64, 0, len(requested))
	for lineID := range requested {
		lineIDs = append(lineIDs, lineID)
	}
	sort.Slice(lineIDs, func(i, j int) bool { return lineIDs[i] < lineIDs[j] })
	for _, lineID := range lineIDs {
		row, ok := byLine[lineID]
		if !ok {
			return fmt.Errorf("%w: SO line %d", ErrSOLineNotFound, lineID)
		}
		remaining := row.Remaining()
		// !(<=) rather than >: a NaN requested or remaining quantity must
		// refuse, not pass every comparison.
		if !(requested[lineID] <= remaining+overDeliveryTolerance) {
			return &LineError{lineID, fmt.Errorf("%w: requests %.2f, remaining %.2f", ErrOverDelivery, requested[lineID], math.Max(remaining, 0))}
		}
	}
	return nil
}

// Confirm confirms a delivery order of the company and reduces inventory.
func (s *Service) Confirm(ctx context.Context, id, companyID, confirmedBy int64) (*DeliveryOrder, error) {
	return s.ConfirmSeen(ctx, id, companyID, confirmedBy, time.Time{})
}

// ConfirmSeen is Confirm for a page that showed the order as it was last changed at seen:
// what leaves the warehouse is what the user saw.
func (s *Service) ConfirmSeen(ctx context.Context, id, companyID, confirmedBy int64, seen time.Time) (*DeliveryOrder, error) {
	existing, err := s.orderForCompany(ctx, id, companyID)
	if err != nil {
		return nil, err
	}

	if !existing.Status.CanConfirm() {
		return nil, fmt.Errorf("%w: %s", ErrCannotConfirm, existing.Status)
	}

	if !seen.IsZero() && !existing.UpdatedAt.Equal(seen) {
		return nil, ErrEdited // asked again under the lock
	}
	if len(existing.Lines) == 0 {
		return nil, ErrNoLines
	}
	if err := s.requireOrderWarehouse(ctx, existing); err != nil {
		return nil, err
	}

	// Check stock availability if inventory client is set
	if s.inventory != nil {
		for _, line := range existing.Lines {
			avail, err := s.inventory.CheckAvailability(ctx, existing.WarehouseID, line.ProductID)
			if err != nil {
				return nil, fmt.Errorf("check stock availability: %w", err)
			}
			if !(avail >= line.QuantityToDeliver) {
				return nil, &LineError{line.SalesOrderLineID, fmt.Errorf("%w: product %d requests %.2f, available %.2f", ErrStock, line.ProductID, line.QuantityToDeliver, avail)}
			}
		}
	}

	confirmedAt := time.Now()
	var items []InventoryItem

	// One READ COMMITTED transaction in the global lock order: sales order
	// lines, then the delivery order row (the conditional status update),
	// then its lines, re-read under the locks (an Update that committed
	// while Confirm waited replaced them). The sales order status and the
	// open quantities of the other delivery orders are re-checked before the
	// stock movements and their GL postings. Status, stock and GL commit or
	// roll back together.
	err = s.repo.WithTxIsolation(ctx, pgx.ReadCommitted, func(ctx context.Context, tx TxRepository) error {
		if err := tx.LockSalesOrderLines(ctx, existing.SalesOrderID); err != nil {
			return err
		}
		if !seen.IsZero() {
			if err := tx.UnchangedSince(ctx, companyID, id, seen); err != nil {
				return err
			}
		}
		updates := map[string]interface{}{
			"confirmed_by": confirmedBy,
			"confirmed_at": confirmedAt,
		}
		if err := tx.UpdateStatus(ctx, companyID, id, []Status{StatusDraft}, StatusConfirmed, updates); err != nil {
			return err
		}
		lines, err := tx.GetLines(ctx, id)
		if err != nil {
			return fmt.Errorf("get lines: %w", err)
		}
		if len(lines) == 0 {
			return ErrNoLines
		}
		if err := requireDeliverableSalesOrder(ctx, tx, companyID, existing.SalesOrderID); err != nil {
			return err
		}
		requested := make(map[int64]float64, len(lines))
		for _, line := range lines {
			requested[line.SalesOrderLineID] += line.QuantityToDeliver
		}
		if err := checkOpenQuantities(ctx, tx, existing.SalesOrderID, id, requested); err != nil {
			return err
		}
		confirmed := *existing
		confirmed.Lines = lines
		items = deliveryItems(&confirmed, "C", "Confirmed", confirmedBy)
		if s.inventory != nil {
			if err := s.inventory.ReduceTx(ctx, tx.PGXTx(), items); err != nil {
				return fmt.Errorf("reduce inventory: %w", err)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if s.inventory != nil {
		s.inventory.AuditReduce(ctx, items)
	}

	return s.repo.GetByID(ctx, companyID, id)
}

// deliveryItems builds one inventory item per delivery order line, each with
// its own adjustment code DO-<doc>-<kind>-<lineID> (inventory_tx.code is
// unique, so a code shared by the lines of a document fails on line 2).
// Quantities are positive; ReduceTx/RestockTx give them their sign. Goods of a
// cancelled delivery come back at the cost at which they left.
func deliveryItems(do *DeliveryOrder, kind, verb string, actorID int64) []InventoryItem {
	items := make([]InventoryItem, 0, len(do.Lines))
	for _, line := range do.Lines {
		items = append(items, InventoryItem{
			WarehouseID: do.WarehouseID,
			ProductID:   line.ProductID,
			Quantity:    line.QuantityToDeliver,
			CostOf:      deliveryCode(do.DocNumber, "C", line.ID),
			Code:        deliveryCode(do.DocNumber, kind, line.ID),
			Note:        fmt.Sprintf("Delivery %s %s", do.DocNumber, verb),
			ActorID:     actorID,
			RefModule:   "DELIVERY",
			RefID:       fmt.Sprintf("%d", do.ID),
		})
	}
	return items
}

func deliveryCode(number, kind string, lineID int64) string {
	return fmt.Sprintf("DO-%s-%s-%d", number, kind, lineID)
}

// MarkInTransit marks a delivery order of the company as in transit.
func (s *Service) MarkInTransit(ctx context.Context, id, companyID int64, req MarkInTransitRequest) (*DeliveryOrder, error) {
	existing, err := s.orderForCompany(ctx, id, companyID)
	if err != nil {
		return nil, err
	}

	if existing.Status != StatusConfirmed {
		return nil, fmt.Errorf("%w: must be CONFIRMED to mark in transit, got: %s", ErrCannotShip, existing.Status)
	}

	updates := map[string]interface{}{}
	for column, value := range map[string]*string{"tracking_number": req.TrackingNumber, "driver_name": req.DriverName, "vehicle_number": req.VehicleNumber} {
		if value != nil {
			updates[column] = value
		}
	}

	err = s.repo.WithTxIsolation(ctx, pgx.ReadCommitted, func(ctx context.Context, tx TxRepository) error {
		if err := tx.UpdateStatus(ctx, companyID, id, []Status{StatusConfirmed}, StatusInTransit, updates); err != nil || s.inventory == nil {
			return err
		}
		// They have left the books when the order was confirmed, and are still in the warehouse.
		return s.inventory.StillFreeTx(ctx, tx.PGXTx(), companyID, deliveryItems(existing, "C", "Shipped", req.UpdatedBy))
	})

	if err != nil {
		return nil, err
	}

	return s.repo.GetByID(ctx, companyID, id)
}

// ComeBack takes a delivery that never got to the customer back to where it was before it left: packed, and out of the
// stock. It can leave again, or be cancelled, which puts its goods into the stock.
func (s *Service) ComeBack(ctx context.Context, id, companyID int64, reason string) error {
	if _, err := s.orderForCompany(ctx, id, companyID); err != nil {
		return err
	}
	return s.repo.WithTxIsolation(ctx, pgx.ReadCommitted, func(ctx context.Context, tx TxRepository) error {
		return tx.UpdateStatus(ctx, companyID, id, []Status{StatusInTransit}, StatusConfirmed, map[string]interface{}{"notes": appendedLine("Kembali / Came back: " + reason)})
	})
}

// MarkDelivered marks a delivery order of the company as delivered.
func (s *Service) MarkDelivered(ctx context.Context, id, companyID int64, req MarkDeliveredRequest) (*DeliveryOrder, error) {
	existing, err := s.orderForCompany(ctx, id, companyID)
	if err != nil {
		return nil, err
	}

	if existing.Status != StatusInTransit {
		return nil, fmt.Errorf("%w: must be IN_TRANSIT to mark delivered, got: %s", ErrCannotDeliver, existing.Status)
	}

	if existing.ConfirmedAt != nil && req.DeliveredAt.Before(*existing.ConfirmedAt) {
		return nil, ErrArrivedBefore
	}

	updates := map[string]interface{}{
		"delivered_at": req.DeliveredAt,
	}

	// Global lock order: the line updates fire the 000012 trigger, which
	// updates the sales order lines, so those are locked first.
	err = s.repo.WithTxIsolation(ctx, pgx.ReadCommitted, func(ctx context.Context, tx TxRepository) error {
		if err := tx.LockSalesOrderLines(ctx, existing.SalesOrderID); err != nil {
			return err
		}
		if err := tx.UpdateStatus(ctx, companyID, id, []Status{StatusInTransit}, StatusDelivered, updates); err != nil {
			return err
		}

		for _, line := range existing.Lines {
			if err := tx.UpdateLineQuantity(ctx, line.ID, line.QuantityToDeliver); err != nil {
				return fmt.Errorf("update line %d: %w", line.ID, err)
			}
		}

		return nil
	})

	if err != nil {
		return nil, err
	}

	return s.repo.GetByID(ctx, companyID, id)
}

// Cancel cancels a DRAFT or CONFIRMED delivery order of the company and, for
// a CONFIRMED one, restores the inventory in the same transaction. The
// reason is appended to the order's notes.
func (s *Service) Cancel(ctx context.Context, id, companyID int64, req CancelRequest) (*DeliveryOrder, error) {
	existing, err := s.orderForCompany(ctx, id, companyID)
	if err != nil {
		return nil, err
	}

	if !existing.Status.CanCancel() {
		return nil, fmt.Errorf("%w: %s", ErrCannotCancel, existing.Status)
	}
	// The reversal restocks the stored warehouse, which must be the
	// company's like any other stock movement.
	if err := s.requireOrderWarehouse(ctx, existing); err != nil {
		return nil, err
	}

	// Only a CONFIRMED order has reduced stock (CanCancel excludes
	// IN_TRANSIT and later).
	wasConfirmed := existing.Status == StatusConfirmed
	items := deliveryItems(existing, "X", "Cancelled", req.CancelledBy)

	err = s.repo.WithTxIsolation(ctx, pgx.ReadCommitted, func(ctx context.Context, tx TxRepository) error {
		if err := tx.LockSalesOrderLines(ctx, existing.SalesOrderID); err != nil {
			return err
		}
		// The restock decision rests on the status read above: if a
		// concurrent Confirm (or Cancel) committed since, cancelling with
		// the stale status would skip the restock of stock that Confirm
		// reduced. Re-check it under the row lock.
		current, err := tx.LockDeliveryOrder(ctx, companyID, id)
		if err != nil {
			return err
		}
		if current != existing.Status {
			return fmt.Errorf("%w: %s is now %s", ErrStatusChanged, existing.DocNumber, current)
		}
		updates := map[string]interface{}{
			"notes": appendedLine("Cancelled: " + req.Reason),
		}
		if err := tx.UpdateStatus(ctx, companyID, id, []Status{StatusDraft, StatusConfirmed}, StatusCancelled, updates); err != nil {
			return err
		}
		if !wasConfirmed {
			return nil
		}
		for _, line := range existing.Lines {
			if err := tx.UpdateLineQuantity(ctx, line.ID, 0); err != nil {
				return fmt.Errorf("reset line %d: %w", line.ID, err)
			}
		}
		if s.inventory != nil {
			if err := s.inventory.RestockTx(ctx, tx.PGXTx(), items); err != nil {
				return fmt.Errorf("restore inventory: %w", err)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if wasConfirmed && s.inventory != nil {
		s.inventory.AuditRestock(ctx, items)
	}

	return s.repo.GetByID(ctx, companyID, id)
}

// GetByID retrieves a delivery order of the company by ID.
func (s *Service) GetByID(ctx context.Context, id, companyID int64) (*DeliveryOrder, error) {
	return s.orderForCompany(ctx, id, companyID)
}

// orderForCompany loads a delivery order and hides one of another company:
// an order whose company is not companyID (or a companyID of 0, a session
// without a company) answers ErrNotFound, as an unknown id does.
func (s *Service) orderForCompany(ctx context.Context, id, companyID int64) (*DeliveryOrder, error) {
	if companyID <= 0 {
		return nil, ErrNotFound
	}
	do, err := s.repo.GetByID(ctx, companyID, id)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("get delivery order: %w", err)
	}
	return do, nil
}

// GetWithDetails retrieves a delivery order of the company with enriched
// details; another company's order answers ErrNotFound.
func (s *Service) GetWithDetails(ctx context.Context, id, companyID int64) (*WithDetails, error) {
	if companyID <= 0 {
		return nil, ErrNotFound
	}
	return s.repo.GetWithDetails(ctx, companyID, id)
}

// GetLinesWithDetails retrieves lines with product details.
func (s *Service) GetLinesWithDetails(ctx context.Context, doID int64) ([]LineWithDetails, error) {
	return s.repo.GetLinesWithDetails(ctx, doID)
}

// List returns a paginated list of delivery orders.
func (s *Service) List(ctx context.Context, req ListRequest) ([]WithDetails, int, error) {
	return s.repo.List(ctx, req)
}

// GetDeliverableSOLines retrieves SO lines that can still be delivered.
func (s *Service) GetDeliverableSOLines(ctx context.Context, companyID, salesOrderID int64) ([]DeliverableSOLine, error) {
	soDetails, err := s.repo.GetSalesOrderDetails(ctx, companyID, salesOrderID)
	if err != nil {
		return nil, fmt.Errorf("get sales order: %w", err)
	}

	if soDetails.Status != "CONFIRMED" && soDetails.Status != "PROCESSING" {
		return nil, fmt.Errorf("%w, got: %s", ErrSONotDeliverable, soDetails.Status)
	}

	return s.repo.GetDeliverableSOLines(ctx, salesOrderID)
}

// CreateReturnDeliveryOrder creates a new return delivery order from an
// original DO of req.CompanyID; another company's DO answers ErrNotFound.
func (s *Service) CreateReturnDeliveryOrder(ctx context.Context, req CreateReturnRequest, createdBy int64) (*ReturnDeliveryOrder, error) {
	original, err := s.orderForCompany(ctx, req.OriginalDeliveryOrderID, req.CompanyID)
	if err != nil {
		return nil, err
	}

	if original.Status != StatusDelivered {
		return nil, ErrNotDelivered
	}

	if len(req.Lines) == 0 {
		return nil, ErrEmptyLines
	}

	originalLineMap := make(map[int64]*Line)
	for i := range original.Lines {
		originalLineMap[original.Lines[i].ID] = &original.Lines[i]
	}
	requestedQty := make(map[int64]float64)

	for _, lineReq := range req.Lines {
		originalLine, ok := originalLineMap[lineReq.DeliveryOrderLineID]
		if !ok {
			return nil, fmt.Errorf("%w: delivery order line %d not found", ErrReturnLine, lineReq.DeliveryOrderLineID)
		}
		if lineReq.ProductID != originalLine.ProductID {
			return nil, fmt.Errorf("%w on line %d", ErrProductMismatch, lineReq.DeliveryOrderLineID)
		}
		if err := checkQuantity(lineReq.QuantityReturned); err != nil {
			return nil, fmt.Errorf("return line %d: %w", lineReq.DeliveryOrderLineID, err)
		}
		// !(a && b) so a NaN price refuses; the column is NUMERIC(18,2).
		if !(lineReq.UnitPrice >= 0 && lineReq.UnitPrice <= salesshared.MaxAmount) {
			return nil, fmt.Errorf("%w: return line %d: unit price is out of range", ErrQuantityTooLarge, lineReq.DeliveryOrderLineID)
		}
		requestedQty[lineReq.DeliveryOrderLineID] += lineReq.QuantityReturned
		if !(requestedQty[lineReq.DeliveryOrderLineID] <= originalLine.QuantityDelivered) {
			return nil, fmt.Errorf("%w: quantity returned exceeds delivered quantity on line %d", ErrReturnExceedsDelivered, lineReq.DeliveryOrderLineID)
		}
	}

	if err := s.checkRestockWarehouses(ctx, req.CompanyID, original.WarehouseID, req.Lines); err != nil {
		return nil, err
	}

	number, err := s.repo.GenerateReturnDocNumber(ctx, req.CompanyID, req.ReturnDate)
	if err != nil {
		return nil, fmt.Errorf("generate doc number: %w", err)
	}

	var rdoID int64
	err = s.repo.WithTxIsolation(ctx, pgx.ReadCommitted, func(ctx context.Context, tx TxRepository) error {
		// Lock the delivery order's lines, then sum what other returns take
		// back: a concurrent return of the same delivery waits here and,
		// under READ COMMITTED, sums after the earlier one committed. The
		// trigger enforce_return_delivery_quantity stays the backstop
		// (InsertReturnLine maps it to the same error).
		if err := tx.LockDeliveryOrderLines(ctx, original.ID); err != nil {
			return err
		}
		if err := checkReturnedQuantities(ctx, tx, original.ID, requestedQty); err != nil {
			return err
		}

		do := ReturnDeliveryOrder{
			Number:                  number,
			CompanyID:               req.CompanyID,
			CustomerID:              original.CustomerID,
			OriginalDeliveryOrderID: original.ID,
			WarehouseID:             original.WarehouseID,
			ReturnDate:              req.ReturnDate,
			Status:                  ReturnStatusDraft,
			Reason:                  req.Reason,
			Notes:                   req.Notes,
			CreatedBy:               createdBy,
		}
		id, err := tx.CreateReturnDeliveryOrder(ctx, do)
		if err != nil {
			return fmt.Errorf("create return delivery order: %w", err)
		}
		rdoID = id

		for _, lineReq := range req.Lines {
			line := ReturnLine{
				ReturnDeliveryOrderID: rdoID,
				DeliveryOrderLineID:   lineReq.DeliveryOrderLineID,
				ProductID:             lineReq.ProductID,
				QuantityReturned:      lineReq.QuantityReturned,
				UnitPrice:             lineReq.UnitPrice,
				RestockWarehouseID:    lineReq.RestockWarehouseID,
				LotNumber:             lineReq.LotNumber,
				SerialNumbers:         lineReq.SerialNumbers,
				Notes:                 lineReq.Notes,
				LineOrder:             lineReq.LineOrder,
			}
			if _, err := tx.InsertReturnLine(ctx, line); err != nil {
				return fmt.Errorf("insert return line: %w", err)
			}
		}

		return nil
	})

	if err != nil {
		return nil, err
	}

	return s.repo.GetReturnByID(ctx, req.CompanyID, rdoID)
}

// checkReturnedQuantities refuses a return whose requested quantity per
// delivery order line (requestedQty), added to what returns that are not
// CANCELLED already take back, exceeds the line's delivered quantity. The
// caller holds LockDeliveryOrderLines.
func checkReturnedQuantities(ctx context.Context, tx TxRepository, deliveryOrderID int64, requestedQty map[int64]float64) error {
	rows, err := tx.ReturnedQuantities(ctx, deliveryOrderID)
	if err != nil {
		return err
	}
	byLine := make(map[int64]ReturnedQuantity, len(rows))
	for _, r := range rows {
		byLine[r.DeliveryOrderLineID] = r
	}
	for lineID, qty := range requestedQty {
		r, ok := byLine[lineID]
		if !ok {
			return fmt.Errorf("%w: delivery order line %d not found", ErrReturnLine, lineID)
		}
		if !(r.QuantityReturned+qty <= r.QuantityDelivered) {
			return fmt.Errorf("%w: line %d delivered %.2f, returned %.2f, requested %.2f",
				ErrReturnExceedsDelivered, lineID, r.QuantityDelivered, r.QuantityReturned, qty)
		}
	}
	return nil
}

// checkRestockWarehouses refuses a return line whose restock warehouse
// (a form field) is not a warehouse of the company; 0 or nil falls back to
// the original delivery's warehouse, which must be the company's too.
func (s *Service) checkRestockWarehouses(ctx context.Context, companyID, fallbackWarehouseID int64, lines []CreateReturnLineReq) error {
	for _, line := range lines {
		warehouseID := fallbackWarehouseID
		if line.RestockWarehouseID != nil && *line.RestockWarehouseID > 0 {
			warehouseID = *line.RestockWarehouseID
		}
		if err := s.requireCompanyWarehouse(ctx, warehouseID, companyID); err != nil {
			return err
		}
	}
	return nil
}

// requireOrderWarehouse refuses a stock movement in an order's stored
// warehouse when it is not a warehouse of the order's company (legacy rows
// from before Create checked it), with Create's error.
func (s *Service) requireOrderWarehouse(ctx context.Context, order *DeliveryOrder) error {
	ok, err := s.repo.WarehouseBelongsToCompany(ctx, order.WarehouseID, order.CompanyID)
	if err != nil {
		return fmt.Errorf("check warehouse: %w", err)
	}
	if !ok {
		return ErrWarehouseNotFound
	}
	return nil
}

// requireReturnWarehouses checks every line's restock warehouse (or the
// fallback to the return's warehouse) against the company.
func (s *Service) requireReturnWarehouses(ctx context.Context, rdo *ReturnDeliveryOrder, companyID int64) error {
	for _, line := range rdo.Lines {
		warehouseID := rdo.WarehouseID
		if line.RestockWarehouseID != nil && *line.RestockWarehouseID > 0 {
			warehouseID = *line.RestockWarehouseID
		}
		if err := s.requireCompanyWarehouse(ctx, warehouseID, companyID); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) requireCompanyWarehouse(ctx context.Context, warehouseID, companyID int64) error {
	ok, err := s.repo.WarehouseBelongsToCompany(ctx, warehouseID, companyID)
	if err != nil {
		return fmt.Errorf("check restock warehouse: %w", err)
	}
	if !ok {
		return ErrRestockWarehouse
	}
	return nil
}

// ConfirmReturnDeliveryOrder confirms a return DO of the company and
// restocks inventory.
func (s *Service) ConfirmReturnDeliveryOrder(ctx context.Context, id, companyID, confirmedBy int64) (*ReturnDeliveryOrder, error) {
	existing, err := s.returnForCompany(ctx, id, companyID)
	if err != nil {
		return nil, err
	}

	if !existing.Status.CanConfirm() {
		return nil, fmt.Errorf("%w: cannot confirm return delivery order in status %s", ErrReturnStatus, existing.Status)
	}

	if len(existing.Lines) == 0 {
		return nil, ErrNoLines
	}
	if err := s.requireReturnWarehouses(ctx, existing, companyID); err != nil {
		return nil, err
	}

	items := returnItems(existing, "C", "confirmed", confirmedBy)
	confirmedAt := time.Now()
	err = s.repo.WithTxIsolation(ctx, pgx.ReadCommitted, func(ctx context.Context, tx TxRepository) error {
		updates := map[string]interface{}{
			"confirmed_by": confirmedBy,
			"confirmed_at": confirmedAt,
		}
		if err := tx.UpdateReturnStatus(ctx, companyID, id, []ReturnStatus{ReturnStatusDraft}, ReturnStatusConfirmed, updates); err != nil {
			return err
		}
		if s.inventory != nil {
			if err := s.inventory.RestockTx(ctx, tx.PGXTx(), items); err != nil {
				return fmt.Errorf("restock inventory: %w", err)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if s.inventory != nil {
		s.inventory.AuditRestock(ctx, items)
	}

	return s.repo.GetReturnByID(ctx, companyID, id)
}

// returnItems builds one inventory item per return line, restocking into the
// line's restock warehouse (or the return's), each with its own adjustment
// code RDO-<number>-<kind>-<returnLineID>. Quantities are positive, and the
// goods come back at the cost at which they were delivered.
func returnItems(rdo *ReturnDeliveryOrder, kind, verb string, actorID int64) []InventoryItem {
	items := make([]InventoryItem, 0, len(rdo.Lines))
	for _, line := range rdo.Lines {
		warehouseID := rdo.WarehouseID
		if line.RestockWarehouseID != nil && *line.RestockWarehouseID > 0 {
			warehouseID = *line.RestockWarehouseID
		}
		items = append(items, InventoryItem{
			WarehouseID: warehouseID,
			ProductID:   line.ProductID,
			Quantity:    line.QuantityReturned,
			CostOf:      deliveryCode(rdo.OriginalDeliveryOrderDoc, "C", line.DeliveryOrderLineID),
			Code:        fmt.Sprintf("RDO-%s-%s-%d", rdo.Number, kind, line.ID),
			Note:        fmt.Sprintf("Return delivery %s %s", rdo.Number, verb),
			ActorID:     actorID,
			RefModule:   "RETURN_DELIVERY",
			RefID:       fmt.Sprintf("%d", rdo.ID),
		})
	}
	return items
}

// CancelReturnDeliveryOrder cancels a return DO of the company and reverses
// the stock if confirmed.
func (s *Service) CancelReturnDeliveryOrder(ctx context.Context, id, companyID, cancelledBy int64, reason string) (*ReturnDeliveryOrder, error) {
	existing, err := s.returnForCompany(ctx, id, companyID)
	if err != nil {
		return nil, err
	}

	if !existing.Status.CanCancel() {
		return nil, fmt.Errorf("%w: cannot cancel return delivery order in status %s", ErrReturnStatus, existing.Status)
	}

	wasConfirmed := existing.Status == ReturnStatusConfirmed
	if wasConfirmed {
		if err := s.requireReturnWarehouses(ctx, existing, companyID); err != nil {
			return nil, err
		}
	}
	items := returnItems(existing, "X", "cancelled", cancelledBy)

	// The conditional update expects the status read above (DRAFT or
	// CONFIRMED by CanCancel): a return confirmed since would otherwise be
	// cancelled without reversing its restock.
	err = s.repo.WithTxIsolation(ctx, pgx.ReadCommitted, func(ctx context.Context, tx TxRepository) error {
		// Lock the return row first, so the credit-note check below and the
		// status change act on the same committed state of the return.
		current, err := tx.LockReturnDeliveryOrder(ctx, companyID, id)
		if err != nil {
			return err
		}
		if current != existing.Status {
			return fmt.Errorf("%w: %s is now %s", ErrStatusChanged, existing.Number, current)
		}
		hasCreditNote, err := tx.HasCreditNoteForReturn(ctx, id)
		if err != nil {
			return err
		}
		if hasCreditNote {
			return ErrCreditNote
		}
		updates := map[string]interface{}{
			"voided_by": cancelledBy,
			"voided_at": time.Now(),
			"reason":    reason,
		}
		if err := tx.UpdateReturnStatus(ctx, companyID, id, []ReturnStatus{existing.Status}, ReturnStatusCancelled, updates); err != nil {
			return err
		}
		if wasConfirmed && s.inventory != nil {
			if err := s.inventory.ReduceTx(ctx, tx.PGXTx(), items); err != nil {
				return fmt.Errorf("reverse restock inventory: %w", err)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if wasConfirmed && s.inventory != nil {
		s.inventory.AuditReduce(ctx, items)
	}

	return s.repo.GetReturnByID(ctx, companyID, id)
}

// GetReturnByID retrieves a return delivery order of the company by ID.
func (s *Service) GetReturnByID(ctx context.Context, id, companyID int64) (*ReturnDeliveryOrder, error) {
	return s.returnForCompany(ctx, id, companyID)
}

// returnForCompany loads a return delivery order and hides one of another
// company (or any, for a companyID of 0) behind ErrNotFound.
func (s *Service) returnForCompany(ctx context.Context, id, companyID int64) (*ReturnDeliveryOrder, error) {
	if companyID <= 0 {
		return nil, ErrNotFound
	}
	rdo, err := s.repo.GetReturnByID(ctx, companyID, id)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("get return delivery order: %w", err)
	}
	return rdo, nil
}

// ListReturns returns a paginated list of return delivery orders.
func (s *Service) ListReturns(ctx context.Context, req ListReturnRequest) ([]ReturnDeliveryOrderWithDetails, int, error) {
	if req.Limit == 0 {
		req.Limit = 50
	}
	return s.repo.ListReturns(ctx, req)
}
