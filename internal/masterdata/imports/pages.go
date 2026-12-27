package imports

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/importfile"
	mdshared "github.com/odyssey-erp/odyssey-erp/internal/masterdata/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/modules"
	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

// Path is where the pages are.
const Path = "/masterdata/import"

// Pages are where people send files and take them over.
type Pages struct {
	logger    *slog.Logger
	service   *Service
	templates *view.Engine
	rbac      rbac.Middleware
}

// NewPages returns the pages.
func NewPages(logger *slog.Logger, service *Service, templates *view.Engine, rbac rbac.Middleware) *Pages {
	return &Pages{logger: logger, service: service, templates: templates, rbac: rbac}
}

// MountRoutes adds the pages. Each kind asks for the rights of its forms besides.
func (p *Pages) MountRoutes(r chi.Router) {
	r.Use(p.rbac.RequireAll(shared.PermMasterImport))
	r.Get("/", func(w http.ResponseWriter, r *http.Request) { p.list(w, r, http.StatusOK, "", nil) })
	r.Get("/template", p.template)
	r.Post("/", p.add)
	r.Get("/{id}", func(w http.ResponseWriter, r *http.Request) { p.show(w, r, http.StatusOK, nil) })
	r.Get("/{id}/wrong", p.wrong)
	r.Post("/{id}", p.take)
	r.Post("/{id}/drop", p.drop)
}

func (p *Pages) who(r *http.Request) (Who, error) {
	scope := mdshared.ScopeFrom(r.Context())
	granted, err := p.rbac.Granted(r)
	return Who{UserID: scope.UserID, CompanyID: scope.CompanyID, Shared: scope.Shared, Granted: granted, Hides: func(path string) bool { return modules.Hides(r.Context(), path) }}, err
}

func (p *Pages) render(w http.ResponseWriter, r *http.Request, status int, page, title string, data map[string]any) {
	var flash *shared.FlashMessage
	if sess := shared.SessionFromContext(r.Context()); sess != nil {
		flash = sess.PopFlash()
	}
	if err := p.templates.RenderStatus(w, "pages/masterdata/"+page+".html", view.TemplateData{Title: title, CSRFToken: shared.CSRFTokenFromContext(r.Context()), Flash: flash, CurrentPath: r.URL.Path, Data: data}, status); err != nil {
		p.logger.ErrorContext(r.Context(), "import page", slog.String("page", page), slog.Any("error", err))
	}
}

func (p *Pages) failed(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, shared.ErrNotFound), errors.Is(err, pgx.ErrNoRows):
		shared.WriteHTTPError(w, http.StatusNotFound, "")
	case errors.Is(err, ErrBusy):
		shared.WriteHTTPError(w, http.StatusServiceUnavailable, shared.UserMessage(err))
	default:
		p.logger.ErrorContext(r.Context(), "import", slog.String("path", r.URL.Path), slog.Any("error", err))
		shared.WriteHTTPError(w, http.StatusInternalServerError, "")
	}
}

// list is the page with the kinds. Problems are why a file was refused.
func (p *Pages) list(w http.ResponseWriter, r *http.Request, status int, chosen string, problems []string) {
	who, err := p.who(r)
	if err != nil {
		p.failed(w, r, err)
		return
	}
	past, err := p.service.History(r.Context(), who)
	if err != nil {
		p.failed(w, r, err)
		return
	}
	if chosen == "" {
		chosen = r.URL.Query().Get("kind")
	}
	p.render(w, r, status, "imports", "Impor dari berkas / Import from files", map[string]any{"Kinds": p.service.Kinds(who), "Chosen": chosen, "Problems": problems, "Past": past, "Largest": importfile.Largest >> 20})
}

func (p *Pages) template(w http.ResponseWriter, r *http.Request) {
	who, err := p.who(r)
	if err != nil {
		p.failed(w, r, err)
		return
	}
	kind, err := p.service.Kind(who, r.URL.Query().Get("kind"))
	if err != nil {
		p.failed(w, r, err)
		return
	}
	p.file(w, r, "odyssey-"+kind.Key, func(out io.Writer, spreadsheet bool) error {
		return importfile.WriteTemplate(out, spreadsheet, kind.Columns(who))
	})
}

// file answers with a table as CSV, or as XLSX unless somebody asks for the other.
func (p *Pages) file(w http.ResponseWriter, r *http.Request, name string, write func(out io.Writer, spreadsheet bool) error) {
	spreadsheet := r.URL.Query().Get("format") != "csv"
	kind, ending := importfile.TypeCSV, ".csv"
	if spreadsheet {
		kind, ending = importfile.TypeXLSX, ".xlsx"
	}
	var out bytes.Buffer
	if err := write(&out, spreadsheet); err != nil {
		p.failed(w, r, err)
		return
	}
	w.Header().Set("Content-Type", kind)
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+ending+`"`)
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(out.Bytes())
}

func (p *Pages) add(w http.ResponseWriter, r *http.Request) {
	who, err := p.who(r)
	if err != nil {
		p.failed(w, r, err)
		return
	}
	kind, err := p.service.Kind(who, r.FormValue("kind"))
	if err != nil {
		p.failed(w, r, err)
		return
	}
	file, header, err := r.FormFile("file")
	if err != nil {
		p.list(w, r, http.StatusUnprocessableEntity, kind.Key, []string{"Pilih berkas CSV atau XLSX / Choose a CSV or XLSX file"})
		return
	}
	defer func() { _ = file.Close() }()
	content, err := io.ReadAll(io.LimitReader(file, importfile.Largest+1))
	if err != nil {
		p.failed(w, r, err)
		return
	}
	id, err := p.service.Add(r.Context(), who, kind, header.Filename, content)
	switch problems := importfile.Problems(err); {
	case problems != nil:
		p.list(w, r, http.StatusUnprocessableEntity, kind.Key, problems)
	case errors.Is(err, ErrBusy):
		p.list(w, r, http.StatusServiceUnavailable, kind.Key, []string{shared.UserMessage(err)})
	case err != nil:
		p.failed(w, r, err)
	default:
		http.Redirect(w, r, address(id), http.StatusSeeOther)
	}
}

func address(id int64) string { return Path + "/" + strconv.FormatInt(id, 10) }

func number(r *http.Request) int64 {
	id, _ := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	return id
}

const pageRows = 100

// tab is one of the states on the page, with a link to its rows.
type tab struct {
	Name, Link string
	Count      int
	Open       bool
}

// show is the preview of a file.
func (p *Pages) show(w http.ResponseWriter, r *http.Request, status int, problem error) {
	who, err := p.who(r)
	if err != nil {
		p.failed(w, r, err)
		return
	}
	id := number(r)
	up, plan, err := p.service.Preview(r.Context(), who, id)
	if problems := importfile.Problems(err); problems != nil {
		p.unread(w, r, up.Kind.Key, problems)
		return
	}
	if err != nil {
		p.failed(w, r, err)
		return
	}
	data := map[string]any{"Upload": up}
	if problem != nil {
		data["Problem"] = shared.UserMessage(problem)
	}
	if plan != nil {
		state := State(r.URL.Query().Get("show"))
		if state == "" && plan.Count[Wrong] > 0 {
			state = Wrong // what somebody has to look at
		}
		rows := plan.Entries
		if state != "" && state != "all" {
			rows = plan.in(state)
		}
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		pages := max(1, (len(rows)+pageRows-1)/pageRows)
		page = min(max(page, 1), pages)
		link := func(state State, page int) string {
			return address(id) + "?" + url.Values{"show": {string(state)}, "page": {strconv.Itoa(page)}}.Encode()
		}
		tabs := []tab{{"Semua / All", link("all", 1), len(plan.Entries), state == "" || state == "all"}}
		for _, one := range []struct {
			state State
			name  string
		}{{New, "Baru / New"}, {Changed, "Berubah / Changed"}, {Same, "Sama / The same"}, {Wrong, "Salah / Wrong"}} {
			tabs = append(tabs, tab{one.name, link(one.state, 1), plan.Count[one.state], state == one.state})
		}
		data["Plan"], data["Tabs"], data["Rows"] = plan, tabs, rows[(page-1)*pageRows:min(page*pageRows, len(rows))]
		data["Page"], data["Pages"] = page, pages
		data["Wrong"], data["Writes"] = plan.Count[Wrong], plan.Count[New]+plan.Count[Changed]
		if page > 1 {
			data["Before"] = link(state, page-1)
		}
		if page < pages {
			data["After"] = link(state, page+1)
		}
	}
	p.render(w, r, status, "import", up.FileName, data)
}

// unread says why a file that could be read when it was sent cannot be read any more: a column needs a right that is gone
// since then.
func (p *Pages) unread(w http.ResponseWriter, r *http.Request, kind string, problems []string) {
	p.list(w, r, http.StatusUnprocessableEntity, kind, append([]string{"Hak Anda telah berubah sejak berkas ini dikirim, jadi berkas ini tidak dapat dipakai lagi. Tidak ada yang diambil alih. / Your rights have changed since this file was sent, so it cannot be used any more. Nothing was taken over."}, problems...))
}

func (p *Pages) wrong(w http.ResponseWriter, r *http.Request) {
	who, err := p.who(r)
	if err != nil {
		p.failed(w, r, err)
		return
	}
	up, plan, err := p.service.Preview(r.Context(), who, number(r))
	if err == nil && plan == nil {
		err = shared.ErrNotFound
	}
	if problems := importfile.Problems(err); problems != nil {
		p.unread(w, r, up.Kind.Key, problems)
		return
	}
	if err != nil {
		p.failed(w, r, err)
		return
	}
	for i, e := range plan.Entries {
		plan.Table.Rows[i].Problems = e.Problems // those of the records as well
	}
	p.file(w, r, "odyssey-"+up.Kind.Key+"-salah-wrong", func(out io.Writer, spreadsheet bool) error {
		return importfile.WriteWrong(out, spreadsheet, plan.Table)
	})
}

func (p *Pages) take(w http.ResponseWriter, r *http.Request) {
	who, err := p.who(r)
	if err != nil {
		p.failed(w, r, err)
		return
	}
	// The largest file takes longer than a page may, and somebody who closes the browser does not stop it halfway.
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(3 * time.Minute))
	ctx, stop := context.WithTimeout(context.WithoutCancel(r.Context()), 2*time.Minute)
	defer stop()
	plan, err := p.service.Take(ctx, who, number(r), r.PostFormValue("preview"))
	switch {
	case errors.Is(err, ErrMeanwhile):
		p.logger.WarnContext(r.Context(), "import", slog.Any("error", err))
		p.show(w, r, http.StatusConflict, ErrMeanwhile)
		return
	case errors.Is(err, ErrWrong), errors.Is(err, ErrTaken):
		p.show(w, r, http.StatusConflict, err)
		return
	case importfile.Problems(err) != nil:
		p.unread(w, r, "", importfile.Problems(err))
		return
	case err != nil:
		p.failed(w, r, err)
		return
	}
	if sess := shared.SessionFromContext(r.Context()); sess != nil {
		added, changed, same := plan.Count[New], plan.Count[Changed], plan.Count[Same]
		sess.AddFlash(shared.FlashMessage{Kind: "success", Message: fmt.Sprintf("Berkas diambil alih: %d baru, %d berubah, %d sama / The file was taken over: %d new, %d changed, %d the same", added, changed, same, added, changed, same)})
	}
	http.Redirect(w, r, address(number(r)), http.StatusSeeOther)
}

func (p *Pages) drop(w http.ResponseWriter, r *http.Request) {
	who, err := p.who(r)
	if err == nil {
		err = p.service.Drop(r.Context(), who, number(r))
	}
	if err != nil {
		p.failed(w, r, err)
		return
	}
	if sess := shared.SessionFromContext(r.Context()); sess != nil {
		sess.AddFlash(shared.FlashMessage{Kind: "success", Message: "Berkas dibuang; tidak ada yang diubah / The file was thrown away; nothing was changed"})
	}
	http.Redirect(w, r, Path, http.StatusSeeOther)
}
