//go:build integration

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hibiken/asynq"
	"github.com/stretchr/testify/require"
	"github.com/xuri/excelize/v2"

	"github.com/odyssey-erp/odyssey-erp/internal/app"
	"github.com/odyssey-erp/odyssey-erp/internal/connectors"
	"github.com/odyssey-erp/odyssey-erp/internal/connectors/providers/awss3"
	"github.com/odyssey-erp/odyssey-erp/internal/notifications"
	"github.com/odyssey-erp/odyssey-erp/internal/platform/db"
	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	"github.com/odyssey-erp/odyssey-erp/internal/reporting"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/jobs"
)

// letter is an email that a worker sent.
type letter struct {
	To, Subject, Body string
	Attachment        *shared.Attachment
}

// postbox is where the emails of a test arrive. Down makes it refuse them.
type postbox struct {
	sync.Mutex
	letters []letter
	down    bool
}

func (p *postbox) SendEmail(_ context.Context, to, subject, body string, attachment *shared.Attachment) error {
	p.Lock()
	defer p.Unlock()
	if p.down {
		return errors.New("the mail server is away")
	}
	p.letters = append(p.letters, letter{to, subject, body, attachment})
	return nil
}

func (p *postbox) to(address string) (out []letter) {
	p.Lock()
	defer p.Unlock()
	for _, l := range p.letters {
		if l.To == address {
			out = append(out, l)
		}
	}
	return out
}

// noQueue is where notices would leave the program.
type noQueue struct{}

func (noQueue) EnqueueEmail(context.Context, notifications.Email) error { return nil }

// sender is what the worker makes of the same parts, see newReportSender in cmd/worker.
func (w *reportSuite) sender(post *postbox) *reporting.Sender {
	vault, err := shared.NewVault()
	require.NoError(w.t, err)
	registry := connectors.NewRegistry()
	registry.Register("awss3", awss3.NewAdapter(slog.New(slog.NewTextHandler(io.Discard, nil)), vault, connectors.ProviderOptions{Vault: vault, DevelopmentMode: true}))
	pool, err := db.New(context.Background(), os.Getenv("PG_DSN")) // with the clock of the business, as the worker has it
	require.NoError(w.t, err)
	w.t.Cleanup(pool.Close)
	store := notifications.NewRepository(pool)
	inbox := notifications.NewService(store)
	return &reporting.Sender{Pool: pool, Reader: reporting.NewReader(pool), Rights: app.ReportRights(rbac.NewService(rbac.NewRepository(pool)), "full"), Inbox: inbox, Notices: notifications.NewDispatcher(inbox, store, noQueue{}, nil),
		Mail: post, Files: connectors.NewService(connectors.NewRepository(pool), vault, registry), BaseURL: "https://erp.example.test/", Actor: w.id(`SELECT MIN(id) FROM users`), Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
}

// send lets a worker come round at a time and make what is due in the company of the test.
func (w *reportSuite) send(s *reporting.Sender, now time.Time) error {
	waiting, err := s.Due(context.Background(), now)
	for _, run := range waiting {
		if run.CompanyID == w.company {
			err = errors.Join(err, s.Run(context.Background(), run.CompanyID, run.RunID))
		}
	}
	return err
}

func (w *reportSuite) path(id any) string { return fmt.Sprintf("/reports/schedules/%v", id) }

// plan makes a timetable with the form of the page and returns its id, or what the page says against it.
func (w *reportSuite) plan(c *sweepClient, report string, status int, users []int64, change ...string) (int64, string) {
	w.t.Helper()
	id := report[strings.LastIndex(report, "/")+1:]
	form, found := formTo(w.t, w.get(c, "/reports/schedules/new?report_id="+id, http.StatusOK), "/reports/schedules")
	require.True(w.t, found)
	form["user"] = nil
	for _, user := range users {
		form.Add("user", strconv.FormatInt(user, 10))
	}
	form.Set("every", "DAY")
	form.Set("at", "07:00")
	for i := 0; i < len(change); i += 2 {
		if form.Del(change[i]); change[i+1] != "" {
			form.Set(change[i], change[i+1])
		}
	}
	answer := c.do(http.MethodPost, "/reports/schedules", form, nil)
	require.Equal(w.t, status, answer.Code, answer.Body)
	if status != http.StatusSeeOther {
		return 0, answer.Body.String()
	}
	made, err := strconv.ParseInt(strings.TrimPrefix(answer.Header().Get("Location"), "/reports/schedules/"), 10, 64)
	require.NoError(w.t, err)
	return made, ""
}

// at is a time where the business is, of a day in March 2026.
func at(day, hour, minute int) time.Time {
	return time.Date(2026, 3, day, hour, minute, 0, 0, shared.BusinessLocation)
}

// since says that a timetable was last looked after then: it was made in the past.
func (w *reportSuite) since(schedule int64, then time.Time) {
	w.exec(`UPDATE saved_report_schedules SET last_slot=$2 WHERE id=$1`, schedule, then)
}

func (w *reportSuite) lose(name, permission string) {
	w.exec(`DELETE FROM role_permissions rp USING permissions p WHERE p.id=rp.permission_id AND p.name=$2 AND rp.role_id=(SELECT id FROM roles WHERE name=$1)`, name+"-"+w.suffix, permission)
}

// notices are the titles in the inbox of somebody, in English.
func (w *reportSuite) notices(user int64) string {
	return w.text(`SELECT COALESCE(STRING_AGG(SPLIT_PART(title,' / ',2),', ' ORDER BY id),'') FROM notifications WHERE recipient_id=$1`, user)
}

const reportOfTheMonth = "/reports/build?dataset=sales&period=this-month&c=customer&c=net"

// TestAScheduledReportReachesPeople once for each time, however many workers there are, with the file and by right.
func TestAScheduledReportReachesPeople(t *testing.T) {
	w := newReportSuite(newHTTPSuite(t))
	other, _, _ := w.httpSuite.company("B")
	w.sold(w.customer, w.product, "IDR", "1", "2026-03-02")
	may := []string{"report.run", "finance.ar.view"}
	owner := w.httpSuite.user("owner", w.company, append(may, "report.schedule.manage", "report.share")...)
	reader := w.httpSuite.user("reader", w.company, may...)
	buyer := w.httpSuite.user("buyer", w.company, "report.run", "finance.ap.view")
	stranger := w.httpSuite.user("elsewhere", other, append(may, "report.schedule.manage", "report.share")...)
	c, r, b, elsewhere := w.signIn("owner"), w.signIn("reader"), w.signIn("buyer"), w.signIn("elsewhere")
	report := w.keep(c, reportOfTheMonth, "Penjualan / Sales")
	id := report[strings.LastIndex(report, "/")+1:]

	// Who may not send reports, and who may not get this one.
	for _, page := range []string{"/reports/build", "/reports/schedules/new"} { // without a choice they lead to where one makes it
		require.Equal(t, "/reports", c.do(http.MethodGet, page, nil, nil).Header().Get("Location"), page)
	}
	w.get(r, "/reports/schedules/new?report_id="+id, http.StatusForbidden)
	w.get(elsewhere, "/reports/schedules/new?report_id="+id, http.StatusNotFound)
	_, said := w.plan(c, report, http.StatusUnprocessableEntity, []int64{reader, buyer})
	require.Contains(t, said, "May not see reports or this data: buyer")
	_, said = w.plan(c, report, http.StatusUnprocessableEntity, []int64{stranger})
	require.Contains(t, said, "Choose people who work in this company")
	_, said = w.plan(c, report, http.StatusUnprocessableEntity, nil)
	require.Contains(t, said, "Choose who gets the report, or storage")
	_, said = w.plan(c, report, http.StatusUnprocessableEntity, []int64{reader}, "every", "MONTH", "month_day", "32")
	require.Contains(t, said, "a day of the month from 1 to 31")

	schedule, _ := w.plan(c, report, http.StatusSeeOther, []int64{owner, reader}, "by_email", "1")
	page := w.get(c, w.path(schedule), http.StatusOK)
	require.Contains(t, page, "Every day at 07:00")
	require.Contains(t, w.get(c, "/reports/schedules", http.StatusOK), w.path(schedule))
	for _, someone := range []*sweepClient{b, r} {
		w.get(someone, w.path(schedule), http.StatusForbidden)
	}
	w.get(elsewhere, w.path(schedule), http.StatusNotFound)

	// The worker was away for three days. Two come back at the same moment, and there is one run for the last time.
	w.since(schedule, at(1, 8, 0))
	post := &postbox{}
	require.NoError(t, w.send(w.sender(post), at(1, 23, 0)))
	require.Empty(t, post.letters, "it is not seven o'clock yet")
	senders := []*reporting.Sender{w.sender(post), w.sender(post), w.sender(post)}
	var group sync.WaitGroup
	for _, s := range senders {
		group.Go(func() {
			for range 3 {
				if err := w.send(s, at(4, 7, 3)); err != nil {
					t.Error(err)
				}
			}
		})
	}
	group.Wait()
	require.Equal(t, "2026-03-04 07:00 DONE 1", w.text(`SELECT STRING_AGG(TO_CHAR(slot AT TIME ZONE 'Asia/Jakarta','YYYY-MM-DD HH24:MI')||' '||status||' '||row_count,', ') FROM saved_report_runs WHERE company_id=$1`, w.company))
	run := w.text(`SELECT id::text FROM saved_report_runs WHERE company_id=$1`, w.company)
	for _, name := range []string{"owner", "reader"} {
		got := post.to(w.email(name))
		require.Len(t, got, 1, name)
		require.Equal(t, "Laporan / Report: Penjualan / Sales", got[0].Subject)
		require.Contains(t, got[0].Body, fmt.Sprintf(`href="https://erp.example.test/reports/runs/%s?company=%d"`, run, w.company))
		require.Equal(t, "sales-2026-03-31.xlsx", got[0].Attachment.Filename)
		book, err := excelize.OpenReader(bytes.NewReader(got[0].Attachment.Data))
		require.NoError(t, err)
		rows, err := book.GetRows(book.GetSheetList()[0], excelize.Options{RawCellValue: true})
		require.NoError(t, err)
		require.Equal(t, [][]string{{"1", w.text(`SELECT name FROM customers WHERE id=$1`, w.customer), "100.01", "IDR"}, {"Total / Total", "", "100.01", "IDR"}}, rows[1:], "the sales of the month of that day, not of today")
	}
	require.Equal(t, "A report is ready", w.notices(reader))
	require.Contains(t, w.get(r, "/reports/runs/"+run, http.StatusOK), "/reports/runs/"+run+"/file")
	require.NotContains(t, w.get(r, "/reports/runs/"+run, http.StatusOK), "To whom", "who else gets it is for its sender")
	require.Contains(t, w.get(c, "/reports/runs/"+run, http.StatusOK), "with the file")
	require.Equal(t, string(post.to(w.email("reader"))[0].Attachment.Data), w.get(r, "/reports/runs/"+run+"/file", http.StatusOK))
	require.EqualValues(t, 1, w.id(`SELECT COUNT(*) FROM audit_logs WHERE company_id=$1 AND action='report.export' AND entity='report_run' AND actor_id=$2`, w.company, reader))
	for _, at := range []string{"", "/file"} {
		w.get(b, "/reports/runs/"+run+at, http.StatusNotFound)
		w.get(elsewhere, "/reports/runs/"+run+at, http.StatusNotFound)
	}

	// The reader loses the right. There is no other file, also not the old one, and they are told once.
	w.lose("reader", "finance.ar.view")
	for day := 5; day <= 7; day++ {
		require.NoError(t, w.send(senders[0], at(day, 7, 1)))
	}
	require.Len(t, post.to(w.email("owner")), 4)
	require.Len(t, post.to(w.email("reader")), 1)
	require.Equal(t, "A report is ready, You no longer get a report", w.notices(reader))
	require.Equal(t, "REFUSED REFUSED REFUSED", w.text(`SELECT STRING_AGG(d.status,' ') FROM saved_report_deliveries d JOIN saved_report_runs x ON x.id=d.run_id WHERE x.schedule_id=$1 AND d.user_id=$2 AND d.status<>'SENT'`, schedule, reader))
	w.get(r, "/reports/runs/"+run+"/file", http.StatusForbidden)

	// The mail server is away: the notice is there, and the email comes later, once.
	post.down = true
	require.Error(t, w.send(senders[0], at(8, 7, 1)))
	require.Equal(t, "WAITING", w.text(`SELECT status FROM saved_report_runs WHERE company_id=$1 ORDER BY id DESC LIMIT 1`, w.company))
	post.down = false
	require.NoError(t, w.send(senders[0], at(8, 7, 6)))
	require.NoError(t, w.send(senders[0], at(8, 7, 11)))
	require.Len(t, post.to(w.email("owner")), 5)
	require.Equal(t, strings.Repeat("A report is ready, ", 4)+"A report is ready", w.notices(owner))

	// A worker that stopped in the middle: nobody knows whether the email went out, so it is not sent again.
	w.exec(`WITH x AS (UPDATE saved_report_runs SET status='RUNNING',started_at=NOW()-INTERVAL '16 minutes' WHERE id=(SELECT MAX(id) FROM saved_report_runs WHERE company_id=$1) RETURNING id)
		UPDATE saved_report_deliveries d SET status='SENDING' FROM x WHERE d.run_id=x.id AND d.user_id=$2`, w.company, owner)
	require.NoError(t, w.send(senders[0], at(8, 7, 30)))
	require.Len(t, post.to(w.email("owner")), 5)
	last := w.text(`SELECT MAX(id)::text FROM saved_report_runs WHERE company_id=$1`, w.company)
	require.Contains(t, w.get(c, "/reports/runs/"+last, http.StatusOK), "it may have arrived or not")

	// Its owner may no longer send reports: the timetable stops and says so.
	w.lose("owner", "finance.ar.view")
	require.NoError(t, w.send(senders[0], at(9, 7, 1)))
	require.Len(t, post.to(w.email("owner")), 5)
	require.Contains(t, w.notices(owner), "A report was not sent")
	require.Equal(t, "false Whoever sends it no longer has the permission for that, or for its data", w.text(`SELECT active::text||' '||SPLIT_PART(stopped,' / ',2) FROM saved_report_schedules WHERE id=$1`, schedule))
	require.NoError(t, w.send(senders[0], at(10, 7, 1)))
	require.EqualValues(t, 6, w.id(`SELECT COUNT(*) FROM saved_report_runs WHERE company_id=$1`, w.company), "nothing after that")
	require.EqualValues(t, 1, w.id(`SELECT COUNT(*) FROM audit_logs WHERE company_id=$1 AND action='report.schedule.stop'`, w.company))
}

// TestSchedulesAreChanged paused, resumed and removed, by whoever looks after them, and files go after some time.
func TestSchedulesAreChanged(t *testing.T) {
	w := newReportSuite(newHTTPSuite(t))
	w.sold(w.customer, w.product, "IDR", "1", "2026-03-02")
	all := []string{"report.run", "finance.ar.view", "report.schedule.manage"}
	owner := w.httpSuite.user("owner", w.company, all...)
	w.httpSuite.user("colleague", w.company, all...)
	w.httpSuite.user("chief", w.company, append(all, "report.share", "report.settings.manage")...)
	c, colleague, chief := w.signIn("owner"), w.signIn("colleague"), w.signIn("chief")
	schedule, _ := w.plan(c, w.keep(c, reportOfTheMonth, "Sales"), http.StatusSeeOther, []int64{owner}, "every", "MONTH", "month_day", "31", "format", "CSV")
	path := w.path(schedule)
	for _, someone := range []*sweepClient{colleague, chief} { // the report is private
		w.get(someone, path, http.StatusNotFound)
	}
	w.exec(`UPDATE saved_reports SET shared=TRUE WHERE company_id=$1`, w.company)
	w.get(colleague, path, http.StatusNotFound)
	page := w.get(chief, path, http.StatusOK)
	form, _ := formTo(t, page, path)
	late, _ := formTo(t, page, path)
	form.Set("every", "WEEK")
	form.Set("weekday", "3")
	_, said := chief.tell(path, form)
	require.Contains(t, said, "Every Wednesday at 07:00")
	answer := c.do(http.MethodPost, path, late, nil)
	require.Equal(t, http.StatusUnprocessableEntity, answer.Code)
	require.Contains(t, answer.Body.String(), "This has been changed since you opened the page")

	post := &postbox{}
	s := w.sender(post)
	press := func(action, says string) {
		t.Helper()
		form, found := formTo(t, w.get(c, path, http.StatusOK), path+action)
		require.True(t, found, action)
		_, said := c.tell(path+action, form)
		require.Contains(t, said, says)
	}
	press("/pause", "nothing is sent until somebody resumes it")
	w.since(schedule, at(1, 0, 0))
	require.NoError(t, w.send(s, at(11, 8, 0)))
	press("/resume", "Every Wednesday")
	require.Zero(t, w.id(`SELECT COUNT(*) FROM saved_report_runs WHERE company_id=$1`, w.company), "what was missed meanwhile is not sent later")
	w.since(schedule, at(5, 0, 0))
	require.NoError(t, w.send(s, at(11, 8, 0)))
	require.Empty(t, post.letters, "nobody asked for an email")
	run := w.text(`SELECT id::text FROM saved_report_runs WHERE company_id=$1`, w.company)
	require.Contains(t, w.get(c, "/reports/runs/"+run+"/file", http.StatusOK), "100.01")

	const settings = "/reports/settings"
	form, _ = formTo(t, w.get(chief, settings, http.StatusOK), settings)
	form.Set("keep_files_days", "10")
	_, said = chief.tell(settings, form)
	require.Contains(t, said, "The settings were saved")
	w.exec(`UPDATE saved_report_files SET created_at=NOW()-INTERVAL '11 days' WHERE company_id=$1`, w.company)
	require.NoError(t, w.send(s, at(11, 8, 5)))
	w.get(c, "/reports/runs/"+run+"/file", http.StatusNotFound)
	require.Contains(t, w.get(c, "/reports/runs/"+run, http.StatusOK), "Its file is no longer kept")

	press("/remove", "There is no timetable yet")
	w.get(c, "/reports/runs/"+run, http.StatusNotFound)
}

// TestAReportThatNamesPeopleIsALink until the company decides otherwise.
func TestAReportThatNamesPeopleIsALink(t *testing.T) {
	w := newReportSuite(newHTTPSuite(t))
	w.exec(`INSERT INTO hr_employees(company_id,employee_number,name,email,hire_date,status,contract_end_date) VALUES($1,'E1','Tuti Rahasia','','2020-01-01','ACTIVE','2026-04-01')`, w.company)
	owner := w.httpSuite.user("owner", w.company, "report.run", "hr.reports.view", "report.schedule.manage")
	c := w.signIn("owner")
	report := w.keep(c, "/reports/build?dataset=contract-ends", "Contracts")
	require.Contains(t, w.get(c, "/reports/schedules/new?report_id="+report[strings.LastIndex(report, "/")+1:], http.StatusOK), "its file is not attached")
	schedule, _ := w.plan(c, report, http.StatusSeeOther, []int64{owner}, "by_email", "1")
	w.since(schedule, at(1, 0, 0))
	post := &postbox{}
	s := w.sender(post)
	require.NoError(t, w.send(s, at(2, 8, 0)))
	got := post.to(w.email("owner"))
	require.Len(t, got, 1)
	require.Nil(t, got[0].Attachment)
	require.NotContains(t, got[0].Body, "Rahasia")
	require.Contains(t, got[0].Body, "This report names people, so its file is only in Odyssey")
	run := w.text(`SELECT id::text FROM saved_report_runs WHERE company_id=$1`, w.company)
	require.NotEmpty(t, w.get(c, "/reports/runs/"+run+"/file", http.StatusOK))
	w.exec(`INSERT INTO report_settings(company_id,names_leave) VALUES($1,TRUE)`, w.company)
	require.NoError(t, w.send(s, at(3, 8, 0)))
	require.NotNil(t, post.to(w.email("owner"))[1].Attachment)
}

// bucket is a stand-in for S3 on this machine.
type bucket struct {
	*httptest.Server
	sync.Mutex
	files  map[string][]byte
	puts   int
	refuse int // answers with this status
}

func newBucket(t *testing.T) *bucket {
	b := &bucket{files: map[string][]byte{}}
	b.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b.Lock()
		defer b.Unlock()
		if b.refuse != 0 {
			w.WriteHeader(b.refuse)
			_, _ = fmt.Fprintf(w, `<Error><Code>AccessDenied</Code><Message>not with %s</Message></Error>`, "very-secret-key")
			return
		}
		if r.Method == http.MethodPut {
			b.puts++
			b.files[r.URL.Path], _ = io.ReadAll(r.Body)
		}
	}))
	t.Cleanup(b.Close)
	return b
}

// TestAReportGoesToConnectedStorage: a company connects a bucket on the page of integrations, and a timetable uses it.
func TestAReportGoesToConnectedStorage(t *testing.T) {
	t.Setenv("CONNECTORS_DEVELOPMENT_MODE", "true") // the stand-in is no public address
	w := newReportSuite(newHTTPSuite(t))
	w.sold(w.customer, w.product, "IDR", "1", "2026-03-02")
	b := newBucket(t)
	w.httpSuite.user("owner", w.company, "report.run", "report.schedule.manage", "finance.ar.view", "hr.reports.view")
	w.httpSuite.user("administrator", w.company, "org.view", "org.edit")
	c, administrator := w.signIn("owner"), w.signIn("administrator")
	report := w.keep(c, reportOfTheMonth, "Sales")
	require.NotContains(t, w.get(c, "/reports/schedules/new?report_id="+report[strings.LastIndex(report, "/")+1:], http.StatusOK), "connection_id", "nothing is connected")

	const list = "/settings/integrations"
	require.Contains(t, w.get(administrator, list, http.StatusOK), "S3")
	secret, err := json.Marshal(map[string]any{"access_key_id": "AKIDEXAMPLE", "secret_access_key": "very-secret-key", "region": "ap-southeast-3", "bucket": "reports", "endpoint": b.URL, "use_path_style": true})
	require.NoError(t, err)
	administrator.tell(list, url.Values{"provider": {"awss3"}, "name": {"Arsip / Archive"}, "secret": {string(secret)}})
	connection := w.id(`SELECT id FROM connector_connections WHERE company_id=$1`, w.company)
	b.refuse = http.StatusForbidden
	administrator.tell(fmt.Sprintf("%s/%d/status", list, connection), url.Values{"status": {"healthy"}})
	require.Equal(t, "action_required", w.text(`SELECT status FROM connector_connections WHERE id=$1`, connection), "the bucket was asked")
	b.refuse = 0
	administrator.tell(fmt.Sprintf("%s/%d/status", list, connection), url.Values{"status": {"healthy"}})
	require.Equal(t, "healthy", w.text(`SELECT status FROM connector_connections WHERE id=$1`, connection))

	schedule, _ := w.plan(c, report, http.StatusSeeOther, nil, "connection_id", fmt.Sprint(connection), "format", "CSV")
	w.since(schedule, at(1, 8, 0))
	s := w.sender(&postbox{})
	b.refuse = http.StatusForbidden
	require.Error(t, w.send(s, at(2, 8, 0)))
	b.refuse = 0
	require.NoError(t, w.send(s, at(2, 8, 5)))
	require.NoError(t, w.send(s, at(2, 8, 10)))
	require.Equal(t, 1, b.puts)
	run := w.text(`SELECT id::text FROM saved_report_runs WHERE company_id=$1`, w.company)
	require.Equal(t, w.get(c, "/reports/runs/"+run+"/file", http.StatusOK), string(b.files[fmt.Sprintf("/reports/reports/%d/2026-03-02T0700/sales-2026-03-31.csv", schedule)]))
	require.Contains(t, w.get(c, "/reports/runs/"+run, http.StatusOK), "Arsip / Archive")

	// It refuses for good: after some tries the run says why, without the secret.
	b.refuse = http.StatusForbidden
	for n := range 6 {
		_ = w.send(s, at(3, 8, 5*n))
	}
	last := w.text(`SELECT MAX(id)::text FROM saved_report_runs WHERE company_id=$1`, w.company)
	page := w.get(c, "/reports/runs/"+last, http.StatusOK)
	require.Contains(t, page, "Not sent after several tries")
	require.Contains(t, page, "AccessDenied")
	require.NotContains(t, page, "very-secret-key")
	require.Contains(t, page, "Not everybody who was to get this report has got it")

	// Names of people do not go there.
	people := w.keep(c, "/reports/build?dataset=contract-ends", "Contracts")
	_, said := w.plan(c, people, http.StatusUnprocessableEntity, nil, "connection_id", fmt.Sprint(connection))
	require.Contains(t, said, "A report that names people does not leave Odyssey")
	// Nor does anything go to a connection of another company, or one that is switched off.
	other, _, _ := w.httpSuite.company("B")
	foreign := w.id(`INSERT INTO connector_connections(company_id,provider,type,name,secret_ref,status) VALUES($1,'awss3','storage','x','x','healthy') RETURNING id`, other)
	id := report[strings.LastIndex(report, "/")+1:]
	form, _ := formTo(t, w.get(c, "/reports/schedules/new?report_id="+id, http.StatusOK), "/reports/schedules")
	form.Set("connection_id", fmt.Sprint(foreign))
	require.Equal(t, http.StatusBadRequest, c.do(http.MethodPost, "/reports/schedules", form, nil).Code)
	require.Zero(t, w.id(`SELECT COUNT(*) FROM saved_report_schedules WHERE connection_id=$1`, foreign))
	administrator.tell(fmt.Sprintf("%s/%d/status", list, connection), url.Values{"status": {"disabled"}})
	_, said = w.plan(c, report, http.StatusUnprocessableEntity, nil, "connection_id", fmt.Sprint(connection))
	require.Contains(t, said, "Choose storage that is connected and not disabled")
}

// TestTheWorkerMakesReports with the queue between the page and the worker: at once when somebody presses the button, and
// nothing for a run that is named with another company.
func TestTheWorkerMakesReports(t *testing.T) {
	w := newReportSuite(newHTTPSuite(t))
	other, _, _ := w.httpSuite.company("B")
	w.sold(w.customer, w.product, "IDR", "1", "2026-03-02")
	owner := w.httpSuite.user("owner", w.company, "report.run", "report.schedule.manage", "finance.ar.view")
	c := w.signIn("owner")
	schedule, _ := w.plan(c, w.keep(c, reportOfTheMonth, "Sales"), http.StatusSeeOther, []int64{owner}, "by_email", "1")
	redis := asynq.RedisClientOpt{Addr: w.redis}
	queue := asynq.NewClient(redis)
	defer func() { _ = queue.Close() }()

	press := func() string {
		t.Helper()
		form, _ := formTo(t, w.get(c, w.path(schedule), http.StatusOK), w.path(schedule)+"/run")
		answer := c.do(http.MethodPost, w.path(schedule)+"/run", form, nil)
		require.Equal(t, http.StatusSeeOther, answer.Code, answer.Body)
		require.Contains(t, c.do(http.MethodPost, w.path(schedule)+"/run", form, nil).Header().Get("Location"), "/reports/schedules/", "the same button once")
		return strings.TrimPrefix(answer.Header().Get("Location"), "/reports/runs/")
	}
	run := press()
	require.Contains(t, w.get(c, "/reports/runs/"+run, http.StatusOK), "This report will be made shortly")
	number, err := strconv.ParseInt(run, 10, 64)
	require.NoError(t, err)
	require.NoError(t, jobs.EnqueueReportRun(t.Context(), queue, other, number))

	post := &postbox{}
	s := w.sender(post)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	worker, err := jobs.NewWorker(jobs.WorkerConfig{RedisOpts: redis, Logger: logger, Handlers: []jobs.TaskHandler{{Type: jobs.TaskReportRun, Handler: jobs.HandleReportRun(logger, s)}, {Type: jobs.TaskReportsDue, Handler: jobs.HandleReportsDue(s, queue)}}})
	require.NoError(t, err)
	ctx, stop := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() { defer close(stopped); _ = worker.Run(ctx) }()
	defer func() { stop(); <-stopped }()
	state := func(run string) string {
		return w.text(`SELECT status FROM saved_report_runs WHERE id=$1::bigint`, run)
	}
	require.Eventually(t, func() bool { return state(run) == "DONE" }, 20*time.Second, 50*time.Millisecond)
	require.Len(t, post.to(w.email("owner")), 1)
	inspector := asynq.NewInspector(redis)
	defer func() { _ = inspector.Close() }()
	require.Eventually(t, func() bool {
		archived, _ := inspector.ListArchivedTasks(jobs.QueueDefault)
		return slices.ContainsFunc(archived, func(task *asynq.TaskInfo) bool {
			return task.Type == jobs.TaskReportRun && strings.Contains(task.LastErr, "the company has no such run")
		})
	}, 20*time.Second, 50*time.Millisecond)

	// By its timetable: the time was missed, the worker comes round and puts it into the queue itself.
	w.since(schedule, time.Now().AddDate(0, 0, -3))
	_, err = queue.Enqueue(asynq.NewTask(jobs.TaskReportsDue, nil), asynq.Queue(jobs.QueueDefault))
	require.NoError(t, err)
	require.Eventually(t, func() bool { return len(post.to(w.email("owner"))) == 2 }, 20*time.Second, 50*time.Millisecond)
	require.EqualValues(t, 2, w.id(`SELECT COUNT(*) FROM saved_report_runs WHERE company_id=$1`, w.company))
}
