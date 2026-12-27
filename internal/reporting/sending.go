package reporting

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"html"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/notifications"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
)

// How often a report is sent.
const (
	EveryDay   = "DAY"
	EveryWeek  = "WEEK"
	EveryMonth = "MONTH"
)

// Timetable says when: at a time where the business is.
type Timetable struct {
	Every    string
	Weekday  int    // of EveryWeek, 0 is Sunday
	MonthDay int    // of EveryMonth; the last day of a month that has fewer
	At       string // 05:30
}

// on is the time of the timetable on a day, if it has one then.
func (t Timetable) on(year int, month time.Month, day int) (time.Time, bool) {
	at, err := time.Parse("15:04", t.At)
	if err != nil {
		return time.Time{}, false
	}
	then := time.Date(year, month, day, at.Hour(), at.Minute(), 0, 0, shared.BusinessLocation)
	switch t.Every {
	case EveryDay:
		return then, true
	case EveryWeek:
		return then, int(then.Weekday()) == t.Weekday
	}
	last := time.Date(then.Year(), then.Month()+1, 0, 0, 0, 0, 0, shared.BusinessLocation).Day()
	return then, then.Day() == min(t.MonthDay, last)
}

// Slot is the last time that there was by now. The worker comes round every few minutes, and one that was away for longer
// catches up with this one only.
func (t Timetable) Slot(now time.Time) time.Time {
	now = now.In(shared.BusinessLocation)
	for days := range 32 {
		if at, ok := t.on(now.Year(), now.Month(), now.Day()-days); ok && !at.After(now) {
			return at
		}
	}
	return time.Time{}
}

// Next is the first time after now.
func (t Timetable) Next(now time.Time) time.Time {
	now = now.In(shared.BusinessLocation)
	for days := range 32 {
		if at, ok := t.on(now.Year(), now.Month(), now.Day()+days); ok && at.After(now) {
			return at
		}
	}
	return time.Time{}
}

// Limits of sending.
const (
	mostTries     = 5
	mostEmailed   = 5 << 20 // bytes of a file that is attached
	mostRecipient = 50
)

// Mailer sends an email.
type Mailer interface {
	SendEmail(ctx context.Context, to, subject, body string, attachment *shared.Attachment) error
}

// Files puts a file into storage that a company has connected, in the place of one of the same name.
type Files interface {
	PutFile(ctx context.Context, companyID, connectionID int64, name, contentType string, content []byte) error
}

// Notices tells people something inside the program.
type Notices interface {
	Dispatch(ctx context.Context, msg notifications.Message) error
}

// Inbox puts something into the notifications of somebody, in no other way.
type Inbox interface {
	Create(ctx context.Context, n notifications.Notification) (notifications.Notification, error)
}

// Sender makes the reports whose time has come and gives them to people. Several workers can do so at the same time: a time
// is taken once, and so is each delivery.
type Sender struct {
	Pool    *pgxpool.Pool
	Reader  *Reader
	Rights  Rights
	Notices Notices
	Inbox   Inbox
	Mail    Mailer
	Files   Files
	BaseURL string // of the application, for emails
	Actor   int64  // in whose name the program acts, for the audit trail
	Logger  *slog.Logger
}

// Waiting is a run that a worker can take.
type Waiting struct{ CompanyID, RunID int64 }

// Due makes runs of the times that have come, and returns those that wait for a worker. It also removes files that a
// company no longer keeps.
func (s *Sender) Due(ctx context.Context, now time.Time) ([]Waiting, error) {
	q := sqlc.New(s.Pool)
	tables, err := q.ListDueReportSchedules(ctx)
	if err != nil {
		return nil, err
	}
	var failed error
	for _, t := range tables {
		slot := timetable(t.Every, t.Weekday, t.MonthDay, t.RunsAt).Slot(now)
		if !slot.After(t.LastSlot.Time) {
			continue
		}
		at := pgtype.Timestamptz{Time: slot, Valid: true}
		failed = errors.Join(failed, pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
			q := sqlc.New(tx)
			took, err := q.TakeReportSlot(ctx, sqlc.TakeReportSlotParams{ID: t.ID, CompanyID: t.CompanyID, Slot: at})
			if err != nil || took == 0 {
				return err
			}
			_, err = q.AddReportRun(ctx, sqlc.AddReportRunParams{ScheduleID: t.ID, CompanyID: t.CompanyID, Slot: at})
			return err
		}))
	}
	if gone, err := q.RemoveOldReportFiles(ctx); err != nil {
		failed = errors.Join(failed, err)
	} else if gone > 0 {
		s.Logger.InfoContext(ctx, "old files of reports were removed", slog.Int64("files", gone))
	}
	rows, err := q.ListWaitingReportRuns(ctx)
	if err != nil {
		return nil, errors.Join(failed, err)
	}
	waiting := make([]Waiting, len(rows))
	for i, row := range rows {
		waiting[i] = Waiting{row.CompanyID, row.ID}
	}
	return waiting, failed
}

func timetable(every string, weekday, monthDay pgtype.Int4, at string) Timetable {
	return Timetable{Every: every, Weekday: int(weekday.Int32), MonthDay: int(monthDay.Int32), At: at}
}

// ErrNoRun is returned for a run that the company does not have.
var ErrNoRun = errors.New("reporting: the company has no such run")

// Run makes the report of a run and gives it to everybody who gets it. After an error it can be called again, and goes on
// where it stopped; a run that another worker is busy with is left to it.
func (s *Sender) Run(ctx context.Context, companyID, runID int64) error {
	q := sqlc.New(s.Pool)
	run, err := q.ClaimReportRun(ctx, sqlc.ClaimReportRunParams{ID: runID, CompanyID: companyID})
	if errors.Is(err, pgx.ErrNoRows) {
		if there, err := q.ReportRunExists(ctx, sqlc.ReportRunExistsParams{ID: runID, CompanyID: companyID}); err != nil || there {
			return err
		}
		return ErrNoRun
	}
	if err != nil {
		return err
	}
	job := &sending{Sender: s, q: q, company: companyID, run: run}
	if run.Tries > mostTries {
		err = job.giveUp(ctx)
	} else {
		err = job.do(ctx)
	}
	// What was done is written down also when the worker is told to stop.
	ctx, stop := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer stop()
	end := sqlc.EndReportRunParams{ID: runID, CompanyID: companyID, Status: "DONE"}
	switch {
	case err == nil:
	case inWords(err) && !errors.Is(err, ErrBusy):
		end.Status, end.Problem = "FAILED", shared.UserMessage(err)
		err = job.tellOwner(ctx, end.Problem)
	case run.Tries < mostTries:
		end.Status, end.Problem = "WAITING", "Dicoba lagi sebentar lagi / Tried again shortly"
	case job.file != nil:
		end.Problem = "Tidak semua yang seharusnya menerima laporan ini mendapatkannya / Not everybody who was to get this report has got it"
		err = errors.Join(err, job.tellOwner(ctx, end.Problem))
	default:
		end.Status, end.Problem = "FAILED", "Laporan ini tidak dapat dibuat atau dikirim; administrator server dapat melihat sebabnya / This report could not be made or sent; the administrator of the server can see why"
		err = errors.Join(err, job.tellOwner(ctx, end.Problem))
	}
	if end.Status == "DONE" {
		err = errors.Join(err, shared.RecordAudit(ctx, s.Pool, shared.AuditLog{ActorID: s.Actor, CompanyID: companyID, Action: "report.send", Entity: "report_run", EntityID: fmt.Sprint(runID),
			Meta: map[string]any{"file": job.name(), "format": run.Format, "by_email": run.ByEmail, "problem": end.Problem}}))
	}
	return errors.Join(err, q.EndReportRun(ctx, end))
}

// sending is one run while a worker is busy with it.
type sending struct {
	*Sender
	q       *sqlc.Queries
	company int64
	run     sqlc.ClaimReportRunRow
	set     Dataset
	def     Definition
	day     time.Time
	file    *File // what the sender sees
	partly  *File // without the rows that take another permission, once somebody gets it who does not have that
	leaves  bool  // files with names may leave the program
}

func (j *sending) name() string {
	if j.file == nil {
		return ""
	}
	return j.file.Name
}

func (j *sending) do(ctx context.Context) error {
	settings, err := j.q.GetReportSettings(ctx, j.company)
	if err != nil {
		return err
	}
	j.leaves = settings.NamesLeave
	if j.def, err = readDefinition(j.run.Definition); err != nil {
		return err
	}
	j.set, _ = Find(j.def.Dataset)
	j.day = shared.BusinessDate(j.run.Slot.Time)
	if err := j.make(ctx); err != nil {
		return err
	}
	deliveries, err := j.q.ListReportDeliveries(ctx, sqlc.ListReportDeliveriesParams{RunID: j.run.ID, CompanyID: j.company})
	if err != nil {
		return err
	}
	var failed error
	for _, d := range deliveries {
		if d.Status == "SENDING" && d.UserID.Valid { // the worker before was gone in the middle of it
			failed = errors.Join(failed, j.end(ctx, d.ID, "FAILED", "", "Program berhenti saat email dikirim; mungkin sampai, mungkin tidak / The program stopped while the email was sent; it may have arrived or not"))
			continue
		}
		if d.Status != "WAITING" && d.Status != "SENDING" {
			continue
		}
		took, err := j.q.TakeReportDelivery(ctx, sqlc.TakeReportDeliveryParams{ID: d.ID, CompanyID: j.company})
		if err != nil {
			return errors.Join(failed, err)
		}
		if took == 0 {
			continue
		}
		var emailed string
		if d.UserID.Valid {
			emailed, err = j.give(ctx, d.UserID.Int64)
		} else {
			err = j.put(ctx, d.ConnectionID.Int64)
		}
		switch {
		case err == nil:
			err = j.end(ctx, d.ID, "SENT", emailed, "")
		case inWords(err):
			err = j.end(ctx, d.ID, "REFUSED", "", shared.UserMessage(err))
		case j.run.Tries < mostTries:
			err = errors.Join(err, j.end(ctx, d.ID, "WAITING", "", ""))
		default:
			detail := "Tidak terkirim sesudah beberapa kali dicoba / Not sent after several tries"
			if d.ConnectionID.Valid { // what the provider said is without its secrets
				detail += ": " + shared.CleanText(err.Error(), 300)
			}
			err = errors.Join(err, j.end(ctx, d.ID, "FAILED", "", detail))
		}
		failed = errors.Join(failed, err)
	}
	return failed
}

func (j *sending) end(ctx context.Context, id int64, status, emailed, detail string) error {
	return j.q.EndReportDelivery(context.WithoutCancel(ctx), sqlc.EndReportDeliveryParams{ID: id, CompanyID: j.company, Status: status, Emailed: emailed, Detail: detail})
}

// reads says why somebody may not read the report now, or nothing if they may.
func (s *Sender) reads(ctx context.Context, companyID, userID int64, set Dataset) (sqlc.GetReportReaderRow, []string, error) {
	who, err := sqlc.New(s.Pool).GetReportReader(ctx, sqlc.GetReportReaderParams{ID: userID, CompanyID: companyID})
	if err != nil {
		return who, nil, err
	}
	granted, err := s.Rights(ctx, companyID, userID)
	if err == nil && (!here(who) || !MayReceive(granted, set)) {
		err = ErrNotAllowed
	}
	return who, granted, err
}

// here says whether somebody works in the company, or will again. Whoever does not hears nothing more of its reports.
func here(who sqlc.GetReportReaderRow) bool { return who.IsActive && who.WorksHere }

// MayReceive says whether somebody with these permissions may get reports of a dataset.
func MayReceive(granted []string, set Dataset) bool {
	return slices.Contains(granted, shared.PermReportRun) && set.OpenTo(granted)
}

// kept finds a file that an earlier try has made.
func (j *sending) kept(ctx context.Context, partly bool) (*File, error) {
	file, err := j.q.GetReportFile(ctx, sqlc.GetReportFileParams{RunID: j.run.ID, CompanyID: j.company, Partly: partly})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	out := &File{Name: j.run.FileName, Content: file.Content, Rows: int(file.RowCount)}
	if partly {
		out.LeftOut = j.set.Part.Name
	}
	return out, nil
}

// make reads the report with the rights of whoever sends it, once: people who are reached later get the same file.
func (j *sending) make(ctx context.Context) (err error) {
	if j.file, err = j.kept(ctx, false); err != nil {
		return err
	}
	if j.set.Part != nil {
		if j.partly, err = j.kept(ctx, true); err != nil {
			return err
		}
	}
	if j.file == nil {
		j.file = j.partly
	}
	if j.file != nil {
		return nil
	}
	switch {
	case j.run.Removed:
		return j.stop(ctx, "Laporannya sudah dihapus / The report was removed")
	case !j.run.Shared && j.run.ReportOwnerID != j.run.OwnerID:
		return j.stop(ctx, "Laporannya tidak lagi dibagikan / The report is no longer shared")
	}
	who, granted, err := j.reads(ctx, j.company, j.run.OwnerID, j.set)
	if err == nil && !slices.Contains(granted, shared.PermReportSchedule) {
		err = ErrNotAllowed
	}
	switch {
	case errors.Is(err, ErrNotAllowed) && !here(who):
		return j.stop(ctx, "Saat laporan ini akan dikirim, pengirimnya tidak memiliki akun yang terbuka atau peran di perusahaan ini / When this report was to be sent, its sender had no open account or no role in this company")
	case errors.Is(err, ErrNotAllowed):
		return j.stop(ctx, "Orang yang mengirimnya tidak lagi memiliki izin untuk itu atau untuk datanya / Whoever sends it no longer has the permission for that, or for its data")
	case err != nil:
		return err
	}
	file, err := j.Reader.FileOn(ctx, j.company, granted, j.def, j.day, j.run.ReportName, Format(j.run.Format))
	if err != nil {
		return err
	}
	j.file = file
	if file.LeftOut != "" {
		j.partly = file
	}
	return pgx.BeginFunc(ctx, j.Pool, func(tx pgx.Tx) error {
		q := sqlc.New(tx)
		if err := j.keep(ctx, q, file); err != nil {
			return err
		}
		if err := q.DescribeReportRun(ctx, sqlc.DescribeReportRunParams{ID: j.run.ID, CompanyID: j.company, RowCount: pgtype.Int4{Int32: int32(file.Rows), Valid: true}, //nolint:gosec // at most MaxRows
			PeriodFrom: pgtype.Date{Time: file.From, Valid: true}, PeriodUntil: pgtype.Date{Time: file.Until, Valid: true}, FileName: file.Name, FileSize: pgtype.Int8{Int64: int64(len(file.Content)), Valid: true}}); err != nil {
			return err
		}
		return q.AddReportDeliveries(ctx, sqlc.AddReportDeliveriesParams{RunID: j.run.ID, CompanyID: j.company})
	})
}

func (j *sending) keep(ctx context.Context, q *sqlc.Queries, file *File) error {
	return q.KeepReportFile(ctx, sqlc.KeepReportFileParams{RunID: j.run.ID, CompanyID: j.company, Partly: file.LeftOut != "", RowCount: int32(file.Rows), Content: file.Content}) //nolint:gosec // at most MaxRows
}

// fileFor is the file that somebody with these permissions gets: never more than the sender sees, nor than they may see
// themselves.
func (j *sending) fileFor(ctx context.Context, granted []string) (*File, error) {
	if j.file.LeftOut != "" || j.set.whole(granted) {
		return j.file, nil
	}
	if j.partly == nil {
		file, err := j.Reader.FileOn(ctx, j.company, j.set.Opens, j.def, j.day, j.run.ReportName, Format(j.run.Format))
		if err != nil {
			return nil, err
		}
		if err := j.keep(ctx, j.q, file); err != nil {
			return nil, err
		}
		j.partly = file
	}
	return j.partly, nil
}

// giveUp ends a run that took the program down each time: nobody knows why, but the next one would do the same. The
// timetable stops, so that this does not begin again the day after.
func (j *sending) giveUp(ctx context.Context) (err error) {
	if j.file, err = j.kept(ctx, false); err != nil {
		return err
	}
	if _, err := j.q.GiveUpReportDeliveries(ctx, sqlc.GiveUpReportDeliveriesParams{RunID: j.run.ID, CompanyID: j.company, Detail: "Program berhenti setiap kali ini dicoba / The program stopped each time that this was tried"}); err != nil {
		return err
	}
	return j.stop(ctx, fmt.Sprintf("Program berhenti %d kali saat membuat atau mengirim laporan ini; administrator server dapat mencari sebabnya, dan periode yang lebih pendek mungkin membantu / The program stopped %d times while it made or sent this report; the administrator of the server can look for the reason, and a shorter period may help", mostTries, mostTries))
}

// stop ends a timetable that cannot go on, and the run with it.
func (j *sending) stop(ctx context.Context, reason string) error {
	stopped, err := j.q.StopReportSchedule(ctx, sqlc.StopReportScheduleParams{ID: j.run.ScheduleID, CompanyID: j.company, Reason: reason})
	if err != nil {
		return err
	}
	if stopped > 0 {
		if err := shared.RecordAudit(ctx, j.Pool, shared.AuditLog{ActorID: j.Actor, CompanyID: j.company, Action: "report.schedule.stop", Entity: "report_schedule", EntityID: fmt.Sprint(j.run.ScheduleID), Meta: map[string]any{"reason": reason}}); err != nil {
			return err
		}
	}
	return shared.NewValidationError("", reason)
}

// tellOwner tells whoever sends a report that it was not made. If they are gone, those hear of it who can take the timetable
// over. A private report stays private: nobody can, and they read why when they are back.
func (j *sending) tellOwner(ctx context.Context, why string) error {
	who, err := j.q.GetReportReader(ctx, sqlc.GetReportReaderParams{ID: j.run.OwnerID, CompanyID: j.company})
	if err != nil {
		return err
	}
	switch {
	case !here(who) && j.run.Shared && !j.run.Removed:
		return j.tellOthers(ctx, who.Name)
	case !here(who):
		return j.tellReaders(ctx)
	}
	return j.Notices.Dispatch(ctx, notifications.Message{RecipientID: j.run.OwnerID, DedupeKey: fmt.Sprintf("report-run-failed:%d", j.run.ID), Type: notifications.TypeReportStopped,
		Title: "Laporan tidak terkirim / A report was not sent", Body: j.called() + "\n" + notifications.Text(why), URL: j.at(runPath(j.run.ID))})
}

// called is the name of the report, or when it is sent if somebody took it back before the run: what it is called since
// then is no business of others.
func (j *sending) called() notifications.Text {
	return cmp.Or(notifications.Plain(j.run.ReportName), j.when())
}

func (j *sending) when() notifications.Text {
	return notifications.Text(Schedule{ListReportSchedulesRow: sqlc.ListReportSchedulesRow{Every: j.run.Every, Weekday: j.run.Weekday, MonthDay: j.run.MonthDay, RunsAt: j.run.RunsAt}}.When())
}

// at is the address of a page, for people who may be at work in another company.
func (j *sending) at(path string) string { return shared.InCompany(path, j.company) }

// mostTold is how many people hear that a timetable needs somebody.
const mostTold = 10

// tellOthers tells those who can take the timetable of a shared report over that its sender is gone.
func (j *sending) tellOthers(ctx context.Context, sender string) error {
	staff, err := j.q.ListReportStaff(ctx, j.company)
	if err != nil {
		return err
	}
	who, told := notifications.Plain(sender), 0
	var failed error
	for _, person := range staff {
		granted, err := j.Rights(ctx, j.company, person.ID)
		if err != nil {
			return err
		}
		if !mayTakeOver(granted, j.set) {
			continue
		}
		failed = errors.Join(failed, j.Notices.Dispatch(ctx, notifications.Message{RecipientID: person.ID, DedupeKey: fmt.Sprintf("report-take-over:%d", j.run.ID), Type: notifications.TypeReportStopped,
			Title: "Jadwal laporan memerlukan pengirim / A timetable of a report needs a sender", Body: j.called() + "\n" + who + " tidak lagi bekerja di sini, dan laporannya tidak dikirim lagi. Anda dapat mengambil alih jadwalnya. / " + who + " no longer works here, and the report is not sent any more. You can take the timetable over.", URL: j.at(schedulePath(j.run.ScheduleID))}))
		if told++; told == mostTold {
			break
		}
	}
	if told == 0 {
		j.Logger.WarnContext(ctx, "a timetable of a report has stopped and nobody can take it over", slog.Int64("company_id", j.company), slog.Int64("schedule_id", j.run.ScheduleID))
	}
	return failed
}

// tellReaders tells those who have got a private report that it does not come any more. What it is called is not said: it
// may have another name since then, and nobody but its owner can open it.
func (j *sending) tellReaders(ctx context.Context) error {
	people, err := j.q.ListReportRecipients(ctx, sqlc.ListReportRecipientsParams{ScheduleID: j.run.ScheduleID, CompanyID: j.company})
	if err != nil {
		return err
	}
	var failed error
	for _, person := range people {
		who, err := j.q.GetReportReader(ctx, sqlc.GetReportReaderParams{ID: person.UserID, CompanyID: j.company})
		if err != nil {
			return err
		}
		last, err := j.q.LastReportFor(ctx, sqlc.LastReportForParams{ScheduleID: j.run.ScheduleID, CompanyID: j.company, UserID: person.UserID})
		if err != nil {
			return err
		}
		if last == 0 || !here(who) {
			continue
		}
		failed = errors.Join(failed, j.Notices.Dispatch(ctx, notifications.Message{RecipientID: person.UserID, DedupeKey: fmt.Sprintf("report-ended:%d:%d", j.run.ScheduleID, last), Type: notifications.TypeReportStopped,
			Title: "Sebuah laporan tidak datang lagi / A report does not come any more", Body: j.when() + "\nLaporan yang Anda terima pada waktu ini tidak dikirim lagi. / The report that you got at this time is not sent any more.", URL: j.at(Path)}))
	}
	return failed
}

func runPath(id int64) string { return fmt.Sprintf("%s/runs/%d", Path, id) }

// give tells one person that the report is there, and emails it if that is wanted. The rights are those of now: they may
// have been taken away since the timetable was made.
func (j *sending) give(ctx context.Context, user int64) (emailed string, err error) {
	who, granted, err := j.reads(ctx, j.company, user, j.set)
	if errors.Is(err, ErrNotAllowed) {
		if here(who) {
			last, failed := j.q.LastReportFor(ctx, sqlc.LastReportForParams{ScheduleID: j.run.ScheduleID, CompanyID: j.company, UserID: user})
			if failed != nil {
				return "", failed
			}
			// Told once, and again only after there was a report in between.
			if err := j.Notices.Dispatch(ctx, notifications.Message{RecipientID: user, DedupeKey: fmt.Sprintf("report-refused:%d:%d", j.run.ScheduleID, last), Type: notifications.TypeReportStopped,
				Title: "Anda tidak lagi menerima sebuah laporan / You no longer get a report", Body: j.called() + "\nIzin Anda untuk datanya, atau untuk laporan, sudah tidak ada. Mintalah kepada administrator bila Anda masih memerlukannya. / You no longer have the permission for its data, or for reports. Ask an administrator if you still need it.", URL: j.at(Path)}); err != nil {
				return "", err
			}
		}
		return "", err
	}
	if err != nil {
		return "", err
	}
	file, err := j.fileFor(ctx, granted)
	if err != nil {
		return "", err
	}
	title := "Laporan siap / A report is ready"
	if !j.run.ByEmail {
		return "", j.Notices.Dispatch(ctx, notifications.Message{RecipientID: user, DedupeKey: fmt.Sprintf("report-run:%d", j.run.ID), Type: notifications.TypeReportDelivered, Title: title, Body: j.called(), URL: j.at(runPath(j.run.ID))})
	}
	if _, err := j.Inbox.Create(ctx, notifications.Notification{RecipientID: user, DedupeKey: fmt.Sprintf("report-run:%d", j.run.ID), Type: notifications.TypeReportDelivered, Title: title, Body: string(j.called()), URL: j.at(runPath(j.run.ID))}); err != nil {
		return "", err
	}
	body := "<p>" + html.EscapeString(j.run.ReportName) + "</p>"
	if file.LeftOut != "" {
		id, en := halves(file.LeftOut)
		body += "<p>Tidak termasuk: " + id + ". / Left out: " + en + ".</p>"
	}
	link := strings.TrimRight(j.BaseURL, "/")
	if link != "" {
		link = `<p><a href="` + html.EscapeString(link+j.at(runPath(j.run.ID))) + `">Buka di Odyssey / Open in Odyssey</a></p>`
	}
	switch {
	case j.set.personal() && !j.leaves:
		body += "<p>Laporan ini menyebut nama orang, jadi filenya hanya ada di Odyssey. / This report names people, so its file is only in Odyssey.</p>"
	case len(file.Content) > mostEmailed:
		body += "<p>File ini terlalu besar untuk email dan ada di Odyssey. / This file is too large for an email and is in Odyssey.</p>"
	default:
		return "FILE", j.Mail.SendEmail(ctx, who.Email, subject(j.run.ReportName), body+"<p>Filenya terlampir. / The file is attached.</p>"+link, &shared.Attachment{Filename: file.Name, ContentType: Format(j.run.Format).ContentType(), Data: file.Content})
	}
	return "LINK", j.Mail.SendEmail(ctx, who.Email, subject(j.run.ReportName), body+link, nil)
}

func subject(name string) string { return "Laporan / Report: " + name }

// put gives the file to the storage that the company has connected. The name is the same however often it is tried.
func (j *sending) put(ctx context.Context, connection int64) error {
	if j.set.personal() && !j.leaves {
		return shared.NewValidationError("", "Laporan yang menyebut nama orang tidak keluar dari Odyssey; pengaturan laporan dapat mengizinkannya / A report that names people does not leave Odyssey; the settings of reports can allow it")
	}
	name := fmt.Sprintf("reports/%d/%s/%s", j.run.ScheduleID, j.run.Slot.Time.In(shared.BusinessLocation).Format("2006-01-02T1504"), j.file.Name)
	return j.Files.PutFile(ctx, j.company, connection, name, Format(j.run.Format).ContentType(), j.file.Content)
}
