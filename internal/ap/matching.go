package ap

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/units"
)

// Results of a matching run and of its lines, from the best to the worst.
const (
	MatchExact     = "MATCHED"
	MatchTolerated = "WITHIN_TOLERANCE"
	MatchException = "EXCEPTION"
	matchDuplicate = "DUPLICATE_REVIEW"
)

// Why an invoice differs from its order. The names are stored.
const (
	reasonNoOrderLine   = "NO_PO_LINE_LINK"
	reasonOtherProduct  = "OTHER_PRODUCT"
	reasonBadQuantities = "INVALID_QTY_FACTS"
	reasonOverOrdered   = "INVOICED_QTY_EXCEEDED"
	reasonNotReceived   = "NOT_RECEIVED"
	reasonPrice         = "PRICE_VARIANCE"
	reasonNoPrice       = "NO_ORDER_PRICE"
	reasonTax           = "TAX_VARIANCE"
	reasonTotal         = "TOTAL_VARIANCE"
	reasonNoLines       = "NO_LINES"
)

// ReasonLabel says in words why an invoice differs.
func ReasonLabel(reason string) string {
	switch reason {
	case reasonNoOrderLine:
		return "Tidak ada baris pesanan / Not in the order"
	case reasonOtherProduct:
		return "Produk lain dari yang dipesan / Another product than ordered"
	case reasonBadQuantities:
		return "Jumlah tidak masuk akal / The quantities make no sense"
	case reasonOverOrdered:
		return "Lebih banyak dari yang dipesan / More than was ordered"
	case reasonNotReceived:
		return "Lebih banyak dari yang diterima / More than has arrived"
	case reasonPrice:
		return "Harga lain dari pesanan / Another price than ordered"
	case reasonNoPrice:
		return "Pesanan tidak memuat harga / The order has no price"
	case reasonTax:
		return "Pajak lain dari pesanan / Another tax rate than ordered"
	case reasonTotal:
		return "Selisih nilai di atas toleransi / The difference in money is above the tolerance"
	case reasonNoLines:
		return "Faktur tanpa baris / An invoice without lines"
	}
	return reason
}

// ErrMatchingPolicyNotFound means that nobody has said yet how exact invoices of the
// supplier have to be.
var ErrMatchingPolicyNotFound = errors.New("no matching policy found for invoice")

// OrderFact is a line of an order, with what happened to its product in the whole order.
type OrderFact struct {
	POLineID, ProductID       int64
	Product                   string
	Service                   bool
	Price, TaxPct             fx.Decimal
	Ordered, Received, Billed fx.Decimal
	LineOrdered, LineBilled   fx.Decimal // of the line itself: others may have another price
	// Of a line that is written in a further unit: the price for one of it, and what the line costs. Quantities
	// above are in the base unit.
	Unit                 units.Unit
	UnitPrice, LineValue fx.Decimal
}

// part is what a quantity of the line costs that is billed now, beside what is billed of the line already. That counts at
// the price of the order: where the supplier has charged another one, the difference is no part of the next bill.
func (f OrderFact) part(quantity fx.Decimal) fx.Decimal {
	billed := f.LineValue.Mul(f.LineBilled).Div(f.LineOrdered).Round(2)
	return units.Part(f.LineValue, f.LineOrdered, f.LineBilled, billed, quantity)
}

// priceFor is the price of the order for one of a unit, as an invoice in that unit has it.
func (f OrderFact) priceFor(unit units.Unit) fx.Decimal {
	switch {
	case unit.Base():
		return f.Price
	case unit.ID == f.Unit.ID:
		return f.UnitPrice
	case f.Unit.Base():
		return unit.PriceFrom(f.Unit, f.Price, 4)
	}
	return unit.PriceFrom(f.Unit, f.UnitPrice, 4)
}

// MatchingService compares invoices with their orders and receipts.
type MatchingService struct {
	repo Repository
}

// NewMatchingService returns a service on a repository.
func NewMatchingService(repo Repository) *MatchingService {
	return &MatchingService{repo: repo}
}

// RunMatch compares an invoice of the company with its order and stores the result. It always makes a new
// run; the latest one counts.
func (s *MatchingService) RunMatch(ctx context.Context, companyID, invoiceID, runBy int64) (MatchingRun, error) {
	invoice, err := s.repo.GetAPInvoiceWithDetails(ctx, companyID, invoiceID)
	if err != nil {
		return MatchingRun{}, err
	}
	policy, err := s.repo.GetActiveMatchingPolicy(ctx, invoice.CompanyID, &invoice.SupplierID, nil)
	if err != nil {
		return MatchingRun{}, err
	}
	facts := map[int64]OrderFact{}
	if invoice.POID != nil {
		if facts, err = s.repo.OrderFacts(ctx, *invoice.POID); err != nil {
			return MatchingRun{}, err
		}
	}
	freight := map[int64]OrderFact{}
	if slices.ContainsFunc(invoice.Lines, func(l APInvoiceLine) bool { return l.FreightID != nil }) {
		if freight, err = s.repo.FreightFacts(ctx, companyID, invoiceID); err != nil {
			return MatchingRun{}, err
		}
	}
	run, err := match(invoice, *policy, facts, freight)
	if err != nil {
		return MatchingRun{}, fmt.Errorf("match invoice %d: %w", invoiceID, err)
	}
	if runBy > 0 {
		run.RunBy = &runBy
	}
	err = s.repo.WithTx(ctx, func(ctx context.Context, tx TxRepository) error {
		if err := tx.CloseSupersededExceptions(ctx, invoiceID, run.RunBy); err != nil {
			return err
		}
		if run.ID, err = tx.CreateMatchingRun(ctx, run); err != nil {
			return err
		}
		for i := range run.Lines {
			run.Lines[i].MatchingRunID = run.ID
			if err := tx.CreateMatchingRunLine(ctx, run.Lines[i]); err != nil {
				return err
			}
		}
		return nil
	})
	return run, err
}

// match compares what an invoice bills with what was ordered and received. Quantities are
// added up over the product, with what was billed before, because a receipt does not say for
// which line of an order it is; and over the line, because prices and tax rates are those of
// the line. A line with a quantity of zero is not billed this time. freight is what lines for freight charges are compared
// with: such a charge is billed once and as a whole, so its amount counts, however the line is written.
func match(invoice APInvoiceWithDetails, policy MatchingPolicy, facts, freight map[int64]OrderFact) (MatchingRun, error) {
	run := MatchingRun{APInvoiceID: invoice.ID, PolicyID: &policy.ID, InvoiceTotal: invoice.Total, Status: MatchExact, ActionRecommended: "MANUAL_POST"}
	if policy.AutoPost {
		run.ActionRecommended = "AUTO_POST"
	}
	facts = maps.Clone(facts)
	zero, hundred := fx.MustDecimal("0"), fx.MustDecimal("100")
	tolerance := map[string]fx.Decimal{}
	for name, value := range map[string]float64{"quantity": policy.QtyTolerancePct, "price": policy.PriceTolerancePct, "tax": policy.TaxTolerancePct, "total": policy.TotalToleranceAmt} {
		limit, err := fx.FromLegacyFloat(value, 4)
		if err != nil {
			return run, err
		}
		tolerance[name] = limit
	}
	// worse makes a status at most as good as another.
	rank := map[string]int{MatchExact: 0, MatchTolerated: 1, MatchException: 2}
	worse := func(status *string, other string) {
		if rank[other] > rank[*status] {
			*status = other
		}
	}

	type values struct{ quantity, price, tax fx.Decimal }
	lines := make([]values, len(invoice.Lines))
	billed := map[int64]fx.Decimal{} // now, by product
	onLine := map[int64]fx.Decimal{} // now, by line of the order
	some := false
	for i, line := range invoice.Lines {
		quantity, err := fx.FromLegacyFloat(line.Quantity, 4)
		if err != nil {
			return run, err
		}
		price, err := fx.FromLegacyFloat(line.Billed().Price, 4) // for the unit of the line
		if err != nil {
			return run, err
		}
		discount, err := fx.FromLegacyFloat(line.DiscountPct, 2)
		if err != nil {
			return run, err
		}
		rate, err := fx.FromLegacyFloat(line.TaxPct, 2)
		if err != nil {
			return run, err
		}
		lines[i] = values{quantity, price.Mul(hundred.Sub(discount)).Div(hundred), rate}
		if line.FreightID != nil && !quantity.IsZero() {
			lines[i] = values{fx.MustDecimal("1"), lines[i].price.Mul(quantity).Round(2), rate}
		}
		billed[line.ProductID] = billed[line.ProductID].Add(quantity)
		if line.POLineID != nil {
			onLine[*line.POLineID] = onLine[*line.POLineID].Add(quantity)
		}
		some = some || !quantity.IsZero()
	}

	expected, ordered, received := zero, zero, zero
	for i, line := range invoice.Lines {
		result := MatchingRunLine{APInvoiceLineID: line.ID, POLineID: line.POLineID, GRNLineID: line.GRNLineID, InvoiceQty: line.Quantity, InvoicePrice: line.Billed().Price, InvoiceTaxPct: line.TaxPct, Status: MatchExact}
		differ := func(status string, reasons ...string) {
			worse(&result.Status, status)
			for _, reason := range reasons {
				if !slices.Contains(result.Reasons, reason) {
					result.Reasons = append(result.Reasons, reason)
				}
			}
		}
		now := lines[i]
		var fact OrderFact
		known := false
		all, onThis := billed[line.ProductID], fx.Decimal{}
		if line.POLineID != nil {
			fact, known = facts[*line.POLineID]
			onThis = onLine[fact.POLineID]
		} else if line.FreightID != nil {
			fact, known = freight[*line.FreightID]
			all, onThis = now.quantity, now.quantity
		}
		switch {
		case !known:
			differ(MatchException, reasonNoOrderLine)
		case fact.ProductID != line.ProductID:
			differ(MatchException, reasonOtherProduct)
		case now.quantity.Cmp(zero) < 0 || fact.Ordered.Cmp(zero) <= 0 || fact.Billed.Cmp(zero) < 0:
			differ(MatchException, reasonBadQuantities)
		default:
			price := fact.priceFor(line.Written.Unit)
			poQty, poPrice, grnQty, prior, linePrior, poTax := fact.Ordered.Float64(), price.Float64(), fact.Received.Float64(), fact.Billed.Float64(), fact.LineBilled.Float64(), fact.TaxPct.Float64()
			result.POQty, result.POPrice, result.GRNQty, result.PriorQty, result.LinePriorQty, result.POTaxPct = &poQty, &poPrice, &grnQty, &prior, &linePrior, &poTax

			if now.quantity.IsZero() {
				break
			}
			// over compares with a limit that may be exceeded by the tolerance.
			over := func(all, limit fx.Decimal, reason string) {
				if all.Cmp(limit) <= 0 {
					return
				}
				if limit.Cmp(zero) > 0 && all.Sub(limit).Mul(hundred).Cmp(limit.Mul(tolerance["quantity"])) <= 0 {
					differ(MatchTolerated)
					return
				}
				differ(MatchException, reason)
			}
			all = fact.Billed.Add(all)
			over(all, fact.Ordered, reasonOverOrdered)
			over(fact.LineBilled.Add(onThis), fact.LineOrdered, reasonOverOrdered)
			if policy.RequireReceipt && !fact.Service {
				over(all, fact.Received, reasonNotReceived)
			}
			if price.Cmp(zero) <= 0 && (!now.price.IsZero() || !priced(facts, line.ProductID)) {
				differ(MatchException, reasonNoPrice)
			}
			if difference := absolute(now.price.Sub(price)); !difference.IsZero() {
				if price.Cmp(zero) > 0 && difference.Mul(hundred).Cmp(price.Mul(tolerance["price"])) <= 0 {
					differ(MatchTolerated)
				} else {
					differ(MatchException, reasonPrice)
				}
			}
			if difference := absolute(now.tax.Sub(fact.TaxPct)); !difference.IsZero() {
				if difference.Cmp(tolerance["tax"]) <= 0 {
					differ(MatchTolerated)
				} else {
					differ(MatchException, reasonTax)
				}
			}
			net := now.quantity.Mul(fact.Price).Round(2)
			if !fact.Unit.Base() && !fact.LineOrdered.IsZero() {
				// Its part of the order. An invoice that was written before others were posted, or voided, can have the
				// other of the two cents that the quantity times the price lies between: that is right as well.
				net = fact.part(now.quantity)
				billed, exact := fx.Exact(line.Subtotal).Round(2), fact.LineValue.Mul(now.quantity).Div(fact.LineOrdered)
				if absolute(billed.Sub(exact)).Cmp(fx.MustDecimal("0.01")) < 0 {
					net = billed
				}
				fact.LineBilled = fact.LineBilled.Add(now.quantity)
				facts[fact.POLineID] = fact
			}
			expected = expected.Add(net).Add(net.Mul(fact.TaxPct).Div(hundred).Round(2))
			ordered = ordered.Add(net)
			if fact.Received.Cmp(zero) > 0 {
				received = received.Add(net)
			}
		}
		worse(&run.Status, result.Status)
		run.Lines = append(run.Lines, result)
	}
	if !some {
		run.Status, run.Reasons = MatchException, append(run.Reasons, reasonNoLines)
	}

	total, err := fx.FromLegacyFloat(invoice.Total, 2)
	if err != nil {
		return run, err
	}
	if difference := absolute(total.Sub(expected)); !difference.IsZero() {
		if difference.Cmp(tolerance["total"]) <= 0 {
			worse(&run.Status, MatchTolerated)
		} else {
			run.Status, run.Reasons = MatchException, append(run.Reasons, reasonTotal)
		}
	}
	poTotal, grnTotal := ordered.Float64(), received.Float64()
	run.POTotal, run.GRNTotal = &poTotal, &grnTotal
	if run.Status == MatchException {
		run.ActionRecommended = "REVIEW_REQUIRED"
	}
	return run, nil
}

// priced reports whether another line of the order has a price for a product: the one without is free then, such as the
// eleventh for the price of ten, and not forgotten.
func priced(facts map[int64]OrderFact, productID int64) bool {
	for _, fact := range facts {
		if fact.ProductID == productID && fact.Price.Cmp(fx.Decimal{}) > 0 {
			return true
		}
	}
	return false
}

func absolute(d fx.Decimal) fx.Decimal {
	zero := fx.MustDecimal("0")
	if d.Cmp(zero) < 0 {
		return zero.Sub(d)
	}
	return d
}
