package shared

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strconv"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// RowQuerier is the part of a database pool that OwnRecord needs.
type RowQuerier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// OwnRecord admits a request only when query finds the record named by the URL
// parameter in the company the user works in. The query gets the record's id
// as $1 and the company as $2 and selects anything. A record of another company
// gets the answer of a missing one, 404. Use it with r.With on the route
// itself: the parameter is unknown to a middleware of the whole router.
func OwnRecord(db RowQuerier, logger *slog.Logger, param, query string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			id, err := strconv.ParseInt(chi.URLParam(r, param), 10, 64)
			company, _ := CompanyIDFromContext(r.Context())
			if err != nil || id <= 0 || company <= 0 {
				WriteHTTPError(w, http.StatusNotFound, "")
				return
			}
			found, err := FindsRow(r.Context(), db, query, id, company)
			if err != nil {
				if logger != nil {
					logger.Error("check record company", slog.Any("error", err), slog.String("path", r.URL.Path))
				}
				WriteHTTPError(w, http.StatusInternalServerError, "")
				return
			}
			if !found {
				WriteHTTPError(w, http.StatusNotFound, "")
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// FindsRow reports whether the query returns a row.
func FindsRow(ctx context.Context, db RowQuerier, query string, args ...any) (bool, error) {
	var found bool
	err := db.QueryRow(ctx, "SELECT EXISTS("+query+")", args...).Scan(&found)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return found, err
}

// Changed turns a change that has found no row into ErrNotFound: the record is gone, or it is another company's.
func Changed(rows int64, err error) error {
	if err == nil && rows == 0 {
		return ErrNotFound
	}
	return err
}

// ChangedBy is Changed for a statement that is written in Go.
func ChangedBy(done pgconn.CommandTag, err error) error {
	return Changed(done.RowsAffected(), err)
}
