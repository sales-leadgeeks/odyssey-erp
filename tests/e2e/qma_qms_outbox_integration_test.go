//go:build integration

package e2e

import (
	"context"
	"encoding/json"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/outbox"
	"github.com/odyssey-erp/odyssey-erp/internal/qms"
)

// TestQMAQMSMRPNCRRequestedDefaultsSeverity feeds the registered
// mrp.ncr.requested handler the payload internal/mrp/handler.go builds (no
// Severity, no Category): the NCR is created OPEN with severity MAJOR and
// category MATERIAL instead of failing chk_ncrs_severity (000143) and
// dead-lettering. An unknown severity is refused in Go and writes nothing.
func TestQMAQMSMRPNCRRequestedDefaultsSeverity(t *testing.T) {
	p, f := newRC11Fixture(t)
	h := newQMAQMSHarness(t, p, f)
	ctx := context.Background()

	reg := qmaOutboxRegistrar{}
	qms.RegisterOutboxHandlers(reg, h.svc, f.AdminID, slog.New(slog.NewTextHandler(rc11LogWriter{t}, nil)))
	require.Len(t, reg["mrp.ncr.requested"], 1)
	handle := reg["mrp.ncr.requested"][0]

	event := func(req qms.CreateNCRRequest) outbox.Event {
		payload, err := json.Marshal(req)
		require.NoError(t, err)
		return outbox.Event{CompanyID: f.CompanyID, EventType: "mrp.ncr.requested", AggregateType: "WorkOrder", Payload: payload}
	}

	inspectionID := int64(42)
	title := h.uniq("QMA-MRP-NCR")
	require.NoError(t, handle(ctx, event(qms.CreateNCRRequest{
		Title:       title,
		Description: "raised by MRP inspection",
		SourceType:  "INSPECTION",
		SourceID:    &inspectionID,
		DetectedBy:  f.AdminID,
		ActorID:     f.AdminID,
	})))
	require.Equal(t, 1, h.count(`SELECT COUNT(*) FROM ncrs
		WHERE company_id=$1 AND title=$2 AND status='OPEN' AND severity='MAJOR'
		AND category='MATERIAL' AND source_type='INSPECTION' AND source_id=$3`,
		f.CompanyID, title, inspectionID))

	bogus := h.uniq("QMA-MRP-NCR-BOGUS")
	err := handle(ctx, event(qms.CreateNCRRequest{
		Title: bogus, SourceType: "INSPECTION", Severity: "HIGH", DetectedBy: f.AdminID, ActorID: f.AdminID,
	}))
	require.Error(t, err)
	var ve *qms.ValidationError
	require.ErrorAs(t, err, &ve)
	require.Zero(t, h.count(`SELECT COUNT(*) FROM ncrs WHERE title=$1`, bogus))
}
