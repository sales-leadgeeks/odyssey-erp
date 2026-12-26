package reporting

import (
	"context"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
)

// Schedule is a timetable by which a report is sent.
type Schedule struct {
	sqlc.ListReportSchedulesRow
	Next time.Time // zero while it stands still
	Set  Dataset
}

// table is when it is sent.
func (s Schedule) table() Timetable {
	return timetable(s.Every, s.Weekday, s.MonthDay, s.RunsAt)
}

// When says it in words.
func (s Schedule) When() string {
	days := []string{"Minggu / Sunday", "Senin / Monday", "Selasa / Tuesday", "Rabu / Wednesday", "Kamis / Thursday", "Jumat / Friday", "Sabtu / Saturday"}
	switch s.Every {
	case EveryWeek:
		id, en := halves(days[s.Weekday.Int32])
		return "Setiap " + id + " pukul " + s.RunsAt + " / Every " + en + " at " + s.RunsAt
	case EveryMonth:
		day := strconv.Itoa(int(s.MonthDay.Int32))
		return "Setiap bulan tanggal " + day + " pukul " + s.RunsAt + " / Every month on day " + day + " at " + s.RunsAt
	}
	return "Setiap hari pukul " + s.RunsAt + " / Every day at " + s.RunsAt
}

func (p *Pages) schedules(ctx context.Context, q *sqlc.Queries, who caller, id int64) ([]Schedule, error) {
	rows, err := q.ListReportSchedules(ctx, sqlc.ListReportSchedulesParams{CompanyID: who.CompanyID, UserID: who.UserID, Everybody: who.may(shared.PermReportShare), ID: id})
	if err != nil {
		return nil, err
	}
	out := make([]Schedule, len(rows))
	for i, row := range rows {
		out[i] = Schedule{ListReportSchedulesRow: row}
		def, err := readDefinition(row.Definition)
		if err != nil {
			return nil, err
		}
		out[i].Set, _ = Find(def.Dataset)
		if row.Active {
			out[i].Next = out[i].table().Next(time.Now())
		}
	}
	return out, nil
}

// schedule finds the one that an address names.
func (p *Pages) schedule(ctx context.Context, q *sqlc.Queries, who caller, text string) (Schedule, error) {
	id, err := strconv.ParseInt(text, 10, 64)
	if err != nil || id <= 0 {
		return Schedule{}, shared.ErrNotFound
	}
	found, err := p.schedules(ctx, q, who, id)
	if err == nil && len(found) == 0 {
		err = shared.ErrNotFound
	}
	if err != nil {
		return Schedule{}, err
	}
	return found[0], nil
}

func (p *Pages) listSchedules(w http.ResponseWriter, r *http.Request) {
	who, err := p.caller(r)
	if err != nil {
		p.failed(w, r, err)
		return
	}
	all, err := p.schedules(r.Context(), p.queries, who, 0)
	if err != nil {
		p.failed(w, r, err)
		return
	}
	p.render(w, r, http.StatusOK, "schedules", "Laporan terjadwal / Scheduled reports", map[string]any{"Schedules": all})
}

// scheduleForm is what somebody enters.
type scheduleForm struct {
	Every, Weekday, MonthDay, At, Format, Connection string
	ByEmail                                          bool
	Users                                            []string
}

func readScheduleForm(r *http.Request) scheduleForm {
	f := r.PostForm
	return scheduleForm{Every: f.Get("every"), Weekday: f.Get("weekday"), MonthDay: f.Get("month_day"), At: f.Get("at"), Format: f.Get("format"), Connection: r.PostFormValue("connection_id"), ByEmail: f.Get("by_email") != "", Users: f["user"]}
}

// Has says whether somebody is chosen.
func (f scheduleForm) Has(id int64) bool {
	return slices.Contains(f.Users, strconv.FormatInt(id, 10))
}

// valid is a form that can be saved.
type valid struct {
	weekday, monthDay pgtype.Int4
	connection        pgtype.Int8
	users             []int64
}

// check reads a form. Everybody chosen has to have the right to the data now; it is asked again each time.
func (p *Pages) check(ctx context.Context, who caller, set Dataset, f scheduleForm) (v valid, err error) {
	wrong := func(message string) (valid, error) { return v, shared.NewValidationError("", message) }
	number := func(text string, least, most int64) (pgtype.Int4, bool) {
		n, err := strconv.ParseInt(strings.TrimSpace(text), 10, 32)
		return pgtype.Int4{Int32: int32(n), Valid: true}, err == nil && n >= least && n <= most //nolint:gosec // 32 bits were read
	}
	ok := true
	switch f.Every {
	case EveryDay:
	case EveryWeek:
		v.weekday, ok = number(f.Weekday, 0, 6)
	case EveryMonth:
		v.monthDay, ok = number(f.MonthDay, 1, 31)
	default:
		ok = false
	}
	if !ok {
		return wrong("Pilih kapan laporan dikirim: setiap hari, hari dalam minggu, atau tanggal 1 sampai 31 / Choose when the report is sent: every day, a day of the week, or a day of the month from 1 to 31")
	}
	if _, err := time.Parse("15:04", f.At); err != nil {
		return wrong("Isi jam dan menit / Enter the hour and the minute")
	}
	if f.Format != string(CSV) && f.Format != string(XLSX) {
		return wrong("Pilih CSV atau XLSX / Choose CSV or XLSX")
	}
	if f.Connection != "" {
		id, _ := strconv.ParseInt(f.Connection, 10, 64)
		stores, err := p.queries.ListReportStores(ctx, who.CompanyID)
		if err != nil {
			return v, err
		}
		if !slices.ContainsFunc(stores, func(s sqlc.ListReportStoresRow) bool { return s.ID == id }) {
			return wrong("Pilih penyimpanan yang terhubung dan tidak dinonaktifkan / Choose storage that is connected and not disabled")
		}
		settings, err := p.queries.GetReportSettings(ctx, who.CompanyID)
		if err != nil {
			return v, err
		}
		if set.personal() && !settings.NamesLeave {
			return wrong("Laporan yang menyebut nama orang tidak keluar dari Odyssey; pengaturan laporan dapat mengizinkannya / A report that names people does not leave Odyssey; the settings of reports can allow it")
		}
		v.connection = pgtype.Int8{Int64: id, Valid: true}
	}
	staff, err := p.queries.ListReportStaff(ctx, who.CompanyID)
	if err != nil {
		return v, err
	}
	var not []string
	for _, person := range staff {
		if !f.Has(person.ID) {
			continue
		}
		granted, err := p.rights(ctx, who.CompanyID, person.ID)
		if err != nil {
			return v, err
		}
		if !MayReceive(granted, set) {
			not = append(not, person.Name)
		}
		v.users = append(v.users, person.ID)
	}
	switch {
	case len(not) > 0:
		names := strings.Join(not, ", ")
		return wrong("Tidak boleh melihat laporan atau datanya: " + names + " / May not see reports or this data: " + names)
	case len(v.users) != len(f.Users):
		return wrong("Pilih orang yang bekerja di perusahaan ini / Choose people who work in this company")
	case len(v.users) > mostRecipient:
		return wrong("Pilih paling banyak 50 orang / Choose at most 50 people")
	case len(v.users) == 0 && !v.connection.Valid:
		return wrong("Pilih siapa yang menerima laporan, atau penyimpanan / Choose who gets the report, or storage")
	}
	return v, nil
}

// showForm is the page of a timetable, or for none of a new one for a report.
func (p *Pages) showForm(w http.ResponseWriter, r *http.Request, status int, who caller, report Saved, now *Schedule, form scheduleForm, problem error) {
	staff, err := p.queries.ListReportStaff(r.Context(), who.CompanyID)
	if err != nil {
		p.failed(w, r, err)
		return
	}
	stores, err := p.queries.ListReportStores(r.Context(), who.CompanyID)
	if err != nil {
		p.failed(w, r, err)
		return
	}
	settings, err := p.queries.GetReportSettings(r.Context(), who.CompanyID)
	if err != nil {
		p.failed(w, r, err)
		return
	}
	set := report.Set()
	data := map[string]any{"Report": report, "Set": set, "Form": form, "Staff": staff, "Stores": stores, "LinkOnly": set.personal() && !settings.NamesLeave, "Keep": settings.KeepFilesDays}
	title := "Jadwal baru / New timetable"
	if now != nil {
		title = "Jadwal laporan / Timetable of a report"
		runs, err := p.queries.ListReportRuns(r.Context(), sqlc.ListReportRunsParams{ScheduleID: now.ID, CompanyID: who.CompanyID})
		if err != nil {
			p.failed(w, r, err)
			return
		}
		data["Schedule"], data["Runs"] = now, runs
	}
	if problem != nil {
		data["Problem"] = shared.UserMessage(problem)
	}
	p.render(w, r, status, "schedule", title, data)
}

func (p *Pages) newSchedule(w http.ResponseWriter, r *http.Request) {
	who, report, err := p.reportOf(r, r.URL.Query().Get("report_id"))
	if err != nil {
		p.failed(w, r, err)
		return
	}
	p.showForm(w, r, http.StatusOK, who, report, nil, scheduleForm{Every: EveryWeek, Weekday: "1", MonthDay: "1", At: "07:00", Format: string(XLSX), Users: []string{strconv.FormatInt(who.UserID, 10)}}, nil)
}

// reportOf finds a report that the caller may send: they see it, and its data.
func (p *Pages) reportOf(r *http.Request, text string) (caller, Saved, error) {
	who, err := p.caller(r)
	if err != nil {
		return who, Saved{}, err
	}
	id, _ := strconv.ParseInt(text, 10, 64)
	report, err := p.report(r.Context(), who, id, 0)
	if err == nil && !report.Set().OpenTo(who.granted) {
		err = ErrNotAllowed
	}
	return who, report, err
}

func (p *Pages) addSchedule(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		shared.WriteHTTPError(w, http.StatusBadRequest, "")
		return
	}
	who, report, err := p.reportOf(r, r.PostFormValue("report_id"))
	if err != nil {
		p.failed(w, r, err)
		return
	}
	form := readScheduleForm(r)
	v, err := p.check(r.Context(), who, report.Set(), form)
	ctx := shared.OnceOnly(r, "report.schedule")
	var id int64
	if err == nil {
		err = pgx.BeginFunc(ctx, p.pool, func(tx pgx.Tx) error {
			if err := shared.FirstTime(ctx, tx); err != nil {
				return err
			}
			q := p.queries.WithTx(tx)
			id, err = q.AddReportSchedule(ctx, sqlc.AddReportScheduleParams{CompanyID: who.CompanyID, ReportID: report.ID, OwnerID: who.UserID, Every: form.Every, Weekday: v.weekday, MonthDay: v.monthDay, RunsAt: form.At, Format: form.Format, ByEmail: form.ByEmail, ConnectionID: v.connection})
			if err != nil {
				return err
			}
			return saveRecipients(ctx, tx, q, who, id, "report.schedule.create", form, v)
		})
	}
	if err != nil {
		if inWords(err) {
			p.showForm(w, r, http.StatusUnprocessableEntity, who, report, nil, form, err)
			return
		}
		p.failed(w, r, err)
		return
	}
	said(r, "success", "Laporan dikirim menurut jadwal ini / The report is sent by this timetable")
	http.Redirect(w, r, schedulePath(id), http.StatusSeeOther)
}

func schedulePath(id int64) string { return Path + "/schedules/" + strconv.FormatInt(id, 10) }

func saveRecipients(ctx context.Context, tx pgx.Tx, q *sqlc.Queries, who caller, id int64, action string, form scheduleForm, v valid) error {
	if err := q.ClearReportRecipients(ctx, sqlc.ClearReportRecipientsParams{ScheduleID: id, CompanyID: who.CompanyID}); err != nil {
		return err
	}
	for _, user := range v.users {
		if err := q.AddReportRecipient(ctx, sqlc.AddReportRecipientParams{ScheduleID: id, CompanyID: who.CompanyID, UserID: user}); err != nil {
			return err
		}
	}
	return shared.RecordAudit(ctx, tx, shared.AuditLog{ActorID: who.UserID, CompanyID: who.CompanyID, Action: action, Entity: "report_schedule", EntityID: strconv.FormatInt(id, 10),
		Meta: map[string]any{"every": form.Every, "weekday": form.Weekday, "month_day": form.MonthDay, "at": form.At, "format": form.Format, "by_email": form.ByEmail, "connection_id": v.connection.Int64, "users": v.users}})
}

func (p *Pages) editSchedule(w http.ResponseWriter, r *http.Request) {
	who, now, report, err := p.scheduleOf(r)
	if err != nil {
		p.failed(w, r, err)
		return
	}
	form, err := p.formOf(r.Context(), who, now)
	if err != nil {
		p.failed(w, r, err)
		return
	}
	p.showForm(w, r, http.StatusOK, who, report, &now, form, nil)
}

func (p *Pages) formOf(ctx context.Context, who caller, now Schedule) (scheduleForm, error) {
	people, err := p.queries.ListReportRecipients(ctx, sqlc.ListReportRecipientsParams{ScheduleID: now.ID, CompanyID: who.CompanyID})
	form := scheduleForm{Every: now.Every, Weekday: strconv.Itoa(int(now.Weekday.Int32)), MonthDay: strconv.Itoa(max(1, int(now.MonthDay.Int32))), At: now.RunsAt, Format: now.Format, ByEmail: now.ByEmail}
	if now.ConnectionID.Valid {
		form.Connection = strconv.FormatInt(now.ConnectionID.Int64, 10)
	}
	for _, person := range people {
		form.Users = append(form.Users, strconv.FormatInt(person.UserID, 10))
	}
	return form, err
}

// scheduleOf finds the timetable that an address names, with its report.
func (p *Pages) scheduleOf(r *http.Request) (caller, Schedule, Saved, error) {
	who, err := p.caller(r)
	if err != nil {
		return who, Schedule{}, Saved{}, err
	}
	now, err := p.schedule(r.Context(), p.queries, who, chi.URLParam(r, "id"))
	if err != nil {
		return who, now, Saved{}, err
	}
	def, err := readDefinition(now.Definition)
	return who, now, Saved{ID: now.ReportID, Name: now.ReportName, Shared: now.Shared, OwnerID: now.OwnerID, Version: now.ReportVersion, Shown: now.ReportVersion, Definition: def}, err
}

func (p *Pages) saveSchedule(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		shared.WriteHTTPError(w, http.StatusBadRequest, "")
		return
	}
	who, now, report, err := p.scheduleOf(r)
	if err != nil {
		p.failed(w, r, err)
		return
	}
	form := readScheduleForm(r)
	v, err := p.check(r.Context(), who, report.Set(), form)
	seen, wrong := strconv.ParseInt(r.PostForm.Get("version"), 10, 32)
	if err == nil && wrong != nil {
		err = shared.ErrChangedMeanwhile
	}
	if err == nil {
		err = pgx.BeginFunc(r.Context(), p.pool, func(tx pgx.Tx) error {
			q := p.queries.WithTx(tx)
			changed, err := q.ChangeReportSchedule(r.Context(), sqlc.ChangeReportScheduleParams{ID: now.ID, CompanyID: who.CompanyID, Every: form.Every, Weekday: v.weekday, MonthDay: v.monthDay, RunsAt: form.At, Format: form.Format, ByEmail: form.ByEmail, ConnectionID: v.connection, Version: int32(seen)}) //nolint:gosec // 32 bits were read
			if err != nil {
				return err
			}
			if changed == 0 {
				return shared.ErrChangedMeanwhile
			}
			return saveRecipients(r.Context(), tx, q, who, now.ID, "report.schedule.change", form, v)
		})
	}
	if err != nil {
		if inWords(err) {
			p.showForm(w, r, http.StatusUnprocessableEntity, who, report, &now, form, err)
			return
		}
		p.failed(w, r, err)
		return
	}
	said(r, "success", "Jadwal diubah / The timetable was changed")
	http.Redirect(w, r, schedulePath(now.ID), http.StatusSeeOther)
}

// onSchedule is a button that does something with a timetable.
func (p *Pages) onSchedule(action, message string, do func(ctx context.Context, q *sqlc.Queries, who caller, now Schedule) (then string, err error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			shared.WriteHTTPError(w, http.StatusBadRequest, "")
			return
		}
		who, now, _, err := p.scheduleOf(r)
		if err != nil {
			p.failed(w, r, err)
			return
		}
		ctx := shared.OnceOnly(r, action)
		then := schedulePath(now.ID)
		err = pgx.BeginFunc(ctx, p.pool, func(tx pgx.Tx) error {
			if err := shared.FirstTime(ctx, tx); err != nil {
				return err
			}
			to, err := do(ctx, p.queries.WithTx(tx), who, now)
			if err != nil {
				return err
			}
			if to != "" {
				then = to
			}
			return shared.RecordAudit(ctx, tx, shared.AuditLog{ActorID: who.UserID, CompanyID: who.CompanyID, Action: action, Entity: "report_schedule", EntityID: strconv.FormatInt(now.ID, 10), Meta: map[string]any{"report": now.ReportName}})
		})
		switch {
		case err == nil:
			said(r, "success", message)
		case inWords(err):
			said(r, "danger", shared.UserMessage(err))
		default:
			p.failed(w, r, err)
			return
		}
		if id, ok := strings.CutPrefix(then, Path+"/runs/"); ok && err == nil && p.enqueue != nil {
			// The worker finds a run by itself when this does not work.
			run, _ := strconv.ParseInt(id, 10, 64)
			if err := p.enqueue(r.Context(), who.CompanyID, run); err != nil {
				p.logger.WarnContext(r.Context(), "a report waits for the worker to come round", slog.Any("error", err))
			}
		}
		http.Redirect(w, r, then, http.StatusSeeOther)
	}
}

func setActive(active bool) func(ctx context.Context, q *sqlc.Queries, who caller, now Schedule) (string, error) {
	return func(ctx context.Context, q *sqlc.Queries, who caller, now Schedule) (string, error) {
		return "", q.SetReportScheduleActive(ctx, sqlc.SetReportScheduleActiveParams{ID: now.ID, CompanyID: who.CompanyID, Active: active})
	}
}

func removeSchedule(ctx context.Context, q *sqlc.Queries, who caller, now Schedule) (string, error) {
	return Path + "/schedules", q.RemoveReportSchedule(ctx, sqlc.RemoveReportScheduleParams{ID: now.ID, CompanyID: who.CompanyID})
}

// runNow does not wait for the time.
func runNow(ctx context.Context, q *sqlc.Queries, who caller, now Schedule) (string, error) {
	id, err := q.AddReportRun(ctx, sqlc.AddReportRunParams{ScheduleID: now.ID, CompanyID: who.CompanyID, Slot: pgtype.Timestamptz{Time: time.Now(), Valid: true}, AskedBy: pgtype.Int8{Int64: who.UserID, Valid: true}})
	return runPath(id), err
}

// run finds the run that an address names, for somebody who gets it or looks after it, and who may still see its data.
func (p *Pages) run(r *http.Request) (caller, sqlc.GetReportRunRow, Dataset, error) {
	who, err := p.caller(r)
	if err != nil {
		return who, sqlc.GetReportRunRow{}, Dataset{}, err
	}
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		return who, sqlc.GetReportRunRow{}, Dataset{}, shared.ErrNotFound
	}
	run, err := p.queries.GetReportRun(r.Context(), sqlc.GetReportRunParams{ID: id, CompanyID: who.CompanyID, UserID: who.UserID, Everybody: who.may(shared.PermReportShare)})
	if err != nil {
		return who, run, Dataset{}, err
	}
	def, err := readDefinition(run.Definition)
	set, _ := Find(def.Dataset)
	if err == nil && !set.OpenTo(who.granted) {
		err = ErrNotAllowed
	}
	return who, run, set, err
}

func (p *Pages) showRun(w http.ResponseWriter, r *http.Request) {
	who, run, set, err := p.run(r)
	if err != nil {
		p.failed(w, r, err)
		return
	}
	data := map[string]any{"Run": run, "Set": set}
	if run.LooksAfter {
		if data["Deliveries"], err = p.queries.ListReportDeliveries(r.Context(), sqlc.ListReportDeliveriesParams{RunID: run.ID, CompanyID: who.CompanyID}); err != nil {
			p.failed(w, r, err)
			return
		}
	}
	p.render(w, r, http.StatusOK, "run", run.ReportName, data)
}

func (p *Pages) runFile(w http.ResponseWriter, r *http.Request) {
	who, run, _, err := p.run(r)
	if err != nil {
		p.failed(w, r, err)
		return
	}
	content, err := p.queries.GetReportFile(r.Context(), sqlc.GetReportFileParams{RunID: run.ID, CompanyID: who.CompanyID})
	if err == nil {
		err = shared.RecordAudit(r.Context(), p.pool, shared.AuditLog{ActorID: who.UserID, CompanyID: who.CompanyID, Action: "report.export", Entity: "report_run", EntityID: strconv.FormatInt(run.ID, 10), Meta: map[string]any{"file": run.FileName, "rows": run.RowCount.Int32}})
	}
	if err != nil {
		p.failed(w, r, err)
		return
	}
	format := CSV
	if strings.HasSuffix(run.FileName, ".xlsx") {
		format = XLSX
	}
	download(w, format, run.FileName, content)
}
