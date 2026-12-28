package orders

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"golang.org/x/text/language"
	"golang.org/x/text/message"

	"github.com/odyssey-erp/odyssey-erp/internal/aging"
	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/sales/customers"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
)

// ErrCreditLimit refuses to confirm an order with which a customer would owe more than they may.
var ErrCreditLimit = errors.New("the order exceeds the credit limit of the customer")

// ErrOrderChanged refuses to confirm another order than the one that was seen.
var ErrOrderChanged = errors.New("the order was changed meanwhile")

func init() {
	shared.RegisterUserSafeMessage(ErrOrderChanged, "Pesanan ini diubah sementara itu. Periksa lagi, lalu konfirmasi / This order was changed meanwhile. Check it again, then confirm")
}

// CreditTerms is what a customer may owe and owes, as it is stored.
type CreditTerms struct {
	Active   bool
	Limit    fx.Decimal // zero is no limit
	Currency string     // of the company, in which the limit and Invoiced are
	Invoiced fx.Decimal // open invoices less money that settles none yet, of which advances are a part
	Ordered  map[string]fx.Decimal
}

// Credit is what a customer may owe and will owe with an order, in the currency of the company.
type Credit struct {
	Currency                               string
	Limit, Invoiced, Ordered, Order, Total fx.Decimal
}

// Over says whether the order exceeds the limit.
func (c Credit) Over() bool { return c.Total.Cmp(c.Limit) > 0 }

// CreditApproval lets an order go over the limit.
type CreditApproval struct {
	Allowed bool // the user has the permission for it
	Reason  string
	Seen    time.Time // when the order that they saw was last changed; without it only the limit counts
}

// Rates converts what is ordered in other currencies.
type Rates interface {
	Resolve(ctx context.Context, base, quote string, date time.Time) (fx.FXQuote, error)
}

// SetRates gives the service the exchange rates of the installation.
func (s *Service) SetRates(rates Rates) { s.rates = rates }

// Credit returns what the customer of an order may owe and will owe with it; nil if they have no limit.
func (s *Service) Credit(ctx context.Context, order *SalesOrder) (*Credit, error) {
	terms, err := s.repo.CreditTerms(ctx, order.CompanyID, order.CustomerID, order.ID, shared.BusinessToday())
	if err != nil {
		return nil, err
	}
	return s.credit(ctx, terms, order, map[string]fx.Decimal{})
}

// credit adds the amounts up. Rates that it had to look up are kept, so that a transaction needs no other
// connection.
func (s *Service) credit(ctx context.Context, terms CreditTerms, order *SalesOrder, known map[string]fx.Decimal) (*Credit, error) {
	if terms.Limit.Cmp(fx.MustDecimal("0")) <= 0 {
		return nil, nil
	}
	in := func(currency string, amount fx.Decimal) (fx.Decimal, error) {
		rate, ok := known[currency]
		if !ok {
			quote := fx.FXQuote{Rate: fx.MustDecimal("1")}
			if !strings.EqualFold(currency, terms.Currency) {
				if s.rates == nil {
					return fx.Decimal{}, fx.ErrRateNotFound
				}
				var err error
				if quote, err = s.rates.Resolve(ctx, terms.Currency, currency, shared.BusinessToday()); err != nil {
					return fx.Decimal{}, fmt.Errorf("rate of %s for the credit limit: %w", currency, err)
				}
			}
			rate = quote.Rate
			known[currency] = rate
		}
		return amount.Mul(rate).Round(2), nil
	}
	total, err := fx.FromLegacyFloat(order.TotalAmount, 2)
	if err != nil {
		return nil, err
	}
	c := &Credit{Currency: terms.Currency, Limit: terms.Limit, Invoiced: terms.Invoiced, Ordered: fx.MustDecimal("0")}
	for currency, amount := range terms.Ordered {
		converted, err := in(currency, amount)
		if err != nil {
			return nil, err
		}
		c.Ordered = c.Ordered.Add(converted)
	}
	if c.Order, err = in(order.Currency, total); err != nil {
		return nil, err
	}
	c.Total = c.Invoiced.Add(c.Ordered).Add(c.Order)
	return c, nil
}

// Confirm confirms a draft of a customer who still buys and stays within their credit limit.
func (s *Service) Confirm(ctx context.Context, companyID, id int64, userID int64) (*SalesOrder, error) {
	return s.ConfirmWith(ctx, companyID, id, userID, CreditApproval{})
}

// ConfirmWith is Confirm for an order that may go over the credit limit: with a reason, by somebody who
// has the permission and did not make the order.
func (s *Service) ConfirmWith(ctx context.Context, companyID, id, userID int64, approval CreditApproval) (*SalesOrder, error) {
	order, err := s.orderForCompany(ctx, companyID, id)
	if err != nil {
		return nil, fmt.Errorf("get order: %w", err)
	}
	if order.Status != SalesOrderStatusDraft {
		return nil, fmt.Errorf("%w: can only confirm DRAFT orders", ErrInvalidStatus)
	}
	today := shared.BusinessToday()
	terms, err := s.repo.CreditTerms(ctx, companyID, order.CustomerID, id, today)
	if err != nil {
		return nil, err
	}
	rates := map[string]fx.Decimal{}
	if _, err := s.credit(ctx, terms, order, rates); err != nil {
		return nil, err
	}
	err = s.repo.WithTxIsolation(ctx, pgx.ReadCommitted, func(ctx context.Context, repo Repository) error {
		if err := repo.LockCredit(ctx, companyID, order.CustomerID, id); err != nil {
			return err
		}
		terms, err := repo.CreditTerms(ctx, companyID, order.CustomerID, id, today)
		if err != nil {
			return err
		}
		if !terms.Active {
			return customers.ErrInactive
		}
		// Somebody may have edited the draft meanwhile. Now nobody can.
		order, err := repo.Get(ctx, companyID, id)
		if err != nil {
			return err
		}
		if !approval.Seen.IsZero() && !approval.Seen.Equal(order.UpdatedAt) {
			return ErrOrderChanged
		}
		credit, err := s.credit(ctx, terms, order, rates)
		if err != nil {
			return err
		}
		if credit != nil && credit.Over() {
			if err := approval.lets(order, userID, credit); err != nil {
				return err
			}
			if err := repo.Audit(ctx, shared.AuditLog{CompanyID: companyID, ActorID: userID, Action: "sales_order.credit_limit_exceeded", Entity: "sales_order", EntityID: fmt.Sprint(id),
				Meta: map[string]any{"reason": strings.TrimSpace(approval.Reason), "currency": credit.Currency, "limit": fmt.Sprintf("%.2f", credit.Limit.Float64()), "total": fmt.Sprintf("%.2f", credit.Total.Float64()), "customer_id": order.CustomerID}}); err != nil {
				return err
			}
		}
		return repo.UpdateStatus(ctx, companyID, id, []SalesOrderStatus{SalesOrderStatusDraft}, SalesOrderStatusConfirmed, userID, nil)
	})
	if err != nil {
		return nil, fmt.Errorf("confirm order: %w", err)
	}
	return s.orderForCompany(ctx, companyID, id)
}

// lets says why an order cannot go over the limit, or nil.
func (a CreditApproval) lets(order *SalesOrder, userID int64, c *Credit) error {
	refuse := func(indonesian, english string) error {
		amounts := message.NewPrinter(language.Indonesian).Sprintf("%s %.2f > %.2f", c.Currency, c.Total.Float64(), c.Limit.Float64())
		return fmt.Errorf("%w: %w", ErrCreditLimit, shared.NewValidationError("", "Melebihi batas kredit pelanggan ("+amounts+"). "+indonesian+" / Over the credit limit of the customer ("+amounts+"). "+english))
	}
	switch {
	case !a.Allowed:
		return refuse("Orang yang berwenang harus mengonfirmasinya", "Somebody with the permission for it has to confirm")
	case order.filledInBy(userID):
		return refuse("Orang lain harus mengonfirmasi pesanan yang Anda isi", "Somebody else has to confirm an order that you filled in")
	case strings.TrimSpace(a.Reason) == "":
		return refuse("Isi alasannya", "Enter the reason")
	case len(a.Reason) > 500:
		return refuse("Alasannya terlalu panjang", "The reason is too long")
	case a.Seen.IsZero():
		return ErrOrderChanged // nobody knows which order they agreed to
	}
	return nil
}

// filledInBy says whether somebody has made or changed the order.
func (o *SalesOrder) filledInBy(userID int64) bool {
	return o.CreatedBy == userID || slices.Contains(o.FilledInBy, userID)
}

// ---- repository

func (r *repository) LockCredit(ctx context.Context, companyID, customerID, orderID int64) error {
	if err := r.queries.LockCustomerCredit(ctx, sqlc.LockCustomerCreditParams{CustomerID: customerID, CompanyID: companyID}); err != nil {
		return err
	}
	return r.queries.LockSalesOrder(ctx, sqlc.LockSalesOrderParams{ID: orderID, CompanyID: companyID})
}

func (r *repository) CreditTerms(ctx context.Context, companyID, customerID, exceptOrder int64, day time.Time) (CreditTerms, error) {
	row, err := r.queries.CustomerCreditTerms(ctx, sqlc.CustomerCreditTermsParams{CustomerID: customerID, CompanyID: companyID})
	if errors.Is(err, pgx.ErrNoRows) {
		return CreditTerms{}, customers.ErrNotFound
	}
	if err != nil {
		return CreditTerms{}, err
	}
	terms := CreditTerms{Active: row.IsActive, Currency: row.Currency, Ordered: map[string]fx.Decimal{}}
	if terms.Limit, err = fx.ParseDecimal(row.CreditLimit); err != nil || terms.Limit.IsZero() {
		return terms, err
	}
	// An invoice that is posted or voided meanwhile moves an amount from one sum to the other. Orders are
	// read before and after invoices, so that it is in one of them at least.
	invoicesRead := false
	for {
		ordered, err := r.queries.OrdersNotInvoiced(ctx, sqlc.OrdersNotInvoicedParams{CompanyID: companyID, CustomerID: customerID, ExceptOrder: exceptOrder})
		if err != nil {
			return terms, fmt.Errorf("open orders of the customer: %w", err)
		}
		for _, o := range ordered {
			amount, err := fx.ParseDecimal(o.Amount)
			if err != nil {
				return terms, err
			}
			if amount.Cmp(terms.Ordered[o.Currency]) > 0 {
				terms.Ordered[o.Currency] = amount
			}
		}
		if invoicesRead {
			break
		}
		open, err := aging.OfCustomer(ctx, r.db, companyID, customerID, day)
		if err != nil {
			return terms, fmt.Errorf("open invoices of the customer: %w", err)
		}
		if terms.Invoiced, err = fx.FromLegacyFloat(open.Total()-open.Advances-open.AdvancesVAT, 2); err != nil {
			return terms, err
		}
		invoicesRead = true
	}
	return terms, nil
}

func (r *repository) Audit(ctx context.Context, log shared.AuditLog) error {
	return shared.RecordAudit(ctx, r.db, log)
}
