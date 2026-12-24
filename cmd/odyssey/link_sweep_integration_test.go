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

// TestLinksLeadSomewhere crawls every page as an administrator of the seeded
// company, in each release profile, and follows what the pages offer: a link
// has to open, a form has to have a route, a script or style has to exist.
func TestLinksLeadSomewhere(t *testing.T) {
	for _, profile := range releaseProfiles {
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
				if n, tokens := strings.Count(strings.ToLower(body), `method="post"`), len(csrfInput.FindAllString(body, -1)); tokens < n {
					report("%s has %d POST forms and %d tokens", shape, n, tokens)
				}
				links, forms := harvest(body)
				for _, link := range links {
					if !strings.HasPrefix(link, "/static/") && !strings.HasPrefix(link, "//") {
						offer(link, bare)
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
