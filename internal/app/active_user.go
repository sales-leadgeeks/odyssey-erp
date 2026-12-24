package app

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// userActiveLookup reports whether a user exists and is active, and the session
// epoch of the account.
type userActiveLookup func(ctx context.Context, userID int64) (active bool, epoch int32, err error)

// poolUserActiveLookup reads the account of a user. A missing user counts as
// inactive.
func poolUserActiveLookup(pool *pgxpool.Pool) userActiveLookup {
	if pool == nil {
		return nil
	}
	return func(ctx context.Context, userID int64) (active bool, epoch int32, err error) {
		err = pool.QueryRow(ctx, `SELECT is_active, session_epoch FROM users WHERE id = $1`, userID).Scan(&active, &epoch)
		if errors.Is(err, pgx.ErrNoRows) {
			return false, 0, nil
		}
		return active, epoch, err
	}
}

// activeUserMiddleware ends every session of a deactivated (users.is_active =
// false) or deleted user, for example after offboarding, and every session that
// was opened before the session epoch of the account changed: after a new
// password or a change of the second step. A page view goes to the sign-in form,
// anything else gets 401. Requests without a logged-in session and static assets
// pass through unchecked.
func activeUserMiddleware(lookup userActiveLookup, sessions *shared.SessionManager, logger *slog.Logger) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		if lookup == nil {
			return next
		}
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasPrefix(r.URL.Path, "/static/") {
				next.ServeHTTP(w, r)
				return
			}
			sess := shared.SessionFromContext(r.Context())
			if sess == nil || strings.TrimSpace(sess.User()) == "" {
				next.ServeHTTP(w, r)
				return
			}
			active := false
			if id, err := strconv.ParseInt(strings.TrimSpace(sess.User()), 10, 64); err == nil && id > 0 {
				var epoch int32
				active, epoch, err = lookup(r.Context(), id)
				if err != nil {
					if logger != nil {
						logger.Error("check session user is active", slog.Any("error", err))
					}
					shared.WriteHTTPError(w, http.StatusInternalServerError, "")
					return
				}
				active = active && epoch == sess.Epoch()
			}
			if !active {
				sessions.Destroy(sess)
				if isPageView(r) {
					http.Redirect(w, r, "/auth/login", http.StatusSeeOther)
					return
				}
				shared.WriteHTTPError(w, http.StatusUnauthorized, shared.ErrUnauthorized.Error())
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}
