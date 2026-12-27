//go:build integration

package e2e

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/inventory"
	"github.com/odyssey-erp/odyssey-erp/internal/qms"
)

// qmaInspectionRow is one posted result: name, expected, actual, conforming.
type qmaInspectionRow struct {
	name, expected, actual string
	conforming             bool
}

// postInspectionResults posts the parallel result arrays of the inspection
// detail form as client c.
func postInspectionResults(c qmaQMSClient, inspectionID int64, rows ...qmaInspectionRow) rc11Result {
	form := url.Values{}
	for _, row := range rows {
		form.Add("characteristic_name[]", row.name)
		form.Add("expected_value[]", row.expected)
		form.Add("actual_value[]", row.actual)
		form.Add("is_conforming[]", strconv.FormatBool(row.conforming))
		form.Add("notes[]", "qma")
	}
	return c.postForm(fmt.Sprintf("/qms/inspections/%d/results", inspectionID), form)
}

// qmaDeliveryOrder creates a delivery order for one unit of productID from
// the fixture warehouse through POST /delivery/orders (the S24 pattern: a
// far-future month, retried on a doc-number collision) and returns its id.
func qmaDeliveryOrder(t *testing.T, hh *qmaHoldHarness, productID int64) int64 {
	t.Helper()
	f := hh.f
	soID := hh.id(`INSERT INTO sales_orders(doc_number,company_id,customer_id,order_date,status,currency,created_by)
		VALUES($1,$2,$3,CURRENT_DATE,'CONFIRMED','IDR',$4) RETURNING id`, hh.uniq("SO-QMAI"), f.CompanyID, f.CustomerID, f.AdminID)
	soLineID := hh.id(`INSERT INTO sales_order_lines(sales_order_id,product_id,quantity,uom,unit_price,line_total,fulfillment_warehouse_id)
		VALUES($1,$2,1,'EA',100,100,$3) RETURNING id`, soID, productID, f.WarehouseID)
	n := time.Now().UnixNano()
	var create rc11Result
	for attempt := int64(0); attempt < 8; attempt++ {
		m := n/1000 + attempt*7919
		doDate := time.Date(2100+int(m%800), time.Month(1+(m/800)%12), 1, 0, 0, 0, 0, time.UTC).Format("2006-01-02")
		create = hh.postForm("/delivery/orders", url.Values{
			"sales_order_id": {strconv.FormatInt(soID, 10)},
			"warehouse_id":   {strconv.FormatInt(f.WarehouseID, 10)},
			"delivery_date":  {doDate},
			"so_line_id[]":   {strconv.FormatInt(soLineID, 10)},
			"product_id[]":   {strconv.FormatInt(productID, 10)},
			"quantity[]":     {"1"},
		})
		if create.status == http.StatusSeeOther {
			break
		}
	}
	require.Equal(t, http.StatusSeeOther, create.status, string(create.body))
	return hh.id(`SELECT id FROM delivery_orders WHERE sales_order_id=$1 AND company_id=$2`, soID, f.CompanyID)
}

// TestQMAQMSInspectionResults (S28): POST /qms/inspections/{id}/results
// records the results in one transaction. All conforming -> PASSED with no
// hold and no NCR. A non-conforming result -> HOLD, one ACTIVE hold on the
// inspection's reference (MRP -> WORK_ORDER, PRODUCT -> product hold with
// product_id) and one OPEN MAJOR NCR (source INSPECTION, detected by the
// actor), audited after commit. The actor cannot disposition that NCR (SoD),
// the second user can. A second post, a foreign inspection and an invisible
// product are refused without writing anything. A PRODUCT hold raised this
// way blocks a delivery Confirm (and the other outbound callers) until it is
// released through POST /qms/holds/{id}/release. A legacy NCR number the
// sequence does not know about is skipped inside the results transaction
// (savepoint retry).
func TestQMAQMSInspectionResults(t *testing.T) {
	p, f := newRC11Fixture(t)
	h := newQMAQMSHarness(t, p, f)
	hh := newQMAHoldHarness(t, p, f)
	ctx := context.Background()
	admin := h.admin()
	key := func(id int64) string { return strconv.FormatInt(id, 10) }

	newInspection := func(module string, ref *int64) int64 {
		t.Helper()
		insp, err := h.svc.CreateInspection(ctx, qms.CreateInspectionRequest{
			CompanyID: f.CompanyID, Name: h.uniq("QMA-RES"), Description: "qma results",
			ReferenceModule: module, ReferenceID: ref, ActorID: f.AdminID,
		})
		require.NoError(t, err)
		require.Equal(t, "PLANNED", insp.Status)
		return insp.ID
	}
	holdsOf := func(inspectionID int64) int {
		return h.count(`SELECT COUNT(*) FROM qms_holds WHERE company_id=$1 AND reason=$2`, f.CompanyID, fmt.Sprintf("Inspection %d failed", inspectionID))
	}
	ncrsOf := func(inspectionID int64) int {
		return h.count(`SELECT COUNT(*) FROM ncrs WHERE company_id=$1 AND source_type='INSPECTION' AND source_id=$2`, f.CompanyID, inspectionID)
	}
	status := func(inspectionID int64) string {
		return h.str(`SELECT status FROM qms_inspections WHERE id=$1`, inspectionID)
	}

	t.Run("all conforming passes", func(t *testing.T) {
		id := newInspection("PRODUCT", &f.ProductID)
		res := postInspectionResults(admin, id,
			qmaInspectionRow{"diameter", "10", "10", true},
			qmaInspectionRow{"length", "20", "20", true})
		h.requireFlash(res, "success")
		require.Equal(t, fmt.Sprintf("/qms/inspections/%d", id), res.location)
		require.Equal(t, "PASSED", status(id))
		require.Equal(t, 1, h.count(`SELECT COUNT(*) FROM qms_inspections WHERE id=$1 AND completed_at IS NOT NULL AND updated_by=$2`, id, f.AdminID))
		require.Equal(t, 2, h.count(`SELECT COUNT(*) FROM qms_inspection_results WHERE inspection_id=$1 AND company_id=$2 AND created_by=$3`, id, f.CompanyID, f.AdminID))
		require.Zero(t, holdsOf(id))
		require.Zero(t, ncrsOf(id))
		require.Equal(t, 1, h.count(`SELECT COUNT(*) FROM audit_logs WHERE entity=$1 AND action='results' AND entity_id=$2 AND meta->>'pass'='true'`,
			qms.AuditEntityInspection, key(id)))

		// The detail page lists the results and no longer offers the form.
		page := h.get(fmt.Sprintf("/qms/inspections/%d", id))
		require.Equal(t, http.StatusOK, page.status)
		require.Contains(t, string(page.body), "diameter")
		require.NotContains(t, string(page.body), fmt.Sprintf("/qms/inspections/%d/results", id))
	})

	// A work order the MRP producers reference with module "MRP".
	finished := hh.product("QMA inspected good")
	bomID := hh.id(`INSERT INTO mrp_boms(company_id,product_id,version,effective_from,created_by) VALUES($1,$2,$3,CURRENT_DATE,$4) RETURNING id`,
		f.CompanyID, finished, hh.uniq("V"), f.AdminID)
	workOrderID := hh.id(`INSERT INTO mrp_work_orders(company_id,number,product_id,bom_id,planned_qty,status,created_by,warehouse_id) VALUES($1,$2,$3,$4,1,'IN_PROGRESS',$5,$6) RETURNING id`,
		f.CompanyID, hh.uniq("WO-QMAI"), finished, bomID, f.AdminID, f.WarehouseID)
	mrpInspection := newInspection("MRP", &workOrderID)
	var mrpNCR int64

	t.Run("non-conforming MRP inspection raises a WORK_ORDER hold and an NCR", func(t *testing.T) {
		page := h.get(fmt.Sprintf("/qms/inspections/%d", mrpInspection))
		require.Equal(t, http.StatusOK, page.status)
		require.Contains(t, string(page.body), fmt.Sprintf("/qms/inspections/%d/results", mrpInspection), "an open inspection offers the results form")

		res := postInspectionResults(admin, mrpInspection,
			qmaInspectionRow{"weld seam", "no cracks", "no cracks", true},
			qmaInspectionRow{"torque", "40 Nm", "31 Nm", false})
		h.requireFlash(res, "warning")
		require.Equal(t, "HOLD", status(mrpInspection))
		require.Equal(t, 2, h.count(`SELECT COUNT(*) FROM qms_inspection_results WHERE inspection_id=$1 AND company_id=$2`, mrpInspection, f.CompanyID))

		require.Equal(t, 1, holdsOf(mrpInspection))
		holdID := h.id(`SELECT id FROM qms_holds WHERE company_id=$1 AND reason=$2`, f.CompanyID, fmt.Sprintf("Inspection %d failed", mrpInspection))
		require.Equal(t, 1, h.count(`SELECT COUNT(*) FROM qms_holds WHERE id=$1 AND status='ACTIVE' AND reference_module=$2 AND reference_id=$3 AND product_id IS NULL AND created_by=$4`,
			holdID, qms.HoldModuleWorkOrder, workOrderID, f.AdminID))

		require.Equal(t, 1, ncrsOf(mrpInspection))
		mrpNCR = h.id(`SELECT id FROM ncrs WHERE company_id=$1 AND source_type='INSPECTION' AND source_id=$2`, f.CompanyID, mrpInspection)
		year := time.Now().Year()
		require.Equal(t, 1, h.count(`SELECT COUNT(*) FROM ncrs WHERE id=$1 AND status='OPEN' AND severity='MAJOR' AND category='PRODUCT'
			AND detected_by=$2 AND created_by=$2 AND title=$3 AND number ~ $4`,
			mrpNCR, f.AdminID, fmt.Sprintf("Inspection %d failed: torque", mrpInspection), fmt.Sprintf(`^NCR-%d-[0-9]{5}$`, year)))

		// Three audit rows for the post (besides the inspection's own create
		// row): the results (with pass/hold/NCR meta), the hold and the NCR.
		require.Equal(t, 3, h.count(`SELECT COUNT(*) FROM audit_logs WHERE actor_id=$1 AND
			((entity=$2 AND entity_id=$3 AND action='results') OR (entity=$4 AND entity_id=$5 AND action='create') OR (entity=$6 AND entity_id=$7 AND action='create'))`,
			f.AdminID, qms.AuditEntityInspection, key(mrpInspection), qms.AuditEntityHold, key(holdID), qms.AuditEntityNCR, key(mrpNCR)))
		require.Equal(t, 1, h.count(`SELECT COUNT(*) FROM audit_logs WHERE entity=$1 AND action='results' AND entity_id=$2
			AND meta->>'pass'='false' AND meta->>'hold_id'=$3 AND meta->>'ncr_id'=$4`,
			qms.AuditEntityInspection, key(mrpInspection), key(holdID), key(mrpNCR)))
	})

	t.Run("the actor cannot disposition the raised NCR, the second user can", func(t *testing.T) {
		_, err := h.svc.RecordDisposition(ctx, qms.RecordDispositionRequest{
			CompanyID: f.CompanyID, NCRID: mrpNCR, DispositionType: "REWORK", Description: "self",
			ApprovedBy: f.AdminID, ActorID: f.AdminID,
		})
		require.ErrorIs(t, err, qms.ErrSelfApproval)
		h.requireFlash(admin.postForm(fmt.Sprintf("/qms/ncrs/%d/disposition", mrpNCR), url.Values{"disposition_type": {"REWORK"}, "description": {"self"}}), "danger")
		require.Equal(t, "OPEN", h.str(`SELECT status FROM ncrs WHERE id=$1`, mrpNCR))

		h.requireFlash(h.as(h.secondUser()).postForm(fmt.Sprintf("/qms/ncrs/%d/disposition", mrpNCR), url.Values{"disposition_type": {"REWORK"}, "description": {"rework the torque"}}), "success")
		require.Equal(t, "DISPOSITIONED", h.str(`SELECT status FROM ncrs WHERE id=$1`, mrpNCR))
	})

	t.Run("posting again is refused", func(t *testing.T) {
		_, err := h.svc.RecordInspectionResults(ctx, mrpInspection, f.CompanyID, []qms.InspectionResultInput{{CharacteristicName: "again", IsConforming: true}}, f.AdminID)
		require.ErrorIs(t, err, qms.ErrInspectionNotOpen)
		h.requireFlash(postInspectionResults(admin, mrpInspection, qmaInspectionRow{"again", "", "", true}), "danger")
		require.Equal(t, "HOLD", status(mrpInspection))
		require.Equal(t, 2, h.count(`SELECT COUNT(*) FROM qms_inspection_results WHERE inspection_id=$1`, mrpInspection))
		require.Equal(t, 1, holdsOf(mrpInspection))
		require.Equal(t, 1, ncrsOf(mrpInspection))
	})

	t.Run("a foreign inspection is a 404", func(t *testing.T) {
		foreign := h.foreignInspection()
		res := postInspectionResults(admin, foreign, qmaInspectionRow{"diameter", "10", "11", false})
		require.Equal(t, http.StatusNotFound, res.status)
		require.Zero(t, h.count(`SELECT COUNT(*) FROM qms_inspection_results WHERE inspection_id=$1`, foreign))
		require.Equal(t, "PLANNED", h.str(`SELECT status FROM qms_inspections WHERE id=$1`, foreign))
		require.Equal(t, http.StatusNotFound, h.get(fmt.Sprintf("/qms/inspections/%d", foreign)).status)
	})

	t.Run("a PRODUCT hold from a failed inspection blocks outbound moves until released", func(t *testing.T) {
		held := f.ProductID
		hh.stock(f.WarehouseID, held, 10)

		// Outbound callers prepared before the hold exists.
		doID := qmaDeliveryOrder(t, hh, held)
		doStatus := hh.str(`SELECT status::text FROM delivery_orders WHERE id=$1`, doID)
		confirmPath := fmt.Sprintf("/delivery/orders/%d/confirm", doID)
		n := time.Now().UnixNano()
		adjAt := time.Date(2100+int(n%800), time.Month(1+(n/800)%12), 1, 0, 0, 0, 0, time.UTC)
		adjID, err := hh.inv.CreateAdjustment(ctx, inventory.CreateAdjustmentInput{WarehouseID: f.WarehouseID, AdjustmentAt: adjAt, Note: "QMA inspection hold"}, f.AdminID)
		require.NoError(t, err)
		require.NoError(t, hh.inv.AddAdjustmentLine(ctx, f.CompanyID, adjID, inventory.AddAdjustmentLineInput{ProductID: held, Qty: -1, Note: "QMA out"}))
		adjPath := fmt.Sprintf("/inventory/adjustments/%d/post", adjID)
		waveID := hh.id(`INSERT INTO wms_pick_waves(company_id,warehouse_id,number,status,created_by) VALUES($1,$2,$3,'RELEASED',$4) RETURNING id`,
			f.CompanyID, f.WarehouseID, hh.uniq("QMAI-WAVE"), f.AdminID)
		binID := hh.id(`INSERT INTO wms_bins(company_id,warehouse_id,code,name) VALUES($1,$2,$3,'QMA bin') RETURNING id`, f.CompanyID, f.WarehouseID, hh.uniq("QMAI-BIN"))
		taskID := hh.id(`INSERT INTO wms_pick_tasks(company_id,wave_id,product_id,source_bin_id,requested_qty,picked_qty,status) VALUES($1,$2,$3,$4,1,1,'PACKED') RETURNING id`,
			f.CompanyID, waveID, held, binID)
		shipPath := fmt.Sprintf("/wms/pick-tasks/%d/ship", taskID)

		id := newInspection("PRODUCT", &held)
		h.requireFlash(postInspectionResults(admin, id, qmaInspectionRow{"colour", "red", "brown", false}), "warning")
		require.Equal(t, "HOLD", status(id))
		require.Equal(t, 1, holdsOf(id))
		holdID := h.id(`SELECT id FROM qms_holds WHERE company_id=$1 AND reason=$2`, f.CompanyID, fmt.Sprintf("Inspection %d failed", id))
		require.Equal(t, 1, h.count(`SELECT COUNT(*) FROM qms_holds WHERE id=$1 AND status='ACTIVE' AND reference_module=$2 AND reference_id=$3 AND product_id=$3`,
			holdID, qms.HoldModuleProduct, held))
		require.Equal(t, 1, ncrsOf(id))

		moves := hh.moves(held)
		hh.requireHoldFlash(hh.postForm(confirmPath, url.Values{}), holdID)
		require.Equal(t, doStatus, hh.str(`SELECT status::text FROM delivery_orders WHERE id=$1`, doID))
		hh.requireHoldFlash(hh.postForm(adjPath, url.Values{}), holdID)
		require.Equal(t, "DRAFT", hh.str(`SELECT status::text FROM inventory_adjustments WHERE id=$1`, adjID))
		hh.requireHold409(hh.do(http.MethodPost, shipPath, "", nil), holdID)
		require.Equal(t, "PACKED", hh.str(`SELECT status FROM wms_pick_tasks WHERE id=$1`, taskID))
		require.Equal(t, moves, hh.moves(held), "no movement while the hold is active")

		// The admin inspected it, so the other user releases it through the QMS route.
		h.requireFlash(admin.postForm(fmt.Sprintf("/qms/holds/%d/release", holdID), url.Values{}), "danger")
		require.Equal(t, "ACTIVE", h.str(`SELECT status FROM qms_holds WHERE id=$1`, holdID))
		res := h.as(h.secondUser()).postForm(fmt.Sprintf("/qms/holds/%d/release", holdID), url.Values{})
		h.requireFlash(res, "success")
		require.Equal(t, "RELEASED", h.str(`SELECT status FROM qms_holds WHERE id=$1`, holdID))

		res = hh.postForm(confirmPath, url.Values{})
		require.Equal(t, http.StatusSeeOther, res.status, string(res.body))
		require.Equal(t, "CONFIRMED", hh.str(`SELECT status::text FROM delivery_orders WHERE id=$1`, doID))
		res = hh.postForm(adjPath, url.Values{})
		require.Equal(t, http.StatusSeeOther, res.status)
		require.Equal(t, "POSTED", hh.str(`SELECT status::text FROM inventory_adjustments WHERE id=$1`, adjID))
		res = hh.do(http.MethodPost, shipPath, "", nil)
		require.Equal(t, http.StatusOK, res.status, string(res.body))
		require.Equal(t, "SHIPPED", hh.str(`SELECT status FROM wms_pick_tasks WHERE id=$1`, taskID))
		require.Greater(t, hh.moves(held), moves)
	})

	t.Run("a PRODUCT inspection on a foreign product writes nothing", func(t *testing.T) {
		foreignCo, _ := h.foreignCompany()
		foreignCat := h.id(`INSERT INTO categories(code,name,company_id) VALUES($1,'QMA foreign cat',$2) RETURNING id`, h.uniq("QMAICAT"), foreignCo)
		foreignProduct := h.id(`INSERT INTO products(sku,name,category_id,unit_id,price,company_id) VALUES($1,'QMA foreign widget',$2,$3,100,$4) RETURNING id`,
			h.uniq("QMAISKU"), foreignCat, hh.unit, foreignCo)
		id := newInspection("PRODUCT", &foreignProduct)
		require.NoError(t, h.svc.UpdateInspectionStatus(ctx, id, f.CompanyID, "IN_PROGRESS", f.AdminID))
		ncrsBefore := h.count(`SELECT COUNT(*) FROM ncrs WHERE company_id=$1`, f.CompanyID)

		_, err := h.svc.RecordInspectionResults(ctx, id, f.CompanyID, []qms.InspectionResultInput{{CharacteristicName: "colour", IsConforming: false}}, f.AdminID)
		require.ErrorIs(t, err, qms.ErrProductNotFound)
		h.requireFlash(postInspectionResults(admin, id, qmaInspectionRow{"colour", "red", "brown", false}), "danger")

		require.Equal(t, "IN_PROGRESS", status(id))
		require.Zero(t, h.count(`SELECT COUNT(*) FROM qms_inspection_results WHERE inspection_id=$1`, id), "the results roll back with the refused hold")
		require.Zero(t, holdsOf(id))
		require.Zero(t, h.count(`SELECT COUNT(*) FROM qms_holds WHERE product_id=$1`, foreignProduct))
		require.Zero(t, ncrsOf(id))
		require.Equal(t, ncrsBefore, h.count(`SELECT COUNT(*) FROM ncrs WHERE company_id=$1`, f.CompanyID))
		require.Zero(t, h.count(`SELECT COUNT(*) FROM audit_logs WHERE entity=$1 AND entity_id=$2 AND action='results'`, qms.AuditEntityInspection, key(id)))
	})

	t.Run("a legacy NCR number is skipped inside the results transaction", func(t *testing.T) {
		year := time.Now().Year()
		period := strconv.Itoa(year)
		// The earlier failures created the company's NCR series of the year,
		// so the next value comes from document_sequences, not MAX(number).
		seq := h.id(`SELECT seq FROM document_sequences WHERE company_id=$1 AND doc_type='NCR' AND period=$2`, f.CompanyID, period)
		legacyNumber := fmt.Sprintf("NCR-%d-%05d", year, seq+1)
		legacy := h.id(`INSERT INTO ncrs(company_id,number,title,detected_by,created_by) VALUES($1,$2,'QMA legacy NCR',$3,$3) RETURNING id`,
			f.CompanyID, legacyNumber, f.AdminID)

		id := newInspection("FOO", nil)
		h.requireFlash(postInspectionResults(admin, id, qmaInspectionRow{"finish", "smooth", "scratched", false}), "warning")
		require.Equal(t, "HOLD", status(id))
		// An unknown module holds the inspection itself.
		require.Equal(t, 1, h.count(`SELECT COUNT(*) FROM qms_holds WHERE company_id=$1 AND reference_module=$2 AND reference_id=$3 AND status='ACTIVE'`,
			f.CompanyID, qms.HoldModuleInspection, id))
		require.Equal(t, fmt.Sprintf("NCR-%d-%05d", year, seq+2),
			h.str(`SELECT number FROM ncrs WHERE company_id=$1 AND source_type='INSPECTION' AND source_id=$2`, f.CompanyID, id),
			"the first attempt collides with the legacy row and rolls back to its savepoint; the retry takes the following number")
		require.Equal(t, strconv.FormatInt(seq+2, 10), h.str(`SELECT seq::text FROM document_sequences WHERE company_id=$1 AND doc_type='NCR' AND period=$2`, f.CompanyID, period))
		require.Equal(t, legacyNumber, h.str(`SELECT number FROM ncrs WHERE id=$1`, legacy))
		require.Equal(t, 1, h.count(`SELECT COUNT(*) FROM qms_inspection_results WHERE inspection_id=$1`, id))
	})
}
