//go:build integration

package main

import (
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/net/html"

	"github.com/odyssey-erp/odyssey-erp/internal/app"
)

// The tenant sweep signs in an administrator of the seeded company and one of
// a new, empty company. Whatever the first can open or submit by id is then
// tried by the second, who must not see or change any of it.

type sweepForm struct {
	action string
	values url.Values
}

// addressable is a path that names a record: at least one numeric segment.
var addressable = regexp.MustCompile(`/\d+(/|$)`)

// harvest returns the links, filled-in filters included, and the filled-in POST forms of a
// page.
func harvest(body string) (links []string, forms []sweepForm) {
	doc, err := html.Parse(strings.NewReader(body))
	if err != nil {
		return nil, nil
	}
	attr := func(n *html.Node, key string) (string, bool) {
		for _, a := range n.Attr {
			if a.Key == key {
				return a.Val, true
			}
		}
		return "", false
	}
	value := func(n *html.Node) string {
		switch n.Data {
		case "select":
			first, selected := "", ""
			var walk func(*html.Node)
			walk = func(n *html.Node) {
				if n.Type == html.ElementNode && n.Data == "option" {
					v, _ := attr(n, "value")
					if first == "" {
						first = v
					}
					if _, ok := attr(n, "selected"); ok {
						selected = v
					}
				}
				for c := n.FirstChild; c != nil; c = c.NextSibling {
					walk(c)
				}
			}
			walk(n)
			if selected != "" {
				return selected
			}
			return first
		case "textarea":
			if n.FirstChild != nil && n.FirstChild.Data != "" {
				return n.FirstChild.Data
			}
			return "sweep"
		}
		v, _ := attr(n, "value")
		if v != "" {
			return v
		}
		kind, _ := attr(n, "type")
		switch kind {
		case "number":
			return "1"
		case "date":
			return "2026-01-15"
		case "datetime-local":
			return "2026-01-15T10:00"
		case "month":
			return "2026-01"
		case "email":
			return "sweep@example.test"
		case "checkbox":
			return "on"
		}
		return "1"
	}
	var walk func(n *html.Node, form *sweepForm)
	walk = func(n *html.Node, form *sweepForm) {
		if n.Type == html.ElementNode {
			switch n.Data {
			case "a":
				if href, ok := attr(n, "href"); ok && strings.HasPrefix(href, "/") {
					links = append(links, href)
				}
			case "form":
				method, _ := attr(n, "method")
				action, _ := attr(n, "action")
				if strings.HasPrefix(action, "/") {
					f := &sweepForm{action: action, values: url.Values{}}
					for c := n.FirstChild; c != nil; c = c.NextSibling {
						walk(c, f)
					}
					if strings.EqualFold(method, "post") {
						forms = append(forms, *f)
					} else { // a filter opens a page, as a link does
						links = append(links, action+"?"+f.values.Encode())
					}
					return
				}
			case "input", "select", "textarea", "button":
				if name, ok := attr(n, "name"); ok && form != nil && name != "csrf_token" {
					form.values.Add(name, value(n))
				}
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c, form)
		}
	}
	walk(doc, nil)
	return links, forms
}

// watchWrites logs every row the application writes, except where any request
// may write, and returns a function that lists and clears the log.
func (f *httpSuite) watchWrites() func() []string {
	f.t.Helper()
	f.exec(`CREATE TABLE sweep_writes(what TEXT NOT NULL)`)
	f.exec(`CREATE FUNCTION sweep_log() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN INSERT INTO sweep_writes VALUES(TG_OP||' '||TG_TABLE_NAME); RETURN NULL; END $$`)
	f.exec(`DO $$ DECLARE t regclass; BEGIN
		FOR t IN SELECT c.oid::regclass FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace
			WHERE c.relkind IN ('r','p') AND NOT c.relispartition AND n.nspname='public'
			AND c.relname NOT IN ('sweep_writes','audit_logs','sessions','login_attempts','schema_migrations') LOOP
			EXECUTE format('CREATE TRIGGER sweep_log AFTER INSERT OR UPDATE OR DELETE ON %s FOR EACH ROW EXECUTE FUNCTION sweep_log()', t);
		END LOOP; END $$`)
	f.t.Cleanup(func() { f.exec(`DROP FUNCTION sweep_log() CASCADE`); f.exec(`DROP TABLE sweep_writes`) })
	return func() []string {
		rows, err := f.pool.Query(f.t.Context(), `WITH gone AS (DELETE FROM sweep_writes RETURNING what) SELECT DISTINCT what FROM gone ORDER BY what`)
		require.NoError(f.t, err)
		defer rows.Close()
		var out []string
		for rows.Next() {
			var s string
			require.NoError(f.t, rows.Scan(&s))
			out = append(out, s)
		}
		return out
	}
}

func TestTenantSweep(t *testing.T) { tenantSweep(t) }

// TestRealisticTenantSweep has records to open in far more modules.
func TestRealisticTenantSweep(t *testing.T) { tenantSweep(t) }

func tenantSweep(t *testing.T) {
	f := newHTTPSuiteFor(t, "full")
	seeded := f.id(`SELECT MIN(id) FROM companies`)
	other, otherCustomer, _ := f.company("B")
	users := map[string]int64{}
	admin := func(name string, company int64) *sweepClient {
		user := f.user(name, company)
		users[name] = user
		f.exec(`INSERT INTO role_permissions(role_id,permission_id) SELECT ur.role_id,p.id FROM user_roles ur, permissions p WHERE ur.user_id=$1 ON CONFLICT DO NOTHING`, user)
		c := f.signIn(name)
		require.Equal(t, http.StatusSeeOther, c.do(http.MethodPost, "/company/select", url.Values{"company_id": {fmt.Sprint(company)}}, nil).Code)
		return c
	}
	owner, outsider := admin("owner", seeded), admin("outsider", other)
	// Records without a company change for everyone, which takes org.edit.
	f.exec(`DELETE FROM role_permissions WHERE permission_id=(SELECT id FROM permissions WHERE name='org.edit') AND role_id=(SELECT id FROM roles WHERE name=$1)`, "outsider-"+f.suffix)

	routes := sweepRoutes(t, f.router, "full")
	pattern := func(method, path string) string {
		for _, e := range routes {
			if e.Method != method || !strings.Contains(e.Pattern, "{") {
				continue
			}
			if matchesPattern(e.Pattern, path) {
				return e.Pattern
			}
		}
		return ""
	}

	// Crawl as the owner: every page without a parameter, then what they link to.
	pages, forms := map[string]string{}, map[string]sweepForm{}
	queue := []string{}
	for _, e := range routes {
		if e.Method == http.MethodGet && !strings.Contains(e.Pattern, "{") && !strings.HasSuffix(e.Pattern, "*") {
			queue = append(queue, e.Pattern)
		}
		// Addresses no page links to: the lowest ids are the seeded company's.
		if e.Method == http.MethodGet && strings.Count(e.Pattern, "{") == 1 {
			for id := 1; id <= 3; id++ {
				queue = append(queue, pathParam.ReplaceAllString(e.Pattern, fmt.Sprint(id)))
			}
		}
	}
	seen := map[string]bool{}
	for len(queue) > 0 {
		path := queue[0]
		queue = queue[1:]
		if at := strings.IndexAny(path, "?#"); at >= 0 {
			path = path[:at]
		}
		byID := addressable.MatchString(path)
		p := path
		if byID {
			if p = pattern(http.MethodGet, path); p == "" || pages[p+" 2"] != "" {
				continue // two examples of each page are enough
			}
		}
		if seen[path] || strings.HasPrefix(path, "/auth/") || strings.HasPrefix(path, "/static/") {
			continue
		}
		seen[path] = true
		w := owner.do(http.MethodGet, path, nil, nil)
		if w.Code != http.StatusOK {
			continue
		}
		if byID {
			if pages[p] == "" {
				pages[p] = path
			} else {
				pages[p+" 2"] = path
			}
		}
		links, found := harvest(w.Body.String())
		queue = append(queue, links...)
		for _, form := range found {
			if addressable.MatchString(form.action) {
				if q := pattern(http.MethodPost, form.action); q != "" {
					forms[q] = form
				}
			}
		}
	}

	var leaks []string
	for key, path := range pages {
		if reason := sharedPages[strings.TrimSuffix(key, " 2")]; reason != "" {
			continue
		}
		if w := outsider.do(http.MethodGet, path, nil, nil); w.Code < 400 && !refused(w) && w.Code != http.StatusSeeOther {
			leaks = append(leaks, fmt.Sprintf("GET %s -> %d (%s)", strings.TrimSuffix(key, " 2"), w.Code, path))
		}
	}
	// Lists: a new company has no records, so its pages link to none but the
	// ones every company uses and its own.
	for _, e := range routes {
		if e.Method != http.MethodGet || strings.Contains(e.Pattern, "{") || strings.HasSuffix(e.Pattern, "*") || strings.HasPrefix(e.Pattern, "/auth/") {
			continue
		}
		w := outsider.do(http.MethodGet, e.Pattern, nil, nil)
		if w.Code != http.StatusOK {
			continue
		}
		links, found := harvest(w.Body.String())
		for _, form := range found {
			links = append(links, form.action)
		}
		for _, link := range links {
			if at := strings.IndexAny(link, "?#"); at >= 0 {
				link = link[:at]
			}
			if !addressable.MatchString(link) || sharedLinks.MatchString(link) {
				continue
			}
			if strings.HasPrefix(link+"/", fmt.Sprintf("/masterdata/companies/%d/", other)) || strings.HasPrefix(link+"/", fmt.Sprintf("/sales/customers/%d/", otherCustomer)) ||
				link == fmt.Sprintf("/access/users/%d", users["outsider"]) {
				continue
			}
			leaks = append(leaks, fmt.Sprintf("LIST %s links to %s", e.Pattern, link))
			break
		}
	}
	writes := f.watchWrites()
	names := make([]string, 0, len(forms))
	for key := range forms {
		names = append(names, key)
	}
	sort.Strings(names)
	proven := 0
	for _, key := range names {
		form := forms[key]
		writes()
		outsider.do(http.MethodPost, form.action, form.values, nil)
		if changed := writes(); len(changed) > 0 {
			leaks = append(leaks, fmt.Sprintf("POST %s wrote %s (%s)", key, strings.Join(changed, ", "), form.action))
		}
		owner.do(http.MethodPost, form.action, form.values, nil)
		if len(writes()) > 0 {
			proven++
		}
	}
	parameterised := map[string]int{}
	for _, e := range routes {
		if strings.Contains(e.Pattern, "{") {
			parameterised[e.Method]++
		}
	}
	covered := 0
	for key := range pages {
		if !strings.HasSuffix(key, " 2") {
			covered++
		}
	}
	t.Logf("%d of %d by-id pages opened; %d by-id forms submitted, %d of them change something for the owner; %d by-id POST routes exist", covered, parameterised[http.MethodGet], len(forms), proven, parameterised[http.MethodPost])
	var missing []string
	for _, e := range routes {
		if e.Method == http.MethodGet && strings.Contains(e.Pattern, "{") && pages[e.Pattern] == "" {
			missing = append(missing, e.Pattern)
		}
	}
	t.Logf("not opened, no example in the seed: %s", strings.Join(missing, " "))
	sort.Strings(leaks)
	require.Empty(t, leaks, "%d by-id routes cross companies:\n%s", len(leaks), strings.Join(leaks, "\n"))
}

// sharedPages show records that belong to no company, or to the installation.
var sharedPages = map[string]string{
	"/tax/coretax/templates/{id}":                             "an official file of the tax office, which every company writes its invoices like",
	"/accounting/journals/{id}":                               "seeded entries carry no company; journals get one in backlog item F-25",
	"/access/roles/{id}":                                      "companies share the roles; changing one takes org.edit",
	"/accounting/budgets/{id}":                                "companies share accounts; the amounts are those of the active company (TestABudgetBelongsToACompany)",
	"/accounting/coa/{id}/edit":                               "seeded accounts have no company; saving takes org.edit",
	"/masterdata/units/{id}":                                  "units have no company",
	"/masterdata/units/{id}/edit":                             "units have no company; saving takes org.edit",
	"/masterdata/taxes/{id}":                                  "taxes have no company",
	"/masterdata/taxes/{id}/edit":                             "taxes have no company; saving takes org.edit",
	"/masterdata/categories/{id}":                             "seeded categories have no company",
	"/masterdata/categories/{id}/edit":                        "seeded categories have no company; saving takes org.edit",
	"/masterdata/products/{id}":                               "seeded products have no company",
	"/masterdata/products/{id}/edit":                          "seeded products have no company; saving takes org.edit",
	"/masterdata/suppliers/{id}":                              "seeded suppliers have no company",
	"/masterdata/suppliers/{id}/edit":                         "seeded suppliers have no company; saving takes org.edit",
	"/finance/treasury/suppliers/{supplier_id}/bank-accounts": "lists the active company's accounts with a shared supplier: none",
}

// sharedLinks lead to records that every company or the installation uses.
var sharedLinks = regexp.MustCompile(`^/(tax/coretax/templates|masterdata/(units|taxes|categories|products|suppliers)|accounting/(budgets|coa|journals)|(access/)?roles)/`)

func matchesPattern(pattern, path string) bool {
	want, got := strings.Split(strings.Trim(pattern, "/"), "/"), strings.Split(strings.Trim(path, "/"), "/")
	if len(want) != len(got) {
		return false
	}
	for i := range want {
		if !strings.HasPrefix(want[i], "{") && want[i] != got[i] {
			return false
		}
	}
	return true
}

// TestEveryRecordInAPathHasAnOwner demands a decision for each route with a
// parameter: the company of the record, or the reason why there is none.
func TestEveryRecordInAPathHasAnOwner(t *testing.T) {
	missing, err := app.UncheckedRecordPaths(newSweepApp(t, "full"))
	require.NoError(t, err)
	require.Empty(t, missing, "add them to pathRecords or otherPaths in internal/app/record_access.go")
}
