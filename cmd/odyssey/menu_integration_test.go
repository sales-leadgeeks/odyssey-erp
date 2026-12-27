//go:build integration

package main

import (
	"cmp"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/app"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

// opensForMore holds pages that open for others, too, whom the menu does not lead there, with the reason.
var opensForMore = map[string]string{
	"/procurement/pos/new": "it opens with procurement.view as well, but takes procurement.edit to save",
	"/consol":              "it leads on to the consolidated profit and loss, which asks",
}

// TestTheMenuKnowsWhatOpens compares the menu with the router in every profile: each permission that the menu
// names opens the page, and without them it stays closed, whatever else somebody may do.
func TestTheMenuKnowsWhatOpens(t *testing.T) {
	for _, profile := range releaseProfiles {
		t.Run(profile, func(t *testing.T) {
			f := newHTTPSuiteFor(t, profile)
			parsed, err := app.ParseReleaseProfile(profile)
			require.NoError(t, err)
			company, _, _ := f.company("A")
			role := f.id(`SELECT role_id FROM user_roles WHERE user_id=$1`, f.user("menu", company))
			c := f.signIn("menu")
			var all []string
			rows, err := f.pool.Query(t.Context(), `SELECT name FROM permissions ORDER BY name`)
			require.NoError(t, err)
			for rows.Next() {
				var name string
				require.NoError(t, rows.Scan(&name))
				all = append(all, name)
			}
			holds := func(permissions ...string) {
				f.exec(`DELETE FROM role_permissions WHERE role_id=$1`, role)
				f.exec(`INSERT INTO role_permissions(role_id,permission_id) SELECT $1,id FROM permissions WHERE name=ANY($2)`, role, permissions)
			}
			opens := func(path string) bool {
				w := c.do(http.MethodGet, path, nil, nil)
				for range 3 { // to the page that it leads to
					if to := w.Header().Get("Location"); w.Code == http.StatusSeeOther && strings.HasPrefix(to, "/") {
						w = c.do(http.MethodGet, to, nil, nil)
					}
				}
				return w.Code < 400
			}
			first := func(list string) []string { return strings.Fields(list)[:min(1, len(strings.Fields(list)))] }
			checked := 0
			view.Menu(func(item view.MenuItem) {
				if !parsed.Offers("GET " + cmp.Or(item.With, item.Path)) {
					return
				}
				checked++
				if item.Opens == "" && item.Needs == "" {
					holds()
					require.True(t, opens(item.Path), "%s is for everybody", item.Path)
					return
				}
				for _, one := range strings.Fields(item.Opens) {
					require.Contains(t, all, one)
					holds(append(first(item.Needs), one)...)
					require.True(t, opens(item.Path), "%s with %s and %v", item.Path, one, first(item.Needs))
				}
				for _, one := range strings.Fields(item.Needs) {
					holds(append(first(item.Opens), one)...)
					require.True(t, opens(item.Path), "%s with %v and %s", item.Path, first(item.Opens), one)
				}
				needed := item.Needs
				if profile != "v0.11-finance" {
					needed = "" // the others open it without
				}
				for _, without := range []string{item.Opens, needed} {
					if without == "" || opensForMore[item.Path] != "" {
						continue
					}
					holds(slices.DeleteFunc(slices.Clone(all), func(one string) bool { return slices.Contains(strings.Fields(without), one) })...)
					require.False(t, opens(item.Path), "%s with everything but %s", item.Path, without)
				}
			})
			require.Greater(t, checked, 90)

			// And the page shows that menu.
			holds("inventory.edit", "crm.view", "mrp.view")
			body := c.do(http.MethodGet, "/profile", nil, nil).Body.String()
			require.Contains(t, body, `href="/crm" class="nav-item`)
			require.Contains(t, body, `href="/mrp/boms" class="nav-item`)
			for _, hidden := range []string{"/users", "/inventory/transfers", "/sales/orders/new"} {
				require.NotContains(t, body, fmt.Sprintf(`href="%s"`, hidden))
			}
		})
	}
}
