//go:build integration

package main

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// everything is a user who holds every permission in the companies.
func (f *httpSuite) everything(name string, companies ...int64) (int64, *sweepClient) {
	user := f.user(name, companies[0])
	role := f.id(`INSERT INTO roles(name,description) VALUES($1,'suite') RETURNING id`, name+f.suffix)
	f.exec(`INSERT INTO role_permissions(role_id,permission_id) SELECT $1,id FROM permissions WHERE name<>'org.edit'`, role)
	f.exec(`INSERT INTO user_roles(user_id,role_id) VALUES($1,$2)`, user, role)
	for _, company := range companies {
		f.exec(`INSERT INTO rbac_user_role_assignments(company_id,user_id,role_id) VALUES($1,$2,$3) ON CONFLICT DO NOTHING`, company, user, role)
	}
	return user, f.signIn(name)
}

func (f *httpSuite) product(company int64, name string) int64 {
	category := f.id(`INSERT INTO categories(code,name) VALUES($1,'x') ON CONFLICT (code, company_id) DO UPDATE SET name='x' RETURNING id`, "C"+f.suffix)
	unit := f.id(`INSERT INTO units(code,name) VALUES($1,'Unit') ON CONFLICT (code) DO UPDATE SET name='Unit' RETURNING id`, "U"+f.suffix)
	return f.id(`INSERT INTO products(sku,name,category_id,unit_id,price,company_id) VALUES($1,$1,$2,$3,1,$4) RETURNING id`, name+f.suffix, category, unit, company)
}

func (f *httpSuite) employee(company int64, name string) int64 {
	return f.id(`INSERT INTO hr_employees(company_id,employee_number,name,email,hire_date) VALUES($1,$2,$2,$2,'2020-01-01') RETURNING id`, company, name+f.suffix)
}

// TestABodyCannotBeHiddenFromTheRecordCheck sends JSON under the names of other
// content types, and records under the names of other fields.
func TestABodyCannotBeHiddenFromTheRecordCheck(t *testing.T) {
	f := newHTTPSuite(t)
	a, _, _ := f.company("A")
	b, _, _ := f.company("B")
	_, c := f.everything("outsider", b)
	warehouse := f.warehouse(a, "W")
	bin := f.id(`INSERT INTO wms_bins(company_id,warehouse_id,code,name) VALUES($1,$2,'B1','B1') RETURNING id`, a, warehouse)
	theirs, own := f.product(a, "THEIRS"), f.product(b, "OWN")
	ownBin := f.id(`INSERT INTO wms_bins(company_id,warehouse_id,code,name) VALUES($1,$2,'B1','B1') RETURNING id`, b, f.warehouse(b, "X"))
	put := func(contentType, body string) int {
		return c.sendAs(contentType, http.MethodPost, "/wms/putaway", body).Code
	}
	foreign := fmt.Sprintf(`{"ProductID":%d,"BinID":%d,"Quantity":1}`, theirs, bin)
	require.Equal(t, http.StatusCreated, put("application/json", fmt.Sprintf(`{"ProductID":%d,"BinID":%d,"Quantity":1}`, own, ownBin)))
	require.Equal(t, http.StatusBadRequest, put("application/json", foreign))
	require.Equal(t, http.StatusBadRequest, put("text/plain", foreign))
	require.Equal(t, http.StatusBadRequest, put("application/json", fmt.Sprintf(`{"ProductID":%d,"BinID":%d,"Quantity":1}`, own, bin)))
	for _, hidden := range []string{"multipart/form-data", "multipart/mixed"} {
		require.GreaterOrEqual(t, put(hidden, foreign), 400, hidden)
	}
	// A form is sent back to the page with what was missing; below it shows that nothing was stored.
	require.Equal(t, http.StatusSeeOther, put("application/x-www-form-urlencoded", foreign))
	require.Equal(t, http.StatusSeeOther, put("application/x-www-form-urlencoded", strings.Repeat("a", 11<<20)+foreign))
	require.Equal(t, http.StatusBadRequest, put("application/x-www-form-urlencoded", fmt.Sprintf("product_id=%d&bin_id=%d&quantity=1", own, bin)))
	require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM wms_putaway_tasks WHERE company_id=$1`, b))
	require.Zero(t, f.id(`SELECT COUNT(*) FROM wms_putaway_tasks WHERE company_id=$1 AND (bin_id=$2 OR product_id=$3)`, b, bin, theirs))
}

// TestProjectPartsBelongToTheProjectInTheAddress: the body cannot name another
// project, nor an employee of another company.
func TestProjectPartsBelongToTheProjectInTheAddress(t *testing.T) {
	f := newHTTPSuite(t)
	a, _, _ := f.company("A")
	b, _, _ := f.company("B")
	user, c := f.everything("manager", b)
	project := func(company int64) int64 {
		return f.id(`INSERT INTO projects(company_id,code,name,created_by) VALUES($1,$2,'x',$3) RETURNING id`, company, fmt.Sprintf("P%d", company), user)
	}
	theirs, own := project(a), project(b)
	post := func(project int64, part, body string) int {
		return c.sendJSON(http.MethodPost, fmt.Sprintf("/projects/%d/%s", project, part), body).Code
	}
	require.Equal(t, http.StatusBadRequest, post(own, "milestones", fmt.Sprintf(`{"ProjectID":%d,"Name":"x","DueDate":"2026-01-01"}`, theirs)))
	require.Equal(t, http.StatusNotFound, post(theirs, "milestones", `{"Name":"x","DueDate":"2026-01-01"}`))
	require.Equal(t, http.StatusCreated, post(own, "milestones", `{"Name":"x","DueDate":"2026-01-01"}`))
	require.Equal(t, http.StatusBadRequest, post(own, "resources", fmt.Sprintf(`{"EmployeeID":%d,"AllocatedHours":5,"StartDate":"2026-01-01","EndDate":"2026-01-02"}`, f.employee(a, "E1"))))
	require.Equal(t, http.StatusCreated, post(own, "resources", fmt.Sprintf(`{"EmployeeID":%d,"AllocatedHours":5,"StartDate":"2026-01-01","EndDate":"2026-01-02"}`, f.employee(b, "E2"))))
	require.Equal(t, http.StatusCreated, post(own, "expenses", fmt.Sprintf(`{"EmployeeID":%d,"Amount":5}`, f.employee(b, "E3"))))
	require.Zero(t, f.id(`SELECT (SELECT COUNT(*) FROM project_milestones WHERE project_id=$1)+(SELECT COUNT(*) FROM project_resource_allocations WHERE project_id=$1)`, theirs))
}

// TestTheSameNumberInAnotherTableIsNoForeignRecord uses names that mean one
// table in a module and another elsewhere, with a record of another company
// under the same number there.
func TestTheSameNumberInAnotherTableIsNoForeignRecord(t *testing.T) {
	f := newHTTPSuite(t)
	a, _, _ := f.company("A")
	b, _, _ := f.company("B")
	_, c := f.everything("clerk", b)
	employee := f.employee(b, "E")
	number := f.id(`SELECT 1000000 + MOD($1::bigint, 1000000000)`, f.suffix)
	f.exec(`INSERT INTO hr_departments(id,company_id,code,name) VALUES($1,$2,'HRD','own')`, number, b)
	f.exec(`INSERT INTO departments(id,company_id,code,name) VALUES($1,$2,'LEDG','theirs')`, number, a)
	require.Equal(t, http.StatusOK, c.do(http.MethodGet, fmt.Sprintf("/hr/employees?department_id=%d", number), nil, nil).Code)
	form := url.Values{"employee_number": {"N" + f.suffix}, "name": {"New"}, "email": {"new" + f.suffix + "@example.test"}, "hire_date": {"2026-01-05"}, "department_id": {fmt.Sprint(number)}, "employment_type": {"PERMANENT"}}
	require.Equal(t, http.StatusSeeOther, c.do(http.MethodPost, "/hr/employees", form, nil).Code)

	f.exec(`INSERT INTO hr_employee_emergency_contacts(id,company_id,employee_id,name,relationship,phone) VALUES($1,$2,$3,'Old','x','1')`, number, b, employee)
	f.exec(`INSERT INTO crm_contacts(id,company_id,name,created_by) SELECT $1,$2,'theirs',MIN(id) FROM users`, number, a)
	contact := url.Values{"contact_id": {fmt.Sprint(number)}, "name": {"Renamed"}, "relationship": {"x"}, "phone": {"2"}}
	require.Equal(t, http.StatusSeeOther, c.do(http.MethodPost, fmt.Sprintf("/hr/employees/%d/contacts", employee), contact, nil).Code)
	require.Equal(t, "Renamed", f.text(`SELECT name FROM hr_employee_emergency_contacts WHERE id=$1`, number))
}

// TestAfterChangingTheCompany: the page the user came from may show or filter by
// a record that the other company does not have.
func TestAfterChangingTheCompany(t *testing.T) {
	f := newHTTPSuite(t)
	a, customer, supplier := f.company("A")
	b, _, _ := f.company("B")
	_, c := f.everything("both", a, b)
	for from, to := range map[string]string{
		fmt.Sprintf("/finance/ap/invoices?supplier_id=%d", supplier): "/finance/ap/invoices",
		fmt.Sprintf("/sales/customers/%d/edit", customer):            "/sales/customers",
		"/sales/orders":               "/sales/orders",
		"https://elsewhere.example/x": "/",
		"foo":                         "/",
	} {
		c.do(http.MethodPost, "/company/select", url.Values{"company_id": {fmt.Sprint(a)}}, nil)
		w := c.do(http.MethodPost, "/company/select", url.Values{"company_id": {fmt.Sprint(b)}}, http.Header{"Referer": {from}})
		require.Equal(t, to, w.Header().Get("Location"), from)
		require.Equal(t, http.StatusOK, c.do(http.MethodGet, to, nil, nil).Code)
	}
}

// TestAnApproverDecidesForSeveralCompanies: the list of what waits for a user
// spans companies, so its buttons have to as well.
func TestAnApproverDecidesForSeveralCompanies(t *testing.T) {
	f := newHTTPSuite(t)
	a, _, _ := f.company("A")
	b, _, _ := f.company("B")
	user, c := f.everything("approver", a, b)
	requester := f.user("requester", b)
	policy := f.id(`INSERT INTO approval_policies(module,name,company_id,created_by) VALUES('SUITE',$1,$2,$3) RETURNING id`, "p"+f.suffix, b, user)
	step := f.id(`INSERT INTO approval_policy_steps(policy_id,step_order,name,approver_user_id) VALUES($1,1,'x',$2) RETURNING id`, policy, user)
	request := f.id(`INSERT INTO approval_requests(policy_id,module,document_id,company_id,amount,requester_id,current_step,status) VALUES($1,'SUITE',1,$2,1,$3,1,'PENDING') RETURNING id`, policy, b, requester)
	f.exec(`INSERT INTO approval_assignments(request_id,policy_step_id,approver_id,step_order,status,due_at) VALUES($1,$2,$3,1,'PENDING',NOW())`, request, step, user)
	c.do(http.MethodPost, "/company/select", url.Values{"company_id": {fmt.Sprint(a)}}, nil)
	action := fmt.Sprintf("/approvals/%d/approve", request)
	require.Contains(t, c.do(http.MethodGet, "/approvals", nil, nil).Body.String(), action)
	_, stranger := f.everything("stranger", a)
	stranger.do(http.MethodPost, action, nil, nil)
	require.Equal(t, "PENDING", f.text(`SELECT status FROM approval_requests WHERE id=$1`, request))
	require.Equal(t, http.StatusSeeOther, c.do(http.MethodPost, action, nil, nil).Code)
	require.Equal(t, "APPROVED", f.text(`SELECT status FROM approval_requests WHERE id=$1`, request))
}

// TestAPurchaseOrderIsDecidedFromAnotherCompany: the decision has to arrive at
// the order, and one that was taken but not applied can be repeated.
func TestAPurchaseOrderIsDecidedFromAnotherCompany(t *testing.T) {
	f := newHTTPSuite(t)
	a, _, _ := f.company("A")
	b, _, supplier := f.company("B")
	user, c := f.everything("approver", a, b)
	requester := f.user("requester", b)
	policy := f.id(`INSERT INTO approval_policies(module,name,company_id,created_by) VALUES('PO',$1,$2,$3) RETURNING id`, "p"+f.suffix, b, user)
	step := f.id(`INSERT INTO approval_policy_steps(policy_id,step_order,name,approver_user_id) VALUES($1,1,'x',$2) RETURNING id`, policy, user)
	order := func(requested string) (order, request int64) {
		order = f.id(`INSERT INTO pos(number,supplier_id,status,company_id) VALUES('PO-'||nextval('pos_id_seq')||$1,$2,'APPROVAL',$3) RETURNING id`, f.suffix, supplier, b)
		request = f.id(`INSERT INTO approval_requests(policy_id,module,document_id,company_id,amount,requester_id,current_step,status) VALUES($1,'PO',$2,$3,1,$4,1,$5) RETURNING id`, policy, order, b, requester, requested)
		f.exec(`INSERT INTO approval_assignments(request_id,policy_step_id,approver_id,step_order,status,due_at) VALUES($1,$2,$3,1,'PENDING',NOW())`, request, step, user)
		return order, request
	}
	status := func(order int64) string { return f.text(`SELECT status::text FROM pos WHERE id=$1`, order) }
	c.do(http.MethodPost, "/company/select", url.Values{"company_id": {fmt.Sprint(a)}}, nil)
	for decision, want := range map[string]string{"approve": "APPROVED", "reject": "CANCELLED"} {
		id, request := order("PENDING")
		require.Equal(t, http.StatusSeeOther, c.do(http.MethodPost, fmt.Sprintf("/approvals/%d/%s", request, decision), url.Values{"note": {"x"}}, nil).Code)
		require.Equal(t, want, status(id))
	}
	stuck, _ := order("APPROVED") // decided in an earlier release, and not applied
	c.do(http.MethodPost, "/company/select", url.Values{"company_id": {fmt.Sprint(b)}}, nil)
	require.Equal(t, http.StatusSeeOther, c.do(http.MethodPost, fmt.Sprintf("/procurement/pos/%d/approve", stuck), nil, nil).Code)
	require.Equal(t, "APPROVED", status(stuck))
}
