package main

import (
	"testing"

	"github.com/odyssey-erp/odyssey-erp/internal/app"
	"github.com/odyssey-erp/odyssey-erp/internal/cmms"
	"github.com/odyssey-erp/odyssey-erp/internal/qms"
)

func TestWireWorkerAudit(t *testing.T) {
	cmmsService := cmms.NewService(cmms.NewRepository(nil))
	qmsService := qms.NewService(qms.NewRepository(nil))

	wireWorkerAudit(nil, cmmsService, qmsService)

	tests := []struct {
		name    string
		service interface{ AuditLoggerConfigured() bool }
	}{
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

func TestTheScanOfSchedulesHasAUser(t *testing.T) {
	for _, tt := range []struct {
		profile        app.ReleaseProfile
		cmms, user, is int64
	}{
		{app.ReleaseProfileFull, 0, 7, 7},
		{app.ReleaseProfileV011Finance, 0, 7, 7},
		{app.ReleaseProfileFull, 3, 7, 3},
		{app.ReleaseProfileV010Core, 0, 7, 0},
		{app.ReleaseProfileV010Core, 3, 7, 3},
	} {
		if got := pmScanUserID(tt.profile, &app.Config{CMMSSystemUserID: tt.cmms, WorkerSystemUserID: tt.user}); got != tt.is {
			t.Errorf("%s, CMMS_SYSTEM_USER_ID=%d: %d, want %d", tt.profile, tt.cmms, got, tt.is)
		}
	}
}
