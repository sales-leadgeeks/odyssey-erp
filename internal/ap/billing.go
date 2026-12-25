package ap

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/procurement"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// What entering and matching an invoice refuses.
var (
	ErrNothingToInvoice  = errors.New("ap: nothing is left to invoice on the order")
	ErrDocumentTaken     = errors.New("ap: supplier document number is taken")
	ErrBilledAmounts     = errors.New("ap: billed quantities, prices and taxes make no sense")
	ErrOwnException      = errors.New("ap: exception of an own invoice")
	ErrExceptionReason   = errors.New("ap: exception resolution needs a reason")
	ErrNotMatched        = errors.New("ap: invoice is not matched")
	ErrDifferencesOpen   = errors.New("ap: differences are not accepted")
	ErrMatchingOutdated  = errors.New("ap: order has moved since the invoice was matched")
	ErrPolicyInput       = errors.New("ap: matching policy is incomplete")
	ErrPolicyNotEditable = errors.New("ap: matching policy cannot be ended")
)

func init() {
	for err, message := range map[error]string{
		ErrNothingToInvoice:       "Tidak ada lagi yang dapat ditagih untuk pesanan ini / Nothing is left to invoice on this order",
		ErrDocumentTaken:          "Nomor faktur pemasok ini sudah dipakai / This invoice number of the supplier was entered before",
		ErrBilledAmounts:          "Jumlah harus lebih dari nol, harga dan pajak tidak boleh negatif / Quantities have to be above zero, prices and taxes not below",
		ErrOwnException:           "Selisih faktur yang Anda buat atau isi diputuskan oleh orang lain / Differences of an invoice that you made or filled in are decided by somebody else",
		ErrExceptionReason:        "Tulis alasannya / Give a reason",
		ErrNotMatched:             "Faktur ini belum dicocokkan / This invoice has not been matched yet",
		ErrDifferencesOpen:        "Selisih faktur ini belum diterima; lihat pencocokannya / The differences of this invoice have not been accepted; see its matching",
		ErrMatchingOutdated:       "Pesanan berubah sejak faktur dicocokkan; cocokkan lagi / The order has changed since this invoice was matched; match it again",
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
		if values[i], err = fx.FromLegacyFloat(v, 6); err != nil {
			return a, err
		}
	}
	a.net = values[0].Mul(values[1]).Mul(hundred.Sub(values[2])).Div(hundred).Round(2)
	a.tax = a.net.Mul(values[3]).Div(hundred).Round(2)
	a.total = a.net.Add(a.tax)
	return a, nil
}

// leftToBill returns the lines of an order with what can be invoiced of them: what has come
// and was not billed, or what was ordered if nothing has come yet. Several lines of one
// product share it in their order.
func leftToBill(lines []procurement.POLine, facts map[int64]OrderFact) []CreateAPInvoiceLineInput {
	zero := fx.MustDecimal("0")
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
		quantity, err := fx.FromLegacyFloat(line.Qty, 4)
		if err != nil {
			continue
		}
		last := !slices.ContainsFunc(lines[i+1:], func(l procurement.POLine) bool { return l.ProductID == line.ProductID })
		if quantity.Cmp(left[line.ProductID]) > 0 || last {
			quantity = left[line.ProductID]
		}
		left[line.ProductID] = left[line.ProductID].Sub(quantity)
		id := line.ID
		description := line.Note
		if description == "" {
			description = fact.Product
		}
		billed = append(billed, CreateAPInvoiceLineInput{POLineID: &id, ProductID: line.ProductID, Description: description, Quantity: quantity.Float64(), UnitPrice: fact.Price.Float64(), TaxPct: fact.TaxPct.Float64()})
	}
	return billed
}

// orderLineOf returns the line of an order that a received product belongs to: the first one
// that is not used up yet, or the last.
func orderLineOf(lines []procurement.POLine, productID int64, used map[int64]float64) (int64, bool) {
	var id int64
	lines = slices.SortedFunc(slices.Values(lines), func(a, b procurement.POLine) int { return cmp.Compare(a.ID, b.ID) })
	for _, line := range lines {
		if line.ProductID != productID {
			continue
		}
		id = line.ID
		if used[line.ID] < line.Qty {
			break
		}
	}
	return id, id != 0
}

// BilledLine is what a supplier billed for a line of a draft.
type BilledLine struct {
	ID                          int64
	Quantity, UnitPrice, TaxPct float64
}

// BilledInvoice is what a supplier billed.
type BilledInvoice struct {
	CompanyID, InvoiceID, UserID int64
	DocumentNumber               string
	DueDate                      time.Time
	Lines                        []BilledLine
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
	for _, line := range in.Lines {
		if line.Quantity <= 0 || line.UnitPrice < 0 || line.TaxPct < 0 || line.TaxPct > 100 {
			return MatchingRun{}, ErrBilledAmounts
		}
		i := slices.IndexFunc(invoice.Lines, func(l APInvoiceLine) bool { return l.ID == line.ID })
		if i < 0 {
			return MatchingRun{}, ErrInvoiceNotFound
		}
		a, err := lineAmounts(line.Quantity, line.UnitPrice, invoice.Lines[i].DiscountPct, line.TaxPct)
		if err != nil {
			return MatchingRun{}, ErrBilledAmounts
		}
		values[line.ID] = a
		sum = amounts{sum.net.Add(a.net), sum.tax.Add(a.tax), sum.total.Add(a.total)}
	}
	if len(values) != len(invoice.Lines) {
		return MatchingRun{}, ErrBilledAmounts
	}
	in.DocumentNumber = strings.TrimSpace(in.DocumentNumber)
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
	invoice, err := s.ownInvoice(ctx, companyID, invoiceID)
	if err != nil {
		return MatchingRun{}, err
	}
	if invoice.Status != APStatusDraft {
		return MatchingRun{}, ErrInvalidStatus
	}
	run, err := NewMatchingService(s.repo).RunMatch(ctx, invoiceID, userID)
	if err != nil || run.Status != MatchException {
		return run, err
	}
	return run, NewExceptionService(s.repo).differs(ctx, run)
}

// MatchedLine is a line of an invoice with what the last run found.
type MatchedLine struct {
	APInvoiceLine
	Result *MatchingRunLine
}

// MatchingView is an invoice with its last run and what was decided about it.
type MatchingView struct {
	Invoice    APInvoiceWithDetails
	Lines      []MatchedLine
	Run        *MatchingRun
	Exceptions []APException
	Accepted   bool // the differences
	Moved      bool // the order has, since the run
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
		if view.Accepted, err = s.repo.RunIsAccepted(ctx, view.Run.ID); err != nil {
			return view, err
		}
		if invoice.Status == APStatusDraft {
			if view.Moved, err = s.repo.OrderMovedSince(ctx, view.Run.ID); err != nil {
				return view, err
			}
		}
	}
	for _, line := range invoice.Lines {
		view.Lines = append(view.Lines, MatchedLine{APInvoiceLine: line, Result: results[line.ID]})
	}
	view.Exceptions, err = NewExceptionService(s.repo).ListExceptionsForCompany(ctx, companyID, "", 0, invoiceID, 20, 0)
	return view, err
}

// postable says whether the last run of an invoice allows posting it.
func (s *Service) postable(ctx context.Context, invoiceID int64) (*MatchingRun, error) {
	run, err := s.repo.GetLatestMatchingRun(ctx, invoiceID)
	if err != nil {
		return nil, fmt.Errorf("failed to check matching status: %w", err)
	}
	if run == nil {
		return nil, ErrNotMatched
	}
	if run.Status == MatchExact || run.Status == MatchTolerated {
		return run, nil
	}
	accepted, err := s.repo.RunIsAccepted(ctx, run.ID)
	if err != nil {
		return nil, err
	}
	if !accepted {
		return nil, fmt.Errorf("%w: matching status is %s", ErrDifferencesOpen, run.Status)
	}
	return run, nil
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

// Counts reports whether a policy counts on a day.
func (p MatchingPolicy) Counts(day time.Time) bool {
	return !p.EffectiveFrom.After(day) && (p.EffectiveTo == nil || !p.EffectiveTo.AddDate(0, 0, 1).Before(day))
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

// EndMatchingPolicy lets a policy of the company count for the last time on a day.
func (s *Service) EndMatchingPolicy(ctx context.Context, companyID, userID, id int64, lastDay time.Time) error {
	return s.repo.WithTx(ctx, func(ctx context.Context, tx TxRepository) error {
		ended, err := tx.EndMatchingPolicy(ctx, companyID, id, lastDay)
		if err != nil {
			return err
		}
		if !ended {
			return ErrPolicyNotEditable
		}
		return s.auditTx(ctx, tx, shared.AuditLog{CompanyID: companyID, ActorID: userID, Action: "matching_policy.end", Entity: "ap_matching_policy", EntityID: strconv.FormatInt(id, 10), Meta: map[string]any{"last_day": lastDay.Format(time.DateOnly)}})
	})
}
