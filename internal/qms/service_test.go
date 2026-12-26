package qms

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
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

// requireValidationError fails unless err is a *ValidationError that
// unwraps to shared.ErrValidation (the JSON handlers' 400 contract).
func requireValidationError(t *testing.T, err error) {
	t.Helper()
	var ve *ValidationError
	if !errors.As(err, &ve) {
		t.Fatalf("err=%v want *ValidationError", err)
	}
	if !errors.Is(err, shared.ErrValidation) {
		t.Fatalf("err=%v does not unwrap to shared.ErrValidation", err)
	}
	if shared.HTTPStatus(err) != 400 {
		t.Fatalf("HTTPStatus=%d want 400", shared.HTTPStatus(err))
	}
}

func TestSupplierQualityRatingValidation(t *testing.T) {
	base := CreateSupplierQualityRequest{CompanyID: 1, SupplierID: 1, ActorID: 1}
	for _, tt := range []struct {
		name   string
		rating float64
		ok     bool
	}{
		{"NaN", math.NaN(), false},
		{"+Inf", math.Inf(1), false},
		{"-Inf", math.Inf(-1), false},
		{"101", 101, false},
		{"-1", -1, false},
		{"1e7", 1e7, false},
		{"0", 0, true},
		{"100", 100, true},
		{"55.5", 55.5, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			req := base
			req.QualityRating = tt.rating
			err := req.Validate()
			if tt.ok {
				if err != nil {
					t.Fatalf("unexpected error %v", err)
				}
				return
			}
			requireValidationError(t, err)
		})
	}
}

func TestSPCChartValidation(t *testing.T) {
	valid := SPCChart{CompanyID: 1, Name: "c", Characteristic: "d", UCL: 10.5, UWL: 10.3, TargetValue: 10, LWL: 9.7, LCL: 9.5, SampleIntervalMin: 30}
	if err := valid.Validate(); err != nil {
		t.Fatalf("valid chart: %v", err)
	}
	equalLimits := valid
	equalLimits.UWL, equalLimits.LWL = valid.UCL, valid.LCL
	if err := equalLimits.Validate(); err != nil {
		t.Fatalf("warning limits equal to the control limits: %v", err)
	}
	negative := SPCChart{Name: "c", Characteristic: "d", UCL: -1, UWL: -2, TargetValue: -3, LWL: -4, LCL: -5}
	if err := negative.Validate(); err != nil {
		t.Fatalf("negative limits are valid values: %v", err)
	}

	for _, tt := range []struct {
		name string
		mut  func(c *SPCChart)
	}{
		{"name required", func(c *SPCChart) { c.Name = "" }},
		{"characteristic required", func(c *SPCChart) { c.Characteristic = " " }},
		{"UCL NaN", func(c *SPCChart) { c.UCL = math.NaN() }},
		{"LCL -Inf", func(c *SPCChart) { c.LCL = math.Inf(-1) }},
		{"UWL +Inf", func(c *SPCChart) { c.UWL = math.Inf(1) }},
		{"LWL NaN", func(c *SPCChart) { c.LWL = math.NaN() }},
		{"target NaN", func(c *SPCChart) { c.TargetValue = math.NaN() }},
		{"UCL 1e7", func(c *SPCChart) { c.UCL = 1e7 }},
		{"LCL -1e7", func(c *SPCChart) { c.LCL = -1e7 }},
		{"UCL 1e6", func(c *SPCChart) { c.UCL = 1e6 }},
		{"UCL not above LCL", func(c *SPCChart) { c.UCL = c.LCL }},
		{"LWL below LCL", func(c *SPCChart) { c.LWL = 9.4 }},
		{"target below LWL", func(c *SPCChart) { c.TargetValue = 9.6 }},
		{"target above UWL", func(c *SPCChart) { c.TargetValue = 10.4 }},
		{"UWL above UCL", func(c *SPCChart) { c.UWL = 101 }},
		{"sample interval -1", func(c *SPCChart) { c.SampleIntervalMin = -1 }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := valid
			tt.mut(&c)
			requireValidationError(t, c.Validate())
		})
	}
}

// The service validates before it touches the (nil) repository.
func TestSPCServiceValidatesWithoutRepository(t *testing.T) {
	svc := NewService(nil)
	ctx := context.Background()
	_, err := svc.CreateSPCChart(ctx, SPCChart{Name: "c", Characteristic: "d", UCL: 1e7, LCL: 0}, 1)
	requireValidationError(t, err)

	for _, tt := range []struct {
		name  string
		value float64
	}{
		{"NaN", math.NaN()},
		{"+Inf", math.Inf(1)},
		{"-Inf", math.Inf(-1)},
		{"1e7", 1e7},
		{"-1e7", -1e7},
		{"1e6", 1e6},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := svc.RecordSPCSample(ctx, 1, SPCSample{ChartID: 1, Value: tt.value})
			requireValidationError(t, err)
		})
	}
	_, err = svc.RecordSPCSample(ctx, 1, SPCSample{Value: 1})
	requireValidationError(t, err)
}

func TestSPCSampleValueValidation(t *testing.T) {
	for _, v := range []float64{-1, 0, 101, 999999.9999, -999999.9999} {
		if err := validateSPCValue("value", v); err != nil {
			t.Errorf("value %v: unexpected error %v", v, err)
		}
	}
}

func TestAuditPlannedDatesValidation(t *testing.T) {
	start := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
	before := start.AddDate(0, 0, -1)
	after := start.AddDate(0, 0, 1)
	base := CreateAuditRequest{CompanyID: 1, Title: "a", LeadAuditorID: 1, ActorID: 1}

	for _, tt := range []struct {
		name       string
		start, end *time.Time
		ok         bool
	}{
		{"both unset", nil, nil, true},
		{"start only", &start, nil, true},
		{"end only", nil, &start, true},
		{"same day", &start, &start, true},
		{"end after start", &start, &after, true},
		{"end before start", &start, &before, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			req := base
			req.PlannedStart, req.PlannedEnd = tt.start, tt.end
			err := req.Validate()
			if tt.ok {
				if err != nil {
					t.Fatalf("unexpected error %v", err)
				}
				return
			}
			requireValidationError(t, err)
		})
	}
}

func TestUserMessageShowsValidationReason(t *testing.T) {
	err := fmt.Errorf("wrapped: %w", invalidf("Quality rating must be between 0 and %d.", 100))
	if got := UserMessage(err); got != "Quality rating must be between 0 and 100." {
		t.Fatalf("UserMessage=%q", got)
	}
	if got := err.Error(); got != "wrapped: qms: Quality rating must be between 0 and 100." {
		t.Fatalf("Error=%q", got)
	}
	if got := UserMessage(errors.New("pg: boom")); got != shared.UserSafeMessage(errors.New("pg: boom")) {
		t.Fatalf("unknown error leaked: %q", got)
	}
}

// TestSourceTypeValidation: CreateNCRRequest and CreateCAPARequest accept
// only their source vocabularies (the 000143 CHECKs), after uppercase and
// trim, so mrp.ncr.requested / mrp.capa.requested payloads with an unknown
// value fail in Go instead of on the database CHECK.
func TestSourceTypeValidation(t *testing.T) {
	ncr := CreateNCRRequest{CompanyID: 1, Title: "t", DetectedBy: 1, ActorID: 1}
	for _, tt := range []struct {
		source string
		ok     bool
	}{
		{"INTERNAL", true}, {"SUPPLIER", true}, {"CUSTOMER", true}, {"AUDIT", true},
		{"PRODUCTION", true}, {"INSPECTION", true}, {" inspection ", true},
		{"", false}, {"MRP", false}, {"NCR", false}, {"BOGUS", false},
	} {
		t.Run("NCR "+tt.source, func(t *testing.T) {
			req := ncr
			req.SourceType = tt.source
			err := req.Validate()
			if tt.ok {
				if err != nil {
					t.Fatalf("unexpected error %v", err)
				}
				return
			}
			requireValidationError(t, err)
		})
	}

	capa := CreateCAPARequest{CompanyID: 1, Title: "t", OwnerID: 1, ActorID: 1}
	for _, tt := range []struct {
		source string
		ok     bool
	}{
		{"NCR", true}, {"AUDIT", true}, {"CUSTOMER_COMPLAINT", true}, {"REGULATORY", true},
		{"INTERNAL", true}, {" ncr", true},
		{"", false}, {"INSPECTION", false}, {"SUPPLIER", false}, {"BOGUS", false},
	} {
		t.Run("CAPA "+tt.source, func(t *testing.T) {
			req := capa
			req.SourceType = tt.source
			err := req.Validate()
			if tt.ok {
				if err != nil {
					t.Fatalf("unexpected error %v", err)
				}
				return
			}
			requireValidationError(t, err)
		})
	}
}

// TestNCRSeverityDefaultAndValidation: mrp.ncr.requested sends no severity or
// category, so CreateNCR defaults an empty severity to MAJOR and an empty
// category to MATERIAL (the ncrs column defaults) after uppercase and trim;
// Validate refuses any non-empty severity outside MINOR/MAJOR/CRITICAL so the
// 000143 chk_ncrs_severity CHECK is never what rejects it.
func TestNCRSeverityDefaultAndValidation(t *testing.T) {
	for _, tt := range []struct {
		severity, category         string
		wantSeverity, wantCategory string
	}{
		{"", "", "MAJOR", "MATERIAL"},
		{"  ", " ", "MAJOR", "MATERIAL"},
		{" minor ", "process", "MINOR", "PROCESS"},
		{"Critical", "PRODUCT", "CRITICAL", "PRODUCT"},
	} {
		got := normaliseNCRRequest(CreateNCRRequest{Severity: tt.severity, Category: tt.category, SourceType: " inspection "})
		if got.Severity != tt.wantSeverity || got.Category != tt.wantCategory || got.SourceType != "INSPECTION" {
			t.Fatalf("normaliseNCRRequest(%q,%q) = %q,%q,%q", tt.severity, tt.category, got.Severity, got.Category, got.SourceType)
		}
	}

	ncr := CreateNCRRequest{CompanyID: 1, Title: "t", SourceType: "INSPECTION", DetectedBy: 1, ActorID: 1}
	for _, tt := range []struct {
		severity string
		ok       bool
	}{
		{"", true}, {"MINOR", true}, {"MAJOR", true}, {"CRITICAL", true}, {" major ", true},
		{"LOW", false}, {"HIGH", false}, {"BOGUS", false},
	} {
		t.Run("severity "+tt.severity, func(t *testing.T) {
			req := ncr
			req.Severity = tt.severity
			err := req.Validate()
			if tt.ok {
				if err != nil {
					t.Fatalf("unexpected error %v", err)
				}
				return
			}
			requireValidationError(t, err)
		})
	}
}

func TestNormaliseHoldModule(t *testing.T) {
	tests := []struct {
		in, want string
	}{
		{"MRP", HoldModuleWorkOrder},
		{"MRP_WORK_ORDER", HoldModuleWorkOrder},
		{"WORK_ORDER", HoldModuleWorkOrder},
		{" mrp ", HoldModuleWorkOrder},
		{"work_order", HoldModuleWorkOrder},
		{"grn", HoldModuleGRN},
		{" Product", HoldModuleProduct},
		{"INSPECTION", HoldModuleInspection},
		{"procurement", HoldModuleGRN},
		{"MANUFACTURING", HoldModuleWorkOrder},
		{"", ""},
	}
	for _, tt := range tests {
		if got := NormaliseHoldModule(tt.in); got != tt.want {
			t.Errorf("NormaliseHoldModule(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestCreateCAPARequestRejectsNonPositiveNCRID(t *testing.T) {
	base := CreateCAPARequest{CompanyID: 1, Title: "t", OwnerID: 2, ActorID: 2, SourceType: "NCR"}
	for _, id := range []int64{0, -3} {
		req := base
		req.NCRID = &id
		err := req.Validate()
		if !errors.Is(err, shared.ErrValidation) {
			t.Fatalf("NCRID %d: want validation error, got %v", id, err)
		}
	}
	ok := int64(5)
	req := base
	req.NCRID = &ok
	if err := req.Validate(); err != nil {
		t.Fatalf("NCRID 5: unexpected error %v", err)
	}
	// The service refuses it before touching the repository.
	zero := int64(0)
	req.NCRID = &zero
	if _, err := NewService(nil).CreateCAPA(context.Background(), req); !errors.Is(err, shared.ErrValidation) {
		t.Fatalf("CreateCAPA with NCRID 0: want validation error, got %v", err)
	}
}

func TestResolveCAPANCRLink(t *testing.T) {
	i64 := func(v int64) *int64 { return &v }
	tests := []struct {
		name         string
		req          CreateCAPARequest
		want         *int64
		wantExplicit bool
	}{
		{"derived from NCR source", CreateCAPARequest{SourceType: "NCR", SourceID: i64(7)}, i64(7), false},
		{"derived, lower-case source type", CreateCAPARequest{SourceType: " ncr ", SourceID: i64(7)}, i64(7), false},
		{"explicit wins over source", CreateCAPARequest{SourceType: "NCR", SourceID: i64(7), NCRID: i64(9)}, i64(9), true},
		{"explicit with another source type", CreateCAPARequest{SourceType: "AUDIT", NCRID: i64(9)}, i64(9), true},
		{"audit source is not a link", CreateCAPARequest{SourceType: "AUDIT", SourceID: i64(7)}, nil, false},
		{"NCR source without id", CreateCAPARequest{SourceType: "NCR"}, nil, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, explicit := ResolveCAPANCRLink(tt.req)
			if explicit != tt.wantExplicit {
				t.Fatalf("explicit = %v, want %v", explicit, tt.wantExplicit)
			}
			switch {
			case tt.want == nil && got != nil:
				t.Fatalf("got %d, want nil", *got)
			case tt.want != nil && (got == nil || *got != *tt.want):
				t.Fatalf("got %v, want %d", got, *tt.want)
			}
		})
	}
}

// CAPANCRLinkDecision: an explicit link to a missing, closed or cancelled
// NCR is refused; a derived one is dropped without error (plan M3); an open
// NCR keeps the link either way; other load errors pass through.
func TestCAPANCRLinkDecision(t *testing.T) {
	boom := errors.New("boom")
	tests := []struct {
		name     string
		status   Status
		loadErr  error
		explicit bool
		wantKeep bool
		wantErr  error
	}{
		{"explicit open", NCRStatusOpen, nil, true, true, nil},
		{"explicit dispositioned", NCRStatusDispositioned, nil, true, true, nil},
		{"derived under review", NCRStatusUnderReview, nil, false, true, nil},
		{"explicit closed", NCRStatusClosed, nil, true, false, ErrNCRNotLinkable},
		{"explicit cancelled", NCRStatusCancelled, nil, true, false, ErrNCRNotLinkable},
		{"derived closed", NCRStatusClosed, nil, false, false, nil},
		{"derived cancelled", NCRStatusCancelled, nil, false, false, nil},
		{"explicit missing", "", ErrNCRNotFound, true, false, ErrNCRNotFound},
		{"derived missing", "", ErrNCRNotFound, false, false, nil},
		{"derived other error", "", boom, false, false, boom},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			keep, err := CAPANCRLinkDecision(NonConformanceReport{ID: 7, Status: tt.status}, tt.loadErr, tt.explicit)
			if keep != tt.wantKeep {
				t.Fatalf("keep = %v, want %v", keep, tt.wantKeep)
			}
			if tt.wantErr == nil && err != nil {
				t.Fatalf("err = %v, want nil", err)
			}
			if tt.wantErr != nil && !errors.Is(err, tt.wantErr) {
				t.Fatalf("err = %v, want %v", err, tt.wantErr)
			}
		})
	}
	if got := UserMessage(fmt.Errorf("%w: NCR 7 is CLOSED", ErrNCRNotLinkable)); !strings.Contains(got, "closed or cancelled NCR") {
		t.Fatalf("UserMessage = %q", got)
	}
}

// ValidateHoldScope (and CreateQualityHold before any repository call,
// repo nil here) refuses a PRODUCT hold whose ProductID differs from its
// ReferenceID, a lot without a product, and non-positive ids.
func TestValidateHoldScope(t *testing.T) {
	ptr := func(v int64) *int64 { return &v }
	tests := []struct {
		name string
		req  CreateQualityHoldRequest
		ok   bool
	}{
		{"product hold, same product", CreateQualityHoldRequest{ReferenceModule: HoldModuleProduct, ReferenceID: 5, ProductID: ptr(5)}, true},
		{"product hold, other product", CreateQualityHoldRequest{ReferenceModule: HoldModuleProduct, ReferenceID: 5, ProductID: ptr(6)}, false},
		{"work order hold with product and lot", CreateQualityHoldRequest{ReferenceModule: HoldModuleWorkOrder, ReferenceID: 9, ProductID: ptr(6), LotID: ptr(3)}, true},
		{"lot without product", CreateQualityHoldRequest{ReferenceModule: HoldModuleWorkOrder, ReferenceID: 9, LotID: ptr(3)}, false},
		{"zero warehouse", CreateQualityHoldRequest{ReferenceModule: HoldModuleWorkOrder, ReferenceID: 9, WarehouseID: ptr(0)}, false},
		{"negative product", CreateQualityHoldRequest{ReferenceModule: HoldModuleWorkOrder, ReferenceID: 9, ProductID: ptr(-1)}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateHoldScope(tt.req)
			if tt.ok && err != nil {
				t.Fatalf("err = %v, want nil", err)
			}
			if !tt.ok && !errors.Is(err, ErrInvalidHoldScope) {
				t.Fatalf("err = %v, want ErrInvalidHoldScope", err)
			}
		})
	}

	svc := NewService(nil)
	_, err := svc.CreateQualityHold(context.Background(), CreateQualityHoldRequest{
		CompanyID: 1, ActorID: 1, ReferenceModule: "product", ReferenceID: 5, ProductID: ptr(6),
	})
	if !errors.Is(err, ErrInvalidHoldScope) {
		t.Fatalf("CreateQualityHold err = %v, want ErrInvalidHoldScope", err)
	}
}

func TestNCROpenCAPAsUserMessage(t *testing.T) {
	err := fmt.Errorf("%w: NCR 4 has 2 open CAPA(s)", ErrNCROpenCAPAs)
	if got := UserMessage(err); !strings.Contains(got, "open CAPAs") {
		t.Fatalf("UserMessage = %q", got)
	}
}

// RecordInspectionResults validates before touching the repository (nil
// here): no results, a blank characteristic name, an over-long field, or a
// missing company or actor are refused; the first three as *ValidationError.
func TestRecordInspectionResultsValidation(t *testing.T) {
	svc := NewService(nil)
	ctx := context.Background()
	ok := []InspectionResultInput{{CharacteristicName: "diameter", IsConforming: true}}
	tests := []struct {
		name       string
		companyID  int64
		actorID    int64
		results    []InspectionResultInput
		validation bool
	}{
		{"no results", 1, 1, nil, true},
		{"blank name", 1, 1, []InspectionResultInput{{CharacteristicName: "  ", IsConforming: true}}, true},
		{"long actual value", 1, 1, []InspectionResultInput{{CharacteristicName: "d", ActualValue: strings.Repeat("x", 201)}}, true},
		{"no company", 0, 1, ok, false},
		{"no actor", 1, 0, ok, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := svc.RecordInspectionResults(ctx, 1, tt.companyID, tt.results, tt.actorID)
			if err == nil {
				t.Fatal("expected an error")
			}
			if got := errors.Is(err, shared.ErrValidation); got != tt.validation {
				t.Fatalf("validation error = %v, want %v (%v)", got, tt.validation, err)
			}
		})
	}
	if err := ValidateInspectionResults([]InspectionResultInput{{CharacteristicName: strings.Repeat("é", 200)}}); err != nil {
		t.Fatalf("200 characters fit the column: %v", err)
	}
}

func TestInspectionPassedFold(t *testing.T) {
	yes := InspectionResultInput{CharacteristicName: "a", IsConforming: true}
	no := InspectionResultInput{CharacteristicName: "b", IsConforming: false}
	tests := []struct {
		name    string
		results []InspectionResultInput
		pass    bool
		first   string
	}{
		{"all conforming", []InspectionResultInput{yes, yes}, true, ""},
		{"one non-conforming", []InspectionResultInput{yes, no}, false, "b"},
		{"first non-conforming wins", []InspectionResultInput{no, {CharacteristicName: "c"}}, false, "b"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := InspectionPassed(tt.results); got != tt.pass {
				t.Fatalf("pass=%v want %v", got, tt.pass)
			}
			if got := FirstNonConforming(tt.results); got != tt.first {
				t.Fatalf("first=%q want %q", got, tt.first)
			}
		})
	}
}

func TestInspectionHoldTarget(t *testing.T) {
	ref := int64(42)
	zero := int64(0)
	tests := []struct {
		module     string
		ref        *int64
		wantModule string
		wantRef    int64
	}{
		{"MRP", &ref, HoldModuleWorkOrder, 42},
		{"mrp_work_order", &ref, HoldModuleWorkOrder, 42},
		{"WORK_ORDER", &ref, HoldModuleWorkOrder, 42},
		{"grn", &ref, HoldModuleGRN, 42},
		{"PRODUCT", &ref, HoldModuleProduct, 42},
		{"PRODUCT", nil, HoldModuleInspection, 7},
		{"MRP", &zero, HoldModuleInspection, 7},
		{"", &ref, HoldModuleInspection, 7},
		{"FOO", &ref, HoldModuleInspection, 7},
		{"INVENTORY", &ref, HoldModuleInspection, 7},
	}
	for _, tt := range tests {
		t.Run(tt.module, func(t *testing.T) {
			module, refID := InspectionHoldTarget(tt.module, tt.ref, 7)
			if module != tt.wantModule || refID != tt.wantRef {
				t.Fatalf("got (%s, %d) want (%s, %d)", module, refID, tt.wantModule, tt.wantRef)
			}
		})
	}
}

func TestInspectionNotOpenUserMessage(t *testing.T) {
	err := fmt.Errorf("%w: inspection 1 is PASSED", ErrInspectionNotOpen)
	if got := UserMessage(err); !strings.Contains(got, "planned or in-progress") {
		t.Fatalf("user message %q", got)
	}
}
