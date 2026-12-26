package inventory

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/masterdata/choices"
	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

// Handler wires HTTP endpoints for inventory module.
type Handler struct {
	logger    *slog.Logger
	service   *Service
	templates *view.Engine
	csrf      *shared.CSRFManager
	sessions  *shared.SessionManager
	rbac      rbac.Middleware
	pool      *pgxpool.Pool
	reorder   func(ctx context.Context, companyID, actorID int64) (int, error)
	lots      *Repository // nil: the page of lots is not served
}

// NewHandler constructs inventory handler.
func NewHandler(logger *slog.Logger, service *Service, templates *view.Engine, csrf *shared.CSRFManager, sessions *shared.SessionManager, rbac rbac.Middleware, pool *pgxpool.Pool) *Handler {
	return &Handler{logger: logger, service: service, templates: templates, csrf: csrf, sessions: sessions, rbac: rbac, pool: pool}
}

// Stock documents belong to the company of their warehouse.
const (
	ownWarehouse  = `SELECT 1 FROM warehouses w JOIN branches b ON b.id=w.branch_id WHERE w.id=$1 AND b.company_id=$2`
	ownAdjustment = `SELECT 1 FROM inventory_adjustments d JOIN warehouses w ON w.id=d.warehouse_id JOIN branches b ON b.id=w.branch_id WHERE d.id=$1 AND b.company_id=$2`
	ownStockTake  = `SELECT 1 FROM inventory_stock_takes d JOIN warehouses w ON w.id=d.warehouse_id JOIN branches b ON b.id=w.branch_id WHERE d.id=$1 AND b.company_id=$2`
	usableProduct = `SELECT 1 FROM products WHERE id=$1 AND (company_id=$2 OR company_id IS NULL)`
)

var errUnavailable = errors.New("inventory: warehouse or product is not available in this company")

var errQuantity = errors.New("inventory: quantity is not a number")

func init() {
	shared.RegisterUserSafeMessage(errQuantity, "Jumlah harus berupa angka / The quantity must be a number")
	shared.RegisterUserSafeMessage(errUnavailable, "Gudang atau produk tidak tersedia di perusahaan ini / The warehouse or product is not available in this company")
}

func (h *Handler) flash(r *http.Request, kind, message string) {
	if sess := shared.SessionFromContext(r.Context()); sess != nil {
		sess.AddFlash(shared.FlashMessage{Kind: kind, Message: message})
	}
}

func sessionCompany(r *http.Request) int64 {
	id, _ := shared.CompanyIDFromContext(r.Context())
	return id
}

// usable checks the warehouses and the product a form names; 0 names none.
func (h *Handler) usable(r *http.Request, productID int64, warehouseIDs ...int64) error {
	check := func(query string, id int64) error {
		found, err := shared.FindsRow(r.Context(), h.pool, query, id, sessionCompany(r))
		if err == nil && !found {
			err = errUnavailable
		}
		return err
	}
	for _, id := range warehouseIDs {
		if err := check(ownWarehouse, id); err != nil {
			return err
		}
	}
	if productID == 0 {
		return nil
	}
	return check(usableProduct, productID)
}

// MountRoutes registers inventory routes.
func (h *Handler) MountRoutes(r chi.Router) {
	adjustment := shared.OwnRecord(h.pool, h.logger, "id", ownAdjustment)
	stockTake := shared.OwnRecord(h.pool, h.logger, "id", ownStockTake)
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAny("inventory.view"))
		r.Get("/stock-card", h.handleStockCard)
		r.Get("/dashboard", h.handleDashboard)
		if h.lots != nil {
			r.Get("/lots", h.showLots)
			r.Get("/lots/movements/{id}", func(w http.ResponseWriter, r *http.Request) { h.showMovement(w, r, nil) })
		}
	})
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAll("inventory.edit"))
		r.Get("/adjustments", h.handleListAdjustments)
		r.Get("/adjustments/new", h.showAdjustmentForm)
		r.Post("/adjustments", h.handleCreateAdjustment)
		r.With(adjustment).Get("/adjustments/{id}", h.handleShowAdjustment)
		r.With(adjustment).Post("/adjustments/{id}/lines", h.handleAddAdjustmentLine)
		r.With(adjustment).Post("/adjustments/{id}/post", h.handlePostAdjustment)
		r.Get("/transfers", h.showTransferForm)
		r.Post("/transfers", h.handleTransfer)
		r.Post("/reorder-requests", h.handleCreateReorderRequests)

		r.Get("/stock-takes", h.handleListStockTakes)
		r.Get("/stock-takes/new", h.showCreateStockTakeForm)
		r.Post("/stock-takes", h.handleCreateStockTake)
		r.With(stockTake).Get("/stock-takes/{id}", h.handleShowStockTake)
		r.With(stockTake).Post("/stock-takes/{id}/lines", h.handleAddStockTakeLine)
		r.With(stockTake).Post("/stock-takes/{id}/post", h.handlePostStockTake)
		r.Get("/valuation", h.handleValuation)
		if h.lots != nil {
			r.Get("/check", h.showCheck)
			r.Post("/check", h.reconcile)
			r.Post("/lots/{id}/count", h.countLot)
			r.Post("/lots/serials", h.changeSerials)
			r.Post("/lots/movements/{id}", h.nameLots)
		}
	})
}

// SetReorder connects low stock to the purchasing of a company. It returns how many requests
// were made.
func (h *Handler) SetReorder(reorder func(ctx context.Context, companyID, actorID int64) (int, error)) {
	h.reorder = reorder
}

func (h *Handler) handleCreateReorderRequests(w http.ResponseWriter, r *http.Request) {
	sess, _ := h.sessions.Load(r.Context(), r)
	count, err := h.reorder(r.Context(), sessionCompany(r), currentUserID(sess))
	if err != nil {
		if sess != nil {
			sess.AddFlash(shared.FlashMessage{Kind: "error", Message: shared.UserSafeMessage(err)})
		}
		_ = h.sessions.Commit(r.Context(), w, r, sess)
		http.Redirect(w, r, "/inventory/dashboard", http.StatusSeeOther)
		return
	}
	if sess != nil {
		sess.AddFlash(shared.FlashMessage{Kind: "success", Message: fmt.Sprintf("%d permintaan pembelian dibuat / %d purchase requests were made", count, count)})
	}
	_ = h.sessions.Commit(r.Context(), w, r, sess)
	http.Redirect(w, r, "/procurement/prs", http.StatusSeeOther)
}

// stockCardRows is how many movements the page shows, the latest.
const stockCardRows = 500

type stockCardPageData struct {
	WarehouseID int64
	ProductID   int64
	From        string
	To          string
	Entries     []StockCardEntry
	More        bool // there are earlier movements
	PDF         string
	Errors      map[string]string
	AppEnv      string
	Product     string // as it was entered
	Warehouses  []choices.Option
	Products    []choices.Product
}

type transferForm struct {
	SrcWarehouse int64
	DstWarehouse int64
	ProductID    int64
	Qty          float64
	LotNumber    string
	Note         string
	Code         string
}

func (h *Handler) handleStockCard(w http.ResponseWriter, r *http.Request) {
	sess := shared.SessionFromContext(r.Context())
	csrfToken, _ := h.csrf.EnsureToken(r.Context(), sess)
	data := stockCardPageData{Errors: map[string]string{}}
	q := r.URL.Query()
	if warehouseStr := q.Get("warehouse_id"); warehouseStr != "" {
		if id, err := strconv.ParseInt(warehouseStr, 10, 64); err == nil {
			data.WarehouseID = id
		} else {
			data.Errors["warehouse_id"] = "Warehouse tidak valid"
		}
	}
	if productStr := q.Get("product_id"); productStr != "" {
		if id, err := strconv.ParseInt(productStr, 10, 64); err == nil {
			data.ProductID = id
		} else {
			data.Errors["product_id"] = "Produk tidak valid"
		}
	}
	if h.pool != nil {
		company, ok := shared.CompanyIDFromContext(r.Context())
		service := choices.NewService(h.pool)
		var err, err2 error
		if ok {
			data.Warehouses, err = service.Warehouses(r.Context(), company)
			data.Products, err2 = service.Products(r.Context(), company)
		}
		if data.Product = strings.TrimSpace(q.Get("product")); data.Product == "" && data.ProductID > 0 {
			data.Product = "#" + strconv.FormatInt(data.ProductID, 10)
		}
		if data.Product != "" && ok && err == nil && err2 == nil {
			var found map[string]choices.Product
			if found, err = service.Find(r.Context(), company, []string{data.Product}); err == nil {
				if product, known := found[data.Product]; known {
					data.ProductID, data.Product = product.ID, product.Label()
				} else {
					data.Errors["general"] = "Produk ini tidak ditemukan / There is no such product"
				}
			}
		}
		if err := errors.Join(err, err2); err != nil {
			data.Errors["general"] = shared.UserSafeMessage(err)
			h.logger.Error("list warehouses and products", slog.Any("error", err))
		}
	}
	data.From = q.Get("from")
	data.To = q.Get("to")
	if data.WarehouseID != 0 && data.ProductID != 0 && len(data.Errors) == 0 {
		var fromTime, toTime time.Time
		var err error
		if data.From != "" {
			fromTime, err = time.ParseInLocation("2006-01-02", data.From, time.Local)
			if err != nil {
				data.Errors["from"] = "Tanggal mulai tidak valid"
			}
		}
		if data.To != "" {
			toTime, err = time.ParseInLocation("2006-01-02", data.To, time.Local)
			if err != nil {
				data.Errors["to"] = "Tanggal akhir tidak valid"
			} else {
				// Set to end of day
				toTime = toTime.Add(24*time.Hour - 1*time.Nanosecond)
			}
		}
		if len(data.Errors) == 0 {
			var entries []StockCardEntry
			err := h.usable(r, data.ProductID, data.WarehouseID)
			if err == nil {
				entries, err = h.service.GetStockCard(r.Context(), StockCardFilter{WarehouseID: data.WarehouseID, ProductID: data.ProductID, From: fromTime, To: toTime, Limit: stockCardRows + 1})
				if data.More = len(entries) > stockCardRows; data.More {
					entries = entries[1:]
				}
			}
			if err != nil {
				data.Errors["general"] = shared.UserSafeMessage(err)
				h.logger.Error("failed to get stock card", slog.Any("error", err))
			} else {
				data.Entries = entries
				if granted, _ := h.rbac.Granted(r); slices.Contains(granted, shared.PermReportView) {
					data.PDF = "/report/stock-card/pdf?" + url.Values{"warehouse_id": {strconv.FormatInt(data.WarehouseID, 10)}, "product_id": {strconv.FormatInt(data.ProductID, 10)}, "from": {data.From}, "to": {data.To}}.Encode()
				}
				h.logger.Info("got stock card",
					slog.Int("count", len(entries)),
					slog.Int64("warehouse_id", data.WarehouseID),
					slog.Int64("product_id", data.ProductID))
			}
		}
	} else {
		h.logger.Info("stock card missing filters",
			slog.Int64("warehouse_id", data.WarehouseID),
			slog.Int64("product_id", data.ProductID))
	}
	var flash *shared.FlashMessage
	if sess != nil {
		flash = sess.PopFlash()
	}
	viewData := view.TemplateData{Title: "Kartu Stok", CSRFToken: csrfToken, Flash: flash, CurrentPath: r.URL.Path, Data: data}
	if err := h.templates.Render(w, "pages/inventory/stock_card.html", viewData); err != nil {
		h.logger.Error("render stock card", slog.Any("error", err))
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
	}
}

func (h *Handler) handleListAdjustments(w http.ResponseWriter, r *http.Request) {
	items, err := h.service.ListAdjustments(r.Context(), sessionCompany(r))
	if err != nil {
		h.logger.Error("list adjustments", slog.Any("error", err))
		http.Error(w, "Gagal memuat daftar penyesuaian", http.StatusInternalServerError)
		return
	}
	h.render(w, r, "pages/inventory/adjustment_list.html", map[string]any{
		"Adjustments": items,
	}, http.StatusOK)
}

func (h *Handler) showAdjustmentForm(w http.ResponseWriter, r *http.Request) {
	warehouses, err := h.getWarehouses(r.Context(), sessionCompany(r))
	if err != nil {
		h.logger.Error("get warehouses", slog.Any("error", err))
		http.Error(w, "Gagal memuat gudang", http.StatusInternalServerError)
		return
	}
	h.render(w, r, "pages/inventory/adjustment_form.html", map[string]any{
		"Warehouses": warehouses,
	}, http.StatusOK)
}

func (h *Handler) handleCreateAdjustment(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
		return
	}
	warehouseID, _ := strconv.ParseInt(r.PostFormValue("warehouse_id"), 10, 64)
	adjustmentAt, _ := time.Parse("2006-01-02", r.PostFormValue("adjustment_at"))
	if adjustmentAt.IsZero() {
		adjustmentAt = time.Now()
	}

	sess := shared.SessionFromContext(r.Context())

	var id int64
	err := h.usable(r, 0, warehouseID)
	if err == nil {
		id, err = h.service.CreateAdjustment(r.Context(), CreateAdjustmentInput{
			WarehouseID:  warehouseID,
			AdjustmentAt: adjustmentAt,
			Note:         r.PostFormValue("note"),
		}, currentUserID(sess))
	}
	if err != nil {
		h.logger.Error("create adjustment", slog.Any("error", err))
		if sess != nil {
			sess.AddFlash(shared.FlashMessage{Kind: "error", Message: shared.UserSafeMessage(err)})
		}
		http.Redirect(w, r, "/inventory/adjustments/new", http.StatusSeeOther)
		return
	}
	if sess != nil {
		sess.AddFlash(shared.FlashMessage{Kind: "success", Message: "Dokumen penyesuaian dibuat"})
	}
	http.Redirect(w, r, "/inventory/adjustments/"+strconv.FormatInt(id, 10), http.StatusSeeOther)
}

func (h *Handler) handleShowAdjustment(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	adj, err := h.service.GetAdjustment(r.Context(), sessionCompany(r), id)
	if err != nil {
		h.logger.Error("get adjustment", slog.Any("error", err), slog.Int64("id", id))
		http.Error(w, "Penyesuaian tidak ditemukan", http.StatusNotFound)
		return
	}
	products, _ := h.getProducts(r.Context(), sessionCompany(r))

	h.render(w, r, "pages/inventory/adjustment_detail.html", map[string]any{
		"Adjustment": adj,
		"Products":   products,
	}, http.StatusOK)
}

func (h *Handler) handleAddAdjustmentLine(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err := r.ParseForm(); err != nil {
		http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
		return
	}
	productID, _ := strconv.ParseInt(r.PostFormValue("product_id"), 10, 64)
	qty, _ := shared.ParseOptionalAmount(r.PostFormValue("qty")) // the service refuses 0
	unitCost, costErr := submittedCost(r)

	sess := shared.SessionFromContext(r.Context())
	expiry, expiryErr := expiryDate(r)
	err := errors.Join(costErr, expiryErr, h.usable(r, productID))
	if err == nil {
		err = h.service.AddAdjustmentLine(r.Context(), sessionCompany(r), id, AddAdjustmentLineInput{
			ProductID: productID,
			Qty:       qty,
			UnitCost:  unitCost,
			Note:      r.PostFormValue("note"),

			LotNumber:  strings.TrimSpace(r.PostFormValue("lot_number")),
			ExpiryDate: expiry,
		})
	}
	if err != nil {
		h.logger.Error("add adjustment line", slog.Any("error", err))
		if sess != nil {
			sess.AddFlash(shared.FlashMessage{Kind: "error", Message: shared.UserSafeMessage(err)})
		}
		http.Redirect(w, r, "/inventory/adjustments/"+strconv.FormatInt(id, 10), http.StatusSeeOther)
		return
	}
	if sess != nil {
		sess.AddFlash(shared.FlashMessage{Kind: "success", Message: "Item ditambahkan"})
	}
	http.Redirect(w, r, "/inventory/adjustments/"+strconv.FormatInt(id, 10), http.StatusSeeOther)
}

// submittedCost is the unit cost of a line, nil when it was left empty.
func submittedCost(r *http.Request) (*float64, error) {
	value := strings.TrimSpace(r.PostFormValue("unit_cost"))
	if value == "" {
		return nil, nil
	}
	cost, err := shared.ParseMoney(value)
	if errors.Is(err, shared.ErrUnclearAmount) {
		return nil, err
	}
	if err != nil {
		return nil, ErrInvalidUnitCost
	}
	return &cost, nil
}

func (h *Handler) handlePostAdjustment(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	sess := shared.SessionFromContext(r.Context())
	userID := currentUserID(sess)

	if err := h.service.PostAdjustmentDocument(r.Context(), sessionCompany(r), id, userID); err != nil {
		h.logger.Error("post adjustment", slog.Any("error", err), slog.Int64("id", id))
		if sess != nil {
			msg, held := QualityHoldMessage(err)
			if !held {
				msg = shared.UserSafeMessage(err)
			}
			sess.AddFlash(shared.FlashMessage{Kind: "error", Message: msg})
		}
		http.Redirect(w, r, "/inventory/adjustments/"+strconv.FormatInt(id, 10), http.StatusSeeOther)
		return
	}
	if sess != nil {
		sess.AddFlash(shared.FlashMessage{Kind: "success", Message: "Penyesuaian stok berhasil diposting"})
	}
	http.Redirect(w, r, "/inventory/adjustments/"+strconv.FormatInt(id, 10), http.StatusSeeOther)
}

func (h *Handler) showTransferForm(w http.ResponseWriter, r *http.Request) {
	h.renderTransfer(w, r, transferForm{}, map[string]string{}, http.StatusOK)
}

func (h *Handler) handleTransfer(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
		return
	}
	sess := shared.SessionFromContext(r.Context())
	form, errors := parseTransferForm(r)
	if len(errors) == 0 {
		if err := h.usable(r, form.ProductID, form.SrcWarehouse, form.DstWarehouse); err != nil {
			errors["general"] = shared.UserSafeMessage(err)
		}
	}
	if len(errors) == 0 {
		if err := h.service.CheckLot(r.Context(), form.SrcWarehouse, form.ProductID, form.LotNumber, form.Qty); err != nil {
			errors["general"] = shared.UserSafeMessage(err)
		}
	}
	if len(errors) == 0 {
		_, _, err := h.service.PostTransfer(shared.OnceOnly(r, "stock transfer"), TransferInput{
			Code:         form.Code,
			ProductID:    form.ProductID,
			Qty:          form.Qty,
			SrcWarehouse: form.SrcWarehouse,
			DstWarehouse: form.DstWarehouse,
			LotNumber:    form.LotNumber,
			Note:         form.Note,
			ActorID:      currentUserID(sess),
			RefModule:    "INVENTORY",
		})
		if err != nil {
			if sentTwice(err) {
				if sess != nil {
					sess.AddFlash(shared.FlashMessage{Kind: "error", Message: shared.UserSafeMessage(err)})
				}
				http.Redirect(w, r, "/inventory/transfers", http.StatusSeeOther)
				return
			}
			h.logger.Error("post transfer failed", slog.Any("error", err))
			message, held := QualityHoldMessage(err)
			if !held {
				message = shared.UserSafeMessage(err)
			}
			errors["general"] = message
		} else {
			if sess != nil {
				sess.AddFlash(shared.FlashMessage{Kind: "success", Message: "Transfer stok berhasil"})
			}
			http.Redirect(w, r, "/inventory/transfers", http.StatusSeeOther)
			return
		}
	}
	h.renderTransfer(w, r, form, errors, http.StatusBadRequest)
}

func sentTwice(err error) bool { return errors.Is(err, shared.ErrSentTwice) }

func (h *Handler) renderTransfer(w http.ResponseWriter, r *http.Request, form transferForm, errors map[string]string, status int) {
	sess := shared.SessionFromContext(r.Context())
	csrfToken, _ := h.csrf.EnsureToken(r.Context(), sess)
	var flash *shared.FlashMessage
	if sess != nil {
		flash = sess.PopFlash()
	}

	warehouses, _ := h.getWarehouses(r.Context(), sessionCompany(r))
	products, _ := h.getProducts(r.Context(), sessionCompany(r))

	viewData := view.TemplateData{
		Title:       "Transfer Stok",
		CSRFToken:   csrfToken,
		Flash:       flash,
		CurrentPath: r.URL.Path,
		Data: map[string]any{
			"Form":       form,
			"Errors":     errors,
			"Warehouses": warehouses,
			"Products":   products,
		},
	}
	if err := h.templates.RenderStatus(w, "pages/inventory/transfer_form.html", viewData, status); err != nil {
		h.logger.Error("render transfer", slog.Any("error", err))
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
	}
}

func parseTransferForm(r *http.Request) (transferForm, map[string]string) {
	errors := make(map[string]string)
	form := transferForm{LotNumber: strings.TrimSpace(r.PostFormValue("lot_number")), Note: r.PostFormValue("note"), Code: r.PostFormValue("code")}
	if src, err := strconv.ParseInt(r.PostFormValue("src_warehouse"), 10, 64); err == nil {
		form.SrcWarehouse = src
	} else {
		errors["src_warehouse"] = "Gudang asal wajib"
	}
	if dst, err := strconv.ParseInt(r.PostFormValue("dst_warehouse"), 10, 64); err == nil {
		form.DstWarehouse = dst
	} else {
		errors["dst_warehouse"] = "Gudang tujuan wajib"
	}
	if productID, err := strconv.ParseInt(r.PostFormValue("product_id"), 10, 64); err == nil {
		form.ProductID = productID
	} else {
		errors["product_id"] = "Produk wajib"
	}
	if qty, err := shared.ParseAmount(r.PostFormValue("qty")); err == nil {
		form.Qty = qty
	} else {
		errors["qty"] = "Qty tidak valid"
	}
	return form, errors
}

func currentUserID(sess *shared.Session) int64 {
	if sess == nil {
		return 0
	}
	id, _ := strconv.ParseInt(sess.User(), 10, 64)
	return id
}

func (h *Handler) handleListStockTakes(w http.ResponseWriter, r *http.Request) {
	st, err := h.service.repo.ListStockTakes(r.Context(), sessionCompany(r))
	if err != nil {
		h.logger.Error("list stock takes failed", slog.Any("error", err))
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	h.render(w, r, "pages/inventory/stock_take_list.html", map[string]any{
		"StockTakes": st,
	}, http.StatusOK)
}

func (h *Handler) showCreateStockTakeForm(w http.ResponseWriter, r *http.Request) {
	warehouses, _ := h.getWarehouses(r.Context(), sessionCompany(r))
	h.render(w, r, "pages/inventory/stock_take_form.html", map[string]any{
		"Warehouses": warehouses,
	}, http.StatusOK)
}

func (h *Handler) handleCreateStockTake(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
		return
	}

	warehouseID, _ := strconv.ParseInt(r.FormValue("warehouse_id"), 10, 64)
	note := r.FormValue("note")
	takenAt, _ := time.Parse("2006-01-02", r.FormValue("taken_at"))
	if takenAt.IsZero() {
		takenAt = time.Now()
	}

	sess := shared.SessionFromContext(r.Context())
	if err := h.usable(r, 0, warehouseID); err != nil {
		shared.WriteErrorStatus(w, http.StatusBadRequest, err)
		return
	}
	id, err := h.service.CreateStockTake(r.Context(), CreateStockTakeInput{
		WarehouseID: warehouseID,
		Note:        note,
		TakenAt:     takenAt,
		CreatedBy:   currentUserID(sess),
	})

	if err != nil {
		h.logger.Error("create stock take failed", slog.Any("error", err))
		// render with error...
		shared.WriteErrorStatus(w, http.StatusBadRequest, err)
		return
	}

	http.Redirect(w, r, "/inventory/stock-takes/"+strconv.FormatInt(id, 10), http.StatusSeeOther)
}

func (h *Handler) handleShowStockTake(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	st, err := h.service.GetStockTake(r.Context(), sessionCompany(r), id)
	if err != nil {
		http.Error(w, "Stock Take not found", http.StatusNotFound)
		return
	}

	products, _ := h.getProducts(r.Context(), sessionCompany(r))

	h.render(w, r, "pages/inventory/stock_take_detail.html", map[string]any{
		"StockTake": st,
		"Products":  products,
	}, http.StatusOK)
}

func (h *Handler) handleAddStockTakeLine(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err := r.ParseForm(); err != nil {
		http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
		return
	}

	productID, _ := strconv.ParseInt(r.FormValue("product_id"), 10, 64)
	physicalQty, err := shared.ParseAmount(r.FormValue("physical_qty"))
	note := r.FormValue("note")
	if err != nil {
		err = errQuantity
	}
	unitCost, costErr := submittedCost(r)
	if err == nil {
		err = costErr
	}
	if err == nil {
		err = h.usable(r, productID)
	}
	if err == nil {
		err = h.service.AddStockTakeLine(r.Context(), AddStockTakeLineInput{
			CompanyID:   sessionCompany(r),
			StockTakeID: id,
			ProductID:   productID,
			PhysicalQty: physicalQty,
			UnitCost:    unitCost,
			Note:        note,
		})
	}
	if err != nil {
		h.logger.Error("add line failed", slog.Any("error", err))
		h.flash(r, "error", shared.UserSafeMessage(err))
	}

	http.Redirect(w, r, "/inventory/stock-takes/"+strconv.FormatInt(id, 10), http.StatusSeeOther)
}

func (h *Handler) handlePostStockTake(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	sess := shared.SessionFromContext(r.Context())

	if err := h.service.PostStockTake(r.Context(), sessionCompany(r), id, currentUserID(sess)); err != nil {
		h.logger.Error("post stock take failed", slog.Any("error", err))
		message, held := QualityHoldMessage(err)
		if !held {
			message = shared.UserSafeMessage(err)
		}
		h.flash(r, "error", message)
	} else {
		if sess != nil {
			sess.AddFlash(shared.FlashMessage{Kind: "success", Message: "Stock Take posted successfully"})
		}
	}

	http.Redirect(w, r, "/inventory/stock-takes/"+strconv.FormatInt(id, 10), http.StatusSeeOther)
}

func (h *Handler) handleDashboard(w http.ResponseWriter, r *http.Request) {
	alerts, err := h.service.GetReorderAlerts(r.Context(), sessionCompany(r))
	if err != nil {
		h.logger.Error("failed to get reorder alerts", slog.Any("error", err))
	}

	h.render(w, r, "pages/inventory/dashboard.html", map[string]any{
		"Lots":   h.lots != nil,
		"Alerts": alerts,
	}, http.StatusOK)
}

func (h *Handler) handleValuation(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	warehouseID, _ := strconv.ParseInt(q.Get("warehouse_id"), 10, 64)
	method := q.Get("method") // "AVG" or "FIFO"
	if method == "" {
		method = "AVG"
	}

	var entries []ValuationEntry
	var err error

	if method == "FIFO" {
		entries, err = h.service.GetFIFOValuation(r.Context(), sessionCompany(r), warehouseID)
	} else {
		entries, err = h.service.GetValuation(r.Context(), sessionCompany(r), warehouseID)
	}
	if err == nil && warehouseID == 0 {
		var onTheWay []ValuationEntry
		onTheWay, err = goodsInTransit(r.Context(), h.pool, sessionCompany(r))
		entries = append(entries, onTheWay...)
	}

	if err != nil {
		h.logger.Error("valuation failed", slog.Any("error", err), slog.String("method", method))
		http.Error(w, "Gagal memuat laporan valuasi", http.StatusInternalServerError)
		return
	}

	warehouses, _ := h.getWarehouses(r.Context(), sessionCompany(r))

	var totalValuation float64
	for _, e := range entries {
		totalValuation += e.TotalValue
	}

	var currency string
	if err := h.pool.QueryRow(r.Context(), `SELECT base_currency FROM companies WHERE id=$1`, sessionCompany(r)).Scan(&currency); err != nil {
		h.logger.Error("currency of the valuation", slog.Any("error", err))
	}
	h.render(w, r, "pages/inventory/valuation.html", map[string]any{
		"Currency":       currency,
		"Entries":        entries,
		"Warehouses":     warehouses,
		"WarehouseID":    warehouseID,
		"TotalValuation": totalValuation,
		"Method":         method,
	}, http.StatusOK)
}

func (h *Handler) render(w http.ResponseWriter, r *http.Request, template string, data map[string]any, status int) {
	sess := shared.SessionFromContext(r.Context())
	csrfToken, _ := h.csrf.EnsureToken(r.Context(), sess)
	var flash *shared.FlashMessage
	if sess != nil {
		flash = sess.PopFlash()
	}
	viewData := view.TemplateData{
		Title:       "Inventory",
		CSRFToken:   csrfToken,
		Flash:       flash,
		CurrentPath: r.URL.Path,
		Data:        data,
	}
	if err := h.templates.RenderStatus(w, template, viewData, status); err != nil {
		h.logger.Error("render template", slog.Any("error", err), slog.String("template", template))
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
	}
}

func (h *Handler) getWarehouses(ctx context.Context, companyID int64) ([]map[string]any, error) {
	rows, err := h.pool.Query(ctx, "SELECT w.id, w.name FROM warehouses w JOIN branches b ON b.id=w.branch_id WHERE b.company_id=$1 ORDER BY w.name", companyID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var res []map[string]any
	for rows.Next() {
		var id int64
		var name string
		if err := rows.Scan(&id, &name); err != nil {
			return nil, err
		}
		res = append(res, map[string]any{"ID": id, "Name": name})
	}
	return res, nil
}

func (h *Handler) getProducts(ctx context.Context, companyID int64) ([]map[string]any, error) {
	rows, err := h.pool.Query(ctx, "SELECT id, name, sku FROM products WHERE is_active = true AND (company_id=$1 OR company_id IS NULL) ORDER BY name", companyID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var res []map[string]any
	for rows.Next() {
		var id int64
		var name, sku string
		if err := rows.Scan(&id, &name, &sku); err != nil {
			return nil, err
		}
		res = append(res, map[string]any{"ID": id, "Name": name, "SKU": sku})
	}
	return res, nil
}
