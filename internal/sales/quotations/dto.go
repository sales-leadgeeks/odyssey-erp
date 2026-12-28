package quotations

import (
	"time"

	"github.com/odyssey-erp/odyssey-erp/internal/sales/prices"
	"github.com/odyssey-erp/odyssey-erp/internal/units"
)

type CreateQuotationRequest struct {
	CompanyID        int64     `json:"company_id" validate:"required,gt=0"`
	CustomerID       int64     `json:"customer_id" validate:"required,gt=0"`
	CRMOpportunityID *int64    `json:"crm_opportunity_id,omitempty"`
	QuoteDate        time.Time `json:"quote_date" validate:"required"`
	ValidUntil       time.Time `json:"valid_until" validate:"required"`
	Currency         string    `json:"currency" validate:"required,len=3"`
	Notes            *string   `json:"notes,omitempty"`
	// Lines may be empty only for a CRM conversion (CRMOpportunityID set);
	// Service.Create enforces that rule.
	Lines []CreateQuotationLineReq `json:"lines" validate:"dive"`

	MayPrice bool `json:"-"` // whoever writes it may type prices
}

type CreateQuotationLineReq struct {
	ProductID       int64   `json:"product_id" validate:"required,gt=0"`
	Description     *string `json:"description,omitempty"`
	Quantity        float64 `json:"quantity" validate:"required,gt=0,finite,lte=9999999999.9999"`
	UOM             string  `json:"uom" validate:"required,max=20"`
	UnitPrice       float64 `json:"unit_price" validate:"gte=0,finite,lte=999999999999999"`
	DiscountPercent float64 `json:"discount_percent" validate:"gte=0,lte=100"`
	TaxPercent      float64 `json:"tax_percent" validate:"gte=0,lte=100"`
	Notes           *string `json:"notes,omitempty"`
	LineOrder       int     `json:"line_order" validate:"gte=0"`
	// Auto asks for the price that holds; Basis has the reason for another one.
	Auto  bool         `json:"-"`
	Basis prices.Basis `json:"-"`
	// UOM names a unit of the product, and the quantity and the price are for that. The service puts the line into the base
	// unit, and keeps what was asked for in Written. A copy of a line that exists has all of it already, and is Known.
	Written units.Written `json:"-" validate:"-"`
	Known   bool          `json:"-"`
}

func (l CreateQuotationLineReq) sold() units.Written { return l.Written.Or(l.Quantity, l.UnitPrice) }

func (l CreateQuotationLineReq) soldBy() string {
	if l.Written.Base() {
		return l.UOM
	}
	return l.Written.Name
}

type UpdateQuotationRequest struct {
	QuoteDate  *time.Time                `json:"quote_date,omitempty"`
	ValidUntil *time.Time                `json:"valid_until,omitempty"`
	Notes      *string                   `json:"notes,omitempty"`
	Lines      *[]CreateQuotationLineReq `json:"lines,omitempty" validate:"omitempty,min=1,dive"`

	MayPrice bool `json:"-"` // whoever changes it may type prices
}

type ListQuotationsRequest struct {
	CompanyID  int64            `json:"company_id" validate:"required,gt=0"`
	CustomerID *int64           `json:"customer_id,omitempty"`
	Status     *QuotationStatus `json:"status,omitempty"`
	DateFrom   *time.Time       `json:"date_from,omitempty"`
	DateTo     *time.Time       `json:"date_to,omitempty"`
	SortBy     string           `json:"sort_by,omitempty"`
	SortDir    string           `json:"sort_dir,omitempty"`
	Limit      int              `json:"limit" validate:"gte=0,lte=1000"`
	Offset     int              `json:"offset" validate:"gte=0"`
}
