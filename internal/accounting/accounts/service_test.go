package accounts

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/odyssey-erp/odyssey-erp/internal/accounting/reports"
)

type serviceRepo struct {
	accounts []Account
	balances []reports.AccountBalance
	scope    reports.BalanceScope
	filter   reports.DimensionFilter
	year     int
	month    time.Month
	calls    int
}

func (r *serviceRepo) List(context.Context, int64) ([]Account, error) { return r.accounts, nil }
func (r *serviceRepo) ListBalances(_ context.Context, scope reports.BalanceScope) ([]reports.AccountBalance, error) {
	r.calls++
	r.scope = scope
	return r.balances, nil
}
func (r *serviceRepo) ListBalancesForPeriod(_ context.Context, scope reports.BalanceScope, year int, month time.Month) ([]reports.AccountBalance, error) {
	r.calls++
	r.scope, r.year, r.month = scope, year, month
	return r.balances, nil
}
func (r *serviceRepo) ListBalancesForPeriodAndDimensions(_ context.Context, scope reports.BalanceScope, year int, month time.Month, filter reports.DimensionFilter) ([]reports.AccountBalance, error) {
	r.calls++
	r.scope, r.year, r.month, r.filter = scope, year, month, filter
	return r.balances, nil
}

func TestServiceDelegatesAccountAndBalanceQueries(t *testing.T) {
	repo := &serviceRepo{
		accounts: []Account{{ID: 1, Code: "1000", Name: "Cash", Type: AccountTypeAsset}},
		balances: []reports.AccountBalance{{ID: 1, Code: "1000", Debit: 10}},
	}
	svc := NewService(repo)
	ctx := context.Background()
	scope := reports.BalanceScope{CompanyID: 3, AsOf: time.Date(2026, time.June, 30, 0, 0, 0, 0, time.UTC)}

	accounts, err := svc.List(ctx, 1)
	if err != nil || len(accounts) != 1 {
		t.Fatalf("List() = %#v, %v", accounts, err)
	}
	balances, err := svc.ListBalances(ctx, scope)
	if err != nil || len(balances) != 1 || repo.scope != scope {
		t.Fatalf("ListBalances() = %#v, %v, scope %#v", balances, err, repo.scope)
	}
	_, err = svc.ListBalancesForPeriod(ctx, reports.BalanceScope{CompanyID: 4}, 2026, time.July)
	if err != nil || repo.year != 2026 || repo.month != time.July || repo.scope.CompanyID != 4 {
		t.Fatalf("ListBalancesForPeriod() did not forward period/scope: %v", err)
	}
	filter := reports.DimensionFilter{DepartmentID: 7, CostCenterID: 8}
	_, err = svc.ListBalancesForPeriodAndDimensions(ctx, reports.BalanceScope{CompanyID: 5}, 2026, time.August, filter)
	if err != nil || repo.filter != filter || repo.scope.CompanyID != 5 {
		t.Fatalf("ListBalancesForPeriodAndDimensions() did not forward filter/scope: %v", err)
	}
}

func TestServiceRejectsMissingCompany(t *testing.T) {
	ctx := context.Background()
	for _, company := range []int64{0, -1} {
		repo := &serviceRepo{}
		svc := NewService(repo)
		scope := reports.BalanceScope{CompanyID: company}
		if _, err := svc.ListBalances(ctx, scope); !errors.Is(err, ErrCompanyRequired) {
			t.Errorf("company %d: ListBalances() err = %v, want ErrCompanyRequired", company, err)
		}
		if _, err := svc.ListBalancesForPeriod(ctx, scope, 2026, time.July); !errors.Is(err, ErrCompanyRequired) {
			t.Errorf("company %d: ListBalancesForPeriod() err = %v, want ErrCompanyRequired", company, err)
		}
		if _, err := svc.ListBalancesForPeriodAndDimensions(ctx, scope, 2026, time.July, reports.DimensionFilter{}); !errors.Is(err, ErrCompanyRequired) {
			t.Errorf("company %d: ListBalancesForPeriodAndDimensions() err = %v, want ErrCompanyRequired", company, err)
		}
		if repo.calls != 0 {
			t.Errorf("company %d: repository called %d times, want 0", company, repo.calls)
		}
	}
}
