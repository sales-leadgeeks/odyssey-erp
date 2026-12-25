package wms

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/inventory"
	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

// Handler serves the page of the warehouse and what it does. Scanners and other programs send the same
// as JSON.
type Handler struct {
	service   *Service
	repo      *SQLRepository
	rbac      rbac.Middleware
	pool      *pgxpool.Pool
	stock     *inventory.Service
	templates *view.Engine
	csrf      *shared.CSRFManager
	logger    *slog.Logger
}

// NewHandler connects the warehouse to the database.
func NewHandler(middleware rbac.Middleware, pool *pgxpool.Pool, stock *inventory.Service, templates *view.Engine, csrf *shared.CSRFManager, logger *slog.Logger) *Handler {
	repo := NewRepository(pool)
	return &Handler{service: NewService(repo), repo: repo, rbac: middleware, pool: pool, stock: stock, templates: templates, csrf: csrf, logger: logger}
}

// MountRoutes registers the routes below /wms.
func (h *Handler) MountRoutes(r chi.Router) {
	r.With(h.rbac.RequireAny(shared.PermWMSView, shared.PermWMSManage)).Get("/operations", h.operations)
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAny(shared.PermWMSManage), asForm)
		r.Post("/waves", h.act(http.StatusCreated, "wms.wave.create", "Gelombang dibuat / The wave was created", h.createWave))
		r.Post("/waves/{id}/release", h.act(http.StatusOK, "wms.wave.release", "Gelombang dilepas / The wave was released", h.moveWave(`UPDATE wms_pick_waves SET status='RELEASED',released_by=$3,released_at=NOW(),updated_at=NOW() WHERE company_id=$1 AND id=$2 AND status='DRAFT' RETURNING id,warehouse_id,number,status`)))
		// Goods without a delivery order leave the stock when they are shipped, so they have to be.
		r.Post("/waves/{id}/complete", h.act(http.StatusOK, "wms.wave.complete", "Gelombang selesai / The wave is complete", h.moveWave(`UPDATE wms_pick_waves SET status='COMPLETED',updated_at=NOW() WHERE company_id=$1 AND id=$2 AND $3::bigint>0 AND status='RELEASED'
			AND NOT EXISTS (SELECT 1 FROM wms_pick_tasks WHERE wave_id=$2 AND company_id=$1 AND status NOT IN ('SHIPPED','CANCELLED') AND (status<>'PACKED' OR delivery_order_id IS NULL)) RETURNING id,warehouse_id,number,status`)))
		r.Post("/waves/{id}/cancel", h.act(http.StatusOK, "wms.wave.cancel", "Gelombang dibatalkan / The wave was cancelled", h.moveWave(`WITH wave AS (UPDATE wms_pick_waves SET status='CANCELLED',updated_at=NOW() WHERE company_id=$1 AND id=$2 AND $3::bigint>0
				AND (status='DRAFT' OR status='RELEASED' AND NOT EXISTS (SELECT 1 FROM wms_pick_tasks WHERE wave_id=$2 AND company_id=$1 AND status NOT IN ('OPEN','CANCELLED'))) RETURNING id,warehouse_id,number,status),
			tasks AS (UPDATE wms_pick_tasks SET status='CANCELLED',updated_at=NOW() WHERE company_id=$1 AND wave_id IN (SELECT id FROM wave) AND status IN ('OPEN','PICKING','SHORT','PICKED')) SELECT id,warehouse_id,number,status FROM wave`)))
		r.Post("/bins", h.act(http.StatusCreated, "wms.bin.create", "Rak dibuat / The bin was created", h.createBin))
		r.Post("/barcodes", h.act(http.StatusNoContent, "wms.barcode.set", "Barcode disimpan / The barcode was saved", h.createBarcode))
		r.Post("/pick-tasks", h.act(http.StatusCreated, "wms.task.create", "Tugas ditambahkan / The tasks were added", h.createPickTask))
		// The scans themselves are the record of who picked what.
		r.Post("/pick-tasks/{id}/scan", h.act(http.StatusOK, "", "Tercatat / Counted", h.scan))
		r.Post("/pick-tasks/{id}/pack", h.act(http.StatusOK, "wms.task.pack", "Tersimpan / Saved", h.pack))
		r.Post("/pick-tasks/{id}/ship", h.act(http.StatusOK, "wms.task.ship", "Terkirim / Shipped", h.ship))

		r.Post("/putaway", h.act(http.StatusCreated, "wms.putaway.create", "Tugas penempatan dibuat / The put-away was created", h.createPutAwayTask))
		r.Post("/putaway/{id}/complete", h.act(http.StatusOK, "wms.putaway.complete", "Barang ditempatkan / The goods were put away", h.finish(false)))
		r.Post("/crossdocking", h.act(http.StatusCreated, "wms.crossdocking.create", "Rencana dibuat / The plan was created", h.createCrossDockingPlan))
		r.Post("/crossdocking/{id}/complete", h.act(http.StatusOK, "wms.crossdocking.complete", "Barang diteruskan / The goods were passed on", h.finish(true)))
		r.Post("/mhe", h.act(http.StatusCreated, "wms.equipment.create", "Alat ditambahkan / The machine was added", h.createMHEEquipment))
		r.Post("/mhe/{id}/status", h.act(http.StatusOK, "wms.equipment.status", "Status alat disimpan / The state of the machine was saved", h.setEquipment))
	})
}

// request is what somebody asks for in their company.
type request struct {
	*http.Request
	user, company, id int64
}

func number(raw string) int64 {
	n, _ := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	return n
}

// quantity is 0 for what is no number, which no use of it accepts.
func quantity(raw string) float64 {
	n, err := shared.ParseAmount(raw)
	if err != nil {
		return 0
	}
	return n
}

// jsonNames are the names of asForm.
var jsonNames = []string{"warehouse_id", "product_id", "bin_id", "wave_id", "delivery_order_id", "source_receipt_id", "target_order_id", "sku", "delivery",
	"number", "code", "name", "type", "status", "barcode", "idempotency_key", "capacity", "quantity", "requested_qty", "short", "renew", "put_back"}

// amounts are those of them that are not whole numbers.
var amounts = []string{"capacity", "quantity", "requested_qty"}

func sentAsForm(r *http.Request) bool {
	return strings.HasPrefix(r.Header.Get("Content-Type"), "application/x-www-form-urlencoded")
}

// asForm turns a JSON body into the fields of a form, so that there is one way to read them. Names may be
// written as warehouse_id or WarehouseID.
func asForm(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !sentAsForm(r) {
			if err := readJSON(r); err != nil {
				http.Error(w, "invalid JSON", http.StatusBadRequest)
				return
			}
		}
		for _, name := range jsonNames {
			// Left out, an id would mean something else than what was sent.
			if raw := strings.TrimSpace(r.PostFormValue(name)); strings.HasSuffix(name, "_id") && raw != "" && raw != "0" && number(raw) == 0 {
				http.Error(w, "invalid "+name, http.StatusBadRequest)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func readJSON(r *http.Request) error {
	body := map[string]any{}
	decoder := json.NewDecoder(r.Body)
	decoder.UseNumber()
	if err := decoder.Decode(&body); err != nil && !errors.Is(err, io.EOF) { // a step needs no body
		return err
	}
	plain := func(name string) string { return strings.ToLower(strings.ReplaceAll(name, "_", "")) }
	values := url.Values{}
	for name, value := range body {
		for _, known := range jsonNames {
			if value != nil && plain(name) == plain(known) {
				values.Set(known, written(known, value))
			}
		}
	}
	if key := r.Header.Get("Idempotency-Key"); values.Get("idempotency_key") == "" && key != "" {
		values.Set("idempotency_key", key)
	}
	r.PostForm, r.Form = values, values
	return nil
}

// written is a value of JSON as somebody would type it: for an amount 1e0 is 1, and 0.30000000000000004 is
// 0.3. An id stays as it was sent, and as the check of its company has read it.
func written(name string, value any) string {
	n, ok := value.(json.Number)
	if !ok || !slices.Contains(amounts, name) {
		return fmt.Sprint(value)
	}
	f, err := n.Float64()
	if err != nil {
		return n.String()
	}
	text := strings.TrimRight(strconv.FormatFloat(f, 'f', 10, 64), "0")
	return strings.TrimSuffix(text, ".")
}

// act does what somebody asks for. A form goes back to the page with a message; a program gets the result, or
// a status that says what was wrong.
func (h *Handler) act(status int, action, done string, do func(context.Context, request) (id int64, result any, err error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		user, company, ok := sessionIDs(r)
		if !ok {
			shared.WriteHTTPError(w, http.StatusForbidden, "")
			return
		}
		ctx, form := r.Context(), sentAsForm(r)
		q := request{Request: r, user: user, company: company, id: number(chi.URLParam(r, "id"))}
		id, result, err := do(ctx, q)
		if q.id != 0 {
			id = q.id
		}
		var duplicate *pgconn.PgError
		if errors.As(err, &duplicate) && duplicate.Code == "23505" {
			err = shared.NewValidationError("", "Sudah ada yang bernama demikian / There is one of that name already")
		}
		if err == nil && action != "" {
			if err := shared.RecordAudit(ctx, h.pool, shared.AuditLog{CompanyID: company, ActorID: user, Action: action, Entity: "wms_" + strings.Split(action, ".")[1], EntityID: strconv.FormatInt(id, 10), Meta: map[string]any{"fields": withoutToken(r.PostForm)}}); err != nil {
				h.logger.Error("audit "+action, slog.Any("error", err))
			}
		}
		if err != nil {
			h.logger.Warn("warehouse", slog.String("path", r.URL.Path), slog.Any("error", err))
		}
		if form {
			flash := shared.FlashMessage{Kind: "success", Message: done}
			if err != nil {
				flash = shared.FlashMessage{Kind: "error", Message: shared.UserMessage(err)}
				if errors.Is(err, ErrNotFound) && flash.Message == shared.UserMessage(errUnexplained) {
					flash.Message = "Tidak ditemukan di perusahaan ini / Not found in this company"
				}
				if hold, held := inventory.QualityHoldMessage(err); held {
					flash.Message = hold
				}
			}
			shared.SessionFromContext(ctx).AddFlash(flash)
			page := "/wms/operations"
			if from, err := url.Parse(r.Referer()); err == nil && number(from.Query().Get("warehouse")) > 0 {
				page += "?warehouse=" + strconv.FormatInt(number(from.Query().Get("warehouse")), 10) // as it was chosen
			}
			http.Redirect(w, r, page, http.StatusSeeOther)
			return
		}
		var held *inventory.QualityHoldError
		switch {
		case errors.As(err, &held):
			writeJSON(w, http.StatusConflict, map[string]any{"error": "quality hold", "hold_id": held.HoldID, "reason": held.Reason})
		case errors.Is(err, errWaveStep):
			shared.WriteHTTPError(w, http.StatusConflict, shared.UserMessage(err))
		case errors.Is(err, ErrNotFound):
			shared.WriteHTTPError(w, http.StatusNotFound, shared.UserMessage(err))
		case err != nil && shared.UserMessage(err) == shared.UserMessage(errUnexplained):
			shared.WriteHTTPError(w, http.StatusInternalServerError, "")
		case err != nil: // there are words for what was wrong with the request
			shared.WriteHTTPError(w, http.StatusBadRequest, shared.UserMessage(err))
		case status == http.StatusNoContent:
			w.WriteHeader(status)
		default:
			writeJSON(w, status, result)
		}
	}
}

// errUnexplained has no message for users.
var errUnexplained = errors.New("wms: unexplained")

func withoutToken(form url.Values) map[string]string {
	fields := map[string]string{}
	for name := range form {
		if name != shared.CSRFFormField && name != "idempotency_key" {
			fields[name] = form.Get(name)
		}
	}
	return fields
}

// errWaveStep refuses a step that a wave cannot take now.
var errWaveStep = shared.NewValidationError("", "Gelombang ini tidak dapat melakukan langkah itu sekarang. Untuk menyelesaikannya, semua tugas harus dikirim atau dibatalkan; tugas surat jalan cukup dikemas. / This wave cannot take that step now. To complete it, all tasks have to be shipped or cancelled; those of a delivery order may be packed.")

type waveResult struct {
	ID, WarehouseID int64
	Number, Status  string
}

func (h *Handler) createWave(ctx context.Context, q request) (int64, any, error) {
	var wave struct {
		waveResult
		CreatedBy int64
	}
	err := h.pool.QueryRow(ctx, `WITH n AS MATERIALIZED (SELECT nextval('wms_pick_waves_id_seq') AS id)
		INSERT INTO wms_pick_waves(id,company_id,warehouse_id,number,created_by) SELECT n.id,b.company_id,w.id,COALESCE(NULLIF(TRIM($3),''),'W-'||n.id),$4 FROM n, warehouses w JOIN branches b ON b.id=w.branch_id WHERE w.id=$2 AND b.company_id=$1
		RETURNING id,warehouse_id,number,status,created_by`, q.company, number(q.PostFormValue("warehouse_id")), q.PostFormValue("number"), q.user).Scan(&wave.ID, &wave.WarehouseID, &wave.Number, &wave.Status, &wave.CreatedBy)
	return wave.ID, wave, missing(err)
}

func (h *Handler) moveWave(query string) func(context.Context, request) (int64, any, error) {
	return func(ctx context.Context, q request) (int64, any, error) {
		var wave waveResult
		err := pgx.BeginFunc(ctx, h.pool, func(tx pgx.Tx) error {
			// Tasks that somebody is adding have to be there when the query looks.
			if _, err := tx.Exec(ctx, `SELECT 1 FROM wms_pick_waves WHERE id=$1 AND company_id=$2 FOR UPDATE`, q.id, q.company); err != nil {
				return err
			}
			return tx.QueryRow(ctx, query, q.company, q.id, q.user).Scan(&wave.ID, &wave.WarehouseID, &wave.Number, &wave.Status)
		})
		if errors.Is(err, pgx.ErrNoRows) {
			err = errWaveStep
		}
		return q.id, wave, err
	}
}

func (h *Handler) createBin(ctx context.Context, q request) (int64, any, error) {
	bin := Bin{CompanyID: q.company, CreatedBy: q.user, WarehouseID: number(q.PostFormValue("warehouse_id")), Code: strings.TrimSpace(q.PostFormValue("code")), Name: strings.TrimSpace(q.PostFormValue("name")), Active: true}
	if raw := q.PostFormValue("capacity"); raw != "" {
		capacity, err := shared.ParseAmount(raw)
		if err != nil || capacity < 0 {
			return 0, nil, ErrInvalidQuantity
		}
		bin.Capacity = &capacity
	}
	if bin.WarehouseID == 0 || bin.Code == "" || bin.Name == "" {
		return 0, nil, shared.NewValidationError("", "Isi gudang, kode, dan nama / Enter the warehouse, a code and a name")
	}
	bin, err := h.service.CreateBin(ctx, bin)
	return bin.ID, bin, err
}

// product returns the product of a request, which names it by id, SKU or barcode; 0 for none.
func (h *Handler) product(ctx context.Context, q request) (int64, error) {
	if id := number(q.PostFormValue("product_id")); id != 0 {
		return id, nil
	}
	sku := strings.TrimSpace(q.PostFormValue("sku"))
	if sku == "" {
		return 0, nil
	}
	target, err := h.repo.ResolveBarcode(ctx, q.company, sku)
	if errors.Is(err, ErrNotFound) || err == nil && target.ProductID == 0 {
		return 0, ErrBarcodeUnknown
	}
	return target.ProductID, err
}

func (h *Handler) createBarcode(ctx context.Context, q request) (int64, any, error) {
	product, err := h.product(ctx, q)
	if err != nil {
		return 0, nil, err
	}
	bin, barcode := number(q.PostFormValue("bin_id")), strings.TrimSpace(q.PostFormValue("barcode"))
	if barcode == "" || (product == 0) == (bin == 0) {
		return 0, nil, shared.NewValidationError("", "Isi barcode, dan produk atau raknya / Enter the barcode, and either its product or its bin")
	}
	return product + bin, nil, h.service.RegisterBarcode(ctx, q.company, barcode, product, bin)
}

func (h *Handler) createPickTask(ctx context.Context, q request) (int64, any, error) {
	product, err := h.product(ctx, q)
	if err != nil {
		return 0, nil, err
	}
	wave, delivery := number(q.PostFormValue("wave_id")), number(q.PostFormValue("delivery_order_id"))
	if typed := strings.TrimSpace(q.PostFormValue("delivery")); typed != "" && delivery == 0 {
		typed, _, _ = strings.Cut(typed, " · ") // the number, without the customer that the list shows
		err := h.pool.QueryRow(ctx, `SELECT id FROM delivery_orders WHERE company_id=$1 AND UPPER(doc_number)=UPPER($2)`, q.company, typed).Scan(&delivery)
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, nil, shared.NewValidationError("", "Surat jalan ini tidak ditemukan / This delivery order was not found")
		}
		if err != nil {
			return 0, nil, err
		}
	}
	if delivery != 0 && product == 0 {
		renew, _ := strconv.ParseBool(q.PostFormValue("renew"))
		back := strings.TrimSpace(q.PostFormValue("put_back"))
		added, err := h.repo.PickDelivery(ctx, q.company, wave, delivery, Again{Renew: renew || back != "", PutBack: back})
		return wave, map[string]int64{"tasks": added}, err
	}
	task, err := h.service.CreatePickTask(ctx, PickTask{CompanyID: q.company, WaveID: wave, ProductID: product, DeliveryOrderID: idOrNil(delivery), RequestedQty: rounded(quantity(q.PostFormValue("requested_qty")))})
	return task.ID, task, err
}

func idOrNil(id int64) *int64 {
	if id == 0 {
		return nil
	}
	return &id
}

func (h *Handler) scan(ctx context.Context, q request) (int64, any, error) {
	result, err := h.service.Scan(ctx, q.company, q.id, q.user, strings.TrimSpace(q.PostFormValue("barcode")), q.PostFormValue("idempotency_key"), quantity(q.PostFormValue("quantity")))
	return q.id, result, err
}

func (h *Handler) pack(ctx context.Context, q request) (int64, any, error) {
	var task PickTask
	var err error
	if short, _ := strconv.ParseBool(q.PostFormValue("short")); short {
		task, err = h.service.PackShort(ctx, q.company, q.id)
	} else {
		task, err = h.service.Transition(ctx, q.company, q.id, "PACKED")
	}
	return q.id, task, err
}

func (h *Handler) ship(ctx context.Context, q request) (int64, any, error) {
	task, err := h.shipTask(ctx, q.company, q.id, q.user)
	return q.id, task, err
}

// shipTask ships a packed task and takes its goods out of stock, both or
// neither. The goods of a delivery order leave stock when that is confirmed,
// so they are not shipped before.
func (h *Handler) shipTask(ctx context.Context, companyID, id, actorID int64) (PickTask, error) {
	var task PickTask
	var stock inventory.AdjustmentInput
	err := h.repo.WithTask(ctx, companyID, id, func(locked Repository, current PickTask) error {
		tx := locked.(*SQLRepository).db.(pgx.Tx)
		task = current
		if task.Status != "PACKED" {
			return fmt.Errorf("%w: %s to SHIPPED", ErrInvalidState, task.Status)
		}
		if task.DeliveryOrderID != nil {
			// Nobody changes or cancels it meanwhile.
			var status string
			var same bool
			if err := tx.QueryRow(ctx, `SELECT o.status::text,COALESCE((SELECT SUM(l.quantity_to_deliver) IN (t.requested_qty,t.picked_qty) FROM delivery_order_lines l WHERE l.delivery_order_id=o.id AND l.product_id=t.product_id),FALSE)
				FROM delivery_orders o JOIN wms_pick_tasks t ON t.delivery_order_id=o.id WHERE t.id=$2 AND t.company_id=$1 FOR SHARE OF o`, companyID, id).Scan(&status, &same); err != nil {
				return err
			}
			switch {
			case status == "CANCELLED":
				return ErrDeliveryCancelled
			case status == "DRAFT":
				return ErrDeliveryOpen
			case !same:
				return ErrDeliveryChanged
			}
		}
		var warehouse int64
		if err := tx.QueryRow(ctx, `UPDATE wms_pick_tasks t SET status='SHIPPED', updated_at=NOW() FROM wms_pick_waves w WHERE t.id=$2 AND t.company_id=$1 AND w.id=t.wave_id
			RETURNING COALESCE((SELECT b.warehouse_id FROM wms_bins b WHERE b.id=t.source_bin_id), w.warehouse_id)`, companyID, id).Scan(&warehouse); err != nil {
			return err
		}
		task.Status = "SHIPPED"
		if task.DeliveryOrderID != nil {
			return nil
		}
		if task.PickedQty <= 0 {
			return nil
		}
		stock = inventory.AdjustmentInput{Code: fmt.Sprintf("WMS-SHIP-%d", id), WarehouseID: warehouse, ProductID: task.ProductID, Qty: -task.PickedQty, Note: "WMS shipment", ActorID: actorID, RefModule: "WMS"}
		_, err := h.stock.PostAdjustmentTx(ctx, tx, stock)
		return err
	})
	if err != nil {
		return PickTask{}, err
	}
	if stock.Code != "" {
		h.stock.RecordAdjustmentAudit(ctx, stock)
	}
	return task, nil
}

func (h *Handler) createPutAwayTask(ctx context.Context, q request) (int64, any, error) {
	product, err := h.product(ctx, q)
	if err != nil {
		return 0, nil, err
	}
	task, err := h.service.CreatePutAwayTask(ctx, PutAwayTask{CompanyID: q.company, ProductID: product, BinID: number(q.PostFormValue("bin_id")), Quantity: quantity(q.PostFormValue("quantity"))})
	return task.ID, task, err
}

func (h *Handler) createCrossDockingPlan(ctx context.Context, q request) (int64, any, error) {
	product, err := h.product(ctx, q)
	if err != nil {
		return 0, nil, err
	}
	plan, err := h.service.CreateCrossDockingPlan(ctx, CrossDockingPlan{CompanyID: q.company, ProductID: product, SourceReceiptID: number(q.PostFormValue("source_receipt_id")), TargetOrderID: number(q.PostFormValue("target_order_id")), Quantity: quantity(q.PostFormValue("quantity"))})
	return plan.ID, plan, err
}

func (h *Handler) finish(crossDocking bool) func(context.Context, request) (int64, any, error) {
	return func(ctx context.Context, q request) (int64, any, error) {
		return q.id, map[string]int64{"id": q.id}, h.repo.Finish(ctx, q.company, q.id, q.user, crossDocking)
	}
}

func (h *Handler) createMHEEquipment(ctx context.Context, q request) (int64, any, error) {
	machine := MHEEquipment{CompanyID: q.company, Name: strings.TrimSpace(q.PostFormValue("name")), Type: strings.TrimSpace(q.PostFormValue("type"))}
	if machine.Name == "" || machine.Type == "" {
		return 0, nil, shared.NewValidationError("", "Isi nama dan jenis alat / Enter the name and the kind of the machine")
	}
	machine, err := h.service.CreateMHEEquipment(ctx, machine)
	return machine.ID, machine, err
}

func (h *Handler) setEquipment(ctx context.Context, q request) (int64, any, error) {
	status := q.PostFormValue("status")
	if status != "ACTIVE" && status != "MAINTENANCE" && status != "OFFLINE" {
		return 0, nil, ErrInvalidState
	}
	return q.id, map[string]string{"status": status}, h.repo.SetEquipment(ctx, q.company, q.id, status)
}

func sessionIDs(r *http.Request) (user, company int64, ok bool) {
	sess := shared.SessionFromContext(r.Context())
	if sess == nil {
		return 0, 0, false
	}
	user, company = number(sess.User()), number(sess.Get("company_id"))
	return user, company, user > 0 && company > 0
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}
