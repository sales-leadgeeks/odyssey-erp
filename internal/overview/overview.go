// Package overview is the start page of a module: figures, and lists of what needs somebody.
package overview

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

// Page is what a module shows. Every query takes the company as $1 and returns the columns of Item.
type Page struct {
	Title, Subtitle string
	Figures         []Figure
	Lists           []List
}

// Figure is a number of the page: the Detail of the one row of its query.
type Figure struct {
	Query string
	Needs []string // any of these permissions, those of the page that it leads to
}

// List is a table of the page.
type List struct {
	Title, Query string
	Needs        []string // any of these permissions, as for a Figure
	Items        []Item
}

// Item is a figure or a row. Text in What and Detail of a row is what people wrote; that of a figure is
// "Indonesian / English".
type Item struct {
	What, Detail string
	Day          *time.Time
	URL          string // empty for something that has no page
	Alert        bool   // late, or worth a look
}

func items(ctx context.Context, db *pgxpool.Pool, query string, companyID int64) ([]Item, error) {
	rows, err := db.Query(ctx, query, companyID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Item])
}

// Handler shows a page to whoever may open it, for the company they work in, and on it what they may see.
func Handler(page Page, db *pgxpool.Pool, templates *view.Engine, csrf *shared.CSRFManager, access rbac.Middleware, logger *slog.Logger) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		company, _ := shared.CompanyIDFromContext(r.Context())
		fail := func(err error) {
			logger.Error("overview", slog.String("path", r.URL.Path), slog.Any("error", err))
			shared.WriteHTTPError(w, http.StatusInternalServerError, "")
		}
		if company == 0 {
			shared.WriteHTTPError(w, http.StatusForbidden, "")
			return
		}
		if db == nil {
			shared.WriteHTTPError(w, http.StatusServiceUnavailable, "")
			return
		}
		granted, err := access.Granted(r)
		if err != nil {
			fail(err)
			return
		}
		sees := func(needs []string) bool {
			return slices.ContainsFunc(needs, func(p string) bool { return slices.Contains(granted, p) })
		}
		var figures []Item
		for _, figure := range page.Figures {
			if !sees(figure.Needs) {
				continue
			}
			found, err := items(r.Context(), db, figure.Query, company)
			if err != nil {
				fail(err)
				return
			}
			figures = append(figures, found...)
		}
		var lists []List
		for _, list := range page.Lists {
			if !sees(list.Needs) {
				continue
			}
			if list.Items, err = items(r.Context(), db, list.Query, company); err != nil {
				fail(fmt.Errorf("%s: %w", list.Title, err))
				return
			}
			lists = append(lists, list)
		}
		data := view.TemplateData{Title: page.Title, CurrentPath: r.URL.Path, Data: map[string]any{"Page": page, "Figures": figures, "Lists": lists}}
		if s := shared.SessionFromContext(r.Context()); s != nil {
			data.CSRFToken, _ = csrf.EnsureToken(r.Context(), s)
			data.Flash = s.PopFlash()
		}
		if err := templates.Render(w, "pages/overview.html", data); err != nil {
			fail(err)
		}
	}
}
