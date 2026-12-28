package orders

import (
	"time"

	"github.com/odyssey-erp/odyssey-erp/internal/sales/prices"
	"github.com/odyssey-erp/odyssey-erp/internal/units"
)

type CreateSalesOrderRequest struct {
	CompanyID            int64                     `json:"company_id" validate:"required,gt=0"`
	CustomerID           int64                     `json:"customer_id" validate:"required,gt=0"`
	QuotationID          *int64                    `json:"quotation_id,omitempty"`
	OrderDate            time.Time                 `json:"order_date" validate:"required"`
	ExpectedDeliveryDate *time.Time                `json:"expected_delivery_date,omitempty"`
	Currency             string                    `json:"currency" validate:"required,len=3"`
	Notes                *string                   `json:"notes,omitempty"`
	Lines                []CreateSalesOrderLineReq `json:"lines" validate:"required,min=1,dive"`

	MayPrice bool `json:"-"` // whoever writes it may type prices
}

type CreateSalesOrderLineReq struct {
	ProductID              int64   `json:"product_id" validate:"required,gt=0"`
	FulfillmentWarehouseID int64   `json:"fulfillment_warehouse_id" validate:"required,gt=0"`
	Description            *string `json:"description,omitempty"`
	Quantity               float64 `json:"quantity" validate:"required,gt=0,finite,lte=9999999999.9999"`
	UOM                    string  `json:"uom" validate:"required,max=20"`
	UnitPrice              float64 `json:"unit_price" validate:"gte=0,finite,lte=999999999999999"`
	DiscountPercent        float64 `json:"discount_percent" validate:"gte=0,lte=100"`
	TaxPercent             float64 `json:"tax_percent" validate:"gte=0,lte=100"`
	Notes                  *string `json:"notes,omitempty"`
	LineOrder              int     `json:"line_order" validate:"gte=0"`
	// Auto asks for the price that holds; Basis has the reason for another one.
	Auto  bool         `json:"-"`
	Basis prices.Basis `json:"-"`
	// UOM names a unit of the product, and the quantity and the price are for that. The service puts the line into the base
	// unit, and keeps what was asked for in Written. A copy of a line that exists has all of it already, and is Known.
	Written units.Written `json:"-" validate:"-"`
	Known   bool          `json:"-"`
}

func (l CreateSalesOrderLineReq) sold() units.Written { return l.Written.Or(l.Quantity, l.UnitPrice) }

func (l CreateSalesOrderLineReq) soldBy() string {
	if l.Written.Base() {
		return l.UOM
	}
	return l.Written.Name
}

type UpdateSalesOrderRequest struct {
	OrderDate            *time.Time                 `json:"order_date,omitempty"`
	ExpectedDeliveryDate *time.Time                 `json:"expected_delivery_date,omitempty"`
	Notes                *string                    `json:"notes,omitempty"`
	Lines                *[]CreateSalesOrderLineReq `json:"lines,omitempty" validate:"omitempty,min=1,dive"`
	ActorID              int64                      `json:"-"` // who changes it
	Whole                bool                       `json:"-"` // what is missing was cleared, not left as it is

	MayPrice bool `json:"-"` // whoever changes it may type prices
}

type ListSalesOrdersRequest struct {
	CompanyID  int64             `json:"company_id" validate:"required,gt=0"`
	CustomerID *int64            `json:"customer_id,omitempty"`
	Status     *SalesOrderStatus `json:"status,omitempty"`
	DateFrom   *time.Time        `json:"date_from,omitempty"`
	DateTo     *time.Time        `json:"date_to,omitempty"`
	SortBy     string            `json:"sort_by,omitempty"`
	SortDir    string            `json:"sort_dir,omitempty"`
	Limit      int               `json:"limit" validate:"gte=0,lte=1000"`
	Offset     int               `json:"offset" validate:"gte=0"`
}
