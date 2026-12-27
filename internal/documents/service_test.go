package documents

import (
	"context"
	"strings"
	"testing"
)

func TestServiceRejectsInvalidRequestsWithoutRepository(t *testing.T) {
	svc := NewService(nil, nil)
	ctx := context.Background()

	tests := []struct {
		name string
		call func() error
	}{
		{"document", func() error { _, err := svc.Create(ctx, CreateDocumentRequest{}); return err }},
		{"update", func() error { _, err := svc.Update(ctx, 1, 1, UpdateDocumentRequest{}); return err }},
		{"version", func() error { _, err := svc.CreateVersion(ctx, CreateVersionRequest{}); return err }},
		{"retention", func() error { return svc.ApplyRetention(ctx, 1, 0) }},
		{"retention policy", func() error { return svc.AddPolicy(ctx, 1, 1, Policy{Code: "x y"}) }},
		{"legal hold", func() error { return svc.PlaceHold(ctx, 1, 1, "", "why", "COMPANY", "") }},
		{"disposal", func() error { return svc.Propose(ctx, 1, 1, 1, " ", false) }},
		{"OCR", func() error { return svc.ProcessOCRJob(ctx, 1, 0, true) }},
		{"collaboration session", func() error { _, err := svc.CreateCollaborationSession(ctx, CollaborationSession{}); return err }},
		{"collaboration change", func() error { _, err := svc.RecordCollaborationChange(ctx, CollaborationChange{}); return err }},
		{"request for a text", func() error { _, err := svc.InitiateOCRJob(ctx, 1, 0, 1); return err }},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.call()
			if err == nil {
				t.Fatal("expected validation error")
			}
			if !strings.HasPrefix(err.Error(), "documents:") {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestNormaliseStatus(t *testing.T) {
	if got := NormaliseStatus(" published "); got != StatusPublished {
		t.Fatalf("status=%q want %q", got, StatusPublished)
	}
	if got := NormaliseStatus("unknown"); got != StatusDraft {
		t.Fatalf("invalid status=%q want %q", got, StatusDraft)
	}
}
