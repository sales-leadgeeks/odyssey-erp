package qms

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/inventory"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
)

func init() {
	shared.RegisterUserSafeMessage(ErrSupplierNotFound, "Supplier not found.")
	shared.RegisterUserSafeMessage(ErrProductNotFound, "Product not found.")
	shared.RegisterUserSafeMessage(ErrInvalidTransition, "This status change is not allowed from the current status.")
	shared.RegisterUserSafeMessage(ErrStatusChanged, "The record was changed by someone else. Reload and try again.")
	shared.RegisterUserSafeMessage(ErrSelfApproval, "The user who detected or created this NCR cannot approve its disposition.")
	shared.RegisterUserSafeMessage(ErrSelfVerification, "The CAPA owner cannot verify its effectiveness.")
	shared.RegisterUserSafeMessage(ErrNCRNotDispositionable, "Only an open or under-review NCR can be dispositioned.")
	shared.RegisterUserSafeMessage(ErrNCRAlreadyDispositioned, "This NCR already has a disposition.")
	shared.RegisterUserSafeMessage(ErrInvalidDispositionType, "Choose a valid disposition type.")
	shared.RegisterUserSafeMessage(ErrVerificationResultRequired, "Enter the verification result.")
	shared.RegisterUserSafeMessage(ErrInspectionNotOpen, "Results can only be recorded on a planned or in-progress inspection.")
	shared.RegisterUserSafeMessage(ErrNumberCollision, "The next document number is already in use. Try again.")
	shared.RegisterUserSafeMessage(ErrNCRNotFound, "NCR not found.")
	shared.RegisterUserSafeMessage(ErrNCROpenCAPAs, "This NCR still has open CAPAs. Make them effective or close them before closing the NCR.")
	shared.RegisterUserSafeMessage(ErrNCRNotLinkable, "A CAPA cannot be linked to a closed or cancelled NCR.")
	shared.RegisterUserSafeMessage(ErrInvalidHoldScope, "The hold's product, warehouse and lot do not match.")
	shared.RegisterUserSafeMessage(ErrWarehouseNotFound, "Warehouse not found.")
	shared.RegisterUserSafeMessage(ErrLotNotFound, "Lot not found.")
	shared.RegisterUserSafeMessage(ErrHoldOfInspection, "Barang ini menunggu pemeriksaannya; catat hasilnya dulu / These goods wait for their inspection; record its results first")
	shared.RegisterUserSafeMessage(ErrOwnInspection, "Yang memeriksa barang ini tidak melepasnya; orang lain yang berhak harus melakukannya / Whoever inspected these goods does not let them go; somebody else with the right has to")
}

// AuditPort records audit events for QMS writes.
type AuditPort interface {
	Record(ctx context.Context, log shared.AuditLog) error
}

// Audit entities written by the QMS service.
const (
	AuditEntityNCR              = "qms_ncr"
	AuditEntityNCRDisposition   = "qms_ncr_disposition"
	AuditEntityCAPA             = "qms_capa"
	AuditEntityAudit            = "qms_audit"
	AuditEntityAuditFinding     = "qms_audit_finding"
	AuditEntitySupplierQuality  = "qms_supplier_quality"
	AuditEntitySupplierAudit    = "qms_supplier_audit"
	AuditEntityQualityObjective = "qms_quality_objective"
	AuditEntityInspection       = "qms_inspection"
	AuditEntityInspectionPlan   = "qms_inspection_plan"
	AuditEntityComplaint        = "qms_complaint"
	AuditEntityATE              = "qms_ate_equipment"
	AuditEntityHold             = "qms_hold"
	AuditEntitySPCChart         = "qms_spc_chart"
	AuditEntitySPCSample        = "qms_spc_sample"
	AuditEntityATEResult        = "qms_ate_result"
	AuditEntityLabSample        = "qms_lab_sample"
	AuditEntityLabTest          = "qms_lab_test"
)

// NCRGuard is a per-target check UpdateNCRStatus runs on the NCR it loaded
// FOR UPDATE, inside the same transaction (repo is bound to it), before the
// compare-and-set update; a non-nil error refuses the change.
type NCRGuard func(ctx context.Context, repo *Repository, ncr NonConformanceReport) error

// Service orchestrates QMS operations.
type Service struct {
	repo *Repository
	now  func() time.Time
	// closeGuards run before an NCR moves to CLOSED.
	closeGuards []NCRGuard
	audit       AuditPort
}

// SetAuditLogger attaches the audit sink. Without one, writes are not audited.
func (s *Service) SetAuditLogger(audit AuditPort) {
	s.audit = audit
}

// AuditLoggerConfigured reports whether an audit sink is attached; used by
// the composition-root wiring tests.
func (s *Service) AuditLoggerConfigured() bool { return s.audit != nil }

// record writes an audit event after a successful write. The write has
// already committed, so a failing audit sink is logged rather than returned.
func (s *Service) record(ctx context.Context, actorID int64, entity, action string, entityID int64, meta map[string]any) {
	if s.audit == nil {
		return
	}
	if err := s.audit.Record(ctx, shared.AuditLog{
		ActorID:  actorID,
		Action:   action,
		Entity:   entity,
		EntityID: strconv.FormatInt(entityID, 10),
		Meta:     meta,
	}); err != nil {
		slog.Default().Warn("qms: record audit event", slog.String("entity", entity), slog.String("action", action), slog.Int64("entity_id", entityID), slog.Any("error", err))
	}
}

// recordTx writes an audit event that commits together with what it is about.
func (s *Service) recordTx(ctx context.Context, tx pgx.Tx, actorID int64, entity, action string, entityID int64, meta map[string]any) error {
	audit, ok := s.audit.(interface {
		RecordTx(ctx context.Context, tx pgx.Tx, log shared.AuditLog) error
	})
	if !ok {
		return nil
	}
	return audit.RecordTx(ctx, tx, shared.AuditLog{ActorID: actorID, Action: action, Entity: entity, EntityID: strconv.FormatInt(entityID, 10), Meta: meta})
}

// NewService constructs a Service instance.
func NewService(repo *Repository) *Service {
	s := &Service{repo: repo, now: time.Now}
	s.closeGuards = append(s.closeGuards, guardNoOpenCAPAs)
	return s
}

// guardNoOpenCAPAs refuses closing an NCR while CAPAs linked to it are not
// yet EFFECTIVE or CLOSED (ErrNCROpenCAPAs wrapping the count). It runs with
// the NCR locked FOR UPDATE; CreateCAPA locks it FOR SHARE before linking,
// so a CAPA cannot be linked between this count and the status update.
func guardNoOpenCAPAs(ctx context.Context, repo *Repository, ncr NonConformanceReport) error {
	n, err := repo.CountOpenCAPAsForNCR(ctx, ncr.CompanyID, ncr.ID)
	if err != nil {
		return fmt.Errorf("qms: count open CAPAs of NCR %d: %w", ncr.ID, err)
	}
	if n > 0 {
		return fmt.Errorf("%w: NCR %d has %d open CAPA(s)", ErrNCROpenCAPAs, ncr.ID, n)
	}
	return nil
}

// WithNow overrides the clock for deterministic tests.
func (s *Service) WithNow(now func() time.Time) {
	if now != nil {
		s.now = now
	}
}

// CreateNCR creates a new non-conformance report.
func (s *Service) CreateNCR(ctx context.Context, req CreateNCRRequest) (NonConformanceReport, error) {
	req = normaliseNCRRequest(req)
	if err := req.Validate(); err != nil {
		return NonConformanceReport{}, err
	}

	ncr, err := s.repo.InsertNCR(ctx, req, s.now().Year())
	if err != nil {
		return NonConformanceReport{}, err
	}
	s.record(ctx, req.ActorID, AuditEntityNCR, "create", ncr.ID, map[string]any{"number": ncr.Number, "company_id": req.CompanyID})
	return ncr, nil
}

// normaliseNCRRequest uppercases and trims the source type, severity and
// category, then fills an empty severity or category with the column
// defaults (DefaultNCRSeverity, DefaultNCRCategory).
func normaliseNCRRequest(req CreateNCRRequest) CreateNCRRequest {
	req.SourceType = NormaliseSourceType(req.SourceType)
	req.Severity = NormaliseSourceType(req.Severity)
	if req.Severity == "" {
		req.Severity = DefaultNCRSeverity
	}
	req.Category = NormaliseSourceType(req.Category)
	if req.Category == "" {
		req.Category = DefaultNCRCategory
	}
	return req
}

// GetNCR loads an NCR of companyID; ErrNCRNotFound for a missing id or an
// NCR of another company.
func (s *Service) GetNCR(ctx context.Context, id, companyID int64) (NonConformanceReport, error) {
	return s.repo.GetNCR(ctx, id, companyID)
}

// ListNCRs returns NCRs filtered by criteria.
func (s *Service) ListNCRs(ctx context.Context, filter ListNCRsFilter) ([]NonConformanceReport, error) {
	return s.repo.ListNCRs(ctx, filter)
}

// UpdateNCR updates an NCR of companyID.
// No HTTP route yet; see Batch C plan.
func (s *Service) UpdateNCR(ctx context.Context, id, companyID int64, req UpdateNCRRequest) (NonConformanceReport, error) {
	if err := req.Validate(); err != nil {
		return NonConformanceReport{}, err
	}
	ncr, err := s.repo.UpdateNCR(ctx, id, companyID, req)
	if err != nil {
		return NonConformanceReport{}, err
	}
	s.record(ctx, req.ActorID, AuditEntityNCR, "update", ncr.ID, nil)
	return ncr, nil
}

// UpdateNCRStatus moves an NCR of companyID along the NCR transition table
// (NextNCRStatus). In one transaction it loads the NCR FOR UPDATE, checks the
// transition, runs the per-target guards, then compare-and-sets the status.
// DISPOSITIONED is refused here (RecordDisposition owns it); setting the
// current status is a no-op.
func (s *Service) UpdateNCRStatus(ctx context.Context, id, companyID int64, status Status, actorID int64) (NonConformanceReport, error) {
	if _, known := ncrTransitions[status]; !known {
		return NonConformanceReport{}, fmt.Errorf("%w: unknown NCR status %s", ErrInvalidTransition, status)
	}
	if status == NCRStatusDispositioned {
		return NonConformanceReport{}, fmt.Errorf("%w: record a disposition to move an NCR to %s", ErrInvalidTransition, status)
	}
	if actorID <= 0 {
		return NonConformanceReport{}, errors.New("qms: actor id required")
	}
	var updated NonConformanceReport
	var from Status
	changed := false
	err := s.repo.WithTx(ctx, func(tx *Repository) error {
		ncr, err := tx.GetNCRForUpdate(ctx, id, companyID)
		if err != nil {
			return err
		}
		if err := NextNCRStatus(ncr.Status, status); err != nil {
			return err
		}
		if ncr.Status == status {
			updated = ncr
			return nil
		}
		if status == NCRStatusClosed {
			for _, guard := range s.closeGuards {
				if err := guard(ctx, tx, ncr); err != nil {
					return err
				}
			}
		}
		from = ncr.Status
		updated, err = tx.UpdateNCRStatus(ctx, id, companyID, ncr.Status, status)
		changed = err == nil
		return err
	})
	if err != nil {
		return NonConformanceReport{}, err
	}
	if changed {
		s.record(ctx, actorID, AuditEntityNCR, "status", id, map[string]any{"from": string(from), "to": string(status)})
	}
	return updated, nil
}

// RecordDisposition records the single disposition of an NCR of
// req.CompanyID and moves it to DISPOSITIONED, in one transaction with the
// NCR row locked. Only an OPEN or UNDER_REVIEW NCR takes a disposition, and
// the approver may be neither its detector nor its creator.
func (s *Service) RecordDisposition(ctx context.Context, req RecordDispositionRequest) (NCRDisposition, error) {
	if err := req.Validate(); err != nil {
		return NCRDisposition{}, err
	}
	var out NCRDisposition
	var from Status
	err := s.repo.WithTx(ctx, func(tx *Repository) error {
		ncr, err := tx.GetNCRForUpdate(ctx, req.NCRID, req.CompanyID)
		if err != nil {
			return err
		}
		switch ncr.Status {
		case NCRStatusOpen, NCRStatusUnderReview:
		case NCRStatusDispositioned:
			return fmt.Errorf("%w: NCR %d", ErrNCRAlreadyDispositioned, ncr.ID)
		default:
			return fmt.Errorf("%w: NCR %d is %s", ErrNCRNotDispositionable, ncr.ID, ncr.Status)
		}
		if req.ApprovedBy == ncr.DetectedBy || req.ApprovedBy == ncr.CreatedBy {
			return fmt.Errorf("%w: user %d on NCR %d", ErrSelfApproval, req.ApprovedBy, ncr.ID)
		}
		out, err = tx.InsertDisposition(ctx, req)
		if err != nil {
			return err
		}
		from = ncr.Status
		_, err = tx.UpdateNCRStatus(ctx, ncr.ID, req.CompanyID, ncr.Status, NCRStatusDispositioned)
		return err
	})
	if err != nil {
		return NCRDisposition{}, err
	}
	// Recorded after WithTx committed: a rolled-back disposition leaves no row.
	s.record(ctx, req.ActorID, AuditEntityNCRDisposition, "disposition", out.ID, map[string]any{
		"ncr_id": req.NCRID, "disposition_type": req.DispositionType, "approved_by": req.ApprovedBy,
		"from": string(from), "to": string(NCRStatusDispositioned),
	})
	return out, nil
}

// CreateCAPA creates a new corrective/preventive action. Its NCR link
// follows ResolveCAPANCRLink: the linked NCR is loaded in req.CompanyID FOR
// SHARE, in the same transaction as the insert, so it cannot be closed
// while the CAPA is linked. An explicit NCRID that does not resolve is
// ErrNCRNotFound and one that is CLOSED or CANCELLED is ErrNCRNotLinkable;
// a link derived from SourceType NCR + SourceID that does not resolve, or
// resolves to a closed or cancelled NCR, leaves ncr_id NULL (logged), like
// the 000145 backfill (plan constraint M3). A linked CAPA with an empty
// source type gets NCR, and an NCR-sourced one without a source id gets the
// NCR id.
func (s *Service) CreateCAPA(ctx context.Context, req CreateCAPARequest) (CorrectiveAction, error) {
	req.SourceType = NormaliseSourceType(req.SourceType)
	ncrID, explicit := ResolveCAPANCRLink(req)
	if explicit && req.SourceType == "" {
		req.SourceType = "NCR"
	}
	if err := req.Validate(); err != nil {
		return CorrectiveAction{}, err
	}
	var capa CorrectiveAction
	err := s.repo.WithTx(ctx, func(tx *Repository) error {
		link := ncrID
		if link != nil {
			ncr, err := tx.GetNCRForShare(ctx, *link, req.CompanyID)
			keep, err := CAPANCRLinkDecision(ncr, err, explicit)
			if err != nil {
				return err
			}
			if !keep {
				slog.Default().Warn("qms: CAPA source NCR not found in company or not open; creating CAPA without NCR link",
					slog.Int64("company_id", req.CompanyID), slog.Int64("source_id", *link), slog.String("ncr_status", string(ncr.Status)))
				link = nil
			}
		}
		in := req
		in.NCRID = link
		if link != nil && in.SourceType == "NCR" && in.SourceID == nil {
			id := *link
			in.SourceID = &id
		}
		var err error
		capa, err = tx.InsertCAPA(ctx, in, s.now().Year())
		return err
	})
	if err != nil {
		return CorrectiveAction{}, err
	}
	var linked any
	if capa.NCRID != nil {
		linked = *capa.NCRID
	}
	s.record(ctx, req.ActorID, AuditEntityCAPA, "create", capa.ID, map[string]any{"number": capa.Number, "company_id": req.CompanyID, "ncr_id": linked})
	return capa, nil
}

// ListCAPAsForNCR lists the CAPAs linked to an NCR of companyID; the NCR
// must belong to the company (ErrNCRNotFound otherwise).
func (s *Service) ListCAPAsForNCR(ctx context.Context, ncrID, companyID int64) ([]CorrectiveAction, error) {
	if _, err := s.repo.GetNCR(ctx, ncrID, companyID); err != nil {
		return nil, err
	}
	return s.repo.ListCAPAsForNCR(ctx, companyID, ncrID)
}

// GetCAPA loads a CAPA of companyID; ErrCAPANotFound otherwise.
func (s *Service) GetCAPA(ctx context.Context, id, companyID int64) (CorrectiveAction, error) {
	return s.repo.GetCAPA(ctx, id, companyID)
}

// ListCAPAs returns CAPAs filtered by criteria.
func (s *Service) ListCAPAs(ctx context.Context, filter ListCAPAsFilter) ([]CorrectiveAction, error) {
	return s.repo.ListCAPAs(ctx, filter)
}

// UpdateCAPAStatus moves a CAPA of companyID along the CAPA transition
// table (NextCAPAStatus) with a compare-and-set on the status read. EFFECTIVE
// is refused here (VerifyCAPA owns it); setting the current status is a
// no-op.
func (s *Service) UpdateCAPAStatus(ctx context.Context, id, companyID int64, status Status, actorID int64) (CorrectiveAction, error) {
	if _, known := capaTransitions[status]; !known {
		return CorrectiveAction{}, fmt.Errorf("%w: unknown CAPA status %s", ErrInvalidTransition, status)
	}
	if status == CAPAStatusEffective {
		return CorrectiveAction{}, fmt.Errorf("%w: use verify to mark a CAPA %s", ErrInvalidTransition, status)
	}
	if actorID <= 0 {
		return CorrectiveAction{}, errors.New("qms: actor id required")
	}
	capa, err := s.repo.GetCAPA(ctx, id, companyID)
	if err != nil {
		return CorrectiveAction{}, err
	}
	if err := NextCAPAStatus(capa.Status, status); err != nil {
		return CorrectiveAction{}, err
	}
	if capa.Status == status {
		return capa, nil
	}
	updated, err := s.repo.UpdateCAPAStatus(ctx, id, companyID, capa.Status, status)
	if err != nil {
		return CorrectiveAction{}, err
	}
	s.record(ctx, actorID, AuditEntityCAPA, "status", id, map[string]any{"from": string(capa.Status), "to": string(status)})
	return updated, nil
}

// VerifyCAPA records the effectiveness verification of a VERIFYING CAPA of
// companyID and moves it to EFFECTIVE. The CAPA owner cannot verify it
// (ErrSelfVerification); the route holding qms.capa.verify is the only
// caller.
func (s *Service) VerifyCAPA(ctx context.Context, id, companyID, actorID int64, result string) (CorrectiveAction, error) {
	result = strings.TrimSpace(result)
	if result == "" {
		return CorrectiveAction{}, ErrVerificationResultRequired
	}
	if actorID <= 0 {
		return CorrectiveAction{}, errors.New("qms: actor id required")
	}
	capa, err := s.repo.GetCAPA(ctx, id, companyID)
	if err != nil {
		return CorrectiveAction{}, err
	}
	if capa.Status != CAPAStatusVerifying {
		return CorrectiveAction{}, fmt.Errorf("%w: only a %s CAPA can be verified, CAPA %d is %s", ErrInvalidTransition, CAPAStatusVerifying, id, capa.Status)
	}
	if actorID == capa.OwnerID {
		return CorrectiveAction{}, fmt.Errorf("%w: user %d on CAPA %d", ErrSelfVerification, actorID, id)
	}
	verified, err := s.repo.VerifyCAPA(ctx, id, companyID, result)
	if err != nil {
		return CorrectiveAction{}, err
	}
	s.record(ctx, actorID, AuditEntityCAPA, "verify", id, map[string]any{"from": string(capa.Status), "to": string(CAPAStatusEffective)})
	return verified, nil
}

// CreateAudit creates a new audit.
func (s *Service) CreateAudit(ctx context.Context, req CreateAuditRequest) (Audit, error) {
	if err := req.Validate(); err != nil {
		return Audit{}, err
	}

	audit, err := s.repo.InsertAudit(ctx, req, s.now().Year())
	if err != nil {
		return Audit{}, err
	}
	s.record(ctx, req.ActorID, AuditEntityAudit, "create", audit.ID, map[string]any{"number": audit.Number, "company_id": req.CompanyID})
	return audit, nil
}

// GetAudit loads an audit of companyID; ErrAuditNotFound otherwise.
func (s *Service) GetAudit(ctx context.Context, id, companyID int64) (Audit, error) {
	return s.repo.GetAudit(ctx, id, companyID)
}

// ListAudits returns audits filtered by criteria.
func (s *Service) ListAudits(ctx context.Context, companyID int64, status *Status, auditType string, limit, offset int) ([]Audit, error) {
	return s.repo.ListAudits(ctx, companyID, status, auditType, limit, offset)
}

// ============================================================================

// AddFinding adds a finding to an audit of req.CompanyID.
func (s *Service) AddFinding(ctx context.Context, req CreateFindingRequest) (AuditFinding, error) {
	if err := req.Validate(); err != nil {
		return AuditFinding{}, err
	}
	if _, err := s.repo.GetAudit(ctx, req.AuditID, req.CompanyID); err != nil {
		return AuditFinding{}, err
	}
	finding, err := s.repo.InsertFinding(ctx, req)
	if err != nil {
		return AuditFinding{}, err
	}
	s.record(ctx, req.ActorID, AuditEntityAuditFinding, "create", finding.ID, map[string]any{"audit_id": req.AuditID})
	return finding, nil
}

// GetFinding loads a finding whose audit belongs to companyID;
// ErrFindingNotFound otherwise.
func (s *Service) GetFinding(ctx context.Context, id, companyID int64) (AuditFinding, error) {
	return s.repo.GetFinding(ctx, id, companyID)
}

// GetFindings returns the findings of an audit of companyID.
func (s *Service) GetFindings(ctx context.Context, auditID, companyID int64) ([]AuditFinding, error) {
	return s.repo.GetFindings(ctx, auditID, companyID)
}

// supplierVisible returns ErrSupplierNotFound unless the supplier is shared
// (no company) or belongs to companyID.
func (s *Service) supplierVisible(ctx context.Context, supplierID, companyID int64) error {
	ok, err := s.repo.SupplierVisibleToCompany(ctx, supplierID, companyID)
	if err != nil {
		return fmt.Errorf("qms: check supplier: %w", err)
	}
	if !ok {
		return ErrSupplierNotFound
	}
	return nil
}

// CreateSupplierQuality creates a supplier quality record for a supplier
// visible to req.CompanyID.
func (s *Service) CreateSupplierQuality(ctx context.Context, req CreateSupplierQualityRequest) (SupplierQuality, error) {
	if err := req.Validate(); err != nil {
		return SupplierQuality{}, err
	}
	if err := s.supplierVisible(ctx, req.SupplierID, req.CompanyID); err != nil {
		return SupplierQuality{}, err
	}
	sq, err := s.repo.InsertSupplierQuality(ctx, req)
	if err != nil {
		return SupplierQuality{}, err
	}
	s.record(ctx, req.ActorID, AuditEntitySupplierQuality, "create", sq.ID, map[string]any{"supplier_id": req.SupplierID, "company_id": req.CompanyID})
	return sq, nil
}

// GetSupplierQuality loads a supplier quality record of companyID;
// ErrSupplierQualityNotFound otherwise.
func (s *Service) GetSupplierQuality(ctx context.Context, id, companyID int64) (SupplierQuality, error) {
	return s.repo.GetSupplierQuality(ctx, id, companyID)
}

// ListSupplierQuality returns supplier quality records.
func (s *Service) ListSupplierQuality(ctx context.Context, companyID int64, status *Status, limit, offset int) ([]SupplierQuality, error) {
	return s.repo.ListSupplierQuality(ctx, companyID, status, limit, offset)
}

// CreateSupplierAudit creates a supplier audit for a supplier visible to
// req.CompanyID.
// No HTTP route yet; see Batch C plan.
func (s *Service) CreateSupplierAudit(ctx context.Context, req CreateSupplierAuditRequest) (SupplierAudit, error) {
	if err := req.Validate(); err != nil {
		return SupplierAudit{}, err
	}
	if err := s.supplierVisible(ctx, req.SupplierID, req.CompanyID); err != nil {
		return SupplierAudit{}, err
	}
	sa, err := s.repo.InsertSupplierAudit(ctx, req)
	if err != nil {
		return SupplierAudit{}, err
	}
	s.record(ctx, req.ActorID, AuditEntitySupplierAudit, "create", sa.ID, map[string]any{"supplier_id": req.SupplierID, "company_id": req.CompanyID})
	return sa, nil
}

// CreateQualityObjective creates a quality objective.
// No HTTP route yet; see Batch C plan.
func (s *Service) CreateQualityObjective(ctx context.Context, req CreateQualityObjectiveRequest) (QualityObjective, error) {
	if err := req.Validate(); err != nil {
		return QualityObjective{}, err
	}
	obj, err := s.repo.InsertQualityObjective(ctx, req)
	if err != nil {
		return QualityObjective{}, err
	}
	s.record(ctx, req.ActorID, AuditEntityQualityObjective, "create", obj.ID, map[string]any{"company_id": req.CompanyID})
	return obj, nil
}

// RecordMeasurement records a measurement for a quality objective of
// req.CompanyID.
// No HTTP route yet; see Batch C plan.
func (s *Service) RecordMeasurement(ctx context.Context, req RecordMeasurementRequest) (QualityObjectiveMeasurement, error) {
	if err := req.Validate(); err != nil {
		return QualityObjectiveMeasurement{}, err
	}
	if _, err := s.repo.GetQualityObjective(ctx, req.ObjectiveID, req.CompanyID); err != nil {
		return QualityObjectiveMeasurement{}, err
	}
	m, err := s.repo.InsertMeasurement(ctx, req)
	if err != nil {
		return QualityObjectiveMeasurement{}, err
	}
	s.record(ctx, req.ActorID, AuditEntityQualityObjective, "measure", req.ObjectiveID, map[string]any{"measurement_id": m.ID, "value": req.Value})
	return m, nil
}

// GetMeasurements returns measurements for an objective of companyID.
func (s *Service) GetMeasurements(ctx context.Context, objectiveID, companyID int64, limit int) ([]QualityObjectiveMeasurement, error) {
	return s.repo.GetMeasurements(ctx, objectiveID, companyID, limit)
}

// UpdateNCRRequest defines the payload for updating an NCR.
type UpdateNCRRequest struct {
	Title              string
	Description        string
	Category           string
	Severity           string
	ResponsiblePartyID *int64
	AssignedTo         *int64
	TargetClosureDate  *time.Time
	RootCause          string
	ContainmentAction  string
	ActorID            int64
}

func (r UpdateNCRRequest) Validate() error {
	if r.ActorID <= 0 {
		return errors.New("qms: actor id required")
	}
	return nil
}

// RecordDispositionRequest defines the payload for recording a disposition.
type RecordDispositionRequest struct {
	CompanyID       int64
	NCRID           int64
	DispositionType string
	Description     string
	ApprovedBy      int64
	ActorID         int64
}

func (r RecordDispositionRequest) Validate() error {
	if r.NCRID <= 0 {
		return errors.New("qms: ncr id required")
	}
	if strings.TrimSpace(r.DispositionType) == "" {
		return errors.New("qms: disposition type required")
	}
	if !slices.Contains(DispositionTypes, r.DispositionType) {
		return fmt.Errorf("%w: %s", ErrInvalidDispositionType, r.DispositionType)
	}
	if r.ApprovedBy <= 0 {
		return errors.New("qms: approved by required")
	}
	if r.ActorID <= 0 {
		return errors.New("qms: actor id required")
	}
	return nil
}

// CreateFindingRequest defines the payload for creating an audit finding.
type CreateFindingRequest struct {
	CompanyID       int64
	AuditID         int64
	Category        string
	Clause          string
	Description     string
	Evidence        string
	Requirement     string
	RiskLevel       string
	AssignedTo      *int64
	ResponseDueDate *time.Time
	ActorID         int64
}

func (r CreateFindingRequest) Validate() error {
	if r.AuditID <= 0 {
		return errors.New("qms: audit id required")
	}
	if strings.TrimSpace(r.Category) == "" {
		return errors.New("qms: category required")
	}
	if strings.TrimSpace(r.Description) == "" {
		return errors.New("qms: description required")
	}
	if r.ActorID <= 0 {
		return errors.New("qms: actor id required")
	}
	return nil
}

// CreateSupplierQualityRequest defines the payload for creating supplier quality.
type CreateSupplierQualityRequest struct {
	CompanyID     int64
	SupplierID    int64
	Status        Status
	QualityRating float64
	RiskLevel     string
	ApprovedDate  *time.Time
	ExpiryDate    *time.Time
	Notes         string
	ActorID       int64
}

func (r CreateSupplierQualityRequest) Validate() error {
	if r.CompanyID <= 0 {
		return errors.New("qms: company id required")
	}
	if r.SupplierID <= 0 {
		return errors.New("qms: supplier id required")
	}
	if r.ActorID <= 0 {
		return errors.New("qms: actor id required")
	}
	if math.IsNaN(r.QualityRating) || r.QualityRating < 0 || r.QualityRating > 100 {
		return invalidf("Quality rating must be a number between 0 and 100.")
	}
	return nil
}

// CreateSupplierAuditRequest defines the payload for creating a supplier audit.
type CreateSupplierAuditRequest struct {
	CompanyID     int64
	SupplierID    int64
	AuditType     string
	Standard      string
	PlannedDate   *time.Time
	LeadAuditorID int64
	ActorID       int64
}

func (r CreateSupplierAuditRequest) Validate() error {
	if r.CompanyID <= 0 {
		return errors.New("qms: company id required")
	}
	if r.SupplierID <= 0 {
		return errors.New("qms: supplier id required")
	}
	if r.LeadAuditorID <= 0 {
		return errors.New("qms: lead auditor id required")
	}
	if r.ActorID <= 0 {
		return errors.New("qms: actor id required")
	}
	return nil
}

// CreateQualityObjectiveRequest defines the payload for creating a quality objective.
type CreateQualityObjectiveRequest struct {
	CompanyID   int64
	Name        string
	Description string
	MetricType  string
	TargetValue float64
	Unit        string
	Frequency   string
	OwnerID     int64
	StartDate   time.Time
	EndDate     *time.Time
	ActorID     int64
}

func (r CreateQualityObjectiveRequest) Validate() error {
	if r.CompanyID <= 0 {
		return errors.New("qms: company id required")
	}
	if strings.TrimSpace(r.Name) == "" {
		return errors.New("qms: name required")
	}
	if strings.TrimSpace(r.MetricType) == "" {
		return errors.New("qms: metric type required")
	}
	if r.OwnerID <= 0 {
		return errors.New("qms: owner id required")
	}
	if r.ActorID <= 0 {
		return errors.New("qms: actor id required")
	}
	return nil
}

// RecordMeasurementRequest defines the payload for recording a measurement.
type RecordMeasurementRequest struct {
	CompanyID       int64
	ObjectiveID     int64
	Value           float64
	MeasurementDate time.Time
	Notes           string
	RecordedBy      int64
	ActorID         int64
}

func (r RecordMeasurementRequest) Validate() error {
	if r.ObjectiveID <= 0 {
		return errors.New("qms: objective id required")
	}
	if r.RecordedBy <= 0 {
		return errors.New("qms: recorded by required")
	}
	if r.ActorID <= 0 {
		return errors.New("qms: actor id required")
	}
	return nil
}

// =============================================================================
// Inspections
// =============================================================================

// CreateInspection creates a new quality inspection.
func (s *Service) CreateInspection(ctx context.Context, req CreateInspectionRequest) (Inspection, error) {
	if err := req.Validate(); err != nil {
		return Inspection{}, err
	}
	insp, err := s.repo.InsertInspection(ctx, req)
	if err != nil {
		return Inspection{}, err
	}
	s.record(ctx, req.ActorID, AuditEntityInspection, "create", insp.ID, map[string]any{"company_id": req.CompanyID, "reference_module": req.ReferenceModule})
	return insp, nil
}

// CreateInspectionPlan creates a new inspection plan.
func (s *Service) CreateInspectionPlan(ctx context.Context, req CreateInspectionPlanRequest) (InspectionPlan, error) {
	if err := req.Validate(); err != nil {
		return InspectionPlan{}, err
	}
	plan, err := s.repo.InsertInspectionPlan(ctx, req)
	if err != nil {
		return InspectionPlan{}, err
	}
	s.record(ctx, req.ActorID, AuditEntityInspectionPlan, "create", plan.ID, map[string]any{"company_id": req.CompanyID, "reference_module": req.ReferenceModule})
	return plan, nil
}

// GetInspection retrieves an inspection of companyID; ErrInspectionNotFound
// otherwise.
func (s *Service) GetInspection(ctx context.Context, id, companyID int64) (Inspection, error) {
	return s.repo.GetInspection(ctx, id, companyID)
}

// ListInspections retrieves a page of inspections.
func (s *Service) ListInspections(ctx context.Context, companyID int64, status, refModule string, limit, offset int32) ([]sqlc.ListQMSInspectionsRow, error) {
	return s.repo.ListInspections(ctx, companyID, status, refModule, limit, offset)
}

// UpdateInspectionStatus transitions the state of an inspection of companyID
// on behalf of actorID.
// No HTTP route yet; see Batch C plan.
func (s *Service) UpdateInspectionStatus(ctx context.Context, id, companyID int64, status string, actorID int64) error {
	if actorID <= 0 {
		return errors.New("qms: actor id required")
	}
	current, err := s.repo.GetInspection(ctx, id, companyID)
	if err != nil {
		return err
	}
	var startedAt, completedAt *time.Time
	now := s.now()

	switch status {
	case "IN_PROGRESS":
		startedAt = &now
	case "PASSED", "FAILED":
		completedAt = &now
	}

	if err := s.repo.UpdateInspectionStatus(ctx, id, companyID, status, startedAt, completedAt); err != nil {
		return err
	}
	s.record(ctx, actorID, AuditEntityInspection, "status", id, map[string]any{"from": current.Status, "to": status})
	return nil
}

// InspectionStatusPassed and InspectionStatusHold are the outcomes of a
// results post.
const (
	InspectionStatusPassed = "PASSED"
	InspectionStatusHold   = "HOLD"
)

// inspectionNCRCategory is the category of the NCR a failed inspection
// raises.
const inspectionNCRCategory = "PRODUCT"

// RecordInspectionResults records the results of an open (PLANNED or
// IN_PROGRESS) inspection of companyID in one transaction with the
// inspection row locked. When every result conforms the inspection becomes
// PASSED with completed_at set. Otherwise it becomes HOLD, an ACTIVE
// qms_holds row is raised on InspectionHoldTarget (a PRODUCT hold takes
// product_id = reference id, and the product must be visible to the company,
// ErrProductNotFound otherwise, which fails the whole post), and an OPEN MAJOR
// NCR (source INSPECTION, detected by actorID) is numbered in the NCR series.
// ErrInspectionNotOpen for any other status. The audit events (inspection
// results, hold create, NCR create) are written after commit.
func (s *Service) RecordInspectionResults(ctx context.Context, inspectionID, companyID int64, results []InspectionResultInput, actorID int64) (Inspection, error) {
	if companyID <= 0 {
		return Inspection{}, errors.New("qms: company id required")
	}
	if actorID <= 0 {
		return Inspection{}, errors.New("qms: actor id required")
	}
	if err := ValidateInspectionResults(results); err != nil {
		return Inspection{}, err
	}
	return s.recordResults(ctx, inspectionID, companyID, actorID, func(_ *Repository, insp Inspection) ([]InspectionResultInput, error) {
		if insp.PlanID != 0 {
			return nil, refuse("Pemeriksaan ini mengikuti rencananya; isi hasil setiap kriteria / This inspection follows its plan; enter a result for each criterion")
		}
		return results, nil
	})
}

// recordResults records what read makes of the results, once the inspection is locked. One that names its goods holds or
// releases them, and leads to a decision about them; any other puts its document on hold and raises an NCR.
func (s *Service) recordResults(ctx context.Context, inspectionID, companyID, actorID int64, read func(*Repository, Inspection) ([]InspectionResultInput, error)) (Inspection, error) {
	now := s.now()
	var (
		out     Inspection
		results []InspectionResultInput
		pass    bool
		from    string
		hold    CreateQualityHoldRequest
		holdID  int64
		ncr     NonConformanceReport
	)
	err := s.repo.WithTx(ctx, func(tx *Repository) error {
		insp, err := tx.GetInspectionForUpdate(ctx, inspectionID, companyID)
		if err != nil {
			return err
		}
		if insp.Status != "PLANNED" && insp.Status != "IN_PROGRESS" {
			return fmt.Errorf("%w: inspection %d is %s", ErrInspectionNotOpen, insp.ID, insp.Status)
		}
		if results, err = read(tx, insp); err != nil {
			return err
		}
		pass, from = InspectionPassed(results), insp.Status
		for _, res := range results {
			if _, err := tx.InsertInspectionResult(ctx, insp.CompanyID, insp.ID, actorID, res); err != nil {
				return err
			}
		}
		if insp.Quantity != "" {
			if holdID, err = s.goodsInspected(ctx, tx, insp, actorID, results); err != nil {
				return err
			}
		}
		switch {
		case pass:
			err = tx.CompleteInspection(ctx, insp.ID, companyID, InspectionStatusPassed, &now, actorID)
		case insp.Quantity != "":
			err = tx.CompleteInspection(ctx, insp.ID, companyID, InspectionStatusHold, nil, actorID)
		default:
			module, refID := InspectionHoldTarget(insp.ReferenceModule, insp.ReferenceID, insp.ID)
			hold = CreateQualityHoldRequest{
				CompanyID:       companyID,
				ReferenceModule: module,
				ReferenceID:     refID,
				Reason:          fmt.Sprintf("Inspection %d failed", insp.ID),
				ActorID:         actorID,
			}
			if module == HoldModuleProduct {
				productID := refID
				hold.ProductID = &productID
				ok, err := tx.ProductVisibleToCompany(ctx, productID, companyID)
				if err != nil {
					return fmt.Errorf("qms: check product: %w", err)
				}
				if !ok {
					return ErrProductNotFound
				}
			}
			if holdID, err = tx.InsertQualityHold(ctx, hold); err != nil {
				return fmt.Errorf("qms: insert inspection hold: %w", err)
			}
			sourceID := insp.ID
			req := normaliseNCRRequest(CreateNCRRequest{
				CompanyID:   companyID,
				Title:       fmt.Sprintf("Inspection %d failed: %s", insp.ID, FirstNonConforming(results)),
				Description: fmt.Sprintf("Raised by the failed results of inspection %d (%s).", insp.ID, insp.Name),
				SourceType:  "INSPECTION",
				SourceID:    &sourceID,
				Category:    inspectionNCRCategory,
				Severity:    "MAJOR",
				DetectedBy:  actorID,
				ActorID:     actorID,
			})
			if err := req.Validate(); err != nil {
				return err
			}
			ncrID, err := tx.insertNCRWithRetry(ctx, tx.tx, req, now.Year())
			if err != nil {
				return err
			}
			if ncr, err = tx.GetNCR(ctx, ncrID, companyID); err != nil {
				return err
			}
			if err := tx.CompleteInspection(ctx, insp.ID, companyID, InspectionStatusHold, nil, actorID); err != nil {
				return err
			}
		}
		if err != nil {
			return err
		}
		out, err = tx.GetInspection(ctx, insp.ID, companyID)
		return err
	})
	if err != nil {
		return Inspection{}, err
	}

	// Recorded after WithTx committed: a rolled-back post leaves no audit row.
	meta := map[string]any{"pass": pass, "from": from, "to": out.Status, "results": len(results)}
	if holdID != 0 {
		meta["hold_id"] = holdID
	}
	if ncr.ID != 0 {
		meta["ncr_id"] = ncr.ID
		s.record(ctx, actorID, AuditEntityHold, "create", holdID, map[string]any{
			"company_id": companyID, "reference_module": hold.ReferenceModule, "reference_id": hold.ReferenceID, "inspection_id": out.ID,
		})
		s.record(ctx, actorID, AuditEntityNCR, "create", ncr.ID, map[string]any{
			"number": ncr.Number, "company_id": companyID, "inspection_id": out.ID,
		})
	}
	s.record(ctx, actorID, AuditEntityInspection, "results", out.ID, meta)
	return out, nil
}

// ListInspectionResults lists the results of an inspection of companyID.
func (s *Service) ListInspectionResults(ctx context.Context, inspectionID, companyID int64) ([]InspectionResult, error) {
	return s.repo.ListInspectionResults(ctx, inspectionID, companyID)
}

// =============================================================================
// Customer Complaints
// =============================================================================

// CreateComplaint creates a new customer complaint.
func (s *Service) CreateComplaint(ctx context.Context, req CreateComplaintRequest) (CustomerComplaint, error) {
	if err := req.Validate(); err != nil {
		return CustomerComplaint{}, err
	}

	complaint, err := s.repo.InsertComplaint(ctx, req, s.now().Year())
	if err != nil {
		return CustomerComplaint{}, err
	}
	meta := map[string]any{"number": complaint.ComplaintNumber, "company_id": req.CompanyID}
	if req.AssignedTo != nil {
		meta["assigned_to"] = *req.AssignedTo
	}
	s.record(ctx, req.ActorID, AuditEntityComplaint, "create", complaint.ID, meta)
	return complaint, nil
}

// GetComplaint retrieves a complaint of companyID; ErrComplaintNotFound
// otherwise.
func (s *Service) GetComplaint(ctx context.Context, id, companyID int64) (CustomerComplaint, error) {
	return s.repo.GetComplaint(ctx, id, companyID)
}

// ListComplaints retrieves a page of complaints.
func (s *Service) ListComplaints(ctx context.Context, companyID int64, status, severity string, customerID *int64, limit, offset int32) ([]CustomerComplaint, error) {
	return s.repo.ListComplaints(ctx, companyID, status, severity, customerID, limit, offset)
}

// =============================================================================
// Holds & Plans
// =============================================================================

// CreateQualityHold records an ACTIVE hold. The reference module is
// normalised (NormaliseHoldModule), so MRP producers sending "MRP" land as
// WORK_ORDER. A PRODUCT hold takes ProductID = ReferenceID when unset and
// refuses a different ProductID (ValidateHoldScope, ErrInvalidHoldScope).
// Every hold's scope is checked against the company:
//   - ProductID (any module) must be visible to it (ErrProductNotFound);
//   - WarehouseID must be one of its warehouses, through branches.company_id
//     (ErrWarehouseNotFound);
//   - LotID needs a ProductID, must sit in one of its warehouses
//     (ErrLotNotFound), and must be a lot of that product and, when
//     WarehouseID is set, of that warehouse (ErrInvalidHoldScope).
func (s *Service) CreateQualityHold(ctx context.Context, req CreateQualityHoldRequest) (QualityHold, error) {
	if req.CompanyID <= 0 {
		return QualityHold{}, errors.New("qms: company id required")
	}
	req.ReferenceModule = NormaliseHoldModule(req.ReferenceModule)
	if req.ReferenceModule == "" {
		return QualityHold{}, errors.New("qms: reference module required")
	}
	if req.ReferenceID <= 0 {
		return QualityHold{}, errors.New("qms: reference id required")
	}
	if req.ActorID <= 0 {
		return QualityHold{}, errors.New("qms: actor id required")
	}
	if req.ReferenceModule == HoldModuleProduct && req.ProductID == nil {
		productID := req.ReferenceID
		req.ProductID = &productID
	}
	if err := ValidateHoldScope(req); err != nil {
		return QualityHold{}, err
	}
	if err := s.checkHoldScope(ctx, req); err != nil {
		return QualityHold{}, err
	}

	id, err := s.repo.InsertQualityHold(ctx, req)
	if err != nil {
		return QualityHold{}, err
	}
	s.record(ctx, req.ActorID, AuditEntityHold, "create", id, map[string]any{"company_id": req.CompanyID, "reference_module": req.ReferenceModule, "reference_id": req.ReferenceID})

	return QualityHold{
		ID:              id,
		CompanyID:       req.CompanyID,
		ReferenceModule: req.ReferenceModule,
		ReferenceID:     req.ReferenceID,
		Reason:          req.Reason,
		Status:          "ACTIVE",
		CreatedBy:       req.ActorID,
		CreatedAt:       s.now(),
	}, nil
}

// checkHoldScope checks a hold's product, warehouse and lot against its
// company (see CreateQualityHold).
func (s *Service) checkHoldScope(ctx context.Context, req CreateQualityHoldRequest) error {
	if req.ProductID != nil {
		ok, err := s.repo.ProductVisibleToCompany(ctx, *req.ProductID, req.CompanyID)
		if err != nil {
			return fmt.Errorf("qms: check product: %w", err)
		}
		if !ok {
			return ErrProductNotFound
		}
	}
	if req.WarehouseID != nil {
		ok, err := s.repo.WarehouseInCompany(ctx, *req.WarehouseID, req.CompanyID)
		if err != nil {
			return fmt.Errorf("qms: check warehouse: %w", err)
		}
		if !ok {
			return ErrWarehouseNotFound
		}
	}
	if req.LotID != nil {
		lotProduct, lotWarehouse, found, err := s.repo.LotInCompany(ctx, *req.LotID, req.CompanyID)
		if err != nil {
			return fmt.Errorf("qms: check lot: %w", err)
		}
		if !found {
			return ErrLotNotFound
		}
		if lotProduct != *req.ProductID {
			return fmt.Errorf("%w: lot %d is not a lot of product %d", ErrInvalidHoldScope, *req.LotID, *req.ProductID)
		}
		if req.WarehouseID != nil && lotWarehouse != *req.WarehouseID {
			return fmt.Errorf("%w: lot %d is not in warehouse %d", ErrInvalidHoldScope, *req.LotID, *req.WarehouseID)
		}
	}
	return nil
}

// ListQualityHolds lists the company's holds (newest first, at most 200).
// module is normalised (NormaliseHoldModule) when set; referenceID nil = any.
func (s *Service) ListQualityHolds(ctx context.Context, companyID int64, module string, referenceID *int64) ([]QualityHold, error) {
	if companyID <= 0 {
		return nil, errors.New("qms: company id required")
	}
	if strings.TrimSpace(module) != "" {
		module = NormaliseHoldModule(module)
	}
	return s.repo.ListQualityHolds(ctx, companyID, module, referenceID, 200)
}

// ReleaseQualityHold releases an ACTIVE hold of companyID and audits it
// (qms_hold/release). ErrHoldNotFound when the hold is unknown, belongs to
// another company or is already released. Goods that failed an inspection are let
// go by somebody else than whoever inspected them, see MayRelease, and with that
// the inspection is closed.
func (s *Service) ReleaseQualityHold(ctx context.Context, id, companyID, actorID int64) error {
	if id <= 0 || companyID <= 0 || actorID <= 0 {
		return errors.New("qms: invalid arguments for release hold")
	}
	if err := s.MayRelease(ctx, id, companyID, actorID); err != nil {
		return err
	}
	if err := s.repo.WithTx(ctx, func(tx *Repository) error {
		if err := tx.ReleaseQualityHold(ctx, id, companyID, actorID); err != nil {
			return err
		}
		return tx.queries.CloseFailedInspection(ctx, sqlc.CloseFailedInspectionParams{HoldID: id, CompanyID: companyID, ActorID: actorID})
	}); err != nil {
		return err
	}
	s.record(ctx, actorID, AuditEntityHold, "release", id, map[string]any{"company_id": companyID})
	return nil
}

// MayRelease refuses to let goods of an inspection go before anybody has made it
// (ErrHoldOfInspection), and to whoever has made it (ErrOwnInspection). Any other
// hold can be released.
func (s *Service) MayRelease(ctx context.Context, holdID, companyID, actorID int64) error {
	of, err := s.repo.queries.InspectionOfHold(ctx, sqlc.InspectionOfHoldParams{HoldID: holdID, CompanyID: companyID, UserID: actorID})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return nil
	case err != nil:
		return err
	case of.Status == "PLANNED" || of.Status == "IN_PROGRESS":
		return ErrHoldOfInspection
	case of.InspectedIt:
		return ErrOwnInspection
	}
	return nil
}

// LotToHold finds a lot of the company by its number, in warehouseID unless it is 0.
func (s *Service) LotToHold(ctx context.Context, companyID, productID, warehouseID int64, number string) (int64, error) {
	return s.repo.LotToHold(ctx, companyID, productID, warehouseID, number)
}

// HeldGoods implements inventory.HoldChecker.
func (s *Service) HeldGoods(ctx context.Context, tx pgx.Tx, productID, warehouseID, destination int64) ([]inventory.HeldGoods, error) {
	return s.repo.HeldGoods(ctx, tx, productID, warehouseID, destination)
}

// ActiveHoldForReference implements inventory.HoldChecker: it reports the
// active hold on (module, referenceID) in companyID. With tx nil the query
// runs on the pool; "no hold" is (0, "", nil).
func (s *Service) ActiveHoldForReference(ctx context.Context, tx pgx.Tx, companyID int64, module string, referenceID int64) (int64, string, error) {
	return s.repo.ActiveHoldForReference(ctx, tx, companyID, module, referenceID)
}

// =============================================================================
// Advanced QMS (SPC, ATE, LIMS)
// =============================================================================

// CreateSPCChart creates a new SPC Chart for statistical process control on
// behalf of actorID.
func (s *Service) CreateSPCChart(ctx context.Context, chart SPCChart, actorID int64) (SPCChart, error) {
	if err := chart.Validate(); err != nil {
		return SPCChart{}, err
	}

	// Default values if not specified
	if chart.SampleIntervalMin <= 0 {
		chart.SampleIntervalMin = 60 // 1 hour
	}

	saved, err := s.repo.InsertSPCChart(ctx, chart)
	if err != nil {
		return SPCChart{}, err
	}
	s.record(ctx, actorID, AuditEntitySPCChart, "create", saved.ID, map[string]any{"company_id": chart.CompanyID})
	return saved, nil
}

// RecordSPCSample records a data point on an SPC chart of companyID; a chart
// of another company is ErrSPCChartNotFound.
func (s *Service) RecordSPCSample(ctx context.Context, companyID int64, sample SPCSample) (SPCSample, error) {
	if sample.ChartID <= 0 {
		return SPCSample{}, invalidf("Chart ID is required.")
	}
	if err := validateSPCValue("Value", sample.Value); err != nil {
		return SPCSample{}, err
	}
	// 1. Fetch the corresponding chart
	chart, err := s.repo.GetSPCChart(ctx, sample.ChartID, companyID)
	if err != nil {
		return SPCSample{}, fmt.Errorf("qms: failed to fetch SPC chart: %w", err)
	}

	// 2. Business Logic: evaluate if the sample is out of control limits (outlier)
	if sample.Value > chart.UCL || sample.Value < chart.LCL {
		sample.IsOutlier = true
		sample.Notes = fmt.Sprintf("OUT OF CONTROL LIMITS: Value %f is outside [%f, %f]. %s",
			sample.Value, chart.LCL, chart.UCL, sample.Notes)
	} else if sample.Value > chart.UWL || sample.Value < chart.LWL {
		// Not an outlier, but a warning
		sample.Notes = fmt.Sprintf("WARNING: Value %f is outside warning limits [%f, %f]. %s",
			sample.Value, chart.LWL, chart.UWL, sample.Notes)
	}

	if sample.SampledAt.IsZero() {
		sample.SampledAt = s.now()
	}

	// 3. Save to repository
	saved, err := s.repo.InsertSPCSample(ctx, sample)
	if err != nil {
		return SPCSample{}, err
	}
	s.record(ctx, sample.OperatorID, AuditEntitySPCSample, "create", saved.ID, map[string]any{"chart_id": sample.ChartID, "is_outlier": sample.IsOutlier})

	return saved, nil
}

// RegisterATEIntegration registers a new automated test equipment
func (s *Service) RegisterATEIntegration(ctx context.Context, ate ATEIntegration, actorID int64) (ATEIntegration, error) {
	if ate.EquipmentName == "" {
		return ATEIntegration{}, invalidf("Equipment name is required.")
	}
	if ate.Status == "" {
		ate.Status = "ONLINE"
	}
	saved, err := s.repo.InsertATEIntegration(ctx, ate)
	if err != nil {
		return ATEIntegration{}, err
	}
	s.record(ctx, actorID, AuditEntityATE, "create", saved.ID, map[string]any{"company_id": ate.CompanyID, "name": ate.EquipmentName})
	return saved, nil
}

// RecordATETestResult records a result for ATE equipment of
// result.CompanyID on behalf of actorID; equipment of another company is
// ErrATENotFound.
func (s *Service) RecordATETestResult(ctx context.Context, result ATETestResult, actorID int64) (ATETestResult, error) {
	if result.EquipmentID <= 0 {
		return ATETestResult{}, invalidf("Equipment ID is required.")
	}
	equipment, err := s.repo.GetATEIntegration(ctx, result.EquipmentID, result.CompanyID)
	if err != nil {
		return ATETestResult{}, fmt.Errorf("qms: failed to fetch ATE equipment: %w", err)
	}
	if equipment.CompanyID != result.CompanyID {
		return ATETestResult{}, ErrATENotFound
	}
	if result.TestedAt.IsZero() {
		result.TestedAt = s.now()
	}

	saved, err := s.repo.InsertATETestResult(ctx, result)
	if err != nil {
		return ATETestResult{}, err
	}
	s.record(ctx, actorID, AuditEntityATEResult, "create", saved.ID, map[string]any{"equipment_id": result.EquipmentID, "pass": result.Pass})

	return saved, nil
}

// LogLabSample registers a new sample into the Laboratory Information Management System (LIMS)
func (s *Service) LogLabSample(ctx context.Context, sample LabSample) (LabSample, error) {
	if sample.SampleNumber == "" {
		return LabSample{}, invalidf("Sample number is required.")
	}
	if sample.Status == "" {
		sample.Status = "LOGGED"
	}
	if sample.CollectedAt.IsZero() {
		sample.CollectedAt = s.now()
	}
	saved, err := s.repo.InsertLabSample(ctx, sample)
	if err != nil {
		return LabSample{}, err
	}
	s.record(ctx, sample.CollectedBy, AuditEntityLabSample, "create", saved.ID, map[string]any{"company_id": sample.CompanyID, "sample_number": sample.SampleNumber})
	return saved, nil
}

// RecordLabTest records a test run against a LabSample of companyID; a sample
// of another company is ErrLabSampleNotFound.
func (s *Service) RecordLabTest(ctx context.Context, companyID int64, test LabTest) (LabTest, error) {
	if test.SampleID <= 0 {
		return LabTest{}, invalidf("Sample ID is required.")
	}
	if test.TestedAt.IsZero() {
		test.TestedAt = s.now()
	}

	// Ensure the sample exists and update its status to IN_TESTING
	sample, err := s.repo.GetLabSample(ctx, test.SampleID, companyID)
	if err != nil {
		return LabTest{}, fmt.Errorf("qms: failed to fetch lab sample: %w", err)
	}

	if sample.Status == "LOGGED" {
		err = s.repo.UpdateLabSampleStatus(ctx, sample.ID, companyID, "IN_TESTING", nil)
		if err != nil {
			return LabTest{}, err
		}
		s.record(ctx, test.TestedBy, AuditEntityLabSample, "status", sample.ID, map[string]any{"from": sample.Status, "to": "IN_TESTING"})
	}

	saved, err := s.repo.InsertLabTest(ctx, test)
	if err != nil {
		return LabTest{}, err
	}
	s.record(ctx, test.TestedBy, AuditEntityLabTest, "create", saved.ID, map[string]any{"sample_id": test.SampleID, "is_pass": test.IsPass})
	return saved, nil
}
