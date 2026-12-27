//go:build integration

package main

import (
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	accountingmoney "github.com/odyssey-erp/odyssey-erp/internal/accounting/money"
	"github.com/odyssey-erp/odyssey-erp/internal/ap"
	"github.com/odyssey-erp/odyssey-erp/internal/ar"
	"github.com/odyssey-erp/odyssey-erp/internal/cmms"
	"github.com/odyssey-erp/odyssey-erp/internal/hr/employees"
	"github.com/odyssey-erp/odyssey-erp/internal/procurement"
	"github.com/odyssey-erp/odyssey-erp/internal/qms"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/signin"
)

// TestARecordConcernsTheCompanyOfItsDocument, whoever makes it and wherever they are.
func TestARecordConcernsTheCompanyOfItsDocument(t *testing.T) {
	f := newHTTPSuiteFor(t, "full")
	here, _, supplier := f.company("A")
	there, customer, vendor := f.company("B")
	user, c := f.everything("approver", here, there)
	company := func(entity, action string, id any) string {
		return f.text(`SELECT COALESCE(MAX(company_id::text),'none')||' of '||COUNT(*) FROM audit_logs WHERE entity=$1 AND action=$2 AND entity_id=$3`, entity, action, fmt.Sprint(id))
	}
	concerns := func(id int64) string { return fmt.Sprintf("%d of 1", id) }

	t.Run("approved while working in another company", func(t *testing.T) {
		worker := f.employee(there, "worker")
		requester := f.user("requester", there)
		policy := f.id(`INSERT INTO approval_policies(name,module,company_id,created_by) VALUES('suite','OVERTIME',$1,$2) RETURNING id`, there, user)
		step := f.id(`INSERT INTO approval_policy_steps(policy_id,step_order,name,approver_user_id,required_approvals,escalation_hours) VALUES($1,1,'one',$2,1,24) RETURNING id`, policy, user)
		overtime := f.id(`INSERT INTO hr_overtime_requests(company_id,employee_id,worked_on,minutes) VALUES($1,$2,CURRENT_DATE,60) RETURNING id`, there, worker)
		request := f.id(`INSERT INTO approval_requests(policy_id,module,document_id,requester_id,status,company_id) VALUES($1,'OVERTIME',$2,$3,'PENDING',$4) RETURNING id`, policy, overtime, requester, there)
		f.exec(`UPDATE hr_overtime_requests SET approval_request_id=$1 WHERE id=$2`, request, overtime)
		f.exec(`INSERT INTO approval_assignments(request_id,policy_step_id,step_order,approver_id,status) VALUES($1,$2,1,$3,'PENDING')`, request, step, user)
		c.do(http.MethodPost, fmt.Sprintf("/approvals/%d/approve", request), url.Values{"note": {"fine"}}, nil)
		require.Equal(t, "APPROVED", f.text(`SELECT status FROM hr_overtime_requests WHERE id=$1`, overtime), c.do(http.MethodGet, "/approvals", nil, nil).Body.String())
		require.Equal(t, concerns(there), company("hr_overtime_request", "OVERTIME_APPROVED", overtime))
	})

	audit := shared.NewAuditLogger(f.pool)
	t.Run("made by a job", func(t *testing.T) {
		asset := f.id(`INSERT INTO assets(company_id,code,name) VALUES($1,$2,'x') RETURNING id`, there, "AS"+f.suffix)
		schedule := f.id(`INSERT INTO pm_schedules(company_id,asset_id,name,frequency_type,frequency_value,next_due_date,active) VALUES($1,$2,'x','DAILY',1,CURRENT_DATE-1,TRUE) RETURNING id`, there, asset)
		maintenance := cmms.NewService(cmms.NewRepository(f.pool))
		maintenance.SetAuditLogger(audit)
		orders, err := maintenance.GenerateDuePMWorkOrders(t.Context(), there, user)
		require.NoError(t, err)
		require.Len(t, orders, 1)
		require.Equal(t, concerns(there), company(cmms.AuditEntityPMSchedule, "run_due", schedule))

		moved := f.employee(there, "moved")
		department := f.id(`INSERT INTO hr_departments(company_id,code,name) VALUES($1,'D','D') RETURNING id`, there)
		f.exec(`INSERT INTO hr_employee_job_history(company_id,employee_id,department_id,valid_from,status,employment_type) VALUES($1,$2,$3,CURRENT_DATE,'ACTIVE','PERMANENT')`, there, moved, department)
		_, err = employees.NewService(f.pool, audit).ApplyDueJobChangesForCompany(t.Context(), there, time.Now())
		require.NoError(t, err)
		require.Equal(t, concerns(there), company("hr_employee", employees.ActionEmployeeJobChanged, moved))

		hold := f.id(`INSERT INTO qms_holds(company_id,reference_module,reference_id,reason,created_by) VALUES($1,'mrp',1,'x',$2) RETURNING id`, there, user)
		quality := qms.NewService(qms.NewRepository(f.pool))
		quality.SetAuditLogger(audit)
		require.NoError(t, quality.ReleaseQualityHold(t.Context(), hold, there, user))
		require.Equal(t, concerns(there), company(qms.AuditEntityHold, "release", hold))

		bill := f.id(`INSERT INTO ap_invoices(number,supplier_id,company_id,currency,subtotal,total,status,due_at) VALUES($1,$2,$3,'IDR',10,10,'DRAFT',NOW()) RETURNING id`, "JOB"+f.suffix, vendor, there)
		f.exec(`INSERT INTO ap_matching_runs(ap_invoice_id,status,invoice_total,action_recommended) VALUES($1,'MATCHED',10,'POST')`, bill)
		payables := ap.NewService(ap.NewRepository(f.pool), nil)
		payables.SetAuditLogger(audit)
		require.NoError(t, payables.PostAPInvoice(t.Context(), ap.PostAPInvoiceInput{InvoiceID: bill, CompanyID: there, PostedBy: user}))
		require.Equal(t, concerns(there), company("ap_invoice", "post", bill))

		invoice := f.id(`INSERT INTO ar_invoices(number,customer_id,currency,subtotal,total,status,due_at) VALUES($1,$2,'IDR',10,10,'POSTED',NOW()) RETURNING id`, "ON"+f.suffix, customer)
		receivables := ar.NewService(ar.NewRepository(f.pool))
		receivables.SetAuditLogger(audit)
		payment, err := receivables.RegisterARPayment(t.Context(), there, ar.CreateARPaymentInput{Amount: 10, Currency: "IDR", PaidAt: time.Now(), Method: "ONLINE", CreatedBy: user, Allocations: []ar.PaymentAllocationInput{{ARInvoiceID: invoice, Amount: 10}}})
		require.NoError(t, err)
		require.Equal(t, concerns(there), company("ar_payment", "record", payment.ID))
	})

	t.Run("requests for quotation", func(t *testing.T) {
		repo := procurement.NewSourcingRepository(f.pool)
		sourcing := procurement.NewSourcingService(repo, nil, audit, nil)
		created, err := sourcing.CreateRFQ(shared.WithAuditCompany(t.Context(), here), procurement.CreateRFQInput{CompanyID: here, CreatedBy: user, Number: "RFQ" + f.suffix, Currency: "IDR", ResponseDueAt: time.Now().Add(time.Hour), Weights: procurement.DefaultRFQWeights(),
			Lines: []procurement.RFQLineInput{{ProductID: f.product(here, "RFQ"), Quantity: "1"}}, SupplierIDs: []int64{supplier}})
		require.NoError(t, err)
		require.Equal(t, concerns(here), company("procurement_rfq", "RFQ_CREATE", created.ID), "it named nobody, and was not stored")
		f.exec(`UPDATE rfqs SET status='ISSUED' WHERE id=$1`, created.ID)
		line := f.id(`SELECT id FROM rfq_lines WHERE rfq_id=$1`, created.ID)
		bid, err := sourcing.CreateBid(shared.WithAuditCompany(t.Context(), here), procurement.CreateBidInput{RFQID: created.ID, SupplierID: supplier, CompanyID: here, CreatedBy: user, Currency: "IDR", FXRate: "1", FXRateDate: time.Now(),
			Lines: []procurement.BidLineInput{{RFQLineID: line, Quantity: "1", UnitPrice: accountingmoney.Must("5", 2), TaxAmount: accountingmoney.Must("0", 2), FreightAmount: accountingmoney.Must("0", 2)}}})
		require.NoError(t, err)
		require.Equal(t, concerns(here), company("procurement_rfq", "RFQ_BID_CREATE", bid))
	})

	t.Run("roles and portals", func(t *testing.T) {
		role := f.role("plain")
		f.user("org", here, append([]string{"org.edit", "finance.ar.view"}, administrator...)...)
		_, page := f.signIn("org").tell(fmt.Sprintf("/access/roles/%d", role), url.Values{"granted": {f.text(`SELECT id::text FROM permissions WHERE name='finance.ar.view'`)}})
		require.Contains(t, page, "Permissions of the role saved")
		require.Equal(t, "none of 1", company("role", "roles.permissions_changed", role), "it applies in every company")

		visitor := f.id(`INSERT INTO users(email,password_hash) VALUES($1,'x') RETURNING id`, f.email("visitor"))
		f.exec(`INSERT INTO portal_users(company_id,user_id,portal_type,customer_id) VALUES($1,$2,'CUSTOMER',$3)`, there, visitor, customer)
		require.NoError(t, shared.RecordAudit(t.Context(), f.pool, shared.AuditLog{ActorID: visitor, Action: "signed_in", Entity: signin.AuditEntity, EntityID: fmt.Sprint(visitor)}))
		require.Equal(t, concerns(there), company(signin.AuditEntity, "signed_in", visitor))
		// Somebody who works in one company and is a customer of another is staff of the first.
		clerk := f.user("clerk", here)
		f.exec(`INSERT INTO portal_users(company_id,user_id,portal_type,customer_id) VALUES($1,$2,'CUSTOMER',$3)`, there, clerk, customer)
		require.NoError(t, shared.RecordAudit(t.Context(), f.pool, shared.AuditLog{ActorID: clerk, Action: "signed_in", Entity: signin.AuditEntity, EntityID: fmt.Sprint(clerk)}))
		require.Equal(t, concerns(here), company(signin.AuditEntity, "signed_in", clerk))
	})

	t.Run("of earlier releases", func(t *testing.T) {
		worker := f.employee(there, "old")
		leave := f.id(`INSERT INTO hr_leave_types(company_id,code,name) VALUES($1,$2,'x') RETURNING id`, there, "L"+f.suffix[8:])
		ncr := f.id(`INSERT INTO ncrs(company_id,number,title,detected_by,created_by) VALUES($1,$2,'x',$3,$3) RETURNING id`, there, "N"+f.suffix[8:], user)
		asset := f.id(`INSERT INTO assets(company_id,code,name) VALUES($1,$2,'x') RETURNING id`, there, "OLD"+f.suffix)
		records := map[string]int64{
			"hr_employee":        worker,
			"hr_leave_request":   f.id(`INSERT INTO hr_leave_requests(employee_id,leave_type_id,start_date,end_date,days,status) VALUES($1,$2,CURRENT_DATE,CURRENT_DATE,1,'PENDING') RETURNING id`, worker, leave),
			"qms_ncr":            ncr,
			"cmms_asset":         asset,
			"cmms_meter_reading": f.id(`INSERT INTO meter_readings(asset_id,reading_type,value,reading_date,entered_by) VALUES($1,'HOURS',1,CURRENT_DATE,$2) RETURNING id`, asset, user),
			"hr_expense_claim":   f.id(`SELECT nextval('hr_expense_claims_id_seq')`), // it was deleted
		}
		for entity, id := range records {
			f.exec(`INSERT INTO audit_logs(actor_id,action,entity,entity_id,meta) VALUES($1,'before 000178',$2,$3,'{}')`, user, entity, fmt.Sprint(id))
		}
		migration, err := os.ReadFile("../../migrations/000179_audit_company_backfill.up.sql")
		require.NoError(t, err)
		backfill, _, found := strings.Cut(string(migration), "CREATE INDEX")
		require.True(t, found)
		// It reads a table that 000258 has removed since.
		_, err = f.pool.Exec(t.Context(), `CREATE TEMP TABLE supplier_audits(id BIGINT, company_id BIGINT) ON COMMIT DROP;`+backfill)
		require.NoError(t, err)
		for entity, id := range records {
			want := concerns(there)
			if entity == "hr_expense_claim" {
				want = "none of 1"
			}
			require.Equal(t, want, company(entity, "before 000178", id), entity)
		}
	})
}
