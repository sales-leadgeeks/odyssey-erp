package periods

import (
	"context"
	"time"
)

type Service struct {
	repo Repository
}

func NewService(repo Repository) *Service {
	return &Service{repo: repo}
}

func (s *Service) FindOpenPeriodByDate(ctx context.Context, companyID int64, date time.Time) (Period, error) {
	return s.repo.FindOpenPeriodByDate(ctx, companyID, date)
}
