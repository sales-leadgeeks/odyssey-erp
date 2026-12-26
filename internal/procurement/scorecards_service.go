package procurement

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"
)

// ScorecardService handles scorecard calculation and publication
type ScorecardService struct {
	repo *ContractRepository
}

// NewScorecardService creates a new scorecard service
func NewScorecardService(db *pgxpool.Pool) *ScorecardService {
	return &ScorecardService{
		repo: NewContractRepository(db),
	}
}

// CreateDraftScorecard creates a new draft scorecard for a supplier in a period
func (s *ScorecardService) CreateDraftScorecard(ctx context.Context, input CreateScorecardInput) (*SupplierScorecard, error) {
	scorecardID, err := s.repo.CreateScorecard(ctx, input)
	if err != nil {
		return nil, err
	}

	return s.repo.GetScorecard(ctx, input.CompanyID, scorecardID)
}

// PublishScorecard publishes a draft scorecard (makes it immutable)
func (s *ScorecardService) PublishScorecard(ctx context.Context, companyID, scorecardID int64, publishedBy int64) error {
	scorecard, err := s.repo.GetScorecard(ctx, companyID, scorecardID)
	if err != nil {
		return err
	}

	if scorecard.Status != ScorecardStatusDraft {
		return fmt.Errorf("can only publish DRAFT scorecards, current status: %s", scorecard.Status)
	}

	return s.repo.PublishScorecard(ctx, companyID, scorecardID, publishedBy)
}
