package pos

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/odyssey-erp/odyssey-erp/internal/inventory"
	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	"github.com/odyssey-erp/odyssey-erp/internal/sales/prices"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/units"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

type Handler struct {
	service *Service
	rbac    rbac.Middleware
	pool    *pgxpool.Pool
	till    *Till
	lots    *inventory.Repository

	templates *view.Engine
	csrf      *shared.CSRFManager
}

// SetTill connects the handler to stock and ledger; without it nothing is sold.
func (h *Handler) SetTill(till *Till) { h.till = till }

// ShowLots adds the lots and serial numbers of the goods to the page of a ticket.
func (h *Handler) ShowLots(lots *inventory.Repository) { h.lots = lots }

func NewHandler(service *Service, middleware rbac.Middleware, pools ...*pgxpool.Pool) *Handler {
	var pool *pgxpool.Pool
	if len(pools) > 0 {
		pool = pools[0]
	}
	return &Handler{service: service, rbac: middleware, pool: pool}
}
func (h *Handler) MountRoutes(r chi.Router) {
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAny(shared.PermPOSView, shared.PermPOSSell, shared.PermPOSManage))
		r.Get("/catalog", h.catalog)
		r.Get("/tickets/recent", h.recentTickets)
	})
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAny(shared.PermPOSSell, shared.PermPOSManage))
		r.Post("/terminals/{id}/open", h.openSession)
		r.Post("/sessions/{id}/close", h.closeSession)
		r.Post("/tickets", h.createTicket)
		r.Post("/tickets/{id}/payments", h.payment)
	})
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAny(shared.PermPOSManage))
		r.Post("/tickets/{id}/refund", h.refund)
		r.Post("/terminals", h.createTerminal)
		r.Post("/hardware", h.createHardware)
		r.Post("/loyalty", h.createLoyaltyMember)
		r.Post("/giftcards", h.createGiftCard)
	})
	h.mountPages(r)
}

// cashier is who asks. It answers the request itself when nobody is signed in or
// the till is not connected.
func (h *Handler) cashier(w http.ResponseWriter, r *http.Request) (Cashier, bool) {
	user, company, ok := ids(r)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return Cashier{}, false
	}
	if h.till == nil {
		http.Error(w, "POS database unavailable", http.StatusServiceUnavailable)
		return Cashier{}, false
	}
	granted, err := h.rbac.Granted(r)
	if err != nil {
		slog.ErrorContext(r.Context(), "read till permissions", slog.Any("error", err))
		shared.WriteHTTPError(w, http.StatusInternalServerError, "")
		return Cashier{}, false
	}
	return Cashier{UserID: user, CompanyID: company, Manages: slices.Contains(granted, shared.PermPOSManage)}, true
}

// answer writes the result of a step at the till, or why it was refused.
func answer(w http.ResponseWriter, r *http.Request, status int, result any, err error) {
	var held *inventory.QualityHoldError
	var part *PaidInPartError
	switch {
	case err == nil:
		out(w, status, result)
	case errors.As(err, &held):
		out(w, http.StatusConflict, map[string]any{"error": "quality hold", "hold_id": held.HoldID, "reason": held.Reason})
	case errors.As(err, &part):
		shared.WriteHTTPError(w, http.StatusBadRequest, shared.UserSafeMessage(err)+" ("+part.Number+")")
	case errors.Is(err, ErrNotFound):
		http.Error(w, "not found", http.StatusNotFound)
	case errors.Is(err, ErrPriceChanged), errors.Is(err, ErrUnit), errors.Is(err, ErrTerminalBusy):
		shared.WriteErrorStatus(w, http.StatusConflict, err)
	default:
		slog.WarnContext(r.Context(), "till refused", slog.String("path", r.URL.Path), slog.Any("error", err))
		shared.WriteErrorStatus(w, http.StatusBadRequest, err)
	}
}

func pathID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil || id <= 0 {
		http.Error(w, "invalid id", http.StatusBadRequest)
		return 0, false
	}
	return id, true
}

func (h *Handler) createTerminal(w http.ResponseWriter, r *http.Request) {
	if h.pool == nil {
		http.Error(w, "POS database unavailable", http.StatusServiceUnavailable)
		return
	}
	_, companyID, ok := ids(r)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	var in struct {
		Code, Name  string
		WarehouseID *int64 `json:"warehouse_id"`
	}
	if !body(w, r, &in) {
		return
	}
	if in.Code == "" || in.Name == "" {
		http.Error(w, "code and name are required", http.StatusBadRequest)
		return
	}
	var response struct {
		ID         int64 `json:"id"`
		Code, Name string
		Active     bool
	}
	err := h.pool.QueryRow(r.Context(), `INSERT INTO pos_terminals(company_id,code,name,warehouse_id) SELECT $1,$2,$3,$4::bigint WHERE $4::bigint IS NULL OR EXISTS (SELECT 1 FROM warehouses w JOIN branches b ON b.id=w.branch_id WHERE w.id=$4 AND b.company_id=$1) RETURNING id,code,name,active`, companyID, in.Code, in.Name, in.WarehouseID).Scan(&response.ID, &response.Code, &response.Name, &response.Active)
	if err != nil {
		shared.WriteErrorStatus(w, 400, err)
		return
	}
	out(w, 201, response)
}

func (h *Handler) openSession(w http.ResponseWriter, r *http.Request) {
	c, ok := h.cashier(w, r)
	if !ok {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var in struct {
		OpeningFloat float64 `json:"opening_float"`
	}
	if !body(w, r, &in) {
		return
	}
	session, err := h.till.Open(r.Context(), c, id, cents(in.OpeningFloat))
	answer(w, r, http.StatusCreated, session, err)
}

func (h *Handler) closeSession(w http.ResponseWriter, r *http.Request) {
	c, ok := h.cashier(w, r)
	if !ok {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var in struct {
		ClosingAmount *float64 `json:"closing_amount"`
	}
	if !body(w, r, &in) {
		return
	}
	if in.ClosingAmount == nil {
		http.Error(w, "closing_amount is required", http.StatusBadRequest)
		return
	}
	session, err := h.till.Close(r.Context(), c, id, cents(*in.ClosingAmount))
	answer(w, r, http.StatusOK, session, err)
}

func cents(amount float64) int64 { return int64(math.Round(amount * 100)) }

func ids(r *http.Request) (int64, int64, bool) {
	s := shared.SessionFromContext(r.Context())
	if s == nil {
		return 0, 0, false
	}
	u, e := strconv.ParseInt(s.User(), 10, 64)
	if e != nil || u < 1 {
		return 0, 0, false
	}
	c, e := strconv.ParseInt(s.Get("company_id"), 10, 64)
	if e != nil || c < 1 {
		return 0, 0, false
	}
	return u, c, true
}
func body(w http.ResponseWriter, r *http.Request, v any) bool {
	if e := json.NewDecoder(r.Body).Decode(v); e != nil {
		http.Error(w, "invalid JSON", http.StatusBadRequest)
		return false
	}
	return true
}
func out(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
func (h *Handler) createTicket(w http.ResponseWriter, r *http.Request) {
	c, ok := h.cashier(w, r)
	if !ok {
		return
	}
	var in Ticket
	if !body(w, r, &in) {
		return
	}
	sold, err := h.till.Sell(r.Context(), c, in)
	answer(w, r, http.StatusCreated, sold, err)
}

func (h *Handler) payment(w http.ResponseWriter, r *http.Request) {
	c, ok := h.cashier(w, r)
	if !ok {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var in Payment
	if !body(w, r, &in) {
		return
	}
	if in.IdempotencyKey == "" {
		in.IdempotencyKey = r.Header.Get("Idempotency-Key")
	}
	paid, err := h.till.Pay(r.Context(), c, id, in)
	answer(w, r, http.StatusOK, paid, err)
}

func (h *Handler) refund(w http.ResponseWriter, r *http.Request) {
	c, ok := h.cashier(w, r)
	if !ok {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var in struct {
		Reason string `json:"reason"`
	}
	if !body(w, r, &in) {
		return
	}
	returned, err := h.till.Refund(r.Context(), c, id, Return{Reason: in.Reason})
	answer(w, r, http.StatusOK, returned, err)
}

// ============================================================================
// Advanced POS
// ============================================================================

func (h *Handler) createHardware(w http.ResponseWriter, r *http.Request) {
	_, cid, ok := ids(r)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	var in POSHardware
	if err := shared.DecodeJSON(r, &in); err != nil {
		shared.WriteErrorStatus(w, 400, err)
		return
	}
	created, err := h.service.CreatePOSHardware(r.Context(), cid, in)
	if errors.Is(err, ErrNotFound) {
		http.Error(w, "terminal not found", http.StatusNotFound)
		return
	}
	if err != nil {
		shared.WriteErrorStatus(w, 500, err)
		return
	}
	shared.JSONResponse(w, 201, created)
}

func (h *Handler) createLoyaltyMember(w http.ResponseWriter, r *http.Request) {
	_, cid, ok := ids(r)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	var in LoyaltyMember
	if err := shared.DecodeJSON(r, &in); err != nil {
		shared.WriteErrorStatus(w, 400, err)
		return
	}
	in.CompanyID = cid
	created, err := h.service.CreateLoyaltyMember(r.Context(), in)
	if err != nil {
		shared.WriteErrorStatus(w, 500, err)
		return
	}
	shared.JSONResponse(w, 201, created)
}

func (h *Handler) createGiftCard(w http.ResponseWriter, r *http.Request) {
	_, cid, ok := ids(r)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	var in GiftCard
	if err := shared.DecodeJSON(r, &in); err != nil {
		shared.WriteErrorStatus(w, 400, err)
		return
	}
	in.CompanyID = cid
	created, err := h.service.CreateGiftCard(r.Context(), in)
	if err != nil {
		shared.WriteErrorStatus(w, 500, err)
		return
	}
	shared.JSONResponse(w, 201, created)
}

// CatalogProduct is a product with its price, and its tax in hundredths of a
// percent. TaxBasisPoints is null for one that cannot be sold yet.
type CatalogProduct struct {
	ID             int64  `json:"id"`
	SKU            string `json:"sku"`
	Name           string `json:"name"`
	CategoryID     int64  `json:"category_id"`
	CategoryName   string `json:"category_name"`
	PriceCents     int64  `json:"price_cents"`
	TaxBasisPoints *int64 `json:"tax_basis_points"`
	Unit           string `json:"unit"`
	Barcode        string `json:"barcode"`
	// Prices are those of a price list, by the quantity from which each counts. PriceCents is that of one.
	Prices []CatalogPrice `json:"prices,omitempty" db:"-"`
	Units  []CatalogUnit  `json:"units,omitempty" db:"-"`
}

// CatalogUnit is a further unit that a product is sold in, such as a carton, with what one of it costs. Its prices count from
// so many of it on.
type CatalogUnit struct {
	Name       string         `json:"name"`
	Is         string         `json:"is"` // such as 12 PCS
	Barcode    string         `json:"barcode"`
	PriceCents int64          `json:"price_cents"`
	Prices     []CatalogPrice `json:"prices,omitempty"`
}

// CatalogPrice is what a product costs from a quantity on. List names the price list, if it is from one.
type CatalogPrice struct {
	From  int64  `json:"from"`
	Cents int64  `json:"cents"`
	List  string `json:"list"`
}

type CatalogCategory struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
}

// TerminalInfo is a terminal, and who has it open.
type TerminalInfo struct {
	ID        int64  `json:"id"`
	Code      string `json:"code"`
	Name      string `json:"name"`
	SessionID int64  `json:"session_id"`
	CashierID int64  `json:"cashier_id"`
	Cashier   string `json:"cashier"`
}

type CashierInfo struct {
	ID      int64  `json:"id"`
	Name    string `json:"name"`
	Manages bool   `json:"manages"`
}

type CompanyInfo struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
}

type CatalogResponse struct {
	Terminals  []TerminalInfo    `json:"terminals"`
	Warehouses []CompanyInfo     `json:"warehouses"` // for a manager who adds a terminal
	Cashier    CashierInfo       `json:"cashier"`
	Company    CompanyInfo       `json:"company"`
	Currency   string            `json:"currency"`
	Categories []CatalogCategory `json:"categories"`
	Products   []CatalogProduct  `json:"products"`
}

type RecentTicket struct {
	ID            int64     `json:"id"`
	Number        string    `json:"number"`
	Currency      string    `json:"currency"`
	SubtotalCents int64     `json:"subtotal_cents"`
	TaxCents      int64     `json:"tax_cents"`
	TotalCents    int64     `json:"total_cents"`
	PaidCents     int64     `json:"paid_cents"`
	Status        string    `json:"status"`
	CreatedAt     time.Time `json:"created_at"`
	Method        string    `json:"method"` // of the last payment
	ReturnedCents int64     `json:"returned_cents"`
}

func (h *Handler) catalog(w http.ResponseWriter, r *http.Request) {
	c, ok := h.cashier(w, r)
	if !ok {
		return
	}
	answerWith, err := h.loadCatalog(r.Context(), c)
	if err != nil {
		slog.ErrorContext(r.Context(), "load till catalog", slog.Any("error", err))
		shared.WriteHTTPError(w, http.StatusInternalServerError, "")
		return
	}
	out(w, http.StatusOK, answerWith)
}

func (h *Handler) loadCatalog(ctx context.Context, c Cashier) (CatalogResponse, error) {
	data := CatalogResponse{Cashier: CashierInfo{ID: c.UserID, Manages: c.Manages}, Company: CompanyInfo{ID: c.CompanyID}, Categories: []CatalogCategory{}}
	if err := h.pool.QueryRow(ctx, `SELECT c.name,c.base_currency,COALESCE(NULLIF(u.name,''),u.email) FROM companies c, users u WHERE c.id=$1 AND u.id=$2`, c.CompanyID, c.UserID).Scan(&data.Company.Name, &data.Currency, &data.Cashier.Name); err != nil {
		return data, err
	}
	rows, err := h.pool.Query(ctx, `SELECT t.id,t.code,t.name,COALESCE(s.id,0),COALESCE(s.cashier_id,0),COALESCE(NULLIF(u.name,''),u.email,'')
		FROM pos_terminals t
		LEFT JOIN LATERAL (SELECT id,cashier_id FROM pos_sessions WHERE terminal_id=t.id AND status='OPEN' ORDER BY (cashier_id=$2) DESC,id DESC LIMIT 1) s ON TRUE
		LEFT JOIN users u ON u.id=s.cashier_id
		WHERE t.company_id=$1 AND t.active ORDER BY t.code,t.id`, c.CompanyID, c.UserID)
	if err != nil {
		return data, err
	}
	if data.Terminals, err = pgx.CollectRows(rows, pgx.RowToStructByPos[TerminalInfo]); err != nil {
		return data, err
	}
	if c.Manages {
		if rows, err = h.pool.Query(ctx, `SELECT w.id,w.name FROM warehouses w JOIN branches b ON b.id=w.branch_id WHERE b.company_id=$1 ORDER BY w.name,w.id`, c.CompanyID); err != nil {
			return data, err
		}
		if data.Warehouses, err = pgx.CollectRows(rows, pgx.RowToStructByPos[CompanyInfo]); err != nil {
			return data, err
		}
	}
	rows, err = h.pool.Query(ctx, `SELECT p.id,p.sku,p.name,COALESCE(p.category_id,0),COALESCE(g.name,''),(p.price*100)::bigint,(x.rate*100)::bigint,COALESCE(n.name,'pcs'),
			COALESCE((SELECT barcode FROM wms_barcode_aliases WHERE product_id=p.id AND product_unit_id IS NULL AND company_id=$1 ORDER BY id LIMIT 1),p.sku)
		FROM products p LEFT JOIN categories g ON g.id=p.category_id LEFT JOIN units n ON n.id=p.unit_id LEFT JOIN taxes x ON x.id=p.tax_id
		WHERE p.is_active AND p.deleted_at IS NULL AND (p.company_id=$1 OR p.company_id IS NULL) ORDER BY p.name,p.id`, c.CompanyID)
	if err != nil {
		return data, err
	}
	if data.Products, err = pgx.CollectRows(rows, pgx.RowToStructByPos[CatalogProduct]); err != nil {
		return data, err
	}
	if err := h.listed(ctx, c.CompanyID, data.Currency, data.Products); err != nil {
		return data, err
	}
	seen := map[int64]bool{0: true}
	for _, p := range data.Products {
		if !seen[p.CategoryID] {
			seen[p.CategoryID] = true
			data.Categories = append(data.Categories, CatalogCategory{ID: p.CategoryID, Name: p.CategoryName})
		}
	}
	return data, nil
}

// step is a quantity from which a price of the general price list can count: of a further unit if it has one, and of the base
// unit otherwise.
type step struct {
	product, unit int64
	from          float64
}

// listed gives products the prices of the general price list, and the further units that they are sold in.
func (h *Handler) listed(ctx context.Context, companyID int64, currency string, products []CatalogProduct) error {
	if h.till == nil || !h.till.lists {
		return nil
	}
	rows, err := h.pool.Query(ctx, `SELECT l.product_id,COALESCE(l.product_unit_id,0),l.min_quantity::float8 FROM price_list_lines l
		WHERE l.company_id=$1 AND l.period_id=ANY(ARRAY(SELECT v.id FROM price_lists p JOIN price_list_periods v ON v.price_list_id=p.id AND v.company_id=p.company_id
			WHERE p.company_id=$1 AND p.is_default AND v.released_at IS NOT NULL AND v.valid_from<=$2 AND (v.valid_to IS NULL OR v.valid_to>=$2))) ORDER BY 1,3`, companyID, shared.BusinessToday().Format(time.DateOnly))
	if err != nil {
		return err
	}
	steps := map[int64][]step{}
	var one step
	if _, err := pgx.ForEachRow(rows, []any{&one.product, &one.unit, &one.from}, func() error {
		steps[one.product] = append(steps[one.product], one)
		return nil
	}); err != nil {
		return err
	}
	of, barcodes, err := h.soldBy(ctx, companyID)
	if err != nil {
		return err
	}
	// Whole units are sold, so a price from 2.5 on begins with three. What holds at each step is for prices.Find to say.
	var asked []prices.Asked
	ask := func(product int64, unit units.Unit) {
		at := []float64{1}
		for _, s := range steps[product] {
			from := s.from
			if s.unit == 0 && !unit.Base() {
				from = from * float64(unit.Den) / float64(unit.Num)
			} else if s.unit != unit.ID {
				continue
			}
			at = append(at, math.Max(math.Ceil(from-1e-9), 1))
		}
		slices.Sort(at)
		for _, quantity := range slices.Compact(at) {
			pieces := quantity
			if !unit.Base() {
				var err error
				if pieces, err = unit.ToBase(quantity, unit.Name); err != nil {
					continue // so many of it cannot be sold
				}
			}
			asked = append(asked, prices.Asked{ProductID: product, Unit: unit, Quantity: quantity, Pieces: pieces})
		}
	}
	for _, p := range products {
		if len(steps[p.ID]) > 0 {
			ask(p.ID, units.Unit{})
		}
		for _, unit := range of[p.ID] {
			ask(p.ID, unit)
		}
	}
	if len(asked) == 0 {
		return nil
	}
	held, err := prices.Find(ctx, h.pool, prices.Terms{CompanyID: companyID, Currency: currency, Day: shared.BusinessToday()}, asked)
	if err != nil {
		return err
	}
	type sold struct{ product, unit int64 }
	at := map[sold][]CatalogPrice{}
	for i, p := range held {
		if p.Source == "" && !asked[i].Unit.Base() {
			continue // a unit without a price is not sold
		}
		key := sold{asked[i].ProductID, asked[i].Unit.ID}
		at[key] = append(at[key], CatalogPrice{From: int64(asked[i].Quantity), Cents: cents(p.Price), List: p.List})
	}
	for i := range products {
		p := &products[i]
		if found := at[sold{p.ID, 0}]; slices.ContainsFunc(found, func(p CatalogPrice) bool { return p.List != "" }) {
			p.Prices, p.PriceCents = found, found[0].Cents
		}
		for _, unit := range of[p.ID] {
			if found := at[sold{p.ID, unit.ID}]; len(found) > 0 {
				p.Units = append(p.Units, CatalogUnit{Name: unit.Name, Is: unit.Factor(p.Unit), Barcode: barcodes[unit.ID], PriceCents: found[0].Cents, Prices: found})
			}
		}
	}
	return nil
}

// soldBy returns the further units that the products of a company are sold in, and their barcodes.
func (h *Handler) soldBy(ctx context.Context, companyID int64) (map[int64][]units.Unit, map[int64]string, error) {
	rows, err := h.pool.Query(ctx, `SELECT x.product_id,x.id,u.code,x.num,x.den,COALESCE((SELECT MIN(b.barcode) FROM wms_barcode_aliases b WHERE b.product_unit_id=x.id AND b.company_id=$1),'')
		FROM product_units x JOIN units u ON u.id=x.unit_id JOIN products p ON p.id=x.product_id WHERE x.sells AND x.active AND (p.company_id=$1 OR p.company_id IS NULL) ORDER BY x.product_id,x.num::numeric/x.den,x.id`, companyID)
	if err != nil {
		return nil, nil, err
	}
	of, barcodes := map[int64][]units.Unit{}, map[int64]string{}
	var product int64
	var unit units.Unit
	var barcode string
	_, err = pgx.ForEachRow(rows, []any{&product, &unit.ID, &unit.Name, &unit.Num, &unit.Den, &barcode}, func() error {
		of[product], barcodes[unit.ID] = append(of[product], unit), barcode
		return nil
	})
	return of, barcodes, err
}

// recentTickets lists those that are paid in part first, as they keep a session
// from being closed, and then the last ones, or those whose number is asked for.
func (h *Handler) recentTickets(w http.ResponseWriter, r *http.Request) {
	if h.pool == nil {
		http.Error(w, "POS database unavailable", http.StatusServiceUnavailable)
		return
	}
	_, companyID, ok := ids(r)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	rows, err := h.pool.Query(r.Context(), `
		WITH picked AS (
			(SELECT id, 1 AS place FROM pos_tickets WHERE company_id = $1 AND number = $2)
			UNION ALL
			(SELECT id, 2 FROM pos_tickets t WHERE company_id = $1 AND status = 'DRAFT' AND $2 = '' AND EXISTS (SELECT 1 FROM pos_payments WHERE ticket_id = t.id) ORDER BY id DESC LIMIT 20)
			UNION ALL
			(SELECT id, 3 FROM pos_tickets WHERE company_id = $1 AND ($2 = '' OR POSITION(UPPER($2) IN number) > 0) ORDER BY id DESC LIMIT 20)
		)
		SELECT t.id, t.number, t.currency, (t.subtotal * 100)::bigint, (t.tax_amount * 100)::bigint,
		       (t.total * 100)::bigint, COALESCE((SELECT SUM(amount*100) FROM pos_payments WHERE ticket_id = t.id), 0)::bigint,
		       t.status, t.created_at, COALESCE((SELECT method FROM pos_payments WHERE ticket_id = t.id ORDER BY id DESC LIMIT 1), ''),
		       COALESCE((SELECT SUM(b.amount*100) FROM pos_refund_payments b JOIN pos_refunds r ON r.id = b.refund_id WHERE r.ticket_id = t.id), 0)::bigint
		FROM (SELECT id, MIN(place) AS place FROM picked GROUP BY id) p JOIN pos_tickets t ON t.id = p.id
		ORDER BY p.place, t.id DESC
	`, companyID, strings.TrimSpace(r.URL.Query().Get("number")))
	if err != nil {
		shared.WriteErrorStatus(w, http.StatusInternalServerError, err)
		return
	}
	tickets, err := pgx.CollectRows(rows, pgx.RowToStructByPos[RecentTicket])
	if err != nil {
		shared.WriteErrorStatus(w, http.StatusInternalServerError, err)
		return
	}
	out(w, http.StatusOK, tickets)
}
