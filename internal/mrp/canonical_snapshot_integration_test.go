//go:build integration

package mrp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// TestQualityHoldSnapshotFromQMSHolds loads QUALITY_HOLD snapshots against a
// migrated database (PG_DSN): a WORK_ORDER hold of the company in qms_holds
// loads, and its version follows the release; a hold of another company or
// of another module is RECORD_NOT_FOUND.
func TestQualityHoldSnapshotFromQMSHolds(t *testing.T) {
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

	suffix := time.Now().UnixNano()
	var companyID, otherCompanyID, userID int64
	mustScan := func(dst *int64, sql string, args ...any) {
		t.Helper()
		if err := pool.QueryRow(ctx, sql, args...).Scan(dst); err != nil {
			t.Fatal(err)
		}
	}
	mustScan(&companyID, `INSERT INTO companies(code,name) VALUES($1,'MRP snapshot') RETURNING id`, fmt.Sprintf("MRPSNAP-%d", suffix))
	mustScan(&otherCompanyID, `INSERT INTO companies(code,name) VALUES($1,'MRP snapshot other') RETURNING id`, fmt.Sprintf("MRPSNAPO-%d", suffix))
	mustScan(&userID, `INSERT INTO users(email,password_hash) VALUES($1,'test') RETURNING id`, fmt.Sprintf("mrp-snap-%d@example.test", suffix))
	var holdID, otherCompanyHold, inspectionHold int64
	mustScan(&holdID, `INSERT INTO qms_holds(company_id,reference_module,reference_id,reason,created_by) VALUES($1,'WORK_ORDER',42,'snapshot hold',$2) RETURNING id`, companyID, userID)
	mustScan(&otherCompanyHold, `INSERT INTO qms_holds(company_id,reference_module,reference_id,reason,created_by) VALUES($1,'WORK_ORDER',42,'other company hold',$2) RETURNING id`, otherCompanyID, userID)
	mustScan(&inspectionHold, `INSERT INTO qms_holds(company_id,reference_module,reference_id,reason,created_by) VALUES($1,'INSPECTION',7,'inspection hold',$2) RETURNING id`, companyID, userID)
	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, `DELETE FROM qms_holds WHERE company_id IN ($1,$2)`, companyID, otherCompanyID)
		_, _ = pool.Exec(ctx, `DELETE FROM companies WHERE id IN ($1,$2)`, companyID, otherCompanyID)
		_, _ = pool.Exec(ctx, `DELETE FROM users WHERE id=$1`, userID)
	})

	load := func(id int64) (canonicalRecordSnapshot, error) {
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		return loadCanonicalRecordSnapshot(ctx, tx, companyID, "QUALITY_HOLD", id, true)
	}

	snap, err := load(holdID)
	if err != nil {
		t.Fatalf("load hold snapshot: %v", err)
	}
	if snap.RecordVersion != "ACTIVE:" {
		t.Fatalf("active hold version = %q, want ACTIVE:", snap.RecordVersion)
	}
	var doc struct {
		Record struct {
			Reason          string `json:"reason"`
			ReferenceModule string `json:"reference_module"`
		} `json:"record"`
	}
	if err := json.Unmarshal(snap.CanonicalJSON, &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Record.Reason != "snapshot hold" || doc.Record.ReferenceModule != "WORK_ORDER" {
		t.Fatalf("snapshot record = %+v", doc.Record)
	}

	if _, err := pool.Exec(ctx, `UPDATE qms_holds SET status='RELEASED', released_by=$2, released_at=now() WHERE id=$1`, holdID, userID); err != nil {
		t.Fatal(err)
	}
	released, err := load(holdID)
	if err != nil {
		t.Fatalf("load released hold snapshot: %v", err)
	}
	if released.RecordVersion == snap.RecordVersion || released.Hash == snap.Hash {
		t.Fatal("the release did not change the snapshot version and hash")
	}

	for name, id := range map[string]int64{"other company": otherCompanyHold, "inspection module": inspectionHold} {
		_, err := load(id)
		var gate *ComplianceGateError
		if !errors.As(err, &gate) || gate.Code != "RECORD_NOT_FOUND" {
			t.Errorf("%s hold: err = %v, want RECORD_NOT_FOUND", name, err)
		}
	}
}
