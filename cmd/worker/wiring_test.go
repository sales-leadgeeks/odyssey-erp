package main

import (
	"testing"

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
