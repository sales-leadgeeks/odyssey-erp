package accounts

import (
	"context"
	"errors"
	"time"

	"github.com/odyssey-erp/odyssey-erp/internal/accounting/reports"
)

// ErrCompanyRequired is returned by the balance queries when the scope has no
// positive company id; the repository is not called.
var ErrCompanyRequired = errors.New("accounts: active company required for balances")

type Service struct {
	repo Repository
}

func NewService(repo Repository) *Service {
	return &Service{repo: repo}
}

func (s *Service) List(ctx context.Context, companyID int64) ([]Account, error) {
	return s.repo.List(ctx, companyID)
}

// ListBalances returns cumulative posted activity per account visible to the
// scope's company, up to scope.AsOf when it is set.
func (s *Service) ListBalances(ctx context.Context, scope reports.BalanceScope) ([]reports.AccountBalance, error) {
	if scope.CompanyID <= 0 {
		return nil, ErrCompanyRequired
	}
	return s.repo.ListBalances(ctx, scope)
}

// ListBalancesForPeriod returns posted journal activity for one calendar month.
func (s *Service) ListBalancesForPeriod(ctx context.Context, scope reports.BalanceScope, year int, month time.Month) ([]reports.AccountBalance, error) {
	if scope.CompanyID <= 0 {
		return nil, ErrCompanyRequired
	}
	return s.repo.ListBalancesForPeriod(ctx, scope, year, month)
}

func (s *Service) ListBalancesForPeriodAndDimensions(ctx context.Context, scope reports.BalanceScope, year int, month time.Month, filter reports.DimensionFilter) ([]reports.AccountBalance, error) {
	if scope.CompanyID <= 0 {
		return nil, ErrCompanyRequired
	}
	return s.repo.ListBalancesForPeriodAndDimensions(ctx, scope, year, month, filter)
}
