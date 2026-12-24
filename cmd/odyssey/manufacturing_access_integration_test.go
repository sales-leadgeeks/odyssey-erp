//go:build integration

package main

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestQualityDecidesAboutHoldsAndSignatures: whoever runs production cannot
// release what quality has stopped, nor sign a controlled record, whichever
// address they use.
func TestQualityDecidesAboutHoldsAndSignatures(t *testing.T) {
	f := newHTTPSuiteFor(t, "full")
	company, _, _ := f.company("A")
	other, _, _ := f.company("B")
	planner := f.user("planner", company, "mrp.manage")
	quality := f.user("quality", company, "mrp.manage", "qms.hold.manage", "mrp.quality.approve")
	f.user("other", other, "mrp.manage", "qms.hold.manage")
	product := f.product(company, "P")
	bom := f.id(`INSERT INTO mrp_boms(company_id,product_id,version,effective_from,active,created_by) VALUES($1,$2,'1','2026-01-01',TRUE,$3) RETURNING id`, company, product, planner)
	hold := func(module string, reference int64) int64 {
		return f.id(`INSERT INTO qms_holds(company_id,reference_module,reference_id,product_id,reason,created_by) VALUES($1,$2,$3,$4,'dirt',$5) RETURNING id`, company, module, reference, product, quality)
	}
	work, goods := hold("WORK_ORDER", 77), hold("PRODUCT", product)
	release := func(c *sweepClient, id int64) int {
		return c.sendJSON(http.MethodPost, fmt.Sprintf("/mrp/quality-holds/%d/release", id), "").Code
	}
	asked := func() int64 {
		return f.id(`SELECT COUNT(*) FROM outbox_events WHERE event_type='mrp.quality_hold.release_requested' AND company_id=$1 AND aggregate_id=77`, company)
	}
	production, approver := f.signIn("planner"), f.signIn("quality")
	require.Equal(t, http.StatusForbidden, release(production, work))
	require.Contains(t, []int{http.StatusForbidden, http.StatusNotFound}, release(f.signIn("other"), work))
	require.Equal(t, http.StatusNotFound, release(approver, goods), "goods on hold are released under /qms")
	require.EqualValues(t, 0, asked())
	require.Equal(t, http.StatusAccepted, release(approver, work))
	require.EqualValues(t, 1, asked())

	f.exec(`INSERT INTO mrp_controlled_record_policies(company_id,record_type,requires_signature,retention_days,active,approver_roles,reauthentication_required) VALUES($1,'BOM',TRUE,30,TRUE,ARRAY[$2],TRUE)
		ON CONFLICT (company_id,record_type) DO UPDATE SET active=TRUE,requires_signature=TRUE,reauthentication_required=TRUE,approver_roles=EXCLUDED.approver_roles`, company, "quality-"+f.suffix)
	sign := func(c *sweepClient, meaning string) int {
		return c.sendJSON(http.MethodPost, "/mrp/compliance/signatures", fmt.Sprintf(`{"record_type":"BOM","record_id":%d,"meaning":%q,"reason":"checked","reauth_token":%q}`, bom, meaning, suitePassword)).Code
	}
	require.Equal(t, http.StatusForbidden, sign(production, "Approve"))
	require.Equal(t, http.StatusBadRequest, sign(approver, "I was here"))
	require.EqualValues(t, 0, f.id(`SELECT COUNT(*) FROM mrp_electronic_signatures WHERE company_id=$1`, company))
	require.Equal(t, http.StatusCreated, sign(approver, "Approve"))
	require.Equal(t, "Approve: checked", f.text(`SELECT meaning FROM mrp_electronic_signatures WHERE company_id=$1 AND record_id=$2`, company, bom))
}
