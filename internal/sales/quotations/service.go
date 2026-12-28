package quotations

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/odyssey-erp/odyssey-erp/internal/sales/customers"
	"github.com/odyssey-erp/odyssey-erp/internal/sales/prices"
	"github.com/odyssey-erp/odyssey-erp/internal/sales/shared"
	appshared "github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
)

var (
	ErrInvalidStatus = errors.New("invalid status transition")
	// ErrExpired: the customer accepts after the last day of the quotation.
	ErrExpired = errors.New("the quotation has expired")
)

type Service struct {
	repo         Repository
	customerRepo customers.Repository
	lists        sqlc.DBTX // of prices; nil where there are none
}

func NewService(repo Repository, customerRepo customers.Repository) *Service {
	return &Service{
		repo:         repo,
		customerRepo: customerRepo,
	}
}

// CheckDates refuses a quotation that ends before it begins.
func CheckDates(quoteDate, validUntil time.Time) error {
	if validUntil.Before(quoteDate) {
		return appshared.NewValidationError("", "Hari terakhir berlaku sebelum tanggal penawaran / valid_until must not be before quote_date")
	}
	return nil
}

// ByLists makes the prices of lines those of the price lists.
func (s *Service) ByLists(db sqlc.DBTX) { s.lists = db }

// CheckPrices says whether a quotation would be refused for its prices.
func (s *Service) CheckPrices(ctx context.Context, req CreateQuotationRequest) error {
	return s.settle(ctx, prices.Terms{CompanyID: req.CompanyID, CustomerID: req.CustomerID, Currency: req.Currency, Day: req.QuoteDate}, req.MayPrice, prices.Before{}, slices.Clone(req.Lines))
}

func (s *Service) settle(ctx context.Context, terms prices.Terms, may bool, before prices.Before, lines []CreateQuotationLineReq) error {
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

// again are the lines of a quotation of which only the day changes, nil if no price depends on it.
func again(lines []QuotationLine) *[]CreateQuotationLineReq {
	if !slices.ContainsFunc(lines, func(l QuotationLine) bool { return l.Found() }) {
		return nil
	}
	same := make([]CreateQuotationLineReq, len(lines))
	for i, l := range lines {
		same[i] = CreateQuotationLineReq{ProductID: l.ProductID, Description: l.Description, Quantity: l.Quantity, UOM: l.UOM, UnitPrice: l.UnitPrice, Written: l.Written, Known: true, DiscountPercent: l.DiscountPercent, TaxPercent: l.TaxPercent, Notes: l.Notes, LineOrder: l.LineOrder, Auto: l.Found()}
	}
	return &same
}

// AsPriced returns the lines of a quotation as prices sees them.
func AsPriced(lines []QuotationLine) []prices.Line {
	priced := make([]prices.Line, len(lines))
	for i, l := range lines {
		priced[i] = prices.Line{ProductID: l.ProductID, Quantity: l.Sold().Quantity, Price: l.Sold().Price, Discount: l.DiscountPercent, Unit: l.SoldBy(), Of: l.Written.Unit, Basis: l.Basis}
	}
	return priced
}

// Create creates a DRAFT quotation of req.CompanyID. The request must pass its
// field tags (a *shared.ValidationError otherwise) and carry at least one line
// unless it is a CRM conversion (req.CRMOpportunityID set), which may create a
// zero-line DRAFT that gets its lines before Submit. The customer must belong
// to that company (customers.ErrNotFound otherwise) and every line product
// must be shared or the company's (ErrProductNotAvailable).
func (s *Service) Create(ctx context.Context, req CreateQuotationRequest, createdBy int64) (*Quotation, error) {
	if err := shared.Struct(req); err != nil {
		return nil, err
	}
	if len(req.Lines) == 0 && req.CRMOpportunityID == nil {
		return nil, shared.NoLines()
	}
	if req.CRMOpportunityID != nil {
		existing, err := s.GetByCRMOpportunity(ctx, req.CompanyID, *req.CRMOpportunityID)
		if err == nil {
			return existing, nil
		}
		if !errors.Is(err, ErrNotFound) {
			return nil, fmt.Errorf("find CRM quotation: %w", err)
		}
	}
	if err := CheckDates(req.QuoteDate, req.ValidUntil); err != nil {
		return nil, err
	}

	_, err := customers.Buying(ctx, s.customerRepo, req.CompanyID, req.CustomerID)
	if err != nil {
		return nil, fmt.Errorf("verify customer: %w", err)
	}

	if err := s.settle(ctx, prices.Terms{CompanyID: req.CompanyID, CustomerID: req.CustomerID, Currency: req.Currency, Day: req.QuoteDate}, req.MayPrice, prices.Before{}, req.Lines); err != nil {
		return nil, err
	}

	// Amounts are computed (and checked against the columns) before the
	// document number is drawn, so a refused quotation uses no number.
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

	docNumber, err := s.repo.GenerateNumber(ctx, req.CompanyID, req.QuoteDate)
	if err != nil {
		return nil, fmt.Errorf("generate doc number: %w", err)
	}

	quotation := Quotation{
		DocNumber:        docNumber,
		CompanyID:        req.CompanyID,
		CustomerID:       req.CustomerID,
		QuoteDate:        req.QuoteDate,
		ValidUntil:       req.ValidUntil,
		Status:           QuotationStatusDraft,
		Currency:         req.Currency,
		Subtotal:         subtotal,
		TaxAmount:        taxAmount,
		TotalAmount:      totalAmount,
		Notes:            req.Notes,
		CreatedBy:        createdBy,
		CRMOpportunityID: req.CRMOpportunityID,
	}

	var quotationID int64
	err = s.repo.WithTx(ctx, func(ctx context.Context, repo Repository) error {
		id, err := repo.Create(ctx, quotation)
		if err != nil {
			return fmt.Errorf("create quotation: %w", err)
		}
		quotationID = id

		for i, lineReq := range req.Lines {
			discount, tax, lineTotal, _ := shared.CalculateLineTotals(
				lineReq.sold().Quantity,
				lineReq.sold().Price,
				lineReq.DiscountPercent,
				lineReq.TaxPercent,
			)

			line := QuotationLine{
				QuotationID:     quotationID,
				ProductID:       lineReq.ProductID,
				Description:     lineReq.Description,
				Quantity:        lineReq.Quantity,
				UOM:             lineReq.UOM,
				UnitPrice:       lineReq.UnitPrice,
				DiscountPercent: lineReq.DiscountPercent,
				DiscountAmount:  discount,
				TaxPercent:      lineReq.TaxPercent,
				TaxAmount:       tax,
				LineTotal:       lineTotal,
				Notes:           lineReq.Notes,
				LineOrder:       lineReq.LineOrder,
				Basis:           lineReq.Basis,
				Written:         lineReq.Written,
			}
			if line.LineOrder == 0 {
				line.LineOrder = i + 1
			}

			_, err := repo.InsertLine(ctx, req.CompanyID, line)
			if err != nil {
				return fmt.Errorf("insert quotation line: %w", err)
			}
		}

		return nil
	})
	if err != nil {
		if req.CRMOpportunityID != nil {
			if existing, lookupErr := s.GetByCRMOpportunity(ctx, req.CompanyID, *req.CRMOpportunityID); lookupErr == nil {
				return existing, nil
			}
		}
		return nil, err
	}

	return s.repo.Get(ctx, req.CompanyID, quotationID)
}

// GetByCRMOpportunity returns the company's quotation for a CRM opportunity;
// another company's quotation (or a companyID <= 0) answers ErrNotFound.
func (s *Service) GetByCRMOpportunity(ctx context.Context, companyID, opportunityID int64) (*Quotation, error) {
	if companyID <= 0 {
		return nil, ErrNotFound
	}
	q, err := s.repo.GetByCRMOpportunity(ctx, companyID, opportunityID)
	if err != nil {
		return nil, err
	}
	if q.CompanyID != companyID {
		return nil, ErrNotFound
	}
	return q, nil
}

// Update changes a DRAFT quotation of the company. req.Lines nil keeps the
// lines (a header-only update); a non-nil req.Lines replaces them and must
// hold at least one valid line.
func (s *Service) Update(ctx context.Context, companyID, id int64, req UpdateQuotationRequest) (*Quotation, error) {
	if req.Lines != nil && len(*req.Lines) == 0 {
		return nil, shared.NoLines()
	}
	if err := shared.Struct(req); err != nil {
		return nil, err
	}
	existing, err := ForCompany(ctx, s.repo, companyID, id)
	if err != nil {
		return nil, fmt.Errorf("get quotation: %w", err)
	}

	if existing.Status != QuotationStatusDraft {
		return nil, fmt.Errorf("%w: only DRAFT quotations can be updated", ErrInvalidStatus)
	}

	// Calculate new totals if lines are provided
	var nets, taxes, totals []float64
	var linesToInsert []QuotationLine

	if req.Lines == nil && s.lists != nil && req.QuoteDate != nil && !prices.SameDay(*req.QuoteDate, existing.QuoteDate) {
		req.Lines = again(existing.Lines)
	}
	if req.Lines != nil {
		terms := prices.Terms{CompanyID: companyID, CustomerID: existing.CustomerID, Currency: existing.Currency, Day: existing.QuoteDate}
		if req.QuoteDate != nil {
			terms.Day = *req.QuoteDate
		}
		if err := s.settle(ctx, terms, req.MayPrice, prices.Before{Currency: existing.Currency, Day: existing.QuoteDate, Lines: AsPriced(existing.Lines)}, *req.Lines); err != nil {
			return nil, err
		}
		for i, lineReq := range *req.Lines {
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

			line := QuotationLine{
				QuotationID:     id,
				ProductID:       lineReq.ProductID,
				Description:     lineReq.Description,
				Quantity:        lineReq.Quantity,
				UOM:             lineReq.UOM,
				UnitPrice:       lineReq.UnitPrice,
				DiscountPercent: lineReq.DiscountPercent,
				DiscountAmount:  discount,
				TaxPercent:      lineReq.TaxPercent,
				TaxAmount:       tax,
				LineTotal:       lineTotal,
				Notes:           lineReq.Notes,
				LineOrder:       lineReq.LineOrder,
				Basis:           lineReq.Basis,
				Written:         lineReq.Written,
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
	if req.QuoteDate != nil {
		updates["quote_date"] = *req.QuoteDate
	}
	if req.ValidUntil != nil {
		updates["valid_until"] = *req.ValidUntil
	}
	if req.Notes != nil {
		updates["notes"] = *req.Notes
	}
	// Always update totals if lines changed
	if req.Lines != nil {
		updates["subtotal"] = subtotal
		updates["tax_amount"] = taxAmount
		updates["total_amount"] = totalAmount
	}

	err = s.repo.WithTx(ctx, func(ctx context.Context, repo Repository) error {
		// Always run the conditional header UPDATE (it sets updated_at and
		// only matches a DRAFT quotation): a status change since the
		// pre-check aborts here, before any line is deleted or inserted.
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
		return nil, fmt.Errorf("update quotation: %w", err)
	}

	return ForCompany(ctx, s.repo, companyID, id)
}

func (s *Service) Submit(ctx context.Context, companyID, id int64, userID int64) (*Quotation, error) {
	existing, err := ForCompany(ctx, s.repo, companyID, id)
	if err != nil {
		return nil, fmt.Errorf("get quotation: %w", err)
	}

	if existing.Status != QuotationStatusDraft {
		return nil, fmt.Errorf("%w: can only submit DRAFT quotations", ErrInvalidStatus)
	}
	if len(existing.Lines) == 0 {
		return nil, appshared.NewValidationError("", "quotation has no lines")
	}
	if existing.Expired(appshared.BusinessToday()) {
		return nil, ErrExpired
	}
	if _, err := customers.Buying(ctx, s.customerRepo, companyID, existing.CustomerID); err != nil {
		return nil, err
	}

	err = s.repo.UpdateStatus(ctx, companyID, id, []QuotationStatus{QuotationStatusDraft}, QuotationStatusSubmitted, userID, nil)
	if err != nil {
		return nil, fmt.Errorf("submit quotation: %w", err)
	}

	return ForCompany(ctx, s.repo, companyID, id)
}

func (s *Service) Approve(ctx context.Context, companyID, id int64, approvedBy int64) (*Quotation, error) {
	existing, err := ForCompany(ctx, s.repo, companyID, id)
	if err != nil {
		return nil, fmt.Errorf("get quotation: %w", err)
	}

	if existing.Status != QuotationStatusSubmitted {
		return nil, fmt.Errorf("%w: can only approve SUBMITTED quotations", ErrInvalidStatus)
	}
	if existing.Expired(appshared.BusinessToday()) {
		return nil, ErrExpired
	}

	err = s.repo.UpdateStatus(ctx, companyID, id, []QuotationStatus{QuotationStatusSubmitted}, QuotationStatusApproved, approvedBy, nil)
	if err != nil {
		return nil, fmt.Errorf("approve quotation: %w", err)
	}

	return ForCompany(ctx, s.repo, companyID, id)
}

func (s *Service) Reject(ctx context.Context, companyID, id int64, rejectedBy int64, reason string) (*Quotation, error) {
	existing, err := ForCompany(ctx, s.repo, companyID, id)
	if err != nil {
		return nil, fmt.Errorf("get quotation: %w", err)
	}

	if existing.Status != QuotationStatusSubmitted {
		return nil, fmt.Errorf("%w: can only reject SUBMITTED quotations", ErrInvalidStatus)
	}

	err = s.repo.UpdateStatus(ctx, companyID, id, []QuotationStatus{QuotationStatusSubmitted}, QuotationStatusRejected, rejectedBy, &reason)
	if err != nil {
		return nil, fmt.Errorf("reject quotation: %w", err)
	}

	return ForCompany(ctx, s.repo, companyID, id)
}

// Get returns a quotation of the company; another company's quotation (or a
// companyID <= 0) answers ErrNotFound.
func (s *Service) Get(ctx context.Context, companyID, id int64) (*Quotation, error) {
	return ForCompany(ctx, s.repo, companyID, id)
}

// ForCompany loads a quotation through the company-scoped repository and
// hides one of another company: a quotation whose company is not companyID,
// or a companyID <= 0 (a session without a company), answers ErrNotFound as
// an unknown id does (the delivery orderForCompany pattern). The order
// service uses it to load the quotation it converts.
func ForCompany(ctx context.Context, repo Repository, companyID, id int64) (*Quotation, error) {
	if companyID <= 0 {
		return nil, ErrNotFound
	}
	q, err := repo.Get(ctx, companyID, id)
	if err != nil {
		return nil, err
	}
	if q.CompanyID != companyID {
		return nil, ErrNotFound
	}
	return q, nil
}

func (s *Service) List(ctx context.Context, req ListQuotationsRequest) ([]QuotationWithDetails, int, error) {
	return s.repo.List(ctx, req)
}
