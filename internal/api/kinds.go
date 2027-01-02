package api

import "time"

// The types below are the answers. What they have is what /api/v2/openapi.json describes and what the statements below them
// have to return, by the same names. Money and quantities are text, as JSON has no exact numbers.

// Record is what every one in a list has.
type Record struct {
	ID        int64     `json:"id"`
	ChangedAt time.Time `json:"changed_at" doc:"When it, a line of it or what settles it was last changed"`
}

func (r Record) place() place { return place{r.ChangedAt, r.ID} }

// Link leads to another document.
type Link struct {
	ID     int64  `json:"id"`
	Number string `json:"number"`
}

// Named is a customer, a supplier or a warehouse, as documents name it.
type Named struct {
	ID   int64  `json:"id"`
	Code string `json:"code"`
	Name string `json:"name"`
}

// Item is a product, as lines name it.
type Item struct {
	ID   int64  `json:"id"`
	SKU  string `json:"sku"`
	Name string `json:"name"`
}

// Quantity is so much of a unit.
type Quantity struct {
	Unit     string `json:"unit"`
	Quantity string `json:"quantity"`
}

// Priced is so much of a unit at a price for one of it.
type Priced struct {
	Quantity
	Price string `json:"price" doc:"Of one of the unit, before discount and tax"`
}

// BillLine is a line of an invoice, a supplier invoice or a credit note.
type BillLine struct {
	Product         *Item    `json:"product"`
	Description     string   `json:"description"`
	Written         Priced   `json:"written" doc:"As it stands on the document"`
	Base            Quantity `json:"base" doc:"The same in the base unit of the product"`
	DiscountPercent string   `json:"discount_percent"`
	TaxPercent      string   `json:"tax_percent"`
	Subtotal        string   `json:"subtotal"`
	Tax             string   `json:"tax"`
	Total           string   `json:"total"`
}

// Order is a sales order.
type Order struct {
	Record
	Number             string      `json:"number"`
	Status             string      `json:"status"`
	Customer           Named       `json:"customer"`
	Quotation          *Link       `json:"quotation"`
	OrderedOn          string      `json:"ordered_on"`
	ExpectedOn         *string     `json:"expected_on"`
	Currency           string      `json:"currency"`
	Subtotal           string      `json:"subtotal"`
	Tax                string      `json:"tax"`
	Total              string      `json:"total"`
	Notes              string      `json:"notes"`
	ConfirmedAt        *time.Time  `json:"confirmed_at"`
	CancelledAt        *time.Time  `json:"cancelled_at"`
	CancellationReason string      `json:"cancellation_reason"`
	Lines              []OrderLine `json:"lines,omitzero"`
}

// OrderLine is a line of a sales order.
type OrderLine struct {
	BillLine
	Delivered string `json:"delivered" doc:"Of the base unit"`
}

// Delivery is a delivery order.
type Delivery struct {
	Record
	Number         string         `json:"number"`
	Status         string         `json:"status"`
	Customer       Named          `json:"customer"`
	Order          Link           `json:"order"`
	Warehouse      Named          `json:"warehouse"`
	DeliveryOn     string         `json:"delivery_on"`
	DriverName     string         `json:"driver_name"`
	VehicleNumber  string         `json:"vehicle_number"`
	TrackingNumber string         `json:"tracking_number"`
	Notes          string         `json:"notes"`
	ConfirmedAt    *time.Time     `json:"confirmed_at"`
	DeliveredAt    *time.Time     `json:"delivered_at"`
	Lines          []DeliveryLine `json:"lines,omitzero"`
}

// DeliveryLine is a line of a delivery order.
type DeliveryLine struct {
	Product Item     `json:"product"`
	Written Quantity `json:"written" doc:"As it stands on the document"`
	Base    Quantity `json:"base" doc:"The same in the base unit of the product"`
	Notes   string   `json:"notes"`
}

// Billed is what invoices of both sides have.
type Billed struct {
	Record
	Number     string     `json:"number"`
	Status     string     `json:"status"`
	IssuedOn   string     `json:"issued_on"`
	DueOn      *string    `json:"due_on"`
	Currency   string     `json:"currency"`
	Subtotal   string     `json:"subtotal"`
	Tax        string     `json:"tax"`
	Total      string     `json:"total"`
	Open       string     `json:"open" doc:"What is still owed: nothing for drafts and what was voided"`
	Opening    bool       `json:"opening" doc:"From the opening balances, so without lines"`
	PostedAt   *time.Time `json:"posted_at"`
	VoidedAt   *time.Time `json:"voided_at"`
	VoidReason string     `json:"void_reason"`
	Lines      []BillLine `json:"lines,omitzero"`
}

// Settled is a payment or a note that has settled a part of an invoice. What was taken back again is another one, below zero.
type Settled struct {
	Link
	Amount string `json:"amount"`
}

// Invoice is one to a customer.
type Invoice struct {
	Billed
	Customer    Named     `json:"customer"`
	Order       *Link     `json:"order"`
	Delivery    *Link     `json:"delivery"`
	Payments    []Settled `json:"payments,omitzero"`
	CreditNotes []Settled `json:"credit_notes,omitzero"`
}

// SupplierInvoice is one of a supplier.
type SupplierInvoice struct {
	Billed
	SupplierNumber string            `json:"supplier_number" doc:"The number that the supplier gave it"`
	Supplier       Named             `json:"supplier"`
	PurchaseOrder  *Link             `json:"purchase_order"`
	GoodsReceipt   *Link             `json:"goods_receipt"`
	Payments       []SupplierSettled `json:"payments,omitzero"`
	DebitNotes     []Settled         `json:"debit_notes,omitzero"`
}

// SupplierSettled is what a payment to a supplier has settled, with the tax that was withheld.
type SupplierSettled struct {
	Settled
	Withheld string `json:"withheld" doc:"The part of the amount that was withheld as tax, and not paid"`
}

// CreditNote is one to a customer.
type CreditNote struct {
	Record
	Number         string     `json:"number"`
	Status         string     `json:"status"`
	Customer       Named      `json:"customer"`
	Invoice        Link       `json:"invoice"`
	DeliveryReturn *Link      `json:"delivery_return"`
	Currency       string     `json:"currency"`
	Subtotal       string     `json:"subtotal"`
	Tax            string     `json:"tax"`
	Total          string     `json:"total"`
	Reason         string     `json:"reason"`
	PostedAt       *time.Time `json:"posted_at"`
	VoidedAt       *time.Time `json:"voided_at"`
	VoidReason     string     `json:"void_reason"`
	Lines          []BillLine `json:"lines,omitzero"`
}

// Paid is what payments of both sides have.
type Paid struct {
	Record
	Number     string `json:"number"`
	PaidOn     string `json:"paid_on"`
	Method     string `json:"method"`
	Note       string `json:"note"`
	Currency   string `json:"currency"`
	Amount     string `json:"amount" doc:"Below zero for a reversal or money paid back"`
	Unused     string `json:"unused" doc:"What settles no invoice yet"`
	Advance    bool   `json:"advance" doc:"Paid before there was an invoice"`
	Opening    bool   `json:"opening" doc:"From the opening balances"`
	Reverses   *Link  `json:"reverses" doc:"The payment that this one takes back"`
	ReversedBy *Link  `json:"reversed_by" doc:"The one that took this payment back"`
	Refunds    *Link  `json:"refunds" doc:"The payment of which this one is money paid back"`
}

// Payment is one of a customer.
type Payment struct {
	Paid
	Customer Named     `json:"customer"`
	Order    *Link     `json:"order" doc:"The sales order of an advance"`
	Invoices []Settled `json:"invoices,omitzero" doc:"What it has settled"`
}

// SupplierPayment is one to a supplier.
type SupplierPayment struct {
	Paid
	Supplier      Named             `json:"supplier"`
	PurchaseOrder *Link             `json:"purchase_order" doc:"The purchase order of an advance"`
	Invoices      []SupplierSettled `json:"invoices,omitzero" doc:"What it has settled"`
}

// PurchaseOrder is an order to a supplier.
type PurchaseOrder struct {
	Record
	Number     string              `json:"number"`
	Status     string              `json:"status"`
	Supplier   Named               `json:"supplier"`
	Warehouse  *Named              `json:"warehouse"`
	OrderedOn  string              `json:"ordered_on"`
	ExpectedOn *string             `json:"expected_on"`
	Currency   string              `json:"currency"`
	Subtotal   string              `json:"subtotal"`
	Tax        string              `json:"tax"`
	Total      string              `json:"total"`
	Service    bool                `json:"service" doc:"Services, which are not received"`
	Note       string              `json:"note"`
	ApprovedAt *time.Time          `json:"approved_at"`
	Lines      []PurchaseOrderLine `json:"lines,omitzero"`
}

// PurchaseOrderLine is a line of a purchase order.
type PurchaseOrderLine struct {
	Product    Item     `json:"product"`
	Note       string   `json:"note"`
	Written    Priced   `json:"written" doc:"As it stands on the document"`
	Base       Quantity `json:"base" doc:"The same in the base unit of the product"`
	TaxPercent string   `json:"tax_percent"`
	Subtotal   string   `json:"subtotal"`
	Tax        string   `json:"tax"`
	Received   string   `json:"received" doc:"Of this product for the order, in the base unit. Receipts and returns change it, not the order"`
	Billed     string   `json:"billed" doc:"Of this product for the order, in the base unit. Supplier invoices change it, not the order"`
}

// GoodsReceipt is what has arrived from a supplier.
type GoodsReceipt struct {
	Record
	Number        string        `json:"number"`
	Status        string        `json:"status"`
	Supplier      Named         `json:"supplier"`
	Warehouse     Named         `json:"warehouse"`
	PurchaseOrder *Link         `json:"purchase_order"`
	ReceivedOn    string        `json:"received_on"`
	Currency      *string       `json:"currency" doc:"That of the order"`
	Note          string        `json:"note"`
	Lines         []ReceiptLine `json:"lines,omitzero"`
}

// ReceiptLine is a line of a goods receipt.
type ReceiptLine struct {
	Product       Item     `json:"product"`
	Written       Priced   `json:"written" doc:"As it stands on the document"`
	Base          Quantity `json:"base" doc:"The same in the base unit of the product"`
	LotNumber     string   `json:"lot_number"`
	ExpiresOn     *string  `json:"expires_on"`
	SerialNumbers []string `json:"serial_numbers"`
}

// Product is something that is bought or sold.
type Product struct {
	Record
	SKU      string        `json:"sku"`
	Name     string        `json:"name"`
	Status   string        `json:"status"`
	Category string        `json:"category"`
	Unit     string        `json:"unit" doc:"The base unit"`
	Price    string        `json:"price" doc:"Of one of the base unit, without a price list"`
	Tax      *string       `json:"tax" doc:"Code of its tax"`
	Units    []ProductUnit `json:"units,omitzero" doc:"Further units"`
}

// ProductUnit is a further unit of a product: one of it is numerator/denominator of the base unit.
type ProductUnit struct {
	Unit        string `json:"unit"`
	Numerator   int64  `json:"numerator" doc:"One of the unit is numerator/denominator of the base unit"`
	Denominator int64  `json:"denominator"`
	Buys        bool   `json:"buys"`
	Sells       bool   `json:"sells"`
	Active      bool   `json:"active"`
}

// Customer is somebody who buys.
type Customer struct {
	Record
	Code             string `json:"code"`
	Name             string `json:"name"`
	Status           string `json:"status"`
	Email            string `json:"email"`
	Phone            string `json:"phone"`
	TaxID            string `json:"tax_id"`
	AddressLine1     string `json:"address_line1"`
	AddressLine2     string `json:"address_line2"`
	City             string `json:"city"`
	State            string `json:"state"`
	PostalCode       string `json:"postal_code"`
	Country          string `json:"country"`
	PaymentTermsDays int64  `json:"payment_terms_days"`
	CreditLimit      string `json:"credit_limit" doc:"In the currency of the company"`
	Notes            string `json:"notes"`
}

// Supplier is somebody from whom is bought.
type Supplier struct {
	Record
	Code    string `json:"code"`
	Name    string `json:"name"`
	Status  string `json:"status"`
	Email   string `json:"email"`
	Phone   string `json:"phone"`
	TaxID   string `json:"tax_id"`
	Address string `json:"address"`
}

// Project is one of the projects of the company.
type Project struct {
	ID       int64  `json:"id"`
	Code     string `json:"code"`
	Name     string `json:"name"`
	Currency string `json:"currency"`
	Status   string `json:"status"`
}

func (p Project) place() place { return place{} } // their list is an older one

// Parts of the statements. Every list is cut to its size first, and the rest is looked up for what is on it. The parameters are
// the company and the number, or the company, the limits in time, the place, the size and, where there are any, the states.
const (
	after   = `changed_at<$2 AND (changed_at,id)>($3,$4)`
	stated  = ` WHERE company_id=$1 AND ` + after + ` AND ($6::text[] IS NULL OR status::text=ANY($6)) ORDER BY changed_at,id LIMIT $5) d `
	listed  = ` WHERE company_id=$1 AND ` + after + ` ORDER BY changed_at,id LIMIT $5) d `
	inOrder = ` ORDER BY d.changed_at,d.id`
	single  = ` WHERE company_id=$1 AND id=$2) d `
	// The state of master data, as it is shown and as a list is limited to it.
	productState = `CASE WHEN d.is_active AND d.deleted_at IS NULL THEN 'ACTIVE' ELSE 'INACTIVE' END`
	partyState   = `CASE WHEN d.is_active THEN 'ACTIVE' ELSE 'INACTIVE' END`
	inState      = `=ANY($6)) ORDER BY changed_at,id LIMIT $5`

	customerOf  = `jsonb_build_object('id',c.id,'code',c.code,'name',c.name) AS customer`
	supplierOf  = `jsonb_build_object('id',s.id,'code',s.code,'name',s.name) AS supplier`
	warehouseOf = `CASE WHEN w.id IS NOT NULL THEN jsonb_build_object('id',w.id,'code',w.code,'name',w.name) END AS warehouse`
	orderOf     = `CASE WHEN o.id IS NOT NULL THEN jsonb_build_object('id',o.id,'number',o.doc_number) END AS "order"`
	purchaseOf  = `CASE WHEN o.id IS NOT NULL THEN jsonb_build_object('id',o.id,'number',o.number) END AS purchase_order`

	itemOf    = `'product',CASE WHEN p.id IS NOT NULL THEN jsonb_build_object('id',p.id,'sku',p.sku,'name',p.name) END`
	unitsOf   = ` LEFT JOIN products p ON p.id=l.product_id LEFT JOIN units u ON u.id=p.unit_id `
	writtenOf = `'unit',COALESCE(l.written_unit,u.code,''),'quantity',COALESCE(l.written_qty,l.quantity)::text`
	baseOf    = `'base',jsonb_build_object('unit',COALESCE(u.code,''),'quantity',l.quantity::text)`
	billLine  = `jsonb_build_object(` + itemOf + `,'description',l.description,'written',jsonb_build_object(` + writtenOf + `,'price',COALESCE(l.written_price,l.unit_price)::text),` + baseOf + `,
		'discount_percent',l.discount_pct::text,'tax_percent',l.tax_pct::text,'subtotal',l.subtotal::text,'tax',l.tax_amount::text,'total',l.total::text)`
)

const (
	orderHead = `d.id,d.changed_at,d.doc_number AS number,d.status::text,` + customerOf + `,CASE WHEN q.id IS NOT NULL THEN jsonb_build_object('id',q.id,'number',q.doc_number) END AS quotation,
		d.order_date::text AS ordered_on,d.expected_delivery_date::text AS expected_on,d.currency,d.subtotal::text,d.tax_amount::text AS tax,d.total_amount::text AS total,
		COALESCE(d.notes,'') AS notes,d.confirmed_at,d.cancelled_at,COALESCE(d.cancellation_reason,'') AS cancellation_reason`
	orderLines = `,(SELECT COALESCE(jsonb_agg(jsonb_build_object(` + itemOf + `,'description',COALESCE(l.description,''),
			'written',jsonb_build_object('unit',COALESCE(l.written_unit,l.uom),'quantity',COALESCE(l.written_qty,l.quantity)::text,'price',COALESCE(l.written_price,l.unit_price)::text),` + baseOf + `,
			'discount_percent',l.discount_percent::text,'tax_percent',l.tax_percent::text,'subtotal',(l.line_total-l.tax_amount)::text,'tax',l.tax_amount::text,'total',l.line_total::text,
			'delivered',l.quantity_delivered::text) ORDER BY l.line_order,l.id),'[]') FROM sales_order_lines l` + unitsOf + `WHERE l.sales_order_id=d.id) AS lines`
	orderFrom  = ` FROM (SELECT * FROM sales_orders`
	orderJoins = `JOIN customers c ON c.id=d.customer_id LEFT JOIN quotations q ON q.id=d.quotation_id`

	deliveryHead = `d.id,d.changed_at,d.doc_number AS number,d.status::text,` + customerOf + `,` + orderOf + `,` + warehouseOf + `,d.delivery_date::text AS delivery_on,
		COALESCE(d.driver_name,'') AS driver_name,COALESCE(d.vehicle_number,'') AS vehicle_number,COALESCE(d.tracking_number,'') AS tracking_number,COALESCE(d.notes,'') AS notes,d.confirmed_at,d.delivered_at`
	deliveryLines = `,(SELECT COALESCE(jsonb_agg(jsonb_build_object(` + itemOf + `,'written',jsonb_build_object('unit',COALESCE(l.written_unit,l.uom),'quantity',COALESCE(l.written_qty,l.quantity_to_deliver)::text),
			'base',jsonb_build_object('unit',COALESCE(u.code,''),'quantity',l.quantity_to_deliver::text),'notes',COALESCE(l.notes,'')) ORDER BY l.line_order,l.id),'[]')
		FROM delivery_order_lines l` + unitsOf + `WHERE l.delivery_order_id=d.id) AS lines`
	deliveryFrom  = ` FROM (SELECT * FROM delivery_orders`
	deliveryJoins = `JOIN customers c ON c.id=d.customer_id JOIN sales_orders o ON o.id=d.sales_order_id JOIN warehouses w ON w.id=d.warehouse_id`

	billedHead = `d.id,d.changed_at,d.number,d.status::text,d.due_at::date::text AS due_on,d.currency::text,d.subtotal::text,d.tax_amount::text AS tax,d.total::text,
		d.opening_id IS NOT NULL AS opening,d.posted_at,d.voided_at,COALESCE(d.void_reason,'') AS void_reason,`

	invoiceHead = billedHead + `COALESCE(d.issued_on,COALESCE(d.posted_at,d.created_at)::date)::text AS issued_on,
		CASE WHEN d.status IN ('POSTED','PAID') THEN (SELECT b.balance FROM invoice_balances b WHERE b.side='ar' AND b.id=d.id AND b.company_id=$1) ELSE 0::numeric(14,2) END::text AS open,
		` + customerOf + `,` + orderOf + `,CASE WHEN v.id IS NOT NULL THEN jsonb_build_object('id',v.id,'number',v.doc_number) END AS delivery`
	invoiceLines = `,(SELECT COALESCE(jsonb_agg(` + billLine + ` ORDER BY l.id),'[]') FROM ar_invoice_lines l` + unitsOf + `WHERE l.ar_invoice_id=d.id) AS lines,
		(SELECT COALESCE(jsonb_agg(jsonb_build_object('id',p.id,'number',p.number,'amount',a.amount::text) ORDER BY a.id),'[]') FROM ar_payment_allocations a JOIN ar_payments p ON p.id=a.ar_payment_id WHERE a.ar_invoice_id=d.id) AS payments,
		(SELECT COALESCE(jsonb_agg(jsonb_build_object('id',n.id,'number',n.number,'amount',a.amount::text) ORDER BY a.id),'[]') FROM ar_credit_note_allocations a JOIN ar_credit_notes n ON n.id=a.ar_credit_note_id WHERE a.ar_invoice_id=d.id) AS credit_notes`
	invoiceFrom  = ` FROM (SELECT * FROM ar_invoices`
	invoiceJoins = `JOIN customers c ON c.id=d.customer_id LEFT JOIN sales_orders o ON o.id=d.so_id LEFT JOIN delivery_orders v ON v.id=d.delivery_order_id`

	supplierInvoiceHead = billedHead + `d.issued_at::text AS issued_on,
		CASE WHEN d.status IN ('POSTED','PAID') THEN (SELECT b.balance FROM invoice_balances b WHERE b.side='ap' AND b.id=d.id AND b.company_id=$1) ELSE 0::numeric(14,2) END::text AS open,
		COALESCE(d.supplier_document_number,'') AS supplier_number,` + supplierOf + `,` + purchaseOf + `,CASE WHEN g.id IS NOT NULL THEN jsonb_build_object('id',g.id,'number',g.number) END AS goods_receipt`
	supplierInvoiceLines = `,(SELECT COALESCE(jsonb_agg(` + billLine + ` ORDER BY l.id),'[]') FROM ap_invoice_lines l` + unitsOf + `WHERE l.ap_invoice_id=d.id) AS lines,
		(SELECT COALESCE(jsonb_agg(jsonb_build_object('id',p.id,'number',p.number,'amount',a.amount::text,'withheld',a.withheld::text) ORDER BY a.id),'[]') FROM ap_payment_allocations a JOIN ap_payments p ON p.id=a.ap_payment_id WHERE a.ap_invoice_id=d.id) AS payments,
		(SELECT COALESCE(jsonb_agg(jsonb_build_object('id',n.id,'number',n.number,'amount',a.amount::text) ORDER BY a.id),'[]') FROM ap_debit_note_allocations a JOIN ap_debit_notes n ON n.id=a.ap_debit_note_id WHERE a.ap_invoice_id=d.id) AS debit_notes`
	supplierInvoiceFrom  = ` FROM (SELECT * FROM ap_invoices`
	supplierInvoiceJoins = `JOIN suppliers s ON s.id=d.supplier_id LEFT JOIN grns g ON g.id=d.grn_id LEFT JOIN pos o ON o.id=COALESCE(d.po_id,g.po_id)`

	creditNoteHead = `d.id,d.changed_at,d.number,d.status::text,` + customerOf + `,jsonb_build_object('id',i.id,'number',i.number) AS invoice,
		CASE WHEN r.id IS NOT NULL THEN jsonb_build_object('id',r.id,'number',r.number) END AS delivery_return,d.currency,d.subtotal::text,d.tax_amount::text AS tax,d.total::text,d.reason,
		d.posted_at,d.voided_at,COALESCE(d.void_reason,'') AS void_reason`
	creditNoteLines = `,(SELECT COALESCE(jsonb_agg(` + billLine + ` ORDER BY l.id),'[]') FROM ar_credit_note_lines l` + unitsOf + `WHERE l.ar_credit_note_id=d.id) AS lines`
	creditNoteFrom  = ` FROM (SELECT * FROM ar_credit_notes`
	creditNoteJoins = `JOIN customers c ON c.id=d.customer_id JOIN ar_invoices i ON i.id=d.ar_invoice_id LEFT JOIN return_delivery_orders r ON r.id=d.return_delivery_order_id`

	paidHead = `d.id,d.changed_at,d.number,d.paid_at::date::text AS paid_on,d.method,d.note,COALESCE(d.currency,i.currency,'')::text AS currency,d.amount::text,
		d.advance_account_id IS NOT NULL AS advance,d.opening_id IS NOT NULL AS opening,
		CASE WHEN x.id IS NOT NULL THEN jsonb_build_object('id',x.id,'number',x.number) END AS reverses,
		CASE WHEN y.id IS NOT NULL THEN jsonb_build_object('id',y.id,'number',y.number) END AS reversed_by,
		CASE WHEN z.id IS NOT NULL THEN jsonb_build_object('id',z.id,'number',z.number) END AS refunds,`
	paymentHead = paidHead + `COALESCE((SELECT b.open FROM payment_credits b WHERE b.side='ar' AND b.id=d.id AND b.company_id=$1),0::numeric(14,2))::text AS unused,
		` + customerOf + `,` + orderOf
	paymentLines = `,(SELECT COALESCE(jsonb_agg(jsonb_build_object('id',i.id,'number',i.number,'amount',a.amount::text) ORDER BY a.id),'[]') FROM ar_payment_allocations a JOIN ar_invoices i ON i.id=a.ar_invoice_id WHERE a.ar_payment_id=d.id) AS invoices`
	paymentFrom  = ` FROM (SELECT * FROM ar_payments`
	paymentJoins = `LEFT JOIN ar_invoices i ON i.id=d.ar_invoice_id JOIN customers c ON c.id=COALESCE(d.customer_id,i.customer_id) LEFT JOIN sales_orders o ON o.id=d.sales_order_id
		LEFT JOIN ar_payments x ON x.id=d.reverses_id LEFT JOIN ar_payments y ON y.reverses_id=d.id LEFT JOIN ar_payments z ON z.id=d.refunds_id`

	supplierPaymentHead = paidHead + `COALESCE((SELECT b.open FROM payment_credits b WHERE b.side='ap' AND b.id=d.id AND b.company_id=$1),0::numeric(14,2))::text AS unused,
		` + supplierOf + `,` + purchaseOf
	supplierPaymentLines = `,(SELECT COALESCE(jsonb_agg(jsonb_build_object('id',i.id,'number',i.number,'amount',a.amount::text,'withheld',a.withheld::text) ORDER BY a.id),'[]') FROM ap_payment_allocations a JOIN ap_invoices i ON i.id=a.ap_invoice_id WHERE a.ap_payment_id=d.id) AS invoices`
	supplierPaymentFrom  = ` FROM (SELECT * FROM ap_payments`
	// A payment of several invoices names none itself.
	supplierPaymentJoins = `LEFT JOIN ap_invoices i ON i.id=COALESCE(d.ap_invoice_id,(SELECT MIN(a.ap_invoice_id) FROM ap_payment_allocations a WHERE a.ap_payment_id=d.id))
		JOIN suppliers s ON s.id=COALESCE(d.supplier_id,i.supplier_id) LEFT JOIN pos o ON o.id=d.purchase_order_id
		LEFT JOIN ap_payments x ON x.id=d.reverses_id LEFT JOIN ap_payments y ON y.reverses_id=d.id LEFT JOIN ap_payments z ON z.id=d.refunds_id`

	purchaseHead = `d.id,d.changed_at,d.number,d.status,` + supplierOf + `,` + warehouseOf + `,d.created_at::date::text AS ordered_on,d.expected_date::text AS expected_on,d.currency,
		t.net::text AS subtotal,t.tax::text AS tax,(t.net+t.tax)::text AS total,d.is_service AS service,d.note,d.approved_at`
	purchaseLines = `,(SELECT COALESCE(jsonb_agg(jsonb_build_object(` + itemOf + `,'note',l.note,
			'written',jsonb_build_object('unit',COALESCE(l.written_unit,u.code),'quantity',COALESCE(l.written_qty,l.qty)::text,'price',COALESCE(l.written_price,l.price)::text),
			'base',jsonb_build_object('unit',u.code,'quantity',l.qty::text),'tax_percent',COALESCE(l.tax_rate,0::numeric(5,2))::text,'subtotal',m.net::text,'tax',ROUND(m.net*COALESCE(l.tax_rate,0)/100,2)::text,
			'received',f.received_qty::text,'billed',f.billed_qty::text) ORDER BY l.id),'[]')
		FROM po_lines l` + unitsOf + `JOIN po_matching_facts f ON f.po_id=l.po_id AND f.po_line_id=l.id CROSS JOIN LATERAL (SELECT ROUND(COALESCE(l.written_qty*l.written_price,l.qty*l.price),2) AS net) m WHERE l.po_id=d.id) AS lines`
	purchaseFrom = ` FROM (SELECT * FROM pos`
	// The same sums as on its page.
	purchaseJoins = `JOIN suppliers s ON s.id=d.supplier_id LEFT JOIN warehouses w ON w.id=d.expected_warehouse_id
		CROSS JOIN LATERAL (SELECT COALESCE(SUM(m.net),0::numeric(14,2)) AS net,COALESCE(SUM(ROUND(m.net*COALESCE(l.tax_rate,0)/100,2)),0::numeric(14,2)) AS tax
			FROM po_lines l CROSS JOIN LATERAL (SELECT ROUND(COALESCE(l.written_qty*l.written_price,l.qty*l.price),2) AS net) m WHERE l.po_id=d.id) t`

	receiptHead  = `d.id,d.changed_at,d.number,d.status,` + supplierOf + `,` + warehouseOf + `,` + purchaseOf + `,d.received_at::date::text AS received_on,o.currency,d.note`
	receiptLines = `,(SELECT COALESCE(jsonb_agg(jsonb_build_object(` + itemOf + `,
			'written',jsonb_build_object('unit',COALESCE(l.written_unit,u.code),'quantity',COALESCE(l.written_qty,l.qty)::text,'price',COALESCE(l.written_price,l.unit_cost)::text),
			'base',jsonb_build_object('unit',u.code,'quantity',l.qty::text),'lot_number',COALESCE(l.lot_number,''),'expires_on',l.expiry_date,'serial_numbers',l.serial_numbers) ORDER BY l.id),'[]')
		FROM grn_lines l` + unitsOf + `WHERE l.grn_id=d.id) AS lines`
	receiptFrom  = ` FROM (SELECT * FROM grns`
	receiptJoins = `JOIN suppliers s ON s.id=d.supplier_id JOIN warehouses w ON w.id=d.warehouse_id LEFT JOIN pos o ON o.id=d.po_id`

	productHead  = `d.id,d.changed_at,d.sku,d.name,` + productState + ` AS status,g.name AS category,u.code AS unit,d.price::text,t.code AS tax`
	productUnits = `,(SELECT COALESCE(jsonb_agg(jsonb_build_object('unit',v.code,'numerator',l.num,'denominator',l.den,'buys',l.buys,'sells',l.sells,'active',l.active) ORDER BY v.code),'[]')
		FROM product_units l JOIN units v ON v.id=l.unit_id WHERE l.product_id=d.id) AS units`
	productJoins = `JOIN units u ON u.id=d.unit_id JOIN categories g ON g.id=d.category_id LEFT JOIN taxes t ON t.id=d.tax_id`
	// What no company has is shared by all of them. Each of the two comes in order from the index.
	productList = ` FROM (SELECT * FROM ((SELECT * FROM products d WHERE company_id=$1 AND ` + after + ` AND ($6::text[] IS NULL OR ` + productState + inState + `) UNION ALL (SELECT * FROM products d WHERE company_id IS NULL AND ` + after + ` AND ($6::text[] IS NULL OR ` + productState + inState + `)) x ORDER BY changed_at,id LIMIT $5) d `

	customerHead = `d.id,d.changed_at,d.code,d.name,` + partyState + ` AS status,COALESCE(d.email,'') AS email,COALESCE(d.phone,'') AS phone,COALESCE(d.tax_id,'') AS tax_id,
		COALESCE(d.address_line1,'') AS address_line1,COALESCE(d.address_line2,'') AS address_line2,COALESCE(d.city,'') AS city,COALESCE(d.state,'') AS state,COALESCE(d.postal_code,'') AS postal_code,d.country,
		d.payment_terms_days::bigint,d.credit_limit::text,COALESCE(d.notes,'') AS notes`

	supplierHead = `d.id,d.changed_at,d.code,d.name,` + partyState + ` AS status,d.email,d.phone,d.tax_id,d.address`
	supplierList = ` FROM (SELECT * FROM ((SELECT * FROM suppliers d WHERE company_id=$1 AND ` + after + ` AND ($6::text[] IS NULL OR ` + partyState + inState + `) UNION ALL (SELECT * FROM suppliers d WHERE company_id IS NULL AND ` + after + ` AND ($6::text[] IS NULL OR ` + partyState + inState + `)) x ORDER BY changed_at,id LIMIT $5) d `
)

const projectsPath = "/projects"

// activity are the states of master data.
var activity = []string{"ACTIVE", "INACTIVE"}

// kinds are all that can be read. Routes, rights and the description of the API follow from them.
var kinds = []kind{
	kindOf[Order](kind{Path: "/sales-orders", Event: "sales_order", Name: "Sales orders", Scope: "sales.read", Statuses: []string{"DRAFT", "CONFIRMED", "PROCESSING", "COMPLETED", "CANCELLED"},
		list: `SELECT ` + orderHead + orderFrom + stated + orderJoins + inOrder, one: `SELECT ` + orderHead + orderLines + orderFrom + single + orderJoins}),
	kindOf[Delivery](kind{Path: "/deliveries", Event: "delivery", Name: "Deliveries", Scope: "sales.read", Statuses: []string{"DRAFT", "CONFIRMED", "IN_TRANSIT", "DELIVERED", "CANCELLED"},
		list: `SELECT ` + deliveryHead + deliveryFrom + stated + deliveryJoins + inOrder, one: `SELECT ` + deliveryHead + deliveryLines + deliveryFrom + single + deliveryJoins}),
	kindOf[Invoice](kind{Path: "/invoices", Event: "invoice", Name: "Invoices to customers", Scope: "receivables.read", Statuses: []string{"DRAFT", "POSTED", "PAID", "VOID"},
		list: `SELECT ` + invoiceHead + invoiceFrom + stated + invoiceJoins + inOrder, one: `SELECT ` + invoiceHead + invoiceLines + invoiceFrom + single + invoiceJoins}),
	kindOf[CreditNote](kind{Path: "/credit-notes", Event: "credit_note", Name: "Credit notes", Scope: "receivables.read", Statuses: []string{"DRAFT", "POSTED", "VOID"},
		list: `SELECT ` + creditNoteHead + creditNoteFrom + stated + creditNoteJoins + inOrder, one: `SELECT ` + creditNoteHead + creditNoteLines + creditNoteFrom + single + creditNoteJoins}),
	kindOf[Payment](kind{Path: "/payments", Event: "payment", Name: "Payments of customers", Scope: "receivables.read",
		list: `SELECT ` + paymentHead + paymentFrom + listed + paymentJoins + inOrder, one: `SELECT ` + paymentHead + paymentLines + paymentFrom + single + paymentJoins}),
	kindOf[PurchaseOrder](kind{Path: "/purchase-orders", Event: "purchase_order", Name: "Purchase orders", Scope: "purchasing.read", Statuses: []string{"DRAFT", "APPROVAL", "APPROVED", "CLOSED", "CANCELLED"},
		list: `SELECT ` + purchaseHead + purchaseFrom + stated + purchaseJoins + inOrder, one: `SELECT ` + purchaseHead + purchaseLines + purchaseFrom + single + purchaseJoins}),
	kindOf[GoodsReceipt](kind{Path: "/goods-receipts", Event: "goods_receipt", Name: "Goods receipts", Scope: "purchasing.read", Statuses: []string{"DRAFT", "POSTED", "CANCELLED"},
		list: `SELECT ` + receiptHead + receiptFrom + stated + receiptJoins + inOrder, one: `SELECT ` + receiptHead + receiptLines + receiptFrom + single + receiptJoins}),
	kindOf[SupplierInvoice](kind{Path: "/supplier-invoices", Event: "supplier_invoice", Name: "Supplier invoices", Scope: "payables.read", Statuses: []string{"DRAFT", "POSTED", "PAID", "VOID"},
		list: `SELECT ` + supplierInvoiceHead + supplierInvoiceFrom + stated + supplierInvoiceJoins + inOrder, one: `SELECT ` + supplierInvoiceHead + supplierInvoiceLines + supplierInvoiceFrom + single + supplierInvoiceJoins}),
	kindOf[SupplierPayment](kind{Path: "/supplier-payments", Event: "supplier_payment", Name: "Supplier payments", Scope: "payables.read",
		list: `SELECT ` + supplierPaymentHead + supplierPaymentFrom + listed + supplierPaymentJoins + inOrder, one: `SELECT ` + supplierPaymentHead + supplierPaymentLines + supplierPaymentFrom + single + supplierPaymentJoins}),
	kindOf[Product](kind{Path: "/products", Event: "product", Name: "Products", Scope: "masterdata.read", Statuses: activity,
		list: `SELECT ` + productHead + productList + productJoins + inOrder,
		one:  `SELECT ` + productHead + productUnits + ` FROM (SELECT * FROM products WHERE (company_id=$1 OR company_id IS NULL) AND id=$2) d ` + productJoins}),
	kindOf[Customer](kind{Path: "/customers", Event: "customer", Name: "Customers", Scope: "masterdata.read", Statuses: activity,
		list: `SELECT ` + customerHead + ` FROM (SELECT * FROM customers d WHERE company_id=$1 AND ` + after + ` AND ($6::text[] IS NULL OR ` + partyState + inState + `) d` + inOrder,
		one:  `SELECT ` + customerHead + ` FROM customers d WHERE d.company_id=$1 AND d.id=$2`}),
	kindOf[Supplier](kind{Path: "/suppliers", Event: "supplier", Name: "Suppliers", Scope: "masterdata.read", Statuses: activity,
		list: `SELECT ` + supplierHead + supplierList + inOrder,
		one:  `SELECT ` + supplierHead + ` FROM suppliers d WHERE (d.company_id=$1 OR d.company_id IS NULL) AND d.id=$2`}),
	kindOf[Project](kind{Path: projectsPath, Event: "project", Name: "Projects", Scope: "projects.read",
		one: `SELECT id,code,name,currency::text,status FROM projects WHERE company_id=$1 AND id=$2`}),
}
