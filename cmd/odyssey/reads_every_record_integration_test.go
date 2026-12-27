//go:build integration

package main

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/app"
)

// TestRealisticRecordsOpen: no page of a record fails, whichever of the first records of a company it is about. Following
// links finds a few of them only.
func TestRealisticRecordsOpen(t *testing.T) {
	const each = 8
	f := newHTTPSuiteFor(t, "full")
	statements := app.RecordsOfPaths()
	var routes []app.RouteEntry
	for _, e := range sweepRoutes(t, f.router, "full") {
		if e.Method == http.MethodGet && statements[e.Pattern] != "" && len(pathParam.FindAllString(e.Pattern, -1)) == 1 {
			routes = append(routes, e)
		}
	}
	var failed []string
	opened := 0
	for _, company := range strings.Fields(f.text(`SELECT STRING_AGG(id::text,' ' ORDER BY id) FROM companies`)) {
		var number int64
		_, err := fmt.Sscan(company, &number)
		require.NoError(t, err)
		user := f.user("reads"+company, number)
		f.exec(`INSERT INTO role_permissions(role_id,permission_id) SELECT ur.role_id,p.id FROM user_roles ur, permissions p WHERE ur.user_id=$1 ON CONFLICT DO NOTHING`, user)
		c := f.signIn("reads" + company)
		for _, e := range routes {
			all := strings.Replace(statements[e.Pattern], "= ANY($1)", "IS NOT NULL", 1)
			for _, id := range strings.Fields(f.text(`SELECT COALESCE(STRING_AGG(id::text,' '),'') FROM (SELECT r.id FROM (`+all+`) r(id,company_id) WHERE r.company_id=$1::bigint ORDER BY r.id LIMIT $2) x`, company, each)) {
				path := pathParam.ReplaceAllString(e.Pattern, id)
				code := c.do(http.MethodGet, path, nil, http.Header{"Accept": {"text/html"}}).Code
				if code < http.StatusBadRequest {
					opened++
				}
				if code >= http.StatusInternalServerError {
					failed = append(failed, fmt.Sprintf("%s -> %d", path, code))
				}
			}
		}
	}
	t.Logf("%d pages opened", opened)
	require.Greater(t, opened, 250)
	require.Empty(t, failed)
}
