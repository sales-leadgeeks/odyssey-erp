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

	"github.com/odyssey-erp/odyssey-erp/internal/app"
)

var assetURL = regexp.MustCompile(`(?:src|href)="(/static/[^"?#]+)`)

// rawValue finds what a template prints of a value that it should have formatted: {L-1 true} is a
// nullable text, 0xc000012345 a pointer, %!d a format that does not fit, 0001-01-01 no date.
var rawValue = regexp.MustCompile(`>\s*\{[^{}<>"&]{0,80} (true|false)\}|0xc[0-9a-f]{9}|%![a-zA-Z(]|&lt;nil&gt;|map\[[^\]<]{0,40}\]|0001-01-01|01 Jan 0001|ZgotmplZ`)

// sameAs holds addresses that serve a page which has another address in the menu.
var sameAs = map[string]string{
	"/analytics/kpi":     "/analytics",
	"/finance/ap":        "/finance/ap/invoices",
	"/finance/ar":        "/finance/ar/invoices",
	"/finance/consol":    "/consol",
	"/mrp/wip-locations": "/mrp/wip-locations/manage",
}

// TestLinksLeadSomewhere crawls every page as an administrator of the seeded
// company, in each release profile, and follows what the pages offer: a link
// has to open, a form has to have a route, a script or style has to exist, and something has to
// lead to each page.
func TestLinksLeadSomewhere(t *testing.T) { followLinks(t, releaseProfiles...) }

// TestRealisticLinksLeadSomewhere opens the same pages with much more on them.
func TestRealisticLinksLeadSomewhere(t *testing.T) { followLinks(t, "full") }

func followLinks(t *testing.T, profiles ...string) {
	for _, profile := range profiles {
		t.Run(profile, func(t *testing.T) {
			f := newHTTPSuiteFor(t, profile)
			seeded := f.id(`SELECT MIN(id) FROM companies`)
			user := f.user("crawler", seeded)
			f.exec(`INSERT INTO role_permissions(role_id,permission_id) SELECT ur.role_id,p.id FROM user_roles ur, permissions p WHERE ur.user_id=$1 ON CONFLICT DO NOTHING`, user)
			c := f.signIn("crawler")
			require.Equal(t, http.StatusSeeOther, c.do(http.MethodPost, "/company/select", url.Values{"company_id": {fmt.Sprint(seeded)}}, nil).Code)
			parsed, err := app.ParseReleaseProfile(profile)
			require.NoError(t, err)
			routes := sweepRoutes(t, f.router, profile)

			from := map[string]string{} // address -> page that offers it
			var queue []string
			offer := func(address, page string) {
				if _, known := from[address]; !known {
					from[address] = page
					queue = append(queue, address)
				}
			}
			for _, e := range routes {
				if e.Method == http.MethodGet && !strings.Contains(e.Pattern, "{") && !strings.HasSuffix(e.Pattern, "*") && !strings.HasPrefix(e.Pattern, "/auth/") {
					offer(e.Pattern, "")
				}
			}
			examples := map[string]int{}
			pages, linked := map[string]bool{}, map[string]bool{}
			dead := map[string]bool{}
			report := func(format string, args ...any) { dead[fmt.Sprintf(format, args...)] = true }
			posts := map[string]bool{}
			for len(queue) > 0 {
				address := queue[0]
				queue = queue[1:]
				page := from[address]
				path, _, _ := strings.Cut(address, "#")
				if path == "" || strings.HasPrefix(path, "/auth/") || strings.HasPrefix(path, "/legal") {
					continue
				}
				bare, _, _ := strings.Cut(path, "?")
				shape := regexp.MustCompile(`\d+`).ReplaceAllString(bare, "N")
				if examples[shape]++; examples[shape] > 3 {
					continue
				}
				w := c.do(http.MethodGet, path, nil, nil)
				if w.Code == http.StatusBadGateway && strings.HasSuffix(bare, "/pdf") {
					continue // rendered by Gotenberg, which this suite does not need
				}
				if page != "" && (w.Code == http.StatusNotFound || w.Code == http.StatusMethodNotAllowed || w.Code >= 500) {
					report("%s links to %s -> %d", regexp.MustCompile(`\d+`).ReplaceAllString(page, "N"), shape, w.Code)
				}
				if w.Code != http.StatusOK || !strings.Contains(w.Header().Get("Content-Type"), "text/html") {
					continue
				}
				body := w.Body.String()
				if page == "" && strings.Contains(body, `id="sidebar"`) {
					pages[bare] = true
				}
				if n, tokens := strings.Count(strings.ToLower(body), `method="post"`), len(csrfInput.FindAllString(body, -1)); tokens < n {
					report("%s has %d POST forms and %d tokens", shape, n, tokens)
				}
				for _, raw := range rawValue.FindAllString(body, 3) {
					report("%s shows a value of the program: %s", shape, raw)
				}
				links, forms := harvest(body)
				for _, link := range links {
					if !strings.HasPrefix(link, "/static/") && !strings.HasPrefix(link, "//") {
						offer(link, bare)
						if to := strings.FieldsFunc(link, func(r rune) bool { return r == '?' || r == '#' }); len(to) > 0 && to[0] != bare {
							linked[strings.TrimSuffix(to[0], "/")] = true
						}
					}
				}
				for _, form := range forms {
					action, _, _ := strings.Cut(form.action, "?")
					served := parsed.AllowsPath(action)
					if served {
						served = false
						for _, e := range routes {
							if e.Method == http.MethodPost && matchesPattern(e.Pattern, action) {
								served = true
								break
							}
						}
					}
					if !served {
						report("%s posts to %s, which has no route", shape, regexp.MustCompile(`\d+`).ReplaceAllString(action, "N"))
					}
				}
				for _, m := range assetURL.FindAllStringSubmatch(body, -1) {
					if !posts[m[1]] {
						posts[m[1]] = true
						if code := c.do(http.MethodGet, m[1], nil, nil).Code; code != http.StatusOK {
							report("%s loads %s -> %d", shape, m[1], code)
						}
					}
				}
			}
			for page := range pages {
				if page != "/" && !linked[strings.TrimSuffix(page, "/")] && sameAs[page] == "" {
					report("nothing leads to %s", page)
				}
			}
			var list []string
			for entry := range dead {
				list = append(list, entry)
			}
			sort.Strings(list)
			t.Logf("%d addresses offered", len(from))
			require.Empty(t, list, "%d dead ends:\n%s", len(list), strings.Join(list, "\n"))
		})
	}
}
