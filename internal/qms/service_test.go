package qms

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestServiceRejectsInvalidRequestsWithoutRepository(t *testing.T) {
	svc := NewService(nil)
	ctx := context.Background()

	tests := []struct {
		name string
		call func() error
	}{
		{"NCR", func() error { _, err := svc.CreateNCR(ctx, CreateNCRRequest{}); return err }},
		{"NCR update", func() error { _, err := svc.UpdateNCR(ctx, 1, 1, UpdateNCRRequest{}); return err }},
		{"NCR status", func() error { _, err := svc.UpdateNCRStatus(ctx, 1, 1, Status("UNKNOWN"), 1); return err }},
		{"disposition", func() error { _, err := svc.RecordDisposition(ctx, RecordDispositionRequest{}); return err }},
		{"CAPA", func() error { _, err := svc.CreateCAPA(ctx, CreateCAPARequest{}); return err }},
		{"CAPA update", func() error { _, err := svc.UpdateCAPA(ctx, 1, 1, UpdateCAPARequest{}); return err }},
		{"CAPA status", func() error { _, err := svc.UpdateCAPAStatus(ctx, 1, 1, Status("UNKNOWN"), 1); return err }},
		{"audit", func() error { _, err := svc.CreateAudit(ctx, CreateAuditRequest{}); return err }},
		{"finding", func() error { _, err := svc.AddFinding(ctx, CreateFindingRequest{}); return err }},
		{"supplier quality", func() error { _, err := svc.CreateSupplierQuality(ctx, CreateSupplierQualityRequest{}); return err }},
		{"supplier audit", func() error { _, err := svc.CreateSupplierAudit(ctx, CreateSupplierAuditRequest{}); return err }},
		{"quality objective", func() error { _, err := svc.CreateQualityObjective(ctx, CreateQualityObjectiveRequest{}); return err }},
		{"measurement", func() error { _, err := svc.RecordMeasurement(ctx, RecordMeasurementRequest{}); return err }},
		{"inspection", func() error { _, err := svc.CreateInspection(ctx, CreateInspectionRequest{}); return err }},
		{"inspection plan", func() error { _, err := svc.CreateInspectionPlan(ctx, CreateInspectionPlanRequest{}); return err }},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.call()
			if err == nil {
				t.Fatal("expected validation error")
			}
			if !strings.HasPrefix(err.Error(), "qms:") {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestNormaliseStatus(t *testing.T) {
	if got := NormaliseStatus(" passed "); got != Status("PASSED") {
		t.Fatalf("status=%q want PASSED", got)
	}
	if got := NormaliseStatus("unknown"); got != NCRStatusOpen {
		t.Fatalf("invalid status=%q want %q", got, NCRStatusOpen)
	}
}

func TestNextNCRStatus(t *testing.T) {
	statuses := []Status{NCRStatusOpen, NCRStatusUnderReview, NCRStatusDispositioned, NCRStatusClosed, NCRStatusCancelled}
	allowed := map[[2]Status]bool{
		{NCRStatusOpen, NCRStatusUnderReview}:      true,
		{NCRStatusOpen, NCRStatusCancelled}:        true,
		{NCRStatusUnderReview, NCRStatusOpen}:      true,
		{NCRStatusUnderReview, NCRStatusCancelled}: true,
		{NCRStatusDispositioned, NCRStatusClosed}:  true,
	}
	for _, from := range statuses {
		for _, to := range statuses {
			err := NextNCRStatus(from, to)
			want := from == to || allowed[[2]Status{from, to}]
			if want && err != nil {
				t.Errorf("%s -> %s: unexpected error %v", from, to, err)
			}
			if !want && !errors.Is(err, ErrInvalidTransition) {
				t.Errorf("%s -> %s: err=%v want ErrInvalidTransition", from, to, err)
			}
		}
	}
	for _, pair := range [][2]Status{{"BOGUS", NCRStatusOpen}, {NCRStatusOpen, "BOGUS"}, {NCRStatusOpen, CAPAStatusVerifying}} {
		if err := NextNCRStatus(pair[0], pair[1]); !errors.Is(err, ErrInvalidTransition) {
			t.Errorf("%s -> %s: err=%v want ErrInvalidTransition", pair[0], pair[1], err)
		}
	}
}

func TestNextCAPAStatus(t *testing.T) {
	statuses := []Status{CAPAStatusOpen, CAPAStatusInProgress, CAPAStatusVerifying, CAPAStatusEffective, CAPAStatusClosed}
	allowed := map[[2]Status]bool{
		{CAPAStatusOpen, CAPAStatusInProgress}:      true,
		{CAPAStatusInProgress, CAPAStatusVerifying}: true,
		{CAPAStatusVerifying, CAPAStatusInProgress}: true,
		{CAPAStatusVerifying, CAPAStatusEffective}:  true,
		{CAPAStatusEffective, CAPAStatusClosed}:     true,
	}
	for _, from := range statuses {
		for _, to := range statuses {
			err := NextCAPAStatus(from, to)
			want := from == to || allowed[[2]Status{from, to}]
			if want && err != nil {
				t.Errorf("%s -> %s: unexpected error %v", from, to, err)
			}
			if !want && !errors.Is(err, ErrInvalidTransition) {
				t.Errorf("%s -> %s: err=%v want ErrInvalidTransition", from, to, err)
			}
		}
	}
	for _, pair := range [][2]Status{{"BOGUS", CAPAStatusOpen}, {CAPAStatusOpen, "BOGUS"}, {CAPAStatusOpen, NCRStatusCancelled}} {
		if err := NextCAPAStatus(pair[0], pair[1]); !errors.Is(err, ErrInvalidTransition) {
			t.Errorf("%s -> %s: err=%v want ErrInvalidTransition", pair[0], pair[1], err)
		}
	}
}

// The status routes refuse the targets owned by RecordDisposition and
// VerifyCAPA before touching the repository.
func TestStatusRoutesRefuseActionOwnedTargets(t *testing.T) {
	svc := NewService(nil)
	ctx := context.Background()
	if _, err := svc.UpdateNCRStatus(ctx, 1, 1, NCRStatusDispositioned, 1); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("NCR DISPOSITIONED: err=%v want ErrInvalidTransition", err)
	}
	if _, err := svc.UpdateCAPAStatus(ctx, 1, 1, CAPAStatusEffective, 1); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("CAPA EFFECTIVE: err=%v want ErrInvalidTransition", err)
	}
}

func TestDispositionAndVerifyValidateWithoutRepository(t *testing.T) {
	svc := NewService(nil)
	ctx := context.Background()
	_, err := svc.RecordDisposition(ctx, RecordDispositionRequest{CompanyID: 1, NCRID: 1, DispositionType: "BURN", ApprovedBy: 2, ActorID: 2})
	if !errors.Is(err, ErrInvalidDispositionType) {
		t.Fatalf("disposition type: err=%v want ErrInvalidDispositionType", err)
	}
	if _, err := svc.VerifyCAPA(ctx, 1, 1, 2, "  "); !errors.Is(err, ErrVerificationResultRequired) {
		t.Fatalf("verify: err=%v want ErrVerificationResultRequired", err)
	}
}
