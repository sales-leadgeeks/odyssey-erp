//go:build integration

package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/reporting"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// share is what the owner of a report does on its page.
func (w *reportSuite) share(c *sweepClient, report, name string, shared bool) {
	w.t.Helper()
	form, found := formTo(w.t, w.get(c, report, http.StatusOK), report+"/name")
	require.True(w.t, found)
	form.Set("name", name)
	form.Del("shared")
	if shared {
		form.Set("shared", "1")
	}
	answer := c.do(http.MethodPost, report+"/name", form, nil)
	require.Equal(w.t, http.StatusSeeOther, answer.Code, answer.Body)
}

func (w *reportSuite) post(c *sweepClient, path string, form url.Values, want int) string {
	w.t.Helper()
	answer := c.do(http.MethodPost, path, form, nil)
	require.Equal(w.t, want, answer.Code, "%s: %.300s", path, answer.Body)
	return answer.Body.String()
}

// TestATimetableIsChangedByWhoMaySeeItsData: somebody who looks after shared reports, but may not see sales, connects a
// bucket of their own and tries every way in which the report of another could get there.
func TestATimetableIsChangedByWhoMaySeeItsData(t *testing.T) {
	t.Setenv("CONNECTORS_DEVELOPMENT_MODE", "true")
	w := newReportSuite(newHTTPSuite(t))
	w.sold(w.customer, w.product, "IDR", "1", "2026-03-02")
	owner := w.httpSuite.user("owner", w.company, "report.run", "report.share", "report.schedule.manage", "finance.ar.view")
	w.httpSuite.user("keeper", w.company, "report.run", "report.share", "report.schedule.manage", "org.edit", "finance.ap.view")
	c, k := w.signIn("owner"), w.signIn("keeper")
	report := w.keep(c, reportOfTheMonth, "Sales", "shared", "1")
	schedule, _ := w.plan(c, report, http.StatusSeeOther, []int64{owner}, "format", "CSV")
	bucket := w.id(`INSERT INTO connector_connections(company_id,provider,type,name,secret_ref,status) VALUES($1,'awss3','storage','Mine','x','healthy') RETURNING id`, w.company)
	state := func() string {
		return w.text(`SELECT s.version||' '||s.active||' '||COALESCE(s.connection_id::text,'nowhere')||' '||r.name||' '||r.shared||' '||r.version||' '||(r.removed_at IS NULL)||' '||(SELECT COUNT(*) FROM saved_report_runs x WHERE x.schedule_id=s.id)
			FROM saved_report_schedules s JOIN saved_reports r ON r.id=s.report_id WHERE s.id=$1`, schedule)
	}
	path, before := w.path(schedule), state()

	page := w.get(k, path, http.StatusOK)
	require.Contains(t, page, "You do not have the permission for the data of this report")
	for _, action := range []string{"", "/run"} {
		_, offered := formTo(t, page, path+action)
		require.False(t, offered, action)
	}
	w.post(k, path, url.Values{"version": {"1"}, "every": {"DAY"}, "at": {"07:00"}, "format": {"CSV"}, "connection_id": {fmt.Sprint(bucket)}}, http.StatusForbidden)
	w.post(k, path, url.Values{"version": {"1"}, "every": {"DAY"}, "at": {"07:00"}, "format": {"CSV"}, "user": {fmt.Sprint(owner)}}, http.StatusForbidden)
	w.post(k, path+"/run", nil, http.StatusForbidden)
	w.post(k, path+"/take", nil, http.StatusForbidden)
	w.post(k, "/reports/schedules", url.Values{"report_id": {report[strings.LastIndex(report, "/")+1:]}, "every": {"DAY"}, "at": {"07:00"}, "format": {"CSV"}, "connection_id": {fmt.Sprint(bucket)}}, http.StatusForbidden)
	w.post(k, report+"/name", url.Values{"name": {"Mine"}, "name_was": {"Sales"}, "shared_was": {"true"}, "shared": {"1"}}, http.StatusForbidden)
	w.post(k, report+"/restore", url.Values{"version": {"1"}, "old": {"1"}}, http.StatusForbidden)
	w.post(k, report+"/remove", nil, http.StatusForbidden)
	w.post(k, report, url.Values{"version": {"1"}, "definition": {"dataset=purchases&period=this-month&c=supplier&c=net"}}, http.StatusForbidden)
	require.Equal(t, before, state())

	// They look after it all the same: what sends nothing is theirs to do, and what sends something is not.
	form, _ := formTo(t, page, path+"/pause")
	w.post(k, path+"/pause", form, http.StatusSeeOther)
	w.post(k, path+"/resume", nil, http.StatusForbidden)
	require.Contains(t, state(), "2 false nowhere Sales")
	// With the right to the data they may.
	w.exec(`INSERT INTO role_permissions(role_id,permission_id) SELECT r.id,p.id FROM roles r, permissions p WHERE r.name=$1 AND p.name='finance.ar.view'`, "keeper-"+w.suffix)
	form, offered := formTo(t, w.get(k, path, http.StatusOK), path+"/resume")
	require.True(t, offered)
	w.post(k, path+"/resume", form, http.StatusSeeOther)
	require.Contains(t, state(), "3 true nowhere Sales")

	// Whoever owns a report and loses the right to its data can still take it back, and changes nothing that others get.
	form, _ = formTo(t, w.get(c, report+"/edit", http.StatusOK), report)
	w.post(c, report, form, http.StatusSeeOther)
	w.lose("owner", "finance.ar.view")
	w.post(c, report+"/restore", url.Values{"version": {"2"}, "old": {"1"}}, http.StatusForbidden)
	w.post(c, path+"/run", nil, http.StatusForbidden)
	w.post(c, report+"/name", url.Values{"name": {"Sales"}, "name_was": {"Sales"}, "shared_was": {"true"}}, http.StatusSeeOther)
	require.Contains(t, state(), "Sales false 2 true 0")
	w.post(c, report+"/remove", nil, http.StatusSeeOther)
	require.Contains(t, state(), "4 false nowhere Sales false 2 false 0", "and their own timetable of it stops")
}

// till is a ticket at the till with one line.
func (w *reportSuite) till(cashier int64, day, price string) {
	terminal := w.id(`INSERT INTO pos_terminals(company_id,code,name) VALUES($1,$2||nextval('pos_terminals_id_seq'),'T') RETURNING id`, w.company, "T"+w.suffix)
	session := w.id(`INSERT INTO pos_sessions(company_id,terminal_id,cashier_id) VALUES($1,$2,$3) RETURNING id`, w.company, terminal, cashier)
	ticket := w.id(`INSERT INTO pos_tickets(company_id,session_id,number,status,completed_at,created_at,currency,created_by) VALUES($1,$2,'K-'||nextval('pos_tickets_id_seq'),'COMPLETED',$3::date,$3::date,'IDR',$4) RETURNING id`, w.company, session, day, cashier)
	w.exec(`INSERT INTO pos_ticket_lines(ticket_id,product_id,quantity,unit_price) VALUES($1,$2,1,$3::numeric)`, ticket, w.product, price)
}

const salesByKind = "/reports/build?dataset=sales&period=dates&from=2026-03-01&until=2026-03-31&c=kind&c=net"

// TestSalesOfTheTillTakeTheirRight: whoever sees sales but not the till gets them without it and is told so, on pages, in
// files and by a timetable of somebody who sees both.
func TestSalesOfTheTillTakeTheirRight(t *testing.T) {
	t.Setenv("CONNECTORS_DEVELOPMENT_MODE", "true")
	w := newReportSuite(newHTTPSuite(t))
	w.sold(w.customer, w.product, "IDR", "1", "2026-03-02")
	may := []string{"report.run", "finance.ar.view"}
	chief := w.httpSuite.user("chief", w.company, append(may, "pos.view", "report.schedule.manage", "report.share")...)
	seller := w.httpSuite.user("seller", w.company, may...)
	cashier := w.httpSuite.user("cashier", w.company, append(may, "pos.manage")...)
	w.httpSuite.user("lead", w.company, append(may, "report.schedule.manage", "report.share", "pos.sell")...)
	w.till(cashier, "2026-03-05", "7000")
	c, s, l := w.signIn("chief"), w.signIn("seller"), w.signIn("lead")
	const leftOut = "Left out, as you do not have the permission to see them"

	file := strings.Replace(salesByKind, "/build", "/export.csv", 1)
	require.Contains(t, w.get(c, file, http.StatusOK), "Kasir / Till,7000.00,IDR")
	require.NotContains(t, w.get(c, salesByKind, http.StatusOK), leftOut)
	for name, someone := range map[string]*sweepClient{"seller": s, "somebody who sells but may not look at tickets": l} {
		page := w.get(someone, salesByKind, http.StatusOK)
		require.Contains(t, page, leftOut, name)
		require.Contains(t, page, "Sales of the till")
		require.Contains(t, page, "100,01")
		require.NotContains(t, page, "7.000,00")
		got := w.get(someone, file, http.StatusOK)
		require.NotContains(t, got, "7000")
		require.Contains(t, got, "Total / Total,,100.01,IDR")
	}
	require.EqualValues(t, 2, w.id(`SELECT COUNT(*) FROM audit_logs WHERE company_id=$1 AND action='report.export' AND meta->>'left_out' LIKE '%Sales of the till'`, w.company))

	// A saved report of the chief, read by the seller, also on their dashboard.
	report := w.keep(c, salesByKind, "Sales", "shared", "1")
	require.NotContains(t, w.get(s, report, http.StatusOK), "7.000,00")
	form, found := formTo(t, w.get(s, report, http.StatusOK), "/reports/widgets")
	require.True(t, found)
	w.post(s, "/reports/widgets", form, http.StatusSeeOther)
	widget := w.get(s, "/reports/widgets/"+w.text(`SELECT id::text FROM dashboard_widgets WHERE company_id=$1`, w.company), http.StatusOK)
	require.Contains(t, widget, "Without")
	require.NotContains(t, widget, "7.000,00")

	// By a timetable each of them gets the file that they may see, and the bucket that of the sender.
	b := newBucket(t)
	bucket := w.connect(b)
	schedule, _ := w.plan(c, report, http.StatusSeeOther, []int64{chief, seller, cashier}, "format", "CSV", "by_email", "1", "connection_id", fmt.Sprint(bucket))
	require.Contains(t, w.get(c, w.path(schedule), http.StatusOK), `<span data-verbatim>seller</span>`)
	// Somebody who looks after it and does not see the till cannot lead its sales to another bucket.
	mine := w.id(`INSERT INTO connector_connections(company_id,provider,type,name,secret_ref,status) VALUES($1,'awss3','storage','Mine','x','healthy') RETURNING id`, w.company)
	form, _ = formTo(t, w.get(l, w.path(schedule), http.StatusOK), w.path(schedule))
	form.Set("connection_id", fmt.Sprint(mine))
	require.Contains(t, w.post(l, w.path(schedule), form, http.StatusUnprocessableEntity), "This storage would get data that you may not see: Sales of the till")
	form.Set("connection_id", fmt.Sprint(bucket))
	form.Set("at", "07:30")
	w.post(l, w.path(schedule), form, http.StatusSeeOther)
	w.since(schedule, at(1, 8, 0))
	post := &postbox{}
	sender := w.sender(post)
	require.NoError(t, w.send(sender, at(6, 8, 0)))
	attached := func(name string) string { return string(post.to(w.email(name))[0].Attachment.Data) }
	require.Contains(t, attached("chief"), "Kasir / Till,7000.00")
	require.Equal(t, attached("chief"), attached("cashier"))
	require.NotContains(t, attached("seller"), "7000")
	require.Contains(t, attached("seller"), "100.01")
	require.Contains(t, post.to(w.email("seller"))[0].Body, "Left out: Sales of the till")
	require.NotContains(t, post.to(w.email("chief"))[0].Body, "Left out")
	for _, content := range b.files {
		require.Contains(t, string(content), "7000.00")
	}
	run := "/reports/runs/" + w.text(`SELECT id::text FROM saved_report_runs WHERE company_id=$1`, w.company)
	require.Equal(t, attached("seller"), w.get(s, run+"/file", http.StatusOK))
	require.Contains(t, w.get(s, run, http.StatusOK), "Left out, for want of the permission")
	require.Equal(t, attached("chief"), w.get(c, run+"/file", http.StatusOK))

	// Somebody loses the right to the till: they get the other file, and where there is none they get none.
	w.exec(`DELETE FROM saved_report_files WHERE company_id=$1 AND partly`, w.company)
	w.lose("cashier", "pos.manage")
	k := w.signIn("cashier")
	w.get(k, run+"/file", http.StatusForbidden)
	require.Contains(t, w.get(k, run, http.StatusOK), "This file has data that take another permission")

	// The sender does not see the till: nobody gets more than they do.
	w.lose("chief", "pos.view")
	w.lose("seller", "finance.ar.view")
	w.exec(`INSERT INTO role_permissions(role_id,permission_id) SELECT r.id,p.id FROM roles r, permissions p WHERE r.name=$1 AND p.name='pos.manage'`, "cashier-"+w.suffix)
	require.NoError(t, w.send(sender, at(7, 8, 0)))
	require.NotContains(t, string(post.to(w.email("cashier"))[1].Attachment.Data), "7000")
	require.NotContains(t, string(post.to(w.email("chief"))[1].Attachment.Data), "7000")
	require.Len(t, post.to(w.email("seller")), 1)
}

// connect is a bucket that the company has connected.
func (w *reportSuite) connect(b *bucket) int64 {
	administrator := "administrator" + strconv.Itoa(len(b.files))
	w.httpSuite.user(administrator, w.company, "org.view", "org.edit")
	a := w.signIn(administrator)
	secret := fmt.Sprintf(`{"access_key_id":"AKIDEXAMPLE","secret_access_key":"very-secret-key","region":"ap-southeast-3","bucket":"reports","endpoint":%q,"use_path_style":true}`, b.URL)
	a.tell("/settings/integrations", url.Values{"provider": {"awss3"}, "name": {"Bucket"}, "secret": {secret}})
	id := w.id(`SELECT MAX(id) FROM connector_connections WHERE company_id=$1`, w.company)
	a.tell(fmt.Sprintf("/settings/integrations/%d/status", id), url.Values{"status": {"healthy"}})
	require.Equal(w.t, "healthy", w.text(`SELECT status FROM connector_connections WHERE id=$1`, id))
	return id
}

// TestAReportThatIsPrivateAgainIsNotSentByOthers, nor do they hear what it is called since then.
func TestAReportThatIsPrivateAgainIsNotSentByOthers(t *testing.T) {
	w := newReportSuite(newHTTPSuite(t))
	w.sold(w.customer, w.product, "IDR", "1", "2026-03-02")
	all := []string{"report.run", "finance.ar.view", "report.schedule.manage"}
	owner := w.httpSuite.user("owner", w.company, append(all, "report.share")...)
	colleague := w.httpSuite.user("colleague", w.company, all...)
	c, k := w.signIn("owner"), w.signIn("colleague")
	report := w.keep(c, reportOfTheMonth, "Sales", "shared", "1")
	theirs, _ := w.plan(k, report, http.StatusSeeOther, []int64{colleague}, "by_email", "1")
	own, _ := w.plan(c, report, http.StatusSeeOther, []int64{owner}, "by_email", "1")
	post := &postbox{}
	s := w.sender(post)
	for _, schedule := range []int64{theirs, own} {
		w.since(schedule, at(1, 8, 0))
	}
	require.NoError(t, w.send(s, at(2, 8, 0)))
	require.Len(t, post.to(w.email("colleague")), 1)
	run := "/reports/runs/" + w.text(`SELECT id::text FROM saved_report_runs WHERE schedule_id=$1`, theirs)

	w.share(c, report, "Bonus of the board", false)
	for _, page := range []string{w.path(theirs), "/reports/schedules", run} {
		require.NotContains(t, w.get(k, page, http.StatusOK), "Bonus", page)
	}
	require.Contains(t, w.get(k, run, http.StatusOK), "Sales", "what it was called then")
	w.post(k, w.path(theirs)+"/run", nil, http.StatusForbidden)
	require.NoError(t, w.send(s, at(3, 8, 0)))
	require.Len(t, post.to(w.email("colleague")), 1)
	require.Len(t, post.to(w.email("owner")), 2, "its owner goes on")
	require.Equal(t, "false The report is no longer shared", w.text(`SELECT active::text||' '||SPLIT_PART(stopped,' / ',2) FROM saved_report_schedules WHERE id=$1`, theirs))
	require.Contains(t, w.notices(colleague), "A report was not sent")
	require.Zero(t, w.id(`SELECT COUNT(*) FROM notifications WHERE recipient_id=$1 AND (title||body) LIKE '%Bonus%'`, colleague))
	require.EqualValues(t, 1, w.id(`SELECT COUNT(*) FROM notifications WHERE recipient_id=$1 AND body LIKE '%Every day at 07:00%no longer shared%'`, colleague))
	last := "/reports/runs/" + w.text(`SELECT MAX(id)::text FROM saved_report_runs WHERE schedule_id=$1`, theirs)
	require.NotContains(t, w.get(k, last, http.StatusOK), "Bonus")
	page := w.get(k, w.path(theirs), http.StatusOK)
	require.Contains(t, page, "The owner of this report no longer shares it")
	require.NoError(t, w.send(s, at(4, 8, 0)))
	require.EqualValues(t, 2, w.id(`SELECT COUNT(*) FROM saved_report_runs WHERE schedule_id=$1`, theirs))

	// Shared again, they go on when they want to.
	w.share(c, report, "Sales", true)
	form, found := formTo(t, w.get(k, w.path(theirs), http.StatusOK), w.path(theirs)+"/resume")
	require.True(t, found)
	w.post(k, w.path(theirs)+"/resume", form, http.StatusSeeOther)
	w.since(theirs, at(4, 8, 0))
	require.NoError(t, w.send(s, at(5, 8, 0)))
	require.Len(t, post.to(w.email("colleague")), 2)

	// Removed: the timetable of the one who removes it stops without a word, and the other one is told.
	w.post(c, report+"/remove", nil, http.StatusSeeOther)
	require.NoError(t, w.send(s, at(6, 8, 0)))
	require.Len(t, post.to(w.email("colleague")), 2)
	require.EqualValues(t, 1, w.id(`SELECT COUNT(*) FROM notifications WHERE recipient_id=$1 AND body LIKE '%The report was removed%'`, colleague))
	require.Zero(t, w.id(`SELECT COUNT(*) FROM notifications WHERE recipient_id=$1 AND body LIKE '%The report was removed%'`, owner))
}

// TestFilesTakeTurns: two are made at the same time, from the first row until they are ready. Whoever comes third is told to
// try again and does not wait, and a page has its own places.
func TestFilesTakeTurns(t *testing.T) {
	w := newReportSuite(newHTTPSuite(t))
	w.sold(w.customer, w.product, "IDR", "1", "2026-03-02")
	w.httpSuite.user("reader", w.company, "report.run", "finance.ar.view", "finance.ap.view")
	c := w.signIn("reader")
	report := w.keep(c, salesByCustomer, "Sales")
	release := w.hold("ar_credit_notes") // the reports that read it stand still
	answers := make(chan *httptest.ResponseRecorder, 2)
	for _, path := range []string{report + "/export.xlsx", strings.Replace(salesByCustomer, "/build", "/export.xlsx", 1)} {
		one := *c
		peer := *c.peer + 1000 + len(path)
		one.peer = &peer
		go func() { answers <- one.do(http.MethodGet, path, nil, nil) }()
	}
	require.Eventually(t, func() bool {
		return w.id(`SELECT COUNT(*) FROM pg_stat_activity WHERE datname=CURRENT_DATABASE() AND wait_event_type='Lock'`) == 2
	}, 5*time.Second, 20*time.Millisecond)
	started := time.Now()
	for _, path := range []string{"/reports/export.xlsx?dataset=payables&period=today&c=supplier&c=open", "/reports/export.csv?dataset=payables&period=today&c=supplier&c=open", report + "/export.csv"} {
		require.Contains(t, w.get(c, path, http.StatusServiceUnavailable), "try again in a moment")
	}
	require.Less(t, time.Since(started), 9*time.Second)
	w.get(c, "/reports/build?dataset=payables", http.StatusOK)
	release()
	for range 2 {
		answer := <-answers
		require.Equal(t, http.StatusOK, answer.Code, answer.Body)
		require.True(t, strings.HasPrefix(answer.Body.String(), "PK"))
	}
	w.get(c, report+"/export.csv", http.StatusOK)
}

// hold keeps a table to itself until it is released.
func (w *reportSuite) hold(table string) (release func()) {
	w.t.Helper()
	tx, err := w.pool.Begin(context.Background())
	require.NoError(w.t, err)
	w.t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	_, err = tx.Exec(context.Background(), `LOCK TABLE `+table+` IN ACCESS EXCLUSIVE MODE`)
	require.NoError(w.t, err)
	return func() { _ = tx.Rollback(context.Background()) }
}

// TestAReportThatTakesTooLongSaysSo before the connection ends, and a file that is ready late still arrives.
func TestAReportThatTakesTooLongSaysSo(t *testing.T) {
	t.Setenv("APP_WRITE_TIMEOUT", "6s")
	w := newReportSuite(newHTTPSuite(t))
	w.sold(w.customer, w.product, "IDR", "1", "2026-03-02")
	w.httpSuite.user("reader", w.company, "report.run", "finance.ar.view")
	c := w.signIn("reader")
	serve := func(limit time.Duration) func(path string) (*http.Response, error) {
		server := httptest.NewUnstartedServer(w.router)
		server.Config.WriteTimeout = limit
		server.Start()
		t.Cleanup(server.Close)
		return func(path string) (*http.Response, error) {
			r, err := http.NewRequest(http.MethodGet, server.URL+path, nil)
			require.NoError(t, err)
			r.AddCookie(c.cookie)
			return server.Client().Do(r)
		}
	}
	release := w.hold("ar_credit_notes")
	ask := serve(6 * time.Second)
	answer, err := ask(salesByCustomer)
	require.NoError(t, err, "the connection ended before the page")
	defer func() { _ = answer.Body.Close() }()
	require.Equal(t, http.StatusUnprocessableEntity, answer.StatusCode)
	content, err := io.ReadAll(answer.Body)
	require.NoError(t, err)
	require.Contains(t, string(content), "This report takes more than 3 seconds; choose a shorter period, or send the report by a timetable")

	time.AfterFunc(1500*time.Millisecond, release)
	answer, err = serve(time.Second)(strings.Replace(salesByCustomer, "/build", "/export.csv", 1))
	require.NoError(t, err, "making a file took longer than a page may")
	defer func() { _ = answer.Body.Close() }()
	require.Equal(t, http.StatusOK, answer.StatusCode)
	content, err = io.ReadAll(answer.Body)
	require.NoError(t, err)
	require.Contains(t, string(content), "100.01")
}

// TestAReportThatEndsTheWorkerIsGivenUp after five tries: the worker is killed each time and can say nothing.
func TestAReportThatEndsTheWorkerIsGivenUp(t *testing.T) {
	w := newReportSuite(newHTTPSuite(t))
	w.sold(w.customer, w.product, "IDR", "1", "2026-03-02")
	owner := w.httpSuite.user("owner", w.company, "report.run", "report.schedule.manage", "finance.ar.view")
	c := w.signIn("owner")
	schedule, _ := w.plan(c, w.keep(c, reportOfTheMonth, "Sales"), http.StatusSeeOther, []int64{owner}, "by_email", "1")
	w.since(schedule, at(1, 8, 0))
	post := &postbox{}
	s := w.sender(post)
	rights, times := s.Rights, 0
	s.Rights = func(context.Context, int64, int64) ([]string, error) { times++; panic("killed") }
	round := func(minute int) (killed bool) {
		defer func() { killed = recover() != nil }()
		_ = w.send(s, at(2, 8, minute))
		return false
	}
	for n := range 5 {
		require.True(t, round(n), "try %d", n+1)
		require.False(t, round(n), "somebody may still be busy with it")
		require.Equal(t, fmt.Sprintf("RUNNING %d", n+1), w.text(`SELECT status||' '||tries FROM saved_report_runs WHERE schedule_id=$1`, schedule))
		w.exec(`UPDATE saved_report_runs SET started_at=started_at-INTERVAL '16 minutes' WHERE schedule_id=$1`, schedule)
	}
	for range 3 {
		require.False(t, round(30))
	}
	require.Equal(t, 5, times, "nobody tries it a sixth time")
	require.Contains(t, w.text(`SELECT status||' '||problem FROM saved_report_runs WHERE schedule_id=$1`, schedule), "FAILED Program berhenti 5 kali")
	require.Equal(t, "A report was not sent", w.notices(owner))
	require.Contains(t, w.get(c, w.path(schedule), http.StatusOK), "The program stopped 5 times while it made or sent this report")
	s.Rights = rights
	require.NoError(t, w.send(s, at(3, 8, 0)))
	require.EqualValues(t, 1, w.id(`SELECT COUNT(*) FROM saved_report_runs WHERE schedule_id=$1`, schedule), "the timetable has stopped")
	require.Empty(t, post.letters)
	// Its owner looks at it and goes on.
	form, _ := formTo(t, w.get(c, w.path(schedule), http.StatusOK), w.path(schedule)+"/resume")
	w.post(c, w.path(schedule)+"/resume", form, http.StatusSeeOther)
	w.since(schedule, at(3, 8, 0))
	require.NoError(t, w.send(s, at(4, 8, 0)))
	require.Len(t, post.letters, 1)
}

// TestATimetableOfSomebodyWhoLeftIsTakenOver by whoever has the rights that it needs and looks after shared reports. The
// report stays that of its owner, and those who left hear nothing more.
func TestATimetableOfSomebodyWhoLeftIsTakenOver(t *testing.T) {
	w := newReportSuite(newHTTPSuite(t))
	other, _, _ := w.httpSuite.company("B")
	w.sold(w.customer, w.product, "IDR", "1", "2026-03-02")
	sends := []string{"report.run", "finance.ar.view", "report.schedule.manage"}
	gone := w.httpSuite.user("gone", w.company, append(sends, "report.share")...)
	colleague := w.httpSuite.user("colleague", w.company, sends...)
	chief := w.httpSuite.user("chief", w.company, append(sends, "report.share")...)
	reader := w.httpSuite.user("reader", w.company, "report.run", "finance.ar.view")
	keeper := w.httpSuite.user("keeper", w.company, "report.run", "report.schedule.manage", "report.share")
	g, h, c, k := w.signIn("gone"), w.signIn("colleague"), w.signIn("chief"), w.signIn("keeper")
	report := w.keep(g, reportOfTheMonth, "Sales", "shared", "1")
	schedule, _ := w.plan(g, report, http.StatusSeeOther, []int64{gone, reader}, "by_email", "1")
	path := w.path(schedule)
	sender := func() int64 { return w.id(`SELECT owner_id FROM saved_report_schedules WHERE id=$1`, schedule) }
	w.since(schedule, at(1, 8, 0))
	post := &postbox{}
	s := w.sender(post)

	// Between two roles somebody is not gone: the timetable stops for want of a right, and they are the one who hears it.
	w.exec(`UPDATE rbac_user_role_assignments SET valid_from=NOW()+INTERVAL '8 hours' WHERE user_id=$1`, gone)
	require.NoError(t, w.send(s, at(2, 8, 0)))
	require.Equal(t, "A report was not sent", w.notices(gone))
	require.Empty(t, w.notices(chief))
	_, offered := formTo(t, w.get(c, path, http.StatusOK), path+"/take")
	require.False(t, offered)
	w.post(c, path+"/take", nil, http.StatusSeeOther)
	require.Equal(t, gone, sender())
	w.exec(`UPDATE rbac_user_role_assignments SET valid_from=NOW()-INTERVAL '1 hour' WHERE user_id=$1`, gone)
	form, _ := formTo(t, w.get(g, path, http.StatusOK), path+"/resume")
	w.post(g, path+"/resume", form, http.StatusSeeOther)

	// The sender goes on working in another company, and the account stays open.
	w.exec(`UPDATE rbac_user_role_assignments SET company_id=$2 WHERE user_id=$1`, gone, other)
	require.Contains(t, w.get(c, "/reports/schedules", http.StatusOK), "Needs a sender")
	require.Contains(t, w.get(c, path, http.StatusOK), "Its sender no longer works here")
	w.since(schedule, at(2, 8, 0))
	require.NoError(t, w.send(s, at(3, 8, 0)))
	require.Empty(t, post.letters)
	require.Equal(t, "A report was not sent", w.notices(gone), "nothing more")
	require.Equal(t, "A timetable of a report needs a sender", w.notices(chief))
	require.Empty(t, w.notices(reader)+w.notices(keeper)+w.notices(colleague), "they could not take it over")
	require.Contains(t, w.text(`SELECT url FROM notifications WHERE recipient_id=$1`, chief), path)

	// Who may not see its data cannot, nor who does not look after shared reports.
	w.get(h, path, http.StatusNotFound)
	w.post(h, path+"/take", nil, http.StatusNotFound)
	_, offered = formTo(t, w.get(k, path, http.StatusOK), path+"/take")
	require.False(t, offered)
	w.post(k, path+"/take", nil, http.StatusForbidden)
	form, offered = formTo(t, w.get(c, path, http.StatusOK), path+"/take")
	require.True(t, offered)
	w.post(c, path+"/take", form, http.StatusSeeOther)
	require.Contains(t, w.get(c, path, http.StatusOK), "This timetable is yours now")
	require.Equal(t, chief, sender())
	require.Equal(t, gone, w.id(`SELECT owner_id FROM saved_reports WHERE company_id=$1`, w.company), "the report has the owner that it had")
	require.Equal(t, fmt.Sprintf("%d Sales gone %d", chief, gone), w.text(`SELECT actor_id||' '||(meta->>'report')||' '||(meta->>'sender')||' '||(meta->>'sender_id') FROM audit_logs WHERE company_id=$1 AND action='report.schedule.take'`, w.company))
	w.share(c, report, "Sales of the month", true) // as whoever looks after shared reports could before

	w.since(schedule, at(3, 8, 0))
	require.NoError(t, w.send(s, at(4, 8, 0)))
	require.Len(t, post.to(w.email("reader")), 1)
	require.Empty(t, post.to(w.email("gone")))
	require.Equal(t, "A report was not sent", w.notices(gone), "who has left hears nothing of the reports")
}

// TestAPrivateReportStaysPrivate, whatever happens to its owner. Its timetable stops while they are away, nobody learns
// what it is called, and they go on when they are back.
func TestAPrivateReportStaysPrivate(t *testing.T) {
	w := newReportSuite(newHTTPSuite(t))
	w.sold(w.customer, w.product, "IDR", "1", "2026-03-02")
	sends := []string{"report.run", "finance.ar.view", "report.schedule.manage"}
	owner := w.httpSuite.user("owner", w.company, sends...)
	chief := w.httpSuite.user("chief", w.company, append(sends, "report.share")...)
	reader := w.httpSuite.user("reader", w.company, "report.run", "finance.ar.view")
	late := w.httpSuite.user("late", w.company, "report.run", "finance.ar.view")
	o, c := w.signIn("owner"), w.signIn("chief")
	report := w.keep(o, reportOfTheMonth, "Sales")
	schedule, _ := w.plan(o, report, http.StatusSeeOther, []int64{owner, reader}, "by_email", "1")
	path := w.path(schedule)
	w.since(schedule, at(1, 8, 0))
	post := &postbox{}
	s := w.sender(post)
	require.NoError(t, w.send(s, at(2, 8, 0)))
	w.share(o, report, "What we lose when Budi is dismissed", false)
	w.exec(`INSERT INTO saved_report_recipients(schedule_id,company_id,user_id) VALUES($1,$2,$3)`, schedule, w.company, late)

	w.exec(`UPDATE users SET is_active=FALSE WHERE id=$1`, owner)
	require.NoError(t, w.send(s, at(3, 8, 0)))
	require.NoError(t, w.send(s, at(4, 8, 0)))
	run := "/reports/runs/" + w.text(`SELECT MAX(id)::text FROM saved_report_runs WHERE schedule_id=$1`, schedule)
	for _, page := range []string{report, report + "/export.csv", path, run} {
		w.get(c, page, http.StatusNotFound)
	}
	require.NotContains(t, w.get(c, "/reports", http.StatusOK)+w.get(c, "/reports/schedules", http.StatusOK), "Budi")
	for _, action := range []string{"/take", "/run", "/resume", "/remove"} {
		w.post(c, path+action, nil, http.StatusNotFound)
	}
	require.Empty(t, w.notices(chief)+w.notices(late))
	require.Equal(t, "A report is ready, A report does not come any more", w.notices(reader), "once")
	require.Zero(t, w.id(`SELECT COUNT(*) FROM notifications WHERE (title||body) LIKE '%Budi%'`))
	require.Len(t, post.to(w.email("reader")), 1)

	w.exec(`UPDATE users SET is_active=TRUE WHERE id=$1`, owner)
	o = w.signIn("owner")
	page := w.get(o, path, http.StatusOK)
	require.Contains(t, page, "its sender had no open account or no role in this company")
	require.Contains(t, page, "What we lose when Budi is dismissed")
	form, offered := formTo(t, page, path+"/resume")
	require.True(t, offered)
	w.post(o, path+"/resume", form, http.StatusSeeOther)
	w.since(schedule, at(4, 8, 0))
	require.NoError(t, w.send(s, at(5, 8, 0)))
	require.Len(t, post.to(w.email("reader")), 2)
	require.Equal(t, owner, w.id(`SELECT owner_id FROM saved_reports WHERE company_id=$1`, w.company))
}

// TestAReportIsNotSentAgainAndAgain by a button.
func TestAReportIsNotSentAgainAndAgain(t *testing.T) {
	w := newReportSuite(newHTTPSuite(t))
	w.sold(w.customer, w.product, "IDR", "1", "2026-03-02")
	owner := w.httpSuite.user("owner", w.company, "report.run", "report.schedule.manage", "finance.ar.view")
	c := w.signIn("owner")
	schedule, _ := w.plan(c, w.keep(c, reportOfTheMonth, "Sales"), http.StatusSeeOther, []int64{owner}, "by_email", "1")
	path := w.path(schedule)
	press := func() string {
		form, _ := formTo(t, w.get(c, path, http.StatusOK), path+"/run")
		_, said := c.tell(path+"/run", form)
		return said
	}
	w.atOnce("owner", path+"/run", nil)
	runs := func() int64 {
		return w.id(`SELECT COUNT(*) FROM saved_report_runs WHERE schedule_id=$1`, schedule)
	}
	require.EqualValues(t, 1, runs(), "of two at once")
	require.Contains(t, press(), "This report is being made; wait until it is done")
	post := &postbox{}
	s := w.sender(post)
	require.NoError(t, w.send(s, shared.BusinessToday()))
	for range 25 {
		require.Contains(t, press(), "This report has just been sent; it can be sent again at")
	}
	require.EqualValues(t, 1, runs())
	require.Len(t, post.letters, 1)
	w.exec(`UPDATE saved_report_runs SET created_at=NOW()-INTERVAL '11 minutes' WHERE schedule_id=$1`, schedule)
	press()
	require.EqualValues(t, 2, runs())
}

// TestOneRuleForSmallGroups: the pages of personnel show the same people as a report of the same data. v0.10-core has no
// reports and no page for the setting, and shows what it was released with.
func TestOneRuleForSmallGroups(t *testing.T) {
	for _, profile := range []string{"full", "v0.11-finance", "v0.10-core"} {
		t.Run(profile, func(t *testing.T) {
			w := newReportSuite(newHTTPSuiteFor(t, profile))
			for department, people := range map[string]int{"Workshop": 7, "Kitchen": 3, "Law": 2} {
				id := w.id(`INSERT INTO hr_departments(company_id,code,name) VALUES($1,$2,$2) RETURNING id`, w.company, department)
				for n := range people {
					w.exec(`INSERT INTO hr_employees(company_id,employee_number,name,email,department_id,hire_date,status) VALUES($1,$2||$3::int,'Person of '||$2,'',$4,'2020-01-01','ACTIVE')`, w.company, department, n, id)
				}
			}
			w.httpSuite.user("personnel", w.company, "report.run", "hr.reports.view")
			c := w.signIn("personnel")
			for _, path := range []string{"/hr/reports/headcount.csv", "/hr/reports/absenteeism.csv", "/hr/dashboard"} {
				got := w.get(c, path, http.StatusOK)
				require.Contains(t, got, "Workshop", path)
				hidden := profile != "v0.10-core"
				require.Equal(t, hidden, strings.Contains(got, "Small groups together"), path)
				require.Equal(t, hidden, !strings.Contains(got, "Kitchen") && !strings.Contains(got, "Law"), path)
			}
			heads := w.get(c, "/hr/reports/headcount.csv", http.StatusOK)
			if profile == "v0.10-core" {
				require.Contains(t, heads, "Kitchen,PERMANENT,3")
				require.Contains(t, heads, "Law,PERMANENT,2")
				return
			}
			require.Contains(t, heads, reporting.FewPeople+",,5")
			w.exec(`INSERT INTO report_settings(company_id,smallest_group) VALUES($1,1)`, w.company)
			require.Contains(t, w.get(c, "/hr/reports/headcount.csv", http.StatusOK), "Law,PERMANENT,2")
		})
	}
}
