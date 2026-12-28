package sourcing

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/approvals"
	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/procurement"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
	"github.com/odyssey-erp/odyssey-erp/internal/units"
)

// What a company does with orders that differ from its contracts.
const (
	RuleOff  = "OFF"  // nothing
	RuleWarn = "WARN" // somebody accepts the difference before the order is approved
	RuleStop = "STOP" // such an order cannot be submitted

	dearer    = "PRICE_VARIANCE"
	elsewhere = "NO_CONTRACT"
)

var _ procurement.Contracts = (*Service)(nil)

// Terms implements procurement.Contracts.
func (s *Service) Terms(ctx context.Context, companyID, supplierID int64, currency string, products []int64, quantities []string) ([]*procurement.Term, error) {
	return terms(ctx, s.q, companyID, supplierID, currency, products, quantities)
}

func terms(ctx context.Context, q *sqlc.Queries, companyID, supplierID int64, currency string, products []int64, quantities []string) ([]*procurement.Term, error) {
	found := make([]*procurement.Term, len(products))
	rows, err := q.ContractTerms(ctx, sqlc.ContractTermsParams{CompanyID: companyID, SupplierID: supplierID, Currency: currency, Products: products, Quantities: quantities, Day: date(shared.BusinessToday())})
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		found[row.Place-1] = &procurement.Term{LineID: row.LineID, ContractID: row.ContractID, Number: row.Number, Supplier: row.Supplier, Currency: row.Currency, Price: row.Price, Tolerance: row.Tolerance,
			From: row.FromQuantity, Days: int(row.Days), Own: row.SupplierID == supplierID, Applies: row.Applies}
	}
	return found, nil
}

// difference is a line of an order that does not keep to a contract.
type difference struct {
	line       sqlc.OrderToCompareRow
	term       procurement.Term
	kind       string
	percentage string // empty where it cannot be said
	reason     string
}

// compare finds the contracts of the lines of an order, and how the order differs from them.
func compare(ctx context.Context, q *sqlc.Queries, rateOf rateFinder, companyID, orderID int64) (lines []sqlc.OrderToCompareRow, under map[int64]procurement.Term, differences []difference, err error) {
	if lines, err = q.OrderToCompare(ctx, sqlc.OrderToCompareParams{ID: orderID, CompanyID: companyID}); err != nil || len(lines) == 0 {
		return nil, nil, nil, err
	}
	products, quantities := make([]int64, len(lines)), make([]string, len(lines))
	for i, line := range lines {
		products[i], quantities[i] = line.ProductID, line.Quantity
	}
	found, err := terms(ctx, q, companyID, lines[0].SupplierID, lines[0].Currency, products, quantities)
	if err != nil {
		return nil, nil, nil, err
	}
	base, err := q.CompanyCurrency(ctx, companyID)
	if err != nil {
		return nil, nil, nil, err
	}
	under = map[int64]procurement.Term{}
	for i, term := range found {
		if term == nil || !term.Applies {
			continue
		}
		line := lines[i]
		if !term.Own {
			differences = append(differences, difference{line: line, term: *term, kind: elsewhere,
				reason: fmt.Sprintf("%s: kontrak %s dengan %s menyebut produk ini / %s: contract %s with %s names this product", line.Sku, term.Number, plain(term.Supplier), line.Sku, term.Number, plain(term.Supplier))})
			continue
		}
		under[line.ID] = *term
		unit := units.Unit{ID: line.UnitID, Name: line.Unit, Num: line.Num, Den: line.Den} // the contract is about the base unit
		each := term.PriceFor(unit)
		paid, agreed := decimal(line.Price), decimal(each)
		if term.Currency != line.Currency { // both in that of the company, at the rate of today
			rate, err := rateOf(ctx, base, line.Currency)
			rate2, err2 := rateOf(ctx, base, term.Currency)
			if err := errors.Join(err, err2); err != nil {
				return nil, nil, nil, fmt.Errorf("compare an order in %s with a contract in %s: %w", line.Currency, term.Currency, err)
			}
			paid, agreed = paid.Mul(rate), agreed.Mul(rate2)
		}
		hundred := fx.MustDecimal("100")
		if paid.Cmp(agreed.Mul(hundred.Add(decimal(term.Tolerance))).Div(hundred)) <= 0 {
			continue
		}
		one := difference{line: line, term: *term, kind: dearer}
		indonesian, english, per := "lebih mahal dari", "dearer than", ""
		if !unit.Base() {
			per = "/" + unit.Name
		}
		if !agreed.IsZero() {
			if more := paid.Sub(agreed).Mul(hundred).Div(agreed).Round(2); more.Cmp(fx.MustDecimal("99999.99")) <= 0 {
				one.percentage = short(more.String())
				indonesian, english = one.percentage+"% lebih mahal dari", one.percentage+"% dearer than"
			}
		}
		one.reason = fmt.Sprintf("%s: %s %s %s kontrak %s (%s %s) / %s: %s %s is %s contract %s (%s %s)", line.Sku, line.Currency, short(line.Price)+per, indonesian, term.Number, term.Currency, short(each)+per,
			line.Sku, line.Currency, short(line.Price)+per, english, term.Number, term.Currency, short(each)+per)
		differences = append(differences, one)
	}
	return lines, under, differences, nil
}

// plain keeps a name from looking like the mark between two languages.
func plain(name string) string { return strings.ReplaceAll(name, " / ", "/") }

// short leaves out zeros that say nothing.
func short(number string) string {
	if strings.Contains(number, ".") {
		number = strings.TrimSuffix(strings.TrimRight(number, "0"), ".")
	}
	return number
}

// Rule is what the company does with orders that differ from its contracts.
func (s *Service) Rule(ctx context.Context, companyID int64) (string, error) {
	return ruleOf(ctx, s.q, companyID)
}

func ruleOf(ctx context.Context, q *sqlc.Queries, companyID int64) (string, error) {
	settings, err := settingsOf(ctx, q, companyID)
	return settings.ContractRule, err
}

// Submitting implements procurement.Contracts.
func (s *Service) Submitting(ctx context.Context, companyID, orderID, actorID int64) (func(ctx context.Context, tx pgx.Tx) error, error) {
	find, known := s.remembering()
	if _, _, _, err := compare(ctx, s.q, find, companyID, orderID); err != nil && !errors.Is(err, fx.ErrRateNotFound) {
		return nil, err
	}
	return func(ctx context.Context, tx pgx.Tx) error {
		return submitted(ctx, tx, known, companyID, orderID, actorID)
	}, nil
}

func submitted(ctx context.Context, tx pgx.Tx, rateOf rateFinder, companyID, orderID, actorID int64) error {
	q := sqlc.New(tx)
	rule, err := ruleOf(ctx, q, companyID)
	if err != nil {
		return err
	}
	_, under, differences, err := compare(ctx, q, rateOf, companyID, orderID)
	if err != nil {
		if rule == RuleOff && errors.Is(err, fx.ErrRateNotFound) {
			return nil
		}
		return err
	}
	for line, term := range under {
		if err := q.OrderUnderContract(ctx, sqlc.OrderUnderContractParams{ID: line, CompanyID: companyID, ContractLineID: term.LineID}); err != nil {
			return err
		}
	}
	if rule == RuleOff || len(differences) == 0 {
		return nil
	}
	if rule == RuleStop {
		indonesian, english, _ := strings.Cut(differences[0].reason, " / ")
		return refuse("Perusahaan ini tidak mengizinkan pesanan yang berbeda dari kontrak. " + indonesian + " / This company allows no order that differs from a contract. " + english)
	}
	for _, d := range differences {
		if err := q.AddOrderDifference(ctx, sqlc.AddOrderDifferenceParams{CompanyID: companyID, OrderID: orderID, LineID: d.line.ID, ContractID: d.term.ContractID, Kind: d.kind, Percentage: d.percentage, Reason: d.reason, ActorID: actorID}); err != nil {
			return err
		}
	}
	return nil
}

// About implements procurement.Contracts. A draft is compared now, and any other order was when it was submitted.
func (s *Service) About(ctx context.Context, companyID, orderID int64) (procurement.OrderContracts, error) {
	about := procurement.OrderContracts{Lines: map[int64]procurement.Term{}}
	rule, err := s.Rule(ctx, companyID)
	if err != nil {
		return about, err
	}
	lines, under, differences, err := compare(ctx, s.q, s.today, companyID, orderID)
	if err != nil && !errors.Is(err, fx.ErrRateNotFound) {
		return about, err
	}
	if len(lines) == 0 && err == nil {
		return about, procurement.ErrNoOrder
	}
	about.Stops = rule == RuleStop
	if origin, err := s.q.RequestOfOrder(ctx, sqlc.RequestOfOrderParams{OrderID: orderID, CompanyID: companyID}); err == nil {
		about.RequestID, about.Request, about.OtherSupplier, about.Changed = origin.ID, origin.Number, origin.OtherSupplier, origin.Changed
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return about, err
	}
	draft := len(lines) > 0 && lines[0].Status == string(procurement.POStatusDraft)
	if len(lines) > 0 {
		about.Wrote = lines[0].WrittenBy
	}
	if draft {
		about.Lines = under
		for _, d := range differences {
			if rule != RuleOff {
				about.Differences = append(about.Differences, procurement.OrderDifference{Product: d.line.Name, Reason: d.reason, ContractID: d.term.ContractID, Contract: d.term.Number})
			}
		}
		return about, nil
	}
	rows, err := s.q.ContractLinesOfOrder(ctx, sqlc.ContractLinesOfOrderParams{OrderID: orderID, CompanyID: companyID})
	if err != nil {
		return about, err
	}
	for _, row := range rows {
		about.Lines[row.OrderLineID] = procurement.Term{ContractID: row.ContractID, Number: row.Number, Currency: row.Currency, Price: row.Price, Days: int(row.Days), Own: true, Applies: true}
	}
	noted, err := s.q.OrderDifferences(ctx, sqlc.OrderDifferencesParams{OrderID: orderID, CompanyID: companyID})
	if err != nil {
		return about, err
	}
	for _, row := range noted {
		accepted := row.Status == "APPROVED"
		about.Differences = append(about.Differences, procurement.OrderDifference{Product: row.Name, Reason: row.Reason, ContractID: row.ContractID, Contract: row.Contract, Accepted: accepted, AcceptedBy: row.AcceptedBy, AcceptedAt: row.ApprovedAt.Time, Note: row.Note})
		about.Waiting = about.Waiting || !accepted && rule != RuleOff
		about.Wrote = append(about.Wrote, row.RaisedBy)
	}
	return about, nil
}

// ErrNotAccepted refuses to approve an order whose difference from a contract nobody has accepted.
var ErrNotAccepted = errors.New("sourcing: difference from a contract not accepted")

func init() {
	shared.RegisterUserSafeMessage(ErrNotAccepted, "Pesanan ini berbeda dari kontrak; seseorang yang berhak harus menerima selisihnya dulu, di halaman pesanan / This order differs from a contract; somebody with the right has to accept the difference first, on the page of the order")
}

// MayApprove refuses to approve an order from a supplier that quality has blocked, and as long as nobody has accepted how it
// differs from the contracts. It is asked on the transaction of the decision.
func (s *Service) MayApprove(ctx context.Context, tx pgx.Tx, request approvals.Request) error {
	if request.CompanyID == nil {
		return nil // an order of an earlier release, which has no contracts
	}
	q := sqlc.New(tx)
	supplier, err := q.SupplierOfOrder(ctx, sqlc.SupplierOfOrderParams{ID: request.DocumentID, CompanyID: *request.CompanyID})
	if err != nil {
		return err
	}
	if s.orders != nil {
		if err := s.orders.MayOrderFrom(ctx, tx, *request.CompanyID, supplier); err != nil {
			return err
		}
	}
	rule, err := ruleOf(ctx, q, *request.CompanyID)
	if err != nil || rule == RuleOff {
		return err
	}
	noted, err := q.OrderDifferences(ctx, sqlc.OrderDifferencesParams{OrderID: request.DocumentID, CompanyID: *request.CompanyID})
	if err != nil {
		return err
	}
	if slices.ContainsFunc(noted, func(row sqlc.OrderDifferencesRow) bool { return row.Status != "APPROVED" }) {
		return ErrNotAccepted
	}
	return nil
}

// AcceptDifferences accepts how an order that waits for its approval differs from the contracts. Whoever has written into
// the order or submitted it does not.
func (s *Service) AcceptDifferences(ctx context.Context, by Actor, orderID int64, reason string) error {
	reason, err := reasonOf(reason)
	if err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := sqlc.New(tx)
		order, err := q.LockOrderToAccept(ctx, sqlc.LockOrderToAcceptParams{ID: orderID, CompanyID: by.CompanyID})
		if err != nil {
			return noRow(err)
		}
		if order.Status != string(procurement.POStatusApproval) {
			return ErrMovedOn
		}
		noted, err := q.OrderDifferences(ctx, sqlc.OrderDifferencesParams{OrderID: orderID, CompanyID: by.CompanyID})
		if err != nil {
			return err
		}
		if slices.Contains(order.WrittenBy, by.UserID) || slices.ContainsFunc(noted, func(row sqlc.OrderDifferencesRow) bool { return row.RaisedBy == by.UserID }) {
			return ErrOwnWork
		}
		accepted, err := q.AcceptOrderDifferences(ctx, sqlc.AcceptOrderDifferencesParams{OrderID: orderID, CompanyID: by.CompanyID, ActorID: by.UserID, Reason: reason})
		if err != nil {
			return err
		}
		if accepted == 0 {
			return ErrMovedOn
		}
		return audit(ctx, tx, by, "accept_difference", "purchase_order", orderID, map[string]any{"number": order.Number, "reason": reason, "lines": accepted})
	})
}
