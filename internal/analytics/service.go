package analytics

import (
	"context"
	"strconv"
)

// Repository exposes analytics operations in domain terms. SQLC types and
// PostgreSQL encodings are translated by the concrete repository adapter.
type Repository interface {
	KpiSummary(ctx context.Context, filter KPIFilter) (KPISummary, error)
	MonthlyPL(ctx context.Context, filter TrendFilter) ([]MonthlyPLRow, error)
	MonthlyCashflow(ctx context.Context, filter TrendFilter) ([]MonthlyCashflowRow, error)
	AgingAR(ctx context.Context, filter AgingFilter) ([]AgingRow, error)
	AgingAP(ctx context.Context, filter AgingFilter) ([]AgingRow, error)
}

// Service coordinates analytics query execution with the cache layer.
type Service struct {
	repo  Repository
	cache *Cache
}

// NewService wires a Repository with a Cache helper.
func NewService(repo Repository, cache *Cache) *Service {
	return &Service{repo: repo, cache: cache}
}

func branchToken(branchID *int64) string {
	if branchID == nil {
		return "-"
	}
	return formatInt(*branchID)
}

func formatInt(v int64) string {
	return strconv.FormatInt(v, 10)
}
