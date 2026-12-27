package view_test

import (
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/app"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

// person may open what takes one of its permissions, wherever they are read.
type person struct {
	http.ResponseWriter
	may []string
}

func (p person) Hides(string) bool { return false }

func (p person) May(opens, needs string) bool {
	has := func(list string) bool {
		return list == "" || slices.ContainsFunc(strings.Fields(list), func(one string) bool { return slices.Contains(p.may, one) })
	}
	return has(opens) && has(needs)
}

// around is a middleware that wraps the writer, as a logger does.
type around struct{ http.ResponseWriter }

func (a around) Unwrap() http.ResponseWriter { return a.ResponseWriter }

func TestTheMenuShowsWhatThePersonMayOpen(t *testing.T) {
	engine, err := view.NewEngine(view.WithPathAllowed(app.ReleaseProfileV010Core.Offers))
	require.NoError(t, err)
	page := func(current string, may ...string) (links []string, body string) {
		recorder := httptest.NewRecorder()
		require.NoError(t, engine.Render(around{person{recorder, may}}, "pages/mrp/trace.html", view.TemplateData{CurrentPath: current, Data: map[string]any{"Lot": ""}}))
		body = recorder.Body.String()
		for _, link := range regexp.MustCompile(`<a href="([^"]*)" class="(?:nav-item|dropdown-item)`).FindAllStringSubmatch(body, -1) {
			if link[1] != "/profile" && link[1] != "/settings" && link[1] != "/auth/mfa/setup" { // one's own
				links = append(links, link[1])
			}
		}
		return links, body
	}
	links, body := page("/mrp/genealogy")
	require.Equal(t, []string{"/", "/portal/app"}, links, "somebody without any permission")
	require.NotContains(t, body, "Kepegawaian", "an empty part of the menu")
	require.NotContains(t, body, "Keuangan / Finance", "a heading with nothing below it")
	require.NotContains(t, body, "Buat baru")

	links, body = page("/mrp/work-orders/5/dispatch", "mrp.operator", "sales.order.create", "sales.order.view", "qms.ncr.view")
	require.Equal(t, []string{"/sales/orders/new", "/", "/sales/orders", "/mrp/dispatch", "/mrp/boms", "/mrp/scheduling", "/mrp/exceptions", "/mrp/quality", "/mrp/wip-locations/manage", "/mrp/genealogy", "/mrp/analytics", "/portal/app"}, links, "quality is not in this profile")
	require.Regexp(t, `href="/mrp/dispatch" class="nav-item active" aria-current="page"`, body, "the page of an order belongs to the orders")
	require.Equal(t, 1, strings.Count(body, `aria-current="page"`))
	require.Equal(t, 1, strings.Count(body, `data-sidebar-menu open`))

	_, body = page("/accounting/fixed-assets/categories", "finance.gl.view")
	require.Regexp(t, `href="/accounting/fixed-assets/categories" class="nav-item active"`, body, "the longest address wins")
	require.Equal(t, 1, strings.Count(body, `aria-current="page"`))

	recorder := httptest.NewRecorder()
	require.NoError(t, engine.Render(recorder, "pages/mrp/trace.html", view.TemplateData{Data: map[string]any{"Lot": ""}}))
	require.Greater(t, strings.Count(recorder.Body.String(), `class="nav-item`), 80, "nobody knows who asks")
}

func TestEveryMenuEntryIsInBothLanguages(t *testing.T) {
	seen := map[string]bool{}
	view.Menu(func(item view.MenuItem) {
		require.Equal(t, 2, len(strings.Split(item.Label, " / ")), item.Label)
		require.True(t, strings.HasPrefix(item.Path, "/"), item.Path)
		require.False(t, seen[item.Path], "twice: %s", item.Path)
		seen[item.Path] = true
	})
	require.Greater(t, len(seen), 100)
}
