package reporting

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
)

// Saved is a report that is kept. Its owner sees it, and with Shared everybody who may see its data.
type Saved struct {
	ID         int64
	Name       string
	Shared     bool
	OwnerID    int64
	Owner      string
	Version    int32 // the last one
	Shown      int32 // the one that this is
	Definition Definition
	UpdatedAt  time.Time
}

// Set is the data of the report. There is none any more when a release took it away.
func (s Saved) Set() Dataset {
	set, _ := Find(s.Definition.Dataset)
	return set
}

// Following is the version that a change makes.
func (s Saved) Following() int32 { return s.Version + 1 }

// changedBy says whether somebody may change the report: its owner, or for a shared one whoever looks after those.
func (s Saved) changedBy(who caller) bool {
	return s.OwnerID == who.UserID || s.Shared && who.may(shared.PermReportShare)
}

func readDefinition(content []byte) (def Definition, err error) {
	err = json.Unmarshal(content, &def)
	return def, err
}

// saved finds the report that an address names, in a version or as it is now. Of somebody else's that is not shared, as
// of one of another company, nobody is told that it is there.
func (p *Pages) saved(r *http.Request, who caller, version int32) (Saved, error) {
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		return Saved{}, shared.ErrNotFound
	}
	return p.report(r.Context(), who, id, version)
}

func (p *Pages) report(ctx context.Context, who caller, id int64, version int32) (Saved, error) {
	row, err := p.queries.GetSavedReport(ctx, sqlc.GetSavedReportParams{ID: id, CompanyID: who.CompanyID, UserID: who.UserID, Version: version})
	if err != nil {
		return Saved{}, err
	}
	def, err := readDefinition(row.Definition)
	return Saved{ID: row.ID, Name: row.Name, Shared: row.Shared, OwnerID: row.OwnerID, Owner: row.Owner, Version: row.Version, Shown: row.Shown, Definition: def, UpdatedAt: row.UpdatedAt.Time}, err
}

// library are the reports that somebody can open, their own first.
func (p *Pages) library(ctx context.Context, who caller) (own, others []Saved, err error) {
	rows, err := p.queries.ListSavedReports(ctx, sqlc.ListSavedReportsParams{CompanyID: who.CompanyID, UserID: who.UserID})
	if err != nil {
		return nil, nil, err
	}
	for _, row := range rows {
		def, err := readDefinition(row.Definition)
		if err != nil {
			return nil, nil, err
		}
		s := Saved{ID: row.ID, Name: row.Name, Shared: row.Shared, OwnerID: row.OwnerID, Owner: row.Owner, Version: row.Version, Shown: row.Version, Definition: def, UpdatedAt: row.UpdatedAt.Time}
		set, known := Find(def.Dataset)
		switch {
		case s.OwnerID == who.UserID:
			own = append(own, s) // also when the right to its data is gone, the page says so
		case known && set.OpenTo(who.granted):
			others = append(others, s)
		}
	}
	return own, others, nil
}

// showSaved is the page of a report. Refused is what somebody wanted to do with it and could not, and unread why it could
// not be read a moment ago, so that it is not tried again.
func (p *Pages) showSaved(w http.ResponseWriter, r *http.Request, status int, refused, unread error) {
	who, err := p.caller(r)
	if err != nil {
		p.failed(w, r, err)
		return
	}
	version, _ := strconv.ParseInt(r.URL.Query().Get("version"), 10, 32)
	report, err := p.saved(r, who, int32(version)) //nolint:gosec // 32 bits were read
	if err != nil {
		p.failed(w, r, err)
		return
	}
	versions, err := p.queries.ListSavedReportVersions(r.Context(), sqlc.ListSavedReportVersionsParams{ReportID: report.ID, CompanyID: who.CompanyID})
	if err != nil {
		p.failed(w, r, err)
		return
	}
	data := map[string]any{"Report": report, "Set": report.Set(), "Versions": versions, "Change": report.changedBy(who), "Share": who.may(shared.PermReportShare), "Send": who.may(shared.PermReportSchedule)}
	if refused != nil {
		data["Refused"] = shared.UserMessage(refused)
	}
	var result *Result
	if err = unread; err == nil {
		result, err = p.reader.Read(r.Context(), who.CompanyID, who.granted, report.Definition)
	}
	switch {
	case err == nil:
		data["Table"] = tableOf(result, report.Name, previewRows)
		data["Figures"] = figuresOf(report.Definition)
	case inWords(err):
		if errors.Is(err, ErrNotAllowed) {
			data["Change"] = report.OwnerID == who.UserID // see changesData
		}
		if data["Problem"] = shared.UserMessage(err); status == http.StatusOK && (errors.Is(err, ErrNotAllowed) || errors.Is(err, ErrBusy)) {
			status = statusOf(err)
		}
	default:
		p.failed(w, r, err)
		return
	}
	p.render(w, r, status, "saved", report.Name, data)
}

func (p *Pages) exportSaved(format Format) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		who, err := p.caller(r)
		if err != nil {
			p.failed(w, r, err)
			return
		}
		report, err := p.saved(r, who, 0)
		if err != nil {
			p.failed(w, r, err)
			return
		}
		roomToSend(w)
		file, err := p.reader.File(r.Context(), who.CompanyID, who.granted, report.Definition, report.Name, format)
		if err != nil {
			if inWords(err) {
				p.showSaved(w, r, statusOf(err), nil, err)
				return
			}
			p.failed(w, r, err)
			return
		}
		p.send(w, r, who, file, format, "saved", strconv.FormatInt(report.ID, 10))
	}
}

// posted reads the definition that a page has shown, as an address in the field "definition".
func (p *Pages) posted(r *http.Request, who caller) (Definition, error) {
	q, err := url.ParseQuery(r.PostForm.Get("definition"))
	if err != nil {
		return Definition{}, shared.NewValidationError("", "Buka laporannya lagi lalu simpan / Open the report again and then save it")
	}
	def := FromQuery(q)
	set, err := def.Check()
	if err != nil {
		return def, err
	}
	if !set.OpenTo(who.granted) {
		return def, ErrNotAllowed
	}
	return def.Remember(), nil
}

func nameOf(r *http.Request) (string, error) {
	name := strings.Join(strings.Fields(r.PostForm.Get("name")), " ")
	if name == "" || len([]rune(name)) > 120 {
		return name, shared.NewValidationError("", "Beri laporan nama, paling banyak 120 huruf / Give the report a name of at most 120 letters")
	}
	return name, nil
}

// taken says it when the owner has another report of that name.
func taken(err error) error {
	var refused *pgconn.PgError
	if errors.As(err, &refused) && refused.ConstraintName == "saved_reports_name" {
		return shared.NewValidationError("", "Pemilik laporan ini sudah memiliki laporan lain dengan nama itu / The owner has another report of that name already")
	}
	return err
}

// change does something with a report in a transaction and writes it into the audit trail. Do gets the report as it is
// after everybody who changed it before.
func (p *Pages) change(ctx context.Context, who caller, id int64, action string, do func(q *sqlc.Queries, now sqlc.LockSavedReportRow) (map[string]any, error)) error {
	return pgx.BeginFunc(ctx, p.pool, func(tx pgx.Tx) error {
		if err := shared.FirstTime(ctx, tx); err != nil {
			return err
		}
		q := p.queries.WithTx(tx)
		now, err := q.LockSavedReport(ctx, sqlc.LockSavedReportParams{ID: id, CompanyID: who.CompanyID, UserID: who.UserID})
		if err != nil {
			return err
		}
		if !(Saved{OwnerID: now.OwnerID, Shared: now.Shared}).changedBy(who) {
			return errNotYours
		}
		if err := p.changesData(ctx, q, who, id, now, action); err != nil {
			return err
		}
		meta, err := do(q, now)
		if err != nil {
			return taken(err)
		}
		return shared.RecordAudit(ctx, tx, shared.AuditLog{ActorID: who.UserID, CompanyID: who.CompanyID, Action: action, Entity: "saved_report", EntityID: strconv.FormatInt(id, 10), Meta: meta})
	})
}

// changesData refuses a change of a report to somebody who may not see its data. Its owner can still give it another name,
// stop sharing it and remove it, but whatever it shows from now on goes to others.
func (p *Pages) changesData(ctx context.Context, q *sqlc.Queries, who caller, id int64, now sqlc.LockSavedReportRow, action string) error {
	if now.OwnerID == who.UserID && action != actionRestore {
		return nil // a new definition is looked at where it is read
	}
	row, err := q.GetSavedReport(ctx, sqlc.GetSavedReportParams{ID: id, CompanyID: who.CompanyID, UserID: who.UserID})
	if err != nil {
		return err
	}
	def, err := readDefinition(row.Definition)
	if set, _ := Find(def.Dataset); err == nil && !set.OpenTo(who.granted) {
		err = ErrNotAllowed
	}
	return err
}

const actionRestore = "report.restore"

var errNotYours = shared.NewValidationError("", "Laporan ini diubah oleh pemiliknya, atau oleh orang yang boleh membagikan laporan / This report is changed by its owner, or by somebody who may share reports")

// save keeps a report that was put together.
func (p *Pages) save(w http.ResponseWriter, r *http.Request) {
	who, err := p.poster(w, r)
	if err != nil {
		return
	}
	def, err := p.posted(r, who)
	name, wrong := nameOf(r)
	if err == nil {
		err = wrong
	}
	share := r.PostForm.Get("shared") != "" && who.may(shared.PermReportShare)
	ctx := shared.OnceOnly(r, "report.save")
	var id int64
	if err == nil {
		err = pgx.BeginFunc(ctx, p.pool, func(tx pgx.Tx) error {
			if err := shared.FirstTime(ctx, tx); err != nil {
				return err
			}
			q := p.queries.WithTx(tx)
			if id, err = q.AddSavedReport(ctx, sqlc.AddSavedReportParams{CompanyID: who.CompanyID, OwnerID: who.UserID, Name: name, Shared: share}); err != nil {
				return taken(err)
			}
			if err := addVersion(ctx, q, who, id, 1, def); err != nil {
				return err
			}
			return shared.RecordAudit(ctx, tx, shared.AuditLog{ActorID: who.UserID, CompanyID: who.CompanyID, Action: "report.save", Entity: "saved_report", EntityID: strconv.FormatInt(id, 10), Meta: map[string]any{"name": name, "shared": share, "definition": def}})
		})
	}
	if err != nil {
		p.back(w, r, err)
		return
	}
	said(r, "success", "Laporan disimpan / The report was saved")
	http.Redirect(w, r, savedPath(id), http.StatusSeeOther)
}

func savedPath(id int64) string { return Path + "/saved/" + strconv.FormatInt(id, 10) }

func addVersion(ctx context.Context, q *sqlc.Queries, who caller, id int64, version int32, def Definition) error {
	content, err := json.Marshal(def)
	if err != nil {
		return err
	}
	return q.AddSavedReportVersion(ctx, sqlc.AddSavedReportVersionParams{ReportID: id, Version: version, CompanyID: who.CompanyID, Definition: content, CreatedBy: who.UserID})
}

// back shows the report that somebody was putting together again, with why it was not saved.
func (p *Pages) back(w http.ResponseWriter, r *http.Request, err error) {
	q, _ := url.ParseQuery(r.PostForm.Get("definition"))
	if _, known := Find(q.Get("dataset")); !known || !inWords(err) || errors.Is(err, ErrNotAllowed) {
		p.failed(w, r, err)
		return
	}
	r.Form = q
	p.build(w, r, http.StatusUnprocessableEntity, err, true)
}

// poster reads a form and who sends it. It has answered when there is an error.
func (p *Pages) poster(w http.ResponseWriter, r *http.Request) (caller, error) {
	if err := r.ParseForm(); err != nil {
		shared.WriteHTTPError(w, http.StatusBadRequest, "")
		return caller{}, err
	}
	who, err := p.caller(r)
	if err != nil {
		p.failed(w, r, err)
	}
	return who, err
}

// act is a form that does something with a report and goes back to its page.
func (p *Pages) act(action, message, then string, do func(r *http.Request, who caller, q *sqlc.Queries, now sqlc.LockSavedReportRow, id int64) (map[string]any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		who, err := p.poster(w, r)
		if err != nil {
			return
		}
		id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
		if err != nil {
			p.failed(w, r, shared.ErrNotFound)
			return
		}
		err = p.change(r.Context(), who, id, action, func(q *sqlc.Queries, now sqlc.LockSavedReportRow) (map[string]any, error) {
			return do(r, who, q, now, id)
		})
		if err != nil {
			if inWords(err) {
				p.showSaved(w, r, statusOf(err), err, nil)
				return
			}
			p.failed(w, r, err)
			return
		}
		said(r, "success", message)
		if then == "" {
			then = savedPath(id)
		}
		http.Redirect(w, r, then, http.StatusSeeOther)
	}
}

// seenVersion refuses a page that shows a report as it was before somebody else changed it.
func seenVersion(r *http.Request, now sqlc.LockSavedReportRow) error {
	if r.PostForm.Get("version") != strconv.Itoa(int(now.Version)) {
		return shared.ErrChangedMeanwhile
	}
	return nil
}

func (p *Pages) saveVersion(r *http.Request, who caller, q *sqlc.Queries, now sqlc.LockSavedReportRow, id int64) (map[string]any, error) {
	def, err := p.posted(r, who)
	if err == nil {
		err = seenVersion(r, now)
	}
	if err != nil {
		return nil, err
	}
	return p.nextVersion(r.Context(), q, who, now, id, def)
}

func (p *Pages) nextVersion(ctx context.Context, q *sqlc.Queries, who caller, now sqlc.LockSavedReportRow, id int64, def Definition) (map[string]any, error) {
	if err := addVersion(ctx, q, who, id, now.Version+1, def); err != nil {
		return nil, err
	}
	return map[string]any{"version": now.Version + 1, "definition": def}, q.UseSavedReportVersion(ctx, sqlc.UseSavedReportVersionParams{ID: id, CompanyID: who.CompanyID, Version: now.Version + 1})
}

// restore uses an earlier version again. It becomes the last one; nothing is taken out of the history.
func (p *Pages) restore(r *http.Request, who caller, q *sqlc.Queries, now sqlc.LockSavedReportRow, id int64) (map[string]any, error) {
	if err := seenVersion(r, now); err != nil {
		return nil, err
	}
	old, err := strconv.ParseInt(r.PostForm.Get("old"), 10, 32)
	if err != nil || old <= 0 {
		return nil, shared.ErrNotFound
	}
	was, err := q.GetSavedReport(r.Context(), sqlc.GetSavedReportParams{ID: id, CompanyID: who.CompanyID, UserID: who.UserID, Version: int32(old)})
	if err != nil {
		return nil, err
	}
	def, err := readDefinition(was.Definition)
	if err != nil {
		return nil, err
	}
	meta, err := p.nextVersion(r.Context(), q, who, now, id, def)
	if err == nil {
		meta["restored"] = old
	}
	return meta, err
}

func (p *Pages) rename(r *http.Request, who caller, q *sqlc.Queries, now sqlc.LockSavedReportRow, id int64) (map[string]any, error) {
	name, err := nameOf(r)
	if err != nil {
		return nil, err
	}
	if r.PostForm.Get("name_was") != now.Name || (r.PostForm.Get("shared_was") == "true") != now.Shared {
		return nil, shared.ErrChangedMeanwhile
	}
	share := now.Shared
	if who.may(shared.PermReportShare) {
		share = r.PostForm.Get("shared") != ""
	}
	return map[string]any{"name": name, "name_was": now.Name, "shared": share, "shared_was": now.Shared}, q.NameSavedReport(r.Context(), sqlc.NameSavedReportParams{ID: id, CompanyID: who.CompanyID, Name: name, Shared: share})
}

func (p *Pages) remove(r *http.Request, who caller, q *sqlc.Queries, now sqlc.LockSavedReportRow, id int64) (map[string]any, error) {
	if err := q.StopOwnReportSchedules(r.Context(), sqlc.StopOwnReportSchedulesParams{ReportID: id, CompanyID: who.CompanyID, OwnerID: who.UserID}); err != nil {
		return nil, err
	}
	return map[string]any{"name": now.Name}, q.RemoveSavedReport(r.Context(), sqlc.RemoveSavedReportParams{ID: id, CompanyID: who.CompanyID})
}

// figuresOf are the columns of a report whose total can stand by itself.
func figuresOf(def Definition) (out []Column) {
	set, _ := Find(def.Dataset)
	for _, c := range set.Offers() {
		if c.isNumber() && slices.Contains(def.Columns, c.Key) {
			out = append(out, c)
		}
	}
	return out
}
