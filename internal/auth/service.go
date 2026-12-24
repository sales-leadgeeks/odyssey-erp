package auth

import (
	"context"
	"errors"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/signin"
)

// Service wraps authentication business rules.
type Service struct {
	repo    Repository
	checker *signin.Checker
}

// NewService constructs a new Service.
func NewService(repo Repository, checker *signin.Checker) *Service {
	return &Service{repo: repo, checker: checker}
}

// Authenticate validates email/password credentials that come from a network.
func (s *Service) Authenticate(ctx context.Context, email, password, network string) (*User, error) {
	user, err := s.repo.FindByEmail(ctx, email)
	if err != nil && !errors.Is(err, shared.ErrNotFound) && !errors.Is(err, shared.ErrInvalidCredentials) {
		return nil, err
	}
	// An account that does not exist or is switched off gets the same answer
	// after the same time.
	hash := ""
	if err == nil && user.IsActive {
		hash = user.PasswordHash
	}
	switch err := s.checker.SignIn(ctx, email, network, hash, password); {
	case errors.Is(err, signin.ErrWrongPassword):
		return nil, shared.ErrInvalidCredentials
	case err != nil:
		return nil, err
	}
	return user, nil
}
