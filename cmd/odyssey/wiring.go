package main

import (
	"github.com/odyssey-erp/odyssey-erp/internal/ap"
	"github.com/odyssey-erp/odyssey-erp/internal/app"
	"github.com/odyssey-erp/odyssey-erp/internal/ar"
	"github.com/odyssey-erp/odyssey-erp/internal/cmms"
	"github.com/odyssey-erp/odyssey-erp/internal/inventory"
	"github.com/odyssey-erp/odyssey-erp/internal/mrp"
	"github.com/odyssey-erp/odyssey-erp/internal/procurement"
	"github.com/odyssey-erp/odyssey-erp/internal/qms"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// wireAuditLoggers attaches the shared audit logger to the services whose
// writes the certification checks in audit_logs (ar_invoice, ap_invoice and
// the cmms_* and qms_* entities). The logger implements RecordTx, so AR and AP record
// their posting audit rows inside the posting transaction.
func wireAuditLoggers(audit *shared.AuditLogger, arService *ar.Service, apService *ap.Service, cmmsService *cmms.Service, qmsService *qms.Service) {
	arService.SetAuditLogger(audit)
	apService.SetAuditLogger(audit)
	cmmsService.SetAuditLogger(audit)
	qmsService.SetAuditLogger(audit)
}

// wireQualityHolds attaches the QMS service as the quality-hold checker of
// inventory (every outbound adjustment) and of the MRP handler, only under
// RELEASE_PROFILE=full (unset counts as full). The bounded profiles do not
// serve QMS, so they keep today's behaviour: no checker, no hold lookups. For
// the same reason only there receipts and production ask for the inspections
// that plans want. It reports whether it wired.
func wireQualityHolds(profile app.ReleaseProfile, inventoryService *inventory.Service, procurementService *procurement.Service, mrpHandler *mrp.Handler, qmsService *qms.Service) bool {
	if profile != app.ReleaseProfileFull {
		return false
	}
	inventoryService.SetHoldChecker(qmsService)
	mrpHandler.SetHoldChecker(qmsService)
	procurementService.SetInspections(qmsService)
	procurementService.SetStanding(qmsService)
	mrpHandler.SetInspections(qmsService)
	qmsService.CarryOut(inventoryService, procurementService, mrpHandler.Executor())
	return true
}
