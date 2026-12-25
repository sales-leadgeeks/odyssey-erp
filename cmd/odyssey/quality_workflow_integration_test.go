//go:build integration

package main

import (
	"fmt"
	"net/http"
	"net/url"
	"testing"

	"github.com/stretchr/testify/require"
)

// qualitySuite is a company with somebody who manages quality, somebody who only looks, and somebody of
// another company.
type qualitySuite struct {
	*httpSuite
	company, customer, manager int64
	c, viewer, stranger        *sweepClient
}

func newQualitySuite(t *testing.T) *qualitySuite {
	f := &qualitySuite{httpSuite: newHTTPSuiteFor(t, "full")}
	f.company, f.customer, _ = f.httpSuite.company("A")
	other, _, _ := f.httpSuite.company("B")
	all := []string{"qms.complaint.view", "qms.complaint.manage", "qms.audit.view", "qms.audit.manage", "qms.ncr.view", "qms.ncr.create", "qms.capa.view", "qms.capa.create",
		"qms.inspection.view", "qms.inspection.execute", "qms.specification.manage", "qms.supplier_quality.view", "qms.supplier_quality.manage"}
	f.manager = f.user("manager", f.company, all...)
	f.user("viewer", f.company, "qms.complaint.view", "qms.audit.view", "qms.inspection.view")
	f.user("stranger", other, all...)
	f.c, f.viewer, f.stranger = f.signIn("manager"), f.signIn("viewer"), f.signIn("stranger")
	return f
}

func (f *qualitySuite) tell(path string, form url.Values, want string) {
	f.t.Helper()
	_, said := f.c.tell(path, form)
	require.Contains(f.t, said, want)
}

func (f *qualitySuite) page(c *sweepClient, path string) string {
	f.t.Helper()
	w := c.do(http.MethodGet, path, nil, nil)
	require.Equal(f.t, http.StatusOK, w.Code, path)
	return w.Body.String()
}

// TestAComplaintIsHandled follows a complaint from the customer to its close.
func TestAComplaintIsHandled(t *testing.T) {
	f := newQualitySuite(t)
	form := url.Values{"customer_id": {fmt.Sprint(f.customer)}, "title": {"Kemasan sobek / basah"}, "description": {"Dua dari sepuluh"}, "severity": {"HIGH"}}
	require.Contains(t, f.page(f.c, "/qms/complaints/new"), fmt.Sprintf(`value="%d"`, f.customer))
	require.Equal(t, http.StatusForbidden, f.viewer.do(http.MethodPost, "/qms/complaints", form, nil).Code)
	require.Equal(t, http.StatusBadRequest, f.stranger.do(http.MethodPost, "/qms/complaints", form, nil).Code, "a customer of another company")
	outsider := f.id(`SELECT id FROM users WHERE email=$1`, f.email("stranger"))
	form.Set("assigned_to", fmt.Sprint(outsider))
	f.tell("/qms/complaints", form, "does not work in this company")
	form.Del("assigned_to")
	f.tell("/qms/complaints", form, "The complaint was recorded")
	id := f.id(`SELECT id FROM customer_complaints WHERE company_id=$1`, f.company)
	at := fmt.Sprintf("/qms/complaints/%d", id)
	require.Contains(t, f.page(f.viewer, at), "Kemasan sobek / basah")
	require.NotContains(t, f.page(f.viewer, at), at+"/status")
	require.Contains(t, f.page(f.c, "/qms/complaints?status=RECEIVED"), at)
	require.NotContains(t, f.page(f.c, "/qms/complaints?status=CLOSED"), at)
	require.Equal(t, http.StatusNotFound, f.stranger.do(http.MethodPost, at+"/status", url.Values{"status": {"TRIAGED"}}, nil).Code)

	step := func(status, response string) url.Values {
		return url.Values{"status": {status}, "response": {response}, "assigned_to": {fmt.Sprint(f.manager)}}
	}
	f.tell(at+"/status", step("CLOSED", ""), "not allowed from the current status")
	f.tell(at+"/status", url.Values{"status": {"INVESTIGATING"}, "assigned_to": {fmt.Sprint(outsider)}}, "does not work in this company")
	require.NotContains(t, f.page(f.c, at), f.email("stranger"))
	f.tell(at+"/status", step("INVESTIGATING", ""), "Saved")
	f.tell(at+"/escalate", url.Values{"kind": {"NCR"}}, "Made from this complaint")
	f.tell(at+"/escalate", url.Values{"kind": {"NCR"}}, "was made from this complaint already")
	f.tell(at+"/escalate", url.Values{"kind": {"CAPA"}}, "Made from this complaint")
	require.Equal(t, "CUSTOMER MAJOR", f.text(`SELECT source_type||' '||severity FROM ncrs WHERE company_id=$1 AND source_id=$2`, f.company, id))
	require.Contains(t, f.page(f.c, at), "/qms/capas/")
	f.tell(at+"/status", step("RESPONDED", " "), "Write what the customer was told")
	f.tell(at+"/status", step("RESPONDED", "Dikirim ulang"), "Saved")
	f.tell(at+"/status", step("CLOSED", ""), "Saved")
	require.Equal(t, "Dikirim ulang true", f.text(`SELECT response_evidence||' '||(closed_at IS NOT NULL)::text FROM customer_complaints WHERE id=$1 AND assigned_to=$2`, id, f.manager))
	f.tell(at+"/escalate", url.Values{"kind": {"NCR"}}, "not allowed from the current status")
	require.EqualValues(t, 3, f.id(`SELECT COUNT(*) FROM audit_logs WHERE entity='qms_complaint' AND action='status' AND entity_id=$1 AND actor_id=$2`, fmt.Sprint(id), f.manager))
}

// TestAnAuditIsCarriedOut: findings show on the page, and the audit is closed once they are.
func TestAnAuditIsCarriedOut(t *testing.T) {
	f := newQualitySuite(t)
	f.tell("/qms/audits", url.Values{"title": {"Gudang"}, "audit_type": {"INTERNAL"}, "planned_start": {"2026-02-31"}}, "Enter a proper date")
	require.Zero(t, f.id(`SELECT COUNT(*) FROM audits WHERE company_id=$1`, f.company))
	f.tell("/qms/audits", url.Values{"title": {"Gudang"}, "audit_type": {"INTERNAL"}, "planned_start": {"2026-02-10"}, "planned_end": {"2026-02-12"}}, "created")
	require.Equal(t, "2026-02-10 2026-02-12", f.text(`SELECT planned_start::text||' '||planned_end::text FROM audits WHERE company_id=$1`, f.company))
	id := f.id(`SELECT id FROM audits WHERE company_id=$1`, f.company)
	at := fmt.Sprintf("/qms/audits/%d", id)
	asset := f.id(`INSERT INTO assets(company_id,code,name,asset_type,criticality,status) VALUES($1,'TMB','Timbangan','TOOL','HIGH','ACTIVE') RETURNING id`, f.company)
	f.tell(at+"/findings", url.Values{"category": {"MAJOR"}, "risk_level": {"HIGH"}, "description": {"Suhu tidak dicatat"}, "clause": {"8.5"}}, "Finding added")
	finding := f.id(`SELECT id FROM audit_findings WHERE audit_id=$1`, id)
	html := f.page(f.c, at)
	require.Contains(t, html, "Suhu tidak dicatat")
	require.Contains(t, html, "TMB · Timbangan")
	require.NotContains(t, f.page(f.viewer, at), at+"/status")
	require.Equal(t, http.StatusForbidden, f.viewer.do(http.MethodPost, at+"/status", url.Values{"status": {"IN_PROGRESS"}}, nil).Code)
	require.Equal(t, http.StatusNotFound, f.stranger.do(http.MethodPost, at+"/status", url.Values{"status": {"IN_PROGRESS"}}, nil).Code)
	f.tell(fmt.Sprintf("%s/findings/%d/calibration", at, finding), url.Values{"asset_id": {fmt.Sprint(asset)}}, "Calibration requested")
	f.tell(at+"/status", url.Values{"status": {"CLOSED"}}, "not allowed from the current status")
	for _, status := range []string{"IN_PROGRESS", "COMPLETED", "REPORTED"} {
		f.tell(at+"/status", url.Values{"status": {status}}, "Saved")
	}
	f.tell(at+"/status", url.Values{"status": {"CLOSED"}}, "1 findings are still open")
	closing := fmt.Sprintf("%s/findings/%d/close", at, finding)
	require.Equal(t, http.StatusNotFound, f.stranger.do(http.MethodPost, closing, url.Values{"response": {"x"}}, nil).Code)
	f.tell(closing, url.Values{"response": {""}}, "Write what was done")
	f.tell(closing, url.Values{"response": {"Termometer dipasang"}}, "The finding was closed")
	f.tell(at+"/status", url.Values{"status": {"CLOSED"}}, "Saved")
	require.Equal(t, "CLOSED true true", f.text(`SELECT status||' '||(actual_start IS NOT NULL)::text||' '||(report_date IS NOT NULL)::text FROM audits WHERE id=$1`, id))
}

// TestMeasurementsAreRecordedOnThePage: control charts, test equipment and samples of the laboratory.
func TestMeasurementsAreRecordedOnThePage(t *testing.T) {
	f := newQualitySuite(t)
	const page = "/qms/measurements"
	chart := url.Values{"name": {"Poros"}, "characteristic": {"Diameter"}, "ucl": {"10.5"}, "uwl": {"10.3"}, "target": {"10"}, "lwl": {"9.7"}, "lcl": {"9.5"}}
	require.Equal(t, http.StatusForbidden, f.viewer.do(http.MethodPost, page+"/charts", chart, nil).Code)
	f.tell(page+"/charts", url.Values{"name": {"x"}, "characteristic": {"x"}, "ucl": {"1"}, "uwl": {"2"}, "target": {"1"}, "lwl": {"1"}, "lcl": {"0"}}, "Limits must satisfy")
	f.tell(page+"/charts", chart, "The chart was created")
	id := f.id(`SELECT id FROM qms_spc_charts WHERE company_id=$1`, f.company)
	values := fmt.Sprintf("%s/charts/%d/values", page, id)
	f.tell(values, url.Values{"value": {"NaN"}}, "Enter a plain number")
	f.tell(values, url.Values{"value": {"10.1"}}, "The value was recorded")
	f.tell(values, url.Values{"value": {"10.9"}}, "The value was recorded")
	html := f.page(f.viewer, page)
	require.Contains(t, html, `class="control-chart__outlier"`)
	require.Contains(t, html, `points="150,`)
	require.NotContains(t, html, values)
	require.Contains(t, f.page(f.c, "/qms/dashboard"), "Poros · Diameter")
	require.Equal(t, http.StatusNotFound, f.stranger.do(http.MethodPost, values, url.Values{"value": {"1"}}, nil).Code)
	require.NotContains(t, f.page(f.stranger, page), "Poros")

	f.tell(page+"/equipment", url.Values{"name": {"ICT 3"}}, "The test equipment was registered")
	machine := f.id(`SELECT id FROM qms_ate_integrations WHERE company_id=$1`, f.company)
	require.Equal(t, http.StatusCreated, f.c.sendJSON(http.MethodPost, "/qms/ate/results", fmt.Sprintf(`{"EquipmentID":%d,"ProductSerial":"S-1","TestSequence":"T1","Pass":false,"RawData":"{}"}`, machine)).Code)
	require.Contains(t, f.page(f.c, page), "S-1 · FAIL")

	f.tell(page+"/samples", url.Values{"number": {"L-9"}, "source": {"WIP"}, "priority": {"URGENT"}}, "The sample was logged")
	sample := fmt.Sprintf("%s/samples/%d", page, f.id(`SELECT id FROM qms_lab_samples WHERE company_id=$1`, f.company))
	f.tell(sample+"/finish", nil, "changed by someone else")
	f.tell(sample+"/tests", url.Values{"name": {"pH"}, "result": {""}, "passed": {"true"}}, "Enter the name of the test and its result")
	f.tell(sample+"/tests", url.Values{"name": {"pH"}, "result": {"4.1"}, "passed": {"false"}}, "The result was recorded")
	f.tell(sample+"/finish", nil, "The tests are complete")
	require.Contains(t, f.page(f.c, page), "pH: 4.1")
	require.Equal(t, http.StatusNotFound, f.stranger.do(http.MethodPost, sample+"/tests", url.Values{"name": {"pH"}, "result": {"1"}}, nil).Code)
}

// TestQualityDatesAreKept: the forms ask for the dates, and a wrong one is not left out without a word.
func TestQualityDatesAreKept(t *testing.T) {
	f := newQualitySuite(t)
	for path, field := range map[string]string{"/qms/ncrs/new": "target_closure_date", "/qms/capas/new": "target_date", "/qms/supplier-quality/new": "expiry_date"} {
		require.Contains(t, f.page(f.c, path), `name="`+field+`"`, path)
	}
	ncr := url.Values{"title": {"x"}, "description": {"x"}, "source_type": {"INTERNAL"}, "category": {"MATERIAL"}, "severity": {"MINOR"}, "target_closure_date": {"31/12/2026"}}
	f.tell("/qms/ncrs", ncr, "Enter a proper date")
	ncr.Set("target_closure_date", "2026-12-31")
	f.tell("/qms/ncrs", ncr, "created")
	require.Equal(t, "2026-12-31", f.text(`SELECT target_closure_date::text FROM ncrs WHERE company_id=$1`, f.company))
	f.tell("/qms/capas", url.Values{"title": {"x"}, "description": {"x"}, "source_type": {"INTERNAL"}, "priority": {"LOW"}, "target_date": {"2026-11-30"}}, "created")
	require.Equal(t, "2026-11-30", f.text(`SELECT target_date::text FROM capas WHERE company_id=$1`, f.company))
	supplier := f.id(`INSERT INTO suppliers(code,name,company_id) VALUES($1,'x',$2) RETURNING id`, "Q"+f.suffix, f.company)
	f.tell("/qms/supplier-quality", url.Values{"supplier_id": {fmt.Sprint(supplier)}, "status": {"APPROVED"}, "risk_level": {"LOW"}, "quality_rating": {"90"}, "approved_date": {"2026-01-02"}, "expiry_date": {"2027-01-02"}}, "created")
	require.Equal(t, "2026-01-02 2027-01-02", f.text(`SELECT approved_date::text||' '||expiry_date::text FROM supplier_quality WHERE company_id=$1`, f.company))
}
