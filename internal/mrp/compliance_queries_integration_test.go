//go:build integration

package mrp

import (
	"context"
	"errors"
	"fmt"
	"github.com/odyssey-erp/odyssey-erp/internal/signin"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// TestGovernanceReadQueries runs the ComplianceService read methods against a
// migrated database (PG_DSN). mrp_audit_events and mrp_electronic_signatures
// are immutable, so the company and user created here are left behind; use a
// disposable database.
func TestGovernanceReadQueries(t *testing.T) {
	dsn := os.Getenv("PG_DSN")
	if dsn == "" {
		t.Skip("PG_DSN is not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	svc := NewComplianceService(pool, signin.NewChecker(nil, nil, nil), false)

	suffix := time.Now().UnixNano()
	var companyID, userID, holdID int64
	mustScan := func(dst *int64, sql string, args ...any) {
		t.Helper()
		if err := pool.QueryRow(ctx, sql, args...).Scan(dst); err != nil {
			t.Fatal(err)
		}
	}
	mustExec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	mustScan(&companyID, `INSERT INTO companies(code,name) VALUES($1,'MRP governance read') RETURNING id`, fmt.Sprintf("MRPGOV-%d", suffix))
	email := fmt.Sprintf("mrp-gov-%d@example.test", suffix)
	mustScan(&userID, `INSERT INTO users(email,password_hash) VALUES($1,'test') RETURNING id`, email)
	mustScan(&holdID, `INSERT INTO qms_holds(company_id,reference_module,reference_id,reason,created_by) VALUES($1,'WORK_ORDER',42,'governance hold',$2) RETURNING id`, companyID, userID)

	// Policies: stored in mixed case; lookup is case-insensitive like Sign.
	mustExec(`INSERT INTO mrp_controlled_record_policies(company_id,record_type,requires_signature,approver_roles) VALUES($1,'quality_hold',true,ARRAY['admin']),($1,'BOM',false,ARRAY['admin','manager'])`, companyID)
	policies, err := svc.ListControlledRecordPolicies(ctx, companyID)
	if err != nil {
		t.Fatalf("ListControlledRecordPolicies: %v", err)
	}
	if len(policies) != 2 || policies[0].RecordType != "BOM" || len(policies[0].ApproverRoles) != 2 || policies[0].RetentionDays != 2555 {
		t.Fatalf("policies = %+v", policies)
	}
	policy, err := svc.GetControlledRecordPolicy(ctx, companyID, " QUALITY_HOLD ")
	if err != nil || policy.RecordType != "quality_hold" || !policy.RequiresSignature || !policy.ReauthenticationRequired || !policy.Active {
		t.Fatalf("GetControlledRecordPolicy = %+v, %v", policy, err)
	}
	if _, err := svc.GetControlledRecordPolicy(ctx, companyID, "CAPA"); !errors.Is(err, ErrPolicyNotFound) {
		t.Fatalf("missing policy err = %v, want ErrPolicyNotFound", err)
	}

	// CurrentRecordVersion runs in a READ ONLY transaction; a FOR UPDATE
	// there would fail with SQLSTATE 25006.
	version, hash, err := svc.CurrentRecordVersion(ctx, companyID, "hold", holdID)
	if err != nil || version != "ACTIVE:" || len(hash) != 64 {
		t.Fatalf("CurrentRecordVersion = %q, %q, %v", version, hash, err)
	}
	var snapshots int64
	mustScan(&snapshots, `SELECT COUNT(*) FROM mrp_record_snapshots WHERE company_id=$1`, companyID)
	if snapshots != 0 {
		t.Fatalf("CurrentRecordVersion persisted %d snapshots", snapshots)
	}
	_, _, err = svc.CurrentRecordVersion(ctx, companyID, "QUALITY_HOLD", holdID+1_000_000)
	var gate *ComplianceGateError
	if !errors.As(err, &gate) || gate.Code != "RECORD_NOT_FOUND" {
		t.Fatalf("missing record err = %v, want RECORD_NOT_FOUND", err)
	}

	// Signatures: auth_method and snapshot_id NULL (pre-000118 rows).
	mustExec(`INSERT INTO mrp_electronic_signatures(company_id,record_type,record_id,record_version,record_hash,meaning,signer_id,reauthentication_evidence) VALUES($1,'QUALITY_HOLD',$2,'ACTIVE:','h1','Approve',$3,'legacy')`, companyID, holdID, userID)
	sigs, err := svc.ListSignatures(ctx, companyID, "quality-hold", holdID)
	if err != nil || len(sigs) != 1 || sigs[0].AuthMethod != "" || sigs[0].SnapshotID != nil || sigs[0].SignerEmail != email || sigs[0].Meaning != "Approve" {
		t.Fatalf("ListSignatures = %+v, %v", sigs, err)
	}

	// Audit events: filters, paging and total.
	for i := 0; i < 3; i++ {
		mustExec(`INSERT INTO mrp_audit_events(company_id,record_type,record_id,event_type,actor_id,detail) VALUES($1,'QUALITY_HOLD',$2,'ELECTRONIC_SIGNATURE',$3,$4::jsonb)`, companyID, holdID, userID, fmt.Sprintf(`{"meaning":"Approve %d"}`, i))
	}
	mustExec(`INSERT INTO mrp_audit_events(company_id,record_type,record_id,event_type,actor_id) VALUES($1,'BOM',7,'BOM_CREATED',$2)`, companyID, userID)
	all, total, err := svc.ListAuditEvents(ctx, companyID, AuditEventFilter{})
	if err != nil || total != 4 || len(all) != 4 || all[0].EventType != "BOM_CREATED" || all[0].ActorEmail != email {
		t.Fatalf("ListAuditEvents(all) = %+v, %d, %v", all, total, err)
	}
	page, total, err := svc.ListAuditEvents(ctx, companyID, AuditEventFilter{RecordType: "hold", EventType: "electronic_signature", RecordID: holdID, Limit: 2, Offset: 2})
	if err != nil || total != 3 || len(page) != 1 || page[0].Detail["meaning"] != "Approve 0" {
		t.Fatalf("ListAuditEvents(filtered page) = %+v, %d, %v", page, total, err)
	}
	if _, total, err := svc.ListAuditEvents(ctx, companyID, AuditEventFilter{RecordType: "BOM", Limit: 1000, Offset: -5}); err != nil || total != 1 {
		t.Fatalf("ListAuditEvents(clamped) total=%d err=%v", total, err)
	}
}
