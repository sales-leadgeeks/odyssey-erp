package app

import (
	"hash/fnv"
	"log/slog"
	"net/http"
	"strings"
	"sync"

	"github.com/go-chi/chi/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// Two people open the same record, and both save. The second would undo what the first changed, and neither would
// know. So a page for changing a record carries what the record was like when it was read (view.TemplateData.Seen, in
// the form field "seen"), and the form is refused when the record is no longer like that (shared.StillAsSeen).

// editPage is a page with a form that changes a whole record.
type editPage struct {
	page  string // where the form is shown
	param string // names the record
	state string // the record $1 as text, of company $2 if it can be one's
}

// editPages holds them by the route that saves. TestRealisticEditPagesNoticeOthers fails when one is
// missing. The queries are written out, so that scripts/sqlcheck tries them.
var editPages = map[string]editPage{
	"/masterdata/units/{id}/edit":                      {"/masterdata/units/{id}/edit", "id", "SELECT md5(t::text) FROM units t WHERE t.id=$1"},
	"/masterdata/taxes/{id}/edit":                      {"/masterdata/taxes/{id}/edit", "id", "SELECT md5(t::text) FROM taxes t WHERE t.id=$1"},
	"/masterdata/categories/{id}/edit":                 {"/masterdata/categories/{id}/edit", "id", "SELECT md5(t::text) FROM categories t WHERE t.id=$1 AND (t.company_id=$2 OR t.company_id IS NULL)"},
	"/masterdata/companies/{id}/edit":                  {"/masterdata/companies/{id}/edit", "id", "SELECT md5(t::text) FROM companies t WHERE t.id=$1"},
	"/masterdata/branches/{id}/edit":                   {"/masterdata/branches/{id}/edit", "id", "SELECT md5(t::text) FROM branches t WHERE t.id=$1 AND t.company_id=$2"},
	"/masterdata/warehouses/{id}/edit":                 {"/masterdata/warehouses/{id}/edit", "id", "SELECT md5(t::text) FROM warehouses t JOIN branches b ON b.id=t.branch_id WHERE t.id=$1 AND b.company_id=$2"},
	"/masterdata/products/{id}/edit":                   {"/masterdata/products/{id}/edit", "id", "SELECT md5(t::text) FROM products t WHERE t.id=$1 AND (t.company_id=$2 OR t.company_id IS NULL)"},
	"/masterdata/suppliers/{id}/edit":                  {"/masterdata/suppliers/{id}/edit", "id", "SELECT md5(t::text) FROM suppliers t WHERE t.id=$1 AND (t.company_id=$2 OR t.company_id IS NULL)"},
	"/sales/customers/{id}/edit":                       {"/sales/customers/{id}/edit", "id", "SELECT md5(t::text) FROM customers t WHERE t.id=$1 AND t.company_id=$2"},
	"/sales/price-lists/{id}/edit":                     {"/sales/price-lists/{id}", "id", "SELECT md5(ROW(t.name,t.is_default)::text) FROM price_lists t WHERE t.id=$1 AND t.company_id=$2"},
	"/sales/customer-groups/{id}/edit":                 {"/sales/customer-groups/{id}", "id", "SELECT md5(ROW(t.name,t.price_list_id)::text) FROM customer_groups t WHERE t.id=$1 AND t.company_id=$2"},
	"/sales/quotations/{id}/edit":                      {"/sales/quotations/{id}/edit", "id", "SELECT md5(t::text||COALESCE((SELECT string_agg(l::text,'' ORDER BY l.id) FROM quotation_lines l WHERE l.quotation_id=t.id),'')) FROM quotations t WHERE t.id=$1 AND t.company_id=$2"},
	"/sales/orders/{id}/edit":                          {"/sales/orders/{id}/edit", "id", "SELECT md5(t::text||COALESCE((SELECT string_agg(l::text,'' ORDER BY l.id) FROM sales_order_lines l WHERE l.sales_order_id=t.id),'')) FROM sales_orders t WHERE t.id=$1 AND t.company_id=$2"},
	"/procurement/pos/{id}/edit":                       {"/procurement/pos/{id}/edit", "id", "SELECT md5(t::text||COALESCE((SELECT string_agg(l::text,'' ORDER BY l.id) FROM po_lines l WHERE l.po_id=t.id),'')) FROM pos t WHERE t.id=$1 AND t.company_id=$2"},
	"/procurement/rfqs/{id}/edit":                      {"/procurement/rfqs/{id}/edit", "id", "SELECT md5(t::text||COALESCE((SELECT string_agg(l::text,'' ORDER BY l.id) FROM rfq_lines l WHERE l.rfq_id=t.id),'')) FROM rfqs t WHERE t.id=$1 AND t.company_id=$2"},
	"/procurement/contracts/{id}/edit":                 {"/procurement/contracts/{id}/edit", "id", "SELECT md5(t::text||COALESCE((SELECT string_agg(l::text,'' ORDER BY l.id) FROM contract_price_lines l WHERE l.contract_id=t.id),'')) FROM supplier_contracts t WHERE t.id=$1 AND t.company_id=$2"},
	"/distribution/transfers/{id}/edit":                {"/distribution/transfers/{id}/edit", "id", "SELECT md5(t::text||COALESCE((SELECT string_agg(l::text,'' ORDER BY l.id) FROM transfer_order_lines l WHERE l.transfer_order_id=t.id),'')) FROM transfer_orders t WHERE t.id=$1 AND t.company_id=$2"},
	"/logistics/carriers/{id}/edit":                    {"/logistics/carriers/{id}/edit", "id", "SELECT md5(t::text) FROM carriers t WHERE t.id=$1 AND t.company_id=$2"},
	"/logistics/vehicles/{id}/edit":                    {"/logistics/vehicles/{id}/edit", "id", "SELECT md5(t::text) FROM vehicles t WHERE t.id=$1 AND t.company_id=$2"},
	"/logistics/fleets/{id}/edit":                      {"/logistics/fleets/{id}/edit", "id", "SELECT md5(t::text) FROM fleets t WHERE t.id=$1 AND t.company_id=$2"},
	"/logistics/drivers/{id}/edit":                     {"/logistics/drivers/{id}/edit", "id", "SELECT md5(t::text) FROM drivers t WHERE t.id=$1 AND t.company_id=$2"},
	"/logistics/freight/{id}/edit":                     {"/logistics/freight/{id}/edit", "id", "SELECT md5(t::text) FROM freight_charges t WHERE t.id=$1 AND t.company_id=$2"},
	"/logistics/trips/{id}/edit":                       {"/logistics/trips/{id}/edit", "id", "SELECT md5(t::text) FROM trips t WHERE t.id=$1 AND t.company_id=$2"},
	"/accounting/coa/{id}/edit":                        {"/accounting/coa/{id}/edit", "id", "SELECT md5(t::text) FROM accounts t WHERE t.id=$1 AND (t.company_id=$2 OR t.company_id IS NULL)"},
	"/crm/leads/{id}/edit":                             {"/crm/leads/{id}", "id", "SELECT md5(t::text) FROM crm_leads t WHERE t.id=$1 AND t.company_id=$2"},
	"/crm/opportunities/{id}/edit":                     {"/crm/opportunities/{id}", "id", "SELECT md5(t::text) FROM crm_opportunities t WHERE t.id=$1 AND t.company_id=$2"},
	"/crm/contacts/{id}":                               {"/crm/contacts/{id}", "id", "SELECT md5(t::text) FROM crm_contacts t WHERE t.id=$1 AND t.company_id=$2"},
	"/hr/employees/{id}/profile":                       {"/hr/employees/{id}", "id", "SELECT md5(t::text) FROM hr_employees t WHERE t.id=$1 AND t.company_id=$2"},
	"/hr/performance/reviews/{pid}/goals/{gid}/update": {"/hr/performance/reviews/{pid}", "pid", "SELECT md5(COALESCE(string_agg(ROW(g.id,g.title,g.description,g.kpi_target,g.weight)::text,'' ORDER BY g.id),'')) FROM hr_performance_goals g WHERE g.participant_id=$1 AND g.company_id=$2"},
	"/projects/workspace/{id}":                         {"/projects/workspace/{id}", "id", "SELECT md5(t::text) FROM projects t WHERE t.id=$1 AND t.company_id=$2"},
	"/projects/workspace/{id}/schedule":                {"/projects/workspace/{id}/schedule", "id", "SELECT md5(t::text) FROM projects t WHERE t.id=$1 AND t.company_id=$2"},
	"/projects/workspace/{id}/schedule/tasks/{taskID}": {"/projects/workspace/{id}/schedule/tasks/{taskID}", "taskID", "SELECT md5(t::text) FROM project_tasks t JOIN projects p ON p.id=t.project_id WHERE t.id=$1 AND p.company_id=$2"},
	"/projects/workspace/{id}/tasks/{taskID}":          {"/projects/workspace/{id}/tasks/{taskID}", "taskID", "SELECT md5(t::text) FROM project_tasks t JOIN projects p ON p.id=t.project_id WHERE t.id=$1 AND p.company_id=$2"},
	"/finance/consol/groups/{id}":                      {"/finance/consol/groups/{id}", "id", "SELECT md5(ROW(t.name,t.reporting_currency)::text||COALESCE((SELECT string_agg(m.company_id::text,',' ORDER BY m.company_id) FROM consol_members m WHERE m.group_id=t.id AND m.enabled),'')) FROM consol_groups t WHERE t.id=$1"},
	"/finance/forecasting/adjustments/{id}":            {"/finance/forecasting/adjustments/{id}", "id", "SELECT md5(t::text) FROM forecast_adjustments t WHERE t.id=$1 AND t.company_id=$2"},
	"/finance/forecasting/scenarios/{id}":              {"/finance/forecasting/scenarios/{id}", "id", "SELECT md5(ROW(t.name,t.warn_below)::text) FROM forecast_scenarios t WHERE t.id=$1 AND t.company_id=$2"},
	"/cmms/assets/{id}/edit":                           {"/cmms/assets/{id}/edit", "id", "SELECT md5(t::text) FROM assets t WHERE t.id=$1 AND t.company_id=$2"},
	"/cmms/pm-schedules/{id}/edit":                     {"/cmms/pm-schedules/{id}/edit", "id", "SELECT md5(t::text) FROM pm_schedules t WHERE t.id=$1 AND t.company_id=$2"},
	"/cmms/sensors/{id}":                               {"/cmms/sensors/{id}", "id", "SELECT md5(ROW(t.unit,t.alarm_low,t.warning_low,t.warning_high,t.alarm_high)::text) FROM cmms_iot_sensors t WHERE t.id=$1 AND t.company_id=$2"},
	"/cmms/spare-parts/{id}/edit":                      {"/cmms/spare-parts/{id}/edit", "id", "SELECT md5(t::text) FROM spare_parts t WHERE t.id=$1 AND t.company_id=$2"},
	"/qms/objectives/{id}/edit":                        {"/qms/objectives/{id}/edit", "id", "SELECT md5(t::text) FROM quality_objectives t WHERE t.id=$1 AND t.company_id=$2"},
	"/qms/plans/{id}/edit":                             {"/qms/plans/{id}/edit", "id", "SELECT md5(t::text) FROM qms_inspection_plans t WHERE t.id=$1 AND t.company_id=$2"},
	"/access/users/{id}":                               {"/access/users/{id}", "id", "SELECT md5(ROW(u.name,u.email)::text) FROM users u WHERE u.id=$1"},
}

// seenWriter tells the page what the record is like, see view.TemplateData.Seen.
type seenWriter struct {
	http.ResponseWriter
	seen string
}

func (w *seenWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// Seen is read by internal/view.
func (w *seenWriter) Seen() string { return w.seen }

// keepEdits compares what a form was made from with what is there. It runs after recordAccess, which has made sure
// that the record is the company's and has read the form.
func keepEdits(db shared.RowQuerier, routes chi.Routes, logger *slog.Logger) func(http.Handler) http.Handler {
	pages := map[string]editPage{}
	for _, edit := range editPages {
		pages[edit.page] = edit
	}
	// Between the comparison and the saving nobody else may save the same record. The program is one process.
	var saving [64]sync.Mutex
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			seen := ""
			if r.Method == http.MethodPost {
				if seen = r.PostForm.Get("seen"); seen == "" {
					next.ServeHTTP(w, r)
					return
				}
			}
			path := r.URL.RawPath
			if path == "" {
				path = r.URL.Path
			}
			match := chi.NewRouteContext()
			if !routes.Match(match, r.Method, path) {
				next.ServeHTTP(w, r)
				return
			}
			pattern := strings.TrimSuffix(match.RoutePattern(), "/")
			edit, known := pages[pattern]
			if r.Method == http.MethodPost {
				edit, known = editPages[pattern]
			}
			if !known || r.Method != http.MethodGet && r.Method != http.MethodPost {
				next.ServeHTTP(w, r)
				return
			}
			id := match.URLParam(edit.param)
			if r.Method == http.MethodPost {
				name := fnv.New32a()
				_, _ = name.Write([]byte(edit.page + " " + id))
				lock := &saving[name.Sum32()%uint32(len(saving))]
				lock.Lock()
				defer lock.Unlock()
			}
			args := []any{id}
			if strings.Contains(edit.state, "$2") {
				company, _ := shared.CompanyIDFromContext(r.Context())
				args = append(args, company)
			}
			var now string
			if err := db.QueryRow(r.Context(), edit.state, args...).Scan(&now); err != nil {
				// A record that is not there is the module's to report, and saving without knowing would undo changes.
				if logger != nil {
					logger.Warn("state of a record", slog.String("path", r.URL.Path), slog.Any("error", err))
				}
				if r.Method == http.MethodPost {
					r = r.WithContext(shared.WithStalePage(r.Context()))
				}
				next.ServeHTTP(w, r)
				return
			}
			if r.Method == http.MethodGet {
				seen = now
			} else if seen != now {
				r = r.WithContext(shared.WithStalePage(r.Context()))
			}
			next.ServeHTTP(&seenWriter{w, seen}, r)
		})
	}
}

// EditPages gives the page of each route that keepEdits watches.
func EditPages() map[string]string {
	pages := map[string]string{}
	for route, edit := range editPages {
		pages[route] = edit.page
	}
	return pages
}
