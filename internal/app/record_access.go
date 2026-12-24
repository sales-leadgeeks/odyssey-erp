package app

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// A request names records in its path, its form and its JSON body. The tables
// below say which company each of them belongs to, and recordAccess refuses a
// request that names one of another company before any module sees it. It is
// the net under the modules, which still filter their own queries: lists,
// workers and record numbers do not pass here.
//
// Each query selects the ids it finds among $1 with their company. An id that
// is not found, and a record without a company, are the module's to judge.
// TestEveryRecordInAPathHasAnOwner and TestEveryRecordInAFormHasAnOwner fail
// when a route or a field is in none of the tables.

func ownedBy(table string) string {
	return "SELECT id, company_id FROM " + table + " WHERE id = ANY($1)"
}

func ownedThrough(table, column, parent string) string {
	return "SELECT t.id, p.company_id FROM " + table + " t JOIN " + parent + " p ON p.id = t." + column + " WHERE t.id = ANY($1)"
}

const (
	ownerOfWarehouse  = "SELECT w.id, b.company_id FROM warehouses w JOIN branches b ON b.id = w.branch_id WHERE w.id = ANY($1)"
	ownerOfAPInvoice  = "SELECT i.id, COALESCE(i.company_id, s.company_id) FROM ap_invoices i JOIN suppliers s ON s.id = i.supplier_id WHERE i.id = ANY($1)"
	ownerOfPayslip    = "SELECT p.id, r.company_id FROM payroll_payslips p JOIN payroll_run_lines l ON l.id = p.run_line_id JOIN payroll_runs r ON r.id = l.run_id WHERE p.id = ANY($1)"
	ownerOfPaymentAP  = "SELECT a.ap_payment_id, COALESCE(i.company_id, s.company_id) FROM ap_payment_allocations a JOIN ap_invoices i ON i.id = a.ap_invoice_id JOIN suppliers s ON s.id = i.supplier_id WHERE a.ap_payment_id = ANY($1)"
	ownerOfDebitNote  = "SELECT n.id, COALESCE(i.company_id, s.company_id) FROM ap_debit_notes n JOIN ap_invoices i ON i.id = n.ap_invoice_id JOIN suppliers s ON s.id = n.supplier_id WHERE n.id = ANY($1)"
	ownerOfException  = "SELECT e.id, COALESCE(i.company_id, s.company_id) FROM ap_exceptions e JOIN ap_invoices i ON i.id = e.ap_invoice_id JOIN suppliers s ON s.id = i.supplier_id WHERE e.id = ANY($1)"
	ownerOfBidLine    = "SELECT l.id, b.company_id FROM rfq_bid_lines l JOIN rfq_bids b ON b.id = l.bid_id WHERE l.id = ANY($1)"
	ownerOfSparePart  = "SELECT p.id, w.company_id FROM work_order_spare_parts p JOIN work_orders w ON w.id = p.work_order_id WHERE p.id = ANY($1)"
	ownerThroughStore = "SELECT t.id, b.company_id FROM %s t JOIN warehouses w ON w.id = t.warehouse_id JOIN branches b ON b.id = w.branch_id WHERE t.id = ANY($1)"
)

// pathRecords holds every route pattern up to and including a parameter that
// is a record id.
var pathRecords = map[string]string{
	"/accounting/banks/statements/{id}":               ownedThrough("bank_statements", "bank_account_id", "bank_accounts"),
	"/accounting/coa/{id}":                            ownedBy("accounts"),
	"/accounting/fixed-assets/{id}":                   ownedBy("fixed_assets"),
	"/accounting/periods/{id}":                        ownedBy("accounting_periods"),
	"/accounting/report-schedules/{id}":               ownedBy("report_schedules"),
	"/api/freight/charges/{id}":                       ownedBy("freight_charges"),
	"/api/freight/rate-cards/{id}":                    ownedBy("carrier_rate_cards"),
	"/approvals/{id}":                                 ownedBy("approval_requests"),
	"/board-packs/{id}":                               ownedBy("board_packs"),
	"/close-runs/{id}":                                ownedBy("period_close_runs"),
	"/close-runs/{id}/checklist/{itemID}":             ownedThrough("period_close_checklist_items", "period_close_run_id", "period_close_runs"),
	"/cmms/assets/{id}":                               ownedBy("assets"),
	"/cmms/pm-schedules/{id}":                         ownedBy("pm_schedules"),
	"/cmms/work-order-spare-parts/{id}":               ownerOfSparePart,
	"/cmms/work-orders/{id}":                          ownedBy("work_orders"),
	"/crm/activities/{id}":                            ownedBy("crm_activities"),
	"/crm/leads/{id}":                                 ownedBy("crm_leads"),
	"/crm/opportunities/{id}":                         ownedBy("crm_opportunities"),
	"/delivery/orders/returns/{returnID}":             ownedBy("return_delivery_orders"),
	"/delivery/orders/{id}":                           ownedBy("delivery_orders"),
	"/distribution/loads/{id}":                        ownedBy("loads"),
	"/distribution/routes/{id}":                       ownedBy("delivery_routes"),
	"/distribution/transfers/{id}":                    ownedBy("transfer_orders"),
	"/documents/library/{id}":                         ownedBy("documents"),
	"/documents/library/{id}/sessions/{sessionID}":    ownedBy("doc_collaboration_sessions"),
	"/documents/library/{id}/versions/{versionID}":    ownedBy("document_versions"),
	"/finance/ap/debit-notes/from-return/{returnID}":  ownedBy("goods_return_grns"),
	"/finance/ap/debit-notes/{id}":                    ownerOfDebitNote,
	"/finance/ap/exceptions/{id}":                     ownerOfException,
	"/finance/ap/invoices/from-grn/{grnID}":           ownedBy("grns"),
	"/finance/ap/invoices/from-po/{poID}":             ownedBy("pos"),
	"/finance/ap/invoices/{id}":                       ownerOfAPInvoice,
	"/finance/ap/payments/{id}":                       ownerOfPaymentAP,
	"/finance/ar/credit-notes/from-return/{returnID}": ownedBy("return_delivery_orders"),
	"/finance/ar/credit-notes/{id}":                   ownedThrough("ar_credit_notes", "customer_id", "customers"),
	"/finance/ar/invoices/from-delivery/{doID}":       ownedBy("delivery_orders"),
	"/finance/ar/invoices/{id}":                       ownedThrough("ar_invoices", "customer_id", "customers"),
	"/finance/banking/accounts/{id}":                  ownedBy("bank_accounts"),
	"/finance/banking/transactions/{id}":              ownedThrough("bank_transactions", "bank_account_id", "bank_accounts"),
	"/finance/treasury/bank-accounts/{id}":            ownedBy("treasury_supplier_bank_accounts"),
	"/finance/treasury/batches/{id}":                  ownedBy("treasury_payment_batches"),
	"/finance/treasury/batches/{id}/items/{item_id}":  ownedThrough("treasury_payment_batch_items", "batch_id", "treasury_payment_batches"),
	"/finance/treasury/suppliers/{supplier_id}":       ownedBy("suppliers"),
	"/hr/checklists/assets/{aid}":                     ownedBy("fixed_assets"),
	"/hr/checklists/items/{iid}":                      ownedBy("hr_checklist_template_items"),
	"/hr/checklists/tasks/{tid}":                      ownedBy("hr_employee_checklist_tasks"),
	"/hr/checklists/templates/{tid}":                  ownedBy("hr_checklist_templates"),
	"/hr/checklists/{id}":                             ownedBy("hr_employee_checklists"),
	"/hr/employees/{id}":                              ownedBy("hr_employees"),
	"/hr/employees/{id}/contacts/{cid}":               ownedBy("hr_employee_emergency_contacts"),
	"/hr/expenses/{id}":                               ownedBy("hr_expense_claims"),
	"/hr/holidays/{id}":                               ownedBy("hr_holidays"),
	"/hr/leave/{id}":                                  ownedThrough("hr_leave_requests", "employee_id", "hr_employees"),
	"/hr/overtime/{id}":                               ownedBy("hr_overtime_requests"),
	"/hr/performance/cycles/{id}":                     ownedBy("hr_performance_cycles"),
	"/hr/performance/reviews/{pid}":                   ownedBy("hr_performance_participants"),
	"/hr/performance/reviews/{pid}/goals/{gid}":       ownedBy("hr_performance_goals"),
	"/hr/profile-changes/{id}":                        ownedBy("hr_profile_change_requests"),
	"/inventory/adjustments/{id}":                     fmt.Sprintf(ownerThroughStore, "inventory_adjustments"),
	"/inventory/stock-takes/{id}":                     fmt.Sprintf(ownerThroughStore, "inventory_stock_takes"),
	"/logistics/freight/{id}":                         ownedBy("freight_charges"),
	"/mrp/boms/{id}":                                  ownedBy("mrp_boms"),
	"/mrp/exceptions/{id}":                            ownedBy("mrp_exceptions"),
	"/mrp/operations/{id}":                            ownedBy("mrp_work_order_operations"),
	"/mrp/planning-recommendations/{id}":              ownedThrough("mrp_planning_recommendations", "run_id", "mrp_planning_runs"),
	"/mrp/quality-holds/{id}":                         ownedBy("mrp_quality_holds"),
	"/mrp/subcontract-operations/{id}":                ownedBy("mrp_subcontract_operations"),
	"/mrp/wip-locations/{id}":                         ownedBy("mrp_wip_locations"),
	"/mrp/work-centers/{id}":                          ownedBy("mrp_work_centers"),
	"/mrp/work-orders/{id}":                           ownedBy("mrp_work_orders"),
	"/mrp/work-orders/{id}/operations/{operationID}":  ownedBy("mrp_work_order_operations"),
	"/payroll/payslips/{id}":                          ownerOfPayslip,
	"/payroll/{id}":                                   ownedBy("payroll_runs"),
	"/pos/sessions/{id}":                              ownedBy("pos_sessions"),
	"/pos/terminals/{id}":                             ownedBy("pos_terminals"),
	"/pos/tickets/{id}":                               ownedBy("pos_tickets"),
	"/procurement/contracts/{id}":                     ownedBy("supplier_contracts"),
	"/procurement/grns/{id}":                          ownedBy("grns"),
	"/procurement/pos/{id}":                           ownedBy("pos"),
	"/procurement/prs/{id}":                           ownedBy("prs"),
	"/procurement/rfq-awards/{id}":                    ownedBy("rfq_awards"),
	"/procurement/rfq-bids/{id}":                      ownedBy("rfq_bids"),
	"/procurement/rfqs/{id}":                          ownedBy("rfqs"),
	"/procurement/scorecards/{id}":                    ownedBy("supplier_scorecards"),
	"/procurement/variances/{id}":                     ownedBy("po_contract_variances"),
	"/projects/timesheets/{id}":                       ownedBy("timesheets"),
	"/projects/{id}":                                  ownedBy("projects"),
	"/qms/audits/{id}":                                ownedBy("audits"),
	"/qms/audits/{id}/findings/{findingID}":           ownedThrough("audit_findings", "audit_id", "audits"),
	"/qms/capas/{id}":                                 ownedBy("capas"),
	"/qms/complaints/{id}":                            ownedBy("customer_complaints"),
	"/qms/holds/{id}":                                 ownedBy("qms_holds"),
	"/qms/inspections/{id}":                           ownedBy("qms_inspections"),
	"/qms/ncrs/{id}":                                  ownedBy("ncrs"),
	"/qms/supplier-quality/{id}":                      ownedBy("supplier_quality"),
	"/sales/customers/{id}":                           ownedBy("customers"),
	"/sales/orders/{id}":                              ownedBy("sales_orders"),
	"/sales/quotations/{id}":                          ownedBy("quotations"),
	"/settings/integrations/{id}":                     ownedBy("connector_connections"),
	"/tax/documents/{id}":                             ownedBy("tax_documents"),
	"/tax/periods/{id}":                               ownedBy("tax_periods"),
	"/variance/snapshots/{id}":                        ownedThrough("variance_snapshots", "rule_id", "variance_rules"),
	"/wms/pick-tasks/{id}":                            ownedBy("wms_pick_tasks"),
	"/wms/waves/{id}":                                 ownedBy("wms_pick_waves"),
}

// otherPaths holds the parameters that recordAccess leaves to the module,
// each with the reason.
var otherPaths = map[string]string{
	"/accounting/journals/{id}":                        "an entry carries its company on its lines and accounts; journals.Service checks them",
	"/api/notifications/{id}":                          "belongs to its recipient",
	"/api/v1/keys/{id}":                                "the API key names the company",
	"/api/v1/webhooks/{id}":                            "the API key names the company",
	"/api/v2/keys/{id}":                                "the API key names the company",
	"/api/v2/webhooks/{id}":                            "the API key names the company",
	"/crm/{entity}":                                    "a word",
	"/crm/{entity}/{id}":                               "the table depends on the word before; crm.Service.Reassign filters by company",
	"/eliminations/runs/{id}":                          "belongs to two companies; elimination.Service checks both",
	"/finance/bankfeeds/webhooks/{provider}":           "a word",
	"/finance/treasury/operations/results/{result_id}": "the provider's text; treasury filters by company",
	"/finance/treasury/operations/{instruction_id}":    "the provider's text; treasury filters by company",
	"/masterdata/branches/{id}":                        "administrators maintain other companies; masterdata/shared.Scope checks it",
	"/masterdata/categories/{id}":                      "see branches",
	"/masterdata/companies/{id}":                       "see branches",
	"/masterdata/products/{id}":                        "see branches",
	"/masterdata/suppliers/{id}":                       "see branches",
	"/masterdata/taxes/{id}":                           "see branches",
	"/masterdata/units/{id}":                           "see branches",
	"/masterdata/warehouses/{id}":                      "see branches",
	"/mrp/gates/{gateType}":                            "a word",
	"/permissions/access-reviews/{id}":                 "administrators work across companies",
	"/permissions/scoped-assignments/{id}":             "administrators work across companies",
	"/portal/employee/expenses/{id}":                   "belongs to the signed-in employee",
	"/portal/employee/leave/{id}":                      "belongs to the signed-in employee",
	"/portal/employee/overtime/{id}":                   "belongs to the signed-in employee",
	"/portal/employee/profile-changes/{id}":            "belongs to the signed-in employee",
	"/webhooks/connectors/{companyID}":                 "the provider signs for the connection",
	"/webhooks/connectors/{companyID}/{connectionID}":  "the provider signs for the connection",
}

// recordField says which table a form or JSON field refers to. The first match
// counts, so a field that means something else under a prefix comes first.
type recordField struct {
	prefix string // of the path, empty for every path
	names  string
	query  string
}

var recordFields = []recordField{
	{"/accounting", "category_id", ownedBy("fixed_asset_categories")},
	{"/accounting", "parent_id", ownedBy("accounts")},
	{"/cmms", "parent_id asset_id", ownedBy("assets")},
	{"/cmms", "location_id", ownedBy("locations")},
	{"/documents", "category_id parent_id", ownedBy("document_categories")},
	{"/finance/bankfeeds", "connection_id", ownedBy("bank_connections")},
	{"/finance/banking", "from_account_id to_account_id", ownedBy("bank_accounts")},
	{"/finance/treasury", "bank_account_id", ownedBy("treasury_supplier_bank_accounts")},
	{"/hr", "asset_id", ownedBy("fixed_assets")},
	{"/hr", "template_id", ownedBy("hr_checklist_templates")},
	{"/hr", "manager_id", ownedBy("hr_employees")},
	{"/mrp", "ncr_id", ownedBy("mrp_nonconformances")},
	{"/payroll", "period_id", ownedBy("payroll_periods")},
	{"/pos", "session_id", ownedBy("pos_sessions")},
	{"/pos", "ticket_id", ownedBy("pos_tickets")},
	{"/qms", "asset_id", ownedBy("assets")},
	{"/qms", "ncr_id", ownedBy("ncrs")},
	{"/tax", "period_id", ownedBy("tax_periods")},
	{"/variance", "rule_id", ownedBy("variance_rules")},

	{"", "account_id gl_account_id contra_account_id", ownedBy("accounts")},
	{"", "ap_invoice_id", ownerOfAPInvoice},
	{"", "ar_invoice_id invoice_id", ownedThrough("ar_invoices", "customer_id", "customers")},
	{"", "batch_id", ownedBy("treasury_payment_batches")},
	{"", "bid_line_id", ownerOfBidLine},
	{"", "branch_id", ownedBy("branches")},
	{"", "calendar_id", ownedBy("treasury_payment_calendars")},
	{"", "carrier_id", ownedBy("carriers")},
	{"", "category_id", ownedBy("categories")},
	{"", "checklist_id", ownedBy("hr_employee_checklists")},
	{"", "classification_id", ownedBy("document_classifications")},
	{"", "connection_id payment_connection_id", ownedBy("connector_connections")},
	{"", "contact_id", ownedBy("crm_contacts")},
	{"", "contract_id", ownedBy("supplier_contracts")},
	{"", "cost_center_id", ownedBy("cost_centers")},
	{"", "customer_id", ownedBy("customers")},
	{"", "department_id", ownedBy("departments")},
	{"", "document_id", ownedBy("documents")},
	{"", "driver_id", ownedBy("drivers")},
	{"", "employee_id employee_ids", ownedBy("hr_employees")},
	{"", "finding_id", ownedThrough("audit_findings", "audit_id", "audits")},
	{"", "fleet_id", ownedBy("fleets")},
	{"", "grn_id", ownedBy("grns")},
	{"", "hold_id", ownedBy("mrp_quality_holds")},
	{"", "inspection_id", ownedBy("mrp_inspections")},
	{"", "lead_id", ownedBy("crm_leads")},
	{"", "leave_type_id", ownedBy("hr_leave_types")},
	{"", "load_id", ownedBy("loads")},
	{"", "lot_id produced_lot_id", fmt.Sprintf(ownerThroughStore, "inventory_lots")},
	{"", "operation_id", ownedBy("mrp_work_order_operations")},
	{"", "opportunity_id", ownedBy("crm_opportunities")},
	{"", "plan_id", ownedBy("mrp_inspection_plans")},
	{"", "po_id", ownedBy("pos")},
	{"", "po_line_id", ownedThrough("po_lines", "po_id", "pos")},
	{"", "position_id", ownedBy("hr_positions")},
	{"", "pr_id purchase_request_id", ownedBy("prs")},
	{"", "pr_line_id", ownedThrough("pr_lines", "pr_id", "prs")},
	{"", "product_id", ownedBy("products")},
	{"", "quotation_id", ownedBy("quotations")},
	{"", "recommendation_id", ownedThrough("mrp_planning_recommendations", "run_id", "mrp_planning_runs")},
	{"", "replacement_id", ownedBy("tax_documents")},
	{"", "rfq_id", ownedBy("rfqs")},
	{"", "rfq_line_id", ownedThrough("rfq_lines", "rfq_id", "rfqs")},
	{"", "sales_order_id so_id", ownedBy("sales_orders")},
	{"", "scenario_id", ownedBy("forecast_scenarios")},
	{"", "serial_id produced_serial_id", fmt.Sprintf(ownerThroughStore, "inventory_serials")},
	{"", "shift_id", ownedBy("hr_shifts")},
	{"", "shipment_id", ownedBy("shipments")},
	{"", "source_bank_account_id", ownedBy("bank_accounts")},
	{"", "spare_part_id", ownedBy("spare_parts")},
	{"", "stage_id", ownedBy("crm_pipeline_stages")},
	{"", "step_id", ownedBy("document_review_steps")},
	{"", "supplier_id preferred_supplier_id", ownedBy("suppliers")},
	{"", "variance_snapshot_id", ownedThrough("variance_snapshots", "rule_id", "variance_rules")},
	{"", "vehicle_id", ownedBy("vehicles")},
	{"", "warehouse_id expected_warehouse_id fulfillment_warehouse_id from_warehouse_id to_warehouse_id origin_warehouse_id destination_warehouse_id", ownerOfWarehouse},
	{"", "work_center_id", ownedBy("mrp_work_centers")},
	{"", "work_order_id", ownedBy("mrp_work_orders")},
}

// otherFields holds the fields that end like a record id and are none of a
// company, or none that a table here could tell.
var otherFields = map[string]string{
	"actor_id":                 "a user",
	"approval_request_id":      "read from the database, not from the request",
	"approver_role_id":         "a role",
	"approver_user_id":         "a user",
	"assignee_id":              "a user",
	"challenge_id":             "the module's own text",
	"command_ids":              "read from the database, not from the request",
	"company_id":               "the workspace; whoever reads it checks the user's assignment",
	"default_assignee_user_id": "a user",
	"delegate_id":              "a user",
	"gps_device_id":            "the maker's text",
	"group_id":                 "belongs to several companies; consol checks each member, an elimination rule only carries it",
	"id":                       "the record that the body describes, new ones have none",
	"inspector_id":             "a user",
	"manager_id":               "a user, except in hr",
	"national_id":              "a person's number",
	"owner_id":                 "a user",
	"base_period_id":           "the calendar, which companies share: a period exists once by its dates",
	"compare_period_id":        "see base_period_id",
	"period_id":                "see base_period_id, except in payroll and tax",
	"principal_id":             "a user or role, by principal_type",
	"provider_event_id":        "the provider's text",
	"record_id":                "by record_type; mrp filters by company",
	"reference_id":             "by reference_module; a hold or an inspection acts in its own company only",
	"result_id":                "the provider's text; treasury filters by company",
	"role_id":                  "a role",
	"rule_id":                  "an elimination rule belongs to two companies",
	"sender_id":                "a user",
	"source_company_id":        "elimination checks both companies",
	"source_id":                "by source_type; ap checks the document",
	"subject_user_id":          "a user",
	"target_company_id":        "elimination checks both companies",
	"tax_id":                   "a tax rate, shared, or a taxpayer number",
	"template_id":              "elsewhere a board pack template, shared",
	"unit_id":                  "shared",
	"user_id":                  "a user",
}

// unscopedFormPrefixes are the paths whose forms may name records of another
// company, because the module decides that by itself.
var unscopedFormPrefixes = []string{
	"/api/v1/", "/api/v2/", "/webhooks/", "/finance/bankfeeds/webhooks/", // no session
	"/auth/", "/users", "/roles", "/permissions", // administration of users
	"/masterdata/", // masterdata/shared.Scope
	"/portal/",     // a partner's or employee's own records
}

// maxRecordBody bounds a body that recordAccess has to read to find ids.
const maxRecordBody = 4 << 20

// recordKeys returns the pattern cut after each parameter, with its name.
func recordKeys(pattern string) (keys, params []string) {
	for at := 0; ; {
		open := strings.IndexByte(pattern[at:], '{')
		if open < 0 {
			return keys, params
		}
		end := at + open + strings.IndexByte(pattern[at+open:], '}')
		name, _, _ := strings.Cut(pattern[at+open+1:end], ":")
		keys = append(keys, pattern[:end+1])
		params = append(params, name)
		at = end + 1
	}
}

// uuidPaths are the entries of pathRecords whose ids are not numbers.
var uuidPaths = map[string]bool{"/finance/banking/transactions/{id}": true}

// pathIDs returns the id as the parameter of the owner query, nil when it
// cannot be one and the handler will refuse it.
func pathIDs(key, value string) any {
	if uuidPaths[key] {
		if id, err := uuid.Parse(value); err == nil {
			return [][16]byte{id}
		}
		return nil
	}
	if id, err := strconv.ParseInt(value, 10, 64); err == nil {
		return []int64{id}
	}
	return nil
}

// fieldQuery finds the table of a field. Point of sale clients also write
// productId and ProductID, so neither case nor underscores count.
func fieldQuery(path, name string) string {
	name = strings.ReplaceAll(foldName(name), "_", "")
	for _, field := range recordFields {
		if strings.HasPrefix(path, field.prefix) && slices.Contains(strings.Fields(strings.ReplaceAll(field.names, "_", "")), name) {
			return field.query
		}
	}
	return ""
}

// recordAccess answers 404 when the path names a record of another company and
// 400 when a field does. A user without a company may name none.
func recordAccess(db shared.RowQuerier, routes chi.Routes, logger *slog.Logger) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			company, _ := shared.CompanyIDFromContext(r.Context())
			refuse := func(status int, err error) {
				if err != nil && logger != nil {
					logger.Error("check the company of a record", slog.String("path", r.URL.Path), slog.Any("error", err))
				}
				message := ""
				if status == http.StatusBadRequest {
					// Seen by someone who changed the company in another tab.
					message = "The form refers to a record that the current company does not have. Go back, reload the page and try again."
				}
				shared.WriteHTTPError(w, status, message)
			}
			// chi routes the path as it was sent, when it was escaped unusually.
			path := r.URL.RawPath
			if path == "" {
				path = r.URL.Path
			}
			match := chi.NewRouteContext()
			if routes.Match(match, r.Method, path) {
				keys, params := recordKeys(match.RoutePattern())
				for i, key := range keys {
					ids := pathIDs(key, match.URLParam(params[i]))
					if query := pathRecords[key]; query != "" && ids != nil {
						own, err := ownRecords(r, db, query, ids, company)
						if err != nil {
							refuse(http.StatusInternalServerError, err)
							return
						}
						if !own {
							refuse(http.StatusNotFound, nil)
							return
						}
					}
				}
			}
			if slices.ContainsFunc(unscopedFormPrefixes, func(p string) bool { return strings.HasPrefix(r.URL.Path, p) }) {
				next.ServeHTTP(w, r)
				return
			}
			fields, err := requestFields(w, r)
			if err != nil {
				var tooLarge *http.MaxBytesError
				if errors.As(err, &tooLarge) {
					refuse(http.StatusRequestEntityTooLarge, nil)
					return
				}
				refuse(http.StatusBadRequest, nil)
				return
			}
			for query, ids := range fields {
				own, err := ownRecords(r, db, query, ids, company)
				if err != nil {
					refuse(http.StatusInternalServerError, err)
					return
				}
				if !own {
					refuse(http.StatusBadRequest, nil)
					return
				}
			}
			next.ServeHTTP(w, r)
		})
	}
}

// ownRecords reports whether each of the records is the company's, has no
// company or does not exist. A record of several companies is one of each.
func ownRecords(r *http.Request, db shared.RowQuerier, query string, ids any, company int64) (bool, error) {
	var own bool
	err := db.QueryRow(r.Context(), `SELECT COALESCE(bool_and(own), true) FROM (
		SELECT bool_or(o.company IS NULL OR o.company = $2) AS own FROM (`+query+`) AS o(id, company) GROUP BY o.id) AS records`, ids, company).Scan(&own)
	return own, err
}

// requestFields collects the record ids of the query string and the body by
// the query that finds their company, and leaves the body readable.
func requestFields(w http.ResponseWriter, r *http.Request) (map[string][]int64, error) {
	fields := map[string][]int64{}
	add := func(name, value string) {
		id, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
		if err != nil || id <= 0 {
			return
		}
		if query := fieldQuery(r.URL.Path, name); query != "" && !slices.Contains(fields[query], id) {
			fields[query] = append(fields[query], id)
		}
	}
	mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	switch {
	case r.Method == http.MethodGet || r.Method == http.MethodHead || r.Body == nil:
	case mediaType == "application/x-www-form-urlencoded", mediaType == "multipart/form-data":
		// The CSRF check has read the form already, unless a header carried the
		// token.
		if r.PostFormValue("") == "" && r.PostForm == nil {
			return nil, errors.New("unreadable form")
		}
		for name, values := range r.PostForm {
			for _, value := range values {
				add(name, value)
			}
		}
	default:
		// Handlers decode JSON whatever the content type says.
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRecordBody))
		if err != nil {
			return nil, err
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		jsonFields(body, add)
	}
	for name, values := range r.URL.Query() {
		for _, value := range values {
			add(name, value)
		}
	}
	return fields, nil
}

// jsonFields calls add for every number or string of the first JSON value,
// with the name it has there. It reads what json.Decoder would: names in any
// case, and all of a name that is repeated. Anything else is the handler's to
// refuse.
func jsonFields(body []byte, add func(name, value string)) {
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	var walk func(name string) error
	walk = func(name string) error {
		token, err := decoder.Token()
		if err != nil {
			return err
		}
		switch value := token.(type) {
		case json.Delim:
			for decoder.More() {
				if value == '{' {
					key, err := decoder.Token()
					if err != nil {
						return err
					}
					name, _ = key.(string)
				}
				if err := walk(name); err != nil {
					return err
				}
			}
			_, err = decoder.Token()
			return err
		case json.Number:
			add(name, value.String())
		case string:
			add(name, value)
		}
		return nil
	}
	_ = walk("")
}

// foldName brings a name to the one form that json.Decoder takes for equal.
func foldName(name string) string {
	return strings.ToLower(strings.Map(func(r rune) rune {
		for {
			next := unicode.SimpleFold(r)
			if next <= r {
				return next
			}
			r = next
		}
	}, name))
}

// UncheckedRecordPaths returns the parameters of the routes that are neither
// checked by recordAccess nor listed with a reason, so that a test can demand
// a decision for each new route.
func UncheckedRecordPaths(handler http.Handler) ([]string, error) {
	entries, err := WalkRoutes(handler)
	if err != nil {
		return nil, err
	}
	var missing []string
	for _, entry := range entries {
		keys, _ := recordKeys(entry.Pattern)
		for _, key := range keys {
			if pathRecords[key] == "" && otherPaths[key] == "" && !slices.Contains(missing, key) {
				missing = append(missing, key)
			}
		}
	}
	return missing, nil
}
