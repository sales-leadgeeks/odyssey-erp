// Package overview is the start page of a module: figures, and lists of what needs somebody.
package overview

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

// Page is what a module shows. Every query takes the company as $1 and returns the columns of Item.
type Page struct {
	Title, Subtitle string
	Figures         string // the query for the figures: Detail is the number
	Lists           []List
}

// List is a table of the page.
type List struct {
	Title, Query string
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

// Handler shows a page to whoever may open it, for the company they work in.
func Handler(page Page, db *pgxpool.Pool, templates *view.Engine, csrf *shared.CSRFManager, logger *slog.Logger) http.HandlerFunc {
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
		figures, err := items(r.Context(), db, page.Figures, company)
		if err != nil {
			fail(err)
			return
		}
		lists := make([]List, len(page.Lists))
		for i, list := range page.Lists {
			if list.Items, err = items(r.Context(), db, list.Query, company); err != nil {
				fail(fmt.Errorf("%s: %w", list.Title, err))
				return
			}
			lists[i] = list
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
