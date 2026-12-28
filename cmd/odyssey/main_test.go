package main

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/odyssey-erp/odyssey-erp/internal/ap"
	"github.com/odyssey-erp/odyssey-erp/internal/app"
	"github.com/odyssey-erp/odyssey-erp/internal/ar"
	"github.com/odyssey-erp/odyssey-erp/internal/cmms"
	"github.com/odyssey-erp/odyssey-erp/internal/inventory"
	"github.com/odyssey-erp/odyssey-erp/internal/mrp"
	"github.com/odyssey-erp/odyssey-erp/internal/procurement"
	"github.com/odyssey-erp/odyssey-erp/internal/qms"
	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/storage"
)

func TestWireAuditLoggers(t *testing.T) {
	arService := ar.NewService(ar.NewRepository(nil))
	apService := ap.NewService(ap.NewRepository(nil), nil)
	cmmsService := cmms.NewService(cmms.NewRepository(nil))
	qmsService := qms.NewService(qms.NewRepository(nil))

	wireAuditLoggers(shared.NewAuditLogger(nil), arService, apService, cmmsService, qmsService)

	tests := []struct {
		name    string
		service interface{ AuditLoggerConfigured() bool }
	}{
		{name: "ar", service: arService},
		{name: "ap", service: apService},
		{name: "cmms", service: cmmsService},
		{name: "qms", service: qmsService},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if !tc.service.AuditLoggerConfigured() {
				t.Fatalf("%s service has no audit logger after wiring", tc.name)
			}
		})
	}
}

// TestDocumentStorageUsesSharedResolver pins the documents storage wiring of
// this binary to app.OpenDocumentStorage, the function the other binary
// (cmd/odyssey and cmd/worker) uses too, so web-written blobs are readable by
// the worker's OCR and disposition jobs. It also checks the behaviour: with
// DOCUMENT_STORAGE_DIR set, a blob lands in that directory and not under the
// working directory.
func TestDocumentStorageUsesSharedResolver(t *testing.T) {
	if reflect.ValueOf(openDocumentStorage).Pointer() != reflect.ValueOf(app.OpenDocumentStorage).Pointer() {
		t.Errorf("openDocumentStorage is not app.OpenDocumentStorage")
	}

	workDir := t.TempDir()
	t.Chdir(workDir)
	sharedDir := filepath.Join(t.TempDir(), "shared-storage")
	t.Setenv("APP_ENV", "staging")
	t.Setenv("RELEASE_PROFILE", string(app.ReleaseProfileV010Core))
	t.Setenv("SESSION_SECRET", "test-session-secret")
	t.Setenv("CSRF_SECRET", "test-csrf-secret")
	t.Setenv("DOCUMENT_STORAGE_DRIVER", "local")
	t.Setenv("DOCUMENT_STORAGE_DIR", sharedDir)
	cfg, err := app.LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig() error = %v", err)
	}

	ctx := context.Background()
	store, dir, err := openDocumentStorage(ctx, cfg)
	if err != nil {
		t.Fatalf("openDocumentStorage() error = %v", err)
	}
	if dir != sharedDir {
		t.Errorf("openDocumentStorage() dir = %q, want DOCUMENT_STORAGE_DIR %q", dir, sharedDir)
	}
	key, err := store.Put(ctx, storage.PutInput{CompanyID: 1, Data: strings.NewReader("blob"), Size: 4})
	if err != nil {
		t.Fatalf("Put() error = %v", err)
	}
	if _, err := os.Stat(filepath.Join(sharedDir, filepath.FromSlash(key))); err != nil {
		t.Fatalf("blob %q is not under DOCUMENT_STORAGE_DIR %q: %v", key, sharedDir, err)
	}
	entries, err := os.ReadDir(workDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("documents storage wrote %d entries under the working directory", len(entries))
	}
}

// TestWireQualityHoldsFollowsReleaseProfile: the hold checker is attached to
// inventory and MRP only under the full profile, and only there receipts and
// production ask for inspections; the bounded profiles keep today's behaviour.
func TestWireQualityHoldsFollowsReleaseProfile(t *testing.T) {
	tests := []struct {
		profile app.ReleaseProfile
		want    bool
	}{
		{profile: app.ReleaseProfileV010Core, want: false},
		{profile: app.ReleaseProfileV011Finance, want: false},
		{profile: app.ReleaseProfileFull, want: true},
	}
	for _, tc := range tests {
		t.Run(string(tc.profile), func(t *testing.T) {
			inventoryService := inventory.NewService(nil, nil, nil, inventory.ServiceConfig{}, nil)
			mrpHandler := mrp.NewHandler(nil, rbac.Middleware{})
			procurementService := procurement.NewService(nil, nil, nil, nil, nil, nil, nil)
			qmsService := qms.NewService(qms.NewRepository(nil))

			if got := wireQualityHolds(tc.profile, inventoryService, procurementService, mrpHandler, qmsService); got != tc.want {
				t.Fatalf("wireQualityHolds(%s) = %v, want %v", tc.profile, got, tc.want)
			}
			if got := inventoryService.HoldCheckerConfigured(); got != tc.want {
				t.Fatalf("inventory HoldCheckerConfigured = %v, want %v", got, tc.want)
			}
			if got := mrpHandler.HoldCheckerConfigured(); got != tc.want {
				t.Fatalf("mrp HoldCheckerConfigured = %v, want %v", got, tc.want)
			}
			if got := []bool{procurementService.InspectionsConfigured(), mrpHandler.InspectionsConfigured()}; got[0] != tc.want || got[1] != tc.want {
				t.Fatalf("receipts and production ask for inspections = %v, want %v", got, tc.want)
			}
			if got := procurementService.StandingConfigured(); got != tc.want {
				t.Fatalf("purchasing hears of blocked suppliers = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestReleaseProfileDefaultIsFull: with RELEASE_PROFILE unset (not empty) the
// loader's default is full, so a plain development start enforces holds.
// ParseReleaseProfile("") is an error, so the default is checked through
// LoadConfig.
func TestReleaseProfileDefaultIsFull(t *testing.T) {
	t.Setenv("SESSION_SECRET", "test-session-secret")
	t.Setenv("CSRF_SECRET", "test-csrf-secret")
	t.Setenv("APP_ENV", "development")
	// t.Setenv registers the restore of the original value; Unsetenv then
	// makes the variable truly absent for envconfig's default to apply.
	t.Setenv("RELEASE_PROFILE", "")
	if err := os.Unsetenv("RELEASE_PROFILE"); err != nil {
		t.Fatal(err)
	}
	if _, set := os.LookupEnv("RELEASE_PROFILE"); set {
		t.Fatal("RELEASE_PROFILE is still set")
	}

	cfg, err := app.LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	profile, err := app.ParseReleaseProfile(cfg.ReleaseProfile)
	if err != nil {
		t.Fatalf("ParseReleaseProfile(%q): %v", cfg.ReleaseProfile, err)
	}
	if profile != app.ReleaseProfileFull {
		t.Fatalf("default release profile = %q, want %q", profile, app.ReleaseProfileFull)
	}
}
