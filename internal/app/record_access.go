package app

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"mime"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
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
// when a route or a field is in none of the tables, and
// TestRealisticRecordTablesFitTheirModules when the table is not the module's.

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
	ownerOfException  = "SELECT e.id, COALESCE(i.company_id, s.company_id) FROM ap_exceptions e JOIN ap_invoices i ON i.id = e.ap_invoice_id JOIN suppliers s ON s.id = i.supplier_id WHERE e.id = ANY($1)"
	ownerOfBidLine    = "SELECT l.id, b.company_id FROM rfq_bid_lines l JOIN rfq_bids b ON b.id = l.bid_id WHERE l.id = ANY($1)"
	ownerOfSparePart  = "SELECT p.id, w.company_id FROM work_order_spare_parts p JOIN work_orders w ON w.id = p.work_order_id WHERE p.id = ANY($1)"
	ownerThroughStore = "SELECT t.id, b.company_id FROM %s t JOIN warehouses w ON w.id = t.warehouse_id JOIN branches b ON b.id = w.branch_id WHERE t.id = ANY($1)"
)

// pathRecords holds every route pattern up to and including a parameter that
// is a record id.
var pathRecords = map[string]string{
	"/accounting/banks/statements/{id}":                     ownedThrough("bank_statements", "bank_account_id", "bank_accounts"),
	"/accounting/budgets/{id}":                              ownedBy("accounts"),
	"/accounting/coa/{id}":                                  ownedBy("accounts"),
	"/accounting/fixed-assets/{id}":                         ownedBy("fixed_assets"),
	"/accounting/journals/repeating/{id}":                   ownedBy("journal_repeats"),
	"/accounting/periods/{id}":                              ownedBy("accounting_periods"),
	"/accounting/report-schedules/{id}":                     ownedBy("report_schedules"),
	"/accounting/revaluations/{id}":                         ownedBy("fx_revaluation_runs"),
	"/api/freight/charges/{id}":                             ownedBy("freight_charges"),
	"/api/freight/rate-cards/{id}":                          ownedBy("rate_cards"),
	"/board-packs/{id}":                                     ownedBy("board_packs"),
	"/close-runs/{id}":                                      ownedBy("period_close_runs"),
	"/close-runs/{id}/checklist/{itemID}":                   ownedThrough("period_close_checklist_items", "period_close_run_id", "period_close_runs"),
	"/cmms/assets/{id}":                                     ownedBy("assets"),
	"/cmms/sensors/{id}":                                    ownedBy("cmms_iot_sensors"),
	"/cmms/sensors/alerts/{id}":                             ownedBy("cmms_predictive_alerts"),
	"/cmms/work-orders/{id}/tasks/{taskID}":                 ownedThrough("work_order_tasks", "work_order_id", "work_orders"),
	"/cmms/pm-schedules/{id}":                               ownedBy("pm_schedules"),
	"/cmms/spare-parts/{id}":                                ownedBy("spare_parts"),
	"/cmms/work-order-spare-parts/{id}":                     ownerOfSparePart,
	"/cmms/work-orders/{id}":                                ownedBy("work_orders"),
	"/crm/activities/{id}":                                  ownedBy("crm_activities"),
	"/portal/admin/invitations/{id}":                        ownedBy("portal_invitations"),
	"/portal/admin/members/{id}":                            ownedBy("portal_users"),
	"/crm/contacts/{id}":                                    ownedBy("crm_contacts"),
	"/crm/leads/{id}":                                       ownedBy("crm_leads"),
	"/crm/opportunities/{id}":                               ownedBy("crm_opportunities"),
	"/delivery/orders/returns/{returnID}":                   ownedBy("return_delivery_orders"),
	"/delivery/orders/{id}":                                 ownedBy("delivery_orders"),
	"/distribution/loads/{id}":                              ownedBy("loads"),
	"/distribution/loads/{id}/documents/{documentID}":       ownedBy("load_documents"),
	"/distribution/loads/{id}/parcels/{bookingID}":          ownedBy("carrier_bookings"),
	"/distribution/planning/rules/{id}":                     ownedBy("planning_rules"),
	"/distribution/transfers/{id}":                          ownedBy("transfer_orders"),
	"/documents/control/{id}":                               ownedBy("documents"),
	"/documents/control/{id}/access/{entryID}":              ownedBy("document_acls"),
	"/documents/control/retention/policies/{policyID}":      ownedBy("retention_policies"),
	"/documents/control/retention/holds/{holdID}":           ownedBy("legal_holds"),
	"/documents/control/retention/requests/{requestID}":     ownedBy("disposition_requests"),
	"/documents/control/{id}/comments/{commentID}":          ownedBy("document_comments"),
	"/documents/control/{id}/versions/{versionID}":          ownedBy("document_versions"),
	"/documents/library/{id}":                               ownedBy("documents"),
	"/documents/library/{id}/sessions/{sessionID}":          ownedBy("doc_collaboration_sessions"),
	"/documents/library/{id}/versions/{versionID}":          ownedBy("document_versions"),
	"/finance/ap/debit-notes/from-return/{returnID}":        ownedBy("goods_return_grns"),
	"/finance/ap/debit-notes/{id}":                          ownedBy("ap_debit_notes"),
	"/finance/ap/exceptions/{id}":                           ownerOfException,
	"/finance/ap/invoices/from-grn/{grnID}":                 ownedBy("grns"),
	"/finance/ap/invoices/from-po/{poID}":                   ownedBy("pos"),
	"/finance/ap/invoices/{id}":                             ownerOfAPInvoice,
	"/finance/ap/matching/{id}":                             ownerOfAPInvoice,
	"/finance/ap/matching-policies/{id}":                    "SELECT id, company_id FROM ap_matching_policies WHERE id = ANY($1) AND company_id IS NOT NULL",
	"/finance/ap/payments/{id}":                             ownedBy("ap_payments"),
	"/finance/ar/invoices/{id}/online-payments/{paymentID}": ownedBy("payment_intents"),
	"/finance/ar/online-payments/{id}":                      ownedBy("payment_reconciliation_issues"),
	"/finance/ap/credits/{id}":                              ownedBy("ap_payments"),
	"/finance/ap/credits/{id}/refunds/{refundID}":           ownedBy("ap_payments"),
	"/finance/ar/credits/{id}":                              ownedBy("ar_payments"),
	"/finance/ap/advances/{id}":                             ownedBy("ap_payments"),
	"/finance/ap/advances/{id}/refunds/{refundID}":          ownedBy("ap_payments"),
	"/finance/ap/advances/{id}/invoices/{invoiceID}":        ownerOfAPInvoice,
	"/finance/ap/advances/{id}/plans/{invoiceID}":           ownerOfAPInvoice,
	"/finance/ar/advances/{id}":                             ownedBy("ar_payments"),
	"/finance/ar/advances/{id}/refunds/{refundID}":          ownedBy("ar_payments"),
	"/finance/ar/advances/{id}/invoices/{invoiceID}":        ownedBy("ar_invoices"),
	"/finance/ar/advances/{id}/plans/{invoiceID}":           ownedBy("ar_invoices"),
	"/finance/ar/credits/{id}/refunds/{refundID}":           ownedBy("ar_payments"),
	"/finance/ap/received/clearings/{id}":                   ownedBy("grir_clearings"),
	"/finance/bankfeeds/accounts/{id}":                      ownedThrough("bank_connection_accounts", "connection_id", "bank_connections"),
	"/finance/bankfeeds/connections/{id}":                   ownedBy("bank_connections"),
	"/finance/forecasting/adjustments/{id}":                 ownedBy("forecast_adjustments"),
	"/finance/forecasting/scenarios/{id}":                   ownedBy("forecast_scenarios"),
	"/finance/ap/payment-reversals/{id}":                    ownedBy("ap_payments"),
	"/finance/ar/payment-reversals/{id}":                    ownedBy("ar_payments"),
	"/finance/ar/credit-notes/from-return/{returnID}":       ownedBy("return_delivery_orders"),
	"/finance/ar/credit-notes/{id}":                         ownedBy("ar_credit_notes"),
	"/finance/ar/invoices/from-delivery/{doID}":             ownedBy("delivery_orders"),
	"/finance/ar/invoices/{id}":                             ownedBy("ar_invoices"),
	"/finance/banking/accounts/{id}":                        ownedBy("bank_accounts"),
	"/finance/banking/transactions/{id}":                    ownedThrough("bank_transactions", "bank_account_id", "bank_accounts"),
	"/finance/banking/till/{id}":                            ownedBy("pos_settlements"),
	"/finance/banking/imports/{id}":                         ownedThrough("statement_import_runs", "bank_account_id", "bank_accounts"),
	"/finance/treasury/bank-accounts/{id}":                  ownedBy("treasury_supplier_bank_accounts"),
	"/finance/treasury/batches/{id}":                        ownedBy("treasury_payment_batches"),
	"/finance/treasury/batches/{id}/items/{item_id}":        ownedThrough("treasury_payment_batch_items", "batch_id", "treasury_payment_batches"),
	"/finance/treasury/suppliers/{supplier_id}":             ownedBy("suppliers"),
	"/hr/checklists/assets/{aid}":                           ownedBy("fixed_assets"),
	"/hr/checklists/items/{iid}":                            ownedBy("hr_checklist_template_items"),
	"/hr/checklists/tasks/{tid}":                            ownedBy("hr_employee_checklist_tasks"),
	"/hr/checklists/templates/{tid}":                        ownedBy("hr_checklist_templates"),
	"/hr/checklists/{id}":                                   ownedBy("hr_employee_checklists"),
	"/hr/employees/{id}":                                    ownedBy("hr_employees"),
	"/hr/employees/{id}/contacts/{cid}":                     ownedBy("hr_employee_emergency_contacts"),
	"/hr/expenses/{id}":                                     ownedBy("hr_expense_claims"),
	"/hr/expenses/payments/{id}":                            ownedBy("expense_payments"),
	"/hr/holidays/{id}":                                     ownedBy("hr_holidays"),
	"/hr/leave/{id}":                                        ownedThrough("hr_leave_requests", "employee_id", "hr_employees"),
	"/hr/overtime/{id}":                                     ownedBy("hr_overtime_requests"),
	"/hr/performance/cycles/{id}":                           ownedBy("hr_performance_cycles"),
	"/hr/performance/reviews/{pid}":                         ownedBy("hr_performance_participants"),
	"/hr/performance/reviews/{pid}/goals/{gid}":             ownedBy("hr_performance_goals"),
	"/hr/profile-changes/{id}":                              ownedBy("hr_profile_change_requests"),
	"/inventory/adjustments/{id}":                           fmt.Sprintf(ownerThroughStore, "inventory_adjustments"),
	"/inventory/lots/{id}":                                  fmt.Sprintf(ownerThroughStore, "inventory_lots"),
	"/inventory/lots/movements/{id}":                        fmt.Sprintf(ownerThroughStore, "inventory_tx"),
	"/inventory/stock-takes/{id}":                           fmt.Sprintf(ownerThroughStore, "inventory_stock_takes"),
	"/logistics/carriers/{id}":                              ownedBy("carriers"),
	"/logistics/drivers/{id}":                               ownedBy("drivers"),
	"/logistics/fleets/{id}":                                ownedBy("fleets"),
	"/logistics/freight/{id}":                               ownedBy("freight_charges"),
	"/logistics/rate-cards/{id}":                            ownedBy("rate_cards"),
	"/logistics/shipments/{id}":                             ownedBy("shipments"),
	"/logistics/trips/{id}":                                 ownedBy("trips"),
	"/logistics/trips/{id}/costs/{costID}":                  ownedBy("trip_costs"),
	"/logistics/trips/{id}/stops/{stopID}":                  ownedBy("trip_stops"),
	"/logistics/vehicles/{id}":                              ownedBy("vehicles"),
	"/mrp/boms/{id}":                                        ownedBy("mrp_boms"),
	"/mrp/decisions/{id}":                                   ownedBy("mrp_decisions"),
	"/mrp/decisions/{id}/evidence/{evidenceID}":             ownedBy("mrp_decision_evidence"),
	"/mrp/exceptions/{id}":                                  ownedBy("mrp_exceptions"),
	"/mrp/operations/{id}":                                  ownedBy("mrp_work_order_operations"),
	"/mrp/planning-recommendations/{id}":                    ownedThrough("mrp_planning_recommendations", "run_id", "mrp_planning_runs"),
	"/mrp/quality-holds/{id}":                               ownedBy("qms_holds"),
	"/mrp/subcontract-operations/{id}":                      ownedBy("mrp_subcontract_operations"),
	"/mrp/wip-locations/{id}":                               ownedBy("mrp_wip_locations"),
	"/mrp/work-centers/{id}":                                ownedBy("mrp_work_centers"),
	"/mrp/work-orders/{id}":                                 ownedBy("mrp_work_orders"),
	"/mrp/work-orders/{id}/operations/{operationID}":        ownedBy("mrp_work_order_operations"),
	"/mrp/work-orders/{id}/reports/{reportID}":              ownedBy("mrp_operation_reports"),
	"/payroll/payslips/{id}":                                ownerOfPayslip,
	"/payroll/recurring/{id}":                               ownedThrough("payroll_recurring_components", "component_id", "payroll_components"),
	"/payroll/settings/annual-rules/{id}":                   ownedBy("payroll_annual_tax_rules"),
	"/payroll/settings/components/{id}":                     ownedBy("payroll_components"),
	"/payroll/settings/periods/{id}":                        ownedBy("payroll_periods"),
	"/payroll/settings/policies/{id}":                       ownedBy("payroll_company_policies"),
	"/payroll/tax/openings/{id}":                            ownedBy("hr_employees"),
	"/payroll/tax/settled/{id}":                             ownedBy("hr_employees"),
	"/payroll/{id}":                                         ownedBy("payroll_runs"),
	"/payroll/{id}/adjustments/{adjustmentID}":              ownedThrough("payroll_adjustments", "component_id", "payroll_components"),
	"/masterdata/import/{id}":                               ownedBy("data_imports"),
	"/pos/history/sessions/{id}":                            ownedBy("pos_sessions"),
	"/pos/history/tickets/{id}":                             ownedBy("pos_tickets"),
	"/pos/sessions/{id}":                                    ownedBy("pos_sessions"),
	"/pos/terminals/{id}":                                   ownedBy("pos_terminals"),
	"/pos/tickets/{id}":                                     ownedBy("pos_tickets"),
	"/procurement/contracts/{id}":                           ownedBy("supplier_contracts"),
	"/procurement/returns/{id}":                             ownedBy("goods_return_grns"),
	"/procurement/grns/{id}":                                ownedBy("grns"),
	"/procurement/pos/{id}":                                 ownedBy("pos"),
	"/procurement/prs/{id}":                                 ownedBy("prs"),
	"/procurement/rfq-awards/{id}":                          ownedBy("rfq_awards"),
	"/procurement/rfq-bids/{id}":                            ownedBy("rfq_bids"),
	"/procurement/rfqs/{id}":                                ownedBy("rfqs"),
	"/procurement/rfqs/{id}/suppliers/{supplierID}":         ownedBy("suppliers"),
	"/procurement/scorecards/{id}":                          ownedBy("supplier_scorecards"),
	"/procurement/variances/{id}":                           ownedBy("po_contract_variances"),
	"/projects/timesheets/{id}":                             ownedBy("timesheets"),
	"/projects/{id}":                                        ownedBy("projects"),
	"/projects/hours/{sheetID}":                             ownedBy("timesheets"),
	"/projects/workspace/{id}":                              ownedBy("projects"),
	"/projects/workspace/{id}/tasks/{taskID}":               ownedThrough("project_tasks", "project_id", "projects"),
	"/projects/workspace/{id}/schedule/baselines/{baseID}":  ownedBy("project_baselines"),
	"/projects/workspace/{id}/schedule/links/{linkID}":      ownedBy("project_task_dependencies"),
	"/projects/workspace/{id}/schedule/tasks/{taskID}":      ownedThrough("project_tasks", "project_id", "projects"),
	"/projects/workspace/{id}/milestones/{milestoneID}":     ownedThrough("project_milestones", "project_id", "projects"),
	"/qms/audits/{id}":                                      ownedBy("audits"),
	"/reports/runs/{id}":                                    ownedBy("saved_report_runs"),
	"/reports/saved/{id}":                                   ownedBy("saved_reports"),
	"/reports/schedules/{id}":                               ownedBy("saved_report_schedules"),
	"/reports/widgets/{id}":                                 ownedBy("dashboard_widgets"),
	"/qms/audits/{id}/findings/{findingID}":                 ownedThrough("audit_findings", "audit_id", "audits"),
	"/qms/capas/{id}":                                       ownedBy("capas"),
	"/qms/complaints/{id}":                                  ownedBy("customer_complaints"),
	"/qms/holds/{id}":                                       ownedBy("qms_holds"),
	"/qms/inspections/{id}":                                 ownedBy("qms_inspections"),
	"/qms/ncrs/{id}":                                        ownedBy("ncrs"),
	"/qms/objectives/{id}":                                  ownedBy("quality_objectives"),
	"/qms/plans/{id}":                                       ownedBy("qms_inspection_plans"),
	"/qms/measurements/charts/{id}":                         ownedBy("qms_spc_charts"),
	"/qms/measurements/samples/{id}":                        ownedBy("qms_lab_samples"),
	"/qms/supplier-quality/{id}":                            ownedBy("supplier_quality"),
	"/sales/customer-groups/{id}":                           ownedBy("customer_groups"),
	"/sales/customer-groups/{id}/customers/{customer}":      ownedBy("customers"),
	"/sales/price-lists/{id}":                               ownedBy("price_lists"),
	"/sales/price-lists/{id}/customers/{customer}":          ownedBy("customers"),
	"/sales/price-lists/{id}/from/{period}":                 ownedBy("price_list_periods"),
	"/sales/price-lists/{id}/from/{period}/prices/{line}":   ownedBy("price_list_lines"),
	"/sales/customers/{id}":                                 ownedBy("customers"),
	"/sales/orders/{id}":                                    ownedBy("sales_orders"),
	"/sales/quotations/{id}":                                ownedBy("quotations"),
	"/sales/shop-orders/{id}":                               ownedBy("marketplace_orders"),
	"/sales/shop-orders/notices/{id}":                       ownedBy("connector_inbox_events"),
	"/settings/api/keys/{id}":                               ownedBy("api_keys"),
	"/settings/api/webhooks/{id}":                           ownedBy("webhook_subscriptions"),
	"/settings/api/deliveries/{id}":                         ownedThrough("webhook_deliveries", "subscription_id", "webhook_subscriptions"),
	"/settings/integrations/{id}":                           ownedBy("connector_connections"),
	"/settings/integrations/{id}/commands/{command}":        ownedBy("connector_outbox_commands"),
	"/settings/integrations/{id}/mappings/{mapping}":        ownedBy("connector_object_mappings"),
	"/settings/integrations/events/{event}":                 ownedBy("outbox_events"),
	"/tax/documents/{id}":                                   ownedBy("tax_documents"),
	"/tax/periods/{id}":                                     ownedBy("tax_periods"),
	"/tax/coretax/documents/{id}":                           ownedBy("tax_documents"),
	"/tax/coretax/files/{id}":                               ownedBy("tax_invoice_files"),
	"/tax/settings/identity/{id}":                           ownedBy("company_tax_identities"),
	"/tax/settings/account/{id}":                            ownedBy("tax_account_mappings"),
	"/tax/settings/ranges/{id}":                             ownedBy("tax_invoice_number_ranges"),
	"/variance/snapshots/{id}":                              ownedThrough("variance_snapshots", "rule_id", "variance_rules"),
	"/wms/crossdocking/{id}":                                ownedBy("wms_cross_docking_plans"),
	"/wms/mhe/{id}":                                         ownedBy("wms_mhe_equipment"),
	"/wms/pick-tasks/{id}":                                  ownedBy("wms_pick_tasks"),
	"/wms/putaway/{id}":                                     ownedBy("wms_putaway_tasks"),
	"/wms/waves/{id}":                                       ownedBy("wms_pick_waves"),
}

// RecordsOfPaths returns, for each address with one record, the statement that finds the company of records by $1, a list
// of ids. For suites that open what there is.
func RecordsOfPaths() map[string]string { return maps.Clone(pathRecords) }

// otherPaths holds the parameters that recordAccess leaves to the module,
// each with the reason.
var otherPaths = map[string]string{
	"/accounting/journals/{id}":                                  "an entry carries its company on its lines and accounts; journals.Service checks them",
	"/distribution/loads/{id}/parcels/{bookingID}/papers/{kind}": "a word, such as label",
	"/accounting/opening/parts/{part}":                           "a word; the rows are those of the opening of the active company",
	"/files/{kind}":                                              "a word",
	"/files/{kind}/{id}":                                         "the table depends on the word before; attachments finds the record in the active company",
	"/files/{kind}/{id}/{file}":                                  "attachments takes only a file of the record before it",
	"/access/templates/{key}":                                    "a word: templates are part of the program",
	"/approvals/{id}":                                            "belongs to its approver, who may decide for several companies from one list; approvals checks the assignment",
	"/api/notifications/{id}":                                    "belongs to its recipient",
	"/api/v1/keys/{id}":                                          "the API key names the company",
	"/api/v1/webhooks/{id}":                                      "the API key names the company",
	"/api/v2/keys/{id}":                                          "the API key names the company",
	"/api/v2/webhooks/{id}":                                      "the API key names the company",
	"/api/v2/sales-orders/{id}":                                  "the API key names the company",
	"/api/v2/deliveries/{id}":                                    "the API key names the company",
	"/api/v2/invoices/{id}":                                      "the API key names the company",
	"/api/v2/credit-notes/{id}":                                  "the API key names the company",
	"/api/v2/payments/{id}":                                      "the API key names the company",
	"/api/v2/purchase-orders/{id}":                               "the API key names the company",
	"/api/v2/goods-receipts/{id}":                                "the API key names the company",
	"/api/v2/supplier-invoices/{id}":                             "the API key names the company",
	"/api/v2/supplier-payments/{id}":                             "the API key names the company",
	"/api/v2/products/{id}":                                      "the API key names the company",
	"/api/v2/customers/{id}":                                     "the API key names the company",
	"/api/v2/suppliers/{id}":                                     "the API key names the company",
	"/api/v2/projects/{id}":                                      "the API key names the company",
	"/getting-started/{step}":                                    "a word: the steps are part of the program",
	"/portal/admin/conversations/{kind}":                         "customer or supplier",
	"/portal/employee/payslips/{id}":                             "the user has to be the employee; payroll.Service.OwnPayslip checks it",
	"/portal/admin/conversations/{kind}/{party}":                 "the table depends on the word before; portal.Handler.chatThread checks the company",
	"/crm/{entity}":                                              "a word",
	"/crm/{entity}/{id}":                                         "the table depends on the word before; crm.Service.Reassign filters by company",
	"/eliminations/runs/{id}":                                    "belongs to two companies; elimination.Service checks both",
	"/finance/bankfeeds/webhooks/{provider}":                     "a word",
	"/finance/treasury/operations/results/{result_id}":           "the provider's text; treasury filters by company",
	"/finance/treasury/operations/{instruction_id}":              "the provider's text; treasury filters by company",
	"/masterdata/branches/{id}":                                  "administrators maintain other companies; masterdata/shared.Scope checks it",
	"/masterdata/categories/{id}":                                "see branches",
	"/masterdata/companies/{id}":                                 "see branches",
	"/masterdata/products/{id}":                                  "see branches",
	"/masterdata/suppliers/{id}":                                 "see branches",
	"/masterdata/taxes/{id}":                                     "see branches",
	"/masterdata/units/{id}":                                     "see branches",
	"/masterdata/warehouses/{id}":                                "see branches",
	"/auth/provider/{connectionID}":                              "a connection through which people sign in, whoever they are; auth asks the provider of that company",
	"/auth/provider/link/{identityID}":                           "an identity that somebody has linked with their own account; auth takes only theirs",
	"/tax/coretax/templates/{id}":                                "files of the tax office, which companies share; tax asks for the right to change what they share",
	"/tax/settings/rules/{id}":                                   "rules, which companies share; tax asks for the right to change what they share",
	"/mrp/gates/{gateType}":                                      "a word",
	"/projects/workspace/{id}/members/{memberID}":                "a user; the project before it is checked",
	"/access/assignments/{id}":                                   "access looks it up in the active company",
	"/access/reviews/{id}":                                       "access looks it up in the active company",
	"/access/roles/{id}":                                         "a role, which companies share",
	"/access/users/{id}":                                         "people may work in several companies; access decides what may be seen and changed",
	"/permissions/access-reviews/{id}":                           "see /access/reviews/{id}",
	"/permissions/scoped-assignments/{id}":                       "see /access/assignments/{id}",
	"/finance/consol/groups/{id}":                                "a group is of several companies; consol.Setup asks for all of them",
	"/finance/consol/groups/{id}/accounts/{account_id}":          "an account of the group before it",
	"/portal/customer/invoices/{id}":                             "belongs to the signed-in customer; portal.Payments.Start checks it",
	"/portal/employee/expenses/{id}":                             "belongs to the signed-in employee",
	"/portal/employee/leave/{id}":                                "belongs to the signed-in employee",
	"/portal/employee/overtime/{id}":                             "belongs to the signed-in employee",
	"/portal/employee/profile-changes/{id}":                      "belongs to the signed-in employee",
	"/webhooks/connectors/{companyID}":                           "the provider signs for the connection",
	"/webhooks/connectors/{companyID}/{connectionID}":            "the provider signs for the connection",
	"/masterdata/products/{id}/units/{unit}":                     "see branches",
	"/masterdata/products/{id}/units/{unit}/barcode":             "the barcode is that of the active company; products.saveBarcode finds the unit by its product",
}

// recordForm says which records the forms and JSON bodies of a module name.
// Names are explicit for each module: the same one means another table
// elsewhere, department_id for example.
type recordForm struct {
	prefix  string   // of the path
	modules []string // directories below internal/ whose handlers serve it
	fields  map[string]string
}

// The first prefix that fits counts.
var recordForms = []recordForm{
	{"/approvals", []string{"approvals"}, map[string]string{
		"policy_id":  ownedBy("approval_policies"),
		"request_id": ownedBy("approval_requests"),
	}},
	{"/accounting", []string{"accounting", "accounting/accounts", "accounting/banks", "accounting/journals"}, map[string]string{
		"account_id":      ownedBy("accounts"),
		"bank_account_id": ownedBy("bank_accounts"),
		"category_id":     ownedBy("fixed_asset_categories"),
		"cost_center_id":  ownedBy("cost_centers"),
		"department_id":   ownedBy("departments"),
		"parent_id":       ownedBy("accounts"),
	}},
	{"/api/freight", []string{"freight"}, map[string]string{
		"carrier_id":     ownedBy("carriers"),
		"cost_center_id": ownedBy("cost_centers"),
		"load_id":        ownedBy("loads"),
		"shipment_id":    ownedBy("shipments"),
		"warehouse_id":   ownerOfWarehouse,
	}},
	{"/board-packs", []string{"boardpack/http"}, map[string]string{
		"variance_snapshot_id": ownedThrough("variance_snapshots", "rule_id", "variance_rules"),
	}},
	{"/cmms", []string{"cmms/http"}, map[string]string{
		"asset_id":           ownedBy("assets"),
		"location_id":        ownedBy("locations"),
		"parent_id":          ownedBy("assets"),
		"product_id":         ownedBy("products"),
		"sensor_id":          ownedBy("cmms_iot_sensors"),
		"spare_part_id":      ownedBy("spare_parts"),
		"warehouse_id":       ownerOfWarehouse,
		"within_location_id": ownedBy("locations"),
	}},
	{"/crm", []string{"crm"}, map[string]string{
		"contact_id":     ownedBy("crm_contacts"),
		"customer_id":    ownedBy("customers"),
		"lead_id":        ownedBy("crm_leads"),
		"opportunity_id": ownedBy("crm_opportunities"),
		"product_id":     ownedBy("products"),
		"stage_id":       ownedBy("crm_pipeline_stages"),
	}},
	{"/delivery", []string{"delivery/orders"}, map[string]string{
		"delivery_order_line_id": ownedThrough("delivery_order_lines", "delivery_order_id", "delivery_orders"),
		"product_id":             ownedBy("products"),
		"restock_warehouse_id":   ownerOfWarehouse,
		"sales_order_id":         ownedBy("sales_orders"),
		"so_line_id":             ownedThrough("sales_order_lines", "sales_order_id", "sales_orders"),
		"warehouse_id":           ownerOfWarehouse,
	}},
	{"/distribution", []string{"distribution"}, map[string]string{
		"carrier_id":        ownedBy("carriers"),
		"driver_id":         ownedBy("drivers"),
		"from_warehouse_id": ownerOfWarehouse,
		"to_warehouse_id":   ownerOfWarehouse,
		"transfer_line_id":  ownedBy("transfer_order_lines"),
		"trip_id":           ownedBy("trips"),
		"vehicle_id":        ownedBy("vehicles"),
		"warehouse_id":      ownerOfWarehouse,
	}},
	{"/files", []string{"attachments"}, map[string]string{
		"classification_id": ownedBy("document_classifications"),
	}},
	{"/documents", []string{"documents/http"}, map[string]string{
		"category_id":       ownedBy("document_categories"),
		"classification_id": ownedBy("document_classifications"),
		"comment_id":        ownedBy("document_comments"),
		"parent_id":         ownedBy("document_categories"),
		"request_id":        ownedBy("disposition_requests"),
		"session_id":        ownedBy("doc_collaboration_sessions"),
		"step_id":           ownedBy("document_review_steps"),
		"version_id":        ownedBy("document_versions"),
	}},
	{"/finance/ap/advances", []string{"finance/credits"}, map[string]string{"invoice_id": ownerOfAPInvoice, "bank_account_id": ownedBy("bank_accounts"), "supplier_id": ownedBy("suppliers"), "purchase_order_id": ownedBy("pos")}},
	{"/finance/ar/advances", []string{"finance/credits"}, map[string]string{"invoice_id": ownedBy("ar_invoices"), "bank_account_id": ownedBy("bank_accounts"), "customer_id": ownedBy("customers"), "sales_order_id": ownedBy("sales_orders")}},
	{"/finance/ap/credits", []string{"finance/credits"}, map[string]string{"invoice_id": ownerOfAPInvoice, "bank_account_id": ownedBy("bank_accounts")}},
	{"/finance/ar/credits", []string{"finance/credits"}, map[string]string{"invoice_id": ownedBy("ar_invoices"), "bank_account_id": ownedBy("bank_accounts")}},
	{"/finance/ap", []string{"ap"}, map[string]string{
		"account_id":      ownedBy("accounts"),
		"bank_account_id": ownedBy("bank_accounts"),
		"ap_invoice_id":   ownerOfAPInvoice,
		"grn_id":          ownedBy("grns"),
		"invoice_id":      ownerOfAPInvoice,
		"line_id":         ownedThrough("ap_invoice_lines", "ap_invoice_id", "ap_invoices"),
		"po_id":           ownedBy("pos"),
		"supplier_id":     ownedBy("suppliers"),
	}},
	{"/finance/ar", []string{"ar"}, map[string]string{
		"account_id":      ownedBy("accounts"),
		"bank_account_id": ownedBy("bank_accounts"),
		"ar_invoice_id":   ownedBy("ar_invoices"),
		"connection_id":   ownedBy("connector_connections"),
		"customer_id":     ownedBy("customers"),
		"so_id":           ownedBy("sales_orders"),
	}},
	{"/finance/bankfeeds", []string{"finance/bankfeeds"}, map[string]string{
		"bank_account_id": ownedBy("bank_accounts"),
		"connection_id":   ownedBy("connector_connections"),
	}},
	{"/finance/banking", []string{"finance/banking"}, map[string]string{
		"bank_account_id":   ownedBy("bank_accounts"),
		"contra_account_id": ownedBy("accounts"),
		"from_account_id":   ownedBy("bank_accounts"),
		"gl_account_id":     ownedBy("accounts"),
		"to_account_id":     ownedBy("bank_accounts"),
	}},
	{"/finance/forecasting", []string{"finance/forecasting"}, map[string]string{
		"from_scenario_id": ownedBy("forecast_scenarios"),
		"scenario_id":      ownedBy("forecast_scenarios"),
	}},
	{"/finance/treasury", []string{"finance/treasury"}, map[string]string{
		"ap_invoice_id":          ownerOfAPInvoice,
		"bank_account_id":        ownedBy("treasury_supplier_bank_accounts"),
		"payment_connection_id":  ownedBy("connector_connections"),
		"source_bank_account_id": ownedBy("bank_accounts"),
		"supplier_id":            ownedBy("suppliers"),
		"connection_id":          ownedBy("connector_connections"),
		"batch_id":               ownedBy("treasury_payment_batches"),
		"invoice_id":             ownerOfAPInvoice,
	}},
	{"/hr/attendance", []string{"hr/attendance"}, map[string]string{
		"employee_id": ownedBy("hr_employees"),
	}},
	{"/hr/checklists", []string{"hr/checklists"}, map[string]string{
		"asset_id":     ownedBy("fixed_assets"),
		"checklist_id": ownedBy("hr_employee_checklists"),
		"employee_id":  ownedBy("hr_employees"),
		"template_id":  ownedBy("hr_checklist_templates"),
	}},
	{"/hr/employees", []string{"hr/employees"}, map[string]string{
		"contact_id":    ownedBy("hr_employee_emergency_contacts"),
		"department_id": ownedBy("hr_departments"),
		"manager_id":    ownedBy("hr_employees"),
		"position_id":   ownedBy("hr_positions"),
	}},
	{"/hr/expenses", []string{"hr/expenses"}, map[string]string{
		"account_id":         ownedBy("accounts"),
		"bank_account_id":    ownedBy("bank_accounts"),
		"payable_account_id": ownedBy("accounts"),
	}},
	{"/hr/leave", []string{"hr/leave"}, map[string]string{
		"employee_id":   ownedBy("hr_employees"),
		"leave_type_id": ownedBy("hr_leave_types"),
	}},
	{"/hr/performance", []string{"hr/performance"}, map[string]string{
		"employee_ids": ownedBy("hr_employees"),
	}},
	{"/hr/shifts", []string{"hr/schedule"}, map[string]string{
		"employee_id": ownedBy("hr_employees"),
		"shift_id":    ownedBy("hr_shifts"),
	}},
	{"/inventory", []string{"inventory"}, map[string]string{
		"lot_id":        fmt.Sprintf(ownerThroughStore, "inventory_lots"),
		"dst_warehouse": ownerOfWarehouse,
		"movement_id":   ownedBy("inventory_tx"),
		"product_id":    ownedBy("products"),
		"serial_id":     fmt.Sprintf(ownerThroughStore, "inventory_serials"),
		"src_warehouse": ownerOfWarehouse,
		"warehouse_id":  ownerOfWarehouse,
	}},
	{"/logistics", []string{"app", "logistics", "freight"}, map[string]string{
		"carrier_id":          ownedBy("carriers"),
		"charge_id":           ownedBy("freight_charges"),
		"driver_id":           ownedBy("drivers"),
		"fleet_id":            ownedBy("fleets"),
		"origin_warehouse_id": ownerOfWarehouse,
		"rate_card_id":        ownedBy("rate_cards"),
		"supplier_id":         ownedBy("suppliers"),
		"trip_id":             ownedBy("trips"),
		"vehicle_id":          ownedBy("vehicles"),
		"warehouse_id":        ownerOfWarehouse,
	}},
	{"/mrp", []string{"mrp"}, map[string]string{
		"bom_id":               ownedBy("mrp_boms"),
		"delivery_id":          ownedBy("mrp_subcontract_deliveries"),
		"lot_id":               fmt.Sprintf(ownerThroughStore, "inventory_lots"),
		"operation_id":         ownedBy("mrp_work_order_operations"),
		"produced_lot_id":      fmt.Sprintf(ownerThroughStore, "inventory_lots"),
		"produced_serial_id":   fmt.Sprintf(ownerThroughStore, "inventory_serials"),
		"product_id":           ownedBy("products"),
		"line_lot_id":          fmt.Sprintf(ownerThroughStore, "inventory_lots"),
		"line_operation_id":    ownedBy("mrp_work_order_operations"),
		"line_product_id":      ownedBy("products"),
		"step_work_center_id":  ownedBy("mrp_work_centers"),
		"routing_operation_id": ownedThrough("mrp_routing_operations", "routing_id", "mrp_routings"),
		"serial_id":            fmt.Sprintf(ownerThroughStore, "inventory_serials"),
		"supplier_id":          ownedBy("suppliers"),
		"warehouse_id":         ownerOfWarehouse,
		"wip_warehouse_id":     ownerOfWarehouse,
		"work_center_id":       ownedBy("mrp_work_centers"),
		"work_order_id":        ownedBy("mrp_work_orders"),
	}},
	{"/payroll", []string{"payroll"}, map[string]string{
		"account_id":               ownedBy("accounts"),
		"bank_account_id":          ownedBy("bank_accounts"),
		"bpjs_account_id":          ownedBy("accounts"),
		"component_id":             ownedBy("payroll_components"),
		"employer_bpjs_account_id": ownedBy("accounts"),
		"payable_account_id":       ownedBy("accounts"),
		"period_id":                ownedBy("payroll_periods"),
		"pph21_account_id":         ownedBy("accounts"),
		"salary_account_id":        ownedBy("accounts"),
	}},
	{"/pos", []string{"pos"}, map[string]string{
		"product_id":     ownedBy("products"),
		"session_id":     ownedBy("pos_sessions"),
		"terminal_id":    ownedBy("pos_terminals"),
		"ticket_line_id": ownedThrough("pos_ticket_lines", "ticket_id", "pos_tickets"),
		"ticket_id":      ownedBy("pos_tickets"),
		"warehouse_id":   ownerOfWarehouse,
	}},
	{"/procurement", []string{"procurement", "procurement/sourcing"}, map[string]string{
		"bid_line_id":           ownerOfBidLine,
		"contract_id":           ownedBy("supplier_contracts"),
		"expected_warehouse_id": ownerOfWarehouse,
		"po_id":                 ownedBy("pos"),
		"po_line_id":            ownedThrough("po_lines", "po_id", "pos"),
		"pr_id":                 ownedBy("prs"),
		"pr_line_id":            ownedThrough("pr_lines", "pr_id", "prs"),
		"product_id":            ownedBy("products"),
		"rfq_id":                ownedBy("rfqs"),
		"rfq_line_id":           ownedThrough("rfq_lines", "rfq_id", "rfqs"),
		"supplier_id":           ownedBy("suppliers"),
		"warehouse_id":          ownerOfWarehouse,
	}},
	// Hours are booked by a user, for whom the module puts its own id in.
	{"/reports", []string{"reporting"}, map[string]string{
		"connection_id": ownedBy("connector_connections"),
		"report_id":     ownedBy("saved_reports"),
	}},
	{"/projects/timesheets", []string{"projects"}, map[string]string{
		"project_id": ownedBy("projects"),
		"task_id":    ownedThrough("project_tasks", "project_id", "projects"),
	}},
	{"/projects", []string{"projects"}, map[string]string{
		"before_id":    ownedThrough("project_tasks", "project_id", "projects"),
		"employee_id":  ownedBy("hr_employees"),
		"milestone_id": ownedThrough("project_milestones", "project_id", "projects"),
		"project_id":   ownedBy("projects"),
		"replaces_id":  ownedBy("project_baselines"),
		"task_id":      ownedThrough("project_tasks", "project_id", "projects"),
	}},
	{"/qms", []string{"qms/http"}, map[string]string{
		"asset_id":     ownedBy("assets"),
		"category_id":  ownedBy("categories"),
		"customer_id":  ownedBy("customers"),
		"chart_id":     ownedBy("qms_spc_charts"),
		"equipment_id": ownedBy("qms_ate_integrations"),
		"sample_id":    ownedBy("qms_lab_samples"),
		"supplier_id":  ownedBy("suppliers"),
		"warehouse_id": ownerOfWarehouse,
	}},
	{"/sales", []string{"sales/customers", "sales/orders", "sales/prices", "sales/quotations"}, map[string]string{
		"price_list_id":            ownedBy("price_lists"),
		"customer_id":              ownedBy("customers"),
		"fulfillment_warehouse_id": ownerOfWarehouse,
		"product_id":               ownedBy("products"),
		"quotation_id":             ownedBy("quotations"),
	}},
	{"/tax", []string{"tax"}, map[string]string{
		"account_id":     ownedBy("accounts"),
		"customer_id":    ownedBy("customers"),
		"invoice_id":     ownedBy("ar_invoices"),
		"period_id":      ownedBy("tax_periods"),
		"product_id":     ownedBy("products"),
		"replacement_id": ownedBy("tax_documents"),
	}},
	{"/variance", []string{"variance"}, map[string]string{
		"rule_id": ownedBy("variance_rules"),
	}},
	{"/wms", []string{"wms"}, map[string]string{
		"bin_id":            ownedBy("wms_bins"),
		"delivery_order_id": ownedBy("delivery_orders"),
		"product_id":        ownedBy("products"),
		"source_receipt_id": ownedBy("grns"),
		"target_order_id":   ownedBy("sales_orders"),
		"warehouse_id":      ownerOfWarehouse,
		"wave_id":           ownedBy("wms_pick_waves"),
	}},
}

// otherFields holds the ids that recordAccess leaves alone, by module and
// name, or by name for all modules, each with the reason.
var otherFields = map[string]string{
	"qms/http product":             "a code or a name, looked up among the products of the company",
	"procurement/sourcing product": "as that of qms",
	"company_id":                   "the workspace; whoever reads it checks the user's assignment",
	"id":                           "the record that the body describes, new ones have none",
	"actor_id":                     "a user",
	"owner_id":                     "a user",
	"user_id":                      "a user",
	"role_id":                      "a role",
	"tax_id":                       "a tax rate, which companies share, or a taxpayer number",
	"withholding_type_id":          "a kind of tax, which companies share",
	"gl_account":                   "an account number; the freight posting that would read it is not wired up",
	"base_period_id":               "the calendar, which companies share: a period exists once by its dates",
	"compare_period_id":            "see base_period_id",

	"tax unit_id":                               "units, which companies share; tax asks for the right to change what they share",
	"accounting/journals period_id":             "see base_period_id",
	"accounting/revaluation period_id":          "see base_period_id; the run is that of the company of the session",
	"ap source_id":                              "by source_type; ap checks the document",
	"app branch_id":                             "checked with the company it is selected with",
	"approvals approver_role_id":                "a role",
	"approvals approver_user_id":                "a user",
	"approvals delegate_id":                     "a user",
	"approvals delegation_id":                   "one's own; the query asks for the delegator",
	"auth mfa_pending_user_id":                  "read from the session",
	"boardpack/http period_id":                  "see base_period_id",
	"boardpack/http template_id":                "a template, which companies share",
	"cmms/http assignee_id":                     "a user",
	"documents/http challenge_id":               "the module's own text",
	"documents/http host_user_id":               "a user",
	"documents/http principal_id":               "a user or role, by principal_type",
	"elimination/http group_id":                 "belongs to several companies; the rule only carries it",
	"elimination/http period_id":                "see base_period_id",
	"elimination/http rule_id":                  "belongs to two companies; elimination checks both",
	"elimination/http source_company_id":        "elimination checks both companies",
	"elimination/http target_company_id":        "elimination checks both companies",
	"freight manager_id":                        "a user",
	"hr/checklists default_assignee_user_id":    "a user",
	"hr/employees national_id":                  "a person's number",
	"hr/profilechanges approval_request_id":     "read from the database, not from the request",
	"hr/profilechanges employee_id":             "read from the database, not from the request",
	"logistics gps_device_id":                   "the maker's text",
	"mrp challenge_id":                          "the module's own text",
	"mrp inspection_id":                         "compared with the company in the statement of the module, or written into a text",
	"mrp plan_id":                               "written into the description of an inspection",
	"mrp ncr_id":                                "handed to qms, which filters by company",
	"mrp record_id":                             "by record_type; mrp filters by company",
	"portal customer_id":                        "see unscopedFormPrefixes",
	"portal document_id":                        "see unscopedFormPrefixes",
	"portal leave_type_id":                      "see unscopedFormPrefixes",
	"portal rfq_id":                             "see unscopedFormPrefixes",
	"portal supplier_id":                        "see unscopedFormPrefixes",
	"projects assignee_id":                      "a user",
	"projects manager_id":                       "a user",
	"projects user_id":                          "a user",
	"qms/http inspector_id":                     "a user",
	"qms/http operator_id":                      "a user",
	"qms/http reference_id":                     "by reference_module; a hold or an inspection acts in its own company only",
	"qms/http source_id":                        "by source_type; a sample acts in its own company only",
	"tax period_id":                             "a filter of a list",
	"variance period_id":                        "see base_period_id",
	"masterdata/products category_id":           "see unscopedFormPrefixes",
	"masterdata/products preferred_supplier_id": "see unscopedFormPrefixes",
	"masterdata/products unit_id":               "see unscopedFormPrefixes",
	"masterdata/warehouses branch_id":           "see unscopedFormPrefixes",
	"access branch_id":                          "a foreign key ties the branch to the company of the role",
	"rbac branch_id":                            "see unscopedFormPrefixes",
	"rbac subject_user_id":                      "a user",
}

// unscopedFormPrefixes are the paths whose forms may name records of another
// company, because the module decides that by itself.
var unscopedFormPrefixes = append([]string{
	"/auth/", "/access/", "/users", "/roles", "/permissions", // administration of people; access checks whom
	"/masterdata/", // administrators maintain other companies; masterdata/shared.Scope
	"/portal/",     // partners and employees; portal checks who they are and what they name
}, sessionless...)

// sessionless are the paths of programs that sign what they send; it is not read here.
var sessionless = []string{"/api/v1/", "/api/v2/", "/webhooks/", "/finance/bankfeeds/webhooks/"}

// maxRecordBody bounds a JSON body, maxRecordIDs the records one request may
// name.
const (
	maxRecordBody = 4 << 20
	maxRecordIDs  = 5000
)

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

// plainName brings a field name to one form. Handlers read JSON names in any
// case, point of sale clients also write productId, and a repeated form field
// may end in [].
func plainName(name string) string {
	return strings.ReplaceAll(foldName(strings.TrimSuffix(name, "[]")), "_", "")
}

// plainForms is recordForms with plain names.
var plainForms = sync.OnceValue(func() []recordForm {
	forms := slices.Clone(recordForms)
	for i, form := range forms {
		forms[i].fields = make(map[string]string, len(form.fields))
		for name, query := range form.fields {
			forms[i].fields[plainName(name)] = query
		}
	}
	return forms
})

// recordFields returns the owner queries of the forms below a path, by plain
// name.
func recordFields(path string) map[string]string {
	for _, form := range plainForms() {
		if path == form.prefix || strings.HasPrefix(path, form.prefix+"/") {
			return form.fields
		}
	}
	return nil
}

// recordAccess answers 404 when the path names a record of another company and
// 400 when a field does. A user without a company may name none.
func recordAccess(db shared.RowQuerier, routes chi.Routes, logger *slog.Logger, elsewhere otherCompany) func(http.Handler) http.Handler {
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
			// A link to a list names the company, see shared.InCompany.
			if id, err := strconv.ParseInt(r.URL.Query().Get("company"), 10, 64); err == nil && id > 0 && id != company && elsewhere != nil && elsewhere(w, r, id) {
				return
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
						own, other, err := ownRecords(r, db, query, ids, company)
						if err != nil {
							refuse(http.StatusInternalServerError, err)
							return
						}
						if !own {
							if elsewhere == nil || !elsewhere(w, r, other) {
								refuse(http.StatusNotFound, nil)
							}
							return
						}
					}
				}
			}
			// A page that filters by a foreign record shows nothing: its query is
			// limited to the company.
			below := func(prefixes []string) bool {
				return slices.ContainsFunc(prefixes, func(p string) bool { return strings.HasPrefix(r.URL.Path, p) })
			}
			unscoped := below(unscopedFormPrefixes)
			if r.Method == http.MethodGet || r.Method == http.MethodHead || below(sessionless) {
				next.ServeHTTP(w, r)
				return
			}
			fields, err := requestFields(w, r)
			if unscoped {
				fields = nil // the module decides about them
			}
			defer shared.RemoveUploads(r) // parsed here when the token came in a header
			if err != nil {
				var tooLarge *http.MaxBytesError
				if errors.Is(err, errUnreadable) {
					shared.WriteHTTPError(w, http.StatusBadRequest, unreadableText)
					return
				}
				if errors.As(err, &tooLarge) || errors.Is(err, errTooManyRecords) {
					refuse(http.StatusRequestEntityTooLarge, nil)
					return
				}
				refuse(http.StatusBadRequest, nil)
				return
			}
			for query, ids := range fields {
				own, _, err := ownRecords(r, db, query, ids, company)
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
// company or does not exist. A record of several companies is one of each. other
// is a company of one that is not.
func ownRecords(r *http.Request, db shared.RowQuerier, query string, ids any, company int64) (own bool, other int64, err error) {
	err = db.QueryRow(r.Context(), `SELECT COALESCE(bool_and(own), true), COALESCE(MIN(other) FILTER (WHERE NOT own), 0) FROM (
		SELECT bool_or(o.company IS NULL OR o.company = $2) AS own, MIN(o.company) AS other FROM (`+query+`) AS o(id, company) GROUP BY o.id) AS records`, ids, company).Scan(&own, &other)
	return own, other, err
}

// requestFields collects the records that the query string and the body name,
// by the query that finds their company. What it could not read, a handler
// cannot read either: a form leaves no body behind, JSON leaves the same bytes.
func requestFields(w http.ResponseWriter, r *http.Request) (map[string][]int64, error) {
	queries := recordFields(r.URL.Path)
	found := map[string]map[int64]struct{}{}
	total, legible := 0, true
	add := func(name, value string) {
		legible = legible && readable(name) && readable(value)
		query := queries[plainName(name)]
		if query == "" {
			return
		}
		id, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
		if err != nil || id <= 0 {
			return
		}
		if found[query] == nil {
			found[query] = map[int64]struct{}{}
		}
		if _, known := found[query][id]; !known {
			found[query][id] = struct{}{}
			total++
		}
	}
	mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	switch {
	case r.Body == nil || r.Body == http.NoBody:
	case mediaType == "application/x-www-form-urlencoded", strings.HasPrefix(mediaType, "multipart/"):
		_ = r.PostFormValue("") // parses the form unless the CSRF check has
		_ = r.Body.Close()
		r.Body = http.NoBody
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
	if !legible {
		return nil, errUnreadable
	}
	if total > maxRecordIDs {
		return nil, errTooManyRecords
	}
	fields := make(map[string][]int64, len(found))
	for query, ids := range found {
		fields[query] = slices.Collect(maps.Keys(ids))
	}
	return fields, nil
}

var errUnreadable = errors.New("the request has text that cannot be stored")

var errTooManyRecords = errors.New("the request names too many records")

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
// checked by recordAccess nor listed with a reason, and the forms that no route
// belongs to, so that a test can demand a decision for each new route.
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
	for _, form := range recordForms {
		if !slices.ContainsFunc(entries, func(e RouteEntry) bool {
			return e.Method != http.MethodGet && strings.HasPrefix(e.Pattern+"/", form.prefix+"/")
		}) {
			missing = append(missing, "no route for the forms below "+form.prefix)
		}
	}
	return missing, nil
}
