//go:build integration

package main

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/variance"
)

// TestVarianceAndBoardPacksStayInTheirCompany follows a rule from the form to
// the exported snapshot and a board pack, with an outsider trying each step.
func TestVarianceAndBoardPacksStayInTheirCompany(t *testing.T) {
	f := newHTTPSuite(t)
	company, _, _ := f.company("A")
	other, _, _ := f.company("B")
	f.user("analyst", company, "finance.period.close", "finance.boardpack")
	f.user("outsider", other, "finance.period.close", "finance.boardpack")
	previous, previousLedger := f.period(company, 2078, 1)
	current, currentLedger := f.period(company, 2078, 2)
	account := f.id(`INSERT INTO accounts(code,name,type,company_id) VALUES($1,'=Sales','REVENUE',$2) RETURNING id`, "V"+f.suffix[4:], company)
	for ledger, amount := range map[int64]int{previousLedger: 100, currentLedger: 150} {
		entry := f.id(`INSERT INTO journal_entries(period_id,date,source_module,memo,status,company_id) SELECT id,start_date,'SUITE','x','POSTED',$2 FROM periods WHERE id=$1 RETURNING id`, ledger, company)
		f.exec(`INSERT INTO journal_lines(je_id,account_id,debit,credit,dim_company_id) VALUES($1,$2,$3,0,$4)`, entry, account, amount, company)
	}
	c, outsider := f.signIn("analyst"), f.signIn("outsider")
	rules := func(company int64) int64 {
		return f.id(`SELECT COUNT(*) FROM variance_rules WHERE company_id=$1`, company)
	}
	create := func(c *sweepClient, base, compare int64, threshold string) {
		require.Equal(t, http.StatusSeeOther, c.do(http.MethodPost, "/variance/rules", url.Values{"name": {"Rule " + f.suffix}, "company_id": {fmt.Sprint(other)}, "comparison_type": {"ACTUAL_VS_ACTUAL"},
			"base_period_id": {fmt.Sprint(base)}, "compare_period_id": {fmt.Sprint(compare)}, "threshold_percent": {threshold}}, nil).Code)
	}
	create(c, current, previous, "NaN")
	require.Zero(t, rules(company))
	create(c, current, previous, "")
	create(c, current, previous, "40")
	require.EqualValues(t, 2, rules(company))
	require.Zero(t, rules(other), "the company in the form is ignored")

	page := c.do(http.MethodGet, "/variance/rules", nil, nil)
	require.Equal(t, http.StatusOK, page.Code, "a rule without thresholds does not break the page")
	require.Contains(t, page.Body.String(), "Rule "+f.suffix)
	require.NotContains(t, outsider.do(http.MethodGet, "/variance/rules", nil, nil).Body.String(), "Rule "+f.suffix)

	rule := f.id(`SELECT id FROM variance_rules WHERE company_id=$1 AND threshold_percent=40`, company)
	snapshot := url.Values{"rule_id": {fmt.Sprint(rule)}, "period_id": {fmt.Sprint(current)}}
	outsider.do(http.MethodPost, "/variance/snapshots", snapshot, nil)
	snapshots := func() int64 { return f.id(`SELECT COUNT(*) FROM variance_snapshots WHERE rule_id=$1`, rule) }
	require.Zero(t, snapshots())
	c.do(http.MethodPost, "/variance/snapshots", snapshot, nil)
	require.EqualValues(t, 1, snapshots())
	id := f.id(`SELECT id FROM variance_snapshots WHERE rule_id=$1`, rule)
	require.NoError(t, variance.NewService(variance.NewRepository(f.pool)).ProcessSnapshot(t.Context(), 0, id))
	export := fmt.Sprintf("/variance/snapshots/%d/export", id)
	csv := c.do(http.MethodGet, export, nil, nil).Body.String()
	require.Contains(t, csv, "150.00,100.00,50.00,50.00,true", "50 percent up, flagged from 40")
	require.NotContains(t, csv, ",=Sales", "a spreadsheet must not run an account name")
	for _, path := range []string{export, strings.TrimSuffix(export, "/export")} {
		require.Equal(t, http.StatusNotFound, outsider.do(http.MethodGet, path, nil, nil).Code, path)
	}

	template := f.id(`SELECT MIN(id) FROM board_pack_templates WHERE is_active`)
	pack := url.Values{"company_id": {fmt.Sprint(company)}, "period_id": {fmt.Sprint(current)}, "template_id": {fmt.Sprint(template)}, "variance_snapshot_id": {fmt.Sprint(id)}}
	packs := func() int64 { return f.id(`SELECT COUNT(*) FROM board_packs WHERE period_id=$1`, current) }
	outsider.do(http.MethodPost, "/board-packs", pack, nil)
	require.Zero(t, packs())
	c.do(http.MethodPost, "/board-packs", pack, nil)
	require.EqualValues(t, 1, packs())
	detail := fmt.Sprintf("/board-packs/%d", f.id(`SELECT id FROM board_packs WHERE period_id=$1`, current))
	require.Equal(t, http.StatusOK, c.do(http.MethodGet, detail, nil, nil).Code)
	for _, path := range []string{detail, detail + "/download"} {
		require.Equal(t, http.StatusNotFound, outsider.do(http.MethodGet, path, nil, nil).Code, path)
	}
	require.NotContains(t, outsider.do(http.MethodGet, "/board-packs?company_id="+fmt.Sprint(company), nil, nil).Body.String(), detail)
	require.NotContains(t, outsider.do(http.MethodGet, "/board-packs/new?company_id="+fmt.Sprint(company), nil, nil).Body.String(), fmt.Sprintf(`value="%d"`, current))
}

func TestReportSchedulesCanBeSwitchedOffAndOnAgain(t *testing.T) {
	f := newHTTPSuite(t)
	company, _, _ := f.company("A")
	other, _, _ := f.company("B")
	foreign := f.id(`INSERT INTO departments(company_id,code,name) VALUES($1,'D','Dept') RETURNING id`, other)
	f.user("controller", company, "finance.gl.view", "finance.gl.edit")
	f.user("outsider", other, "finance.gl.view", "finance.gl.edit")
	c, outsider := f.signIn("controller"), f.signIn("outsider")
	const page = "/accounting/report-schedules"
	to := f.email("cfo")
	create := func(recipients, department string) int {
		return c.do(http.MethodPost, page, url.Values{"report_type": {"PNL"}, "frequency": {"WEEKLY"}, "period_offset_months": {"-1"}, "recipients": {recipients}, "department_id": {department}}, nil).Code
	}
	require.Equal(t, http.StatusBadRequest, create("not an address", ""))
	require.Equal(t, http.StatusBadRequest, create(to, fmt.Sprint(foreign)), "another company's department")
	require.Equal(t, http.StatusSeeOther, create(to, ""))
	id := f.id(`SELECT id FROM report_schedules WHERE company_id=$1`, company)
	f.exec(`UPDATE report_schedules SET last_sent_at='2026-02-03 04:05' WHERE id=$1`, id)

	w := c.do(http.MethodGet, page, nil, nil)
	require.Equal(t, http.StatusOK, w.Code)
	for _, text := range []string{to, "2026-02-03 04:05", "Disable"} {
		require.Contains(t, w.Body.String(), text)
	}
	require.NotContains(t, outsider.do(http.MethodGet, page, nil, nil).Body.String(), to)
	toggle := fmt.Sprintf("%s/%d/toggle", page, id)
	active := func() string { return f.text(`SELECT is_active::text FROM report_schedules WHERE id=$1`, id) }
	outsider.do(http.MethodPost, toggle, nil, nil)
	require.Equal(t, "true", active())
	c.do(http.MethodPost, toggle, nil, nil)
	require.Equal(t, "false", active())
	require.Contains(t, c.do(http.MethodGet, page, nil, nil).Body.String(), "Enable")
	c.do(http.MethodPost, toggle, nil, nil)
	require.Equal(t, "true", active())
}

// TestGroupFiguresNeedEveryCompany: consolidation and eliminations span
// companies, so the user has to work in all of them.
func TestGroupFiguresNeedEveryCompany(t *testing.T) {
	for month, profile := range []string{"v0.11-finance", "full"} {
		t.Run(profile, func(t *testing.T) {
			f := newHTTPSuiteFor(t, profile)
			company, _, _ := f.company("A")
			sister, _, _ := f.company("B")
			stranger, _, _ := f.company("C")
			permissions := []string{shared.PermFinanceConsolView, shared.PermFinanceConsolManage}
			manager := f.user("manager", company, permissions...)
			f.exec(`INSERT INTO rbac_user_role_assignments(company_id,user_id,role_id) SELECT $1,user_id,role_id FROM rbac_user_role_assignments WHERE user_id=$2`, sister, manager)
			_, ledger := f.period(company, 2085, month+1)
			code := f.text(`SELECT code FROM periods WHERE id=$1`, ledger)
			c := f.signIn("manager")
			require.Equal(t, http.StatusSeeOther, c.do(http.MethodPost, "/company/select", url.Values{"company_id": {fmt.Sprint(company)}}, nil).Code)
			group := func(name string, members ...int64) int {
				id := f.id(`INSERT INTO consol_groups(name,reporting_currency) VALUES($1,'IDR') RETURNING id`, name+f.suffix)
				for _, m := range members {
					f.exec(`INSERT INTO consol_members(group_id,company_id) VALUES($1,$2)`, id, m)
				}
				return c.do(http.MethodGet, fmt.Sprintf("/finance/consol/tb?group=%d&period=%s", id, code), nil, nil).Code
			}
			require.Equal(t, http.StatusOK, group("ours", company, sister))
			require.Equal(t, http.StatusNotFound, group("wider", company, stranger))
			require.Equal(t, http.StatusNotFound, group("theirs", stranger))
			require.Equal(t, http.StatusNotFound, group("empty"))

			rule := func(source, target int64) int64 {
				c.do(http.MethodPost, "/eliminations/rules", url.Values{"name": {"R" + f.suffix}, "source_company_id": {fmt.Sprint(source)}, "target_company_id": {fmt.Sprint(target)}, "account_src": {"1"}, "account_tgt": {"2"}}, nil)
				return f.id(`SELECT COUNT(*) FROM elimination_rules WHERE source_company_id=$1 AND target_company_id=$2`, source, target)
			}
			require.EqualValues(t, 1, rule(company, sister))
			require.Zero(t, rule(company, stranger))
			require.Zero(t, rule(sister, stranger))
			require.Contains(t, c.do(http.MethodGet, "/eliminations/rules", nil, nil).Body.String(), "R"+f.suffix)

			// A rule belongs to a group only if that consolidates both sides.
			ruleFor := func(group string) int64 {
				id := f.text(`SELECT id::text FROM consol_groups WHERE name=$1`, group+f.suffix)
				c.do(http.MethodPost, "/eliminations/rules", url.Values{"group_id": {id}, "name": {group}, "source_company_id": {fmt.Sprint(company)}, "target_company_id": {fmt.Sprint(sister)}, "account_src": {"1"}, "account_tgt": {"2"}}, nil)
				return f.id(`SELECT COUNT(*) FROM elimination_rules WHERE group_id=$1::bigint`, id)
			}
			require.EqualValues(t, 1, ruleFor("ours"))
			require.Zero(t, ruleFor("wider"))
		})
	}
}

func TestApprovalPoliciesBelongToTheirCompany(t *testing.T) {
	f := newHTTPSuiteFor(t, "v0.11-finance")
	company, _, _ := f.company("A")
	other, _, _ := f.company("B")
	manager := f.user("manager", company, "approvals.inbox", "approvals.policy.admin")
	c := f.signIn("manager")
	f.exec(`INSERT INTO approval_policies(name,module,company_id,min_amount,created_by) VALUES($1,'PO',$2,0,$3)`, "THEIRS"+f.suffix, other, manager)
	w := c.do(http.MethodPost, "/approvals/policies", url.Values{"name": {"OURS" + f.suffix}, "module": {"PO"}, "company_id": {fmt.Sprint(other)}, "min_amount": {"0"}, "step_name": {"One"}, "approver_kind": {"user"}, "approver_user_id": {fmt.Sprint(manager)}}, nil)
	require.Equal(t, http.StatusSeeOther, w.Code)
	require.EqualValues(t, company, f.id(`SELECT company_id FROM approval_policies WHERE name=$1`, "OURS"+f.suffix), "the company in the form is ignored")
	page := c.do(http.MethodGet, "/approvals/policies", nil, nil).Body.String()
	require.Contains(t, page, "OURS"+f.suffix)
	require.NotContains(t, page, "THEIRS"+f.suffix)
}
