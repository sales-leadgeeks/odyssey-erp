package mrp

import (
	"context"
	"errors"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/signin"
)

// secondStepCode is what an authenticator shows; no password is that short.
var secondStepCode = regexp.MustCompile(`^[0-9]{6}$`)

// reauthenticate checks a live credential of the account that is about to sign,
// and returns how it was checked: never the credential, or a claim of the client.
// A recovery code replaces a lost phone and does not sign.
func (s *ComplianceService) reauthenticate(ctx context.Context, tx pgx.Tx, actorID int64, token string) (string, error) {
	token = strings.TrimSpace(token)
	if s.checker == nil || actorID <= 0 || token == "" {
		return "", ErrReauthFailed
	}
	method := "PASSWORD"
	var err error
	if secondStepCode.MatchString(token) {
		method, err = s.checker.Code(ctx, tx, actorID, token, false)
	} else {
		err = s.checker.Own(ctx, tx, actorID, token)
	}
	if errors.Is(err, signin.ErrWrongPassword) || errors.Is(err, signin.ErrWrongCode) || errors.Is(err, pgx.ErrNoRows) {
		return "", ErrReauthFailed
	}
	return method, err // too many attempts and a used code explain themselves
}
