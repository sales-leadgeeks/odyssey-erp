package mrp

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

func TestSnapshotQueryLockFlag(t *testing.T) {
	types := []string{"BOM", "WORK_ORDER", "OPERATION", "ROUTING", "INSPECTION", "QUALITY_HOLD", "NCR", "CAPA"}
	for _, recordType := range types {
		t.Run(recordType, func(t *testing.T) {
			locked := strings.TrimSpace(snapshotQuery(recordType, true))
			if !strings.HasSuffix(locked, "FOR UPDATE") {
				t.Errorf("snapshotQuery(%q, true) must end in FOR UPDATE: %s", recordType, locked)
			}
			if strings.Count(locked, "FOR UPDATE") != 1 {
				t.Errorf("snapshotQuery(%q, true) must contain FOR UPDATE once: %s", recordType, locked)
			}
			unlocked := snapshotQuery(recordType, false)
			if unlocked == "" {
				t.Fatalf("snapshotQuery(%q, false) is empty", recordType)
			}
			if strings.Contains(unlocked, "FOR UPDATE") {
				t.Errorf("snapshotQuery(%q, false) must not lock: %s", recordType, unlocked)
			}
			if strings.TrimSpace(strings.TrimSuffix(locked, "FOR UPDATE")) != strings.TrimSpace(unlocked) {
				t.Errorf("snapshotQuery(%q) must differ only by the lock clause", recordType)
			}
		})
	}
	if q := snapshotQuery("NOPE", true); q != "" {
		t.Errorf("unknown type must return an empty query, got %q", q)
	}
}

func TestComplianceSignSentinelsAreUserSafe(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want string
	}{
		{"reauth required", ErrReauthRequired, "reauthentication is required"},
		{"policy unavailable", ErrPolicyUnavailable, "controlled-record policy unavailable"},
		{"policy forbids", ErrPolicyForbidsSignature, "controlled-record policy does not permit a signature"},
		{"version mismatch", ErrRecordVersionMismatch, "record version does not match current server snapshot"},
		{"reauth failed", ErrReauthFailed, "reauthentication failed"},
		{"signer not approver", ErrSignerNotApprover, "signature actor does not hold a policy approver role"},
		{"signer inactive detail", fmt.Errorf("%w: signature actor is inactive", ErrSignerNotApprover), "signature actor does not hold a policy approver role"},
		{"policy has no roles detail", fmt.Errorf("%w: signature policy has no approver roles", ErrSignerNotApprover), "signature actor does not hold a policy approver role"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if !errors.Is(tc.err, ErrInvalidState) {
				t.Errorf("%v must wrap ErrInvalidState", tc.err)
			}
			if got := shared.UserSafeMessage(tc.err); got != tc.want {
				t.Errorf("UserSafeMessage = %q, want %q", got, tc.want)
			}
			wrapped := fmt.Errorf("sign: %w", tc.err)
			if got := shared.UserSafeMessage(wrapped); got != tc.want {
				t.Errorf("UserSafeMessage(wrapped) = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestComplianceServiceNilPoolReturnsErrors(t *testing.T) {
	ctx := context.Background()
	for name, svc := range map[string]*ComplianceService{"nil service": nil, "nil pool": NewComplianceService(nil, nil, false)} {
		t.Run(name, func(t *testing.T) {
			if err := svc.Sign(ctx, 1, 1, SignatureInput{RecordType: "BOM", RecordID: 1, Meaning: "Approve", ReauthToken: "x"}); err == nil {
				t.Error("Sign: expected error")
			}
			if _, err := svc.ListControlledRecordPolicies(ctx, 1); err == nil {
				t.Error("ListControlledRecordPolicies: expected error")
			}
			if _, err := svc.GetControlledRecordPolicy(ctx, 1, "BOM"); err == nil {
				t.Error("GetControlledRecordPolicy: expected error")
			}
			if _, _, err := svc.ListAuditEvents(ctx, 1, AuditEventFilter{}); err == nil {
				t.Error("ListAuditEvents: expected error")
			}
			if _, err := svc.ListSignatures(ctx, 1, "BOM", 1); err == nil {
				t.Error("ListSignatures: expected error")
			}
			if _, _, err := svc.CurrentRecordVersion(ctx, 1, "BOM", 1); err == nil {
				t.Error("CurrentRecordVersion: expected error")
			}
		})
	}
}
