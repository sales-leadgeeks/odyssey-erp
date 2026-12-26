package mrp

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/signin"
)

// Sign failure sentinels. Each wraps ErrInvalidState, so errors.Is(err,
// ErrInvalidState) keeps holding for existing callers, and each is registered
// with shared.RegisterUserSafeMessage so the signing form and the JSON
// endpoint can show a specific message. ErrInvalidState itself is not
// registered: UserSafeMessage ranges over a map, and two registered sentinels
// in one chain would resolve nondeterministically.
var (
	ErrReauthRequired         = fmt.Errorf("%w: reauthentication is required", ErrInvalidState)
	ErrPolicyUnavailable      = fmt.Errorf("%w: controlled-record policy unavailable", ErrInvalidState)
	ErrPolicyForbidsSignature = fmt.Errorf("%w: controlled-record policy does not permit a signature", ErrInvalidState)
	ErrRecordVersionMismatch  = fmt.Errorf("%w: record version does not match current server snapshot", ErrInvalidState)
	ErrReauthFailed           = fmt.Errorf("%w: reauthentication failed", ErrInvalidState)
	// ErrSignerNotApprover covers every signer/role failure (missing roles,
	// empty policy roles, inactive signer, no matching role) with one message;
	// the specific cause stays in the wrapped error text for server logs.
	ErrSignerNotApprover = fmt.Errorf("%w: signature actor does not hold a policy approver role", ErrInvalidState)
)

func init() {
	shared.RegisterUserSafeMessage(ErrReauthRequired, "reauthentication is required")
	shared.RegisterUserSafeMessage(ErrPolicyUnavailable, "controlled-record policy unavailable")
	shared.RegisterUserSafeMessage(ErrPolicyForbidsSignature, "controlled-record policy does not permit a signature")
	shared.RegisterUserSafeMessage(ErrRecordVersionMismatch, "record version does not match current server snapshot")
	shared.RegisterUserSafeMessage(ErrReauthFailed, "reauthentication failed")
	shared.RegisterUserSafeMessage(ErrSignerNotApprover, "signature actor does not hold a policy approver role")
}

type SignatureInput struct {
	RecordType               string `json:"record_type"`
	RecordID                 int64  `json:"record_id"`
	RecordVersion            string `json:"record_version,omitempty"` // Optional assertion; server remains authoritative.
	Meaning                  string `json:"meaning"`
	ReauthToken              string `json:"reauth_token,omitempty"`
	ReauthenticationEvidence string `json:"reauthentication_evidence,omitempty"` // Legacy alias for the credential during migration.
	ChallengeID              string `json:"challenge_id,omitempty"`
	Record                   any    `json:"record,omitempty"` // Ignored; never trusted for signing.
}

// ComplianceService keeps controlled records and their signatures.
type ComplianceService struct {
	pool           *pgxpool.Pool
	checker        *signin.Checker
	rolesInCompany bool
	releases       bool // a signature on a draft covers what its release would give it; v0.10-core signs as it was certified
}

// NewComplianceService returns a service whose signers prove themselves to
// checker. Without one, nobody can sign. rolesInCompany says that a signer needs the
// role of the policy in the company of the record, as on the profiles that read
// permissions there.
func NewComplianceService(pool *pgxpool.Pool, checker *signin.Checker, rolesInCompany bool) *ComplianceService {
	return &ComplianceService{pool: pool, checker: checker, rolesInCompany: rolesInCompany}
}

// Sign records a signature over the current server-side record snapshot.
// Client JSON, client hashes, and client version numbers are treated only as
// optional assertions and never become compliance evidence.
func (s *ComplianceService) Sign(ctx context.Context, companyID, actorID int64, in SignatureInput) error {
	if s == nil || s.pool == nil || companyID <= 0 || actorID <= 0 || strings.TrimSpace(in.RecordType) == "" || in.RecordID <= 0 || strings.TrimSpace(in.Meaning) == "" {
		return ErrInvalidState
	}
	token := strings.TrimSpace(in.ReauthToken)
	if token == "" {
		token = strings.TrimSpace(in.ReauthenticationEvidence)
	}
	if token == "" {
		return ErrReauthRequired
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var (
		requiresSignature bool
		retentionDays     int
		active            bool
		roles             []string
		requiresReauth    bool
	)
	if err := tx.QueryRow(ctx, `
		SELECT requires_signature, retention_days, active, approver_roles, reauthentication_required
		FROM mrp_controlled_record_policies
		WHERE company_id = $1 AND LOWER(TRIM(record_type)) = LOWER(TRIM($2))
		FOR SHARE`, companyID, in.RecordType).Scan(&requiresSignature, &retentionDays, &active, &roles, &requiresReauth); err != nil {
		return ErrPolicyUnavailable
	}
	if !active || !requiresSignature || !requiresReauth {
		return ErrPolicyForbidsSignature
	}
	if err := s.validateSignatureActor(ctx, tx, companyID, actorID, roles); err != nil {
		return err
	}

	snapshot, err := s.load(ctx, tx, companyID, in.RecordType, in.RecordID, true)
	if err != nil {
		return err
	}
	if strings.TrimSpace(in.RecordVersion) != "" && in.RecordVersion != snapshot.RecordVersion {
		return ErrRecordVersionMismatch
	}
	if _, err := s.signSnapshot(ctx, tx, snapshot, actorID, retentionDays, strings.TrimSpace(in.Meaning), strings.TrimSpace(in.ChallengeID), token); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *ComplianceService) load(ctx context.Context, tx pgx.Tx, companyID int64, recordType string, recordID int64, lock bool) (canonicalRecordSnapshot, error) {
	if !s.releases {
		return loadCanonicalRecordSnapshot(ctx, tx, companyID, recordType, recordID, lock)
	}
	snapshot, _, err := loadWithRelease(ctx, tx, companyID, recordType, recordID, lock)
	return snapshot, err
}

// signSnapshot writes down that somebody, who proves with token who they are, has signed a record as it is now.
func (s *ComplianceService) signSnapshot(ctx context.Context, tx pgx.Tx, snapshot canonicalRecordSnapshot, actorID int64, retentionDays int, meaning, challenge, token string) (int64, error) {
	authMethod, err := s.reauthenticate(ctx, tx, actorID, token)
	if err != nil {
		return 0, err
	}
	snapshotID, err := persistCanonicalSnapshot(ctx, tx, snapshot, actorID, &retentionDays)
	if err != nil {
		return 0, err
	}

	evidence := fmt.Sprintf("auth_method=%s;verified_at=%s", authMethod, time.Now().UTC().Format(time.RFC3339Nano))
	if challenge != "" {
		evidence += ";challenge_id=" + challenge
	}
	var signature int64
	if err := tx.QueryRow(ctx, `
		INSERT INTO mrp_electronic_signatures (
			company_id, record_type, record_id, record_version, record_hash,
			meaning, signer_id, reauthentication_evidence, snapshot_id, auth_method
		)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
		RETURNING id`,
		snapshot.CompanyID, snapshot.RecordType, snapshot.RecordID, snapshot.RecordVersion, snapshot.Hash,
		meaning, actorID, evidence, snapshotID, authMethod).Scan(&signature); err != nil {
		return 0, err
	}
	return signature, recordEvent(ctx, tx, snapshot.CompanyID, actorID, snapshot.RecordType, snapshot.RecordID, "ELECTRONIC_SIGNATURE", map[string]any{
		"snapshot_id":    snapshotID,
		"record_version": snapshot.RecordVersion,
		"record_hash":    snapshot.Hash,
		"meaning":        meaning,
		"auth_method":    authMethod,
	})
}

// recordEvent adds to the audit log of signatures and decisions, which nobody can change.
func recordEvent(ctx context.Context, tx pgx.Tx, companyID, actorID int64, recordType string, recordID int64, event string, detail map[string]any) error {
	text, err := json.Marshal(detail)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO mrp_audit_events(company_id, record_type, record_id, event_type, actor_id, detail)
		VALUES ($1, $2, $3, $4, $5, $6::jsonb)`,
		companyID, recordType, recordID, event, actorID, string(text))
	return err
}

func (s *ComplianceService) validateSignatureActor(ctx context.Context, tx pgx.Tx, companyID, actorID int64, requiredRoles []string) error {
	if actorID <= 0 || len(requiredRoles) == 0 {
		return fmt.Errorf("%w: signature actor or policy roles are missing", ErrSignerNotApprover)
	}
	roles := make([]string, 0, len(requiredRoles))
	for _, role := range requiredRoles {
		if role = strings.ToLower(strings.TrimSpace(role)); role != "" {
			roles = append(roles, role)
		}
	}
	if len(roles) == 0 {
		return fmt.Errorf("%w: signature policy has no approver roles", ErrSignerNotApprover)
	}
	var active bool
	if err := tx.QueryRow(ctx, `SELECT is_active FROM users WHERE id = $1`, actorID).Scan(&active); err != nil {
		return err
	}
	if !active {
		return fmt.Errorf("%w: signature actor is inactive", ErrSignerNotApprover)
	}
	var hasRole bool
	if err := tx.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1
			FROM roles r
			WHERE LOWER(TRIM(r.name)) = ANY($2::text[])
			  AND (NOT $4::boolean AND EXISTS (SELECT 1 FROM user_roles ur WHERE ur.user_id = $1 AND ur.role_id = r.id)
			    OR $4::boolean AND EXISTS (SELECT 1 FROM rbac_user_role_assignments a WHERE a.user_id = $1 AND a.role_id = r.id AND a.company_id = $3
			      AND a.branch_id IS NULL AND a.valid_from <= NOW() AND (a.valid_to IS NULL OR a.valid_to > NOW())))
		)`, actorID, roles, companyID, s.rolesInCompany).Scan(&hasRole); err != nil {
		return err
	}
	if !hasRole {
		return ErrSignerNotApprover
	}
	return nil
}
