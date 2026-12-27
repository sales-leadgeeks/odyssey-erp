package reporting

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"html/template"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

// Path is where the reports are.
const Path = "/reports"

// previewRows is how many rows a page shows. Files have all of them.
const previewRows = 100

// Rights are what somebody may do in a whole company, now.
type Rights func(ctx context.Context, companyID, userID int64) ([]string, error)

// Pages are where people put reports together.
type Pages struct {
	pool      *pgxpool.Pool
	queries   *sqlc.Queries
	reader    *Reader
	rights    Rights
	logger    *slog.Logger
	templates *view.Engine
	csrf      *shared.CSRFManager
	enqueue   func(ctx context.Context, companyID, runID int64) error
}

// SetQueue lets the worker make a report as soon as somebody presses the button.
func (p *Pages) SetQueue(enqueue func(ctx context.Context, companyID, runID int64) error) {
	p.enqueue = enqueue
}

// NewPages returns the pages.
func NewPages(pool *pgxpool.Pool, reader *Reader, rights Rights, logger *slog.Logger, templates *view.Engine, csrf *shared.CSRFManager) *Pages {
	return &Pages{pool: pool, queries: sqlc.New(pool), reader: reader, rights: rights, logger: logger, templates: templates, csrf: csrf}
}

// chosen leads to the list whoever comes without having chosen what the page is about.
func chosen(what string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get(what) == "" {
				http.Redirect(w, r, Path, http.StatusSeeOther)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// MountRoutes adds the pages. Require asks for one of the permissions it is given.
func (p *Pages) MountRoutes(r chi.Router, require func(...string) func(http.Handler) http.Handler) {
	r.Group(func(r chi.Router) {
		r.Use(require(shared.PermReportRun))
		r.Get("/", p.list)
		r.With(chosen("dataset")).Get("/build", func(w http.ResponseWriter, r *http.Request) { p.build(w, r, http.StatusOK, nil, true) })
		r.Post("/saved", p.save)
		r.Get("/saved/{id}", func(w http.ResponseWriter, r *http.Request) { p.showSaved(w, r, http.StatusOK, nil, nil) })
		r.Get("/saved/{id}/export.csv", p.exportSaved(CSV))
		r.Get("/saved/{id}/export.xlsx", p.exportSaved(XLSX))
		r.Get("/saved/{id}/edit", func(w http.ResponseWriter, r *http.Request) { p.build(w, r, http.StatusOK, nil, true) })
		r.Post("/saved/{id}", p.act("report.change", "Versi baru disimpan / A new version was saved", "", p.saveVersion))
		r.Post("/saved/{id}/restore", p.act(actionRestore, "Versi ini dipakai lagi / This version is used again", "", p.restore))
		r.Post("/saved/{id}/name", p.act("report.rename", "Laporan diubah / The report was changed", "", p.rename))
		r.Post("/saved/{id}/remove", p.act("report.remove", "Laporan dihapus / The report was removed", Path, p.remove))
		r.Get("/widgets", p.listWidgets)
		r.Get("/widgets/board", p.board)
		r.Get("/widgets/{id}", p.widget)
		r.Post("/widgets", p.addWidget)
		r.Post("/widgets/{id}/move", p.moveWidget)
		r.Post("/widgets/{id}/remove", p.removeWidget)
		r.Get("/runs/{id}", p.showRun)
		r.Get("/runs/{id}/file", p.runFile)
		r.Get("/export.csv", p.export(CSV))
		r.Get("/export.xlsx", p.export(XLSX))
	})
	r.Group(func(r chi.Router) {
		r.Use(require(shared.PermReportRun), require(shared.PermReportSchedule))
		r.Get("/schedules", p.listSchedules)
		r.With(chosen("report_id")).Get("/schedules/new", p.newSchedule)
		r.Post("/schedules", p.addSchedule)
		r.Get("/schedules/{id}", p.editSchedule)
		r.Post("/schedules/{id}", p.saveSchedule)
		r.Post("/schedules/{id}/run", p.onSchedule("report.schedule.run", "Laporan segera dibuat dan dikirim / The report will be made and sent shortly", ofItsData(runNow)))
		r.Post("/schedules/{id}/pause", p.onSchedule("report.schedule.pause", "Jadwal dijeda / The timetable is paused", pause))
		r.Post("/schedules/{id}/resume", p.onSchedule("report.schedule.resume", "Jadwal berjalan lagi / The timetable goes on", ofItsData(resume)))
		r.Post("/schedules/{id}/take", p.onSchedule("report.schedule.take", "Jadwal ini sekarang milik Anda dan dikirim dengan izin Anda / This timetable is yours now, and is sent with your permissions", ofItsData(takeOver)))
		r.Post("/schedules/{id}/remove", p.onSchedule("report.schedule.remove", "Jadwal dihapus / The timetable was removed", removeSchedule))
	})
	r.Group(func(r chi.Router) {
		r.Use(require(shared.PermReportSettings))
		r.Get("/settings", func(w http.ResponseWriter, r *http.Request) { p.settings(w, r, http.StatusOK, nil, nil) })
		r.Post("/settings", p.saveSettings)
	})
}

// caller is who asks, with what they may do in the company.
type caller struct {
	shared.RequestIdentity
	granted []string
}

func (c caller) may(permission string) bool { return slices.Contains(c.granted, permission) }

func (p *Pages) caller(r *http.Request) (caller, error) {
	identity, _ := shared.IdentityFromContext(r.Context())
	granted, err := p.rights(r.Context(), identity.CompanyID, identity.UserID)
	return caller{identity, granted}, err
}

func (p *Pages) render(w http.ResponseWriter, r *http.Request, status int, page, title string, data map[string]any) {
	sess := shared.SessionFromContext(r.Context())
	token, _ := p.csrf.EnsureToken(r.Context(), sess)
	var flash *shared.FlashMessage
	if sess != nil {
		flash = sess.PopFlash()
	}
	if err := p.templates.RenderStatus(w, "pages/reports/"+page+".html", view.TemplateData{Title: title, CSRFToken: token, Flash: flash, CurrentPath: r.URL.Path, Data: data}, status); err != nil {
		p.logger.ErrorContext(r.Context(), "report page", slog.String("page", page), slog.Any("error", err))
	}
}

// failed answers what cannot be shown.
func (p *Pages) failed(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, shared.ErrNotFound) || errors.Is(err, pgx.ErrNoRows):
		shared.WriteHTTPError(w, http.StatusNotFound, "")
		return
	case errors.Is(err, ErrNotAllowed) || errors.Is(err, errNotYours):
		shared.WriteHTTPError(w, http.StatusForbidden, shared.UserMessage(err))
		return
	}
	p.logger.ErrorContext(r.Context(), "report", slog.String("path", r.URL.Path), slog.Any("error", err))
	shared.WriteHTTPError(w, http.StatusInternalServerError, "")
}

// said tells people on the next page what was done, or why it was not.
func said(r *http.Request, kind, message string) {
	if sess := shared.SessionFromContext(r.Context()); sess != nil {
		sess.AddFlash(shared.FlashMessage{Kind: kind, Message: message})
	}
}

// inWords says whether an error is meant for people: it is about what they asked for and not about the program.
func inWords(err error) bool {
	var invalid *shared.ValidationError
	return errors.As(err, &invalid) || errors.Is(err, ErrNotAllowed) || errors.Is(err, ErrBusy) || errors.Is(err, shared.ErrChangedMeanwhile) || errors.Is(err, shared.ErrSentTwice)
}

// statusOf is how a page answers with a problem that it says in words.
func statusOf(err error) int {
	switch {
	case errors.Is(err, ErrNotAllowed), errors.Is(err, errNotYours):
		return http.StatusForbidden
	case errors.Is(err, ErrBusy):
		return http.StatusServiceUnavailable
	}
	return http.StatusUnprocessableEntity
}

// datasetGroup is the data of one part of the company.
type datasetGroup struct {
	Name     string
	Datasets []Dataset
}

func groupsFor(granted []string) (groups []datasetGroup) {
	for _, d := range Datasets {
		if !d.OpenTo(granted) {
			continue
		}
		if len(groups) == 0 || groups[len(groups)-1].Name != d.Group {
			groups = append(groups, datasetGroup{Name: d.Group})
		}
		last := &groups[len(groups)-1]
		last.Datasets = append(last.Datasets, d)
	}
	return groups
}

func (p *Pages) list(w http.ResponseWriter, r *http.Request) {
	who, err := p.caller(r)
	if err != nil {
		p.failed(w, r, err)
		return
	}
	own, others, err := p.library(r.Context(), who)
	if err != nil {
		p.failed(w, r, err)
		return
	}
	p.render(w, r, http.StatusOK, "list", "Laporan / Reports", map[string]any{"Groups": groupsFor(who.granted), "Own": own, "Others": others, "Send": who.may(shared.PermReportSchedule), "Settings": who.may(shared.PermReportSettings)})
}

// choice is a column as the page offers it.
type choice struct {
	Column
	Shown    bool
	Filter   *Filter
	Filtered bool
	Choices  []Choice // of a text that is a code
}

// Choice is one value.
type Choice struct{ Value, Name string }

// CanFilter says whether rows can be chosen by the column.
func (c choice) CanFilter() bool { return c.from == nil && c.Key != rowsKey }

// IsNumber is for the page.
func (c choice) IsNumber() bool { return c.isNumber() }

func choicesOf(set Dataset, def Definition) []choice {
	var out []choice
	for _, c := range set.Offers() {
		one := choice{Column: c, Shown: slices.Contains(def.Columns, c.Key), Filter: &Filter{How: Has}}
		if at := slices.IndexFunc(def.Filters, func(f Filter) bool { return f.Column == c.Key }); at >= 0 {
			one.Filter, one.Filtered = &def.Filters[at], true
		}
		for value, name := range c.Words {
			one.Choices = append(one.Choices, Choice{value, name})
		}
		slices.SortFunc(one.Choices, func(a, b Choice) int { return strings.Compare(a.Value, b.Value) })
		out = append(out, one)
	}
	return out
}

// value is a cell on a page.
type value struct {
	Text    string
	Number  bool
	Ours    bool // a word of the program, which has two languages
	Missing bool
}

// table is a result on a page.
type table struct {
	*Result
	Body, Foot [][]value
	Name       string
}

// More is how many rows are not on the page.
func (t table) More() int { return len(t.Rows) - len(t.Body) }

func tableOf(result *Result, name string, most int) table {
	t := table{Result: result, Name: name}
	lines := func(rows [][]Cell) (out [][]value) {
		for _, row := range rows {
			line := make([]value, len(row))
			for i, c := range result.Columns {
				line[i] = shownCell(c.Column, row[i])
			}
			out = append(out, line)
		}
		return out
	}
	t.Body, t.Foot = lines(result.Rows[:min(most, len(result.Rows))]), lines(result.Totals)
	return t
}

func shownCell(c Column, cell Cell) value {
	switch {
	case cell.Some:
		return value{Text: local(cell.Number, c.decimals()), Number: true}
	case c.isNumber() || cell.Text == "":
		return value{Number: c.isNumber(), Missing: true}
	case c.Kind == Date:
		if day, err := time.Parse(time.DateOnly, cell.Text); err == nil {
			return value{Text: day.Format("02 Jan 2006")}
		}
	}
	return value{Text: c.words(cell.Text), Ours: c.Words != nil || cell.Text == FewPeople}
}

// local writes every digit of a number as people here do: 1.234.567,89.
func local(n fx.Decimal, decimals int) string {
	text := plain(n, decimals)
	sign := ""
	if strings.HasPrefix(text, "-") {
		sign, text = "-", text[1:]
	}
	digits, part, _ := strings.Cut(text, ".")
	var out strings.Builder
	for i, d := range digits {
		if i > 0 && (len(digits)-i)%3 == 0 {
			out.WriteByte('.')
		}
		out.WriteRune(d)
	}
	if part != "" {
		out.WriteString("," + part)
	}
	return sign + out.String()
}

// address is a definition in a link.
func address(def Definition) template.URL {
	return template.URL(def.Query().Encode()) //nolint:gosec // encoded here
}

// build shows a report while somebody puts it together, a new one or a saved one that is changed. Problem is why something
// else than looking did not work; if that was no fault of the report, it is shown nevertheless.
func (p *Pages) build(w http.ResponseWriter, r *http.Request, status int, problem error, show bool) {
	who, err := p.caller(r)
	if err != nil {
		p.failed(w, r, err)
		return
	}
	dataset, title := r.FormValue("dataset"), ""
	var report *Saved
	if chi.URLParam(r, "id") != "" {
		found, err := p.saved(r, who, 0)
		if err == nil && !found.changedBy(who) {
			err = errNotYours
		}
		if err != nil {
			p.failed(w, r, err)
			return
		}
		report, title, dataset = &found, found.Name, found.Definition.Dataset
	}
	set, ok := Find(dataset)
	if !ok {
		p.failed(w, r, shared.ErrNotFound)
		return
	}
	if !set.OpenTo(who.granted) {
		p.failed(w, r, ErrNotAllowed)
		return
	}
	def := set.NewDefinition()
	if report != nil {
		def = report.Definition
	}
	if r.Form.Has("period") {
		def = FromQuery(r.Form)
		def.Dataset = set.Key
	}
	data := map[string]any{"Set": set, "Def": def, "Columns": choicesOf(set, def), "Words": Words, "Problem": "", "Address": address(def), "Report": report, "Figures": figuresOf(def), "Share": who.may(shared.PermReportShare)}
	if show {
		result, err := p.reader.Read(r.Context(), who.CompanyID, who.granted, def)
		if err == nil {
			data["Table"], data["Good"] = tableOf(result, set.Name, previewRows), true
		} else if !inWords(err) {
			p.failed(w, r, err)
			return
		} else {
			problem = err
		}
	}
	if problem != nil {
		data["Problem"], data["Name"] = shared.UserMessage(problem), r.PostForm.Get("name")
		if status == http.StatusOK {
			status = statusOf(problem)
		}
	}
	p.render(w, r, status, "build", cmp.Or(title, set.Name), data)
}

// export gives a report as a file.
func (p *Pages) export(format Format) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		who, err := p.caller(r)
		if err != nil {
			p.failed(w, r, err)
			return
		}
		def := FromQuery(r.URL.Query())
		set, known := Find(def.Dataset)
		if !known {
			p.failed(w, r, shared.ErrNotFound)
			return
		}
		roomToSend(w)
		file, err := p.reader.File(r.Context(), who.CompanyID, who.granted, def, set.Name, format)
		if err != nil {
			if inWords(err) && !errors.Is(err, ErrNotAllowed) {
				p.build(w, r, statusOf(err), err, false)
				return
			}
			p.failed(w, r, err)
			return
		}
		p.send(w, r, who, file, format, "dataset", set.Key)
	}
}

// roomToSend keeps the connection open for a file: making it and sending it to somebody far away takes longer than a page.
// Where that is not possible the time for pages applies.
func roomToSend(w http.ResponseWriter) {
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(3 * time.Minute))
}

// send answers with a file and writes down who took it, also when the time for the request ran out while it was made.
func (p *Pages) send(w http.ResponseWriter, r *http.Request, who caller, file *File, format Format, entity, id string) {
	ctx, stop := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Second)
	defer stop()
	if err := shared.RecordAudit(ctx, p.pool, shared.AuditLog{ActorID: who.UserID, CompanyID: who.CompanyID, Action: "report.export", Entity: "report_" + entity, EntityID: id,
		Meta: map[string]any{"format": string(format), "rows": file.Rows, "from": file.From.Format(time.DateOnly), "until": file.Until.Format(time.DateOnly), "definition": file.Definition, "left_out": file.LeftOut}}); err != nil {
		p.failed(w, r, err)
		return
	}
	download(w, format, file.Name, file.Content)
}

func download(w http.ResponseWriter, format Format, name string, content []byte) {
	w.Header().Set("Content-Type", format.ContentType())
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
	w.Header().Set("Content-Length", strconv.Itoa(len(content)))
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(content)
}

// settingsForm is what somebody enters about the reports of the company.
type settingsForm struct {
	Smallest, Keep string
	NamesLeave     bool
}

func formOfSettings(s sqlc.GetReportSettingsRow) settingsForm {
	return settingsForm{Smallest: strconv.Itoa(int(s.SmallestGroup)), Keep: strconv.Itoa(int(s.KeepFilesDays)), NamesLeave: s.NamesLeave}
}

func (f settingsForm) String() string {
	return fmt.Sprintf("%s %s %t", f.Smallest, f.Keep, f.NamesLeave)
}

func (p *Pages) settings(w http.ResponseWriter, r *http.Request, status int, entered *settingsForm, problem error) {
	identity, _ := shared.IdentityFromContext(r.Context())
	now, err := p.queries.GetReportSettings(r.Context(), identity.CompanyID)
	if err != nil {
		p.failed(w, r, err)
		return
	}
	form := formOfSettings(now)
	data := map[string]any{"Was": form.String(), "Form": form}
	if entered != nil {
		data["Form"] = *entered
	}
	if problem != nil {
		data["Problem"] = shared.UserMessage(problem)
	}
	p.render(w, r, status, "settings", "Pengaturan laporan / Report settings", data)
}

func (p *Pages) saveSettings(w http.ResponseWriter, r *http.Request) {
	identity, _ := shared.IdentityFromContext(r.Context())
	if err := r.ParseForm(); err != nil {
		shared.WriteHTTPError(w, http.StatusBadRequest, "")
		return
	}
	form := settingsForm{Smallest: strings.TrimSpace(r.PostForm.Get("smallest_group")), Keep: strings.TrimSpace(r.PostForm.Get("keep_files_days")), NamesLeave: r.PostForm.Get("names_leave") != ""}
	smallest, err := strconv.ParseInt(form.Smallest, 10, 32)
	if err != nil || smallest < 1 || smallest > 100 {
		p.settings(w, r, http.StatusUnprocessableEntity, &form, shared.NewValidationError("", "Tulis jumlah orang dari 1 sampai 100 / Enter a number of people from 1 to 100"))
		return
	}
	keep, err := strconv.ParseInt(form.Keep, 10, 32)
	if err != nil || keep < 1 || keep > 366 {
		p.settings(w, r, http.StatusUnprocessableEntity, &form, shared.NewValidationError("", "Simpan file 1 sampai 366 hari / Keep files for 1 to 366 days"))
		return
	}
	err = pgx.BeginFunc(r.Context(), p.pool, func(tx pgx.Tx) error {
		q := p.queries.WithTx(tx)
		if err := q.LockCompanyReports(r.Context(), identity.CompanyID); err != nil {
			return err
		}
		now, err := q.GetReportSettings(r.Context(), identity.CompanyID)
		if err != nil {
			return err
		}
		was := formOfSettings(now).String()
		if r.PostForm.Get("was") != was {
			return shared.ErrChangedMeanwhile
		}
		if err := q.SaveReportSettings(r.Context(), sqlc.SaveReportSettingsParams{CompanyID: identity.CompanyID, SmallestGroup: int32(smallest), NamesLeave: form.NamesLeave, KeepFilesDays: int32(keep), UpdatedBy: pgtype.Int8{Int64: identity.UserID, Valid: true}}); err != nil {
			return err
		}
		return shared.RecordAudit(r.Context(), tx, shared.AuditLog{ActorID: identity.UserID, CompanyID: identity.CompanyID, Action: "report.settings", Entity: "report_settings", EntityID: strconv.FormatInt(identity.CompanyID, 10),
			Meta: map[string]any{"smallest_group": smallest, "names_leave": form.NamesLeave, "keep_files_days": keep, "smallest_group_was": now.SmallestGroup, "names_leave_was": now.NamesLeave, "keep_files_days_was": now.KeepFilesDays}})
	})
	if err != nil {
		if inWords(err) {
			p.settings(w, r, http.StatusConflict, nil, err)
			return
		}
		p.failed(w, r, err)
		return
	}
	said(r, "success", "Pengaturan disimpan / The settings were saved")
	http.Redirect(w, r, Path+"/settings", http.StatusSeeOther)
}
