//go:build integration

package e2e

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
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

// TestQMACMMSSparePartBridge checks the 000146 product/warehouse links: the
// form offers the company's product and warehouse, a create with them stores
// both ids, a foreign company's warehouse or product is refused with a
// danger flash and no row, and the list shows the linked product's SKU. The
// link itself moves no stock. Issuing the part does, except under v0.10-core:
// TestSparePartsMoveStock and TestCoreKeepsItsCatalogueOfSpareParts in
// cmd/odyssey.
func TestQMACMMSSparePartBridge(t *testing.T) {
	p, f := newRC11Fixture(t)
	h := newRC11CMMSHarness(t, p, f)
	ctx := context.Background()
	sku := h.str(`SELECT sku FROM products WHERE id=$1`, f.ProductID)
	whCode := h.str(`SELECT code FROM warehouses WHERE id=$1`, f.WarehouseID)
	productKey := strconv.FormatInt(f.ProductID, 10)
	warehouseKey := strconv.FormatInt(f.WarehouseID, 10)

	form := h.get("/cmms/spare-parts/new")
	require.Equal(t, http.StatusOK, form.status)
	require.True(t, bytes.Contains(form.body, []byte(`<option value="`+productKey+`">`+sku)), "form offers the fixture product")
	require.True(t, bytes.Contains(form.body, []byte(`<option value="`+warehouseKey+`">`+whCode)), "form offers the fixture warehouse")

	movementsBefore := h.count(`SELECT COUNT(*) FROM inventory_cards WHERE product_id=$1`, f.ProductID)

	// Own product and warehouse: stored.
	code := "QMA-BRIDGE-" + f.Suffix
	res := h.post("/cmms/spare-parts", "/cmms/spare-parts/new", url.Values{
		"code": {code}, "name": {"QMA bridged spare"}, "unit_of_measure": {"EA"},
		"product_id": {productKey}, "warehouse_id": {warehouseKey},
	})
	h.requireFlash(res, "success")
	var spareID int64
	var gotProduct, gotWarehouse *int64
	require.NoError(t, p.QueryRow(ctx, `SELECT id, product_id, warehouse_id FROM spare_parts WHERE company_id=$1 AND code=$2`, f.CompanyID, code).
		Scan(&spareID, &gotProduct, &gotWarehouse))
	require.Equal(t, fmt.Sprintf("/cmms/spare-parts#part-%d", spareID), res.location)
	require.NotNil(t, gotProduct)
	require.NotNil(t, gotWarehouse)
	require.Equal(t, f.ProductID, *gotProduct)
	require.Equal(t, f.WarehouseID, *gotWarehouse)
	require.Equal(t, 1, h.count(`SELECT COUNT(*) FROM audit_logs WHERE entity='cmms_spare_part' AND entity_id=$1 AND action='create'`, strconv.FormatInt(spareID, 10)))

	// A foreign company's warehouse is refused.
	foreignCompanyID, _ := h.foreignCompany()
	var foreignBranchID, foreignWarehouseID, foreignProductID int64
	require.NoError(t, p.QueryRow(ctx, `INSERT INTO branches(company_id,code,name) VALUES($1,$2,'QMA bridge other branch') RETURNING id`,
		foreignCompanyID, "QMABRB-"+f.Suffix).Scan(&foreignBranchID))
	require.NoError(t, p.QueryRow(ctx, `INSERT INTO warehouses(branch_id,code,name) VALUES($1,$2,'QMA bridge other wh') RETURNING id`,
		foreignBranchID, "QMAWHB-"+f.Suffix).Scan(&foreignWarehouseID))
	require.NoError(t, p.QueryRow(ctx, `INSERT INTO products(sku,name,category_id,unit_id,price,company_id)
		SELECT $1,'QMA bridge other product',category_id,unit_id,1,$2 FROM products WHERE id=$3 RETURNING id`,
		"QMASKUB-"+f.Suffix, foreignCompanyID, f.ProductID).Scan(&foreignProductID))

	foreignWhCode := "QMA-BRIDGE-FWH-" + f.Suffix
	h.requireFlash(h.post("/cmms/spare-parts", "/cmms/spare-parts/new", url.Values{
		"code": {foreignWhCode}, "name": {"QMA foreign warehouse"}, "unit_of_measure": {"EA"},
		"product_id": {productKey}, "warehouse_id": {strconv.FormatInt(foreignWarehouseID, 10)},
	}), "danger")
	require.Zero(t, h.count(`SELECT COUNT(*) FROM spare_parts WHERE code=$1`, foreignWhCode))

	// A foreign company's product is refused too.
	foreignProductCode := "QMA-BRIDGE-FPR-" + f.Suffix
	h.requireFlash(h.post("/cmms/spare-parts", "/cmms/spare-parts/new", url.Values{
		"code": {foreignProductCode}, "name": {"QMA foreign product"}, "unit_of_measure": {"EA"},
		"product_id": {strconv.FormatInt(foreignProductID, 10)},
	}), "danger")
	require.Zero(t, h.count(`SELECT COUNT(*) FROM spare_parts WHERE code=$1`, foreignProductCode))

	// The foreign options are not offered on the form.
	form = h.get("/cmms/spare-parts/new")
	require.False(t, bytes.Contains(form.body, []byte("QMAWHB-"+f.Suffix)))
	require.False(t, bytes.Contains(form.body, []byte("QMASKUB-"+f.Suffix)))

	// The list shows the linked product's SKU and warehouse code.
	list := h.get("/cmms/spare-parts")
	require.Equal(t, http.StatusOK, list.status)
	require.True(t, bytes.Contains(list.body, []byte(code)), "list shows the spare part")
	require.True(t, bytes.Contains(list.body, []byte("<td>"+sku+"</td>")), "list shows the product SKU")
	require.True(t, bytes.Contains(list.body, []byte("<td>"+whCode+"</td>")), "list shows the warehouse code")

	// Linking a part moves nothing.
	require.Equal(t, movementsBefore, h.count(`SELECT COUNT(*) FROM inventory_cards WHERE product_id=$1`, f.ProductID))
}
