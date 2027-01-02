package orders

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/odyssey-erp/odyssey-erp/internal/sales/customers"
	"github.com/odyssey-erp/odyssey-erp/internal/sales/prices"
	"github.com/odyssey-erp/odyssey-erp/internal/sales/quotations"
	"github.com/odyssey-erp/odyssey-erp/internal/sales/shared"
	appshared "github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
)

var (
	ErrInvalidStatus = errors.New("invalid status transition")
	// ErrHasDeliveries: a delivery order reserves goods of the order, or they are on their way.
	ErrHasDeliveries = fmt.Errorf("%w: order has deliveries under way", ErrInvalidStatus)
	// ErrQuotationCustomerMismatch reports a sales order whose customer is not
	// the customer of the quotation it converts.
	ErrQuotationCustomerMismatch = errors.New("quotation belongs to a different customer")
	// ErrQuotationCurrency reports a sales order in another currency than its quotation, whose prices it takes.
	ErrQuotationCurrency = errors.New("quotation is in another currency")
	// ErrQuotationNotApproved: only an approved quotation becomes an order, and once.
	ErrQuotationNotApproved = errors.New("quotation must be approved to create sales order")
)

// cancellableStatuses are the statuses a sales order can be cancelled from.
var cancellableStatuses = []SalesOrderStatus{SalesOrderStatusDraft, SalesOrderStatusConfirmed, SalesOrderStatusProcessing}

type Service struct {
	repo         Repository
	customerRepo customers.Repository
	quoteRepo    quotations.Repository
	rates        Rates
	lists        sqlc.DBTX // of prices; nil where there are none
}

func NewService(repo Repository, customerRepo customers.Repository, quoteRepo quotations.Repository) *Service {
	return &Service{
		repo:         repo,
		customerRepo: customerRepo,
		quoteRepo:    quoteRepo,
	}
}

// ByLists makes the prices of lines those of the price lists.
func (s *Service) ByLists(db sqlc.DBTX) { s.lists = db }

func (s *Service) settle(ctx context.Context, terms prices.Terms, may bool, before prices.Before, lines []CreateSalesOrderLineReq) error {
	if s.lists == nil {
		return nil
	}
	asked := make([]prices.Line, len(lines))
	for i, l := range lines {
		asked[i] = prices.Line{ProductID: l.ProductID, Quantity: l.sold().Quantity, Price: l.sold().Price, Discount: l.DiscountPercent, Unit: l.soldBy(), Of: l.Written.Unit, Known: l.Known, Auto: l.Auto, Basis: prices.Basis{Reason: l.Basis.Reason}}
	}
	if err := prices.Settle(ctx, s.lists, terms, may, before, asked); err != nil {
		return err
	}
	for i, l := range asked {
		lines[i].DiscountPercent, lines[i].Basis = l.Discount, l.Basis
		lines[i].Quantity, lines[i].UOM, lines[i].UnitPrice, lines[i].Written = l.Base.Quantity, l.Base.Unit, l.Base.Price, l.Base.Written
	}
	return nil
}

// quoted is what a quotation has promised, on whatever day the order is.
func quoted(q *quotations.Quotation) prices.Before {
	lines := quotations.AsPriced(q.Lines)
	for i := range lines {
		lines[i].Agreed = true
	}
	return prices.Before{Currency: q.Currency, Day: q.QuoteDate, Lines: lines}
}

// before is an order as prices sees it, before somebody changes it.
func (s *Service) before(ctx context.Context, order *SalesOrder) (prices.Before, error) {
	before := prices.Before{Currency: order.Currency, Day: order.OrderDate}
	if s.lists == nil {
		return before, nil
	}
	var promised []prices.Line
	if order.QuotationID != nil {
		q, err := quotations.ForCompany(ctx, s.quoteRepo, order.CompanyID, *order.QuotationID)
		if err != nil {
			return before, fmt.Errorf("quotation of the order: %w", err)
		}
		promised = quoted(q).Lines
	}
	for _, l := range order.Lines {
		line := prices.Line{ProductID: l.ProductID, Quantity: l.Sold().Quantity, Price: l.Sold().Price, Discount: l.DiscountPercent, Unit: l.SoldBy(), Of: l.Written.Unit, Basis: l.Basis}
		i := slices.IndexFunc(promised, func(p prices.Line) bool {
			return p.ProductID == line.ProductID && p.Of.ID == line.Of.ID && p.Quantity == line.Quantity && p.Price == line.Price && p.Discount == line.Discount
		})
		if i >= 0 {
			line.Agreed = true
			promised = slices.Delete(promised, i, i+1)
		}
		before.Lines = append(before.Lines, line)
	}
	return before, nil
}

// again are the lines of an order of which only the day changes, nil if no price depends on it.
func again(lines []SalesOrderLine) *[]CreateSalesOrderLineReq {
	if !slices.ContainsFunc(lines, func(l SalesOrderLine) bool { return l.Found() }) {
		return nil
	}
	same := make([]CreateSalesOrderLineReq, len(lines))
	for i, l := range lines {
		same[i] = CreateSalesOrderLineReq{ProductID: l.ProductID, Description: l.Description, Quantity: l.Quantity, UOM: l.UOM, UnitPrice: l.UnitPrice, Written: l.Written, Known: true, DiscountPercent: l.DiscountPercent, TaxPercent: l.TaxPercent, Notes: l.Notes, LineOrder: l.LineOrder, Auto: l.Found()}
		if l.FulfillmentWarehouseID != nil {
			same[i].FulfillmentWarehouseID = *l.FulfillmentWarehouseID
		}
	}
	return &same
}

// Create creates a DRAFT sales order of req.CompanyID. Every reference must
// belong to that company: the customer (customers.ErrNotFound), the quotation
// it converts (quotations.ErrNotFound, and the quotation's customer must be
// the order's: ErrQuotationCustomerMismatch), each line's fulfillment
// warehouse (ErrWarehouseNotAvailable, checked before anything is written)
// and each line product, which must be shared or the company's
// (ErrProductNotAvailable, enforced by InsertLine). The request must first
// pass its field tags, including at least one line (a *shared.ValidationError
// otherwise).
func (s *Service) Create(ctx context.Context, req CreateSalesOrderRequest, createdBy int64) (*SalesOrder, error) {
	if err := shared.Struct(req); err != nil {
		return nil, err
	}
	var before prices.Before // what was quoted stays
	if req.QuotationID != nil {
		q, err := quotations.ForCompany(ctx, s.quoteRepo, req.CompanyID, *req.QuotationID)
		if err != nil {
			return nil, fmt.Errorf("verify quotation: %w", err)
		}
		if q.CustomerID != req.CustomerID {
			return nil, ErrQuotationCustomerMismatch
		}
		if !strings.EqualFold(strings.TrimSpace(q.Currency), strings.TrimSpace(req.Currency)) {
			return nil, ErrQuotationCurrency
		}
		before = quoted(q)
	}
	if err := s.settle(ctx, prices.Terms{CompanyID: req.CompanyID, CustomerID: req.CustomerID, Currency: req.Currency, Day: req.OrderDate}, req.MayPrice, before, req.Lines); err != nil {
		return nil, err
	}
	return s.create(ctx, req, createdBy, nil)
}

// CreateWithMapping creates the order like Create and, in the same
// transaction, records it as the remote object m names
// (connector_object_mappings). When the mapping cannot be written (for
// example a concurrent import already mapped the remote object: the unique
// violation of MarketplaceRemoteMappingConstraint) the order is rolled back
// and the error returned.
func (s *Service) CreateWithMapping(ctx context.Context, req CreateSalesOrderRequest, createdBy int64, m ExternalOrderMapping) (*SalesOrder, error) {
	for i := range req.Lines { // the customer has paid these prices
		req.Lines[i].Basis = prices.Basis{Source: prices.OfShop}
	}
	return s.create(ctx, req, createdBy, func(ctx context.Context, repo Repository, orderID int64) error {
		return repo.CreateOrderMapping(ctx, req.CompanyID, orderID, m)
	})
}

// create is Create with inTx, when non-nil, run inside the order
// transaction after the order and its lines are inserted.
func (s *Service) create(ctx context.Context, req CreateSalesOrderRequest, createdBy int64, inTx func(ctx context.Context, repo Repository, orderID int64) error) (*SalesOrder, error) {
	if err := shared.Struct(req); err != nil {
		return nil, err
	}
	_, err := customers.Buying(ctx, s.customerRepo, req.CompanyID, req.CustomerID)
	if err != nil {
		return nil, fmt.Errorf("verify customer: %w", err)
	}

	var quotedBy int64
	if req.QuotationID != nil {
		q, err := quotations.ForCompany(ctx, s.quoteRepo, req.CompanyID, *req.QuotationID)
		if err != nil {
			return nil, fmt.Errorf("verify quotation: %w", err)
		}
		if q.CustomerID != req.CustomerID {
			return nil, ErrQuotationCustomerMismatch
		}
		if q.Expired(req.OrderDate) {
			return nil, quotations.ErrExpired
		}
		if req.OrderDate.Format(time.DateOnly) < q.QuoteDate.Format(time.DateOnly) {
			return nil, appshared.NewValidationError("", "Tanggal pesanan tidak dapat sebelum tanggal penawaran / The order cannot be dated before the quotation")
		}
		if q.Status != quotations.QuotationStatusApproved {
			return nil, ErrQuotationNotApproved
		}
		quotedBy = q.CreatedBy
	}

	checkedWarehouses := make(map[int64]bool)
	for _, lineReq := range req.Lines {
		if err := validateFulfillmentLine(lineReq); err != nil {
			return nil, err
		}
		if checkedWarehouses[lineReq.FulfillmentWarehouseID] {
			continue
		}
		ok, err := s.repo.WarehouseBelongsToCompany(ctx, req.CompanyID, lineReq.FulfillmentWarehouseID)
		if err != nil {
			return nil, fmt.Errorf("verify fulfillment warehouse: %w", err)
		}
		if !ok {
			return nil, ErrWarehouseNotAvailable
		}
		checkedWarehouses[lineReq.FulfillmentWarehouseID] = true
	}

	// Amounts are computed (and checked against the columns) before the
	// document number is drawn, so a refused order uses no number.
	var nets, taxes, totals []float64
	for i, lineReq := range req.Lines {
		discount, tax, lineTotal, net := shared.CalculateLineTotals(
			lineReq.sold().Quantity,
			lineReq.sold().Price,
			lineReq.DiscountPercent,
			lineReq.TaxPercent,
		)
		if err := shared.CheckLineAmounts(i+1, discount, tax, lineTotal, net); err != nil {
			return nil, err
		}
		nets = append(nets, net)
		taxes = append(taxes, tax)
		totals = append(totals, lineTotal)
	}

	subtotal, taxAmount, totalAmount := shared.SumMoney(nets), shared.SumMoney(taxes), shared.SumMoney(totals)
	if err := shared.CheckHeaderAmounts(subtotal, taxAmount, totalAmount); err != nil {
		return nil, err
	}

	docNumber, err := s.repo.GenerateNumber(ctx, req.CompanyID, req.OrderDate)
	if err != nil {
		return nil, fmt.Errorf("generate doc number: %w", err)
	}

	order := SalesOrder{
		DocNumber:            docNumber,
		CompanyID:            req.CompanyID,
		CustomerID:           req.CustomerID,
		QuotationID:          req.QuotationID,
		OrderDate:            req.OrderDate,
		ExpectedDeliveryDate: req.ExpectedDeliveryDate,
		Status:               SalesOrderStatusDraft,
		Currency:             req.Currency,
		Subtotal:             subtotal,
		TaxAmount:            taxAmount,
		TotalAmount:          totalAmount,
		Notes:                req.Notes,
		CreatedBy:            createdBy,
	}

	var orderID int64
	err = s.repo.WithTx(ctx, func(ctx context.Context, repo Repository) error {
		id, err := repo.Create(ctx, order)
		if err != nil {
			return fmt.Errorf("create order: %w", err)
		}
		orderID = id
		// Who made the quotation has set the terms of the order, and does not let it over the credit limit.
		if quotedBy != 0 && quotedBy != createdBy {
			if err := repo.Update(ctx, req.CompanyID, id, map[string]any{"filled_in_by": quotedBy}); err != nil {
				return fmt.Errorf("record who made the quotation: %w", err)
			}
		}

		for i, lineReq := range req.Lines {
			discount, tax, lineTotal, _ := shared.CalculateLineTotals(
				lineReq.sold().Quantity,
				lineReq.sold().Price,
				lineReq.DiscountPercent,
				lineReq.TaxPercent,
			)

			warehouseID := lineReq.FulfillmentWarehouseID
			line := SalesOrderLine{
				SalesOrderID:           orderID,
				ProductID:              lineReq.ProductID,
				FulfillmentWarehouseID: &warehouseID,
				Description:            lineReq.Description,
				Quantity:               lineReq.Quantity,
				UOM:                    lineReq.UOM,
				UnitPrice:              lineReq.UnitPrice,
				DiscountPercent:        lineReq.DiscountPercent,
				DiscountAmount:         discount,
				TaxPercent:             lineReq.TaxPercent,
				TaxAmount:              tax,
				LineTotal:              lineTotal,
				Notes:                  lineReq.Notes,
				LineOrder:              lineReq.LineOrder,
				Basis:                  lineReq.Basis,
				Written:                lineReq.Written,
			}
			if line.LineOrder == 0 {
				line.LineOrder = i + 1
			}

			_, err := repo.InsertLine(ctx, req.CompanyID, line)
			if err != nil {
				return fmt.Errorf("insert order line: %w", err)
			}
		}

		if req.QuotationID != nil {
			if err := repo.UpdateQuotationStatus(ctx, req.CompanyID, *req.QuotationID, quotations.QuotationStatusConverted); err != nil {
				return fmt.Errorf("update quotation status: %w", err)
			}
		}
		if inTx != nil {
			return inTx(ctx, repo, orderID)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	return s.repo.Get(ctx, req.CompanyID, orderID)
}

// Update changes a DRAFT sales order of the company. req.Lines nil keeps the
// lines (a header-only update); a non-nil req.Lines replaces them and must
// hold at least one valid line.
func (s *Service) Update(ctx context.Context, companyID, id int64, req UpdateSalesOrderRequest) (*SalesOrder, error) {
	if req.Lines != nil && len(*req.Lines) == 0 {
		return nil, shared.NoLines()
	}
	if err := shared.Struct(req); err != nil {
		return nil, err
	}
	existing, err := s.orderForCompany(ctx, companyID, id)
	if err != nil {
		return nil, fmt.Errorf("get order: %w", err)
	}

	if existing.Status != SalesOrderStatusDraft {
		return nil, fmt.Errorf("%w: can only update DRAFT orders", ErrInvalidStatus)
	}

	var nets, taxes, totals []float64
	var linesToInsert []SalesOrderLine

	if req.Lines == nil && s.lists != nil && req.OrderDate != nil && !prices.SameDay(*req.OrderDate, existing.OrderDate) {
		req.Lines = again(existing.Lines)
	}
	if req.Lines != nil {
		terms := prices.Terms{CompanyID: companyID, CustomerID: existing.CustomerID, Currency: existing.Currency, Day: existing.OrderDate}
		if req.OrderDate != nil {
			terms.Day = *req.OrderDate
		}
		before, err := s.before(ctx, existing)
		if err != nil {
			return nil, err
		}
		if err := s.settle(ctx, terms, req.MayPrice, before, *req.Lines); err != nil {
			return nil, err
		}
		for i, lineReq := range *req.Lines {
			if err := validateFulfillmentLine(lineReq); err != nil {
				return nil, err
			}
			discount, tax, lineTotal, net := shared.CalculateLineTotals(
				lineReq.sold().Quantity,
				lineReq.sold().Price,
				lineReq.DiscountPercent,
				lineReq.TaxPercent,
			)
			if err := shared.CheckLineAmounts(i+1, discount, tax, lineTotal, net); err != nil {
				return nil, err
			}
			nets = append(nets, net)
			taxes = append(taxes, tax)
			totals = append(totals, lineTotal)

			warehouseID := lineReq.FulfillmentWarehouseID
			line := SalesOrderLine{
				SalesOrderID:           id,
				ProductID:              lineReq.ProductID,
				FulfillmentWarehouseID: &warehouseID,
				Description:            lineReq.Description,
				Quantity:               lineReq.Quantity,
				UOM:                    lineReq.UOM,
				UnitPrice:              lineReq.UnitPrice,
				DiscountPercent:        lineReq.DiscountPercent,
				DiscountAmount:         discount,
				TaxPercent:             lineReq.TaxPercent,
				TaxAmount:              tax,
				LineTotal:              lineTotal,
				Notes:                  lineReq.Notes,
				LineOrder:              lineReq.LineOrder,
				Basis:                  lineReq.Basis,
				Written:                lineReq.Written,
			}
			if line.LineOrder == 0 {
				line.LineOrder = i + 1
			}
			linesToInsert = append(linesToInsert, line)
		}
	}
	subtotal, taxAmount, totalAmount := existing.Subtotal, existing.TaxAmount, existing.TotalAmount
	if req.Lines != nil {
		// Header totals are sums of the rounded line values.
		subtotal, taxAmount, totalAmount = shared.SumMoney(nets), shared.SumMoney(taxes), shared.SumMoney(totals)
		if err := shared.CheckHeaderAmounts(subtotal, taxAmount, totalAmount); err != nil {
			return nil, err
		}
	}

	updates := make(map[string]interface{})
	if req.ActorID != 0 {
		updates["filled_in_by"] = req.ActorID
	}
	if req.OrderDate != nil {
		updates["order_date"] = *req.OrderDate
	}
	if req.ExpectedDeliveryDate != nil {
		updates["expected_delivery_date"] = *req.ExpectedDeliveryDate
	} else if req.Whole {
		updates["expected_delivery_date"] = nil
	}
	if req.Notes != nil {
		updates["notes"] = *req.Notes
	}
	if req.Lines != nil {
		updates["subtotal"] = subtotal
		updates["tax_amount"] = taxAmount
		updates["total_amount"] = totalAmount
	}

	// Lines before the order, as everybody locks them, or this and a cancellation wait for each other.
	err = s.repo.WithTxIsolation(ctx, pgx.ReadCommitted, func(ctx context.Context, repo Repository) error {
		if err := repo.LockLines(ctx, id); err != nil {
			return err
		}
		// Always run the conditional header UPDATE (it sets updated_at and
		// only matches a DRAFT order): a status change since the pre-check
		// aborts here, before any line is deleted or inserted.
		if err := repo.Update(ctx, companyID, id, updates); err != nil {
			return err
		}

		if req.Lines != nil {
			if err := repo.DeleteLines(ctx, id); err != nil {
				return err
			}
			for _, line := range linesToInsert {
				if _, err := repo.InsertLine(ctx, companyID, line); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("update order: %w", err)
	}

	return s.orderForCompany(ctx, companyID, id)
}

func validateFulfillmentLine(line CreateSalesOrderLineReq) error {
	if line.ProductID <= 0 || line.FulfillmentWarehouseID <= 0 || line.Quantity <= 0 || line.UOM == "" || line.UnitPrice < 0 || line.DiscountPercent < 0 || line.DiscountPercent > 100 || line.TaxPercent < 0 || line.TaxPercent > 100 {
		return errors.New("each sales order line requires a valid fulfillment warehouse and item values")
	}
	return nil
}

// Cancel cancels an order, or the rest of one of which a part was delivered: that order is done then.
func (s *Service) Cancel(ctx context.Context, companyID, id int64, cancelledBy int64, reason string) (*SalesOrder, error) {
	return s.cancel(ctx, companyID, id, cancelledBy, reason, true)
}

// CancelUntouched cancels an order as a whole. If anything was delivered or is under way, it is ErrHasDeliveries: that is
// for somebody to look at.
func (s *Service) CancelUntouched(ctx context.Context, companyID, id int64, cancelledBy int64, reason string) (*SalesOrder, error) {
	return s.cancel(ctx, companyID, id, cancelledBy, reason, false)
}

func (s *Service) cancel(ctx context.Context, companyID, id int64, cancelledBy int64, reason string, rest bool) (*SalesOrder, error) {
	existing, err := s.orderForCompany(ctx, companyID, id)
	if err != nil {
		return nil, fmt.Errorf("get order: %w", err)
	}

	if existing.Status == SalesOrderStatusCancelled || existing.Status == SalesOrderStatusCompleted {
		return nil, fmt.Errorf("%w: order is already final", ErrInvalidStatus)
	}

	// One READ COMMITTED transaction: take the lines lock every delivery
	// writer takes first, then look for deliveries, then flip the status. A
	// delivery Create racing this blocks on the lock and re-reads the status.
	err = s.repo.WithTxIsolation(ctx, pgx.ReadCommitted, func(ctx context.Context, repo Repository) error {
		if err := repo.LockLines(ctx, id); err != nil {
			return err
		}
		pending, err := repo.CountPendingDeliveries(ctx, companyID, id)
		if err != nil {
			return fmt.Errorf("count pending deliveries: %w", err)
		}
		if pending > 0 {
			return ErrHasDeliveries
		}
		open, err := repo.CountOpenDeliveries(ctx, companyID, id)
		if err != nil {
			return fmt.Errorf("count open deliveries: %w", err)
		}
		delivered, err := repo.DeliveredQuantity(ctx, id)
		if err != nil {
			return fmt.Errorf("sum delivered quantity: %w", err)
		}
		status := SalesOrderStatusCancelled
		if open > 0 || delivered > 0 { // what was delivered stays, and the rest is not
			if !rest {
				return ErrHasDeliveries
			}
			status = SalesOrderStatusCompleted
		}
		return repo.UpdateStatus(ctx, companyID, id, cancellableStatuses, status, cancelledBy, &reason)
	})
	if err != nil {
		return nil, fmt.Errorf("cancel order: %w", err)
	}

	return s.orderForCompany(ctx, companyID, id)
}

// Get returns a sales order of the company; another company's order (or a
// companyID <= 0) answers ErrNotFound.
func (s *Service) Get(ctx context.Context, companyID, id int64) (*SalesOrder, error) {
	return s.orderForCompany(ctx, companyID, id)
}

// orderForCompany loads a sales order through the company-scoped repository
// and hides one of another company: an order whose company is not
// companyID, or a companyID <= 0 (a session without a company), answers
// ErrNotFound as an unknown id does (the delivery orderForCompany pattern).
func (s *Service) orderForCompany(ctx context.Context, companyID, id int64) (*SalesOrder, error) {
	if companyID <= 0 {
		return nil, ErrNotFound
	}
	o, err := s.repo.Get(ctx, companyID, id)
	if err != nil {
		return nil, err
	}
	if o.CompanyID != companyID {
		return nil, ErrNotFound
	}
	return o, nil
}

func (s *Service) List(ctx context.Context, req ListSalesOrdersRequest) ([]SalesOrderWithDetails, int, error) {
	return s.repo.List(ctx, req)
}
