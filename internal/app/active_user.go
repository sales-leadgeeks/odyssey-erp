package app

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// account is what each request asks about its user.
type account struct {
	Active         bool
	Epoch          int32 // of the sessions that are still good
	ChoosePassword bool  // somebody else knows the current one
}

// userActiveLookup reads the account of a user; one that does not exist is not
// active.
type userActiveLookup func(ctx context.Context, userID int64) (account, error)

func poolUserActiveLookup(pool *pgxpool.Pool) userActiveLookup {
	if pool == nil {
		return nil
	}
	return func(ctx context.Context, userID int64) (a account, err error) {
		err = pool.QueryRow(ctx, `SELECT is_active, session_epoch, password_change_required FROM users WHERE id = $1`, userID).Scan(&a.Active, &a.Epoch, &a.ChoosePassword)
		if errors.Is(err, pgx.ErrNoRows) {
			return account{}, nil
		}
		return a, err
	}
}

// SingleSignOn knows whether a session that began at an identity provider still holds, and where to begin again.
type SingleSignOn interface {
	Holds(ctx context.Context, userID int64, sess *shared.Session, path string) (holds bool, again string, err error)
	// PasswordIdle says whether the password of somebody opens nothing, so that they need not choose another one.
	PasswordIdle(ctx context.Context, userID int64) (bool, error)
}

// choosePasswordKey marks the requests of somebody who has to choose a password.
type choosePasswordKey struct{}

// passwordPaths stay open to somebody who has to choose a password first.
var passwordPaths = map[string]bool{"/settings": true, "/settings/security/password": true, "/auth/logout": true}

// activeUserMiddleware ends every session of a deactivated (users.is_active =
// false) or deleted user, for example after offboarding, and every session that
// was opened before the session epoch of the account changed: after a new
// password or a change of the second step. A session that began at an identity
// provider is asked about there as well. A page view goes to the sign-in form,
// anything else gets 401. Requests without a logged-in session and static assets
// pass through unchecked.
func activeUserMiddleware(lookup userActiveLookup, singleSignOn SingleSignOn, sessions *shared.SessionManager, logger *slog.Logger) func(http.Handler) http.Handler {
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
			var user account
			again := "/auth/login"
			if id, err := strconv.ParseInt(strings.TrimSpace(sess.User()), 10, 64); err == nil && id > 0 {
				user, err = lookup(r.Context(), id)
				if err == nil && user.Active && singleSignOn != nil {
					var holds bool
					if holds, again, err = singleSignOn.Holds(r.Context(), id, sess, r.URL.Path); !holds {
						user.Active = false
					} else {
						again = "/auth/login"
					}
				}
				if err == nil && user.Active && user.ChoosePassword && singleSignOn != nil {
					var idle bool
					idle, err = singleSignOn.PasswordIdle(r.Context(), id)
					user.ChoosePassword = !idle
				}
				if err != nil {
					if logger != nil {
						logger.Error("check session user is active", slog.Any("error", err))
					}
					shared.WriteHTTPError(w, http.StatusInternalServerError, "")
					return
				}
			}
			if !user.Active || user.Epoch != sess.Epoch() {
				sessions.Destroy(sess)
				if isPageView(r) {
					if again == "/auth/login" {
						again = shared.SignInPage(r)
					} else if page := r.URL.RequestURI(); r.Method == http.MethodGet && shared.ReturnPage(page) {
						again += "?open=" + url.QueryEscape(page)
					}
					http.Redirect(w, r, again, http.StatusSeeOther)
					return
				}
				shared.WriteHTTPError(w, http.StatusUnauthorized, shared.ErrUnauthorized.Error())
				return
			}
			if user.ChoosePassword {
				r = r.WithContext(context.WithValue(r.Context(), choosePasswordKey{}, true))
			}
			if user.ChoosePassword && !passwordPaths[r.URL.Path] {
				if isPageView(r) {
					shared.KeepPage(sess, r.URL.RequestURI())
					http.Redirect(w, r, "/settings", http.StatusSeeOther)
					return
				}
				shared.WriteHTTPError(w, http.StatusForbidden, "Pilih password Anda sendiri dahulu / Choose your own password first")
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}
