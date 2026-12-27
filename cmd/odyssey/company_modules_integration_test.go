//go:build integration

package main

import (
	"fmt"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/cmms"
	"github.com/odyssey-erp/odyssey-erp/internal/duties"
	"github.com/odyssey-erp/odyssey-erp/internal/modules"
	"github.com/odyssey-erp/odyssey-erp/internal/notifications"
)

// TestACompanyDoesWithoutAModule: it leaves the menu, the pages, the notices and the worker of that company, and nothing of
// it is lost.
func TestACompanyDoesWithoutAModule(t *testing.T) {
	f := newHTTPSuite(t)
	company, _, _ := f.company("A")
	other, _, _ := f.company("B")
	f.user("chief", company, "org.edit", "cmms.plan.view", "cmms.plan.manage", "cmms.asset.view", "cmms.work_order.view", "crm.view", "hr.view", "payroll.view", "master.view", "master.import", "hr.employee.admin")
	f.user("staff", company, "cmms.asset.view", "cmms.work_order.view")
	f.user("far", other, "org.edit", "cmms.asset.view", "cmms.work_order.view")
	chief, staff, far := f.signIn("chief"), f.signIn("staff"), f.signIn("far")
	flip := func(c *sweepClient, module string, on bool) string {
		return does(c, modules.Page, url.Values{"module": {module}, "on": {fmt.Sprint(on)}})
	}
	const list = "/cmms/work-orders"
	link := `href="` + list + `"`
	require.Contains(t, page(staff, list), link)
	require.Equal(t, http.StatusForbidden, staff.do(http.MethodGet, modules.Page, nil, nil).Code)
	require.Equal(t, http.StatusForbidden, staff.do(http.MethodPost, modules.Page, url.Values{"module": {"cmms"}, "on": {"false"}}, nil).Code)
	require.NotContains(t, flip(chief, "accounting", false), "was saved", "it is always there")

	// Maintenance with a schedule that is due, and a work order for the staff.
	asset := f.id(`INSERT INTO assets(company_id,code,name) VALUES($1,'P1','Pump') RETURNING id`, company)
	f.exec(`INSERT INTO pm_schedules(company_id,asset_id,name,frequency_type,frequency_value,next_due_date,active) VALUES($1,$2,'Oil','DAILY',30,CURRENT_DATE,TRUE)`, company, asset)
	orders := func() int64 {
		service := cmms.NewService(cmms.NewRepository(f.pool))
		_, err := service.GenerateAllPMWorkOrders(t.Context(), f.id(`SELECT MIN(id) FROM users`))
		require.NoError(t, err)
		return f.id(`SELECT COUNT(*) FROM work_orders WHERE company_id=$1`, company)
	}
	inbox := notifications.NewRepository(f.pool)
	told := func() int64 {
		_, err := duties.NewTeller(f.pool, notifications.NewDispatcher(notifications.NewService(inbox), inbox, noQueue{}, nil), func(string) bool { return true }).TellDaily(t.Context(), time.Now())
		require.NoError(t, err)
		return f.id(`SELECT COUNT(*) FROM notifications WHERE recipient_id=(SELECT MIN(user_id) FROM rbac_user_role_assignments WHERE company_id=$1) AND type IN ('maintenance_due','work_orders_due')`, company)
	}

	require.Contains(t, flip(chief, "cmms", false), "was saved")
	require.NotContains(t, page(staff, "/"), link)
	for _, path := range []string{list, list + "/new", "/cmms/assets", fmt.Sprintf("/cmms/assets/%d", asset)} {
		w := staff.do(http.MethodGet, path, nil, nil)
		require.Equal(t, http.StatusNotFound, w.Code, path)
		require.Contains(t, w.Body.String(), "This company does not use Maintenance", path)
	}
	require.Equal(t, http.StatusNotFound, staff.do(http.MethodPost, list, nil, nil).Code)
	require.Contains(t, page(far, list), link, "another company uses it")
	require.Zero(t, orders())
	require.Zero(t, told())
	require.Contains(t, flip(chief, "cmms", true), "was saved")
	require.Contains(t, page(staff, fmt.Sprintf("/cmms/assets/%d", asset)), "Pump")
	require.EqualValues(t, 1, told())
	require.EqualValues(t, 1, orders())

	// One needs the other.
	require.Contains(t, page(chief, "/masterdata/import"), "Employees")
	f.id(`INSERT INTO hr_employees(company_id,employee_number,name,email,hire_date) VALUES($1,'E1','Ayu','ayu@example.test',CURRENT_DATE) RETURNING id`, company)
	require.Contains(t, flip(chief, "hr", false), "Still needed by: Payroll")
	require.Contains(t, flip(chief, "payroll", false), "was saved")
	claim := f.id(`INSERT INTO hr_expense_claims(company_id,employee_id,claim_date,category,amount,status) VALUES($1,(SELECT MIN(id) FROM hr_employees WHERE company_id=$1),CURRENT_DATE,'Taxi',45,'PENDING') RETURNING id`, company)
	require.Contains(t, flip(chief, "hr", false), "Expense claims are not decided or not paid yet")
	f.exec(`UPDATE hr_expense_claims SET status='REJECTED' WHERE id=$1`, claim)
	require.Contains(t, flip(chief, "hr", false), "was saved")
	require.Contains(t, flip(chief, "payroll", true), "Switch this on first: Personnel")
	require.NotContains(t, page(chief, "/masterdata/import"), "Employees", "nor from a file")
	f.atOnce("chief", modules.Page, url.Values{"module": {"hr"}, "on": {"true"}})
	require.Contains(t, flip(chief, "payroll", true), "was saved")

	// Nothing is left where nobody reaches it, and nobody is asked for what the company does without.
	rule := func() string {
		var rule string
		require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT CASE WHEN company_uses($1,'qms') THEN 'asks' ELSE 'OFF' END`, company).Scan(&rule))
		return rule
	}
	hold := f.id(`INSERT INTO qms_holds(company_id,reference_module,reference_id,reason,created_by) VALUES($1,'GRN',1,'x',$2) RETURNING id`, company, f.id(`SELECT MIN(id) FROM users`))
	require.Contains(t, flip(chief, "qms", false), "Goods are still on hold")
	require.Equal(t, "asks", rule())
	f.exec(`UPDATE qms_holds SET status='RELEASED' WHERE id=$1`, hold)
	require.Contains(t, flip(chief, "qms", false), "was saved")
	require.Equal(t, "OFF", rule())
	require.EqualValues(t, 7, f.id(`SELECT COUNT(*) FROM audit_logs WHERE company_id=$1 AND action LIKE 'company.module.%'`, company))
}

// TestWhatKeepsAModuleOn can be asked of every module.
func TestWhatKeepsAModuleOn(t *testing.T) {
	f := newHTTPSuite(t)
	company, _, _ := f.company("A")
	user := f.user("boss", company, "org.edit")
	store := modules.NewStore(f.pool)
	for i := len(modules.All) - 1; i >= 0; i-- { // payroll before personnel
		require.NoError(t, store.Switch(t.Context(), company, user, modules.All[i].Key, false), modules.All[i].Key)
	}
	off, err := store.Off(t.Context(), company)
	require.NoError(t, err)
	require.Len(t, off, len(modules.All))
}
