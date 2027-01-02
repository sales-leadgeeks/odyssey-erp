package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

var (
	// errNotNow: somebody writes to the database who does not say since when, see changedBefore.
	errNotNow     = errors.New("api: the end of the list is not known")
	errNoProjects = errors.New("api: the company does not use projects")
)

func init() {
	shared.RegisterUserSafeMessage(errNotNow, "Seseorang sedang mengubah basis data secara langsung. Coba lagi sebentar lagi. / Somebody is changing the database directly. Try again in a moment.")
	shared.RegisterUserSafeMessage(errNoProjects, "Perusahaan ini tidak memakai Proyek / This company does not use Projects")
}

// kind is something that programs can read: one by its number, and a list of those that have changed.
type kind struct {
	Path, Name string
	Scope      string
	Event      string   // what its events begin with
	Opens      string   // the right to see such a thing on its page, that of its events
	Statuses   []string // that a list can be limited to
	list, one  string   // statements, none for an older list
	row        any      // what an answer has
	read       func(ctx context.Context, h *Handler, sql string, args ...any) (found any, last place, count int, err error)
}

// kindOf reads the rows as T. Each column needs its field: the list has those of the head, one document has all.
func kindOf[T interface{ place() place }](k kind) kind {
	k.row = *new(T)
	k.Opens = Events[slices.IndexFunc(Events, func(e Event) bool { return strings.HasPrefix(e.Type, k.Event+".") })].Opens
	k.read = func(ctx context.Context, h *Handler, sql string, args ...any) (any, place, int, error) {
		as := pgx.RowToStructByName[T]
		if sql == k.list {
			as = pgx.RowToStructByNameLax[T]
		}
		rows, err := h.pool.Query(ctx, sql, args...)
		if err != nil {
			return nil, place{}, 0, err
		}
		found, err := pgx.CollectRows(rows, as)
		if err != nil {
			return nil, place{}, 0, fmt.Errorf("read %s: %w", k.Path, err)
		}
		if len(found) == 0 {
			return found, place{}, 0, nil
		}
		if sql == k.one {
			return found[0], place{}, 1, nil
		}
		return found, found[len(found)-1].place(), len(found), nil
	}
	return k
}

// listSize is how many documents a list has at most.
const listSize = 100

// maker returns the key of a request and refuses it unless it has the scope, and the person who made it has the right. That
// person may have lost it since.
func (h *Handler) maker(r *http.Request, scope, right string) (apiKey, error) {
	key, err := h.authenticate(r, scope)
	if err != nil {
		return key, err
	}
	rights, err := h.rightsOf(r.Context(), key)
	if err == nil && !slices.Contains(rights, right) {
		err = ErrForbidden
	}
	return key, err
}

// rightsOf are those that the person who made a key has now. A closed account keeps its roles, for when it is opened again, but has
// no rights meanwhile.
func (h *Handler) rightsOf(ctx context.Context, key apiKey) ([]string, error) {
	var active bool
	err := h.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM users WHERE id=$1 AND is_active)`, key.CreatedBy).Scan(&active)
	if err != nil || !active || h.rights == nil {
		return nil, err
	}
	return h.rights.EffectivePermissionsInScope(ctx, key.CreatedBy, rbac.AccessScope{CompanyID: key.CompanyID}, time.Now().UTC())
}

// usesProjects refuses a company that has switched projects off, as their pages do.
func (h *Handler) usesProjects(ctx context.Context, company int64) error {
	var uses bool
	err := h.pool.QueryRow(ctx, `SELECT company_uses($1,'projects')`, company).Scan(&uses)
	if err == nil && !uses {
		err = errNoProjects
	}
	return err
}

func (h *Handler) readOne(k kind) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		key, err := h.maker(r, k.Scope, k.Opens)
		if err == nil && k.Path == projectsPath {
			err = h.usesProjects(r.Context(), key.CompanyID)
		}
		if err != nil {
			apiError(w, err)
			return
		}
		id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
		if err != nil {
			apiError(w, shared.ErrNotFound)
			return
		}
		found, _, count, err := k.read(r.Context(), h, k.one, key.CompanyID, id)
		if err == nil && count == 0 {
			err = shared.ErrNotFound
		}
		if err != nil {
			apiError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"data": found})
	}
}

// place is where a list goes on: after the document with this number that changed at this time.
type place struct {
	at time.Time
	id int64
}

func (p place) String() string { return fmt.Sprintf("%d-%d", p.at.UnixMicro(), p.id) }

func placeOf(cursor string) (place, error) {
	at, id, _ := strings.Cut(cursor, "-")
	micros, err := strconv.ParseInt(at, 10, 64)
	number, other := strconv.ParseInt(id, 10, 64)
	// Times that the database does not know come from nowhere but a cursor that somebody has made up.
	if err != nil || other != nil || micros < 0 || micros > 1<<52 || number < 0 {
		return place{}, shared.NewValidationError("", "cursor: pakai next dari jawaban sebelumnya / cursor: use next from the answer before")
	}
	return place{time.UnixMicro(micros), number}, nil
}

// asked reads what a program wants to have in a list.
func (k kind) asked(query url.Values) (after place, statuses []string, limit int, err error) {
	limit = listSize
	for name := range query {
		if !slices.Contains([]string{"cursor", "changed_since", "limit", "status"}, name) {
			return after, nil, 0, shared.NewValidationError("", "Tidak dikenal: "+name+" / Not known: "+name)
		}
	}
	if text := query.Get("limit"); text != "" {
		if limit, err = strconv.Atoi(text); err != nil || limit < 1 || limit > listSize {
			return after, nil, 0, shared.NewValidationError("", "limit: 1 sampai 100 / limit: 1 to 100")
		}
	}
	if text := query.Get("status"); text != "" {
		statuses = strings.Split(text, ",")
		for _, status := range statuses {
			if !slices.Contains(k.Statuses, status) {
				known := strings.Join(k.Statuses, ", ")
				if known == "" {
					return after, nil, 0, shared.NewValidationError("", "status: tidak ada di sini / status: these have none")
				}
				return after, nil, 0, shared.NewValidationError("", "status: salah satu dari "+known+" / status: one of "+known)
			}
		}
	}
	since, text := query.Get("changed_since"), query.Get("cursor")
	switch {
	case since != "" && text != "":
		err = shared.NewValidationError("", "cursor atau changed_since, tidak keduanya / cursor or changed_since, not both")
	case text != "":
		after, err = placeOf(text)
	case since != "":
		if after.at, err = time.Parse(time.RFC3339, since); err != nil || after.at.Year() < 1970 || after.at.Year() > 2100 {
			err = shared.NewValidationError("", "changed_since: tulis seperti 2026-12-31T08:00:00+07:00 (+ menjadi %2B) / changed_since: write it as 2026-12-31T08:00:00+07:00 (+ becomes %2B)")
		}
	default:
		after.at = time.Unix(0, 0)
	}
	return after, statuses, limit, err
}

// changedBefore is the time before which nothing will change any more: what has changed earlier has been committed.
//
// A change gets its time after the number (xid) of its transaction, see migration 000309. A transaction that has a number when this
// looks has begun before what it writes, so its beginning is the limit. One without gets its number, and then the time, after
// this has looked, and so after NOW(), which is when this statement began. One that is no longer among them has been committed, or
// never will be: the list is another statement, which sees that.
//
// PostgreSQL does not tell everybody when the transactions of other users began, but that they write. If there is one, the answer is
// to come again. Autovacuum has no user, and does not write documents. Who has no state was idle when it was looked at, and
// has begun since.
func (h *Handler) changedBefore(ctx context.Context) (time.Time, error) {
	var limit time.Time
	var unknown bool
	err := h.pool.QueryRow(ctx, `SELECT LEAST(NOW(),MIN(xact_start)),COALESCE(BOOL_OR(xact_start IS NULL AND COALESCE(state,'disabled')='disabled'),FALSE)
		FROM pg_stat_activity WHERE datname=CURRENT_DATABASE() AND backend_xid IS NOT NULL AND usesysid IS NOT NULL`).Scan(&limit, &unknown)
	if err == nil && unknown {
		err = errNotNow
	}
	return limit, err
}

// readList answers with what has changed after a place, in that order. Whatever changes meanwhile moves to the end, so it may come
// twice, and is not missed.
func (h *Handler) readList(k kind) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		key, err := h.maker(r, k.Scope, k.Opens)
		if err != nil {
			apiError(w, err)
			return
		}
		after, statuses, limit, err := k.asked(r.URL.Query())
		if err != nil {
			apiError(w, err)
			return
		}
		before, err := h.changedBefore(r.Context())
		if err != nil {
			apiError(w, err)
			return
		}
		args := []any{key.CompanyID, before, after.at, after.id, limit}
		if len(k.Statuses) > 0 {
			args = append(args, statuses)
		}
		found, last, count, err := k.read(r.Context(), h, k.list, args...)
		if err != nil {
			apiError(w, err)
			return
		}
		// At the end it goes on from the limit, also when it has asked for what comes later: nothing of that is there yet. The limit
		// can be earlier than the last one, if a transaction that began before that has written since.
		next := place{at: before}
		if count == limit {
			next = last
		}
		writeJSON(w, http.StatusOK, map[string]any{"data": found, "next": next.String(), "more": count == limit, "complete_until": before})
	}
}
