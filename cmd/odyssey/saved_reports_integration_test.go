//go:build integration

package main

import (
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// keep saves what a page of the builder shows, as its button does, and returns the path of the report.
func (w *reportSuite) keep(c *sweepClient, address, name string, more ...string) string {
	w.t.Helper()
	page := w.get(c, address, http.StatusOK)
	form, found := formTo(w.t, page, "/reports/saved")
	require.True(w.t, found, "there is no form to save it")
	form.Del("shared")
	form.Set("name", name)
	for i := 0; i < len(more); i += 2 {
		form.Set(more[i], more[i+1])
	}
	answer := c.do(http.MethodPost, "/reports/saved", form, nil)
	require.Equal(w.t, http.StatusSeeOther, answer.Code, answer.Body)
	return answer.Header().Get("Location")
}

const salesByCustomer = "/reports/build?dataset=sales&period=dates&from=2026-03-01&until=2026-03-31&c=customer&c=net"

// TestSavedReportsAreReadWithTheRightsOfTheirReader: whoever owns or shares them.
func TestSavedReportsAreReadWithTheRightsOfTheirReader(t *testing.T) {
	w := newReportSuite(newHTTPSuite(t))
	other, _, _ := w.httpSuite.company("B")
	w.sold(w.customer, w.product, "IDR", "1", "2026-03-15")
	seller := []string{"report.run", "finance.ar.view"}
	owner := w.httpSuite.user("owner", w.company, append(seller, "report.share")...)
	w.httpSuite.user("reader", w.company, seller...)
	w.httpSuite.user("buyer", w.company, "report.run", "finance.ap.view")
	w.httpSuite.user("elsewhere", other, append(seller, "report.share")...)
	w.httpSuite.user("keeper", w.company, append(seller, "report.share")...)
	c, reader, buyer, elsewhere, keeper := w.signIn("owner"), w.signIn("reader"), w.signIn("buyer"), w.signIn("elsewhere"), w.signIn("keeper")

	path := w.keep(c, salesByCustomer, "  Penjualan / Sales   Q1 ")
	page := w.get(c, path, http.StatusOK)
	require.Contains(t, page, `<h1 class="page-title" data-verbatim>Penjualan / Sales Q1</h1>`)
	require.Contains(t, page, "100,01")
	require.Contains(t, w.get(c, path+"/export.csv", http.StatusOK), "100.01")

	// A name is taken once, and the page keeps what was entered.
	form, _ := formTo(t, w.get(c, salesByCustomer, http.StatusOK), "/reports/saved")
	form.Set("name", "penjualan / sales q1")
	answer := c.do(http.MethodPost, "/reports/saved", form, nil)
	require.Equal(t, http.StatusUnprocessableEntity, answer.Code)
	require.Contains(t, answer.Body.String(), "has another report of that name already")
	require.Contains(t, answer.Body.String(), `value="penjualan / sales q1"`)
	form.Set("name", "Lain")
	form.Set("definition", "dataset=sales&period=today&c=password_hash")
	answer = c.do(http.MethodPost, "/reports/saved", form, nil)
	require.Contains(t, answer.Body.String(), "are gone or have changed: password_hash")
	require.EqualValues(t, 1, w.id(`SELECT COUNT(*) FROM saved_reports WHERE company_id=$1`, w.company))

	// It is private until its owner shares it, and then opens to those only who may see its data.
	for _, someone := range []*sweepClient{reader, buyer, elsewhere, keeper} {
		for _, at := range []string{"", "/export.csv", "/export.xlsx", "/edit"} {
			w.get(someone, path+at, http.StatusNotFound)
		}
	}
	require.NotContains(t, w.get(reader, "/reports", http.StatusOK), path)
	form, _ = formTo(t, page, path+"/name")
	form.Set("shared", "1")
	_, said := c.tell(path+"/name", form)
	require.Contains(t, said, "The report was changed")
	require.Contains(t, w.get(reader, "/reports", http.StatusOK), path)
	require.Contains(t, w.get(reader, path, http.StatusOK), "100,01")
	require.NotContains(t, w.get(buyer, "/reports", http.StatusOK), path)
	refused := w.get(buyer, path, http.StatusForbidden)
	require.Contains(t, refused, "You do not have the permission for the data of this report")
	require.NotContains(t, refused, "100,01")
	require.NotContains(t, w.get(buyer, path+"/export.csv", http.StatusForbidden), "100.01")
	w.get(elsewhere, path, http.StatusNotFound)

	// Somebody who only reads it cannot change it; whoever looks after shared reports can.
	w.get(reader, path+"/edit", http.StatusForbidden)
	reader.open(t)
	for _, action := range []string{"", "/name", "/restore", "/remove"} {
		answer := reader.do(http.MethodPost, path+action, url.Values{"name": {"Mine"}, "version": {"1"}, "definition": {"dataset=sales&period=today&c=net"}}, nil)
		require.Equal(t, http.StatusForbidden, answer.Code, action)
		answer = elsewhere.do(http.MethodPost, path+action, url.Values{"name": {"Mine"}, "version": {"1"}}, nil)
		require.Equal(t, http.StatusNotFound, answer.Code, action)
	}
	edit := path + "/edit?period=dates&from=2026-03-01&until=2026-03-31&c=customer&c=tax"
	form, _ = formTo(t, w.get(keeper, edit, http.StatusOK), path)
	late, _ := formTo(t, w.get(c, edit, http.StatusOK), path)
	_, said = keeper.tell(path, form)
	require.Contains(t, said, "A new version was saved")
	require.Contains(t, said, "11,00")
	answer = c.do(http.MethodPost, path, late, nil)
	require.Equal(t, http.StatusUnprocessableEntity, answer.Code)
	require.Contains(t, answer.Body.String(), "This has been changed since you opened the page")

	// The first version can be looked at, and used again as the third.
	require.Contains(t, w.get(reader, path+"?version=1", http.StatusOK), "Version 1, not the last one")
	w.get(reader, path+"?version=9", http.StatusNotFound)
	form, _ = formTo(t, w.get(c, path, http.StatusOK), path+"/restore")
	_, said = c.tell(path+"/restore", form)
	require.Contains(t, said, "100,01")
	require.Equal(t, "3 of 3", w.text(`SELECT r.version||' of '||(SELECT COUNT(*) FROM saved_report_versions v WHERE v.report_id=r.id) FROM saved_reports r WHERE r.owner_id=$1`, owner))
	require.Equal(t, "report.save,report.rename,report.change,report.restore", w.text(`SELECT STRING_AGG(action,',' ORDER BY id) FROM audit_logs WHERE company_id=$1 AND entity='saved_report' AND action<>'report.export'`, w.company))

	// The owner loses the right to the data: also their own report is closed.
	w.exec(`DELETE FROM role_permissions rp USING permissions p WHERE p.id=rp.permission_id AND p.name='finance.ar.view' AND rp.role_id=(SELECT id FROM roles WHERE name=$1)`, "owner"+"-"+w.suffix)
	require.Contains(t, w.get(c, path, http.StatusForbidden), "You do not have the permission for the data of this report")
	require.Contains(t, w.get(reader, path, http.StatusOK), "100,01")

	form, _ = formTo(t, w.get(keeper, path, http.StatusOK), path+"/remove")
	_, said = keeper.tell(path+"/remove", form)
	require.Contains(t, said, "The report was removed")
	w.get(reader, path, http.StatusNotFound)
}

// TestAColumnThatIsGoneIsNamed: by the name that it had when the report was saved, and there is no file without it.
func TestAColumnThatIsGoneIsNamed(t *testing.T) {
	w := newReportSuite(newHTTPSuite(t))
	w.sold(w.customer, w.product, "IDR", "1", "2026-03-15")
	w.httpSuite.user("owner", w.company, "report.run", "finance.ar.view")
	c := w.signIn("owner")
	path := w.keep(c, salesByCustomer, "Sales")
	id, _ := strconv.ParseInt(path[strings.LastIndex(path, "/")+1:], 10, 64)
	require.Equal(t, "Pelanggan / Customer", w.text(`SELECT definition->'known'->'customer'->>'name' FROM saved_report_versions WHERE report_id=$1`, id))
	// As if a release had taken the column away, and made another one a text.
	w.exec(`UPDATE saved_report_versions SET definition=REPLACE(REPLACE(definition::text,'"customer"','"client"'),'"kind": "money"','"kind": "text"')::jsonb WHERE report_id=$1`, id)
	const names = "These columns are gone or have changed: Customer, Net. Choose others"
	require.Contains(t, w.get(c, path, http.StatusOK), names)
	for _, file := range []string{"/export.csv", "/export.xlsx"} {
		require.Contains(t, w.get(c, path+file, http.StatusUnprocessableEntity), names)
	}
	require.Contains(t, w.get(c, path+"/edit", http.StatusUnprocessableEntity), names)
	form, _ := formTo(t, w.get(c, path+"/edit?period=dates&from=2026-03-01&until=2026-03-31&c=customer_code&c=net", http.StatusOK), path)
	_, said := c.tell(path, form)
	require.Contains(t, said, "100,01")
}

// TestReportsOnTheDashboard: a table and a figure, of those who may see them, and no small number of people.
func TestReportsOnTheDashboard(t *testing.T) {
	w := newReportSuite(newHTTPSuite(t))
	for n := range 7 {
		customer := w.id(`INSERT INTO customers(code,name,company_id,created_by) SELECT $1,$1,$2,MIN(id) FROM users RETURNING id`, fmt.Sprintf("D%d-%s", n, w.suffix), w.company)
		w.sold(customer, w.product, "IDR", "1", "2026-03-15")
	}
	w.sold(w.customer, w.product, "USD", "16000", "2026-03-15")
	w.exec(`INSERT INTO hr_employees(company_id,employee_number,name,email,hire_date,status) SELECT $1,'E'||n,'x','','2020-01-01','ACTIVE' FROM GENERATE_SERIES(1,4) n`, w.company)
	w.httpSuite.user("owner", w.company, "report.run", "report.share", "finance.ar.view", "hr.reports.view")
	w.httpSuite.user("reader", w.company, "report.run", "finance.ar.view")
	w.httpSuite.user("clerk", w.company, "finance.ar.view")
	c, reader, clerk := w.signIn("owner"), w.signIn("reader"), w.signIn("clerk")

	require.Contains(t, w.get(clerk, "/", http.StatusOK), `data-src="/reports/widgets/board" hidden`)
	w.get(clerk, "/reports/widgets/board", http.StatusForbidden)
	require.NotContains(t, w.get(c, "/reports/widgets/board", http.StatusOK), "data-report-widget")

	path := w.keep(c, salesByCustomer, "Sales", "shared", "1")
	put := func(c *sweepClient, page, total string) {
		t.Helper()
		form, _ := formTo(t, w.get(c, page, http.StatusOK), "/reports/widgets")
		form.Set("total_of", total)
		_, said := c.tell("/reports/widgets", form)
		require.Contains(t, said, "The report is on the dashboard")
	}
	put(reader, path, "")
	put(reader, path, "net")
	put(c, "/reports/build?dataset=headcount", "people")
	shown := func(c *sweepClient) (out []string) {
		t.Helper()
		for _, m := range regexp.MustCompile(`data-report-widget="([^"]+)"`).FindAllStringSubmatch(w.get(c, "/reports/widgets/board", http.StatusOK), -1) {
			out = append(out, w.get(c, m[1], http.StatusOK))
		}
		return out
	}
	widgets := shown(reader)
	require.Len(t, widgets, 2)
	require.Equal(t, 5, strings.Count(widgets[0], "100,01")-1, "five rows, and the total of the dollars")
	require.Contains(t, widgets[0], "700,07", "the totals are of all rows")
	require.Contains(t, widgets[0], "3 more rows")
	require.Contains(t, widgets[1], "IDR 700,07")
	require.Contains(t, widgets[1], "USD 100,01")
	people := shown(c)[0]
	require.Contains(t, people, "There is nothing to show", "four people are few")
	require.NotContains(t, people, ">4<")

	// The first one goes behind the second, and one of somebody else is not touched.
	const list = "/reports/widgets"
	forms := regexp.MustCompile(`action="(/reports/widgets/\d+)/move"`).FindAllStringSubmatch(w.get(reader, list, http.StatusOK), -1)
	require.Len(t, forms, 2)
	first := forms[0][1]
	form, _ := formTo(t, w.get(reader, list, http.StatusOK), first+"/move")
	require.Equal(t, "after", form.Get("to"))
	reader.tell(first+"/move", form)
	require.Contains(t, shown(reader)[0], "IDR 700,07")
	c.open(t)
	for _, action := range []string{"/move", "/remove"} {
		require.Equal(t, http.StatusNotFound, c.do(http.MethodPost, first+action, url.Values{"to": {"after"}}, nil).Code)
	}
	w.get(c, first, http.StatusNotFound)

	// Without the right to the data the figure is gone, and when the report is private again so is its name.
	w.exec(`DELETE FROM role_permissions rp USING permissions p WHERE p.id=rp.permission_id AND p.name='finance.ar.view' AND rp.role_id=(SELECT id FROM roles WHERE name=$1)`, "reader-"+w.suffix)
	for _, widget := range shown(reader) {
		require.Contains(t, widget, "You do not have the permission for the data of this report")
		require.NotContains(t, widget, "700,07")
	}
	w.exec(`UPDATE saved_reports SET shared=FALSE WHERE company_id=$1`, w.company)
	for _, widget := range shown(reader) {
		require.Contains(t, widget, "This report is gone or no longer shared")
	}
	form, _ = formTo(t, w.get(reader, list, http.StatusOK), first+"/remove")
	reader.tell(first+"/remove", form)
	require.Len(t, shown(reader), 1)

	for n := range 8 {
		form, _ := formTo(t, w.get(c, path, http.StatusOK), "/reports/widgets")
		_, said := c.tell("/reports/widgets", form)
		require.Equal(t, n < 7, strings.Contains(said, "The report is on the dashboard"), n)
		require.Equal(t, n == 7, strings.Contains(said, "A dashboard has at most 8 reports"), n)
	}
}
