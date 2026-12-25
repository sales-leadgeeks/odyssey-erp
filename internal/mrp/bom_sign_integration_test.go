//go:build integration

package mrp

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/crypto/bcrypt"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/signin"
)

// TestSignBOMEndToEnd signs a BOM through ComplianceService.Sign against a
// migrated database (PG_DSN): an active policy that requires a signature and
// reauthentication, an approver holding the policy role, and password
// reauthentication. The BOM snapshot query once selected a column mrp_boms
// does not have, so BOM signing always failed with SNAPSHOT_LOAD_FAILED.
// mrp_electronic_signatures, mrp_record_snapshots and mrp_audit_events are
// immutable, so the rows created here are left behind; use a disposable
// database.
func TestSignBOMEndToEnd(t *testing.T) {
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

	const password = "bom-sign-pass"
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	suffix := time.Now().UnixNano()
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
	var companyID, userID, roleID, categoryID, unitID, productID, componentID, bomID int64
	mustScan(&companyID, `INSERT INTO companies(code,name) VALUES($1,'MRP BOM sign') RETURNING id`, fmt.Sprintf("MRPBOM-%d", suffix))
	mustScan(&userID, `INSERT INTO users(email,password_hash) VALUES($1,$2) RETURNING id`, fmt.Sprintf("mrp-bom-sign-%d@example.test", suffix), string(hash))
	role := fmt.Sprintf("bom_approver_%d", suffix)
	mustScan(&roleID, `INSERT INTO roles(name) VALUES($1) RETURNING id`, role)
	mustExec(`INSERT INTO user_roles(user_id,role_id) VALUES($1,$2)`, userID, roleID)
	mustScan(&categoryID, `INSERT INTO categories(code,name) VALUES($1,'BOM sign') RETURNING id`, fmt.Sprintf("BOMCAT-%d", suffix))
	mustScan(&unitID, `INSERT INTO units(code,name) VALUES($1,'BOM sign unit') RETURNING id`, fmt.Sprintf("BOMU-%d", suffix))
	mustScan(&productID, `INSERT INTO products(company_id,sku,name,category_id,unit_id,price) VALUES($1,$2,'BOM parent',$3,$4,0) RETURNING id`, companyID, fmt.Sprintf("BOMP-%d", suffix), categoryID, unitID)
	mustScan(&componentID, `INSERT INTO products(company_id,sku,name,category_id,unit_id,price) VALUES($1,$2,'BOM component',$3,$4,0) RETURNING id`, companyID, fmt.Sprintf("BOMC-%d", suffix), categoryID, unitID)
	mustScan(&bomID, `INSERT INTO mrp_boms(company_id,product_id,version,effective_from,created_by) VALUES($1,$2,'R1',CURRENT_DATE,$3) RETURNING id`, companyID, productID, userID)
	mustExec(`INSERT INTO mrp_bom_lines(bom_id,component_product_id,quantity) VALUES($1,$2,2)`, bomID, componentID)
	// Upper-case role in the policy: role matching is case-insensitive.
	mustExec(`INSERT INTO mrp_controlled_record_policies(company_id,record_type,requires_signature,reauthentication_required,active,approver_roles) VALUES($1,'BOM',true,true,true,ARRAY[UPPER($2)])`, companyID, role)

	version, recordHash, err := svc.CurrentRecordVersion(ctx, companyID, "BOM", bomID)
	if err != nil {
		t.Fatalf("CurrentRecordVersion(BOM): %v", err)
	}
	if version != "R1:DRAFT" || len(recordHash) != 64 {
		t.Fatalf("CurrentRecordVersion(BOM) = %q, %q; want R1:DRAFT and a sha256 hex hash", version, recordHash)
	}

	in := SignatureInput{RecordType: "bom", RecordID: bomID, RecordVersion: version, Meaning: "Approve: structure verified", ReauthToken: "wrong-password"}
	if err := svc.Sign(ctx, companyID, userID, in); !errors.Is(err, ErrReauthFailed) {
		t.Fatalf("Sign with a wrong password: err = %v, want ErrReauthFailed", err)
	}
	stale := in
	stale.RecordVersion, stale.ReauthToken = "R0", password
	if err := svc.Sign(ctx, companyID, userID, stale); !errors.Is(err, ErrRecordVersionMismatch) {
		t.Fatalf("Sign with a stale version: err = %v, want ErrRecordVersionMismatch", err)
	}
	in.ReauthToken = password
	// Where roles belong to a company, the one of the record counts and nothing else.
	inCompany := NewComplianceService(pool, signin.NewChecker(nil, nil, nil), true)
	refused := func(why string) {
		t.Helper()
		if err := inCompany.Sign(ctx, companyID, userID, in); !errors.Is(err, ErrSignerNotApprover) {
			t.Fatalf("Sign with %s: err = %v, want ErrSignerNotApprover", why, err)
		}
	}
	refused("the role in no company")
	var otherID int64
	mustScan(&otherID, `INSERT INTO companies(code,name) VALUES($1,'MRP other') RETURNING id`, fmt.Sprintf("MRPOTH-%d", suffix))
	mustExec(`INSERT INTO rbac_user_role_assignments(company_id,user_id,role_id) VALUES($1,$2,$3)`, otherID, userID, roleID)
	refused("the role in another company")
	mustExec(`INSERT INTO rbac_user_role_assignments(company_id,user_id,role_id,valid_from,valid_to) VALUES($1,$2,$3,NOW()-INTERVAL '2 days',NOW()-INTERVAL '1 day')`, companyID, userID, roleID)
	refused("a role that has ended")
	mustExec(`UPDATE rbac_user_role_assignments SET valid_to=NULL WHERE company_id=$1 AND user_id=$2`, companyID, userID)
	mustExec(`DELETE FROM user_roles WHERE user_id=$1`, userID)
	if err := svc.Sign(ctx, companyID, userID, in); !errors.Is(err, ErrSignerNotApprover) {
		t.Fatalf("Sign without the role in the installation: err = %v", err)
	}
	if err := inCompany.Sign(ctx, companyID, userID, in); err != nil {
		t.Fatalf("Sign(BOM): %v", err)
	}

	sigs, err := svc.ListSignatures(ctx, companyID, "BOM", bomID)
	if err != nil {
		t.Fatalf("ListSignatures(BOM): %v", err)
	}
	if len(sigs) != 1 {
		t.Fatalf("signatures = %+v, want exactly one", sigs)
	}
	sig := sigs[0]
	if sig.RecordType != "BOM" || sig.RecordVersion != "R1:DRAFT" || sig.SignerID != userID || sig.RecordHash != recordHash || sig.AuthMethod != "PASSWORD" || sig.Meaning != "Approve: structure verified" || sig.SnapshotID == nil {
		t.Fatalf("signature = %+v", sig)
	}
	var snapshotHash string
	if err := pool.QueryRow(ctx, `SELECT s.record_hash FROM mrp_electronic_signatures e JOIN mrp_record_snapshots s ON s.id = e.snapshot_id WHERE e.company_id=$1 AND e.record_type='BOM' AND e.record_id=$2`, companyID, bomID).Scan(&snapshotHash); err != nil {
		t.Fatal(err)
	}
	if snapshotHash != recordHash {
		t.Fatalf("snapshot hash = %q, want the gate page hash %q", snapshotHash, recordHash)
	}
	var audits int64
	mustScan(&audits, `SELECT COUNT(*) FROM mrp_audit_events WHERE company_id=$1 AND record_type='BOM' AND record_id=$2 AND event_type='ELECTRONIC_SIGNATURE'`, companyID, bomID)
	if audits != 1 {
		t.Fatalf("ELECTRONIC_SIGNATURE audit events = %d, want 1", audits)
	}

	// What was signed as a draft is not signed any more once it is approved, nor when a later recipe ends it.
	repo := NewRepository(pool)
	today := time.Now().In(shared.BusinessLocation)
	if _, err := repo.ApproveBOM(ctx, companyID, bomID, userID, "agreed"); err != nil {
		t.Fatal(err)
	}
	in.RecordVersion = ""
	for _, want := range []string{"R1:APPROVED", "R1:APPROVED:" + today.AddDate(0, 0, 9).Format(time.DateOnly)} {
		if version, _, err = svc.CurrentRecordVersion(ctx, companyID, "BOM", bomID); err != nil || version != want {
			t.Fatalf("CurrentRecordVersion(BOM) = %q, %v; want %q", version, err, want)
		}
		if err := inCompany.Sign(ctx, companyID, userID, in); err != nil {
			t.Fatalf("Sign(%s): %v", want, err)
		}
		next, err := repo.CreateBOMRevision(ctx, companyID, bomID, userID, BOMRevisionInput{Version: "R2 after " + want, EffectiveFrom: today.AddDate(0, 0, 10), ChangeReason: "x"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := repo.ApproveBOM(ctx, companyID, next.ID, userID, "agreed"); err != nil {
			t.Fatal(err)
		}
	}

	// A signature on a record that this module kept before quality did is not one on the record with its number.
	var ncrID int64
	mustScan(&ncrID, `INSERT INTO ncrs(company_id,number,title,source_type,detected_by,created_by) VALUES($1,'N-1','x','PRODUCTION',$2,$2) RETURNING id`, companyID, userID)
	mustExec(`INSERT INTO mrp_electronic_signatures(company_id,record_type,record_id,record_version,record_hash,meaning,signer_id,reauthentication_evidence) VALUES($1,'NCR',$2,'OPEN:','x','Approve',$3,'x')`, companyID, ncrID, userID)
	mustExec(`INSERT INTO mrp_controlled_record_policies(company_id,record_type,requires_signature,approver_roles) VALUES($1,'NCR',true,ARRAY[$2])`, companyID, role)
	if err := inCompany.Sign(ctx, companyID, userID, SignatureInput{RecordType: "NCR", RecordID: ncrID, Meaning: "Approve", ReauthToken: password}); err != nil {
		t.Fatalf("Sign(NCR): %v", err)
	}
	if sigs, err = svc.ListSignatures(ctx, companyID, "NCR", ncrID); err != nil || len(sigs) != 2 || sigs[0].Former || !sigs[1].Former || !strings.HasPrefix(sigs[0].RecordVersion, qualityVersion) {
		t.Fatalf("signatures of the nonconformity = %+v, %v", sigs, err)
	}
}
