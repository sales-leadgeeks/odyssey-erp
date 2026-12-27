package reporting

import (
	"cmp"
	"context"
	"errors"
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
	Next      time.Time // zero while it stands still
	Set       Dataset   // empty when whoever looks can no longer open the report
	SenderMay bool      // its sender has the rights to send it; only looked at for one that stopped
}

// table is when it is sent.
func (s Schedule) table() Timetable {
	return timetable(s.Every, s.Weekday, s.MonthDay, s.RunsAt)
}

// Orphan says whether nobody sends it any more who could: somebody else can take it over.
func (s Schedule) Orphan() bool { return s.Stopped != "" || s.SenderGone }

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
	out := make([]Schedule, 0, len(rows))
	for _, row := range rows {
		one := Schedule{ListReportSchedulesRow: row}
		if row.Opens {
			def, err := readDefinition(row.Definition)
			if err != nil {
				return nil, err
			}
			one.Set, _ = Find(def.Dataset)
		}
		if row.OwnerID != who.UserID && !who.may(shared.PermReportShare) && !one.Set.OpenTo(who.granted) {
			continue // its sender is gone, and this is nobody who could go on with it
		}
		if row.Active {
			one.Next = one.table().Next(time.Now())
		}
		out = append(out, one)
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

// check reads a form, of a timetable that there is or, for nil, of a new one. Whoever fills it in and everybody chosen have
// to have the right to the data now; it is asked again each time.
func (p *Pages) check(ctx context.Context, who caller, set Dataset, now *Schedule, f scheduleForm) (v valid, err error) {
	if !set.OpenTo(who.granted) {
		return v, ErrNotAllowed
	}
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
		// Storage gets what the sender sees. Nobody sends there what they may not see themselves.
		if now != nil && now.OwnerID != who.UserID && now.ConnectionID != v.connection && !set.whole(who.granted) {
			granted, err := p.rights(ctx, who.CompanyID, now.OwnerID)
			if err != nil {
				return v, err
			}
			if set.whole(granted) {
				name, inEnglish := halves(set.Part.Name)
				return wrong("Penyimpanan ini akan menerima data yang tidak boleh Anda lihat: " + name + " / This storage would get data that you may not see: " + inEnglish)
			}
		}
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
	if set.Part != nil {
		data["Without"] = p.without(r.Context(), who, set, now, form, staff)
	}
	if now != nil {
		title = "Jadwal laporan / Timetable of a report"
		runs, err := p.queries.ListReportRuns(r.Context(), sqlc.ListReportRunsParams{ScheduleID: now.ID, CompanyID: who.CompanyID})
		if err != nil {
			p.failed(w, r, err)
			return
		}
		data["Schedule"], data["Runs"] = now, runs
		data["Open"], data["Take"] = set.OpenTo(who.granted), now.Orphan() && now.OwnerID != who.UserID && maySend(who.granted, set)
	}
	if problem != nil {
		data["Problem"] = shared.UserMessage(problem)
	}
	p.render(w, r, status, "schedule", title, data)
}

// without are the people among those chosen who get the report without a part of its rows.
func (p *Pages) without(ctx context.Context, who caller, set Dataset, now *Schedule, form scheduleForm, staff []sqlc.ListReportStaffRow) (names []string) {
	sender := who.UserID
	if now != nil {
		sender = now.OwnerID
	}
	granted, err := p.rights(ctx, who.CompanyID, sender)
	if err != nil {
		return nil // the page says it once it can
	}
	everybody := !set.whole(granted)
	for _, person := range staff {
		if !form.Has(person.ID) {
			continue
		}
		if granted, err := p.rights(ctx, who.CompanyID, person.ID); everybody || err == nil && !set.whole(granted) {
			names = append(names, person.Name)
		}
	}
	return names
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
	report, err := p.report(r.Context(), who, id, 0) // one that is private belongs to the caller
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
	v, err := p.check(r.Context(), who, report.Set(), nil, form)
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
			p.showForm(w, r, statusOf(err), who, report, nil, form, err)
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
	if !now.Opens {
		p.render(w, r, http.StatusOK, "schedule_closed", "Jadwal laporan / Timetable of a report", map[string]any{"Schedule": now})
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
	if !now.Opens {
		return who, now, Saved{}, nil // its set opens to nobody
	}
	if now.Orphan() && !now.SenderGone {
		granted, err := p.rights(r.Context(), who.CompanyID, now.OwnerID)
		if err != nil {
			return who, now, Saved{}, err
		}
		now.SenderMay = maySend(granted, now.Set)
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
	if !now.Opens {
		p.failed(w, r, ErrNotAllowed)
		return
	}
	form := readScheduleForm(r)
	v, err := p.check(r.Context(), who, report.Set(), &now, form)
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
			p.showForm(w, r, statusOf(err), who, report, &now, form, err)
			return
		}
		p.failed(w, r, err)
		return
	}
	said(r, "success", "Jadwal diubah / The timetable was changed")
	http.Redirect(w, r, schedulePath(now.ID), http.StatusSeeOther)
}

// onSchedule is a button that does something with a timetable.
func (p *Pages) onSchedule(action, message string, do doing) http.HandlerFunc {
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
		case inWords(err) && !errors.Is(err, ErrNotAllowed):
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

type doing func(ctx context.Context, q *sqlc.Queries, who caller, now Schedule) (string, error)

// ofItsData is for what makes the data of a report leave the program: only for those who may see it. Anybody who looks
// after a timetable can pause or remove it.
func ofItsData(do doing) doing {
	return func(ctx context.Context, q *sqlc.Queries, who caller, now Schedule) (string, error) {
		if !now.Set.OpenTo(who.granted) {
			return "", ErrNotAllowed
		}
		return do(ctx, q, who, now)
	}
}

func pause(ctx context.Context, q *sqlc.Queries, who caller, now Schedule) (string, error) {
	return "", q.SetReportScheduleActive(ctx, sqlc.SetReportScheduleActiveParams{ID: now.ID, CompanyID: who.CompanyID, Active: false})
}

// resume goes on with a timetable, if its sender still may send it. Otherwise it would stop again the next time.
func resume(ctx context.Context, q *sqlc.Queries, who caller, now Schedule) (string, error) {
	if now.Orphan() && !now.SenderMay {
		return "", errSender
	}
	return "", q.SetReportScheduleActive(ctx, sqlc.SetReportScheduleActiveParams{ID: now.ID, CompanyID: who.CompanyID, Active: true})
}

var errSender = shared.NewValidationError("", "Pengirimnya tidak lagi bekerja di sini atau tidak lagi memiliki izinnya; orang yang memilikinya dapat mengambil alih jadwal ini / Its sender no longer works here or no longer has the permissions; somebody who has them can take the timetable over")

// maySend says whether somebody with these permissions may send reports of a dataset.
func maySend(granted []string, set Dataset) bool {
	return MayReceive(granted, set) && slices.Contains(granted, shared.PermReportSchedule)
}

// takeOver makes a timetable the caller's own when its sender cannot go on with it. The report is made with their rights
// from now on. A private report of somebody who is gone goes with it, or nobody could open it.
func takeOver(ctx context.Context, q *sqlc.Queries, who caller, now Schedule) (string, error) {
	switch {
	case now.OwnerID == who.UserID:
		return "", nil
	case !now.Orphan():
		return "", shared.NewValidationError("", "Jadwal ini masih dikirim oleh pemiliknya / This timetable is still sent by its owner")
	case !maySend(who.granted, now.Set):
		return "", ErrNotAllowed
	}
	if !now.Shared && now.ReportOwnerID != who.UserID {
		if err := shared.Changed(q.TakeSavedReport(ctx, sqlc.TakeSavedReportParams{ID: now.ReportID, CompanyID: who.CompanyID, UserID: who.UserID, Was: now.ReportOwnerID})); err != nil {
			return "", taken(err)
		}
	}
	changed, err := q.TakeReportSchedule(ctx, sqlc.TakeReportScheduleParams{ID: now.ID, CompanyID: who.CompanyID, UserID: who.UserID, Version: now.Version})
	if err == nil && changed == 0 {
		err = shared.ErrChangedMeanwhile
	}
	return "", err
}

func removeSchedule(ctx context.Context, q *sqlc.Queries, who caller, now Schedule) (string, error) {
	return Path + "/schedules", q.RemoveReportSchedule(ctx, sqlc.RemoveReportScheduleParams{ID: now.ID, CompanyID: who.CompanyID})
}

// betweenRuns is how long people wait before they send the same report again without its timetable: every time is an email
// for everybody who gets it.
const betweenRuns = 10 * time.Minute

// runNow does not wait for the time.
func runNow(ctx context.Context, q *sqlc.Queries, who caller, now Schedule) (string, error) {
	if now.Orphan() {
		return "", shared.NewValidationError("", "Jadwal ini berhenti; lanjutkan atau ambil alih dahulu / This timetable has stopped; resume it or take it over first")
	}
	if err := q.LockReportSchedule(ctx, sqlc.LockReportScheduleParams{ID: now.ID, CompanyID: who.CompanyID}); err != nil {
		return "", err
	}
	last, err := q.LastAskedReportRun(ctx, sqlc.LastAskedReportRunParams{ScheduleID: now.ID, CompanyID: who.CompanyID})
	if err != nil {
		return "", err
	}
	if last.Busy {
		return "", shared.NewValidationError("", "Laporan ini sedang dibuat; tunggu sampai selesai / This report is being made; wait until it is done")
	}
	if again := last.AskedAt.Time.Add(betweenRuns); time.Now().Before(again) {
		at := again.In(shared.BusinessLocation).Add(time.Minute).Format("15:04")
		return "", shared.NewValidationError("", "Laporan ini baru saja dikirim; dapat dikirim lagi pukul "+at+" / This report has just been sent; it can be sent again at "+at)
	}
	id, err := q.AddReportRun(ctx, sqlc.AddReportRunParams{ScheduleID: now.ID, CompanyID: who.CompanyID, Slot: pgtype.Timestamptz{Time: time.Now(), Valid: true}, AskedBy: pgtype.Int8{Int64: who.UserID, Valid: true}})
	return runPath(id), err
}

// Run is one of a timetable, as somebody may see it.
type Run struct {
	sqlc.GetReportRunRow
	Set    Dataset
	Kept   bool // there is a file for them
	Partly bool // it is the one without the rows that they may not see
	Closed bool // there is only one with rows that they may not see
	Rows   int32
}

// run finds the run that an address names, for somebody who gets it or looks after it, and who may still see its data.
func (p *Pages) run(r *http.Request) (caller, Run, error) {
	who, err := p.caller(r)
	if err != nil {
		return who, Run{}, err
	}
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		return who, Run{}, shared.ErrNotFound
	}
	row, err := p.queries.GetReportRun(r.Context(), sqlc.GetReportRunParams{ID: id, CompanyID: who.CompanyID, UserID: who.UserID, Everybody: who.may(shared.PermReportShare)})
	if err != nil {
		return who, Run{}, err
	}
	run := Run{GetReportRunRow: row}
	def, err := readDefinition(row.Definition)
	run.Set, _ = Find(def.Dataset)
	if err == nil && !run.Set.OpenTo(who.granted) {
		err = ErrNotAllowed
	}
	whole := row.WholeRows >= 0
	switch {
	case whole && run.Set.whole(who.granted):
		run.Kept, run.Rows = true, row.WholeRows
	case row.PartlyRows >= 0:
		run.Kept, run.Partly, run.Rows = true, true, row.PartlyRows
	case whole:
		run.Closed = true
	}
	return who, run, err
}

func (p *Pages) showRun(w http.ResponseWriter, r *http.Request) {
	who, run, err := p.run(r)
	if err != nil {
		p.failed(w, r, err)
		return
	}
	data := map[string]any{"Run": run, "Set": run.Set}
	if run.LooksAfter {
		if data["Deliveries"], err = p.queries.ListReportDeliveries(r.Context(), sqlc.ListReportDeliveriesParams{RunID: run.ID, CompanyID: who.CompanyID}); err != nil {
			p.failed(w, r, err)
			return
		}
	}
	p.render(w, r, http.StatusOK, "run", cmp.Or(run.ReportName, "Laporan / Report"), data)
}

func (p *Pages) runFile(w http.ResponseWriter, r *http.Request) {
	who, run, err := p.run(r)
	if err == nil && run.Closed {
		err = ErrNotAllowed
	}
	if err != nil {
		p.failed(w, r, err)
		return
	}
	roomToSend(w)
	file, err := p.queries.GetReportFile(r.Context(), sqlc.GetReportFileParams{RunID: run.ID, CompanyID: who.CompanyID, Partly: run.Partly})
	if err == nil {
		err = shared.RecordAudit(r.Context(), p.pool, shared.AuditLog{ActorID: who.UserID, CompanyID: who.CompanyID, Action: "report.export", Entity: "report_run", EntityID: strconv.FormatInt(run.ID, 10), Meta: map[string]any{"file": run.FileName, "rows": file.RowCount}})
	}
	if err != nil {
		p.failed(w, r, err)
		return
	}
	format := CSV
	if strings.HasSuffix(run.FileName, ".xlsx") {
		format = XLSX
	}
	download(w, format, run.FileName, file.Content)
}
