//go:build integration

package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/app"
	"github.com/odyssey-erp/odyssey-erp/internal/delivery"
	"github.com/odyssey-erp/odyssey-erp/internal/delivery/orders"
	"github.com/odyssey-erp/odyssey-erp/internal/distribution"
	"github.com/odyssey-erp/odyssey-erp/internal/integration"
	"github.com/odyssey-erp/odyssey-erp/internal/inventory"
	"github.com/odyssey-erp/odyssey-erp/internal/logistics"
	"github.com/odyssey-erp/odyssey-erp/internal/mrp"
	"github.com/odyssey-erp/odyssey-erp/internal/outbox"
	"github.com/odyssey-erp/odyssey-erp/internal/pos"
	"github.com/odyssey-erp/odyssey-erp/internal/procurement"
	"github.com/odyssey-erp/odyssey-erp/internal/qms"
	qmshttp "github.com/odyssey-erp/odyssey-erp/internal/qms/http"
	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
	"github.com/odyssey-erp/odyssey-erp/internal/wms"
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

// TestQMAHoldScopeRule: CreateQualityHold checks every scope field against
// the company. A PRODUCT hold with a different ProductID, a product, warehouse
// or lot of another company, a lot without a product, and a lot of another
// product or warehouse are refused and write nothing; a WORK_ORDER hold may
// carry the company's product, warehouse and lot.
func TestQMAHoldScopeRule(t *testing.T) {
	p, f := newRC11Fixture(t)
	h := newQMAQMSHarness(t, p, f)
	ctx := context.Background()

	foreignCo, _ := h.foreignCompany()
	categoryID := h.id(`INSERT INTO categories(code,name,company_id) VALUES($1,'QMA scope cat',$2) RETURNING id`, h.uniq("QMASCAT"), foreignCo)
	unitID := h.id(`INSERT INTO units(code,name) VALUES($1,'Unit') RETURNING id`, h.uniq("QMASU"))
	foreignProduct := h.id(`INSERT INTO products(sku,name,category_id,unit_id,price,company_id) VALUES($1,'QMA scope foreign widget',$2,$3,100,$4) RETURNING id`,
		h.uniq("QMASSKU"), categoryID, unitID, foreignCo)
	ownProduct2 := h.id(`INSERT INTO products(sku,name,category_id,unit_id,price,company_id) VALUES($1,'QMA scope own widget 2',$2,$3,100,$4) RETURNING id`,
		h.uniq("QMASSKU"), categoryID, unitID, f.CompanyID)
	foreignBranch := h.id(`INSERT INTO branches(company_id,code,name) VALUES($1,$2,'QMA scope foreign branch') RETURNING id`, foreignCo, h.uniq("QMASBR"))
	foreignWarehouse := h.id(`INSERT INTO warehouses(branch_id,code,name) VALUES($1,$2,'QMA scope foreign wh') RETURNING id`, foreignBranch, h.uniq("QMASWH"))
	ownWarehouse2 := h.id(`INSERT INTO warehouses(branch_id,code,name) VALUES($1,$2,'QMA scope own wh 2') RETURNING id`, f.BranchID, h.uniq("QMASWH"))
	ownLot := h.id(`INSERT INTO inventory_lots(product_id,warehouse_id,lot_number) VALUES($1,$2,$3) RETURNING id`, f.ProductID, f.WarehouseID, h.uniq("QMASLOT"))
	foreignLot := h.id(`INSERT INTO inventory_lots(product_id,warehouse_id,lot_number) VALUES($1,$2,$3) RETURNING id`, f.ProductID, foreignWarehouse, h.uniq("QMASLOT"))

	ptr := func(v int64) *int64 { return &v }
	workOrder := h.id(`SELECT COALESCE(MAX(reference_id), 0) + 1000 FROM qms_holds`)
	for _, tc := range []struct {
		name    string
		req     qms.CreateQualityHoldRequest
		wantErr error
	}{
		{"product hold with another product", qms.CreateQualityHoldRequest{ReferenceModule: qms.HoldModuleProduct, ReferenceID: f.ProductID, ProductID: ptr(ownProduct2)}, qms.ErrInvalidHoldScope},
		{"work order hold with a foreign product", qms.CreateQualityHoldRequest{ReferenceModule: qms.HoldModuleWorkOrder, ReferenceID: workOrder, ProductID: ptr(foreignProduct)}, qms.ErrProductNotFound},
		{"product hold in a foreign warehouse", qms.CreateQualityHoldRequest{ReferenceModule: qms.HoldModuleProduct, ReferenceID: f.ProductID, WarehouseID: ptr(foreignWarehouse)}, qms.ErrWarehouseNotFound},
		{"product hold on a foreign lot", qms.CreateQualityHoldRequest{ReferenceModule: qms.HoldModuleProduct, ReferenceID: f.ProductID, LotID: ptr(foreignLot)}, qms.ErrLotNotFound},
		{"lot without a product", qms.CreateQualityHoldRequest{ReferenceModule: qms.HoldModuleWorkOrder, ReferenceID: workOrder, LotID: ptr(ownLot)}, qms.ErrInvalidHoldScope},
		{"lot of another product", qms.CreateQualityHoldRequest{ReferenceModule: qms.HoldModuleProduct, ReferenceID: ownProduct2, LotID: ptr(ownLot)}, qms.ErrInvalidHoldScope},
		{"lot of another warehouse", qms.CreateQualityHoldRequest{ReferenceModule: qms.HoldModuleProduct, ReferenceID: f.ProductID, WarehouseID: ptr(ownWarehouse2), LotID: ptr(ownLot)}, qms.ErrInvalidHoldScope},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reason := h.uniq("QMA-SCOPE-HOLD")
			req := tc.req
			req.CompanyID, req.ActorID, req.Reason = f.CompanyID, f.AdminID, reason
			_, err := h.svc.CreateQualityHold(ctx, req)
			require.ErrorIs(t, err, tc.wantErr)
			require.Zero(t, h.count(`SELECT COUNT(*) FROM qms_holds WHERE reason=$1`, reason))
		})
	}

	reason := h.uniq("QMA-SCOPE-HOLD-OK")
	hold, err := h.svc.CreateQualityHold(ctx, qms.CreateQualityHoldRequest{
		CompanyID: f.CompanyID, ActorID: f.AdminID, Reason: reason, ReferenceModule: qms.HoldModuleWorkOrder, ReferenceID: workOrder,
		ProductID: ptr(f.ProductID), WarehouseID: ptr(f.WarehouseID), LotID: ptr(ownLot),
	})
	require.NoError(t, err)
	require.Equal(t, 1, h.count(`SELECT COUNT(*) FROM qms_holds WHERE id=$1 AND product_id=$2 AND warehouse_id=$3 AND lot_id=$4`,
		hold.ID, f.ProductID, f.WarehouseID, ownLot))
}

// qmaHoldPerms grants the outbound-move routes to one user.
type qmaHoldPerms struct{ userID int64 }

func (p qmaHoldPerms) EffectivePermissions(_ context.Context, userID int64) ([]string, error) {
	if userID != p.userID {
		return nil, nil
	}
	return []string{
		"inventory.view", "inventory.edit", "wms.manage", "pos.manage",
		shared.PermDeliveryOrderView, shared.PermDeliveryOrderCreate, shared.PermDeliveryOrderConfirm, shared.PermDeliveryOrderShip,
		shared.PermDistributionLoadsCreate, shared.PermDistributionLoadsDispatch,
	}, nil
}

// qmaNoLedger stands in for the ledger of the till: this suite is about what
// moves in stock.
type qmaNoLedger struct{}

func (qmaNoLedger) HandlePOSSalePosted(context.Context, pgx.Tx, pos.SalePostedEvent) (map[string]int64, error) {
	return nil, nil
}
func (qmaNoLedger) HandlePOSRefunded(context.Context, pgx.Tx, pos.RefundPostedEvent) error {
	return nil
}
func (qmaNoLedger) HandleDrawerAccepted(context.Context, pgx.Tx, pos.DrawerPostedEvent) error {
	return nil
}

// qmaHoldHarness wires the real inventory service with the real QMS service
// as its hold checker (what wireQualityHolds does under RELEASE_PROFILE=full)
// and mounts every outbound-move route that has an HTTP entry point
// (inventory adjustments, delivery orders, WMS, POS, distribution) behind one
// session of the fixture admin with the fixture company active. CSRF is not
// checked here (the app router does it); none of these handlers checks it.
type qmaHoldHarness struct {
	t      *testing.T
	p      *pgxpool.Pool
	f      rc11Fixture
	router http.Handler
	sess   *shared.Session
	inv    *inventory.Service
	holds  *qms.Service
	cat    int64
	unit   int64
	seq    int
}

func newQMAHoldHarness(t *testing.T, p *pgxpool.Pool, f rc11Fixture) *qmaHoldHarness {
	t.Helper()
	ctx := context.Background()
	templates, err := view.NewEngine()
	require.NoError(t, err)
	logger := slog.New(slog.NewTextHandler(rc11LogWriter{t}, nil))
	csrf := shared.NewCSRFManager("qma-hold-secret")
	sessions := shared.NewSessionManager(nil, "odyssey_session", "qma-hold-secret", time.Hour, false)
	sess, err := sessions.Load(ctx, httptest.NewRequest(http.MethodGet, "/", nil))
	require.NoError(t, err)
	sess.SetUser(strconv.FormatInt(f.AdminID, 10))
	sess.Set("company_id", strconv.FormatInt(f.CompanyID, 10))

	h := &qmaHoldHarness{t: t, p: p, f: f, sess: sess}
	h.inv = inventory.NewService(inventory.NewRepository(p), shared.NewAuditLogger(p), shared.NewIdempotencyStore(p), inventory.ServiceConfig{}, nil)
	h.holds = qms.NewService(qms.NewRepository(p))
	h.inv.SetHoldChecker(h.holds)
	require.True(t, h.inv.HoldCheckerConfigured())

	rbacMW := rbac.Middleware{Service: qmaHoldPerms{userID: f.AdminID}, Logger: logger}
	wmsHandler := wms.NewHandler(rbacMW, p, h.inv, nil, nil, logger)
	posHandler := pos.NewHandler(pos.NewService(pos.NewRepository(p)), rbacMW, p)
	posHandler.SetTill(pos.NewTill(p, h.inv, qmaNoLedger{}))

	r := chi.NewRouter()
	r.Use(middleware.Recoverer)
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			next.ServeHTTP(w, req.WithContext(shared.ContextWithSession(req.Context(), sess)))
		})
	})
	r.Route("/inventory", inventory.NewHandler(logger, h.inv, templates, csrf, sessions, rbacMW, p).MountRoutes)
	r.Route("/delivery", func(r chi.Router) {
		delivery.MountRoutes(r, p, logger, templates, csrf, rbacMW, h.inv, nil)
	})
	r.Route("/wms", wmsHandler.MountRoutes)
	r.Route("/pos", posHandler.MountRoutes)
	deliveries := orders.NewService(orders.NewRepository(p))
	deliveries.SetInventory(orders.NewInventoryAdapter(h.inv))
	loads := distribution.NewLoads(p, distribution.NewTransfers(p, h.inv, (*integration.Hooks)(nil)), app.LoadDeliveries{Orders: deliveries}, app.LoadTrips{Transport: logistics.NewTransport(p)})
	r.Route("/distribution", distribution.NewLoadHandler(logger, loads, rbacMW, templates, csrf).MountRoutes)
	h.router = r

	h.cat = h.id(`INSERT INTO categories(code,name,company_id) VALUES($1,'QMA hold cat',$2) RETURNING id`, h.uniq("QMAHCAT"), f.CompanyID)
	h.unit = h.id(`INSERT INTO units(code,name) VALUES($1,'Unit') RETURNING id`, h.uniq("QMAHU"))
	return h
}

func (h *qmaHoldHarness) do(method, path, contentType string, body io.Reader) rc11Result {
	h.t.Helper()
	req := httptest.NewRequest(method, path, body)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	rec := httptest.NewRecorder()
	h.router.ServeHTTP(rec, req)
	res := rc11Result{status: rec.Code, location: rec.Header().Get("Location"), body: rec.Body.Bytes(), header: rec.Header()}
	if rec.Code == http.StatusSeeOther {
		res.flash = h.sess.PopFlash()
	}
	return res
}

func (h *qmaHoldHarness) postForm(path string, values url.Values) rc11Result {
	return h.do(http.MethodPost, path, "application/x-www-form-urlencoded", strings.NewReader(values.Encode()))
}

func (h *qmaHoldHarness) postJSON(path string, body any) rc11Result {
	h.t.Helper()
	raw, err := json.Marshal(body)
	require.NoError(h.t, err)
	return h.do(http.MethodPost, path, "application/json", bytes.NewReader(raw))
}

func (h *qmaHoldHarness) id(sql string, args ...any) int64 {
	h.t.Helper()
	var v int64
	require.NoError(h.t, h.p.QueryRow(context.Background(), sql, args...).Scan(&v), sql)
	return v
}

func (h *qmaHoldHarness) count(sql string, args ...any) int {
	h.t.Helper()
	var n int
	require.NoError(h.t, h.p.QueryRow(context.Background(), sql, args...).Scan(&n), sql)
	return n
}

func (h *qmaHoldHarness) str(sql string, args ...any) string {
	h.t.Helper()
	var v string
	require.NoError(h.t, h.p.QueryRow(context.Background(), sql, args...).Scan(&v), sql)
	return v
}

func (h *qmaHoldHarness) exec(sql string, args ...any) {
	h.t.Helper()
	_, err := h.p.Exec(context.Background(), sql, args...)
	require.NoError(h.t, err, sql)
}

func (h *qmaHoldHarness) uniq(prefix string) string {
	h.seq++
	return fmt.Sprintf("%s-%s-%d", prefix, h.f.Suffix, h.seq)
}

// product inserts a product of the fixture company.
func (h *qmaHoldHarness) product(name string) int64 {
	h.t.Helper()
	// The till does not sell a product whose tax nobody has chosen.
	tax := h.id(`INSERT INTO taxes(code,name,rate) VALUES($1,'QMA untaxed',0) RETURNING id`, h.uniq("QMAHTAX"))
	return h.id(`INSERT INTO products(sku,name,category_id,unit_id,price,company_id,tax_id) VALUES($1,$2,$3,$4,100,$5,$6) RETURNING id`,
		h.uniq("QMAHSKU"), name, h.cat, h.unit, h.f.CompanyID, tax)
}

// warehouse inserts another warehouse in the fixture branch.
func (h *qmaHoldHarness) warehouse(name string) int64 {
	h.t.Helper()
	return h.id(`INSERT INTO warehouses(branch_id,code,name) VALUES($1,$2,$3) RETURNING id`, h.f.BranchID, h.uniq("QMAHWH"), name)
}

// stock posts an inbound adjustment (not gated) of qty units.
func (h *qmaHoldHarness) stock(warehouseID, productID int64, qty float64) {
	h.t.Helper()
	_, err := h.inv.PostAdjustment(context.Background(), inventory.AdjustmentInput{
		Code: h.uniq("QMAH-IN"), WarehouseID: warehouseID, ProductID: productID, Qty: qty, UnitCost: 10,
		ActorID: h.f.AdminID, RefModule: "QMA_TEST",
	})
	require.NoError(h.t, err)
}

// moves counts the stock movement lines of productID (every warehouse).
func (h *qmaHoldHarness) moves(productID int64) int {
	h.t.Helper()
	return h.count(`SELECT COUNT(*) FROM inventory_tx_lines WHERE product_id=$1`, productID)
}

func (h *qmaHoldHarness) balance(warehouseID, productID int64) float64 {
	h.t.Helper()
	var qty float64
	require.NoError(h.t, h.p.QueryRow(context.Background(),
		`SELECT COALESCE((SELECT qty::float8 FROM inventory_balances WHERE warehouse_id=$1 AND product_id=$2),0)`, warehouseID, productID).Scan(&qty))
	return qty
}

// hold raises an ACTIVE PRODUCT hold in companyID through the QMS service.
func (h *qmaHoldHarness) hold(companyID, productID int64, warehouseID *int64) int64 {
	h.t.Helper()
	hold, err := h.holds.CreateQualityHold(context.Background(), qms.CreateQualityHoldRequest{
		CompanyID: companyID, ReferenceModule: qms.HoldModuleProduct, ReferenceID: productID,
		WarehouseID: warehouseID, Reason: h.uniq("QMA contaminated batch"), ActorID: h.f.AdminID,
	})
	require.NoError(h.t, err)
	return hold.ID
}

func (h *qmaHoldHarness) release(holdID, companyID int64) {
	h.t.Helper()
	require.NoError(h.t, h.holds.ReleaseQualityHold(context.Background(), holdID, companyID, h.f.AdminID))
}

func (h *qmaHoldHarness) requireHoldFlash(res rc11Result, holdID int64) {
	h.t.Helper()
	require.Equal(h.t, http.StatusSeeOther, res.status, string(res.body))
	require.NotNil(h.t, res.flash, "a flash message is expected")
	require.Equal(h.t, "error", res.flash.Kind)
	require.Contains(h.t, res.flash.Message, fmt.Sprintf("Quality hold #%d: ", holdID))
}

func (h *qmaHoldHarness) requireHold409(res rc11Result, holdID int64) {
	h.t.Helper()
	require.Equal(h.t, http.StatusConflict, res.status, string(res.body))
	var body struct {
		Error  string `json:"error"`
		HoldID int64  `json:"hold_id"`
		Reason string `json:"reason"`
	}
	require.NoError(h.t, json.Unmarshal(res.body, &body), string(res.body))
	require.Equal(h.t, "quality hold", body.Error)
	require.Equal(h.t, holdID, body.HoldID)
	require.NotEmpty(h.t, body.Reason)
}

// posTicket creates a ticket through POST /pos/tickets and returns its id and
// total in cents.
func (h *qmaHoldHarness) posTicket(sessionID int64, productIDs ...int64) (int64, int64) {
	h.t.Helper()
	lines := make([]map[string]any, 0, len(productIDs))
	for _, productID := range productIDs {
		lines = append(lines, map[string]any{"product_id": productID, "quantity": 1, "unit_price_cents": 10000})
	}
	res := h.postJSON("/pos/tickets", map[string]any{"session_id": sessionID, "currency": "IDR", "lines": lines})
	require.Equal(h.t, http.StatusCreated, res.status, string(res.body))
	var ticket struct {
		ID         int64 `json:"id"`
		TotalCents int64 `json:"total_cents"`
	}
	require.NoError(h.t, json.Unmarshal(res.body, &ticket), string(res.body))
	require.NotZero(h.t, ticket.ID)
	return ticket.ID, ticket.TotalCents
}

func (h *qmaHoldHarness) posPay(ticketID, totalCents int64) rc11Result {
	return h.postJSON(fmt.Sprintf("/pos/tickets/%d/payments", ticketID), map[string]any{
		"method": "CASH", "amount_cents": totalCents, "idempotency_key": h.uniq("QMAH-PAY"),
	})
}

// TestQMAHoldBlocksOutbound (S24): with the QMS service wired as the
// inventory hold checker, an ACTIVE company-wide PRODUCT hold on the fixture
// product blocks every outbound caller before any stock moves, and the
// multi-line callers (POS, procurement return, loads) move nothing for
// a free line 1 when line 2 is held. Releasing the hold lets each succeed.
// Transfers (MRP material issue) and stock takes are not gated. A hold of
// another company and a hold scoped to another warehouse do not block.
func TestQMAHoldBlocksOutbound(t *testing.T) {
	p, f := newRC11Fixture(t)
	h := newQMAHoldHarness(t, p, f)
	ctx := context.Background()

	held := f.ProductID
	free := h.product("QMA free widget")
	h.exec(`UPDATE products SET price=100, tax_id=(SELECT tax_id FROM products WHERE id=$2) WHERE id=$1`, held, free)
	h.stock(f.WarehouseID, held, 100)
	h.stock(f.WarehouseID, free, 100)

	// --- Setup of every caller, before the hold exists. ---

	// Inventory adjustment document with one OUT line. The document number
	// embeds AdjustmentAt's month and UnixNano()%1000, so a far-future month
	// per run keeps it unique across reruns.
	n := time.Now().UnixNano()
	adjAt := time.Date(2100+int(n%800), time.Month(1+(n/800)%12), 1, 0, 0, 0, 0, time.UTC)
	adjID, err := h.inv.CreateAdjustment(ctx, inventory.CreateAdjustmentInput{WarehouseID: f.WarehouseID, AdjustmentAt: adjAt, Note: "QMA hold"}, f.AdminID)
	require.NoError(t, err)
	require.NoError(t, h.inv.AddAdjustmentLine(ctx, f.CompanyID, adjID, inventory.AddAdjustmentLineInput{ProductID: held, Qty: -1, Note: "QMA out"}))
	adjPath := fmt.Sprintf("/inventory/adjustments/%d/post", adjID)

	// generate_delivery_order_number numbers per company and month while
	// delivery_orders.doc_number is globally unique, so a fresh fixture
	// company collides with any earlier DO of the same month. Pick a
	// far-future month and retry another one on a collision (the form then
	// re-renders with 200).
	ordered := func(products ...int64) int64 {
		t.Helper()
		soID := h.id(`INSERT INTO sales_orders(doc_number,company_id,customer_id,order_date,status,currency,created_by)
			VALUES($1,$2,$3,CURRENT_DATE,'CONFIRMED','IDR',$4) RETURNING id`, h.uniq("SO-QMAH"), f.CompanyID, f.CustomerID, f.AdminID)
		form := url.Values{"sales_order_id": {strconv.FormatInt(soID, 10)}, "warehouse_id": {strconv.FormatInt(f.WarehouseID, 10)}}
		for _, product := range products {
			line := h.id(`INSERT INTO sales_order_lines(sales_order_id,product_id,quantity,uom,unit_price,line_total,fulfillment_warehouse_id)
				VALUES($1,$2,1,'EA',100,100,$3) RETURNING id`, soID, product, f.WarehouseID)
			form.Add("so_line_id[]", strconv.FormatInt(line, 10))
			form.Add("product_id[]", strconv.FormatInt(product, 10))
			form.Add("quantity[]", "1")
		}
		var create rc11Result
		for attempt := int64(0); attempt < 8; attempt++ {
			m := n/1000 + soID + attempt*7919
			form.Set("delivery_date", time.Date(2100+int(m%800), time.Month(1+(m/800)%12), 1, 0, 0, 0, 0, time.UTC).Format("2006-01-02"))
			if create = h.postForm("/delivery/orders", form); create.status == http.StatusSeeOther {
				break
			}
		}
		require.Equal(t, http.StatusSeeOther, create.status, string(create.body))
		return h.id(`SELECT id FROM delivery_orders WHERE sales_order_id=$1 AND company_id=$2`, soID, f.CompanyID)
	}

	// Delivery order for the held product, created through the route.
	doID := ordered(held)
	doStatus := h.str(`SELECT status::text FROM delivery_orders WHERE id=$1`, doID)
	confirmPath := fmt.Sprintf("/delivery/orders/%d/confirm", doID)

	// WMS pick task, packed and ready to ship.
	waveID := h.id(`INSERT INTO wms_pick_waves(company_id,warehouse_id,number,status,created_by) VALUES($1,$2,$3,'RELEASED',$4) RETURNING id`,
		f.CompanyID, f.WarehouseID, h.uniq("QMAH-WAVE"), f.AdminID)
	binID := h.id(`INSERT INTO wms_bins(company_id,warehouse_id,code,name) VALUES($1,$2,$3,'QMA bin') RETURNING id`, f.CompanyID, f.WarehouseID, h.uniq("QMAH-BIN"))
	taskID := h.id(`INSERT INTO wms_pick_tasks(company_id,wave_id,product_id,source_bin_id,requested_qty,picked_qty,status) VALUES($1,$2,$3,$4,1,1,'PACKED') RETURNING id`,
		f.CompanyID, waveID, held, binID)
	shipPath := fmt.Sprintf("/wms/pick-tasks/%d/ship", taskID)

	// MRP work order consuming the held product from a WIP warehouse.
	finished := h.product("QMA finished good")
	wipWH := h.warehouse("QMA WIP")
	bomID := h.id(`INSERT INTO mrp_boms(company_id,product_id,version,effective_from,created_by) VALUES($1,$2,$3,CURRENT_DATE,$4) RETURNING id`,
		f.CompanyID, finished, h.uniq("V"), f.AdminID)
	h.exec(`INSERT INTO mrp_bom_lines(bom_id,component_product_id,quantity) VALUES($1,$2,1)`, bomID, held)
	workOrderID := h.id(`INSERT INTO mrp_work_orders(company_id,number,product_id,bom_id,planned_qty,status,created_by,warehouse_id) VALUES($1,$2,$3,$4,1,'IN_PROGRESS',$5,$6) RETURNING id`,
		f.CompanyID, h.uniq("WO-QMAH"), finished, bomID, f.AdminID, f.WarehouseID)
	h.exec(`INSERT INTO mrp_wip_locations(company_id,warehouse_id,wip_warehouse_id,name,created_by) VALUES($1,$2,$3,'QMA WIP',$4)`,
		f.CompanyID, f.WarehouseID, wipWH, f.AdminID)
	executor := mrp.NewProductionExecutor(p, h.inv)

	// Procurement goods returns: one line of the held product, and a second
	// GRN whose return has a free line 1 and a held line 2.
	procSvc := procurement.NewService(slog.New(slog.NewTextHandler(rc11LogWriter{t}, nil)), procurement.NewRepository(p), h.inv, nil, nil, nil, nil)
	grnLineID := h.id(`SELECT id FROM grn_lines WHERE grn_id=$1 AND product_id=$2`, f.GRNID, held)
	singleReturn, err := procSvc.CreateGoodsReturnGRN(ctx, procurement.CreateGoodsReturnGRNInput{
		GRNID: f.GRNID, CompanyID: f.CompanyID, CreatedBy: f.AdminID, Reason: "QMA single",
		Lines: []procurement.GoodsReturnGRNLineInput{{GRNLineID: grnLineID, ProductID: held, QuantityReturned: 1, UnitCost: 100, LineOrder: 1}},
	})
	require.NoError(t, err)
	grn2 := h.id(`INSERT INTO grns(number,po_id,supplier_id,warehouse_id,status,company_id) VALUES($1,$2,$3,$4,'POSTED',$5) RETURNING id`,
		h.uniq("GRN-QMAH"), f.POID, f.SupplierID, f.WarehouseID, f.CompanyID)
	grn2Free := h.id(`INSERT INTO grn_lines(grn_id,product_id,qty,unit_cost) VALUES($1,$2,5,100) RETURNING id`, grn2, free)
	grn2Held := h.id(`INSERT INTO grn_lines(grn_id,product_id,qty,unit_cost) VALUES($1,$2,5,100) RETURNING id`, grn2, held)
	multiReturn, err := procSvc.CreateGoodsReturnGRN(ctx, procurement.CreateGoodsReturnGRNInput{
		GRNID: grn2, CompanyID: f.CompanyID, CreatedBy: f.AdminID, Reason: "QMA multi",
		Lines: []procurement.GoodsReturnGRNLineInput{
			{GRNLineID: grn2Free, ProductID: free, QuantityReturned: 1, UnitCost: 100, LineOrder: 1},
			{GRNLineID: grn2Held, ProductID: held, QuantityReturned: 1, UnitCost: 100, LineOrder: 2},
		},
	})
	require.NoError(t, err)

	// POS terminal on the fixture warehouse, an open session, and two tickets.
	terminalID := h.id(`INSERT INTO pos_terminals(company_id,code,name,warehouse_id) VALUES($1,$2,'QMA terminal',$3) RETURNING id`, f.CompanyID, h.uniq("QMAH-T"), f.WarehouseID)
	posSessionID := h.id(`INSERT INTO pos_sessions(company_id,terminal_id,cashier_id,status) VALUES($1,$2,$3,'OPEN') RETURNING id`, f.CompanyID, terminalID, f.AdminID)
	singleTicket, singleTotal := h.posTicket(posSessionID, held)
	multiTicket, multiTotal := h.posTicket(posSessionID, free, held)

	// A load with a delivery of the free product and one of both, which was
	// confirmed before the hold: the goods have left the books and are still in
	// the warehouse.
	loaded := []int64{ordered(free), ordered(free, held)}
	var labels []string
	for _, id := range loaded {
		h.postForm(fmt.Sprintf("/delivery/orders/%d/confirm", id), url.Values{})
		require.Equal(t, "CONFIRMED", h.str(`SELECT status::text FROM delivery_orders WHERE id=$1`, id))
		labels = append(labels, "DELIVERY "+h.str(`SELECT doc_number FROM delivery_orders WHERE id=$1`, id))
	}
	res := h.postForm("/distribution/loads", url.Values{"warehouse_id": {strconv.FormatInt(f.WarehouseID, 10)}, "document": labels})
	require.Equal(t, http.StatusSeeOther, res.status, string(res.body))
	loadID := h.id(`SELECT id FROM loads WHERE company_id=$1 ORDER BY id DESC LIMIT 1`, f.CompanyID)
	carrierID := h.id(`INSERT INTO carriers(company_id,carrier_name,carrier_code,created_by,updated_by) VALUES($1,'QMA carrier',$2,$3,$3) RETURNING id`, f.CompanyID, h.uniq("QMAH-CAR"), f.AdminID)
	res = h.postForm(fmt.Sprintf("/distribution/loads/%d/carrier", loadID), url.Values{"carrier_id": {strconv.FormatInt(carrierID, 10)}, "service": {"STANDARD"}})
	require.Equal(t, "success", res.flash.Kind, res.flash.Message)
	dispatchPath := fmt.Sprintf("/distribution/loads/%d/dispatch", loadID)
	loadStatus := func() string {
		return h.str(`SELECT l.status||' '||(SELECT STRING_AGG(o.status::text,' ' ORDER BY o.id) FROM delivery_orders o WHERE o.id=ANY($2)) FROM loads l WHERE l.id=$1`, loadID, loaded)
	}

	// --- The hold: ACTIVE, PRODUCT, company-wide (no warehouse). ---
	holdID := h.hold(f.CompanyID, held, nil)

	t.Run("blocked", func(t *testing.T) {
		heldMoves, freeMoves := h.moves(held), h.moves(free)
		requireNoMove := func(step string) {
			t.Helper()
			require.Equal(t, heldMoves, h.moves(held), "%s: no movement of the held product", step)
			require.Equal(t, freeMoves, h.moves(free), "%s: no movement of the free product", step)
		}

		// Inventory adjustment document: flash, still DRAFT.
		h.requireHoldFlash(h.postForm(adjPath, url.Values{}), holdID)
		require.Equal(t, "DRAFT", h.str(`SELECT status::text FROM inventory_adjustments WHERE id=$1`, adjID))
		requireNoMove("adjustment document")

		// Delivery Confirm: flash, status unchanged.
		h.requireHoldFlash(h.postForm(confirmPath, url.Values{}), holdID)
		require.Equal(t, doStatus, h.str(`SELECT status::text FROM delivery_orders WHERE id=$1`, doID))
		requireNoMove("delivery confirm")

		// WMS ship: 409 with the hold, task still PACKED.
		h.requireHold409(h.do(http.MethodPost, shipPath, "", nil), holdID)
		require.Equal(t, "PACKED", h.str(`SELECT status FROM wms_pick_tasks WHERE id=$1`, taskID))
		requireNoMove("wms ship")

		// MRP: the material issue is a transfer and is not gated...
		require.NoError(t, executor.MoveMaterial(ctx, mrp.MaterialMovementInput{
			CompanyID: f.CompanyID, ActorID: f.AdminID, WorkOrderID: workOrderID, ProductID: held, Quantity: 1, IdempotencyKey: h.uniq("QMAH-ISSUE"),
		}))
		require.InDelta(t, 1, h.balance(wipWH, held), 1e-9, "the issue transfer posts while the hold is active")
		heldMoves = h.moves(held)
		// ...but Complete consumes the held component from WIP (Qty < 0).
		_, err := executor.Complete(ctx, mrp.CompletionInput{CompanyID: f.CompanyID, ActorID: f.AdminID, WorkOrderID: workOrderID, Quantity: 1, IdempotencyKey: h.uniq("QMAH-DONE")})
		require.ErrorIs(t, err, inventory.ErrQualityHold)
		require.Zero(t, h.count(`SELECT COUNT(*) FROM mrp_production_events WHERE work_order_id=$1`, workOrderID))
		require.Equal(t, "IN_PROGRESS", h.str(`SELECT status FROM mrp_work_orders WHERE id=$1`, workOrderID))
		require.InDelta(t, 1, h.balance(wipWH, held), 1e-9)
		requireNoMove("mrp complete")

		// Procurement goods return, single and multi-line: nothing moves.
		_, err = procSvc.ConfirmGoodsReturnGRN(ctx, f.CompanyID, singleReturn.ID, f.AdminID)
		require.ErrorIs(t, err, inventory.ErrQualityHold)
		_, err = procSvc.ConfirmGoodsReturnGRN(ctx, f.CompanyID, multiReturn.ID, f.AdminID)
		var qh *inventory.QualityHoldError
		require.ErrorAs(t, err, &qh)
		require.Equal(t, holdID, qh.HoldID)
		require.Equal(t, 2, h.count(`SELECT COUNT(*) FROM goods_return_grns WHERE id IN ($1,$2) AND status='DRAFT'`, singleReturn.ID, multiReturn.ID))
		requireNoMove("procurement return")

		// POS, single and multi-line: 409 before AddPayment, no payment.
		h.requireHold409(h.posPay(singleTicket, singleTotal), holdID)
		h.requireHold409(h.posPay(multiTicket, multiTotal), holdID)
		require.Zero(t, h.count(`SELECT COUNT(*) FROM pos_payments WHERE ticket_id IN ($1,$2)`, singleTicket, multiTicket))
		require.Equal(t, 2, h.count(`SELECT COUNT(*) FROM pos_tickets WHERE id IN ($1,$2) AND status='DRAFT'`, singleTicket, multiTicket))
		requireNoMove("pos sale")

		// The load stays, and the delivery of the free product with it.
		res := h.postForm(dispatchPath, url.Values{})
		require.Contains(t, res.flash.Message, fmt.Sprintf("Quality hold #%d: ", holdID))
		require.Equal(t, "PLANNED CONFIRMED CONFIRMED", loadStatus())
		requireNoMove("load")

		// A stock take with a negative variance on the held product posts.
		before := h.balance(f.WarehouseID, held)
		takeID, err := h.inv.CreateStockTake(ctx, inventory.CreateStockTakeInput{WarehouseID: f.WarehouseID, Note: "QMA count", TakenAt: time.Now().UTC(), CreatedBy: f.AdminID})
		require.NoError(t, err)
		require.NoError(t, h.inv.AddStockTakeLine(ctx, inventory.AddStockTakeLineInput{CompanyID: f.CompanyID, StockTakeID: takeID, ProductID: held, PhysicalQty: before - 1, Note: "QMA short"}))
		require.NoError(t, h.inv.PostStockTake(ctx, f.CompanyID, takeID, f.AdminID))
		require.Equal(t, heldMoves+1, h.moves(held), "the stock take moves the held product")
		require.InDelta(t, before-1, h.balance(f.WarehouseID, held), 1e-9)
	})

	h.release(holdID, f.CompanyID)

	t.Run("released", func(t *testing.T) {
		freeMoves := h.moves(free)

		res := h.postForm(adjPath, url.Values{})
		require.Equal(t, http.StatusSeeOther, res.status)
		require.NotNil(t, res.flash)
		require.Equal(t, "success", res.flash.Kind)
		require.Equal(t, "POSTED", h.str(`SELECT status::text FROM inventory_adjustments WHERE id=$1`, adjID))

		res = h.postForm(confirmPath, url.Values{})
		require.Equal(t, http.StatusSeeOther, res.status)
		require.Equal(t, "CONFIRMED", h.str(`SELECT status::text FROM delivery_orders WHERE id=$1`, doID))

		res = h.do(http.MethodPost, shipPath, "", nil)
		require.Equal(t, http.StatusOK, res.status, string(res.body))
		require.Equal(t, "SHIPPED", h.str(`SELECT status FROM wms_pick_tasks WHERE id=$1`, taskID))

		order, err := executor.Complete(ctx, mrp.CompletionInput{CompanyID: f.CompanyID, ActorID: f.AdminID, WorkOrderID: workOrderID, Quantity: 1, IdempotencyKey: h.uniq("QMAH-DONE")})
		require.NoError(t, err)
		require.Equal(t, "COMPLETED", order.Status)
		require.InDelta(t, 0, h.balance(wipWH, held), 1e-9)

		ret, err := procSvc.ConfirmGoodsReturnGRN(ctx, f.CompanyID, singleReturn.ID, f.AdminID)
		require.NoError(t, err)
		require.Equal(t, procurement.GoodsReturnStatusConfirmed, ret.Status)
		ret, err = procSvc.ConfirmGoodsReturnGRN(ctx, f.CompanyID, multiReturn.ID, f.AdminID)
		require.NoError(t, err)
		require.Equal(t, procurement.GoodsReturnStatusConfirmed, ret.Status)

		res = h.posPay(singleTicket, singleTotal)
		require.Equal(t, http.StatusOK, res.status, string(res.body))
		res = h.posPay(multiTicket, multiTotal)
		require.Equal(t, http.StatusOK, res.status, string(res.body))
		require.Equal(t, 2, h.count(`SELECT COUNT(*) FROM pos_tickets WHERE id IN ($1,$2) AND status='COMPLETED'`, singleTicket, multiTicket))

		res = h.postForm(dispatchPath, url.Values{})
		require.Equal(t, "success", res.flash.Kind, res.flash.Message)
		require.Equal(t, "IN_TRANSIT IN_TRANSIT IN_TRANSIT", loadStatus())

		// The free product left in the multi-line return and the POS ticket; that of
		// the load had left when its deliveries were confirmed.
		require.Equal(t, freeMoves+2, h.moves(free))
	})

	t.Run("another company's hold has no effect", func(t *testing.T) {
		// A shared product (no company) can be held by any company; the
		// checker derives the company from the warehouse, so a foreign hold
		// blocks the foreign warehouse only.
		sharedProduct := h.id(`INSERT INTO products(sku,name,category_id,unit_id,price) VALUES($1,'QMA shared widget',$2,$3,100) RETURNING id`, h.uniq("QMAHSH"), h.cat, h.unit)
		foreignCo := h.id(`INSERT INTO companies(code,name,base_currency) VALUES($1,'QMA hold other','IDR') RETURNING id`, h.uniq("QMAHCO"))
		foreignBranch := h.id(`INSERT INTO branches(company_id,code,name) VALUES($1,$2,'QMA hold other branch') RETURNING id`, foreignCo, h.uniq("QMAHBR"))
		foreignWH := h.id(`INSERT INTO warehouses(branch_id,code,name) VALUES($1,$2,'QMA hold other wh') RETURNING id`, foreignBranch, h.uniq("QMAHFWH"))
		h.stock(f.WarehouseID, sharedProduct, 5)
		h.stock(foreignWH, sharedProduct, 5)
		foreignHold := h.hold(foreignCo, sharedProduct, nil)

		_, err := h.inv.PostAdjustment(ctx, inventory.AdjustmentInput{Code: h.uniq("QMAH-OUT"), WarehouseID: f.WarehouseID, ProductID: sharedProduct, Qty: -1, ActorID: f.AdminID})
		require.NoError(t, err, "a foreign company's hold must not block this company's warehouse")
		_, err = h.inv.PostAdjustment(ctx, inventory.AdjustmentInput{Code: h.uniq("QMAH-OUT"), WarehouseID: foreignWH, ProductID: sharedProduct, Qty: -1, ActorID: f.AdminID})
		var qh *inventory.QualityHoldError
		require.ErrorAs(t, err, &qh, "the same hold blocks its own company's warehouse")
		require.Equal(t, foreignHold, qh.HoldID)
		h.release(foreignHold, foreignCo)
	})

	t.Run("a warehouse-scoped hold blocks only that warehouse", func(t *testing.T) {
		product := h.product("QMA scoped widget")
		whB := h.warehouse("QMA warehouse B")
		h.stock(f.WarehouseID, product, 5)
		h.stock(whB, product, 5)
		scoped := h.hold(f.CompanyID, product, &whB)

		_, err := h.inv.PostAdjustment(ctx, inventory.AdjustmentInput{Code: h.uniq("QMAH-OUT"), WarehouseID: f.WarehouseID, ProductID: product, Qty: -1, ActorID: f.AdminID})
		require.NoError(t, err, "a hold scoped to warehouse B must not block warehouse A")
		_, err = h.inv.PostAdjustment(ctx, inventory.AdjustmentInput{Code: h.uniq("QMAH-OUT"), WarehouseID: whB, ProductID: product, Qty: -1, ActorID: f.AdminID})
		var qh *inventory.QualityHoldError
		require.ErrorAs(t, err, &qh)
		require.Equal(t, scoped, qh.HoldID)
		h.release(scoped, f.CompanyID)
	})
}

// qmaHoldManagePerms grants the QMS hold routes to one user.
type qmaHoldManagePerms struct{ userID int64 }

func (p qmaHoldManagePerms) EffectivePermissions(_ context.Context, userID int64) ([]string, error) {
	if userID != p.userID {
		return nil, nil
	}
	return []string{shared.PermQMSHoldView, shared.PermQMSHoldManage, "mrp.manage"}, nil
}

// TestQMAHoldBlocksMRPCompletion (S25): with the QMS service attached as the
// MRP executor's hold checker, an ACTIVE WORK_ORDER hold refuses Complete
// with the hold error and moves nothing. POST /qms/holds/{id}/release from
// another company's session is a 404 and leaves the hold ACTIVE; from the
// owning company it releases (audited) and Complete then succeeds; a second
// release is a 404 (ErrHoldNotFound), which the outbox release handler
// acknowledges instead of retrying.
func TestQMAHoldBlocksMRPCompletion(t *testing.T) {
	p, f := newRC11Fixture(t)
	h := newQMAHoldHarness(t, p, f)
	h.holds.SetAuditLogger(shared.NewAuditLogger(p))
	ctx := context.Background()

	templates, err := view.NewEngine()
	require.NoError(t, err)
	logger := slog.New(slog.NewTextHandler(rc11LogWriter{t}, nil))
	rbacMW := rbac.Middleware{Service: qmaHoldManagePerms{userID: f.AdminID}, Logger: logger}
	qmsRouter := chi.NewRouter()
	qmsRouter.Use(middleware.Recoverer)
	qmsRouter.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			next.ServeHTTP(w, req.WithContext(shared.ContextWithSession(req.Context(), h.sess)))
		})
	})
	qmsRouter.Route("/qms", qmshttp.NewHandler(logger, h.holds, templates, shared.NewCSRFManager("qma-hold-secret"), rbacMW, p, nil).MountRoutes)
	// The MRP handler as cmd/odyssey wires it under RELEASE_PROFILE=full: the
	// checker is attached before SetInventoryService builds the executor.
	mrpHandler := mrp.NewHandler(nil, rbacMW, p)
	mrpHandler.SetHoldChecker(h.holds)
	mrpHandler.SetInventoryService(h.inv)
	qmsRouter.Route("/mrp", mrpHandler.MountRoutes)
	release := func(holdID int64) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		qmsRouter.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, fmt.Sprintf("/qms/holds/%d/release", holdID), nil))
		return rec
	}

	// Work order consuming a free component, issued to WIP.
	component := h.product("QMA WO component")
	finished := h.product("QMA WO finished good")
	wipWH := h.warehouse("QMA WO WIP")
	h.stock(f.WarehouseID, component, 10)
	bomID := h.id(`INSERT INTO mrp_boms(company_id,product_id,version,effective_from,created_by) VALUES($1,$2,$3,CURRENT_DATE,$4) RETURNING id`,
		f.CompanyID, finished, h.uniq("V"), f.AdminID)
	h.exec(`INSERT INTO mrp_bom_lines(bom_id,component_product_id,quantity) VALUES($1,$2,1)`, bomID, component)
	workOrderID := h.id(`INSERT INTO mrp_work_orders(company_id,number,product_id,bom_id,planned_qty,status,created_by,warehouse_id) VALUES($1,$2,$3,$4,1,'IN_PROGRESS',$5,$6) RETURNING id`,
		f.CompanyID, h.uniq("WO-QMAH"), finished, bomID, f.AdminID, f.WarehouseID)
	h.exec(`INSERT INTO mrp_wip_locations(company_id,warehouse_id,wip_warehouse_id,name,created_by) VALUES($1,$2,$3,'QMA WO WIP',$4)`,
		f.CompanyID, f.WarehouseID, wipWH, f.AdminID)

	executor := mrp.NewProductionExecutor(p, h.inv)
	executor.SetHoldChecker(h.holds)
	require.NoError(t, executor.MoveMaterial(ctx, mrp.MaterialMovementInput{
		CompanyID: f.CompanyID, ActorID: f.AdminID, WorkOrderID: workOrderID, ProductID: component, Quantity: 1, IdempotencyKey: h.uniq("QMAH-ISSUE"),
	}))
	componentMoves := h.moves(component)

	// The MRP producers' "MRP" module lands as WORK_ORDER.
	hold, err := h.holds.CreateQualityHold(ctx, qms.CreateQualityHoldRequest{
		CompanyID: f.CompanyID, ReferenceModule: "MRP", ReferenceID: workOrderID, Reason: h.uniq("QMA WO hold"), ActorID: f.AdminID,
	})
	require.NoError(t, err)
	require.Equal(t, qms.HoldModuleWorkOrder, h.str(`SELECT reference_module FROM qms_holds WHERE id=$1`, hold.ID))

	complete := func() (mrp.WorkOrder, error) {
		return executor.Complete(ctx, mrp.CompletionInput{CompanyID: f.CompanyID, ActorID: f.AdminID, WorkOrderID: workOrderID, Quantity: 1, IdempotencyKey: h.uniq("QMAH-DONE")})
	}

	_, err = complete()
	require.ErrorIs(t, err, inventory.ErrQualityHold)
	require.ErrorIs(t, err, mrp.ErrInvalidState, "the hold error keeps the handler's existing mapping")
	var qh *inventory.QualityHoldError
	require.ErrorAs(t, err, &qh)
	require.Equal(t, hold.ID, qh.HoldID)
	require.Zero(t, h.count(`SELECT COUNT(*) FROM mrp_production_events WHERE work_order_id=$1`, workOrderID))
	require.Equal(t, "IN_PROGRESS", h.str(`SELECT status FROM mrp_work_orders WHERE id=$1`, workOrderID))
	require.Equal(t, componentMoves, h.moves(component))
	require.Zero(t, h.moves(finished))

	// Through POST /mrp/work-orders/{id}/complete the refusal keeps today's
	// ErrInvalidState mapping (400) and names the hold.
	completeReq := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/mrp/work-orders/%d/complete", workOrderID), strings.NewReader(`{"quantity":1}`))
	completeReq.Header.Set("Content-Type", "application/json")
	completeReq.Header.Set("Idempotency-Key", h.uniq("QMAH-HTTP-DONE"))
	rec := httptest.NewRecorder()
	qmsRouter.ServeHTTP(rec, completeReq)
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), fmt.Sprintf("#%d", hold.ID))
	require.Zero(t, h.count(`SELECT COUNT(*) FROM mrp_production_events WHERE work_order_id=$1`, workOrderID))

	// The hold list shows it under the WORK_ORDER filter.
	rec = httptest.NewRecorder()
	qmsRouter.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/qms/holds/?module=WORK_ORDER&reference_id=%d", workOrderID), nil))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), fmt.Sprintf("/qms/holds/%d/release", hold.ID))

	// Another company's session cannot release it.
	foreignCo := h.id(`INSERT INTO companies(code,name,base_currency) VALUES($1,'QMA hold release other','IDR') RETURNING id`, h.uniq("QMAHRCO"))
	h.sess.Set("company_id", strconv.FormatInt(foreignCo, 10))
	require.Equal(t, http.StatusNotFound, release(hold.ID).Code)
	h.sess.Set("company_id", strconv.FormatInt(f.CompanyID, 10))
	require.Equal(t, "ACTIVE", h.str(`SELECT status FROM qms_holds WHERE id=$1`, hold.ID))
	_, err = complete()
	require.ErrorIs(t, err, inventory.ErrQualityHold)

	// The owning company releases it (audited), then Complete succeeds.
	rec = release(hold.ID)
	require.Equal(t, http.StatusSeeOther, rec.Code, rec.Body.String())
	require.Equal(t, "/qms/holds", rec.Header().Get("Location"))
	flash := h.sess.PopFlash()
	require.NotNil(t, flash)
	require.Equal(t, "success", flash.Kind)
	require.Equal(t, "RELEASED", h.str(`SELECT status FROM qms_holds WHERE id=$1`, hold.ID))
	require.Equal(t, 1, h.count(`SELECT COUNT(*) FROM audit_logs WHERE entity='qms_hold' AND action='release' AND entity_id=$1 AND actor_id=$2`,
		strconv.FormatInt(hold.ID, 10), f.AdminID))

	order, err := complete()
	require.NoError(t, err)
	require.Equal(t, "COMPLETED", order.Status)
	require.InDelta(t, 1, h.balance(f.WarehouseID, finished), 1e-9)

	// A second release finds no ACTIVE hold.
	require.Equal(t, http.StatusNotFound, release(hold.ID).Code)
	require.ErrorIs(t, h.holds.ReleaseQualityHold(ctx, hold.ID, f.CompanyID, f.AdminID), qms.ErrHoldNotFound)

	// The outbox release handler treats ErrHoldNotFound as done (no retry).
	reg := qmaOutboxRegistrar{}
	qms.RegisterOutboxHandlers(reg, h.holds, f.AdminID, logger)
	require.Len(t, reg["mrp.quality_hold.release_requested"], 1)
	payload, err := json.Marshal(map[string]int64{"hold_id": hold.ID, "actor_id": f.AdminID})
	require.NoError(t, err)
	require.NoError(t, reg["mrp.quality_hold.release_requested"][0](ctx, outbox.Event{
		CompanyID: f.CompanyID, EventType: "mrp.quality_hold.release_requested", AggregateType: "WorkOrder", Payload: payload,
	}))
}
