//go:build integration

package e2e

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/cmms"
	"github.com/odyssey-erp/odyssey-erp/internal/qms"
)

// requireOwnRows checks a list call made with no filter: it returns the
// expected own row, and every row it returns belongs to the company.
func requireOwnRows(t *testing.T, name string, companyID, wantID int64, ids, companies []int64) {
	t.Helper()
	require.Contains(t, ids, wantID, "%s with no filter is missing the company's row", name)
	for i, c := range companies {
		require.Equal(t, companyID, c, "%s returned row %d of company %d", name, ids[i], c)
	}
}

// TestQMAQMSListsWithoutFilter: every QMS list with no filter set returns the
// company's rows and never another company's. Before the nullable
// parameters, "no filter" was sent as ” or 0 and matched nothing.
func TestQMAQMSListsWithoutFilter(t *testing.T) {
	p, f := newRC11Fixture(t)
	h := newQMAQMSHarness(t, p, f)
	ctx := context.Background()

	ncr := h.createNCR(h.uniq("QMA list NCR"))
	capa := h.createCAPA(h.uniq("QMA list CAPA"))
	audit := h.createAudit(h.uniq("QMA list audit"))
	sq := h.createSupplierQuality()
	insp := h.createInspection()
	complaint := h.createComplaint()
	h.foreignNCR()
	h.foreignCAPA()
	h.foreignAudit()
	h.foreignSupplierQuality()
	h.foreignInspection()
	h.foreignComplaint()

	ncrs, err := h.svc.ListNCRs(ctx, qms.ListNCRsFilter{CompanyID: f.CompanyID})
	require.NoError(t, err)
	var ids, cos []int64
	for _, x := range ncrs {
		ids, cos = append(ids, x.ID), append(cos, x.CompanyID)
	}
	requireOwnRows(t, "ListNCRs", f.CompanyID, ncr, ids, cos)
	// A set filter still filters.
	closed := qms.NCRStatusClosed
	filtered, err := h.svc.ListNCRs(ctx, qms.ListNCRsFilter{CompanyID: f.CompanyID, Status: &closed})
	require.NoError(t, err)
	for _, x := range filtered {
		require.NotEqual(t, ncr, x.ID, "an OPEN NCR passed the CLOSED filter")
	}
	sev, err := h.svc.ListNCRs(ctx, qms.ListNCRsFilter{CompanyID: f.CompanyID, Severity: "MAJOR", Category: "MATERIAL", SourceType: "INTERNAL"})
	require.NoError(t, err)
	require.NotEmpty(t, sev, "matching filters return the NCR")

	capas, err := h.svc.ListCAPAs(ctx, qms.ListCAPAsFilter{CompanyID: f.CompanyID})
	require.NoError(t, err)
	ids, cos = nil, nil
	for _, x := range capas {
		ids, cos = append(ids, x.ID), append(cos, x.CompanyID)
	}
	requireOwnRows(t, "ListCAPAs", f.CompanyID, capa, ids, cos)

	audits, err := h.svc.ListAudits(ctx, f.CompanyID, nil, "", 0, 50, 0)
	require.NoError(t, err)
	ids, cos = nil, nil
	for _, x := range audits {
		ids, cos = append(ids, x.ID), append(cos, x.CompanyID)
	}
	requireOwnRows(t, "ListAudits", f.CompanyID, audit, ids, cos)

	sqs, err := h.svc.ListSupplierQuality(ctx, f.CompanyID, nil, 50, 0)
	require.NoError(t, err)
	ids, cos = nil, nil
	for _, x := range sqs {
		ids, cos = append(ids, x.ID), append(cos, x.CompanyID)
	}
	requireOwnRows(t, "ListSupplierQuality", f.CompanyID, sq, ids, cos)

	insps, err := h.svc.ListInspections(ctx, f.CompanyID, "", "", 50, 0)
	require.NoError(t, err)
	ids, cos = nil, nil
	for _, x := range insps {
		ids, cos = append(ids, x.ID), append(cos, x.CompanyID)
	}
	requireOwnRows(t, "ListInspections", f.CompanyID, insp, ids, cos)

	complaints, err := h.svc.ListComplaints(ctx, f.CompanyID, "", "", nil, 50, 0)
	require.NoError(t, err)
	ids, cos = nil, nil
	for _, x := range complaints {
		ids, cos = append(ids, x.ID), append(cos, x.CompanyID)
	}
	requireOwnRows(t, "ListComplaints", f.CompanyID, complaint, ids, cos)

	// The list pages render the rows (each links to its detail page).
	for path, id := range map[string]int64{
		"/qms/ncrs":             ncr,
		"/qms/capas":            capa,
		"/qms/audits":           audit,
		"/qms/supplier-quality": sq,
		"/qms/inspections":      insp,
		"/qms/complaints":       complaint,
	} {
		res := h.get(path)
		require.Equal(t, http.StatusOK, res.status, path)
		require.Contains(t, string(res.body), fmt.Sprintf(`href="%s/%d"`, path, id), "%s does not list the company's row", path)
		require.NotContains(t, string(res.body), "QMA foreign", "%s lists another company's row", path)
	}
}

// TestQMACMMSListsWithoutFilter: ListAssets and ListWorkOrders with no filter
// return the company's rows and never another company's, so the PM schedule
// page (built from ListAssets) lists the company's schedules and the
// schedule form offers its assets.
func TestQMACMMSListsWithoutFilter(t *testing.T) {
	p, f := newRC11Fixture(t)
	h := newRC11CMMSHarness(t, p, f)
	ctx := context.Background()

	foreignCompanyID, foreignAssetID := h.foreignCompany()
	woTitle := "QMA list WO " + f.Suffix
	wo := h.createWorkOrder(woTitle)
	foreignWO := h.foreignWorkOrder("DRAFT")
	schedName := "QMA list PM " + f.Suffix
	_, err := p.Exec(ctx, `INSERT INTO pm_schedules(company_id,asset_id,name,frequency_type,frequency_value,next_due_date,active)
		VALUES($1,$2,$3,'DAILY',1,$4::date + 30,true)`, f.CompanyID, f.AssetID, schedName, time.Now().UTC().Format("2006-01-02"))
	require.NoError(t, err)
	_, err = p.Exec(ctx, `INSERT INTO pm_schedules(company_id,asset_id,name,frequency_type,frequency_value,active)
		VALUES($1,$2,'QMA list foreign PM','DAILY',1,true)`, foreignCompanyID, foreignAssetID)
	require.NoError(t, err)

	assets, err := h.svc.ListAssets(ctx, cmms.ListAssetsFilter{CompanyID: f.CompanyID})
	require.NoError(t, err)
	var ids, cos []int64
	for _, a := range assets {
		ids, cos = append(ids, a.ID), append(cos, a.CompanyID)
	}
	requireOwnRows(t, "ListAssets", f.CompanyID, f.AssetID, ids, cos)
	require.NotContains(t, ids, foreignAssetID)

	wos, err := h.svc.ListWorkOrders(ctx, cmms.ListWorkOrdersFilter{CompanyID: f.CompanyID})
	require.NoError(t, err)
	ids, cos = nil, nil
	for _, w := range wos {
		ids, cos = append(ids, w.ID), append(cos, w.CompanyID)
	}
	requireOwnRows(t, "ListWorkOrders", f.CompanyID, wo, ids, cos)
	require.NotContains(t, ids, foreignWO)
	// A set filter still filters.
	assetID := f.AssetID
	byAsset, err := h.svc.ListWorkOrders(ctx, cmms.ListWorkOrdersFilter{CompanyID: f.CompanyID, AssetID: &assetID})
	require.NoError(t, err)
	for _, w := range byAsset {
		require.NotNil(t, w.AssetID)
		require.Equal(t, f.AssetID, *w.AssetID)
	}

	for path, id := range map[string]int64{"/cmms/assets": f.AssetID, "/cmms/work-orders": wo} {
		res := h.get(path)
		require.Equal(t, http.StatusOK, res.status, path)
		require.Contains(t, string(res.body), fmt.Sprintf(`href="%s/%d"`, path, id), "%s does not list the company's row", path)
	}

	page := h.get("/cmms/pm-schedules")
	require.Equal(t, http.StatusOK, page.status)
	require.Contains(t, string(page.body), schedName, "the PM schedule page does not list the company's schedule")
	require.NotContains(t, string(page.body), "QMA list foreign PM")

	form := h.get("/cmms/pm-schedules/new")
	require.Equal(t, http.StatusOK, form.status)
	require.Contains(t, string(form.body), fmt.Sprintf(`value="%d"`, f.AssetID), "the schedule form offers no asset")
	require.NotContains(t, string(form.body), fmt.Sprintf(`value="%d"`, foreignAssetID))
}
