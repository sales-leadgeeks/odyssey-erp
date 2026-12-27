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

// TestASupplierIsAudited: an audit of a supplier is an audit like the others, with whom it is about and a score.
func TestASupplierIsAudited(t *testing.T) {
	f := newQualitySuite(t)
	supplier := func(name string, company int64) int64 {
		return f.id(`INSERT INTO suppliers(code,name,company_id) VALUES($1,$2,$3) RETURNING id`, name[:1]+f.suffix, name, company)
	}
	other := f.id(`SELECT company_id FROM rbac_user_role_assignments WHERE user_id=(SELECT id FROM users WHERE email=$1)`, f.email("stranger"))
	ours, second, theirs := supplier("Kawat / Jaya", f.company), supplier("Baut", f.company), supplier("Asing", other)
	html := f.page(f.c, "/qms/audits/new?type=SUPPLIER")
	require.Contains(t, html, `value="SUPPLIER" data-bilingual selected`)
	require.Contains(t, html, "Kawat / Jaya")
	require.NotContains(t, html, "Asing")
	require.Equal(t, http.StatusForbidden, f.viewer.do(http.MethodGet, "/qms/audits/new", nil, nil).Code)
	require.NotContains(t, f.page(f.viewer, "/qms/audits"), "/qms/audits/new")

	form := func(kind string, id int64) url.Values {
		return url.Values{"title": {"Audit tahunan"}, "audit_type": {kind}, "supplier_id": {fmt.Sprint(id)}, "standard": {"ISO9001"}, "planned_start": {"2026-02-10"}}
	}
	require.Equal(t, http.StatusForbidden, f.viewer.do(http.MethodPost, "/qms/audits", form("SUPPLIER", ours), nil).Code)
	code, said := f.c.tell("/qms/audits", form("SUPPLIER", 0))
	require.Equal(t, http.StatusBadRequest, code)
	require.Contains(t, said, "names the supplier")
	require.Contains(t, said, `value="Audit tahunan"`, "what was typed stays")
	f.tell("/qms/audits", form("INTERNAL", ours), "others do not")
	require.GreaterOrEqual(t, f.c.do(http.MethodPost, "/qms/audits", form("SUPPLIER", theirs), nil).Code, 400)
	require.Zero(t, f.id(`SELECT COUNT(*) FROM audits WHERE company_id=$1`, f.company))
	f.tell("/qms/audits", form("SUPPLIER", ours), "created")
	f.tell("/qms/audits", form("SUPPLIER", second), "created")
	id := f.id(`SELECT id FROM audits WHERE company_id=$1 AND supplier_id=$2`, f.company, ours)
	at := fmt.Sprintf("/qms/audits/%d", id)
	require.Contains(t, f.page(f.viewer, at), "Kawat / Jaya")

	// The lists show what was asked for, and everything when nothing was.
	list := func(query string, want bool) {
		t.Helper()
		if html := f.page(f.c, "/qms/audits?"+query); want {
			require.Contains(t, html, at+`"`)
		} else {
			require.NotContains(t, html, at+`"`)
		}
	}
	list("", true)
	list("status=&type=&supplier_id=", true)
	list(fmt.Sprintf("type=SUPPLIER&status=PLANNED&supplier_id=%d", ours), true)
	list(fmt.Sprintf("supplier_id=%d", second), false)
	list("type=INTERNAL", false)
	list("status=CLOSED", false)

	step := func(status, score string) url.Values {
		return url.Values{"status": {status}, "score": {score}, "report_number": {"LAP-7"}}
	}
	f.tell(at+"/status", step("IN_PROGRESS", "50"), "Saved")
	f.tell(at+"/status", step("COMPLETED", ""), "Saved")
	require.Equal(t, "", f.text(`SELECT COALESCE(score::text,'')||COALESCE(report_number,'') FROM audits WHERE id=$1`, id), "a report counts when it is made")
	require.Contains(t, f.page(f.c, at), `name="score"`)
	for _, wrong := range []string{"101", "-1", "82.555", "delapan"} {
		_, said := f.c.tell(at+"/status", step("REPORTED", wrong))
		require.NotContains(t, said, "Saved", wrong)
	}
	f.tell(at+"/status", step("REPORTED", "82.5"), "Saved")
	require.Equal(t, "REPORTED 82.50 LAP-7", f.text(`SELECT CONCAT_WS(' ',status,score,report_number) FROM audits WHERE id=$1`, id))
	require.Contains(t, f.page(f.viewer, at), "82.5")
	require.Contains(t, f.page(f.viewer, "/qms/audits"), "82.5")
}

// TestAnObjectiveIsMeasured: who manages objectives writes them, their owner measures as well, and what was measured last says
// whether the target is met.
func TestAnObjectiveIsMeasured(t *testing.T) {
	f := newQualitySuite(t)
	owner := f.user("owner", f.company, "qms.audit.view")
	measures := f.signIn("owner")
	form := url.Values{"name": {"Cacat / komponen"}, "kind": {"DPPM"}, "good": {"below"}, "target": {"200"}, "unit": {"PPM"}, "frequency": {"MONTHLY"}, "status": {"ACTIVE"}, "owner_id": {fmt.Sprint(owner)}, "starts_on": {"2026-01-01"}}
	with := func(field, value string) url.Values {
		changed := url.Values{}
		for name, values := range form {
			changed[name] = values
		}
		changed.Set(field, value)
		return changed
	}
	require.Contains(t, f.page(f.c, "/qms/objectives"), "/qms/objectives/new")
	require.NotContains(t, f.page(f.viewer, "/qms/objectives"), "/qms/objectives/new")
	for _, path := range []string{"/qms/objectives", "/qms/objectives/1/edit"} {
		require.Contains(t, []int{http.StatusForbidden, http.StatusNotFound}, f.viewer.do(http.MethodPost, path, form, nil).Code, path)
	}
	outsider := f.id(`SELECT id FROM users WHERE email=$1`, f.email("stranger"))
	for _, wrong := range []struct{ field, value, says string }{{"name", "", "a name"}, {"target", "banyak", "number"}, {"target", "1.1234567", "six after"}, {"kind", "X", "Choose the kind"}, {"ends_on", "2025-12-31", "does not end before"},
		{"starts_on", "2026-02-31", "Enter a proper date"}, {"owner_id", fmt.Sprint(outsider), "does not work in this company"}} {
		code, said := f.c.tell("/qms/objectives", with(wrong.field, wrong.value))
		require.Equal(t, http.StatusBadRequest, code, wrong)
		require.Contains(t, said, wrong.says)
		require.Contains(t, said, `value="PPM"`, "what was typed stays")
	}
	require.Zero(t, f.id(`SELECT COUNT(*) FROM quality_objectives WHERE company_id=$1`, f.company))

	// The button pressed twice.
	twice, codes := with("once", "4f1c1c1e-5f43-4a5c-8f0a-1f4f0b1f2a10"), make(chan int, 2)
	for range 2 {
		go func() { codes <- f.c.do(http.MethodPost, "/qms/objectives", twice, nil).Code }()
	}
	require.Subset(t, []int{http.StatusSeeOther, http.StatusBadRequest, http.StatusConflict}, []int{<-codes, <-codes})
	require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM quality_objectives WHERE company_id=$1`, f.company))
	id := f.id(`SELECT id FROM quality_objectives WHERE company_id=$1`, f.company)
	at := fmt.Sprintf("/qms/objectives/%d", id)
	for _, c := range []struct{ method, path string }{{http.MethodGet, at}, {http.MethodGet, at + "/edit"}, {http.MethodPost, at + "/edit"}, {http.MethodPost, at + "/measurements"}} {
		require.Equal(t, http.StatusNotFound, f.stranger.do(c.method, c.path, form, nil).Code, c.path)
	}
	require.NotContains(t, f.page(f.stranger, "/qms/objectives"), "komponen")
	require.Contains(t, f.page(f.c, at), "Not measured yet")

	// The owner records, and somebody who only looks does not.
	measured := func(value, day string) url.Values {
		return url.Values{"value": {value}, "measured_on": {day}, "notes": {"Hitung"}}
	}
	require.Contains(t, f.page(measures, at), at+"/measurements")
	require.NotContains(t, f.page(f.viewer, at), at+"/measurements")
	require.Equal(t, http.StatusForbidden, f.viewer.do(http.MethodPost, at+"/measurements", measured("150", "2026-03-31"), nil).Code)
	for _, wrong := range [][3]string{{"150", "2999-01-01", "today at the latest"}, {"150", "2025-12-31", "before this objective starts"}, {"seratus", "2026-03-31", "number"}, {"150", "", "Enter when it was measured"}} {
		code, said := measures.tell(at+"/measurements", measured(wrong[0], wrong[1]))
		require.Equal(t, http.StatusBadRequest, code, wrong)
		require.Contains(t, said, wrong[2])
	}
	latest := func(want string, met bool) {
		t.Helper()
		html := f.page(f.viewer, "/qms/objectives")
		require.Contains(t, html, want+" PPM")
		require.Equal(t, met, !strings.Contains(html, "Not met"))
	}
	for _, step := range []struct {
		value, day, shows string
		met               bool
	}{{"280", "2026-03-31", "280", false}, {"145.5", "2026-04-30", "145.5", true}, {"300", "2026-02-28", "145.5", true}, {"200", "2026-04-30", "200", true}, {"200.1", "2026-04-30", "200.1", false}} {
		_, said := measures.tell(at+"/measurements", measured(step.value, step.day))
		require.Contains(t, said, "The measurement was recorded")
		latest(step.shows, step.met)
	}
	// The same number is good for something that should be high. What is not followed any more is not measured.
	f.tell(at+"/edit", with("good", "above"), "The objective was saved")
	latest("200.1", true)
	f.tell(at+"/edit", with("status", "INACTIVE"), "The objective was saved")
	require.NotContains(t, f.page(f.c, at), at+"/measurements")
	f.tell(at+"/measurements", measured("1", "2026-05-31"), "not followed any more")
	require.Contains(t, f.page(f.c, "/qms/objectives?status="), at)
	require.Contains(t, f.page(f.c, "/qms/objectives?status=INACTIVE"), at)
	require.NotContains(t, f.page(f.c, "/qms/objectives?status=ACTIVE"), at)
	require.Equal(t, "create 1, measure 5, update 2", f.text(`SELECT STRING_AGG(action||' '||n,', ' ORDER BY action) FROM (SELECT action,COUNT(*) n FROM audit_logs WHERE entity='qms_quality_objective' AND entity_id=$1 GROUP BY 1) x`, fmt.Sprint(id)))
}
