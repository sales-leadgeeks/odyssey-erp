package main

import (
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/cmms"
	"github.com/odyssey-erp/odyssey-erp/internal/qms"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// wireWorkerAudit attaches an audit logger on pool to the worker's CMMS and
// QMS services, so PM generation and the QMS outbox handlers write the
// cmms_* and qms_* audit_logs rows the web process writes.
func wireWorkerAudit(pool *pgxpool.Pool, cmmsService *cmms.Service, qmsService *qms.Service) {
	audit := shared.NewAuditLogger(pool)
	cmmsService.SetAuditLogger(audit)
	qmsService.SetAuditLogger(audit)
}
