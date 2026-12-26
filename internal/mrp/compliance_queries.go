package mrp

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// ErrPolicyNotFound reports that no controlled-record policy matches the
// requested company and record type.
var ErrPolicyNotFound = errors.New("mrp: controlled-record policy not found")

// errComplianceUnavailable is returned by the read methods when the service
// has no database pool.
var errComplianceUnavailable = errors.New("mrp: compliance service unavailable")

// GovernanceStore is the governance surface the HTTP handler depends on. It is
// satisfied by *ComplianceService and replaced by a fake in handler tests.
type GovernanceStore interface {
	Sign(ctx context.Context, companyID, actorID int64, in SignatureInput) error
	ListControlledRecordPolicies(ctx context.Context, companyID int64) ([]ControlledRecordPolicy, error)
	GetControlledRecordPolicy(ctx context.Context, companyID int64, recordType string) (ControlledRecordPolicy, error)
	ListAuditEvents(ctx context.Context, companyID int64, filter AuditEventFilter) ([]AuditEventRow, int, error)
	ListSignatures(ctx context.Context, companyID int64, recordType string, recordID int64) ([]SignatureRow, error)
	CurrentRecordVersion(ctx context.Context, companyID int64, recordType string, recordID int64) (string, string, error)
	SavePolicy(ctx context.Context, companyID, actorID int64, policy ControlledRecordPolicy) error
	RoleNames(ctx context.Context, companyID int64) ([]string, error)
	FindRecord(ctx context.Context, companyID int64, recordType, name string) (int64, error)
	RecordNames(ctx context.Context, companyID int64, recordType string, ids ...int64) (map[int64]string, error)
}

var _ GovernanceStore = (*ComplianceService)(nil)

// ControlledRecordPolicy is one row of mrp_controlled_record_policies.
type ControlledRecordPolicy struct {
	ID                       int64
	RecordType               string
	RequiresSignature        bool
	ReauthenticationRequired bool
	Active                   bool
	RetentionDays            int
	ApproverRoles            []string
}

// AuditEventFilter narrows ListAuditEvents. Zero values mean "no filter".
// Limit is clamped to 1..200 and Offset to >= 0.
type AuditEventFilter struct {
	RecordType string
	EventType  string
	RecordID   int64
	Limit      int
	Offset     int
}

// AuditEventRow is one mrp_audit_events row with the actor's email.
// ActorEmail is "" when the actor no longer resolves to a user.
type AuditEventRow struct {
	ID         int64
	RecordType string
	RecordID   int64
	RecordName string // what people call it, empty when it is not known
	EventType  string
	ActorID    int64
	ActorEmail string
	Detail     map[string]any
	CreatedAt  time.Time
}

// SignatureRow is one mrp_electronic_signatures row with the signer's email.
type SignatureRow struct {
	ID            int64
	RecordType    string
	RecordID      int64
	RecordVersion string
	RecordHash    string
	Meaning       string
	SignerID      int64
	SignerEmail   string
	AuthMethod    string
	SnapshotID    *int64
	CreatedAt     time.Time
	Former        bool // over a record that had this number before quality kept them
}

const (
	auditEventDefaultLimit = 50
	auditEventMaxLimit     = 200
)

const policyColumns = `id, record_type, requires_signature, reauthentication_required, active, retention_days, approver_roles`

func scanPolicy(row pgx.Row) (ControlledRecordPolicy, error) {
	var p ControlledRecordPolicy
	if err := row.Scan(&p.ID, &p.RecordType, &p.RequiresSignature, &p.ReauthenticationRequired, &p.Active, &p.RetentionDays, &p.ApproverRoles); err != nil {
		return ControlledRecordPolicy{}, err
	}
	return p, nil
}

// ListControlledRecordPolicies returns the company's policies ordered by
// record type.
func (s *ComplianceService) ListControlledRecordPolicies(ctx context.Context, companyID int64) ([]ControlledRecordPolicy, error) {
	if s == nil || s.pool == nil {
		return nil, errComplianceUnavailable
	}
	rows, err := s.pool.Query(ctx, `
		SELECT `+policyColumns+`
		FROM mrp_controlled_record_policies
		WHERE company_id = $1
		ORDER BY record_type, id`, companyID)
	if err != nil {
		return nil, fmt.Errorf("list controlled-record policies: %w", err)
	}
	defer rows.Close()
	policies := []ControlledRecordPolicy{}
	for rows.Next() {
		p, err := scanPolicy(rows)
		if err != nil {
			return nil, fmt.Errorf("scan controlled-record policy: %w", err)
		}
		policies = append(policies, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list controlled-record policies: %w", err)
	}
	return policies, nil
}

// GetControlledRecordPolicy returns the policy for recordType, matched the
// same way Sign matches it (LOWER(TRIM(record_type))). It returns an error
// wrapping ErrPolicyNotFound when no row matches.
func (s *ComplianceService) GetControlledRecordPolicy(ctx context.Context, companyID int64, recordType string) (ControlledRecordPolicy, error) {
	if s == nil || s.pool == nil {
		return ControlledRecordPolicy{}, errComplianceUnavailable
	}
	p, err := scanPolicy(s.pool.QueryRow(ctx, `
		SELECT `+policyColumns+`
		FROM mrp_controlled_record_policies
		WHERE company_id = $1 AND LOWER(TRIM(record_type)) = LOWER(TRIM($2))
		ORDER BY id
		LIMIT 1`, companyID, recordType))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ControlledRecordPolicy{}, fmt.Errorf("%w: %s", ErrPolicyNotFound, strings.TrimSpace(recordType))
		}
		return ControlledRecordPolicy{}, fmt.Errorf("get controlled-record policy: %w", err)
	}
	return p, nil
}

// ListAuditEvents returns one page of the company's MRP audit events, newest
// first, and the total number of events matching the filter.
func (s *ComplianceService) ListAuditEvents(ctx context.Context, companyID int64, filter AuditEventFilter) ([]AuditEventRow, int, error) {
	if s == nil || s.pool == nil {
		return nil, 0, errComplianceUnavailable
	}
	limit := filter.Limit
	if limit <= 0 {
		limit = auditEventDefaultLimit
	}
	if limit > auditEventMaxLimit {
		limit = auditEventMaxLimit
	}
	offset := filter.Offset
	if offset < 0 {
		offset = 0
	}

	where := []string{"e.company_id = $1"}
	args := []any{companyID}
	if recordType := strings.TrimSpace(filter.RecordType); recordType != "" {
		// Audit rows store the canonical name; accept any alias.
		if canonical, err := normalizeRecordType(recordType); err == nil {
			recordType = canonical
		}
		args = append(args, recordType)
		where = append(where, "e.record_type = $"+strconv.Itoa(len(args)))
	}
	if eventType := strings.TrimSpace(filter.EventType); eventType != "" {
		args = append(args, eventType)
		where = append(where, "UPPER(e.event_type) = UPPER($"+strconv.Itoa(len(args))+")")
	}
	if filter.RecordID > 0 {
		args = append(args, filter.RecordID)
		where = append(where, "e.record_id = $"+strconv.Itoa(len(args)))
	}
	whereSQL := strings.Join(where, " AND ")

	var total int
	if err := s.pool.QueryRow(ctx, `SELECT COUNT(*) FROM mrp_audit_events e WHERE `+whereSQL, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count mrp audit events: %w", err)
	}

	pageArgs := append(append([]any{}, args...), limit, offset)
	rows, err := s.pool.Query(ctx, `
		SELECT e.id, e.record_type, e.record_id, e.event_type, e.actor_id,
			COALESCE(u.email, ''), e.detail, e.created_at
		FROM mrp_audit_events e
		LEFT JOIN users u ON u.id = e.actor_id
		WHERE `+whereSQL+`
		ORDER BY e.created_at DESC, e.id DESC
		LIMIT $`+strconv.Itoa(len(args)+1)+` OFFSET $`+strconv.Itoa(len(args)+2), pageArgs...)
	if err != nil {
		return nil, 0, fmt.Errorf("list mrp audit events: %w", err)
	}
	defer rows.Close()
	events := []AuditEventRow{}
	for rows.Next() {
		var e AuditEventRow
		if err := rows.Scan(&e.ID, &e.RecordType, &e.RecordID, &e.EventType, &e.ActorID, &e.ActorEmail, &e.Detail, &e.CreatedAt); err != nil {
			return nil, 0, fmt.Errorf("scan mrp audit event: %w", err)
		}
		events = append(events, e)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("list mrp audit events: %w", err)
	}
	return events, total, nil
}

// ListSignatures returns the electronic signatures over one record, newest
// first. recordType may be any alias normalizeRecordType accepts; signatures
// store the canonical name.
func (s *ComplianceService) ListSignatures(ctx context.Context, companyID int64, recordType string, recordID int64) ([]SignatureRow, error) {
	if s == nil || s.pool == nil {
		return nil, errComplianceUnavailable
	}
	canonical, err := normalizeRecordType(recordType)
	if err != nil {
		return nil, err
	}
	rows, err := s.pool.Query(ctx, `
		SELECT s.id, s.record_type, s.record_id, s.record_version, s.record_hash,
			s.meaning, s.signer_id, COALESCE(u.email, ''), COALESCE(s.auth_method, ''),
			s.snapshot_id, s.created_at
		FROM mrp_electronic_signatures s
		LEFT JOIN users u ON u.id = s.signer_id
		WHERE s.company_id = $1 AND s.record_type = $2 AND s.record_id = $3
		ORDER BY s.created_at DESC, s.id DESC`, companyID, canonical, recordID)
	if err != nil {
		return nil, fmt.Errorf("list electronic signatures: %w", err)
	}
	defer rows.Close()
	signatures := []SignatureRow{}
	for rows.Next() {
		var sig SignatureRow
		if err := rows.Scan(&sig.ID, &sig.RecordType, &sig.RecordID, &sig.RecordVersion, &sig.RecordHash,
			&sig.Meaning, &sig.SignerID, &sig.SignerEmail, &sig.AuthMethod, &sig.SnapshotID, &sig.CreatedAt); err != nil {
			return nil, fmt.Errorf("scan electronic signature: %w", err)
		}
		sig.Former = ofFormerRecord(sig.RecordType, sig.RecordVersion)
		signatures = append(signatures, sig)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list electronic signatures: %w", err)
	}
	return signatures, nil
}

// CurrentRecordVersion returns the record's current snapshot version and hash
// without locking it or persisting a snapshot: the snapshot is loaded with
// lock=false inside a READ ONLY transaction that is always rolled back. A
// missing record returns the loader's *ComplianceGateError with Code
// "RECORD_NOT_FOUND" unchanged; every other error is returned as is. For
// QUALITY_HOLD, recordID is a qms_holds id of a WORK_ORDER hold.
func (s *ComplianceService) CurrentRecordVersion(ctx context.Context, companyID int64, recordType string, recordID int64) (string, string, error) {
	if s == nil || s.pool == nil {
		return "", "", errComplianceUnavailable
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return "", "", fmt.Errorf("begin read-only snapshot transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	snapshot, err := loadCanonicalRecordSnapshot(ctx, tx, companyID, recordType, recordID, false)
	if err != nil {
		return "", "", err
	}
	return snapshot.RecordVersion, snapshot.Hash, nil
}

// RoleNames lists the roles that a policy can name.
func (s *ComplianceService) RoleNames(ctx context.Context, companyID int64) ([]string, error) {
	if s == nil || s.pool == nil {
		return nil, errComplianceUnavailable
	}
	rows, err := s.pool.Query(ctx, `SELECT r.name FROM roles r ORDER BY EXISTS (SELECT 1 FROM rbac_user_role_assignments a WHERE a.role_id=r.id AND a.company_id=$1) DESC,LOWER(r.name)`, companyID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// SavePolicy says who signs records of a type, and for how long that is kept. It leaves an event in the audit log of the
// signatures, as it decides what they are worth.
func (s *ComplianceService) SavePolicy(ctx context.Context, companyID, actorID int64, policy ControlledRecordPolicy) error {
	if s == nil || s.pool == nil {
		return errComplianceUnavailable
	}
	kind, err := normalizeRecordType(policy.RecordType)
	if err != nil {
		return refuse("Pilih jenis catatan / Choose a type of record")
	}
	if policy.RetentionDays <= 0 || policy.RetentionDays > 36500 {
		return refuse("Masa simpan adalah 1 sampai 36500 hari / Records are kept for 1 to 36500 days")
	}
	if policy.Active && policy.RequiresSignature && len(policy.ApproverRoles) == 0 {
		return refuse("Pilih paling sedikit satu peran yang menandatangani / Choose at least one role that signs")
	}
	policy.ApproverRoles = append([]string{}, policy.ApproverRoles...) // none, and not unknown
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var known int
		if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM roles WHERE name=ANY($1)`, policy.ApproverRoles).Scan(&known); err != nil {
			return err
		}
		if known != len(policy.ApproverRoles) {
			return refuse("Peran ini tidak ada / There is no such role")
		}
		var id int64
		// A policy may have been written under another spelling of its type.
		err := tx.QueryRow(ctx, `UPDATE mrp_controlled_record_policies SET record_type=$2,requires_signature=$3,retention_days=$4,active=$5,approver_roles=$6,reauthentication_required=TRUE WHERE company_id=$1 AND LOWER(TRIM(record_type))=LOWER($2) RETURNING id`,
			companyID, kind, policy.RequiresSignature, policy.RetentionDays, policy.Active, policy.ApproverRoles).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			err = tx.QueryRow(ctx, `INSERT INTO mrp_controlled_record_policies(company_id,record_type,requires_signature,retention_days,active,approver_roles,reauthentication_required) VALUES($1,$2,$3,$4,$5,$6,TRUE) RETURNING id`,
				companyID, kind, policy.RequiresSignature, policy.RetentionDays, policy.Active, policy.ApproverRoles).Scan(&id)
		}
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO mrp_audit_events(company_id,record_type,record_id,event_type,actor_id,detail) VALUES($1,$2,$3,'POLICY_CHANGED',$4,jsonb_build_object('active',$5::boolean,'requires_signature',$6::boolean,'retention_days',$7::int,'approver_roles',$8::text[]))`,
			companyID, kind, id, actorID, policy.Active, policy.RequiresSignature, policy.RetentionDays, policy.ApproverRoles)
		return err
	})
}
