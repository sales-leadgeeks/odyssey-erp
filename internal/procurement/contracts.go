package procurement

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/units"
)

// Contracts knows what was agreed with suppliers (package sourcing). Without it, as in v0.10-core, orders are compared
// with nothing.
type Contracts interface {
	// Submitting gets ready for the transaction that submits an order: it looks up the exchange rates, which would need
	// another connection there. What it returns is called on that transaction, and notes under which contracts the order
	// is made and how it differs from them, or refuses it.
	Submitting(ctx context.Context, companyID, orderID, actorID int64) (func(ctx context.Context, tx pgx.Tx) error, error)
	// About is what the page of an order shows.
	About(ctx context.Context, companyID, orderID int64) (OrderContracts, error)
	// Terms finds what counts today for products in these quantities, each at its place; nil where there is no contract.
	Terms(ctx context.Context, companyID, supplierID int64, currency string, products []int64, quantities []string) ([]*Term, error)
}

// SetContracts lets orders take their prices from contracts, and be compared with them.
func (s *Service) SetContracts(contracts Contracts) { s.contracts = contracts }

// Term is what a contract says about a product.
type Term struct {
	LineID, ContractID int64
	Number, Supplier   string
	Currency, Price    string
	Tolerance, From    string // per cent that an order may be dearer; the smallest quantity
	Days               int
	Own                bool // with the supplier that was asked about
	Applies            bool // and not only from a larger quantity on
}

// PriceFor is what one of a unit costs under the contract, which is about the base unit.
func (t Term) PriceFor(unit units.Unit) string {
	price, err := fx.ParseDecimal(t.Price)
	if err != nil || unit.Base() {
		return t.Price
	}
	return unit.PriceFrom(units.Unit{}, price, 4).String()
}

// OrderContracts is what contracts say about an order.
type OrderContracts struct {
	Stops       bool // the company lets no order be submitted that differs
	Lines       map[int64]Term
	Differences []OrderDifference
	Waiting     bool    // somebody has to accept a difference
	Wrote       []int64 // who may not do that: they have written or submitted the order
	// The request for quotation that the order comes from, and whether it still is what was awarded.
	RequestID     int64
	Request       string
	OtherSupplier bool   // than the one that was chosen
	Changed       string // the products whose price is another, or that were not chosen
}

// OrderDifference is a line that is dearer than a contract, or not bought where the contract says.
type OrderDifference struct {
	Product, Reason string
	ContractID      int64
	Contract        string
	Accepted        bool
	AcceptedBy      string
	AcceptedAt      time.Time
	Note            string
}

// atContractTerms gives lines without a price that of the contract with the supplier, and an order without a day the one
// by which the contract promises the goods.
func (h *Handler) atContractTerms(ctx context.Context, input *CreatePOInput, blank []bool) error {
	if h.service == nil || h.service.contracts == nil || input.SupplierID == 0 {
		return nil
	}
	products, quantities := make([]int64, len(input.Lines)), make([]string, len(input.Lines))
	for i, line := range input.Lines {
		total := fx.MustDecimal("0")
		for _, other := range input.Lines {
			if other.ProductID == line.ProductID {
				total = total.Add(fx.Exact(other.Qty))
			}
		}
		products[i], quantities[i] = line.ProductID, total.Round(4).String()
	}
	terms, err := h.service.contracts.Terms(ctx, input.CompanyID, input.SupplierID, input.Currency, products, quantities)
	if err != nil {
		return err
	}
	days := -1
	for i, term := range terms {
		if term == nil || !term.Own || !term.Applies {
			continue
		}
		if days < 0 { // the contract makes this order
			if err := h.service.MayOrderFrom(ctx, nil, input.CompanyID, input.SupplierID); err != nil {
				return err
			}
		}
		days = max(days, term.Days)
		if blank[i] && term.Currency == input.Currency {
			line := &input.Lines[i]
			if line.Price, err = shared.ParseAmount(term.Price); err != nil {
				return err
			}
			if !line.Written.Base() {
				if line.Written.Price, err = shared.ParseAmount(term.PriceFor(line.Written.Unit)); err != nil {
					return err
				}
				line.Price = units.Unit{}.PriceFrom(line.Written.Unit, fx.Exact(line.Written.Price), 4).Float64()
			}
		}
	}
	if days >= 0 && input.ExpectedDate.IsZero() {
		input.ExpectedDate = shared.BusinessToday().AddDate(0, 0, days)
	}
	return nil
}

// aboutContracts is for the page of an order, which is shown without them if they cannot be read.
func (h *Handler) aboutContracts(ctx context.Context, companyID, orderID int64) OrderContracts {
	if h.service.contracts == nil {
		return OrderContracts{}
	}
	about, err := h.service.contracts.About(ctx, companyID, orderID)
	if err != nil {
		h.logger.Error("contracts of an order", slog.Any("error", err), slog.Int64("order", orderID))
	}
	return about
}

// ErrNoOrder is what Contracts answers about an order that the company does not have.
var ErrNoOrder = errors.New("procurement: the company has no such order")

func blank(text string) bool { return strings.TrimSpace(text) == "" }
