package app

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ErrSystemUserNotConfigured is returned when WORKER_SYSTEM_USER_ID is unset
// (zero) or negative.
var ErrSystemUserNotConfigured = errors.New("WORKER_SYSTEM_USER_ID is not set: set it to the users.id of an active system user")

// ErrSystemUserInvalid is returned when WORKER_SYSTEM_USER_ID names a user
// that does not exist or is not active.
var ErrSystemUserInvalid = errors.New("WORKER_SYSTEM_USER_ID does not name an existing, active user")

// SystemUserChecker validates the worker system user (WORKER_SYSTEM_USER_ID)
// that every worker-originated write records as its actor.
type SystemUserChecker struct {
	// active reports whether the user exists (found) and is active.
	active func(ctx context.Context, userID int64) (found, active bool, err error)
}

// NewSystemUserChecker checks users.is_active with one query on pool.
func NewSystemUserChecker(pool *pgxpool.Pool) SystemUserChecker {
	return SystemUserChecker{active: func(ctx context.Context, userID int64) (bool, bool, error) {
		var active bool
		err := pool.QueryRow(ctx, `SELECT is_active FROM users WHERE id = $1`, userID).Scan(&active)
		if errors.Is(err, pgx.ErrNoRows) {
			return false, false, nil
		}
		if err != nil {
			return false, false, err
		}
		return true, active, nil
	}}
}

// Check returns nil when userID names an existing, active user,
// ErrSystemUserNotConfigured when it is not set, ErrSystemUserInvalid when
// the user is missing or inactive, and the database error otherwise.
func (c SystemUserChecker) Check(ctx context.Context, userID int64) error {
	if userID <= 0 {
		return ErrSystemUserNotConfigured
	}
	found, active, err := c.active(ctx, userID)
	if err != nil {
		return fmt.Errorf("check WORKER_SYSTEM_USER_ID %d: %w", userID, err)
	}
	if !found {
		return fmt.Errorf("%w: user %d not found", ErrSystemUserInvalid, userID)
	}
	if !active {
		return fmt.Errorf("%w: user %d is inactive", ErrSystemUserInvalid, userID)
	}
	return nil
}

// UserIsActive reports whether userID names an existing, active user; a
// missing user is (false, nil). It satisfies orders.SystemUserChecker.
func (c SystemUserChecker) UserIsActive(ctx context.Context, userID int64) (bool, error) {
	found, active, err := c.active(ctx, userID)
	if err != nil {
		return false, fmt.Errorf("check user %d: %w", userID, err)
	}
	return found && active, nil
}
