package ap

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/procurement"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/units"
)

// What entering and matching an invoice refuses.
var (
	ErrNothingToInvoice   = errors.New("ap: nothing is left to invoice on the order")
	ErrDocumentTaken      = errors.New("ap: supplier document number is taken")
	ErrBilledAmounts      = errors.New("ap: billed quantities, prices and taxes make no sense")
	ErrOwnException       = errors.New("ap: exception of an own invoice")
	ErrExceptionReason    = errors.New("ap: exception resolution needs a reason")
	ErrNotMatched         = errors.New("ap: invoice is not matched")
	ErrNotAutomatic       = errors.New("ap: the policy leaves the posting to a person")
	ErrDifferencesOpen    = errors.New("ap: differences are not accepted")
	ErrMatchingOutdated   = errors.New("ap: order has moved since the invoice was matched")
	ErrPolicyInput        = errors.New("ap: matching policy is incomplete")
	ErrWorthless          = errors.New("ap: invoice is worth nothing")
	ErrNotBilled          = errors.New("ap: returned goods were not billed")
	ErrReturnNotConfirmed = errors.New("ap: goods return is not confirmed")
	ErrTooMuch            = errors.New("ap: amount is too large")
	ErrPolicyNotEditable  = errors.New("ap: matching policy cannot be ended")
)

func init() {
	for err, message := range map[error]string{
		ErrNothingToInvoice:       "Tidak ada lagi yang dapat ditagih untuk pesanan ini / Nothing is left to invoice on this order",
		ErrDocumentTaken:          "Nomor faktur pemasok ini sudah dipakai / This invoice number of the supplier was entered before",
		ErrBilledAmounts:          "Jumlah, harga, dan pajak tidak boleh negatif, dan paling sedikit satu baris harus ditagih / Quantities, prices and taxes cannot be negative, and at least one line has to be billed",
		ErrOwnException:           "Selisih faktur yang Anda buat atau isi diputuskan oleh orang lain / Differences of an invoice that you made or filled in are decided by somebody else",
		ErrExceptionReason:        "Tulis alasannya / Give a reason",
		ErrNotMatched:             "Faktur ini belum dicocokkan / This invoice has not been matched yet",
		ErrDifferencesOpen:        "Selisih faktur ini belum diterima; lihat pencocokannya / The differences of this invoice have not been accepted; see its matching",
		ErrMatchingOutdated:       "Pesanan atau faktur berubah sejak dicocokkan; cocokkan lagi / The order or the invoice has changed since it was matched; match it again",
		ErrWorthless:              "Faktur bernilai nol tidak dapat diposting / An invoice worth nothing cannot be posted",
		ErrReturnNotConfirmed:     "Pengembalian ini belum dikonfirmasi / This return has not been confirmed",
		ErrExceptionAlreadyClosed: "Pertanyaan ini sudah dijawab atau digantikan oleh pencocokan baru / This question has been answered already, or a new comparison has replaced it",
		ErrDebitExceedsBalance:    "Nilai nota debit melebihi sisa faktur; mungkin faktur sudah dibayar / The debit note is more than what is still open on the invoice; it may have been paid",
		ErrTooMuch:                "Jumlah atau nilai ini terlalu besar / This quantity or amount is too large",
		ErrNotBilled:              "Barang yang dikembalikan ini belum pernah ditagih, atau sudah dibuatkan nota debit / These returned goods were never billed, or have been credited already",
		ErrPolicyInput:            "Isi nama, toleransi 0 sampai 100 persen, dan tanggal mulai / Fill in a name, tolerances from 0 to 100 percent and the first day",
		ErrPolicyNotEditable:      "Kebijakan ini tidak dapat diakhiri di sini / This policy cannot be ended here",
		ErrMatchingPolicyNotFound: "Belum ada kebijakan pencocokan untuk pemasok ini / There is no matching policy for this supplier yet",
	} {
		shared.RegisterUserSafeMessage(err, message)
	}
}

// amounts are the money of a line: what it costs, its tax, and both.
type amounts struct{ net, tax, total fx.Decimal }

func lineAmounts(quantity, unitPrice, discountPct, taxPct float64) (a amounts, err error) {
	hundred := fx.MustDecimal("100")
	values := make([]fx.Decimal, 4)
	for i, v := range []float64{quantity, unitPrice, discountPct, taxPct} {
		// As they are stored.
		if values[i], err = fx.FromLegacyFloat(v, []int{4, 4, 2, 2}[i]); err != nil {
			return a, err
		}
	}
	a.net = values[0].Mul(values[1]).Mul(hundred.Sub(values[2])).Div(hundred).Round(2)
	a.tax = a.net.Mul(values[3]).Div(hundred).Round(2)
	a.total = a.net.Add(a.tax)
	return a, nil
}

// amounts are those of the line that will be stored.
func (l CreateAPInvoiceLineInput) amounts() (amounts, error) {
	return billedAmounts(l.Written.Or(l.Quantity, l.UnitPrice), l.DiscountPct, l.TaxPct, l.Net)
}

// billedAmounts are those of a line as it is written, or with this net amount.
func billedAmounts(w units.Written, discountPct, taxPct float64, net *fx.Decimal) (amounts, error) {
	a, err := lineAmounts(w.Quantity, w.Price, discountPct, taxPct)
	if err != nil || net == nil {
		return a, err
	}
	rate, err := fx.FromLegacyFloat(taxPct, 2)
	a.net, a.tax = *net, net.Mul(rate).Div(fx.MustDecimal("100")).Round(2)
	a.total = a.net.Add(a.tax)
	return a, err
}

// bill puts a quantity of a line of the order on an invoice, in the unit of the order if it comes out in that. The invoice
// bills its part of what the line costs, and the last one the rest. facts remember it for the next line.
func bill(line procurement.POLine, receiptLine *int64, facts map[int64]OrderFact, quantity fx.Decimal) CreateAPInvoiceLineInput {
	fact := facts[line.ID]
	billed := billLine(line, receiptLine, fact, quantity)
	if !fact.Unit.Base() {
		net := fact.part(quantity)
		billed.Net = &net
		if of, ok := fact.Unit.FromBase(billed.Quantity); ok {
			billed.Written = units.Written{Unit: fact.Unit, Quantity: of, Price: fact.UnitPrice.Float64()}
		}
		fact.LineBilled, fact.LineBilledNet = fact.LineBilled.Add(quantity), fact.LineBilledNet.Add(net)
		facts[line.ID] = fact
	}
	return billed
}

// leftToBill returns the lines of an order with what can be invoiced of them: what has come
// and was not billed, or what was ordered if nothing has come yet. Several lines of one
// product share it in their order, each up to what is left of itself.
func leftToBill(lines []procurement.POLine, facts map[int64]OrderFact) []CreateAPInvoiceLineInput {
	zero := fx.MustDecimal("0")
	facts = maps.Clone(facts)
	left := map[int64]fx.Decimal{} // by product
	for _, fact := range facts {
		basis := fact.Ordered
		if !fact.Service && fact.Received.Cmp(zero) > 0 {
			basis = fact.Received
		}
		left[fact.ProductID] = basis.Sub(fact.Billed)
	}
	var billed []CreateAPInvoiceLineInput
	for i, line := range lines {
		fact, ok := facts[line.ID]
		if !ok || left[line.ProductID].Cmp(zero) <= 0 {
			continue
		}
		quantity := fact.LineOrdered.Sub(fact.LineBilled)
		last := !slices.ContainsFunc(lines[i+1:], func(l procurement.POLine) bool { return l.ProductID == line.ProductID })
		if quantity.Cmp(left[line.ProductID]) > 0 || last {
			quantity = left[line.ProductID]
		}
		if quantity.Cmp(zero) <= 0 {
			continue
		}
		left[line.ProductID] = left[line.ProductID].Sub(quantity)
		billed = append(billed, bill(line, nil, facts, quantity))
	}
	return billed
}

// billReceipt returns the lines of a receipt at the prices and taxes of its order. A receipt
// says which product came, not for which line of the order: the lines that are not billed yet
// take it, one after the other.
func billReceipt(received []procurement.GRNLine, lines []procurement.POLine, facts map[int64]OrderFact) ([]CreateAPInvoiceLineInput, error) {
	zero := fx.MustDecimal("0")
	facts = maps.Clone(facts)
	left := map[int64]fx.Decimal{} // by line of the order
	for id, fact := range facts {
		left[id] = fact.LineOrdered.Sub(fact.LineBilled)
	}
	lines = slices.SortedFunc(slices.Values(lines), func(a, b procurement.POLine) int { return cmp.Compare(a.ID, b.ID) })
	var billed []CreateAPInvoiceLineInput
	for _, receipt := range received {
		rest, err := fx.FromLegacyFloat(receipt.Qty, 4)
		if err != nil {
			return nil, err
		}
		of := slices.DeleteFunc(slices.Clone(lines), func(l procurement.POLine) bool { return l.ProductID != receipt.ProductID })
		if len(of) == 0 {
			return nil, fmt.Errorf("%w: product %d", ErrGRNLineHasNoPOLine, receipt.ProductID)
		}
		for i, line := range of {
			quantity := left[line.ID]
			if quantity.Cmp(rest) > 0 || i == len(of)-1 {
				quantity = rest
			}
			if quantity.Cmp(zero) <= 0 {
				continue
			}
			left[line.ID], rest = left[line.ID].Sub(quantity), rest.Sub(quantity)
			billed = append(billed, bill(line, &receipt.ID, facts, quantity))
		}
	}
	return billed, nil
}

func billLine(line procurement.POLine, receiptLine *int64, fact OrderFact, quantity fx.Decimal) CreateAPInvoiceLineInput {
	description := line.Note
	if description == "" {
		description = fact.Product
	}
	return CreateAPInvoiceLineInput{POLineID: &line.ID, GRNLineID: receiptLine, ProductID: line.ProductID, Description: description, Quantity: quantity.Float64(), UnitPrice: fact.Price.Float64(), TaxPct: fact.TaxPct.Float64()}
}

// BilledLine is what a supplier billed for a line of a draft: so many of a unit, at a price for one of it.
type BilledLine struct {
	ID                          int64
	Quantity, UnitPrice, TaxPct float64
	Unit                        *string       // nil leaves the one that the line has
	Written                     units.Written // which EnterBill fills in, with Quantity and UnitPrice in the base unit
}

// LineUnits are the units that a line of an invoice can be written in.
type LineUnits struct {
	Base    string // the name of the base unit of the product
	Further []units.Unit
}

// write is what was billed as the line will have it.
func (u LineUnits) write(line BilledLine, was APInvoiceLine) (APInvoiceLine, error) {
	unit := was.Written.Unit
	if line.Unit != nil && *line.Unit != unit.Name {
		unit = units.Unit{}
		if name := strings.TrimSpace(*line.Unit); name != "" && name != u.Base {
			at := slices.IndexFunc(u.Further, func(f units.Unit) bool { return strings.EqualFold(f.Name, name) })
			if at < 0 {
				return was, shared.NewValidationError("", "Produk ini tidak dibeli per "+shared.CleanText(name, 40)+" / This product is not bought by "+shared.CleanText(name, 40))
			}
			unit = u.Further[at]
		}
	}
	price := line.UnitPrice
	if !unit.Base() {
		price = fx.Exact(price).Round(4).Float64()
	} else if len(u.Further) == 0 { // as it was before there were units
		line.Quantity = fx.Exact(line.Quantity).Round(4).Float64()
	}
	var err error
	was.Quantity, was.UnitPrice, was.Written, err = unit.Write(line.Quantity, price, u.Base, 4)
	return was, err
}

// BilledInvoice is what a supplier billed.
type BilledInvoice struct {
	CompanyID, InvoiceID, UserID int64
	DocumentNumber               string
	DueDate                      time.Time
	Lines                        []BilledLine
}

// What the columns hold: quantities and prices as in orders, totals in NUMERIC(14,2).
const (
	largestOnLine = 1e10
	largestTotal  = 1e12
)

func deref(text *string) string {
	if text == nil {
		return ""
	}
	return *text
}

// EnterBill corrects a draft to what the supplier billed, and matches it again.
func (s *Service) EnterBill(ctx context.Context, in BilledInvoice) (MatchingRun, error) {
	invoice, err := s.GetAPInvoiceWithDetails(ctx, in.CompanyID, in.InvoiceID)
	if err != nil {
		return MatchingRun{}, err
	}
	if invoice.Status != APStatusDraft {
		return MatchingRun{}, ErrInvalidStatus
	}
	zero := fx.MustDecimal("0")
	sum := amounts{zero, zero, zero}
	values := make(map[int64]amounts, len(in.Lines))
	changed := false
	of, err := s.repo.BilledUnits(ctx, in.CompanyID, in.InvoiceID)
	if err != nil {
		return MatchingRun{}, err
	}
	in.Lines = slices.Clone(in.Lines)
	for at := range in.Lines {
		line := &in.Lines[at]
		if line.Quantity < 0 || line.Quantity >= largestOnLine || line.UnitPrice < 0 || line.UnitPrice >= largestOnLine || line.TaxPct < 0 || line.TaxPct > 100 {
			if line.Quantity >= largestOnLine || line.UnitPrice >= largestOnLine {
				return MatchingRun{}, ErrTooMuch
			}
			return MatchingRun{}, ErrBilledAmounts
		}
		i := slices.IndexFunc(invoice.Lines, func(l APInvoiceLine) bool { return l.ID == line.ID })
		if i < 0 {
			return MatchingRun{}, ErrInvoiceNotFound
		}
		was := invoice.Lines[i]
		billed, err := of[line.ID].write(*line, was)
		if err != nil {
			return MatchingRun{}, err
		}
		// What nobody has changed keeps its amount, which can have a cent of the order that quantity times price has not.
		var net *fx.Decimal
		if billed.Billed() == was.Billed() {
			value, err := fx.FromLegacyFloat(was.Subtotal, 2)
			if err != nil {
				return MatchingRun{}, ErrBilledAmounts
			}
			net = &value
		}
		a, err := billedAmounts(billed.Billed(), was.DiscountPct, line.TaxPct, net)
		if err != nil {
			return MatchingRun{}, ErrBilledAmounts
		}
		changed = changed || net == nil || was.TaxPct != line.TaxPct
		line.Quantity, line.UnitPrice, line.Written = billed.Quantity, billed.UnitPrice, billed.Written
		values[line.ID] = a
		sum = amounts{sum.net.Add(a.net), sum.tax.Add(a.tax), sum.total.Add(a.total)}
	}
	if len(values) != len(invoice.Lines) || !slices.ContainsFunc(in.Lines, func(l BilledLine) bool { return l.Quantity > 0 }) {
		return MatchingRun{}, ErrBilledAmounts
	}
	if sum.total.Float64() >= largestTotal {
		return MatchingRun{}, ErrTooMuch
	}
	in.DocumentNumber = strings.TrimSpace(in.DocumentNumber)
	if !changed && in.DocumentNumber == deref(invoice.SupplierDocumentNumber) && in.DueDate.Format(time.DateOnly) == invoice.DueAt.Format(time.DateOnly) {
		return s.MatchAgain(ctx, in.CompanyID, in.InvoiceID, in.UserID) // whoever only looks has not filled it in
	}
	err = s.repo.WithTx(ctx, func(ctx context.Context, tx TxRepository) error {
		locked, err := tx.LockInvoices(ctx, []int64{in.InvoiceID})
		if err != nil {
			return err
		}
		if locked[in.InvoiceID].Status != APStatusDraft {
			return ErrInvalidStatus
		}
		if err := tx.SaveBill(ctx, in, invoice.SupplierID, values, sum); err != nil {
			return err
		}
		return s.auditTx(ctx, tx, shared.AuditLog{CompanyID: in.CompanyID, ActorID: in.UserID, Action: "bill", Entity: "ap_invoice", EntityID: strconv.FormatInt(in.InvoiceID, 10),
			Meta: map[string]any{"supplier_document": in.DocumentNumber, "total_before": invoice.Total, "total": sum.total.Round(2).String()}})
	})
	if err != nil {
		return MatchingRun{}, err
	}
	return s.MatchAgain(ctx, in.CompanyID, in.InvoiceID, in.UserID)
}

// MatchAgain compares a draft with its order as it is now. The result replaces the last one,
// and what somebody decided about that.
func (s *Service) MatchAgain(ctx context.Context, companyID, invoiceID, userID int64) (MatchingRun, error) {
	invoice, err := s.repo.GetAPInvoice(ctx, companyID, invoiceID)
	if err != nil {
		return MatchingRun{}, err
	}
	if invoice.Status != APStatusDraft {
		return MatchingRun{}, ErrInvalidStatus
	}
	run, err := NewMatchingService(s.repo).RunMatch(ctx, companyID, invoiceID, userID)
	if err != nil || run.Status != MatchException {
		return run, err
	}
	return run, NewExceptionService(s.repo).differs(ctx, run)
}

// MatchedLine is a line of an invoice with what the last run found.
type MatchedLine struct {
	APInvoiceLine
	Units  LineUnits
	Result *MatchingRunLine
}

// MatchingView is an invoice with its last run and what was decided about it.
type MatchingView struct {
	Invoice    APInvoiceWithDetails
	Lines      []MatchedLine
	Run        *MatchingRun
	Exceptions []APException
	Accepted   bool // the differences
	Moved      bool // the order or the invoice has changed since the run
}

// Matching returns the matching of an invoice of the company.
func (s *Service) Matching(ctx context.Context, companyID, invoiceID int64) (MatchingView, error) {
	invoice, err := s.GetAPInvoiceWithDetails(ctx, companyID, invoiceID)
	if err != nil {
		return MatchingView{}, err
	}
	view := MatchingView{Invoice: invoice}
	if view.Run, err = s.repo.GetLatestMatchingRun(ctx, invoiceID); err != nil {
		return view, err
	}
	results := map[int64]*MatchingRunLine{}
	if view.Run != nil {
		for i := range view.Run.Lines {
			results[view.Run.Lines[i].APInvoiceLineID] = &view.Run.Lines[i]
		}
		standing, err := s.repo.Standing(ctx, companyID, invoiceID)
		if err != nil {
			return view, err
		}
		if standing != nil {
			view.Accepted = standing.Accepted
			view.Moved = invoice.Status == APStatusDraft && !standing.current()
		}
	}
	of, err := s.repo.BilledUnits(ctx, companyID, invoiceID)
	if err != nil {
		return view, err
	}
	for _, line := range invoice.Lines {
		view.Lines = append(view.Lines, MatchedLine{APInvoiceLine: line, Units: of[line.ID], Result: results[line.ID]})
	}
	view.Exceptions, err = NewExceptionService(s.repo).ListExceptionsForCompany(ctx, companyID, "", 0, invoiceID, 20, 0)
	return view, err
}

// Standing is what the last comparison of an invoice is worth.
type Standing struct {
	RunID       int64
	Status      string
	Automatic   bool // the policy posts what matches
	Describes   bool // the invoice as it is now
	Moved       bool // something else was billed for the order since, or goods went back
	MoreArrived bool
	Accepted    bool // all differences, by somebody
	Total, Tax  fx.Decimal
}

func (s *Standing) current() bool { return s.Describes && !s.Moved }

// allows says why an invoice cannot be posted, or nil.
func (s *Standing) allows(automatic bool) error {
	switch {
	case s == nil:
		return ErrNotMatched
	case !s.current():
		return ErrMatchingOutdated
	case automatic && !s.Automatic:
		return ErrNotAutomatic
	case s.Status == MatchExact || s.Status == MatchTolerated || s.Accepted:
		return nil
	}
	return fmt.Errorf("%w: matching status is %s", ErrDifferencesOpen, s.Status)
}

// refreshMatching compares an invoice again before somebody posts it, if the last comparison
// is out of date or goods have arrived that were missing. What was accepted stays.
func (s *Service) refreshMatching(ctx context.Context, input PostAPInvoiceInput) error {
	standing, err := s.repo.Standing(ctx, input.CompanyID, input.InvoiceID)
	if err != nil {
		return fmt.Errorf("failed to check matching status: %w", err)
	}
	if input.Automatic || standing.allows(false) == nil || standing != nil && standing.current() && !standing.MoreArrived {
		return nil // or there is nothing new; the posting says what is wrong
	}
	_, err = s.MatchAgain(ctx, input.CompanyID, input.InvoiceID, input.PostedBy)
	return err
}

// PolicyInput is a new matching policy.
type PolicyInput struct {
	CompanyID, UserID                                   int64
	Name                                                string
	SupplierID                                          *int64 // none is every supplier
	QtyTolerancePct, PriceTolerancePct, TaxTolerancePct float64
	TotalToleranceAmt                                   float64
	RequireReceipt, AutoPost                            bool
	From                                                time.Time
}

// SupplierChoice is a supplier to choose from.
type SupplierChoice struct {
	ID   int64
	Name string
}

// MatchingPolicies lists the policies that concern a company, those of all companies too.
func (s *Service) MatchingPolicies(ctx context.Context, companyID int64) ([]MatchingPolicy, error) {
	return s.repo.ListMatchingPolicies(ctx, companyID)
}

// Suppliers lists the suppliers for which a company can have a policy.
func (s *Service) Suppliers(ctx context.Context, companyID int64) ([]SupplierChoice, error) {
	return s.repo.SuppliersOf(ctx, companyID)
}

// Why says in words what a run found about a line.
func (l MatchingRunLine) Why() []string { return labels(l.Reasons) }

// Why says in words what a run found about the invoice as a whole.
func (r MatchingRun) Why() []string { return labels(r.Reasons) }

func labels(reasons []string) []string {
	words := make([]string, len(reasons))
	for i, reason := range reasons {
		words[i] = ReasonLabel(reason)
	}
	return words
}

// Withdrawn reports whether a policy was ended before it counted for a whole day.
func (p MatchingPolicy) Withdrawn() bool {
	return p.EffectiveTo != nil && p.EffectiveTo.Before(p.EffectiveFrom)
}

// AddMatchingPolicy stores a policy of a company. The latest one that has begun counts, one
// for a supplier before one for all.
func (s *Service) AddMatchingPolicy(ctx context.Context, in PolicyInput) error {
	in.Name = strings.TrimSpace(in.Name)
	if in.Name == "" || in.From.IsZero() || in.TotalToleranceAmt < 0 {
		return ErrPolicyInput
	}
	for _, percent := range []float64{in.QtyTolerancePct, in.PriceTolerancePct, in.TaxTolerancePct} {
		if percent < 0 || percent > 100 {
			return ErrPolicyInput
		}
	}
	return s.repo.WithTx(ctx, func(ctx context.Context, tx TxRepository) error {
		id, err := tx.CreateMatchingPolicy(ctx, in)
		if err != nil {
			return err
		}
		return s.auditTx(ctx, tx, shared.AuditLog{CompanyID: in.CompanyID, ActorID: in.UserID, Action: "matching_policy.create", Entity: "ap_matching_policy", EntityID: strconv.FormatInt(id, 10),
			Meta: map[string]any{"name": in.Name, "supplier_id": in.SupplierID, "quantity_pct": in.QtyTolerancePct, "price_pct": in.PriceTolerancePct, "tax_pct": in.TaxTolerancePct, "total": in.TotalToleranceAmt, "require_receipt": in.RequireReceipt, "auto_post": in.AutoPost, "from": in.From.Format(time.DateOnly)}})
	})
}

// EndMatchingPolicy withdraws a policy of the company, from this day on.
func (s *Service) EndMatchingPolicy(ctx context.Context, companyID, userID, id int64) error {
	return s.repo.WithTx(ctx, func(ctx context.Context, tx TxRepository) error {
		ended, err := tx.EndMatchingPolicy(ctx, companyID, id)
		if err != nil {
			return err
		}
		if !ended {
			return ErrPolicyNotEditable
		}
		return s.auditTx(ctx, tx, shared.AuditLog{CompanyID: companyID, ActorID: userID, Action: "matching_policy.end", Entity: "ap_matching_policy", EntityID: strconv.FormatInt(id, 10)})
	})
}
