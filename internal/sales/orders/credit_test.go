package orders

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/fx"
)

type fixedRates map[string]string

func (r fixedRates) Resolve(_ context.Context, base, quote string, _ time.Time) (fx.FXQuote, error) {
	if rate, ok := r[base+quote]; ok {
		return fx.FXQuote{Rate: fx.MustDecimal(rate)}, nil
	}
	return fx.FXQuote{}, fx.ErrRateNotFound
}

// TestAnOrderStaysWithinTheCreditLimit: unpaid invoices, other orders and this one count, in the currency of
// the company. Over the limit somebody else with the permission needs a reason, which is recorded.
func TestAnOrderStaysWithinTheCreditLimit(t *testing.T) {
	const maker, boss, editor = 7, 8, 9
	seen := time.Date(2026, 3, 4, 5, 6, 7, 8000, time.UTC)
	money := fx.MustDecimal
	reason := CreditApproval{Allowed: true, Reason: "paid on Monday", Seen: seen}
	for name, c := range map[string]struct {
		limit, invoiced string
		ordered         map[string]fx.Decimal
		currency        string
		user            int64
		approval        CreditApproval
		want            string
		audited         bool
	}{
		"no limit":                      {"0", "999999", nil, "IDR", maker, CreditApproval{}, "", false},
		"exactly the limit":             {"1000", "400", map[string]fx.Decimal{"IDR": money("500")}, "IDR", maker, CreditApproval{}, "", false},
		"over it":                       {"1000", "400.01", map[string]fx.Decimal{"IDR": money("500")}, "IDR", maker, CreditApproval{}, "IDR 1.000,01 > 1.000,00", false},
		"their own money makes room":    {"100", "-500", map[string]fx.Decimal{"IDR": money("500")}, "IDR", maker, CreditApproval{}, "", false},
		"dollars of another order":      {"1500", "0", map[string]fx.Decimal{"USD": money("1")}, "IDR", maker, CreditApproval{}, "IDR 15.100,00 > 1.500,00", false},
		"this order in dollars":         {"1500000", "0", nil, "USD", maker, CreditApproval{}, "", false},
		"no rate":                       {"1500000", "0", nil, "EUR", maker, CreditApproval{}, "rate", false},
		"without the permission":        {"99", "0", nil, "IDR", boss, CreditApproval{Reason: "x"}, "with the permission", false},
		"whoever made it":               {"99", "0", nil, "IDR", maker, reason, "Somebody else has to confirm", false},
		"whoever changed it":            {"99", "0", nil, "IDR", editor, reason, "Somebody else has to confirm", false},
		"another order than they saw":   {"99", "0", nil, "IDR", boss, CreditApproval{Allowed: true, Reason: "x", Seen: seen.Add(time.Second)}, "changed meanwhile", false},
		"they do not say what they saw": {"99", "0", nil, "IDR", boss, CreditApproval{Allowed: true, Reason: "x"}, "changed meanwhile", false},
		"without a reason":              {"99", "0", nil, "IDR", boss, CreditApproval{Allowed: true, Reason: " "}, "Enter the reason", false},
		"somebody else with a reason":   {"99", "0", nil, "IDR", boss, reason, "", true},
		"a reason that was not needed":  {"100", "0", nil, "IDR", boss, reason, "", false},
		"a customer who does not buy":   {"-", "0", nil, "IDR", boss, reason, "customer is not active", false},
	} {
		t.Run(name, func(t *testing.T) {
			repo := newMemoryRepo()
			repo.orders[1] = &SalesOrder{ID: 1, CompanyID: 1, CustomerID: 5, Status: SalesOrderStatusDraft, Currency: c.currency, TotalAmount: 100, CreatedBy: maker, FilledInBy: []int64{editor}, UpdatedAt: seen}
			if repo.inactive = c.limit == "-"; !repo.inactive {
				repo.creditLimit = money(c.limit)
			}
			repo.invoiced, repo.ordered = money(c.invoiced), c.ordered
			svc := NewService(repo, &mockCustomerRepo{}, &mockQuoteRepo{})
			svc.SetRates(fixedRates{"IDRUSD": "15000"})
			_, err := svc.ConfirmWith(context.Background(), 1, 1, c.user, c.approval)
			if c.want != "" {
				require.ErrorContains(t, err, c.want)
				require.Equal(t, SalesOrderStatusDraft, repo.orders[1].Status)
			} else {
				require.NoError(t, err)
				require.Equal(t, SalesOrderStatusConfirmed, repo.orders[1].Status)
				require.Contains(t, repo.calls, "lock:credit")
			}
			require.Equal(t, c.audited, len(repo.audited) == 1)
		})
	}
}
