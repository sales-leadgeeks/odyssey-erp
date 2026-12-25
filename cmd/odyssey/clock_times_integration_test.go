//go:build integration

package main

import (
	"fmt"
	"net/http"
	"net/url"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// TestTypedTimesAreThoseOfTheBusiness: what somebody types stands on the page again, and is that moment in
// Jakarta wherever the server is.
func TestTypedTimesAreThoseOfTheBusiness(t *testing.T) {
	for _, profile := range []string{"v0.10-core", "full"} {
		t.Run(profile, func(t *testing.T) {
			f := newHTTPSuiteFor(t, profile)
			company, _, _ := f.company("A")
			employee := f.employee(company, "Ayu")
			deputy := f.user("deputy", company)
			_, c := f.everything("boss", company)
			_, said := c.tell("/hr/attendance/record", url.Values{"employee_id": {fmt.Sprint(employee)}, "date": {"2095-01-05"}, "check_in": {"08:30"}, "check_out": {"17:30"}, "status": {"PRESENT"}})
			require.Contains(t, said, "05 Jan 2095 08:30")
			require.Contains(t, said, "05 Jan 2095 17:30")
			moments := `SELECT TO_CHAR(check_in AT TIME ZONE 'UTC','DD HH24:MI')||' '||TO_CHAR(check_out AT TIME ZONE 'UTC','DD HH24:MI') FROM hr_attendance WHERE employee_id=$1 AND attendance_date=$2`
			require.Equal(t, "05 01:30 05 10:30", f.text(moments, employee, "2095-01-05"))
			_, said = c.tell("/hr/attendance/record", url.Values{"employee_id": {fmt.Sprint(employee)}, "date": {"2095-01-06"}, "check_in": {"25:99"}, "status": {"PRESENT"}})
			require.Contains(t, said, "Invalid time")
			require.Zero(t, f.id(`SELECT COUNT(*) FROM hr_attendance WHERE employee_id=$1 AND attendance_date='2095-01-06'`, employee), "a time that cannot be read is not left out without a word")

			through := shared.BusinessToday().AddDate(0, 0, 3)
			require.Equal(t, http.StatusSeeOther, c.do(http.MethodPost, "/approvals/delegations", url.Values{"delegate_id": {fmt.Sprint(deputy)}, "ends_at": {through.Format("2006-01-02")}}, nil).Code)
			require.Contains(t, c.do(http.MethodGet, "/approvals", nil, nil).Body.String(), through.Format("02 Jan 2006")+" 23:59")
			require.Equal(t, through.Format("2006-01-02")+" 16:59", f.text(`SELECT TO_CHAR(ends_at AT TIME ZONE 'UTC','YYYY-MM-DD HH24:MI') FROM approval_delegations WHERE delegate_id=$1`, deputy))
		})
	}
}
