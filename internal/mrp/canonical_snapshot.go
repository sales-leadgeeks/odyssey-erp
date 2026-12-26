package mrp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// ComplianceGateError represents an error from the compliance gate
type ComplianceGateError struct {
	Code    string
	Message string
	Details map[string]interface{}
}

func (e *ComplianceGateError) Error() string {
	return fmt.Sprintf("[%s] %s", e.Code, e.Message)
}

// canonicalRecordSnapshot is the only record representation accepted by the
// compliance gate and electronic-signature writer. The JSON is generated from
// locked database rows; callers never supply the signed payload.
type canonicalRecordSnapshot struct {
	CompanyID     int64
	RecordType    string
	RecordID      int64
	RecordVersion string
	CanonicalJSON []byte
	Hash          string
	CapturedAt    time.Time
	CreatedBy     *int64
	SnapshotID    int64
}

// qualityHoldSnapshotSQL loads a QUALITY_HOLD controlled record from
// qms_holds, the table the MRP hold producers write (through the
// mrp.quality_hold.requested outbox event) and the work-order completion
// gate reads: a WORK_ORDER hold of the same company. mrp_quality_holds is no
// longer written. Released holds still load (their version is
// status:released_at), so a signature over an ACTIVE hold can be verified
// after the release changes the version.
const qualityHoldSnapshotSQL = `
			SELECT jsonb_build_object(
				'record_type', 'QUALITY_HOLD',
				'record_id', h.id,
				'record', to_jsonb(h)
			)::text, h.status || ':' || COALESCE(h.released_at::text, ''),
				COALESCE(h.released_at, h.created_at), h.created_by
			FROM qms_holds h
			WHERE h.company_id = $1 AND h.id = $2 AND h.reference_module = 'WORK_ORDER'`

// qualityVersion begins the versions of inspections, nonconformities and actions. They were records of this module once,
// with numbers of their own: a signature without it belongs to one of those, not to the record of quality that
// has the same number now.
const qualityVersion = "qms:"

// ofFormerRecord says that a signature belongs to a record that this module kept before quality did.
func ofFormerRecord(recordType, version string) bool {
	return (recordType == "INSPECTION" || recordType == "NCR" || recordType == "CAPA") && !strings.HasPrefix(version, qualityVersion)
}

func normalizeRecordType(recordType string) (string, error) {
	switch strings.ToUpper(strings.NewReplacer("-", "", "_", "", " ", "").Replace(strings.TrimSpace(recordType))) {
	case "BOM", "BOMREVISION", "MRPBOM":
		return "BOM", nil
	case "WORKORDER", "MRPWORKORDER":
		return "WORK_ORDER", nil
	case "OPERATION", "MRPOPERATION":
		return "OPERATION", nil
	case "ROUTING", "MRPROUTING":
		return "ROUTING", nil
	case "INSPECTION", "MRPINSPECTION":
		return "INSPECTION", nil
	case "QUALITYHOLD", "HOLD", "MRPQUALITYHOLD":
		return "QUALITY_HOLD", nil
	case "NCR", "NONCONFORMANCE", "MRPNONCONFORMANCE":
		return "NCR", nil
	case "CAPA", "MRPCAPA":
		return "CAPA", nil
	default:
		return "", fmt.Errorf("unsupported controlled record type %q", recordType)
	}
}

func recordTypesEqual(left, right string) bool {
	normalizedLeft, leftErr := normalizeRecordType(left)
	normalizedRight, rightErr := normalizeRecordType(right)
	return leftErr == nil && rightErr == nil && normalizedLeft == normalizedRight
}

// canonicalizeJSON normalizes object key order and rejects trailing data.
// UseNumber preserves database numeric values instead of converting them to
// float64 before hashing.
func canonicalizeJSON(raw []byte) ([]byte, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, err
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		if err == nil {
			return nil, errors.New("snapshot contains trailing JSON values")
		}
		return nil, err
	}
	return json.Marshal(value)
}

func hashCanonicalJSON(canonical []byte) string {
	sum := sha256.Sum256(canonical)
	return hex.EncodeToString(sum[:])
}

// loadCanonicalRecordSnapshot loads the current record and its child rows.
// When lock is true the record row is locked (SELECT ... FOR UPDATE) for the
// duration of the caller's transaction, which the signing path requires; when
// lock is false no row lock is taken, so the caller may use a READ ONLY
// transaction. Every supported record type uses the live schema and includes
// its relevant child collection in the signed envelope.
func loadCanonicalRecordSnapshot(ctx context.Context, tx pgx.Tx, companyID int64, recordType string, recordID int64, lock bool) (canonicalRecordSnapshot, error) {
	if companyID <= 0 || recordID <= 0 {
		return canonicalRecordSnapshot{}, fmt.Errorf("company, record, and record id are required")
	}

	normalizedType, err := normalizeRecordType(recordType)
	if err != nil {
		return canonicalRecordSnapshot{}, err
	}

	var (
		rawJSON     string
		versionText string
		versionTime time.Time
		createdBy   pgtype.Int8
	)

	query := snapshotQuery(normalizedType, lock)

	// The record is written down with its times in UTC, whatever the connection uses: what was signed has to look the
	// same for ever.
	var zone string
	if err := tx.QueryRow(ctx, `SELECT current_setting('TimeZone')`).Scan(&zone); err != nil {
		return canonicalRecordSnapshot{}, err
	}
	if _, err := tx.Exec(ctx, `SELECT set_config('TimeZone','UTC',TRUE)`); err != nil {
		return canonicalRecordSnapshot{}, err
	}
	err = tx.QueryRow(ctx, query, companyID, recordID).Scan(&rawJSON, &versionText, &versionTime, &createdBy)
	if _, zoneErr := tx.Exec(ctx, `SELECT set_config('TimeZone',$1,TRUE)`, zone); err == nil && zoneErr != nil {
		return canonicalRecordSnapshot{}, zoneErr
	}
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return canonicalRecordSnapshot{}, &ComplianceGateError{
				Code:    "RECORD_NOT_FOUND",
				Message: "Controlled record was not found in the requested company",
				Details: map[string]interface{}{"company_id": companyID, "record_type": recordType, "record_id": recordID},
			}
		}
		return canonicalRecordSnapshot{}, &ComplianceGateError{
			Code:    "SNAPSHOT_LOAD_FAILED",
			Message: "Failed to load controlled record snapshot",
			Details: map[string]interface{}{"record_type": normalizedType, "record_id": recordID, "error": err.Error()},
		}
	}

	canonicalJSON, err := canonicalizeJSON([]byte(rawJSON))
	if err != nil {
		return canonicalRecordSnapshot{}, &ComplianceGateError{
			Code:    "SNAPSHOT_CANONICALIZATION_FAILED",
			Message: "Controlled record snapshot is not valid JSON",
			Details: map[string]interface{}{"record_type": normalizedType, "record_id": recordID, "error": err.Error()},
		}
	}
	version := strings.TrimSpace(versionText)
	if version == "" && !versionTime.IsZero() {
		version = versionTime.UTC().Format(time.RFC3339Nano)
	}
	if version == "" {
		return canonicalRecordSnapshot{}, &ComplianceGateError{
			Code:    "RECORD_VERSION_MISSING",
			Message: "Controlled record has no stable version",
			Details: map[string]interface{}{"record_type": normalizedType, "record_id": recordID},
		}
	}

	return canonicalRecordSnapshot{
		CompanyID:     companyID,
		RecordType:    normalizedType,
		RecordID:      recordID,
		RecordVersion: version,
		CanonicalJSON: canonicalJSON,
		Hash:          hashCanonicalJSON(canonicalJSON),
		CapturedAt:    time.Now(),
		CreatedBy:     int8Pointer(&createdBy),
	}, nil
}

// releasePlan is what a draft of a production order gets when it is released: the recipe that is in force on the day on
// which it starts, and the steps of its product. Both can change while the order does not.
type releasePlan struct {
	BOM, Routing  int64  // 0 without one
	Recipe, Steps string // their versions
	content       []byte
}

// planRelease returns nil for an order that is no draft. A recipe that was approved and the steps never change, so what
// is in them says all; until when they are in force is no part of it.
func planRelease(ctx context.Context, tx pgx.Tx, companyID, orderID int64) (*releasePlan, error) {
	var plan releasePlan
	err := tx.QueryRow(ctx, `WITH o AS (SELECT product_id,GREATEST(planned_start_date,$3::date) AS starts FROM mrp_work_orders WHERE id=$1 AND company_id=$2 AND status='DRAFT')
		SELECT COALESCE(b.id,0),COALESCE(r.id,0),COALESCE(b.version,''),COALESCE(r.version,''),jsonb_build_object(
			'recipe',CASE WHEN b.id IS NOT NULL THEN jsonb_build_object('id',b.id,'version',b.version,'scrap_pct',b.scrap_pct,'lines',(SELECT jsonb_agg(jsonb_build_object('product_id',l.component_product_id,'quantity',l.quantity,'scrap_pct',l.scrap_pct) ORDER BY l.id) FROM mrp_bom_lines l WHERE l.bom_id=b.id)) END,
			'steps',CASE WHEN r.id IS NOT NULL THEN jsonb_build_object('id',r.id,'version',r.version,'lines',(SELECT jsonb_agg(jsonb_build_object('sequence',s.sequence,'code',s.code,'name',s.name,'work_center_id',s.work_center_id,'setup_minutes',s.setup_minutes,'run_minutes',s.run_minutes,'per_piece',s.per_piece,'yield_pct',s.yield_pct) ORDER BY s.sequence,s.id) FROM mrp_routing_operations s WHERE s.routing_id=r.id)) END)::text
		FROM o LEFT JOIN LATERAL (SELECT * FROM mrp_boms b WHERE b.company_id=$2 AND b.product_id=o.product_id AND b.active AND b.revision_status='APPROVED' AND b.effective_from<=o.starts AND (b.effective_to IS NULL OR b.effective_to>=o.starts) ORDER BY b.effective_from DESC,b.id DESC LIMIT 1) b ON TRUE
			LEFT JOIN LATERAL (SELECT * FROM mrp_routings r WHERE r.company_id=$2 AND r.product_id=o.product_id AND r.active ORDER BY r.id DESC LIMIT 1) r ON TRUE`, orderID, companyID, shared.BusinessToday()).
		Scan(&plan.BOM, &plan.Routing, &plan.Recipe, &plan.Steps, &plan.content)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return &plan, err
}

// releasing adds to the snapshot of a draft what its release would give it. That makes another version of it.
func (s canonicalRecordSnapshot) releasing(plan *releasePlan) (canonicalRecordSnapshot, error) {
	if plan == nil {
		return s, nil
	}
	parts := map[string]json.RawMessage{}
	if err := json.Unmarshal(s.CanonicalJSON, &parts); err != nil {
		return s, err
	}
	parts["release"] = plan.content
	text, err := json.Marshal(parts)
	if err != nil {
		return s, err
	}
	if s.CanonicalJSON, err = canonicalizeJSON(text); err != nil {
		return s, err
	}
	s.Hash = hashCanonicalJSON(s.CanonicalJSON)
	s.RecordVersion += fmt.Sprintf(":recipe=%d:steps=%d", plan.BOM, plan.Routing)
	return s, nil
}

// loadWithRelease is loadCanonicalRecordSnapshot with what the release of a draft would give it.
func loadWithRelease(ctx context.Context, tx pgx.Tx, companyID int64, recordType string, recordID int64, lock bool) (canonicalRecordSnapshot, *releasePlan, error) {
	snapshot, err := loadCanonicalRecordSnapshot(ctx, tx, companyID, recordType, recordID, lock)
	if err != nil || snapshot.RecordType != "WORK_ORDER" {
		return snapshot, nil, err
	}
	plan, err := planRelease(ctx, tx, companyID, recordID)
	if err != nil {
		return snapshot, nil, err
	}
	snapshot, err = snapshot.releasing(plan)
	return snapshot, plan, err
}

// snapshotQuery returns the SQL that loads the canonical snapshot of a record
// of the given normalized type. With lock set, the query ends in FOR UPDATE so
// the record row is locked for the caller's transaction (the signing path);
// without it the query takes no row locks and can run in a READ ONLY
// transaction (the gate page). An unknown type returns "".
func snapshotQuery(normalizedType string, lock bool) string {
	query := ""
	switch normalizedType {
	case "BOM":
		query = `
			SELECT jsonb_build_object(
				'record_type', 'BOM',
				'record_id', b.id,
				'record', to_jsonb(b),
				'lines', COALESCE((SELECT jsonb_agg(to_jsonb(l) ORDER BY l.id)
					FROM mrp_bom_lines l WHERE l.bom_id = b.id), '[]'::jsonb)
			)::text, b.version || ':' || b.revision_status || COALESCE(':' || b.effective_to, ''), COALESCE(b.approved_at, TIMESTAMPTZ 'epoch'), b.created_by
			FROM mrp_boms b
			WHERE b.company_id = $1 AND b.id = $2`
	case "WORK_ORDER": // when a step is planned for is no part of it, as that changes every night. Versions
		// without "steps:" are of the release before, where it was
		query = `
			SELECT jsonb_build_object(
				'record_type', 'WORK_ORDER',
				'record_id', wo.id,
				'record', to_jsonb(wo),
				'operations', COALESCE((SELECT jsonb_agg(to_jsonb(op) - ARRAY['scheduled_start_at', 'scheduled_end_at', 'schedule_sequence', 'scheduled_by', 'schedule_manual', 'updated_at'] ORDER BY op.sequence, op.id)
					FROM mrp_work_order_operations op WHERE op.work_order_id = wo.id), '[]'::jsonb)
			)::text, 'steps:' || to_char(wo.updated_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"'), wo.updated_at, wo.created_by
			FROM mrp_work_orders wo
			WHERE wo.company_id = $1 AND wo.id = $2`
	case "OPERATION":
		query = `
			SELECT jsonb_build_object(
				'record_type', 'OPERATION',
				'record_id', op.id,
				'record', to_jsonb(op)
			)::text, '', op.updated_at, NULL::bigint
			FROM mrp_work_order_operations op
			WHERE op.company_id = $1 AND op.id = $2`
	case "ROUTING":
		query = `
			SELECT jsonb_build_object(
				'record_type', 'ROUTING',
				'record_id', r.id,
				'record', to_jsonb(r),
				'operations', COALESCE((SELECT jsonb_agg(to_jsonb(op) - CASE WHEN op.per_piece THEN '' ELSE 'per_piece' END ORDER BY op.sequence, op.id)
					FROM mrp_routing_operations op WHERE op.routing_id = r.id), '[]'::jsonb)
			)::text, r.version || CASE WHEN r.active THEN '' ELSE ':INACTIVE' END, r.created_at, r.created_by
			FROM mrp_routings r
			WHERE r.company_id = $1 AND r.id = $2`
	case "INSPECTION":
		query = `
			SELECT jsonb_build_object(
				'record_type', 'INSPECTION',
				'record_id', i.id,
				'record', to_jsonb(i),
				'results', COALESCE((SELECT jsonb_agg(to_jsonb(x) ORDER BY x.id)
					FROM qms_inspection_results x WHERE x.inspection_id = i.id), '[]'::jsonb)
			)::text, '` + qualityVersion + `' || i.status || ':' || to_char(COALESCE(i.updated_at, i.created_at) AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US'),
				COALESCE(i.updated_at, i.created_at), i.inspector_id
			FROM qms_inspections i
			WHERE i.company_id = $1 AND i.id = $2 AND i.reference_module = 'WORK_ORDER'`
	case "QUALITY_HOLD":
		query = qualityHoldSnapshotSQL
	case "NCR":
		query = `
			SELECT jsonb_build_object(
				'record_type', 'NCR',
				'record_id', n.id,
				'record', to_jsonb(n)
			)::text, '` + qualityVersion + `' || n.status || ':' || to_char(COALESCE(n.updated_at, n.created_at) AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US'), n.created_at, n.created_by
			FROM ncrs n
			WHERE n.company_id = $1 AND n.id = $2`
	case "CAPA":
		query = `
			SELECT jsonb_build_object(
				'record_type', 'CAPA',
				'record_id', c.id,
				'record', to_jsonb(c)
			)::text, '` + qualityVersion + `' || c.status || ':' || to_char(COALESCE(c.updated_at, c.created_at) AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US'), c.created_at, c.owner_id
			FROM capas c
			WHERE c.company_id = $1 AND c.id = $2`
	}
	if lock && query != "" {
		query += "\n\t\t\tFOR UPDATE"
	}
	return query
}

func int8Pointer(value *pgtype.Int8) *int64 {
	if value == nil || !value.Valid {
		return nil
	}
	result := value.Int64
	return &result
}

func persistCanonicalSnapshot(ctx context.Context, tx pgx.Tx, snapshot canonicalRecordSnapshot, actorID int64, retentionDays *int) (int64, error) {
	if actorID <= 0 {
		return 0, errors.New("snapshot actor is required")
	}
	var retentionUntil any
	if retentionDays != nil && *retentionDays > 0 {
		retentionUntil = snapshot.CapturedAt.AddDate(0, 0, *retentionDays)
	}

	var snapshotID int64
	err := tx.QueryRow(ctx, `
		INSERT INTO mrp_record_snapshots (
			company_id, record_type, record_id, record_version, snapshot,
			record_hash, captured_by, captured_at, retention_until
		)
		VALUES ($1, $2, $3, $4, $5::jsonb, $6, $7, $8, $9)
		ON CONFLICT (company_id, record_type, record_id, record_version) DO NOTHING
		RETURNING id`,
		snapshot.CompanyID, snapshot.RecordType, snapshot.RecordID, snapshot.RecordVersion,
		snapshot.CanonicalJSON, snapshot.Hash, actorID, snapshot.CapturedAt, retentionUntil,
	).Scan(&snapshotID)
	if err == nil {
		return snapshotID, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return 0, err
	}

	var existingHash string
	if err := tx.QueryRow(ctx, `
		SELECT id, record_hash
		FROM mrp_record_snapshots
		WHERE company_id = $1 AND record_type = $2 AND record_id = $3 AND record_version = $4
		FOR SHARE`, snapshot.CompanyID, snapshot.RecordType, snapshot.RecordID, snapshot.RecordVersion).Scan(&snapshotID, &existingHash); err != nil {
		return 0, err
	}
	if existingHash != snapshot.Hash {
		return 0, &ComplianceGateError{
			Code:    "RECORD_VERSION_CONFLICT",
			Message: "Record version already points to a different snapshot",
			Details: map[string]interface{}{"record_type": snapshot.RecordType, "record_id": snapshot.RecordID, "record_version": snapshot.RecordVersion},
		}
	}
	return snapshotID, nil
}
