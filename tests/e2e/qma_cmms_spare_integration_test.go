//go:build integration

package e2e

import (
	"context"
	"fmt"
	"net/url"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestQMACMMSSparePartCompleted checks that a COMPLETED (not yet closed)
// work order refuses new spare parts and refuses issuing an existing usage,
// with a danger flash and no row change.
func TestQMACMMSSparePartCompleted(t *testing.T) {
	p, f := newRC11Fixture(t)
	h := newRC11CMMSHarness(t, p, f)
	ctx := context.Background()

	workID := h.createWorkOrder("QMA completed spare parts " + f.Suffix)
	workPath := fmt.Sprintf("/cmms/work-orders/%d", workID)
	h.requireFlash(h.post(workPath+"/status", workPath, url.Values{"status": {"IN_PROGRESS"}}), "success")
	spareID := h.createSparePart("QMA-SPARE-C-" + f.Suffix)
	spareKey := strconv.FormatInt(spareID, 10)

	h.requireFlash(h.post(workPath+"/spare-parts", workPath, url.Values{
		"spare_part_id": {spareKey}, "quantity": {"2"}, "unit_cost": {"12.50"},
	}), "success")
	var usageID int64
	require.NoError(t, p.QueryRow(ctx, `SELECT id FROM work_order_spare_parts WHERE work_order_id=$1 AND spare_part_id=$2`, workID, spareID).Scan(&usageID))

	h.requireFlash(h.post(workPath+"/complete", workPath, url.Values{"actual_hours": {"1.5"}}), "success")
	require.Equal(t, "COMPLETED", h.workOrderStatus(workID))

	// Adding a part to a completed work order is refused.
	h.requireFlash(h.post(workPath+"/spare-parts", workPath, url.Values{
		"spare_part_id": {spareKey}, "quantity": {"1"},
	}), "danger")
	require.Equal(t, 1, h.count(`SELECT COUNT(*) FROM work_order_spare_parts WHERE work_order_id=$1`, workID))

	// Issuing the pending usage is refused and leaves it unissued.
	h.requireFlash(h.post(fmt.Sprintf("/cmms/work-order-spare-parts/%d/issue", usageID), workPath, nil), "danger")
	require.Equal(t, 1, h.count(`SELECT COUNT(*) FROM work_order_spare_parts WHERE id=$1 AND issued_at IS NULL AND issued_by IS NULL AND quantity=2`, usageID))
	require.Zero(t, h.count(`SELECT COUNT(*) FROM audit_logs WHERE entity='cmms_work_order_spare_part' AND entity_id=$1 AND action='issue'`, strconv.FormatInt(usageID, 10)))
	require.Equal(t, "COMPLETED", h.workOrderStatus(workID))
}
