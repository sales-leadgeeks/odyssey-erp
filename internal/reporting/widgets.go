package reporting

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strconv"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
)

// The dashboard of a user shows what they have put there: the first rows of a report, or the total of one of its columns.
// Each is read when it is shown, with the rights that its user has then.

const (
	maxWidgets = 8
	widgetRows = 5
)

// Widget is one of them.
type Widget struct {
	ID       int64
	ReportID int64  // 0 for a report that is only here
	TotalOf  string // a column, or empty for rows
	Name     string
	Gone     bool // the report was removed, or is no longer shared with the user
	def      Definition
}

// Column is what the total is of.
func (w Widget) Column() string {
	set, _ := Find(w.def.Dataset)
	c, _ := set.Column(w.TotalOf)
	return c.Name
}

// Link leads to the whole report.
func (w Widget) Link() string {
	if w.ReportID != 0 {
		return savedPath(w.ReportID)
	}
	return Path + "/build?" + w.def.Query().Encode()
}

func (p *Pages) widgets(ctx context.Context, who caller) ([]Widget, error) {
	rows, err := p.queries.ListDashboardWidgets(ctx, sqlc.ListDashboardWidgetsParams{CompanyID: who.CompanyID, UserID: who.UserID})
	if err != nil {
		return nil, err
	}
	out := make([]Widget, 0, len(rows))
	for _, row := range rows {
		w := Widget{ID: row.ID, ReportID: row.ReportID.Int64, TotalOf: row.TotalOf, Name: row.ReportName}
		switch {
		case !row.ReportID.Valid:
			if w.def, err = readDefinition(row.Definition); err != nil {
				return nil, err
			}
			set, _ := Find(w.def.Dataset)
			w.Name = set.Name
		case row.ReportName == "":
			w.Gone = true
		default:
			report, err := p.report(ctx, who, w.ReportID, 0)
			if err != nil {
				return nil, err
			}
			w.def = report.Definition
		}
		out = append(out, w)
	}
	return out, nil
}

func (p *Pages) listWidgets(w http.ResponseWriter, r *http.Request) {
	who, err := p.caller(r)
	if err != nil {
		p.failed(w, r, err)
		return
	}
	widgets, err := p.widgets(r.Context(), who)
	if err != nil {
		p.failed(w, r, err)
		return
	}
	p.render(w, r, http.StatusOK, "widgets", "Laporan di dasbor / Reports on the dashboard", map[string]any{"Widgets": widgets, "Most": maxWidgets})
}

// board is the part of the dashboard with the reports; each of them is fetched by itself.
func (p *Pages) board(w http.ResponseWriter, r *http.Request) {
	who, err := p.caller(r)
	if err != nil {
		p.failed(w, r, err)
		return
	}
	widgets, err := p.widgets(r.Context(), who)
	if err != nil {
		p.failed(w, r, err)
		return
	}
	p.fragment(w, r, "board", map[string]any{"Widgets": widgets})
}

// widget is what one of them shows.
func (p *Pages) widget(w http.ResponseWriter, r *http.Request) {
	who, err := p.caller(r)
	if err != nil {
		p.failed(w, r, err)
		return
	}
	widgets, err := p.widgets(r.Context(), who)
	if err != nil {
		p.failed(w, r, err)
		return
	}
	at := slices.IndexFunc(widgets, func(w Widget) bool { return strconv.FormatInt(w.ID, 10) == chi.URLParam(r, "id") })
	if at < 0 {
		p.failed(w, r, shared.ErrNotFound)
		return
	}
	data := map[string]any{"Widget": widgets[at]}
	if !widgets[at].Gone {
		result, err := p.reader.Read(r.Context(), who.CompanyID, who.granted, widgets[at].def)
		switch {
		case err == nil:
			data["Table"] = tableOf(result, widgets[at].Name, widgetRows)
			data["Totals"] = totalsOf(result, widgets[at].TotalOf)
		case inWords(err):
			data["Problem"] = shared.UserMessage(err)
		default:
			p.failed(w, r, err)
			return
		}
	}
	p.fragment(w, r, "widget", data)
}

// total is one of a column, with its currency or unit.
type total struct{ In, Text string }

func totalsOf(result *Result, key string) (out []total) {
	at := slices.IndexFunc(result.Columns, func(c Shown) bool { return c.Key == key })
	if at < 0 {
		return nil
	}
	in := slices.IndexFunc(result.Columns, func(c Shown) bool { return c.Key == result.Columns[at].In })
	for _, line := range result.Totals {
		if !line[at].Some {
			continue
		}
		t := total{Text: shownCell(result.Columns[at].Column, line[at]).Text}
		if in >= 0 {
			t.In = line[in].Text
		}
		out = append(out, t)
	}
	return out
}

func (p *Pages) fragment(w http.ResponseWriter, r *http.Request, name string, data map[string]any) {
	w.Header().Set("Cache-Control", "no-store")
	p.render(w, r, http.StatusOK, name, "", data)
}

// addWidget puts a report on the dashboard: a saved one, or what a page has shown.
func (p *Pages) addWidget(w http.ResponseWriter, r *http.Request) {
	who, err := p.poster(w, r)
	if err != nil {
		return
	}
	adding := sqlc.AddDashboardWidgetParams{CompanyID: who.CompanyID, UserID: who.UserID, TotalOf: r.PostForm.Get("total_of")}
	var def Definition
	if text := r.PostFormValue("report_id"); text != "" {
		id, _ := strconv.ParseInt(text, 10, 64)
		var report Saved
		if report, err = p.report(r.Context(), who, id, 0); err == nil {
			def, adding.ReportID = report.Definition, pgtype.Int8{Int64: id, Valid: true}
		}
	} else if def, err = p.posted(r, who); err == nil {
		adding.Definition, err = json.Marshal(def)
	}
	if err == nil && adding.TotalOf != "" && !slices.ContainsFunc(figuresOf(def), func(c Column) bool { return c.Key == adding.TotalOf }) {
		err = shared.NewValidationError("", "Pilih jumlah dari kolom yang ditampilkan / Choose the total of a column that is shown")
	}
	ctx := shared.OnceOnly(r, "report.widget")
	if err == nil {
		err = pgx.BeginFunc(ctx, p.pool, func(tx pgx.Tx) error {
			if err := shared.FirstTime(ctx, tx); err != nil {
				return err
			}
			q := p.queries.WithTx(tx)
			if err := q.LockDashboard(ctx, who.UserID); err != nil {
				return err
			}
			there, err := q.ListDashboardWidgets(ctx, sqlc.ListDashboardWidgetsParams{CompanyID: who.CompanyID, UserID: who.UserID})
			if err != nil {
				return err
			}
			if len(there) >= maxWidgets {
				return shared.NewValidationError("", "Dasbor memuat paling banyak 8 laporan; keluarkan satu dulu / A dashboard has at most 8 reports; take one off first")
			}
			_, err = q.AddDashboardWidget(ctx, adding)
			return err
		})
	}
	if err != nil {
		if !inWords(err) {
			p.failed(w, r, err)
			return
		}
		said(r, "danger", shared.UserMessage(err))
	} else {
		said(r, "success", "Laporan ada di dasbor / The report is on the dashboard")
	}
	http.Redirect(w, r, Path+"/widgets", http.StatusSeeOther)
}

func (p *Pages) removeWidget(w http.ResponseWriter, r *http.Request) {
	p.arrange(w, r, func(q *sqlc.Queries, who caller, _ []sqlc.ListDashboardWidgetsRow, at int64) error {
		return shared.Changed(q.RemoveDashboardWidget(r.Context(), sqlc.RemoveDashboardWidgetParams{ID: at, CompanyID: who.CompanyID, UserID: who.UserID}))
	})
}

// moveWidget changes places with the one before, or after.
func (p *Pages) moveWidget(w http.ResponseWriter, r *http.Request) {
	p.arrange(w, r, func(q *sqlc.Queries, who caller, there []sqlc.ListDashboardWidgetsRow, id int64) error {
		at := slices.IndexFunc(there, func(w sqlc.ListDashboardWidgetsRow) bool { return w.ID == id })
		if at < 0 {
			return shared.ErrNotFound
		}
		other := at - 1
		if r.PostForm.Get("to") == "after" {
			other = at + 1
		}
		if other < 0 || other >= len(there) {
			return nil
		}
		there[at], there[other] = there[other], there[at]
		for place, one := range there {
			if err := shared.Changed(q.PlaceDashboardWidget(r.Context(), sqlc.PlaceDashboardWidgetParams{ID: one.ID, CompanyID: who.CompanyID, UserID: who.UserID, Place: int32(place + 1)})); err != nil { //nolint:gosec // at most maxWidgets
				return err
			}
		}
		return nil
	})
}

func (p *Pages) arrange(w http.ResponseWriter, r *http.Request, do func(q *sqlc.Queries, who caller, there []sqlc.ListDashboardWidgetsRow, id int64) error) {
	who, err := p.poster(w, r)
	if err != nil {
		return
	}
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err == nil {
		err = pgx.BeginFunc(r.Context(), p.pool, func(tx pgx.Tx) error {
			q := p.queries.WithTx(tx)
			if err := q.LockDashboard(r.Context(), who.UserID); err != nil {
				return err
			}
			there, err := q.ListDashboardWidgets(r.Context(), sqlc.ListDashboardWidgetsParams{CompanyID: who.CompanyID, UserID: who.UserID})
			if err != nil {
				return err
			}
			return do(q, who, there, id)
		})
	} else {
		err = shared.ErrNotFound
	}
	if err != nil {
		p.failed(w, r, err)
		return
	}
	http.Redirect(w, r, Path+"/widgets", http.StatusSeeOther)
}
