package freight

import (
	"context"
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// A trace is everything that a purchase order has led to: what has arrived, what bringing it has cost, what the goods cost
// with that, the invoices for both and their payments, and what is missing. Amounts are in the currency of the company and
// without tax, unless a currency is named.

// TraceOrder is the order itself.
type TraceOrder struct {
	ID                                 int64
	Number, Supplier, Status, Currency string
	Net                                string // in the currency of the order
	Service                            bool
	CreatedAt                          time.Time
	BaseCurrency                       string
	Received, Billed                   string // what all receipts and all posted invoices for the goods are worth
}

// Difference is what the goods were billed more than they were received at, or less.
func (o TraceOrder) Difference() string { return money(decimal(o.Billed).Sub(decimal(o.Received))) }

// TraceReceipt is a receipt of the order.
type TraceReceipt struct {
	ID             int64
	Number, Status string
	Day            time.Time
	Warehouse      string
	Value, Freight string
	Returned       string // the numbers of returns to the supplier
}

// TraceGood is a product of the order, with what it costs in the end.
type TraceGood struct {
	SKU, Name                 string
	Ordered, Received, Billed string // received and kept
	Arrived, Value            string // all that came, and what it cost
	Freight, InStock          string // and of the freight, what the stock took
}

// UnitCost is what one of them cost without freight.
func (g TraceGood) UnitCost() string { return each(decimal(g.Value), g.Arrived) }

// Landed is what one of them cost with freight.
func (g TraceGood) Landed() string {
	return each(decimal(g.Value).Add(decimal(g.Freight)), g.Arrived)
}

// NotInStock is the freight of goods that were gone when it was posted.
func (g TraceGood) NotInStock() string { return money(decimal(g.Freight).Sub(decimal(g.InStock))) }

func each(value fx.Decimal, quantity string) string {
	if decimal(quantity).IsZero() {
		return ""
	}
	return value.Div(decimal(quantity)).Round(4).String()
}

// TraceInvoice is a supplier invoice for the goods, or for their freight.
type TraceInvoice struct {
	ID                         int64
	Freight                    bool
	Number, Document, Supplier string
	Status, Currency           string
	Day                        time.Time
	Total, Open                string // in the currency of the invoice, with tax
	Net                        string // for this order
}

// TracePayment is money for one of the invoices.
type TracePayment struct {
	ID                      int64
	Number, Invoice, Method string
	Day                     time.Time
	Currency, Amount        string
}

// TraceCharge is a charge with what the goods of the order have taken of it. It can be for goods of other orders as well.
type TraceCharge struct {
	Charge
	here, before string // of the posted amount: the shares of this order, and those of orders with a lower id
}

// Part is what an amount of the whole charge is for this order. The parts of all orders add up to that amount.
func (c TraceCharge) Part(whole string) string {
	base := decimal(c.Base)
	if base.IsZero() {
		return whole
	}
	upTo := func(share fx.Decimal) fx.Decimal { return decimal(whole).Mul(share).Div(base).Round(2) }
	before := decimal(c.before)
	return money(upTo(before.Add(decimal(c.here))).Sub(upTo(before)))
}

// Trace is an order with all that.
type Trace struct {
	Order    TraceOrder
	Receipts []TraceReceipt
	Goods    []TraceGood
	Charges  []TraceCharge
	Invoices []TraceInvoice
	Payments []TracePayment
	Missing  []string // in Indonesian and English
}

// FreightDifference is what carriers have billed more for this order than was expected, or less.
func (t Trace) FreightDifference() string {
	var sum fx.Decimal
	for _, c := range t.Charges {
		if stage := c.Stage(); stage == "INVOICED" || stage == "PAID" {
			sum = sum.Add(decimal(c.Part(c.Difference())))
		}
	}
	return money(sum)
}

const goodsInvoices = `SELECT i.id FROM ap_invoices i WHERE i.company_id=$1 AND i.status<>'VOID' AND (i.po_id=$2 OR i.po_id IS NULL AND i.grn_id IN (SELECT g.id FROM grns g JOIN pos o ON o.id=g.po_id AND o.company_id=$1 WHERE g.po_id=$2))`

// Trace returns everything about an order of the company.
func (s *Charges) Trace(ctx context.Context, company, order int64) (t Trace, err error) {
	orders, err := many[TraceOrder](ctx, s.pool, `SELECT o.id,o.number,COALESCE(s.name,''),o.status,o.currency,COALESCE((SELECT SUM(ROUND(COALESCE(l.written_qty*l.written_price,l.qty*l.price),2)) FROM po_lines l WHERE l.po_id=o.id),0)::text,o.is_service,o.created_at,UPPER(c.base_currency),
			COALESCE((SELECT SUM(ROUND(COALESCE(l.value,l.qty*l.unit_cost)*COALESCE(g.fx_rate,1),2)) FROM grns g JOIN grn_lines l ON l.grn_id=g.id WHERE g.po_id=o.id AND g.status='POSTED'),0)::text,
			COALESCE((SELECT SUM(ROUND(i.subtotal*COALESCE(i.fx_rate,1),2)) FROM ap_invoices i WHERE i.company_id=$1 AND i.status IN ('POSTED','PAID') AND i.id IN (`+goodsInvoices+`)),0)::text
		FROM pos o JOIN companies c ON c.id=o.company_id LEFT JOIN suppliers s ON s.id=o.supplier_id WHERE o.company_id=$1 AND o.id=$2`, company, order)
	if err != nil {
		return t, err
	}
	if len(orders) == 0 {
		return t, ErrChargeNotFound
	}
	t.Order = orders[0]
	if t.Receipts, err = many[TraceReceipt](ctx, s.pool, `SELECT g.id,g.number,g.status,g.received_at,w.name,COALESCE((SELECT SUM(ROUND(COALESCE(l.value,l.qty*l.unit_cost)*COALESCE(g.fx_rate,1),2)) FROM grn_lines l WHERE l.grn_id=g.id),0)::text,
			COALESCE((SELECT SUM(a.amount) FROM freight_allocations a JOIN grn_lines l ON l.id=a.grn_line_id WHERE l.grn_id=g.id AND a.company_id=$1),0)::text,COALESCE((SELECT STRING_AGG(r.number,', ' ORDER BY r.id) FROM goods_return_grns r WHERE r.grn_id=g.id AND r.status='CONFIRMED'),'')
		FROM grns g JOIN pos o ON o.id=g.po_id AND o.company_id=$1 JOIN warehouses w ON w.id=g.warehouse_id WHERE g.po_id=$2 AND g.status<>'CANCELLED' ORDER BY g.id`, company, order); err != nil {
		return t, err
	}
	if t.Goods, err = many[TraceGood](ctx, s.pool, `SELECT p.sku,p.name,TRIM_SCALE(f.ordered)::text,TRIM_SCALE(f.received)::text,TRIM_SCALE(f.billed)::text,TRIM_SCALE(COALESCE(v.qty,0))::text,COALESCE(v.value,0)::text,COALESCE(v.freight,0)::text,COALESCE(v.in_stock,0)::text
		FROM (SELECT x.product_id,MIN(x.po_line_id) AS line,MAX(x.ordered_qty) AS ordered,MAX(x.received_qty) AS received,MAX(x.billed_qty) AS billed FROM po_matching_facts x JOIN pos o ON o.id=x.po_id AND o.company_id=$1 WHERE x.po_id=$2 GROUP BY 1) f JOIN products p ON p.id=f.product_id
		LEFT JOIN LATERAL (SELECT SUM(l.qty) AS qty,SUM(ROUND(COALESCE(l.value,l.qty*l.unit_cost)*COALESCE(g.fx_rate,1),2)) AS value,SUM(a.amount) AS freight,SUM(a.in_stock) AS in_stock FROM grns g JOIN grn_lines l ON l.grn_id=g.id AND l.product_id=f.product_id
			LEFT JOIN LATERAL (SELECT SUM(a.amount) AS amount,SUM(a.in_stock) AS in_stock FROM freight_allocations a WHERE a.grn_line_id=l.id) a ON TRUE WHERE g.po_id=$2 AND g.status='POSTED') v ON TRUE ORDER BY f.line`, company, order); err != nil {
		return t, err
	}
	list, err := s.OfOrder(ctx, company, order)
	if err != nil {
		return t, err
	}
	charges, invoices := make([]int64, len(list)), []int64{}
	for i, c := range list {
		charges[i] = c.ID
	}
	parts, err := many[struct {
		ID           int64
		Here, Before string
	}](ctx, s.pool, `SELECT a.charge_id,COALESCE(SUM(a.amount) FILTER (WHERE g.po_id=$2),0)::text,COALESCE(SUM(a.amount) FILTER (WHERE g.po_id<$2),0)::text
		FROM freight_allocations a JOIN grn_lines l ON l.id=a.grn_line_id JOIN grns g ON g.id=l.grn_id WHERE a.company_id=$1 AND a.charge_id=ANY($3) GROUP BY 1`, company, order, charges)
	if err != nil {
		return t, err
	}
	billed := map[int64]fx.Decimal{} // by an invoice for this order
	for _, c := range list {
		charge := TraceCharge{Charge: c}
		for _, part := range parts {
			if part.ID == c.ID {
				charge.here, charge.before = part.Here, part.Before
			}
		}
		if c.InvoiceID != 0 {
			billed[c.InvoiceID] = billed[c.InvoiceID].Add(decimal(charge.Part(c.Billed)))
		}
		t.Charges = append(t.Charges, charge)
	}
	if t.Invoices, err = many[TraceInvoice](ctx, s.pool, `SELECT i.id,f.net IS NOT NULL,i.number,COALESCE(i.supplier_document_number,''),COALESCE(s.name,''),i.status,i.currency,COALESCE(i.posted_at,i.created_at),i.total::text,CASE WHEN i.status='DRAFT' THEN i.total ELSE b.balance END::text,COALESCE(f.net,ROUND(i.subtotal*COALESCE(i.fx_rate,1),2))::text
		FROM ap_invoices i JOIN v_ap_invoice_balance b ON b.id=i.id LEFT JOIN suppliers s ON s.id=i.supplier_id LEFT JOIN LATERAL (SELECT SUM(ROUND(l.subtotal*COALESCE(i.fx_rate,1),2)) AS net FROM ap_invoice_lines l WHERE l.ap_invoice_id=i.id AND l.freight_charge_id=ANY($3)) f ON TRUE
		WHERE i.company_id=$1 AND i.status<>'VOID' AND (f.net IS NOT NULL OR i.id IN (`+goodsInvoices+`)) ORDER BY f.net IS NOT NULL,i.id`, company, order, charges); err != nil {
		return t, err
	}
	for i, invoice := range t.Invoices {
		invoices = append(invoices, invoice.ID)
		if invoice.Freight {
			t.Invoices[i].Net = money(billed[invoice.ID])
		}
	}
	if t.Payments, err = many[TracePayment](ctx, s.pool, `SELECT p.id,p.number,i.number,COALESCE(p.method,''),COALESCE(a.applied_on,p.paid_at),i.currency,a.amount::text
		FROM ap_payment_allocations a JOIN ap_payments p ON p.id=a.ap_payment_id JOIN ap_invoices i ON i.id=a.ap_invoice_id WHERE i.company_id=$1 AND i.id=ANY($2) ORDER BY p.paid_at,p.id,a.id`, company, invoices); err != nil {
		return t, err
	}
	t.Missing = t.missing()
	return t, nil
}

// short writes a quantity without zeros at the end.
func short(quantity fx.Decimal) string {
	return strconv.FormatFloat(quantity.Round(4).Float64(), 'f', -1, 64)
}

// missing says what still has to happen, in the order in which it does.
func (t Trace) missing() (open []string) {
	say := func(indonesian, english string) { open = append(open, indonesian+" / "+english) }
	switch t.Order.Status {
	case "APPROVED", "CLOSED":
	case "CANCELLED":
		return nil
	default:
		say("Pesanan ini belum disetujui", "The order has not been approved")
		return open
	}
	for _, r := range t.Receipts {
		if r.Status == "DRAFT" {
			say("Penerimaan "+r.Number+" belum diposting", "Receipt "+r.Number+" has not been posted")
		}
	}
	if !t.Order.Service {
		for _, g := range t.Goods {
			if rest := decimal(g.Ordered).Sub(decimal(g.Received)); rest.Cmp(fx.Decimal{}) > 0 && t.Order.Status == "APPROVED" {
				say(short(rest)+" "+g.Name+" belum tiba", short(rest)+" of "+g.Name+" has not arrived")
			}
		}
	}
	for _, c := range t.Charges {
		switch c.Stage() {
		case "CALCULATED":
			say("Biaya pengiriman "+c.Number+" belum dibukukan", "Freight "+c.Number+" has not been posted")
		case "ACCRUED":
			if c.SupplierID == 0 {
				say("Ekspedisi "+c.Carrier+" belum memiliki pemasok, jadi "+c.Number+" tidak dapat ditagih", "Carrier "+c.Carrier+" has no supplier, so "+c.Number+" cannot be billed")
			} else {
				say("Tagihan ekspedisi untuk "+c.Number+" belum masuk", "The bill of the carrier for "+c.Number+" is missing")
			}
		}
	}
	for _, g := range t.Goods {
		basis := decimal(g.Received)
		if t.Order.Service {
			basis = decimal(g.Ordered)
		}
		if rest := basis.Sub(decimal(g.Billed)); rest.Cmp(fx.Decimal{}) > 0 {
			say(short(rest)+" "+g.Name+" belum ditagih", short(rest)+" of "+g.Name+" has not been billed")
		}
	}
	for _, i := range t.Invoices {
		switch {
		case i.Status == "DRAFT":
			say("Faktur "+i.Number+" belum diposting", "Invoice "+i.Number+" has not been posted")
		case decimal(i.Open).Cmp(fx.Decimal{}) > 0:
			say("Faktur "+i.Number+" belum lunas", "Invoice "+i.Number+" has not been paid in full")
		}
	}
	return open
}

func (h *Pages) trace(w http.ResponseWriter, r *http.Request) {
	trace, err := h.charges.Trace(r.Context(), actorOf(r).CompanyID, shared.FormID(chi.URLParam(r, "id")))
	if err != nil {
		h.fail(w, r, err)
		return
	}
	h.render(w, r, http.StatusOK, "pages/procurement/po_trace.html", trace.Order.Number, map[string]any{"T": trace})
}
