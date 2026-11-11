package view_test

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/app"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

// The AP exception queue is a v0.11 surface that v0.10-core answers with 404.
// Both the AP list button and the sidebar entry must be left out of the HTML
// under v0.10-core and stay present under v0.11-finance, full, and an engine
// built without a profile.
func TestAPExceptionLinksFollowReleaseProfile(t *testing.T) {
	const link = `href="/finance/ap/exceptions"`

	tests := []struct {
		name    string
		options []view.Option
		want    bool
	}{
		{name: "v0.10-core", options: []view.Option{view.WithPathAllowed(app.ReleaseProfileV010Core.AllowsPath)}, want: false},
		{name: "v0.11-finance", options: []view.Option{view.WithPathAllowed(app.ReleaseProfileV011Finance.AllowsPath)}, want: true},
		{name: "full", options: []view.Option{view.WithPathAllowed(app.ReleaseProfileFull.AllowsPath)}, want: true},
		{name: "no profile", want: true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			engine, err := view.NewEngine(test.options...)
			require.NoError(t, err)

			recorder := httptest.NewRecorder()
			err = engine.Render(recorder, "pages/ap/ap_invoice_list.html", view.TemplateData{
				Title:       "AP Invoices",
				CurrentPath: "/finance/ap/invoices",
				Data:        map[string]any{"Invoices": nil},
			})
			require.NoError(t, err)
			body := recorder.Body.String()

			// Neighbouring AP links are unaffected, and the sidebar is part of
			// the rendered page, so the count covers button plus sidebar entry.
			require.Contains(t, body, `href="/finance/ap/payments"`)
			if test.want {
				require.Equal(t, 2, strings.Count(body, link), "AP list button and sidebar entry")
			} else {
				require.NotContains(t, body, link)
			}
		})
	}
}

// QMS is served only by the full profile. The sidebar's QMS menu must be left
// out under both bounded profiles and stay present under full and an engine
// built without a profile.
func TestQMSLinksFollowReleaseProfile(t *testing.T) {
	const link = `href="/qms/ncrs"`

	tests := []struct {
		name    string
		options []view.Option
		want    bool
	}{
		{name: "v0.10-core", options: []view.Option{view.WithPathAllowed(app.ReleaseProfileV010Core.AllowsPath)}, want: false},
		{name: "v0.11-finance", options: []view.Option{view.WithPathAllowed(app.ReleaseProfileV011Finance.AllowsPath)}, want: false},
		{name: "full", options: []view.Option{view.WithPathAllowed(app.ReleaseProfileFull.AllowsPath)}, want: true},
		{name: "no profile", want: true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			engine, err := view.NewEngine(test.options...)
			require.NoError(t, err)

			recorder := httptest.NewRecorder()
			err = engine.Render(recorder, "pages/ap/ap_invoice_list.html", view.TemplateData{
				Title:       "AP Invoices",
				CurrentPath: "/finance/ap/invoices",
				Data:        map[string]any{"Invoices": nil},
			})
			require.NoError(t, err)
			body := recorder.Body.String()

			// The neighbouring CMMS menu is unaffected.
			require.Contains(t, body, `href="/cmms/work-orders"`)
			if test.want {
				require.Contains(t, body, link)
				require.Contains(t, body, `href="/qms/dashboard"`)
			} else {
				require.NotContains(t, body, `href="/qms/`)
			}
		})
	}
}
