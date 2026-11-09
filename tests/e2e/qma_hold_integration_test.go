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

// TestQMAHoldOutboxMRPPayload feeds the registered mrp.quality_hold.requested
// handler the payload the MRP producers send (ReferenceModule "MRP"): the
// handler succeeds (no failed event) and writes one ACTIVE hold whose module
// is normalised to WORK_ORDER.
func TestQMAHoldOutboxMRPPayload(t *testing.T) {
	p, f := newRC11Fixture(t)
	h := newQMAQMSHarness(t, p, f)
	ctx := context.Background()

	reg := qmaOutboxRegistrar{}
	qms.RegisterOutboxHandlers(reg, h.svc, f.AdminID, slog.New(slog.NewTextHandler(rc11LogWriter{t}, nil)))
	require.Len(t, reg["mrp.quality_hold.requested"], 1)
	handle := reg["mrp.quality_hold.requested"][0]

	// A reference id no other fixture uses, so the count is exact.
	workOrderID := h.id(`SELECT COALESCE(MAX(reference_id), 0) + 1000 FROM qms_holds`)
	reason := h.uniq("QMA-MRP-HOLD")
	payload, err := json.Marshal(qms.CreateQualityHoldRequest{
		ReferenceModule: "MRP",
		ReferenceID:     workOrderID,
		Reason:          reason,
	})
	require.NoError(t, err)
	require.NoError(t, handle(ctx, outbox.Event{
		CompanyID: f.CompanyID, EventType: "mrp.quality_hold.requested", AggregateType: "WorkOrder", Payload: payload,
	}))

	require.Equal(t, 1, h.count(`SELECT COUNT(*) FROM qms_holds
		WHERE company_id=$1 AND reference_id=$2 AND reason=$3
		AND reference_module='WORK_ORDER' AND status='ACTIVE' AND created_by=$4`,
		f.CompanyID, workOrderID, reason, f.AdminID))
	require.Zero(t, h.count(`SELECT COUNT(*) FROM qms_holds WHERE reason=$1 AND reference_module<>'WORK_ORDER'`, reason))
}

// TestQMAHoldProductRule: a PRODUCT hold on the company's own product records
// product_id = reference_id; a foreign company's product is refused with
// ErrProductNotFound and writes nothing.
func TestQMAHoldProductRule(t *testing.T) {
	p, f := newRC11Fixture(t)
	h := newQMAQMSHarness(t, p, f)
	ctx := context.Background()

	reason := h.uniq("QMA-PRODUCT-HOLD")
	hold, err := h.svc.CreateQualityHold(ctx, qms.CreateQualityHoldRequest{
		CompanyID:       f.CompanyID,
		ReferenceModule: "product",
		ReferenceID:     f.ProductID,
		Reason:          reason,
		ActorID:         f.AdminID,
	})
	require.NoError(t, err)
	require.Equal(t, int64(f.ProductID), h.id(`SELECT product_id FROM qms_holds WHERE id=$1 AND company_id=$2 AND reference_module='PRODUCT' AND status='ACTIVE'`,
		hold.ID, f.CompanyID))

	foreignCo, _ := h.foreignCompany()
	categoryID := h.id(`INSERT INTO categories(code,name,company_id) VALUES($1,'QMA foreign cat',$2) RETURNING id`, h.uniq("QMAFCAT"), foreignCo)
	unitID := h.id(`INSERT INTO units(code,name) VALUES($1,'Unit') RETURNING id`, h.uniq("QMAFU"))
	foreignProduct := h.id(`INSERT INTO products(sku,name,category_id,unit_id,price,company_id) VALUES($1,'QMA foreign widget',$2,$3,100,$4) RETURNING id`,
		h.uniq("QMAFSKU"), categoryID, unitID, foreignCo)

	foreignReason := h.uniq("QMA-PRODUCT-HOLD-FOREIGN")
	_, err = h.svc.CreateQualityHold(ctx, qms.CreateQualityHoldRequest{
		CompanyID:       f.CompanyID,
		ReferenceModule: qms.HoldModuleProduct,
		ReferenceID:     foreignProduct,
		Reason:          foreignReason,
		ActorID:         f.AdminID,
	})
	require.ErrorIs(t, err, qms.ErrProductNotFound)
	require.Zero(t, h.count(`SELECT COUNT(*) FROM qms_holds WHERE reason=$1`, foreignReason))
}
