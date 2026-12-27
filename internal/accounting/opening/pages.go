package opening

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/importfile"
	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

// Path is where the pages are.
const Path = "/accounting/opening"

// Pages are where people fill in the opening balances, post them and undo them.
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

// MountRoutes adds the pages below /accounting, which lets those who see the ledger read and those who post change.
func (p *Pages) MountRoutes(r chi.Router) {
	r.Get("/", func(w http.ResponseWriter, r *http.Request) { p.overview(w, r, http.StatusOK, nil) })
	r.Post("/", p.do(Path, "Draf dibuat / The draft was made", func(ctx context.Context, r *http.Request, who Who) error {
		return p.service.Begin(ctx, who, dayOf(r))
	}))
	r.Post("/day", p.do(Path, "Hari disimpan / The day was saved", func(ctx context.Context, r *http.Request, who Who) error {
		return p.service.SetDay(ctx, who, versionOf(r), dayOf(r))
	}))
	r.Post("/post", p.do(Path, "Saldo awal dibukukan / The opening balances were posted", func(ctx context.Context, r *http.Request, who Who) error {
		return p.service.Post(ctx, who, versionOf(r))
	}))
	r.Post("/undo", p.do(Path, "Saldo awal dibatalkan / The opening balances were undone", func(ctx context.Context, r *http.Request, who Who) error {
		return p.service.Undo(ctx, who, r.PostFormValue("reason"))
	}))
	r.With(p.rbac.RequireAll(shared.PermOrgEdit)).Post("/one-person", p.do(Path, "Pengaturan disimpan / The setting was saved", func(ctx context.Context, r *http.Request, who Who) error {
		return p.service.LetOne(ctx, who, r.PostFormValue("one_person") == "yes")
	}))
	r.Route("/parts/{part}", func(r chi.Router) {
		r.Get("/", p.part)
		r.Get("/template", p.template)
		r.Post("/", p.put)
		r.Post("/file", p.file)
		r.Post("/remove", p.remove)
	})
}

func whoOf(r *http.Request) Who {
	identity, _ := shared.IdentityFromContext(r.Context())
	return Who{UserID: identity.UserID, CompanyID: identity.CompanyID}
}

func versionOf(r *http.Request) int {
	version, _ := strconv.Atoi(r.PostFormValue("version"))
	return version
}

func dayOf(r *http.Request) time.Time {
	day, _ := time.Parse(time.DateOnly, r.PostFormValue("day"))
	return day
}

func (p *Pages) failed(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, shared.ErrNotFound) {
		shared.WriteHTTPError(w, http.StatusNotFound, "")
		return
	}
	p.logger.ErrorContext(r.Context(), "opening balances", slog.String("path", r.URL.Path), slog.Any("error", err))
	shared.WriteHTTPError(w, http.StatusInternalServerError, "")
}

func (p *Pages) may(r *http.Request) (func(right string) bool, error) {
	granted, err := p.rbac.Granted(r)
	return func(right string) bool { return right == "" || slices.Contains(granted, right) }, err
}

func (p *Pages) render(w http.ResponseWriter, r *http.Request, status int, page, title string, data map[string]any) {
	var flash *shared.FlashMessage
	if sess := shared.SessionFromContext(r.Context()); sess != nil {
		flash = sess.PopFlash()
	}
	if err := p.templates.RenderStatus(w, "pages/accounting/"+page+".html", view.TemplateData{Title: title, CSRFToken: shared.CSRFTokenFromContext(r.Context()), Flash: flash, CurrentPath: r.URL.Path, Data: data}, status); err != nil {
		p.logger.ErrorContext(r.Context(), "opening balances page", slog.String("page", page), slog.Any("error", err))
	}
}

// known are the mistakes that a page shows with what somebody was doing.
var known = []error{ErrMeanwhile, ErrNotReady, ErrSamePair, ErrPosted, ErrThere, ErrDay, ErrReason, ErrUsed, ErrTwice, ErrFull}

func statusOf(err error) int {
	switch {
	case errors.Is(err, ErrDay), errors.Is(err, ErrReason), errors.Is(err, ErrTwice), errors.Is(err, ErrFull):
		return http.StatusUnprocessableEntity
	case errors.Is(err, ErrSamePair):
		return http.StatusForbidden
	}
	return http.StatusConflict
}

func problemOf(err error) error {
	for _, one := range known {
		if errors.Is(err, one) {
			return one
		}
	}
	return nil
}

func (p *Pages) done(w http.ResponseWriter, r *http.Request, to, message string) {
	if sess := shared.SessionFromContext(r.Context()); sess != nil {
		sess.AddFlash(shared.FlashMessage{Kind: "success", Message: message})
	}
	http.Redirect(w, r, to, http.StatusSeeOther)
}

// do carries out an action of the overview.
func (p *Pages) do(to, message string, action func(ctx context.Context, r *http.Request, who Who) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// Large openings take longer than a page may, and somebody who closes the browser does not stop them halfway.
		_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(3 * time.Minute))
		ctx, stop := context.WithTimeout(context.WithoutCancel(r.Context()), 2*time.Minute)
		defer stop()
		err := action(ctx, r, whoOf(r))
		switch problem := problemOf(err); {
		case problem != nil:
			p.logger.WarnContext(r.Context(), "opening balances", slog.Any("error", err))
			p.overview(w, r, statusOf(problem), problem)
		case err != nil:
			p.failed(w, r, err)
		default:
			p.done(w, r, to, message)
		}
	}
}

func (p *Pages) overview(w http.ResponseWriter, r *http.Request, status int, problem error) {
	who := whoOf(r)
	may, err := p.may(r)
	if err != nil {
		p.failed(w, r, err)
		return
	}
	data := map[string]any{"Edits": may(shared.PermFinanceGLEdit), "Sets": may(shared.PermFinanceGLEdit) && may(shared.PermOrgEdit)}
	if problem != nil {
		data["Problem"] = shared.UserMessage(problem)
	}
	past, err := p.service.Past(r.Context(), who.CompanyID)
	if err != nil {
		p.failed(w, r, err)
		return
	}
	data["Past"] = past
	look, err := p.service.Look(r.Context(), who.CompanyID)
	switch {
	case errors.Is(err, shared.ErrNotFound): // nobody has begun
		today := shared.BusinessToday()
		data["Suggested"] = today.AddDate(0, 0, -today.Day()).Format(time.DateOnly)
	case err != nil:
		p.failed(w, r, err)
		return
	default:
		data["Look"], data["MayPost"], data["Alone"] = look, look.MayPost(who.UserID), look.ByOneSince != nil
		if !look.Draft() {
			if data["Closed"], err = p.service.Closed(r.Context(), who.CompanyID, look.Opening); err != nil {
				p.failed(w, r, err)
				return
			}
			if data["Uses"], err = p.service.Uses(r.Context(), who.CompanyID, look.Opening); err != nil {
				p.failed(w, r, err)
				return
			}
		}
	}
	p.render(w, r, status, "opening", "Saldo awal / Opening balances", data)
}

// chosen is the part of the path, if somebody may see it.
func (p *Pages) chosen(w http.ResponseWriter, r *http.Request) (Part, bool) {
	part, there := partOf(chi.URLParam(r, "part"))
	if !there {
		shared.WriteHTTPError(w, http.StatusNotFound, "")
		return part, false
	}
	may, err := p.may(r)
	if err != nil {
		p.failed(w, r, err)
		return part, false
	}
	if !may(part.Right) {
		shared.WriteHTTPError(w, http.StatusForbidden, "")
		return part, false
	}
	return part, true
}

const pageRows = 100

func (p *Pages) part(w http.ResponseWriter, r *http.Request) {
	if part, ok := p.chosen(w, r); ok {
		p.show(w, r, http.StatusOK, part, nil, nil)
	}
}

// field is a column in the form for one row.
type field struct {
	importfile.Column
	Value string
}

// show is the page of a part. Typed is a row that was refused, and problem why, or why a file was.
func (p *Pages) show(w http.ResponseWriter, r *http.Request, status int, part Part, typed func(key string) string, problem error) {
	who := whoOf(r)
	may, err := p.may(r)
	if err != nil {
		p.failed(w, r, err)
		return
	}
	o, err := p.service.Current(r.Context(), who.CompanyID)
	if err != nil {
		p.failed(w, r, err)
		return
	}
	rows, err := p.service.Rows(r.Context(), who.CompanyID, o, part)
	if err != nil {
		p.failed(w, r, err)
		return
	}
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	pages := max(1, (len(rows)+pageRows-1)/pageRows)
	page = min(max(page, 1), pages)
	data := map[string]any{"Opening": o, "Part": part, "Path": Path + "/parts/" + part.Key, "Count": len(rows), "Rows": rows[(page-1)*pageRows : min(page*pageRows, len(rows))], "Page": page, "Pages": pages,
		"Edits": o.Draft() && may(shared.PermFinanceGLEdit), "Most": Most, "Largest": importfile.Largest >> 20}
	fields := make([]field, 0, len(part.Columns))
	for _, c := range part.Columns {
		if part.Key == "accounts" && c.Key == "name" { // that of the account
			continue
		}
		f := field{Column: c}
		if typed != nil {
			f.Value = typed(c.Key)
		}
		fields = append(fields, f)
	}
	data["Fields"] = fields
	var wrong *Wrong
	switch problems := importfile.Problems(problem); {
	case problems != nil:
		data["Problems"] = problems
	case errors.As(problem, &wrong):
		data["Wrong"], data["ByHand"] = wrong, typed != nil
	case problem != nil:
		data["Problems"] = []string{shared.UserMessage(problem)}
	}
	p.render(w, r, status, "opening_part", part.Name, data)
}

// answer shows the part again with what was wrong, or leads back to it.
func (p *Pages) answer(w http.ResponseWriter, r *http.Request, part Part, typed func(key string) string, message string, err error) {
	var wrong *Wrong
	switch problem := problemOf(err); {
	case err == nil:
		p.done(w, r, Path+"/parts/"+part.Key, message)
	case errors.As(err, &wrong) || importfile.Problems(err) != nil:
		p.show(w, r, http.StatusUnprocessableEntity, part, typed, err)
	case problem != nil:
		p.show(w, r, statusOf(problem), part, typed, problem)
	default:
		p.failed(w, r, err)
	}
}

func rowOf(columns []importfile.Column, row importfile.Row) Row {
	one := Row{Line: int64(row.Line), Values: map[string]string{}, Problems: row.Problems}
	for i, c := range columns {
		one.Values[c.Key] = row.Values[i]
	}
	return one
}

func (p *Pages) put(w http.ResponseWriter, r *http.Request) {
	part, ok := p.chosen(w, r)
	if !ok {
		return
	}
	typed := func(key string) string { return r.PostFormValue("f_" + key) }
	row := rowOf(part.Columns, importfile.Form(part.Columns, typed))
	err := p.service.Put(r.Context(), whoOf(r), part, versionOf(r), row)
	p.answer(w, r, part, typed, "Baris disimpan / The row was saved", err)
}

func (p *Pages) file(w http.ResponseWriter, r *http.Request) {
	part, ok := p.chosen(w, r)
	if !ok {
		return
	}
	file, _, err := r.FormFile("file")
	if err != nil {
		p.show(w, r, http.StatusUnprocessableEntity, part, nil, shared.NewValidationError("", "Pilih berkas CSV atau XLSX / Choose a CSV or XLSX file"))
		return
	}
	defer func() { _ = file.Close() }()
	content, err := io.ReadAll(io.LimitReader(file, importfile.Largest+1))
	if err != nil {
		p.failed(w, r, err)
		return
	}
	soon, stop := context.WithTimeout(r.Context(), 30*time.Second)
	defer stop()
	table, err := importfile.Read(soon, content, part.Columns, Most)
	if err == nil {
		rows := make([]Row, len(table.Rows))
		for i, row := range table.Rows {
			rows[i] = rowOf(part.Columns, row)
		}
		err = p.service.Replace(r.Context(), whoOf(r), part, versionOf(r), rows)
	}
	p.answer(w, r, part, nil, "Isi berkas disimpan di draf / The rows of the file are in the draft", err)
}

func (p *Pages) remove(w http.ResponseWriter, r *http.Request) {
	part, ok := p.chosen(w, r)
	if !ok {
		return
	}
	row, err := strconv.ParseInt(r.PostFormValue("row"), 10, 64)
	if err != nil && r.PostFormValue("row") != "all" {
		shared.WriteHTTPError(w, http.StatusBadRequest, "")
		return
	}
	p.answer(w, r, part, nil, "Baris dihapus / Removed", p.service.Remove(r.Context(), whoOf(r), part, versionOf(r), row))
}

func (p *Pages) template(w http.ResponseWriter, r *http.Request) {
	part, ok := p.chosen(w, r)
	if !ok {
		return
	}
	spreadsheet := r.URL.Query().Get("format") != "csv"
	kind, ending := importfile.TypeCSV, ".csv"
	if spreadsheet {
		kind, ending = importfile.TypeXLSX, ".xlsx"
	}
	var out bytes.Buffer
	if err := importfile.WriteTemplate(&out, spreadsheet, part.Columns); err != nil {
		p.failed(w, r, err)
		return
	}
	w.Header().Set("Content-Type", kind)
	w.Header().Set("Content-Disposition", `attachment; filename="odyssey-opening-`+part.Key+ending+`"`)
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(out.Bytes())
}
