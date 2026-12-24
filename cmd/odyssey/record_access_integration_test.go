//go:build integration

package main

import (
	"fmt"
	"net/http"
	"net/url"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestRealisticRecordsStayInTheirCompany uses the demo data as somebody who
// holds every permission, first where the records belong, then in a company
// of their own. The first half proves that the second asks for real records.
func TestRealisticRecordsStayInTheirCompany(t *testing.T) {
	for _, profile := range releaseProfiles {
		t.Run(profile, func(t *testing.T) {
			f := newHTTPSuiteFor(t, profile)
			owner := f.id(`SELECT company_id FROM payroll_runs ORDER BY id LIMIT 1`)
			stranger, _, _ := f.company("B")
			everything := func(name string, company int64) *sweepClient {
				user := f.user(name, company)
				role := f.id(`INSERT INTO roles(name,description) VALUES($1,'suite') RETURNING id`, name+f.suffix)
				f.exec(`INSERT INTO role_permissions(role_id,permission_id) SELECT $1,id FROM permissions WHERE name<>'org.edit'`, role)
				f.exec(`INSERT INTO user_roles(user_id,role_id) VALUES($1,$2)`, user, role)
				f.exec(`INSERT INTO rbac_user_role_assignments(company_id,user_id,role_id) VALUES($1,$2,$3)`, company, user, role)
				return f.signIn(name)
			}
			insider, outsider := everything("insider", owner), everything("outsider", stranger)

			first := func(from string) int64 { return f.id(`SELECT id FROM ` + from + ` ORDER BY id LIMIT 1`) }
			ofOwner := fmt.Sprintf(" WHERE company_id=%d", owner)
			contract := f.id(`SELECT id FROM supplier_contracts WHERE company_id=$1 AND status='ACTIVE' ORDER BY id LIMIT 1`, owner)
			for _, path := range []string{
				fmt.Sprintf("/payroll/%d/bank.csv", first("payroll_runs"+ofOwner)),
				fmt.Sprintf("/documents/library/%d", first("documents"+ofOwner)),
				fmt.Sprintf("/procurement/contracts/%d", contract),
				fmt.Sprintf("/finance/banking/accounts/%d", first("bank_accounts"+ofOwner)),
			} {
				require.Equal(t, http.StatusOK, insider.do(http.MethodGet, path, nil, nil).Code, path)
				require.Equal(t, http.StatusNotFound, outsider.do(http.MethodGet, path, nil, nil).Code, path)
			}

			terminate := fmt.Sprintf("/procurement/contracts/%d/terminate", contract)
			require.Equal(t, http.StatusNotFound, outsider.do(http.MethodPost, terminate, url.Values{"reason": {"x"}}, nil).Code)
			require.Equal(t, "ACTIVE", f.text(`SELECT status FROM supplier_contracts WHERE id=$1`, contract))

			transaction := f.text(`SELECT t.id::text FROM bank_transactions t JOIN bank_accounts a ON a.id=t.bank_account_id WHERE a.company_id=$1 ORDER BY t.id LIMIT 1`, owner)
			f.exec(`UPDATE bank_transactions SET status='UNRECONCILED' WHERE id=$1::uuid`, transaction)
			reconcile := "/finance/banking/transactions/" + transaction + "/reconcile"
			require.Equal(t, http.StatusNotFound, outsider.do(http.MethodPost, reconcile, nil, nil).Code)
			require.Equal(t, "UNRECONCILED", f.text(`SELECT status::text FROM bank_transactions WHERE id=$1::uuid`, transaction))
			require.Equal(t, http.StatusSeeOther, insider.do(http.MethodPost, reconcile, nil, nil).Code)
			require.Equal(t, "RECONCILED", f.text(`SELECT status::text FROM bank_transactions WHERE id=$1::uuid`, transaction))

			// A form may not name them either.
			ledger := f.id(`INSERT INTO accounts(code,name,type,company_id) VALUES($1,'Suite','ASSET',$2) RETURNING id`, "Z"+f.suffix[8:], owner)
			form := url.Values{"name": {"x" + f.suffix}, "account_number": {f.suffix}, "currency": {"IDR"}, "gl_account_id": {fmt.Sprint(ledger)}}
			w := outsider.do(http.MethodPost, "/finance/banking/accounts", form, nil)
			require.Equal(t, http.StatusBadRequest, w.Code)
			require.Contains(t, w.Body.String(), "current company does not have")
			require.Zero(t, f.id(`SELECT COUNT(*) FROM bank_accounts WHERE gl_account_id=$1`, ledger))
			require.Equal(t, http.StatusSeeOther, insider.do(http.MethodPost, "/finance/banking/accounts", form, nil).Code)
			require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM bank_accounts WHERE gl_account_id=$1 AND company_id=$2`, ledger, owner))
			classification := f.id(`INSERT INTO document_classifications(company_id,code,name,created_by) SELECT $1,$2,$2,MIN(id) FROM users RETURNING id`, owner, "CL"+f.suffix)
			require.Contains(t, insider.do(http.MethodGet, "/documents/library/new", nil, nil).Body.String(), "CL"+f.suffix)
			page := outsider.do(http.MethodGet, "/documents/library/new", nil, nil)
			require.Equal(t, http.StatusOK, page.Code)
			require.NotContains(t, page.Body.String(), "CL"+f.suffix)
			require.Equal(t, http.StatusBadRequest, outsider.do(http.MethodPost, "/documents/library", url.Values{"title": {"x"}, "classification_id": {fmt.Sprint(classification)}}, nil).Code)

			// Periods are the exception: one exists once for everybody.
			if profile != "v0.10-core" {
				period := fmt.Sprint(f.id(`SELECT id FROM accounting_periods WHERE company_id=$1 ORDER BY id LIMIT 1`, owner))
				rule := url.Values{"name": {"rule " + f.suffix}, "comparison_type": {"ACTUAL_VS_ACTUAL"}, "base_period_id": {period}, "compare_period_id": {period}, "threshold_amount": {"1"}}
				wrong := url.Values{"name": {"wrong " + f.suffix}, "comparison_type": {"GUESS"}, "base_period_id": {period}}
				outsider.do(http.MethodPost, "/variance/rules", wrong, nil)
				require.Equal(t, http.StatusSeeOther, outsider.do(http.MethodPost, "/variance/rules", rule, nil).Code)
				require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM variance_rules WHERE company_id=$1 AND base_period_id=$2`, stranger, period))
			}
			if profile == "full" {
				before := f.id(`SELECT COUNT(*) FROM trips`)
				trip := url.Values{"vehicle_id": {fmt.Sprint(first("vehicles" + ofOwner))}, "driver_id": {fmt.Sprint(first("drivers" + ofOwner))}, "departure_time": {"2026-12-01T08:00"}}
				require.Equal(t, http.StatusBadRequest, outsider.do(http.MethodPost, "/logistics/trips/new", trip, nil).Code)
				require.Equal(t, before, f.id(`SELECT COUNT(*) FROM trips`))
			}
		})
	}
}
