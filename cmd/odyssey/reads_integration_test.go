//go:build integration

package main

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// writingPages are opened with GET and write all the same, each for the reason given.
var writingPages = map[string]string{
	"/documents/library/new": "gives a new company its first classifications and a rule for numbers, once",
}

// TestOpeningAPageChangesNothing: a link on another site opens a page with the session of whoever follows it
// (internal/app/arrive.go), so a page must not do anything.
func TestOpeningAPageChangesNothing(t *testing.T) { openEverything(t) }

// TestRealisticOpeningAPageChangesNothing does so with the records of a working company.
func TestRealisticOpeningAPageChangesNothing(t *testing.T) { openEverything(t) }

func openEverything(t *testing.T) {
	f := newHTTPSuiteFor(t, "full")
	user := f.user("reader", f.id(`SELECT MIN(id) FROM companies`))
	f.exec(`INSERT INTO role_permissions(role_id,permission_id) SELECT ur.role_id,p.id FROM user_roles ur, permissions p WHERE ur.user_id=$1 ON CONFLICT DO NOTHING`, user)
	c := f.signIn("reader")
	writes := f.watchWrites()
	writes()
	var wrote []string
	opened := 0
	for _, e := range sweepRoutes(t, f.router, "full") {
		if e.Method != http.MethodGet || strings.HasSuffix(e.Pattern, "*") || writingPages[e.Pattern] != "" {
			continue
		}
		paths := []string{}
		for id := 1; id <= 3; id++ {
			paths = append(paths, pathParam.ReplaceAllString(e.Pattern, fmt.Sprint(id)))
		}
		for _, path := range slices.Compact(paths) {
			if c.do(http.MethodGet, path, nil, http.Header{"Accept": {"text/html"}}).Code < 400 {
				opened++
			}
			if changed := writes(); len(changed) > 0 {
				wrote = append(wrote, path+": "+strings.Join(changed, ", "))
			}
		}
	}
	t.Logf("%d pages opened", opened)
	require.Greater(t, opened, 200)
	require.Empty(t, wrote)
}
