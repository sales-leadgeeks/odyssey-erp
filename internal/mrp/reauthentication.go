package mrp

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/signin"
)

// reauthenticate checks a live credential of the account that is about to sign,
// and returns how it was checked: never the credential, or a claim of the client.
func (s *ComplianceService) reauthenticate(ctx context.Context, tx pgx.Tx, actorID int64, token string) (string, error) {
	if s.checker == nil {
		return "", ErrReauthFailed
	}
	method, err := s.checker.Prove(ctx, tx, actorID, token)
	if errors.Is(err, signin.ErrWrongPassword) || errors.Is(err, signin.ErrWrongCode) {
		return "", ErrReauthFailed
	}
	return method, err // too many attempts and a used code explain themselves
}
