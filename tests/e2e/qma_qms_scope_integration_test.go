//go:build integration

package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/qms"
)

// TestQMAQMSScopeByIdRoutes opens every QMS by-id route with a row of the
// active company (found) and a row of another company (404, nothing written),
// and creates supplier-quality records for a supplier of another company
// (refused) and of our own company (created).
func TestQMAQMSScopeByIdRoutes(t *testing.T) {
	p, f := newRC11Fixture(t)
	h := newQMAQMSHarness(t, p, f)

	// requireForeign404 asserts a 404 whose body leaks none of the markers.
	requireForeign404 := func(res rc11Result, what string, markers ...string) {
		t.Helper()
		require.Equal(t, http.StatusNotFound, res.status, what)
		for _, m := range markers {
			require.NotContains(t, string(res.body), m, what)
		}
	}

	// NCRs: GET, POST status, POST disposition.
	ownNCR := h.createNCR("QMA scope NCR " + f.Suffix)
	ownNCRPath := fmt.Sprintf("/qms/ncrs/%d", ownNCR)
	require.Equal(t, http.StatusOK, h.get(ownNCRPath).status, "own NCR")
	h.requireFlash(h.postForm(ownNCRPath+"/status", url.Values{"status": {"UNDER_REVIEW"}}), "success")
	require.Equal(t, "UNDER_REVIEW", h.str(`SELECT status FROM ncrs WHERE id=$1`, ownNCR))
	// The approver must not be the NCR's detector/creator (S13).
	approver := h.as(h.otherUser(h.ncrActor[ownNCR]))
	h.requireFlash(approver.postForm(ownNCRPath+"/disposition", url.Values{"disposition_type": {"REWORK"}, "description": {"qma"}}), "success")
	require.Equal(t, 1, h.count(`SELECT COUNT(*) FROM ncr_dispositions WHERE ncr_id=$1`, ownNCR))

	foreignNCR := h.foreignNCR()
	foreignNCRPath := fmt.Sprintf("/qms/ncrs/%d", foreignNCR)
	foreignNCRNumber := h.str(`SELECT number FROM ncrs WHERE id=$1`, foreignNCR)
	requireForeign404(h.get(foreignNCRPath), "foreign NCR", foreignNCRNumber, "QMA foreign NCR")
	requireForeign404(h.postForm(foreignNCRPath+"/status", url.Values{"status": {"CLOSED"}}), "foreign NCR status")
	require.Equal(t, "OPEN", h.str(`SELECT status FROM ncrs WHERE id=$1`, foreignNCR))
	requireForeign404(h.postForm(foreignNCRPath+"/disposition", url.Values{"disposition_type": {"SCRAP"}}), "foreign NCR disposition")
	require.Zero(t, h.count(`SELECT COUNT(*) FROM ncr_dispositions WHERE ncr_id=$1`, foreignNCR))

	// CAPAs: GET, POST status.
	ownCAPA := h.createCAPA("QMA scope CAPA " + f.Suffix)
	ownCAPAPath := fmt.Sprintf("/qms/capas/%d", ownCAPA)
	require.Equal(t, http.StatusOK, h.get(ownCAPAPath).status, "own CAPA")
	h.requireFlash(h.postForm(ownCAPAPath+"/status", url.Values{"status": {"IN_PROGRESS"}}), "success")
	require.Equal(t, "IN_PROGRESS", h.str(`SELECT status FROM capas WHERE id=$1`, ownCAPA))

	foreignCAPA := h.foreignCAPA()
	foreignCAPAPath := fmt.Sprintf("/qms/capas/%d", foreignCAPA)
	foreignCAPANumber := h.str(`SELECT number FROM capas WHERE id=$1`, foreignCAPA)
	requireForeign404(h.get(foreignCAPAPath), "foreign CAPA", foreignCAPANumber, "QMA foreign CAPA")
	requireForeign404(h.postForm(foreignCAPAPath+"/status", url.Values{"status": {"CLOSED"}}), "foreign CAPA status")
	require.Equal(t, "OPEN", h.str(`SELECT status FROM capas WHERE id=$1`, foreignCAPA))

	// Audits: GET, POST findings, POST calibration.
	ownAudit := h.createAudit("QMA scope audit " + f.Suffix)
	ownAuditPath := fmt.Sprintf("/qms/audits/%d", ownAudit)
	require.Equal(t, http.StatusOK, h.get(ownAuditPath).status, "own audit")
	h.requireFlash(h.postForm(ownAuditPath+"/findings", url.Values{
		"category": {"MINOR"}, "description": {"QMA own finding " + f.Suffix}, "risk_level": {"LOW"},
	}), "success")
	ownFinding := h.id(`SELECT id FROM audit_findings WHERE audit_id=$1`, ownAudit)
	calibrations := func(findingID int64) int {
		return h.count(`SELECT COUNT(*) FROM outbox_events WHERE event_type='qms.calibration.required' AND aggregate_id=$1`, findingID)
	}
	h.requireFlash(h.postForm(fmt.Sprintf("%s/findings/%d/calibration", ownAuditPath, ownFinding), url.Values{
		"asset_id": {strconv.FormatInt(f.AssetID, 10)},
	}), "success")
	require.Equal(t, 1, calibrations(ownFinding))

	foreignAudit := h.foreignAudit()
	foreignAuditPath := fmt.Sprintf("/qms/audits/%d", foreignAudit)
	foreignAuditNumber := h.str(`SELECT number FROM audits WHERE id=$1`, foreignAudit)
	foreignFinding := h.id(`INSERT INTO audit_findings(audit_id,category,description,risk_level,status)
		VALUES($1,'MAJOR','QMA foreign finding','HIGH','OPEN') RETURNING id`, foreignAudit)
	requireForeign404(h.get(foreignAuditPath), "foreign audit", foreignAuditNumber, "QMA foreign audit", "QMA foreign finding")
	requireForeign404(h.postForm(foreignAuditPath+"/findings", url.Values{
		"category": {"MINOR"}, "description": {"QMA stray finding " + f.Suffix}, "risk_level": {"LOW"},
	}), "foreign audit finding")
	require.Equal(t, 1, h.count(`SELECT COUNT(*) FROM audit_findings WHERE audit_id=$1`, foreignAudit))
	assetForm := url.Values{"asset_id": {strconv.FormatInt(f.AssetID, 10)}}
	requireForeign404(h.postForm(fmt.Sprintf("%s/findings/%d/calibration", foreignAuditPath, foreignFinding), assetForm), "foreign audit calibration")
	// A foreign finding under our own audit id is not found either.
	requireForeign404(h.postForm(fmt.Sprintf("%s/findings/%d/calibration", ownAuditPath, foreignFinding), assetForm), "foreign finding under own audit")
	require.Zero(t, calibrations(foreignFinding))

	// Supplier quality: GET.
	ownSQ := h.createSupplierQuality()
	require.Equal(t, http.StatusOK, h.get(fmt.Sprintf("/qms/supplier-quality/%d", ownSQ)).status, "own supplier quality")
	foreignSQ := h.foreignSupplierQuality()
	requireForeign404(h.get(fmt.Sprintf("/qms/supplier-quality/%d", foreignSQ)), "foreign supplier quality", "QMA other supplier")

	// Supplier quality create: a supplier of another company is refused.
	foreignSupplier := h.foreign.SupplierID
	res := h.postForm("/qms/supplier-quality", url.Values{
		"supplier_id": {strconv.FormatInt(foreignSupplier, 10)}, "status": {"APPROVED"},
		"quality_rating": {"80"}, "risk_level": {"LOW"},
	})
	h.requireFlash(res, "danger")
	require.Equal(t, "/qms/supplier-quality/new", res.location)
	require.Zero(t, h.count(`SELECT COUNT(*) FROM supplier_quality WHERE company_id=$1 AND supplier_id=$2`, f.CompanyID, foreignSupplier))
	// A shared supplier (no company) is visible to every company.
	sharedSupplier := h.id(`INSERT INTO suppliers(code,name) VALUES($1,'QMA shared supplier') RETURNING id`, "QMAS-SH-"+f.Suffix)
	sharedSQ := h.redirectID(h.postForm("/qms/supplier-quality", url.Values{
		"supplier_id": {strconv.FormatInt(sharedSupplier, 10)}, "status": {"APPROVED"},
		"quality_rating": {"75"}, "risk_level": {"LOW"},
	}), "/qms/supplier-quality/")
	require.Equal(t, 1, h.count(`SELECT COUNT(*) FROM supplier_quality WHERE id=$1 AND company_id=$2 AND supplier_id=$3`, sharedSQ, f.CompanyID, sharedSupplier))

	// Inspections: GET.
	ownInspection := h.createInspection()
	require.Equal(t, http.StatusOK, h.get(fmt.Sprintf("/qms/inspections/%d", ownInspection)).status, "own inspection")
	foreignInspection := h.foreignInspection()
	foreignInspectionName := h.str(`SELECT name FROM qms_inspections WHERE id=$1`, foreignInspection)
	requireForeign404(h.get(fmt.Sprintf("/qms/inspections/%d", foreignInspection)), "foreign inspection", foreignInspectionName)

	// Complaints: GET.
	ownComplaint := h.createComplaint()
	require.Equal(t, http.StatusOK, h.get(fmt.Sprintf("/qms/complaints/%d", ownComplaint)).status, "own complaint")
	foreignComplaint := h.foreignComplaint()
	foreignComplaintNumber := h.str(`SELECT complaint_number FROM customer_complaints WHERE id=$1`, foreignComplaint)
	requireForeign404(h.get(fmt.Sprintf("/qms/complaints/%d", foreignComplaint)), "foreign complaint", foreignComplaintNumber, "QMA foreign complaint")

	// SPC data and LIMS results for a chart or sample of another company.
	foreignChart := h.foreignSPCChart()
	require.Equal(t, http.StatusNotFound, h.postJSON("/qms/spc/data", map[string]any{"ChartID": foreignChart, "Value": 10}).status, "foreign SPC chart")
	require.Zero(t, h.count(`SELECT COUNT(*) FROM qms_spc_samples WHERE chart_id=$1`, foreignChart))
	ownChart := h.createSPCChart()
	require.Equal(t, http.StatusCreated, h.postJSON("/qms/spc/data", map[string]any{"ChartID": ownChart, "Value": 10, "OperatorID": f.AdminID}).status, "own SPC chart")

	foreignSample := h.foreignLabSample()
	require.Equal(t, http.StatusNotFound, h.postJSON("/qms/lims/results", map[string]any{
		"SampleID": foreignSample, "TestName": "pH", "Method": "probe", "ResultValue": "7", "IsPass": true, "TestedBy": f.AdminID,
	}).status, "foreign lab sample")
	require.Zero(t, h.count(`SELECT COUNT(*) FROM qms_lab_tests WHERE sample_id=$1`, foreignSample))
	require.Equal(t, "LOGGED", h.str(`SELECT status FROM qms_lab_samples WHERE id=$1`, foreignSample))
	ownSample := h.createLabSample()
	require.Equal(t, http.StatusCreated, h.postJSON("/qms/lims/results", map[string]any{
		"SampleID": ownSample, "TestName": "pH", "Method": "probe", "ResultValue": "7", "IsPass": true, "TestedBy": f.AdminID,
	}).status, "own lab sample")
	require.Equal(t, "IN_TESTING", h.str(`SELECT status FROM qms_lab_samples WHERE id=$1`, ownSample))

	// Service-level by-id methods without a route yet refuse rows of another
	// company and leave them unchanged.
	ctx := context.Background()
	co := f.CompanyID
	_, err := h.svc.UpdateNCR(ctx, foreignNCR, co, qms.UpdateNCRRequest{Title: "QMA stray", Category: "MATERIAL", Severity: "MINOR", ActorID: f.AdminID})
	require.ErrorIs(t, err, qms.ErrNCRNotFound)
	require.Equal(t, "QMA foreign NCR", h.str(`SELECT title FROM ncrs WHERE id=$1`, foreignNCR))
	_, err = h.svc.UpdateFinding(ctx, foreignFinding, co, qms.UpdateFindingRequest{Category: "MINOR", Description: "QMA stray", RiskLevel: "LOW", Status: "CLOSED", ActorID: f.AdminID})
	require.ErrorIs(t, err, qms.ErrFindingNotFound)
	require.Equal(t, "OPEN", h.str(`SELECT status FROM audit_findings WHERE id=$1`, foreignFinding))
	findings, err := h.svc.GetFindings(ctx, foreignAudit, co)
	require.NoError(t, err)
	require.Empty(t, findings)
	require.ErrorIs(t, h.svc.UpdateInspectionStatus(ctx, foreignInspection, co, "IN_PROGRESS", f.AdminID), qms.ErrInspectionNotFound)
	require.Equal(t, "PLANNED", h.str(`SELECT status FROM qms_inspections WHERE id=$1`, foreignInspection))
	require.ErrorIs(t, h.svc.UpdateComplaintStatus(ctx, foreignComplaint, co, "CLOSED", f.AdminID), qms.ErrComplaintNotFound)
	require.Equal(t, "RECEIVED", h.str(`SELECT status FROM customer_complaints WHERE id=$1`, foreignComplaint))
	require.NoError(t, h.svc.UpdateInspectionStatus(ctx, ownInspection, co, "IN_PROGRESS", f.AdminID))
	require.NoError(t, h.svc.UpdateComplaintStatus(ctx, ownComplaint, co, "TRIAGED", f.AdminID))
	foreignCo, _ := h.foreignCompany()
	foreignObjective := h.id(`INSERT INTO quality_objectives(company_id,name,metric_type,target_value,frequency,owner_id,start_date)
		VALUES($1,'QMA foreign objective','PERCENTAGE',95,'MONTHLY',$2,CURRENT_DATE) RETURNING id`, foreignCo, h.foreign.UserID)
	_, err = h.svc.RecordMeasurement(ctx, qms.RecordMeasurementRequest{CompanyID: co, ObjectiveID: foreignObjective, Value: 1, RecordedBy: f.AdminID, ActorID: f.AdminID})
	require.ErrorIs(t, err, qms.ErrQualityObjectiveNotFound)
	require.Zero(t, h.count(`SELECT COUNT(*) FROM quality_objective_measurements WHERE objective_id=$1`, foreignObjective))

	// Supplier audits: a supplier of another company is refused.
	_, err = h.svc.CreateSupplierAudit(ctx, qms.CreateSupplierAuditRequest{CompanyID: co, SupplierID: foreignSupplier, AuditType: "INITIAL", LeadAuditorID: f.AdminID, ActorID: f.AdminID})
	require.ErrorIs(t, err, qms.ErrSupplierNotFound)
	require.Zero(t, h.count(`SELECT COUNT(*) FROM supplier_audits WHERE company_id=$1 AND supplier_id=$2`, co, foreignSupplier))
	sa, err := h.svc.CreateSupplierAudit(ctx, qms.CreateSupplierAuditRequest{CompanyID: co, SupplierID: f.SupplierID, AuditType: "INITIAL", LeadAuditorID: f.AdminID, ActorID: f.AdminID})
	require.NoError(t, err)
	require.Equal(t, co, sa.CompanyID)
}

// TestQMAQMSCreateSetsUpdatedBy is the regression for InsertQMSInspection
// and InsertCustomerComplaint omitting the NOT NULL updated_by column
// (SQLSTATE 23502 on every create through the route, the service or the
// outbox): both now record the creator as updated_by.
func TestQMAQMSCreateSetsUpdatedBy(t *testing.T) {
	p, f := newRC11Fixture(t)
	h := newQMAQMSHarness(t, p, f)
	ctx := context.Background()

	insp, err := h.svc.CreateInspection(ctx, qms.CreateInspectionRequest{CompanyID: f.CompanyID, Name: h.uniq("QMA-INSP-UB"), ActorID: f.OtherUserID})
	require.NoError(t, err)
	require.Equal(t, 1, h.count(`SELECT COUNT(*) FROM qms_inspections WHERE id=$1 AND company_id=$2 AND created_by=$3 AND updated_by=$3`, insp.ID, f.CompanyID, f.OtherUserID))

	c, err := h.svc.CreateComplaint(ctx, qms.CreateComplaintRequest{CompanyID: f.CompanyID, CustomerID: f.CustomerID, Title: h.uniq("QMA complaint UB"), Description: "qma", Severity: "LOW", ActorID: f.OtherUserID})
	require.NoError(t, err)
	require.Equal(t, 1, h.count(`SELECT COUNT(*) FROM customer_complaints WHERE id=$1 AND company_id=$2 AND created_by=$3 AND updated_by=$3`, c.ID, f.CompanyID, f.OtherUserID))
}

// TestQMAQMSScopeTelemetry posts SPC samples, ATE results and lab tests
// against a chart, equipment or sample of another company (404, nothing
// written, foreign sample unchanged) and of our own company (201). ATE
// results record the session company, and the operator, tester and
// collector are the session user whatever the body says.
func TestQMAQMSScopeTelemetry(t *testing.T) {
	p, f := newRC11Fixture(t)
	h := newQMAQMSHarness(t, p, f)
	spoof := f.OtherUserID

	// SPC samples.
	foreignChart := h.foreignSPCChart()
	require.Equal(t, http.StatusNotFound, h.postJSON("/qms/spc/data", map[string]any{"ChartID": foreignChart, "Value": 10}).status, "foreign SPC chart")
	require.Zero(t, h.count(`SELECT COUNT(*) FROM qms_spc_samples WHERE chart_id=$1`, foreignChart))
	ownChart := h.createSPCChart()
	sampleID := h.jsonID(h.postJSON("/qms/spc/data", map[string]any{"ChartID": ownChart, "Value": 10, "OperatorID": spoof}))
	require.Equal(t, f.AdminID, h.id(`SELECT operator_id FROM qms_spc_samples WHERE id=$1`, sampleID), "SPC operator is the session user")

	// ATE results.
	foreignATE := h.foreignATE()
	require.Equal(t, http.StatusNotFound, h.postJSON("/qms/ate/results", map[string]any{
		"EquipmentID": foreignATE, "ProductSerial": "SN-F", "TestSequence": "seq", "Pass": true, "RawData": "{}",
	}).status, "foreign ATE equipment")
	require.Zero(t, h.count(`SELECT COUNT(*) FROM qms_ate_test_results WHERE equipment_id=$1`, foreignATE))
	ownATE := h.createATE()
	res := h.postJSON("/qms/ate/results", map[string]any{
		"EquipmentID": ownATE, "CompanyID": 999999999, "ProductSerial": "SN-1", "TestSequence": "seq", "Pass": true, "RawData": "{}",
	})
	resultID := h.jsonID(res)
	var body struct{ CompanyID int64 }
	require.NoError(t, json.Unmarshal(res.body, &body))
	require.Equal(t, f.CompanyID, body.CompanyID, "ATE result response carries the session company")
	require.Equal(t, 1, h.count(`SELECT COUNT(*) FROM qms_ate_test_results WHERE id=$1 AND company_id=$2 AND equipment_id=$3`, resultID, f.CompanyID, ownATE))

	// LIMS samples and results.
	foreignSample := h.foreignLabSample()
	require.Equal(t, http.StatusNotFound, h.postJSON("/qms/lims/results", map[string]any{
		"SampleID": foreignSample, "TestName": "pH", "Method": "probe", "ResultValue": "7", "IsPass": true,
	}).status, "foreign lab sample")
	require.Zero(t, h.count(`SELECT COUNT(*) FROM qms_lab_tests WHERE sample_id=$1`, foreignSample))
	require.Equal(t, "LOGGED", h.str(`SELECT status FROM qms_lab_samples WHERE id=$1`, foreignSample))
	ownSample := h.jsonID(h.postJSON("/qms/lims/samples", map[string]any{
		"SampleNumber": h.uniq("QMA-LS-T"), "SourceType": "INCOMING_MATERIAL", "SourceID": f.ProductID,
		"Priority": "ROUTINE", "AssignedLab": "QC", "CollectedBy": spoof,
	}))
	require.Equal(t, f.AdminID, h.id(`SELECT collected_by FROM qms_lab_samples WHERE id=$1`, ownSample), "collector is the session user")
	testID := h.jsonID(h.postJSON("/qms/lims/results", map[string]any{
		"SampleID": ownSample, "TestName": "pH", "Method": "probe", "ResultValue": "7", "IsPass": true, "TestedBy": spoof,
	}))
	require.Equal(t, f.AdminID, h.id(`SELECT tested_by FROM qms_lab_tests WHERE id=$1`, testID), "tester is the session user")
	require.Equal(t, "IN_TESTING", h.str(`SELECT status FROM qms_lab_samples WHERE id=$1`, ownSample))
}

// TestQMAQMSValidation posts out-of-range QMS input: an SPC sample or chart
// limit past NUMERIC(10,4) answers 400 (it used to reach Postgres, raise
// SQLSTATE 22003 and answer 500) and writes nothing; a NaN supplier quality
// rating and an audit ending before it starts are refused with a danger
// flash.
func TestQMAQMSValidation(t *testing.T) {
	p, f := newRC11Fixture(t)
	h := newQMAQMSHarness(t, p, f)

	chart := h.createSPCChart()
	res := h.postJSON("/qms/spc/data", map[string]any{"ChartID": chart, "Value": 1e7})
	require.Equal(t, http.StatusBadRequest, res.status, "SPC sample 1e7: body %s", res.body)
	require.Zero(t, h.count(`SELECT COUNT(*) FROM qms_spc_samples WHERE chart_id=$1`, chart))

	name := h.uniq("QMA SPC big")
	res = h.postJSON("/qms/spc/charts", map[string]any{
		"Name": name, "Characteristic": "diameter",
		"UCL": 1e7, "LCL": 9.5, "UWL": 10.3, "LWL": 9.7, "TargetValue": 10, "SampleIntervalMin": 30,
	})
	require.Equal(t, http.StatusBadRequest, res.status, "SPC chart UCL 1e7: body %s", res.body)
	res = h.postJSON("/qms/spc/charts", map[string]any{
		"Name": name, "Characteristic": "diameter",
		"UCL": 10.5, "LCL": 9.5, "UWL": 10.3, "LWL": 9.7, "TargetValue": 11, "SampleIntervalMin": 30,
	})
	require.Equal(t, http.StatusBadRequest, res.status, "SPC chart target above UWL: body %s", res.body)
	require.Zero(t, h.count(`SELECT COUNT(*) FROM qms_spc_charts WHERE name=$1`, name))

	notes := h.uniq("qma NaN rating")
	res = h.postForm("/qms/supplier-quality", url.Values{
		"supplier_id": {strconv.FormatInt(f.SupplierID, 10)}, "status": {"APPROVED"},
		"quality_rating": {"NaN"}, "risk_level": {"LOW"}, "notes": {notes},
	})
	h.requireFlash(res, "danger")
	require.Equal(t, "/qms/supplier-quality/new", res.location)
	require.Zero(t, h.count(`SELECT COUNT(*) FROM supplier_quality WHERE notes=$1`, notes))

	title := h.uniq("QMA audit backwards")
	res = h.postForm("/qms/audits", url.Values{
		"title": {title}, "audit_type": {"INTERNAL"}, "standard": {"ISO9001"}, "scope": {"qma"},
		"planned_start": {"2026-12-10"}, "planned_end": {"2026-12-01"},
	})
	h.requireFlash(res, "danger")
	require.Zero(t, h.count(`SELECT COUNT(*) FROM audits WHERE title=$1`, title))
}

// TestQMAQMSSchemaChecks pins migration 000143: a status outside the NCR
// vocabulary is refused by a CHECK (23514) and a supplier_quality row for a
// supplier that does not exist is refused by the foreign key (23503). It also
// pins the 000144 qms_holds checks and the 000145 capas.ncr_id company FK.
func TestQMAQMSSchemaChecks(t *testing.T) {
	p, f := newRC11Fixture(t)
	h := newQMAQMSHarness(t, p, f)
	ctx := context.Background()

	ncr := h.createNCR("QMA schema NCR " + f.Suffix)
	_, err := p.Exec(ctx, `UPDATE ncrs SET status = 'BOGUS' WHERE id = $1`, ncr)
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr, "an unknown NCR status was accepted")
	require.Equal(t, "23514", pgErr.Code, pgErr.Message)
	require.Equal(t, "chk_ncrs_status", pgErr.ConstraintName)
	require.Equal(t, "OPEN", h.str(`SELECT status FROM ncrs WHERE id = $1`, ncr))

	var missingSupplier int64
	require.NoError(t, p.QueryRow(ctx, `SELECT COALESCE(MAX(id), 0) + 1000 FROM suppliers`).Scan(&missingSupplier))
	_, err = p.Exec(ctx, `INSERT INTO supplier_quality (company_id, supplier_id, status, quality_rating, created_by)
		VALUES ($1, $2, 'APPROVED', 90, $3)`, f.CompanyID, missingSupplier, f.AdminID)
	pgErr = nil
	require.ErrorAs(t, err, &pgErr, "a supplier_quality row for an unknown supplier was accepted")
	require.Equal(t, "23503", pgErr.Code, pgErr.Message)
	require.Equal(t, "fk_supplier_quality_supplier", pgErr.ConstraintName)
	require.Zero(t, h.count(`SELECT COUNT(*) FROM supplier_quality WHERE supplier_id = $1`, missingSupplier))

	// 000144: qms_holds.status is ACTIVE or RELEASED only (OPEN was the old
	// MRP cutover value), and a PRODUCT hold must carry product_id.
	var holdID int64
	require.NoError(t, p.QueryRow(ctx, `INSERT INTO qms_holds (company_id, reference_module, reference_id, reason, created_by)
		VALUES ($1, 'WORK_ORDER', 1, 'QMA schema hold', $2) RETURNING id`, f.CompanyID, f.AdminID).Scan(&holdID))
	_, err = p.Exec(ctx, `UPDATE qms_holds SET status = 'OPEN' WHERE id = $1`, holdID)
	pgErr = nil
	require.ErrorAs(t, err, &pgErr, "a qms_holds status OPEN was accepted")
	require.Equal(t, "23514", pgErr.Code, pgErr.Message)
	require.Equal(t, "chk_qms_holds_status", pgErr.ConstraintName)
	require.Equal(t, "ACTIVE", h.str(`SELECT status FROM qms_holds WHERE id = $1`, holdID))

	_, err = p.Exec(ctx, `INSERT INTO qms_holds (company_id, reference_module, reference_id, reason, created_by, product_id)
		VALUES ($1, 'PRODUCT', $2, 'QMA schema product hold', $3, NULL)`, f.CompanyID, f.ProductID, f.AdminID)
	pgErr = nil
	require.ErrorAs(t, err, &pgErr, "a PRODUCT hold without product_id was accepted")
	require.Equal(t, "23514", pgErr.Code, pgErr.Message)
	require.Equal(t, "chk_qms_holds_product_has_product_id", pgErr.ConstraintName)
	require.Zero(t, h.count(`SELECT COUNT(*) FROM qms_holds WHERE company_id = $1 AND reference_module = 'PRODUCT'`, f.CompanyID))

	// 000145: capas.ncr_id is pinned to the CAPA's company by the composite
	// FK fk_capas_company_ncr; another company's NCR is refused (23503) and
	// the company's own NCR is accepted.
	foreignNCR := h.foreignNCR()
	foreignNumber := "QMA-NCRLINK-F-" + f.Suffix
	_, err = p.Exec(ctx, `INSERT INTO capas (company_id, number, title, source_type, source_id, ncr_id, owner_id, created_by)
		VALUES ($1, $2, 'QMA foreign NCR link', 'NCR', $3, $3, $4, $4)`, f.CompanyID, foreignNumber, foreignNCR, f.AdminID)
	pgErr = nil
	require.ErrorAs(t, err, &pgErr, "a CAPA linked to another company's NCR was accepted")
	require.Equal(t, "23503", pgErr.Code, pgErr.Message)
	require.Equal(t, "fk_capas_company_ncr", pgErr.ConstraintName)
	require.Zero(t, h.count(`SELECT COUNT(*) FROM capas WHERE company_id = $1 AND number = $2`, f.CompanyID, foreignNumber))

	ownNumber := "QMA-NCRLINK-O-" + f.Suffix
	capaID := h.id(`INSERT INTO capas (company_id, number, title, source_type, source_id, ncr_id, owner_id, created_by)
		VALUES ($1, $2, 'QMA own NCR link', 'NCR', $3, $3, $4, $4) RETURNING id`, f.CompanyID, ownNumber, ncr, f.AdminID)
	require.Equal(t, 1, h.count(`SELECT COUNT(*) FROM capas WHERE id = $1 AND ncr_id = $2`, capaID, ncr))
}
