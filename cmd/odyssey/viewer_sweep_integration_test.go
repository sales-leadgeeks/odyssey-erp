//go:build integration

package main

import (
	"fmt"
	"net/http"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// viewerMay lists what somebody may send who only looks: it stores nothing of the company.
// Or they take part themselves, which the handler checks and not the permission.
var viewerMay = map[string]string{
	"POST /hr/checklists/tasks/{tid}/done":                  "the task of whoever it is assigned to",
	"POST /hr/checklists/tasks/{tid}/skip":                  "the task of whoever it is assigned to",
	"POST /hr/performance/reviews/{pid}/goals":              "one's own review, or that of somebody whom one manages",
	"POST /hr/performance/reviews/{pid}/goals/{gid}/delete": "one's own review, or that of somebody whom one manages",
	"POST /hr/performance/reviews/{pid}/goals/{gid}/update": "one's own review, or that of somebody whom one manages",
	"POST /hr/performance/reviews/{pid}/manager":            "the review of somebody whom one manages",
	"POST /hr/performance/reviews/{pid}/self":               "one's own review",
	"POST /projects/hours/decisions":                        "whoever manages the project; TestAProjectFromPlanToApprovedHours",
	"POST /report/sample":                                   "a sample PDF; nothing is stored",
}

// TestAViewerChangesNothing gives a user every permission to look, and none to change, and sends every form there is.
func TestAViewerChangesNothing(t *testing.T) {
	for _, profile := range releaseProfiles {
		t.Run(profile, func(t *testing.T) {
			f := newHTTPSuiteFor(t, profile)
			company, _, _ := f.company("A")
			user := f.user("viewer", company)
			role := f.id(`INSERT INTO roles(name,description) VALUES($1,'suite') RETURNING id`, "looks-"+f.suffix)
			f.exec(`INSERT INTO role_permissions(role_id,permission_id) SELECT $1,id FROM permissions WHERE name LIKE '%.view' OR name LIKE 'finance.view\_%' OR name LIKE 'finance.export\_%' OR name IN ('hr.compensation.view','payroll.payslip.own','payroll.payslip.manager')`, role)
			f.exec(`INSERT INTO user_roles(user_id,role_id) VALUES($1,$2)`, user, role)
			f.exec(`INSERT INTO rbac_user_role_assignments(company_id,user_id,role_id) VALUES($1,$2,$3)`, company, user, role)
			c := f.signIn("viewer")
			var open []string
			for _, e := range sweepRoutes(t, f.router, profile) {
				key := e.Method + " " + e.Pattern
				if e.Method == http.MethodGet || publicRoutes[key] != "" || selfService[key] != "" || viewerMay[key] != "" || isMachineEndpoint(e.Pattern) {
					continue
				}
				if w := c.do(e.Method, sweepPath(e.Pattern), nil, nil); !refused(w) {
					open = append(open, fmt.Sprintf("%s -> %d", key, w.Code))
				}
			}
			sort.Strings(open)
			require.Empty(t, open, "%d routes take changes from somebody who may only look:\n%s", len(open), strings.Join(open, "\n"))
		})
	}
}
