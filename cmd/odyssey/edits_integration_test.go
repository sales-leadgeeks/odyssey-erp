//go:build integration

package main

import (
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/require"
	"golang.org/x/net/html"

	"github.com/odyssey-erp/odyssey-erp/internal/app"
)

// noticesItself are the routes that change a record without editPages, each with its reason.
var noticesItself = map[string]string{
	"/accounting/opening/parts/{part}":                "sends which change of the draft was on the page, and is refused after another one",
	"/delivery/orders/{id}/edit":                      "compares when the draft was changed, in the same transaction",
	"/masterdata/import/{id}":                         "sends what the preview said, and is refused when the file does something else by now",
	"/access/roles/{id}":                              "sends which permissions were on the page, and changes only what was changed there",
	"/hr/checklists/templates/{tid}/update":           "all templates are on one page, with the three fields that this saves",
	"/hr/employees/{id}/update":                       "has no page any more; it changes the fields that it is sent",
	"/projects/hours/{sheetID}":                       "only the person whose hours they are changes them",
	"/finance/ap/matching/{id}":                       "an invoice is matched once",
	"/files/{kind}/{id}":                              "adds a file and changes none that is there",
	"/inventory/lots/movements/{id}":                  "adds the numbers of a movement, and refuses too many",
	"/reports/saved/{id}":                             "makes a new version of the one that was on the page, and is refused when there is a later one",
	"/reports/schedules/{id}":                         "sends which change of the timetable was on the page, and is refused after another one",
	"/accounting/budgets/{id}":                        "compares each month that was changed, in the same transaction",
	"/finance/ar/payment-reversals/{id}":              "a payment is reversed once",
	"/finance/ap/payment-reversals/{id}":              "a payment is reversed once",
	"/portal/admin/conversations/{kind}/{party}":      "adds a message",
	"/procurement/rfqs/{id}/suppliers/{supplierID}":   "sends when the request was changed last, by any answer, and is refused if that is not so any more",
	"/webhooks/connectors/{companyID}/{connectionID}": "a provider sends its news there; GET only checks the address",
	"/profile":          "only the person who has signed in changes it",
	"/customer/profile": "only the customer who has signed in changes it",
	"/supplier/profile": "only the supplier who has signed in changes it",
}

// formTo finds the form of a page that is sent to path, with what is in its fields.
func formTo(t *testing.T, page, path string) (url.Values, bool) {
	t.Helper()
	root, err := html.Parse(strings.NewReader(page))
	require.NoError(t, err)
	attr := func(n *html.Node, name string) (string, bool) {
		for _, a := range n.Attr {
			if a.Key == name {
				return a.Val, true
			}
		}
		return "", false
	}
	var text func(n *html.Node) string
	text = func(n *html.Node) string {
		if n.Type == html.TextNode {
			return n.Data
		}
		all := ""
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			all += text(c)
		}
		return all
	}
	var found *html.Node
	form := url.Values{}
	var walk func(n *html.Node)
	walk = func(n *html.Node) {
		if n.Data == "form" && found == nil {
			if action, _ := attr(n, "action"); action == path {
				found = n
			}
		}
		if found != nil && n.Type == html.ElementNode {
			name, _ := attr(n, "name")
			value, _ := attr(n, "value")
			kind, _ := attr(n, "type")
			_, checked := attr(n, "checked")
			switch {
			case name == "" || n.Data == "input" && kind == "submit" || n.Data == "button" && form.Has(name):
			case n.Data == "button": // the first one is pressed
				form.Add(name, value)
			case n.Data == "input" && (kind == "checkbox" || kind == "radio"):
				if checked {
					form.Add(name, value)
				}
			case n.Data == "input":
				form.Add(name, value)
			case n.Data == "textarea":
				form.Add(name, text(n))
			case n.Data == "select":
				chosen, first := "", true
				var options func(o *html.Node)
				options = func(o *html.Node) {
					if o.Data == "option" {
						value, ok := attr(o, "value")
						if !ok {
							value = text(o)
						}
						if _, selected := attr(o, "selected"); selected || first {
							chosen, first = value, false
						}
					}
					for c := o.FirstChild; c != nil; c = c.NextSibling {
						options(c)
					}
				}
				options(n)
				form.Add(name, chosen)
			}
		}
		inside := found
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
			if inside == nil && found != nil {
				return // the form is read
			}
		}
	}
	walk(root)
	return form, found != nil
}

// TestRealisticEditPagesNoticeOthers opens each page that changes a record, changes the record as somebody else would,
// and saves the page: that is refused, says why, and what the colleague wrote stays. Opened again, it can be saved.
func TestRealisticEditPagesNoticeOthers(t *testing.T) {
	f := newHTTPSuite(t)
	company := f.id(`SELECT id FROM companies WHERE code='NTP-HQ'`)
	_, c := f.everything("editor", company)
	f.exec(`INSERT INTO role_permissions(role_id,permission_id) SELECT r.id,p.id FROM roles r,permissions p WHERE r.name=$1 AND p.name='org.edit'`, "editor"+f.suffix)
	of := func(table, where string) string {
		return `SELECT MAX(id) FROM ` + table + ` WHERE ` + where
	}
	// The table of the record, how to find one, and the column that a colleague changes.
	records := map[string][3]string{
		"/masterdata/units/{id}/edit":      {"units", of("units", "$1>0"), "name"},
		"/masterdata/taxes/{id}/edit":      {"taxes", of("taxes", "$1>0"), "name"},
		"/masterdata/categories/{id}/edit": {"categories", of("categories", "company_id=$1 OR company_id IS NULL"), "name"},
		"/masterdata/companies/{id}/edit":  {"companies", of("companies", "id=$1"), "address"},
		"/masterdata/branches/{id}/edit":   {"branches", of("branches", "company_id=$1"), "address"},
		"/masterdata/warehouses/{id}/edit": {"warehouses", of("warehouses", "branch_id IN (SELECT id FROM branches WHERE company_id=$1)"), "address"},
		"/masterdata/products/{id}/edit":   {"products", of("products", "company_id=$1 AND deleted_at IS NULL"), "name"},
		"/masterdata/suppliers/{id}/edit":  {"suppliers", of("suppliers", "company_id=$1 AND length(regexp_replace(tax_id,'[^0-9]','','g')) IN (15,16)"), "address"},
		"/sales/customers/{id}/edit":       {"customers", of("customers", "company_id=$1"), "notes"},
		"/sales/quotations/{id}/edit":      {"quotations", `UPDATE quotations SET status='DRAFT' WHERE id=(SELECT MAX(id) FROM quotations q WHERE company_id=$1 AND NOT EXISTS (SELECT 1 FROM sales_orders WHERE quotation_id=q.id)) RETURNING id`, "notes"},
		"/sales/orders/{id}/edit":          {"sales_orders", `UPDATE sales_orders SET status='DRAFT' WHERE id=(SELECT MAX(id) FROM sales_orders o WHERE company_id=$1 AND NOT EXISTS (SELECT 1 FROM delivery_orders WHERE sales_order_id=o.id)) RETURNING id`, "notes"},
		"/sales/price-lists/{id}/edit":     {"price_lists", `INSERT INTO price_lists(company_id,name,currency,created_by) SELECT $1,'Edited','IDR',MAX(id) FROM users RETURNING id`, "name"},
		"/sales/customer-groups/{id}/edit": {"customer_groups", `INSERT INTO customer_groups(company_id,name,created_by) SELECT $1,'Edited',MAX(id) FROM users RETURNING id`, "name"},
		"/procurement/pos/{id}/edit": {"pos", `WITH o AS (INSERT INTO pos(number,supplier_id,status,company_id,expected_warehouse_id) SELECT 'EDITED',MAX(id),'DRAFT',$1,(SELECT MIN(w.id) FROM warehouses w JOIN branches b ON b.id=w.branch_id WHERE b.company_id=$1) FROM suppliers WHERE company_id=$1 RETURNING id)
			INSERT INTO po_lines(po_id,product_id,qty,price) SELECT o.id,(SELECT MAX(id) FROM products WHERE company_id=$1 AND is_active AND deleted_at IS NULL),1,1 FROM o RETURNING po_id`, "note"},
		"/procurement/contracts/{id}/edit": {"supplier_contracts", `WITH c AS (INSERT INTO supplier_contracts(company_id,supplier_id,number,currency,effective_from,created_by) SELECT $1,(SELECT MAX(id) FROM suppliers WHERE company_id=$1 AND is_active),'EDITED','IDR',CURRENT_DATE,MAX(id) FROM users RETURNING id)
			INSERT INTO contract_price_lines(contract_id,product_id,unit_price) SELECT c.id,(SELECT MAX(id) FROM products WHERE company_id=$1 AND is_active AND deleted_at IS NULL),1 FROM c RETURNING contract_id`, "note"},
		"/procurement/rfqs/{id}/edit": {"rfqs", `WITH r AS (INSERT INTO rfqs(company_id,number,currency,response_due_at,created_by) SELECT $1,'EDITED','IDR',NOW()+INTERVAL '3 days',MAX(id) FROM users RETURNING id), s AS (INSERT INTO rfq_suppliers(rfq_id,supplier_id) SELECT r.id,(SELECT MAX(id) FROM suppliers WHERE company_id=$1 AND is_active) FROM r)
			INSERT INTO rfq_lines(rfq_id,product_id,quantity) SELECT r.id,(SELECT MAX(id) FROM products WHERE company_id=$1 AND is_active AND deleted_at IS NULL),1 FROM r RETURNING rfq_id`, "commercial_terms"},
		"/distribution/transfers/{id}/edit": {"transfer_orders", `WITH w AS (SELECT w.id FROM warehouses w JOIN branches b ON b.id=w.branch_id WHERE b.company_id=$1), t AS (INSERT INTO transfer_orders(company_id,transfer_number,from_warehouse_id,to_warehouse_id,created_by) SELECT $1,'EDITED',MIN(id),MAX(id),(SELECT MAX(id) FROM users WHERE name='editor') FROM w RETURNING id)
			INSERT INTO transfer_order_lines(company_id,transfer_order_id,product_id,quantity_requested) SELECT $1,t.id,(SELECT MAX(id) FROM products WHERE company_id=$1 AND is_active AND deleted_at IS NULL),1 FROM t RETURNING transfer_order_id`, "notes"},
		"/accounting/coa/{id}/edit":     {"accounts", `INSERT INTO accounts(code,name,type,company_id) VALUES('EDITED','Edited','EXPENSE',$1) RETURNING id`, "name"},
		"/crm/leads/{id}/edit":          {"crm_leads", `INSERT INTO crm_leads(company_id,name,owner_id,created_by) SELECT $1,'Lead',MAX(id),MAX(id) FROM users RETURNING id`, "notes"},
		"/crm/opportunities/{id}/edit":  {"crm_opportunities", `INSERT INTO crm_opportunities(company_id,name,stage_id,owner_id,created_by) SELECT $1,'Deal',(SELECT MIN(id) FROM crm_pipeline_stages WHERE company_id=$1),MAX(id),MAX(id) FROM users RETURNING id`, "name"},
		"/crm/contacts/{id}":            {"crm_contacts", `INSERT INTO crm_contacts(company_id,name,created_by) SELECT $1,'Contact',MAX(id) FROM users RETURNING id`, "name"},
		"/cmms/assets/{id}/edit":        {"assets", of("assets", "company_id=$1 AND status='ACTIVE'"), "name"},
		"/cmms/pm-schedules/{id}/edit":  {"pm_schedules", of("pm_schedules", "company_id=$1 AND active"), "name"},
		"/cmms/sensors/{id}":            {"cmms_iot_sensors", `INSERT INTO cmms_iot_sensors(company_id,asset_id,sensor_code,sensor_type) SELECT $1,MAX(id),'EDITED','x' FROM assets WHERE company_id=$1 RETURNING id`, "unit"},
		"/cmms/spare-parts/{id}/edit":   {"spare_parts", of("spare_parts", "company_id=$1"), "name"},
		"/hr/employees/{id}/profile":    {"hr_employees", of("hr_employees", "company_id=$1 AND status='ACTIVE'"), "name"},
		"/logistics/carriers/{id}/edit": {"carriers", of("carriers", "company_id=$1"), "contact_name"},
		"/logistics/fleets/{id}/edit":   {"fleets", of("fleets", "company_id=$1"), "notes"},
		"/logistics/vehicles/{id}/edit": {"vehicles", of("vehicles", "company_id=$1"), "notes"},
		"/logistics/drivers/{id}/edit":  {"drivers", of("drivers", "company_id=$1"), "notes"},
		"/logistics/freight/{id}/edit":  {"freight_charges", `INSERT INTO freight_charges(company_id,number,source,origin_city,destination_city,base_charge,freight_total,currency,carrier_id,created_by) SELECT $1,'EDITED','BILL','','',5,5,'IDR',(SELECT MAX(id) FROM carriers WHERE company_id=$1),(SELECT MAX(id) FROM users WHERE name='editor') RETURNING id`, "notes"},
		"/logistics/trips/{id}/edit":    {"trips", `INSERT INTO trips(company_id,trip_number,vehicle_id,driver_id,created_by) SELECT $1,'EDITED',(SELECT MAX(id) FROM vehicles WHERE company_id=$1),(SELECT MAX(id) FROM drivers WHERE company_id=$1 AND status='ACTIVE'),(SELECT MAX(id) FROM users WHERE name='editor') RETURNING id`, "notes"},
		"/hr/performance/reviews/{pid}/goals/{gid}/update": {"hr_performance_goals", `WITH c AS (INSERT INTO hr_performance_cycles(company_id,name,period_start,period_end,self_review_due,manager_review_due,status) VALUES($1,'Edited',CURRENT_DATE,CURRENT_DATE+30,CURRENT_DATE+40,CURRENT_DATE+50,'ACTIVE') RETURNING id),
			p AS (INSERT INTO hr_performance_participants(company_id,cycle_id,employee_id) SELECT $1,c.id,(SELECT MAX(id) FROM hr_employees WHERE company_id=$1 AND status='ACTIVE') FROM c RETURNING id)
			INSERT INTO hr_performance_goals(company_id,participant_id,seq,title,weight) SELECT $1,p.id,1,'Goal',100 FROM p RETURNING id`, "title"},
		"/projects/workspace/{id}":                         {"projects", of("projects", "company_id=$1"), "name"},
		"/projects/workspace/{id}/schedule":                {"projects", of("projects", "company_id=$1"), "plan_starts_on"},
		"/projects/workspace/{id}/schedule/tasks/{taskID}": {"project_tasks", of("project_tasks", "project_id=(SELECT MAX(p.id) FROM projects p WHERE company_id=$1 AND EXISTS (SELECT 1 FROM project_tasks WHERE project_id=p.id))"), "duration_days"},
		"/projects/workspace/{id}/tasks/{taskID}":          {"project_tasks", of("project_tasks", "project_id=(SELECT MAX(p.id) FROM projects p WHERE company_id=$1 AND EXISTS (SELECT 1 FROM project_tasks WHERE project_id=p.id))"), "name"},
		"/finance/consol/groups/{id}": {"consol_groups", `WITH g AS (INSERT INTO consol_groups(name,reporting_currency) VALUES('Edited '||$1::bigint,'IDR') RETURNING id)
			INSERT INTO consol_members(group_id,company_id) SELECT g.id,$1 FROM g RETURNING group_id`, "name"},
		"/qms/objectives/{id}/edit": {"quality_objectives", `INSERT INTO quality_objectives(company_id,name,metric_type,target_value,frequency,owner_id,start_date) SELECT $1,'EDITED','FPY',98,'MONTHLY',(SELECT MAX(id) FROM users),CURRENT_DATE RETURNING id`, "name"},
		"/qms/plans/{id}/edit": {"qms_inspection_plans", `WITH p AS (INSERT INTO qms_inspection_plans(company_id,name,product_id,occasion,version,created_by) SELECT $1,'EDITED',(SELECT MAX(id) FROM products WHERE company_id=$1 AND is_active AND deleted_at IS NULL),'RECEIPT',1,MAX(id) FROM users RETURNING id,created_by),
			v AS (INSERT INTO qms_inspection_plan_versions(company_id,plan_id,version,sample_kind,written_by) SELECT $1,id,1,'ALL',created_by FROM p)
			INSERT INTO qms_inspection_plan_steps(company_id,plan_id,version,step_sequence,name) SELECT $1,id,1,1,'x' FROM p RETURNING plan_id`, "name"},
		"/finance/forecasting/scenarios/{id}": {"forecast_scenarios", `INSERT INTO forecast_scenarios(company_id,name) VALUES($1,'Edited') RETURNING id`, "name"},
		"/finance/forecasting/adjustments/{id}": {"forecast_adjustments", `WITH s AS (INSERT INTO forecast_scenarios(company_id,name) VALUES($1,'Adjusted') RETURNING id)
			INSERT INTO forecast_adjustments(company_id,scenario_id,adjustment_type,description,amount,currency,expected_date) SELECT $1,s.id,'MANUAL','Rent',-5,'IDR',CURRENT_DATE FROM s RETURNING id`, "description"},
		"/access/users/{id}": {"users", `INSERT INTO users(email,password_hash,name,is_active) VALUES('edited-'||$1::bigint||'@example.test','x','Edited',TRUE) RETURNING id`, "name"},
	}
	// Those that have no text to change: what the colleague does, and what is typed.
	noText := map[string][2]string{
		"/projects/workspace/{id}/schedule":                {"plan_starts_on='2031-03-03'", "2031-04-04"},
		"/projects/workspace/{id}/schedule/tasks/{taskID}": {"duration_days=7,starts_on=NULL,ends_on=NULL", "11"},
	}
	const refused = "This has been changed since you opened the page"
	watched := app.EditPages()
	for _, route := range slices.Sorted(maps.Keys(watched)) {
		page := watched[route]
		t.Run(strings.Trim(route, "/"), func(t *testing.T) {
			f := f.under(t)
			record, known := records[route]
			require.True(t, known, "%s has no example here", route)
			id := f.id(record[1], company)
			fill := func(pattern string) string {
				outer := id
				switch record[0] {
				case "project_tasks":
					outer = f.id(`SELECT project_id FROM project_tasks WHERE id=$1`, id)
				case "hr_performance_goals":
					outer = f.id(`SELECT participant_id FROM hr_performance_goals WHERE id=$1`, id)
				case "users":
					if f.id(`SELECT COUNT(*) FROM rbac_user_role_assignments WHERE user_id=$1`, id) > 0 {
						break
					}
					f.exec(`INSERT INTO rbac_user_role_assignments(company_id,user_id,role_id) SELECT $1,$2,MIN(id) FROM roles ON CONFLICT DO NOTHING`, company, id)
				}
				return strings.NewReplacer("{id}", fmt.Sprint(outer), "{pid}", fmt.Sprint(outer), "{taskID}", fmt.Sprint(id), "{gid}", fmt.Sprint(id)).Replace(pattern)
			}
			column := func() string {
				return f.text(`SELECT COALESCE(`+record[2]+`::text,'') FROM `+record[0]+` WHERE id=$1`, id)
			}
			open := func() url.Values {
				recorder := c.do(http.MethodGet, fill(page), nil, nil)
				require.Equal(t, http.StatusOK, recorder.Code, fill(page))
				form, found := formTo(t, recorder.Body.String(), fill(route))
				require.True(t, found, "%s has no form for %s", page, route)
				require.NotEmpty(t, form.Get("seen"), "%s does not carry what it showed", page)
				require.Contains(t, form, record[2])
				return form
			}
			theirs, mine := record[2]+`=COALESCE(`+record[2]+`,'')||' theirs'`, "Mine"
			if other, found := noText[route]; found {
				theirs, mine = other[0], other[1]
			}
			form := open()
			f.exec(`UPDATE `+record[0]+` SET `+theirs+` WHERE id=$1`, id)
			before := column()
			form.Set(record[2], mine)
			status, said := c.tell(fill(route), form)
			require.Contains(t, said, refused, "status %d", status)
			require.Equal(t, before, column(), "what the colleague wrote stays")
			if again, still := formTo(t, said, fill(route)); still && status >= 400 {
				require.Equal(t, mine, again.Get(record[2]), "what was typed stays on the page")
			}
			form = open()
			form.Set(record[2], mine)
			if route == "/sales/orders/{id}/edit" { // from before there were several warehouses to choose from
				for i := range form["fulfillment_warehouse_id"] {
					form["fulfillment_warehouse_id"][i] = f.text(`SELECT MIN(w.id)::text FROM warehouses w JOIN branches b ON b.id=w.branch_id WHERE b.company_id=$1`, company)
				}
			}
			_, said = c.tell(fill(route), form)
			require.NotContains(t, said, refused)
			require.Equal(t, mine, column(), said)
		})
	}

	// Those who save at the same moment do not undo each other either.
	unit := f.id(`INSERT INTO units(code,name) VALUES('ATONCE','Before') RETURNING id`)
	path := fmt.Sprintf("/masterdata/units/%d/edit", unit)
	form, _ := formTo(t, c.do(http.MethodGet, path, nil, nil).Body.String(), path)
	form.Set("name", "After")
	require.Equal(t, 1, f.atOnce("editor", path, form), "one of them saves")

	// Every other route that changes a record has a reason to do without.
	changes := regexp.MustCompile(`/(edit|update|profile)$`)
	routes, ok := f.router.(chi.Routes)
	require.True(t, ok)
	shown := map[string]bool{}
	var posts []string
	require.NoError(t, chi.Walk(routes, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		route = strings.TrimSuffix(strings.ReplaceAll(route, "/*/", "/"), "/")
		if method == http.MethodGet {
			shown[route] = true
		}
		if method == http.MethodPost {
			posts = append(posts, route)
		}
		return nil
	}))
	for _, route := range slices.Compact(slices.Sorted(slices.Values(posts))) {
		if changes.MatchString(route) || strings.HasSuffix(route, "}") && shown[route] {
			if watched[route] == "" && noticesItself[route] == "" {
				t.Errorf("%s changes a record and undoes what others have changed: put it in editPages (internal/app/edits.go), or say here why not", route)
			}
		}
	}
}

// under lets a subtest fail alone.
func (f *httpSuite) under(t *testing.T) *httpSuite {
	one := *f
	one.t = t
	return &one
}
