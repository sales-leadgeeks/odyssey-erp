package qms

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// Statuses of a customer complaint.
const (
	ComplaintReceived      = "RECEIVED"
	ComplaintTriaged       = "TRIAGED"
	ComplaintInvestigating = "INVESTIGATING"
	ComplaintResponded     = "RESPONDED"
	ComplaintClosed        = "CLOSED"
)

// ComplaintSeverities are those that somebody chooses from.
var ComplaintSeverities = []string{"LOW", "MEDIUM", "HIGH", "CRITICAL"}

var complaintSteps = map[string][]string{
	ComplaintReceived:      {ComplaintTriaged, ComplaintInvestigating},
	ComplaintTriaged:       {ComplaintInvestigating},
	ComplaintInvestigating: {ComplaintResponded},
	ComplaintResponded:     {ComplaintInvestigating, ComplaintClosed},
}

// ComplaintSteps are the statuses that a complaint can take next.
func ComplaintSteps(from string) []string { return complaintSteps[from] }

var auditSteps = map[Status]Status{
	AuditStatusPlanned:    AuditStatusInProgress,
	AuditStatusInProgress: AuditStatusCompleted,
	AuditStatusCompleted:  AuditStatusReported,
	AuditStatusReported:   AuditStatusClosed,
}

// AuditStep is the status that an audit takes next, empty for one that is closed.
func AuditStep(from Status) Status { return auditSteps[from] }

func rowsOf[T any](ctx context.Context, r *Repository, query string, args ...any) ([]T, error) {
	rows, err := r.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[T])
}

// one turns a change that found no row into ErrStatusChanged: somebody else was faster.
func (r *Repository) one(ctx context.Context, query string, args ...any) error {
	tag, err := r.pool.Exec(ctx, query, args...)
	if err == nil && tag.RowsAffected() == 0 {
		return ErrStatusChanged
	}
	return err
}

// MoveComplaint takes a complaint to its next status. Whoever responds says what the customer was told.
func (s *Service) MoveComplaint(ctx context.Context, companyID, id, actorID int64, to, response string, assignee *int64) error {
	complaint, err := s.repo.GetComplaint(ctx, id, companyID)
	if err != nil {
		return err
	}
	if !slices.Contains(complaintSteps[complaint.Status], to) {
		return ErrInvalidTransition
	}
	response = strings.TrimSpace(response)
	if to == ComplaintResponded && response == "" {
		return invalidf("Tulis apa yang disampaikan kepada pelanggan / Write what the customer was told")
	}
	if err := s.repo.one(ctx, `UPDATE customer_complaints SET status=$4::text,response_evidence=CASE WHEN $5::text='' THEN response_evidence ELSE $5::text END,assigned_to=COALESCE($6,assigned_to),
			closed_at=CASE WHEN $4::text='CLOSED' THEN NOW() END,updated_by=$7,updated_at=NOW() WHERE id=$1 AND company_id=$2 AND status=$3`, id, companyID, complaint.Status, to, response, assignee, actorID); err != nil {
		return err
	}
	meta := map[string]any{"from": complaint.Status, "to": to, "company_id": companyID}
	if assignee != nil && (complaint.AssignedTo == nil || *complaint.AssignedTo != *assignee) {
		meta["assigned_to"] = *assignee // package duties reads who gave it to whom
	}
	s.record(ctx, actorID, AuditEntityComplaint, "status", id, meta)
	return nil
}

// Escalation is a nonconformity or an action that came out of a complaint.
type Escalation struct {
	Kind   string // NCR or CAPA
	ID     int64
	Number string
	Status string
}

// Escalations lists what came out of a complaint.
func (s *Service) Escalations(ctx context.Context, companyID, complaintID int64) ([]Escalation, error) {
	return rowsOf[Escalation](ctx, s.repo, `SELECT 'NCR',id,number,status FROM ncrs WHERE company_id=$1 AND source_type='CUSTOMER' AND source_id=$2
		UNION ALL SELECT 'CAPA',id,number,status FROM capas WHERE company_id=$1 AND source_type='CUSTOMER_COMPLAINT' AND source_id=$2 ORDER BY 1,2`, companyID, complaintID)
}

// Escalate makes a nonconformity ("NCR") or an action ("CAPA") out of an open complaint, one of each.
func (s *Service) Escalate(ctx context.Context, companyID, complaintID, actorID int64, kind string) (Escalation, error) {
	complaint, err := s.repo.GetComplaint(ctx, complaintID, companyID)
	if err != nil {
		return Escalation{}, err
	}
	if complaint.Status == ComplaintClosed {
		return Escalation{}, ErrInvalidTransition
	}
	before, err := s.Escalations(ctx, companyID, complaintID)
	if err != nil {
		return Escalation{}, err
	}
	for _, made := range before {
		if made.Kind == kind {
			return Escalation{}, invalidf("%s sudah dibuat dari keluhan ini / %s was made from this complaint already", made.Number, made.Number)
		}
	}
	switch kind {
	case "NCR":
		severity := map[string]string{"LOW": "MINOR", "MEDIUM": "MAJOR", "HIGH": "MAJOR", "CRITICAL": "CRITICAL"}[complaint.Severity]
		ncr, err := s.CreateNCR(ctx, CreateNCRRequest{CompanyID: companyID, Title: complaint.Title, Description: complaint.Description, SourceType: "CUSTOMER", SourceID: &complaintID, SourceReference: complaint.ComplaintNumber,
			Category: "PRODUCT", Severity: severity, DetectedBy: actorID, AssignedTo: complaint.AssignedTo, ActorID: actorID})
		return Escalation{Kind: kind, ID: ncr.ID, Number: ncr.Number, Status: string(ncr.Status)}, err
	case "CAPA":
		capa, err := s.CreateCAPA(ctx, CreateCAPARequest{CompanyID: companyID, Title: complaint.Title, Description: complaint.Description, SourceType: "CUSTOMER_COMPLAINT", SourceID: &complaintID, SourceReference: complaint.ComplaintNumber,
			Priority: complaint.Severity, OwnerID: actorID, ActorID: actorID})
		return Escalation{Kind: kind, ID: capa.ID, Number: capa.Number, Status: string(capa.Status)}, err
	}
	return Escalation{}, ErrInvalidTransition
}

// AuditReport is what somebody writes down when an audit is reported: the number of the report, and for a supplier a score from 0
// to 100. Both can be empty.
type AuditReport struct{ Number, Score string }

// MoveAudit takes an audit to its next status. It is closed once its findings are. The report counts for its own status only.
func (s *Service) MoveAudit(ctx context.Context, companyID, id, actorID int64, to Status, report AuditReport) error {
	audit, err := s.repo.GetAudit(ctx, id, companyID)
	if err != nil {
		return err
	}
	if to == "" || auditSteps[audit.Status] != to {
		return ErrInvalidTransition
	}
	if to == AuditStatusClosed {
		var open int64
		if err := s.repo.pool.QueryRow(ctx, `SELECT COUNT(*) FROM audit_findings f JOIN audits a ON a.id=f.audit_id WHERE a.id=$1 AND a.company_id=$2 AND f.status<>'CLOSED'`, id, companyID).Scan(&open); err != nil {
			return err
		}
		if open > 0 {
			return invalidf("%d temuan masih terbuka / %d findings are still open", open, open)
		}
	}
	if to != AuditStatusReported {
		report = AuditReport{}
	}
	if report.Number = strings.TrimSpace(report.Number); utf8.RuneCountInString(report.Number) > 100 {
		return invalidf("Nomor laporannya terlalu panjang / The number of the report is too long")
	}
	if report.Score = strings.TrimSpace(report.Score); report.Score != "" {
		score, err := reading(report.Score)
		if err != nil {
			return err
		}
		of := fx.MustDecimal(score)
		if audit.SupplierID == 0 || of.Cmp(fx.MustDecimal("0")) < 0 || of.Cmp(fx.MustDecimal("100")) > 0 || of.Round(2).Cmp(of) != 0 {
			return invalidf("Nilai pemasok dari 0 sampai 100, paling banyak dua angka di belakang titik / The score of a supplier is from 0 to 100, with at most two digits after the point")
		}
		report.Score = score
	}
	today := shared.BusinessToday()
	if err := s.repo.one(ctx, `UPDATE audits SET status=$4::text,actual_start=CASE WHEN $4::text='IN_PROGRESS' THEN $5::date ELSE actual_start END,actual_end=CASE WHEN $4::text='COMPLETED' THEN $5::date ELSE actual_end END,
			report_date=CASE WHEN $4::text='REPORTED' THEN $5::date ELSE report_date END,report_number=COALESCE(NULLIF($6::text,''),report_number),score=COALESCE(NULLIF($7::text,'')::numeric,score),updated_at=NOW()
		WHERE id=$1 AND company_id=$2 AND status=$3`, id, companyID, string(audit.Status), string(to), today, report.Number, report.Score); err != nil {
		return err
	}
	s.record(ctx, actorID, AuditEntityAudit, "status", id, map[string]any{"from": audit.Status, "to": to, "company_id": companyID})
	return nil
}

// CloseFinding closes a finding of an audit with what was done about it.
func (s *Service) CloseFinding(ctx context.Context, companyID, auditID, id, actorID int64, response string) error {
	response = strings.TrimSpace(response)
	if response == "" {
		return invalidf("Tulis apa yang sudah dilakukan / Write what was done")
	}
	if err := s.repo.one(ctx, `UPDATE audit_findings f SET status='CLOSED',response=$4,response_date=$5,verified_by=$6,verified_at=NOW(),updated_at=NOW()
		FROM audits a WHERE f.id=$1 AND a.id=f.audit_id AND a.id=$2 AND a.company_id=$3 AND f.status<>'CLOSED'`, id, auditID, companyID, response, shared.BusinessToday(), actorID); err != nil {
		return err
	}
	s.record(ctx, actorID, AuditEntityAuditFinding, "close", id, map[string]any{"audit_id": auditID, "company_id": companyID})
	return nil
}

// Measured is a value on a control chart.
type Measured struct {
	Value   float64
	At      time.Time
	Outlier bool
	Notes   string
}

// Chart is a control chart with its latest values, the oldest first.
type Chart struct {
	SPCChart
	Samples []Measured
}

// Equipment is test equipment and how its tests went lately.
type Equipment struct {
	ID                     int64
	Name, Address          string
	Protocol, Status       string
	Tests, Failed          int64
	LastTest               *time.Time
	LastSerial, LastResult *string
}

// Sample is a sample in the laboratory with its tests.
type Sample struct {
	ID                    int64
	Number, Source        string
	Status, Priority, Lab string
	CollectedAt           time.Time
	Tests                 string
	Failed                bool
}

// Measurements is what the page of measurements shows.
type Measurements struct {
	Charts    []Chart
	Equipment []Equipment
	Samples   []Sample
}

// shownValues is how many values of a chart are drawn.
const shownValues = 30

// Measurements reads the control charts, test equipment and laboratory samples of a company.
func (s *Service) Measurements(ctx context.Context, companyID int64) (Measurements, error) {
	var m Measurements
	charts, err := rowsOf[SPCChart](ctx, s.repo, `SELECT id,company_id,name,characteristic,ucl::float8,lcl::float8,uwl::float8,lwl::float8,target_value::float8,sample_interval_min::int8,is_active,created_at FROM qms_spc_charts WHERE company_id=$1 AND is_active ORDER BY name,id LIMIT 50`, companyID)
	if err != nil {
		return m, err
	}
	type measured struct {
		Chart int64
		Measured
	}
	values, err := rowsOf[measured](ctx, s.repo, `SELECT chart,value,at,outlier,notes FROM (
			SELECT v.chart_id AS chart,v.value::float8 AS value,v.sampled_at AS at,v.is_outlier AS outlier,COALESCE(v.notes,'') AS notes,v.id,ROW_NUMBER() OVER (PARTITION BY v.chart_id ORDER BY v.sampled_at DESC,v.id DESC) AS age
			FROM qms_spc_samples v JOIN qms_spc_charts c ON c.id=v.chart_id WHERE c.company_id=$1 AND c.is_active) latest WHERE age<=$2 ORDER BY chart,at,id`, companyID, shownValues)
	if err != nil {
		return m, err
	}
	for _, chart := range charts {
		row := Chart{SPCChart: chart}
		for _, v := range values {
			if v.Chart == chart.ID {
				row.Samples = append(row.Samples, v.Measured)
			}
		}
		m.Charts = append(m.Charts, row)
	}
	var errs [2]error
	m.Equipment, errs[0] = rowsOf[Equipment](ctx, s.repo, `SELECT e.id,e.equipment_name,COALESCE(e.ip_address::text,''),COALESCE(e.protocol,''),e.status,COALESCE(t.tests,0),COALESCE(t.failed,0),t.last,t.serial,t.result
		FROM qms_ate_integrations e LEFT JOIN LATERAL (SELECT COUNT(*) AS tests,COUNT(*) FILTER (WHERE NOT r.pass) AS failed,MAX(r.tested_at) AS last,
			(ARRAY_AGG(r.product_serial::text ORDER BY r.tested_at DESC,r.id DESC))[1] AS serial,(ARRAY_AGG(CASE WHEN r.pass THEN 'PASS' ELSE 'FAIL' END ORDER BY r.tested_at DESC,r.id DESC))[1] AS result
			FROM qms_ate_test_results r WHERE r.equipment_id=e.id AND r.company_id=e.company_id AND r.tested_at>NOW()-INTERVAL '30 days') t ON TRUE
		WHERE e.company_id=$1 ORDER BY e.equipment_name,e.id LIMIT 100`, companyID)
	m.Samples, errs[1] = rowsOf[Sample](ctx, s.repo, `SELECT s.id,s.sample_number,s.source_type,s.status,s.priority,COALESCE(s.assigned_lab,''),s.collected_at,
			COALESCE((SELECT STRING_AGG(t.test_name||': '||COALESCE(t.result_value::text,'—'),'; ' ORDER BY t.id) FROM qms_lab_tests t WHERE t.sample_id=s.id),''),
			EXISTS (SELECT 1 FROM qms_lab_tests t WHERE t.sample_id=s.id AND t.is_pass=FALSE)
		FROM qms_lab_samples s WHERE s.company_id=$1 AND (s.status IN ('LOGGED','IN_TESTING') OR s.collected_at>NOW()-INTERVAL '30 days') ORDER BY s.status='COMPLETED',s.priority='URGENT' DESC,s.collected_at DESC LIMIT 100`, companyID)
	return m, errors.Join(errs[:]...)
}

// FinishSample ends the tests of a sample.
func (s *Service) FinishSample(ctx context.Context, companyID, id, actorID int64) error {
	if err := s.repo.one(ctx, `UPDATE qms_lab_samples s SET status='COMPLETED',completed_at=NOW() WHERE s.id=$1 AND s.company_id=$2 AND s.status='IN_TESTING'`, id, companyID); err != nil {
		return err
	}
	s.record(ctx, actorID, AuditEntityLabSample, "status", id, map[string]any{"from": "IN_TESTING", "to": "COMPLETED", "company_id": companyID})
	return nil
}
