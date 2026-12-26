package distribution

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/inventory"
	"github.com/odyssey-erp/odyssey-erp/internal/masterdata/choices"
	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

// TransferHandler serves the pages of transfer orders.
type TransferHandler struct {
	logger    *slog.Logger
	service   *Transfers
	lots      *inventory.Repository
	rbac      rbac.Middleware
	templates *view.Engine
	csrf      *shared.CSRFManager
}

// NewTransferHandler builds the handler.
func NewTransferHandler(logger *slog.Logger, service *Transfers, middleware rbac.Middleware, templates *view.Engine, csrf *shared.CSRFManager) *TransferHandler {
	return &TransferHandler{logger: logger, service: service, lots: inventory.NewRepository(service.pool), rbac: middleware, templates: templates, csrf: csrf}
}

// MountRoutes registers the routes below /distribution/transfers.
func (h *TransferHandler) MountRoutes(r chi.Router) {
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAny(shared.TransferReaders()...))
		r.Get("/", h.list)
		r.Get("/{id}", h.show)
	})
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAny(shared.PermDistributionTransfersCreate))
		r.Get("/new", h.draft)
		r.Post("/", h.create)
		r.Get("/{id}/edit", h.draft)
		r.Post("/{id}/edit", h.edit)
	})
	step := func(path, done string, do func(r *http.Request, by Actor, id int64, seen string) error, permissions ...string) {
		r.With(h.rbac.RequireAny(permissions...)).Post("/{id}/"+path, func(w http.ResponseWriter, r *http.Request) {
			id := pathNumber(r)
			h.outcome(w, r, transferPath(id), done, do(r, actorOf(r), id, r.PostFormValue("version")))
		})
	}
	step("approve", "Transfer disetujui / The transfer is approved", h.approve, shared.PermDistributionTransfersApprove)
	step("cancel", "Transfer dibatalkan / The transfer is cancelled", h.cancel, shared.PermDistributionTransfersCreate, shared.PermDistributionTransfersApprove)
	step("dispatch", "Barang dalam perjalanan / The goods are on their way", h.dispatch, shared.PermDistributionTransfersDispatch)
	step("receive", "Barang diterima / The goods have arrived", h.receive, shared.PermDistributionTransfersReceive)
	step("back", "Barang ada lagi di gudang asal / The goods are in the warehouse again that they left", h.back, shared.PermDistributionTransfersReceive)
	step("close", "Transfer ditutup; yang tidak tiba menjadi kerugian / The transfer is closed; what did not arrive is a loss", h.close, shared.PermDistributionTransfersClose)
}

func transferPath(id int64) string { return "/distribution/transfers/" + strconv.FormatInt(id, 10) }

func actorOf(r *http.Request) Actor {
	identity, _ := shared.IdentityFromContext(r.Context())
	return Actor{UserID: identity.UserID, CompanyID: identity.CompanyID}
}

func pathNumber(r *http.Request) int64 { return shared.FormID(chi.URLParam(r, "id")) }

func (h *TransferHandler) may(r *http.Request) map[string]bool {
	granted, err := h.rbac.Granted(r)
	if err != nil {
		h.logger.ErrorContext(r.Context(), "transfer permissions", slog.Any("error", err))
	}
	can := map[string]bool{}
	for name, permission := range map[string]string{"Create": shared.PermDistributionTransfersCreate, "Approve": shared.PermDistributionTransfersApprove, "Dispatch": shared.PermDistributionTransfersDispatch,
		"Receive": shared.PermDistributionTransfersReceive, "Close": shared.PermDistributionTransfersClose, "Name": shared.PermInventoryEdit, "Costs": shared.PermInventoryView, "Ledger": shared.PermFinanceGLView} {
		can[name] = slices.Contains(granted, permission)
	}
	can["Trip"] = slices.ContainsFunc(shared.TripReaders(), func(p string) bool { return slices.Contains(granted, p) })
	return can
}

func (h *TransferHandler) render(w http.ResponseWriter, r *http.Request, status int, page, title string, data map[string]any) {
	sess := shared.SessionFromContext(r.Context())
	token, _ := h.csrf.EnsureToken(r.Context(), sess)
	var flash *shared.FlashMessage
	if sess != nil {
		flash = sess.PopFlash()
	}
	if status != http.StatusOK {
		w.WriteHeader(status)
	}
	if err := h.templates.Render(w, page, view.TemplateData{Title: title, CSRFToken: token, Flash: flash, CurrentPath: r.URL.Path, Data: data}); err != nil {
		h.logger.ErrorContext(r.Context(), "render a transfer", slog.Any("error", err))
	}
}

func (h *TransferHandler) fail(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, ErrTransferNotFound) {
		shared.WriteHTTPError(w, http.StatusNotFound, "")
		return
	}
	h.logger.ErrorContext(r.Context(), "transfers", slog.String("path", r.URL.Path), slog.Any("error", err))
	shared.WriteHTTPError(w, http.StatusInternalServerError, "")
}

// refusal is what somebody reads about an error.
func refusal(err error) string {
	if held, ok := inventory.QualityHoldMessage(err); ok {
		return held
	}
	return shared.UserMessage(err)
}

func (h *TransferHandler) outcome(w http.ResponseWriter, r *http.Request, path, done string, err error) {
	if errors.Is(err, ErrTransferNotFound) {
		shared.WriteHTTPError(w, http.StatusNotFound, "")
		return
	}
	message := shared.FlashMessage{Kind: "success", Message: done}
	if err != nil {
		h.logger.WarnContext(r.Context(), "transfer refused", slog.String("path", r.URL.Path), slog.Any("error", err))
		message = shared.FlashMessage{Kind: "danger", Message: refusal(err)}
	}
	if sess := shared.SessionFromContext(r.Context()); sess != nil {
		sess.AddFlash(message)
	}
	http.Redirect(w, r, path, http.StatusSeeOther)
}

func (h *TransferHandler) list(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	status := query.Get("status")
	if !slices.Contains([]string{TransferDraft, TransferApproved, TransferInTransit, TransferReceived, TransferCancelled, LateTransfers}, status) {
		status = ""
	}
	page, _ := strconv.Atoi(query.Get("page"))
	page = min(max(page, 1), 100000)
	transfers, more, err := h.service.List(r.Context(), actorOf(r).CompanyID, status, query.Get("q"), page)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	data := map[string]any{"Transfers": transfers, "Status": status, "Search": query.Get("q"), "Can": h.may(r)}
	if page > 1 {
		data["Before"] = page - 1
	}
	if more {
		data["After"] = page + 1
	}
	h.render(w, r, http.StatusOK, "pages/distribution/transfers.html", "Transfer antar gudang / Transfers between warehouses", data)
}

// unsortedPieces are serial numbers of a transfer of which some arrived.
type unsortedPieces struct {
	ProductID       int64
	Product, Pieces string
}

func (h *TransferHandler) show(w http.ResponseWriter, r *http.Request) {
	ctx, by := r.Context(), actorOf(r)
	t, err := h.service.Get(ctx, by.CompanyID, pathNumber(r))
	if err != nil {
		h.fail(w, r, err)
		return
	}
	can := h.may(r)
	data := map[string]any{"T": t, "Can": can, "Mine": t.CreatedBy == by.UserID, "Today": shared.BusinessToday()}
	movements, err := h.service.Movements(ctx, by.CompanyID, t)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	data["Movements"] = movements
	if data["History"], err = h.service.History(ctx, by.CompanyID, t.ID); err != nil {
		h.fail(w, r, err)
		return
	}
	if can["Ledger"] {
		if data["Entries"], err = h.service.Entries(ctx, by.CompanyID, t); err != nil {
			h.fail(w, r, err)
			return
		}
	}
	value := fx.Decimal{}
	lines := make([]inventory.TakenLine, len(t.Lines))
	for i, line := range t.Lines {
		value = value.Add(decimal(line.ValueOnTheWay))
		lines[i] = inventory.TakenLine{Code: leftCode(line.ID), Product: line.Product, ProductID: line.ProductID, Qty: decimal(line.Asked).Float64()}
	}
	data["Value"] = value.String()
	proposesFrom, unsorted := int64(0), []unsortedPieces(nil)
	if t.Is(TransferApproved) {
		proposesFrom = t.FromID // nothing has left: which lots to take
	}
	if t.Is(TransferApproved) || len(movements) > 0 {
		taken, err := h.lots.Taken(ctx, by.CompanyID, proposesFrom, lines)
		if err != nil {
			h.fail(w, r, err)
			return
		}
		taken.Back, taken.Names = transferPath(t.ID), can["Name"]
		data["Taken"] = taken
		// Of the pieces that were named some have arrived, and some are lost or came back, and only people know which.
		for i, line := range t.Lines {
			places := slices.DeleteFunc([]string{line.Received, line.Lost, line.Back}, func(quantity string) bool { return decimal(quantity).IsZero() })
			if !t.Is(TransferReceived) || len(places) < 2 {
				continue
			}
			for _, row := range taken.Rows {
				if row.Code == lines[i].Code && row.Serial && decimal(line.Lost).Cmp(fx.MustDecimal(strconv.Itoa(len(row.Pieces)))) < 0 {
					unsorted = append(unsorted, unsortedPieces{line.ProductID, line.Product, strings.Join(row.Pieces, ", ")})
				}
			}
		}
		data["Unsorted"] = unsorted
	}
	if t.Is(TransferApproved) && can["Dispatch"] {
		if data["Carriers"], data["Vehicles"], data["Drivers"], err = h.service.transports(ctx, by.CompanyID); err != nil {
			h.fail(w, r, err)
			return
		}
	}
	h.render(w, r, http.StatusOK, "pages/distribution/transfer.html", t.Number, data)
}

// draft is the form for a new transfer, or for one that is still a draft.
func (h *TransferHandler) draft(w http.ResponseWriter, r *http.Request) {
	id := pathNumber(r)
	if id == 0 {
		h.form(w, r, nil, map[string]string{}, nil, nil)
		return
	}
	by := actorOf(r)
	t, err := h.service.Get(r.Context(), by.CompanyID, id)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	if !t.Is(TransferDraft) || t.CreatedBy != by.UserID {
		err := ErrTransferMovedOn
		if t.CreatedBy != by.UserID {
			err = ErrNotYourTransfer
		}
		h.outcome(w, r, transferPath(id), "", err)
		return
	}
	day := func(t *time.Time) string {
		if t == nil {
			return ""
		}
		return t.Format(time.DateOnly)
	}
	lines := make([]choices.Line, len(t.Lines))
	for i, line := range t.Lines {
		lines[i] = choices.Line{Product: choices.Product{SKU: line.SKU, Name: line.Product}.Label(), Quantity: line.Asked, Lot: line.Lot}
	}
	h.form(w, r, &t, map[string]string{"from_warehouse_id": strconv.FormatInt(t.FromID, 10), "to_warehouse_id": strconv.FormatInt(t.ToID, 10), "planned_dispatch_date": day(t.Leaves), "planned_arrival_date": day(t.Arrives), "notes": t.Notes}, lines, nil)
}

func (h *TransferHandler) form(w http.ResponseWriter, r *http.Request, t *Transfer, values map[string]string, lines []choices.Line, problem error) {
	company, offers := actorOf(r).CompanyID, choices.NewService(h.service.pool)
	products, err := offers.Products(r.Context(), company)
	warehouses, err2 := offers.Warehouses(r.Context(), company)
	if err := errors.Join(err, err2); err != nil {
		h.fail(w, r, err)
		return
	}
	if len(lines) == 0 {
		lines = []choices.Line{{}}
	}
	status, title := http.StatusOK, "Transfer baru / New transfer"
	data := map[string]any{"T": t, "Form": values, "Lines": lines, "Blank": choices.Line{}, "Products": products, "Warehouses": warehouses}
	if t != nil {
		title = t.Number
	}
	if problem != nil {
		h.logger.WarnContext(r.Context(), "transfer form", slog.Any("error", problem))
		status, data["Problem"] = http.StatusBadRequest, refusal(problem)
	}
	h.render(w, r, status, "pages/distribution/transfer_form.html", title, data)
}

// read understands the form of a draft. before are the products that it had, which may be inactive by now.
func (h *TransferHandler) read(r *http.Request, lines []choices.Line, before []TransferLine) (in TransferDraftInput, err error) {
	in = TransferDraftInput{FromID: shared.FormID(r.PostFormValue("from_warehouse_id")), ToID: shared.FormID(r.PostFormValue("to_warehouse_id")), Notes: strings.TrimSpace(r.PostFormValue("notes"))}
	if in.Leaves, err = optionalDay(r.PostFormValue("planned_dispatch_date")); err != nil {
		return in, err
	}
	if in.Arrives, err = optionalDay(r.PostFormValue("planned_arrival_date")); err != nil {
		return in, err
	}
	names := make([]string, len(lines))
	for i, line := range lines {
		names[i] = line.Product
	}
	found, err := choices.NewService(h.service.pool).Find(r.Context(), actorOf(r).CompanyID, names)
	if err != nil {
		return in, err
	}
	for i, line := range lines {
		product, ok := found[line.Product]
		if !ok {
			return in, choices.Problem(i, fmt.Sprintf("produk %q tidak ditemukan", line.Product), fmt.Sprintf("there is no product %q", line.Product))
		}
		if product.Inactive && !slices.ContainsFunc(before, func(l TransferLine) bool { return l.ProductID == product.ID }) {
			return in, choices.Problem(i, fmt.Sprintf("produk %q tidak aktif lagi", product.SKU), fmt.Sprintf("the product %q is not active any more", product.SKU))
		}
		quantity, err := quantityOf(line.Quantity)
		if err != nil || quantity.IsZero() {
			return in, choices.Problem(i, "isi jumlah di atas nol", "enter a quantity above zero")
		}
		in.Lines = append(in.Lines, TransferDraftLine{ProductID: product.ID, Quantity: quantity, Lot: line.Lot})
	}
	return in, nil
}

func (h *TransferHandler) create(w http.ResponseWriter, r *http.Request) { h.save(w, r, nil) }

func (h *TransferHandler) edit(w http.ResponseWriter, r *http.Request) {
	t, err := h.service.Get(r.Context(), actorOf(r).CompanyID, pathNumber(r))
	if err != nil {
		h.fail(w, r, err)
		return
	}
	h.save(w, r, &t)
}

func (h *TransferHandler) save(w http.ResponseWriter, r *http.Request, t *Transfer) {
	_ = r.PostFormValue("") // parses the form
	lines, id, done := choices.Lines(r.PostForm, ""), int64(0), "Transfer dibuat; orang lain menyetujuinya / The transfer was made; somebody else approves it"
	var before []TransferLine
	if t != nil {
		before, id, done = t.Lines, t.ID, "Transfer disimpan / The transfer was saved"
	}
	in, err := h.read(r, lines, before)
	if err == nil && t == nil {
		id, err = h.service.Create(shared.OnceOnly(r, "transfer order"), actorOf(r), in)
	} else if err == nil {
		err = h.service.Edit(r.Context(), actorOf(r), id, in)
	}
	switch {
	case errors.Is(err, shared.ErrSentTwice):
		h.outcome(w, r, "/distribution/transfers", "", err)
	case errors.Is(err, ErrNotYourTransfer), errors.Is(err, ErrTransferMovedOn), errors.Is(err, ErrTransferNotFound):
		h.outcome(w, r, transferPath(id), "", err)
	case err != nil:
		values := map[string]string{}
		for name := range r.PostForm {
			values[name] = strings.TrimSpace(r.PostFormValue(name))
		}
		h.form(w, r, t, values, lines, err)
	default:
		h.outcome(w, r, transferPath(id), done, nil)
	}
}

func (h *TransferHandler) approve(r *http.Request, by Actor, id int64, seen string) error {
	return h.service.Approve(r.Context(), by, id, seen)
}

func (h *TransferHandler) cancel(r *http.Request, by Actor, id int64, seen string) error {
	return h.service.Cancel(r.Context(), by, id, seen, r.PostFormValue("reason"))
}

func (h *TransferHandler) dispatch(r *http.Request, by Actor, id int64, seen string) error {
	arrives, err := optionalDay(r.PostFormValue("planned_arrival_date"))
	if err != nil {
		return err
	}
	parts, err := partsOf(r)
	if err != nil {
		return err
	}
	return h.service.Dispatch(shared.OnceOnly(r, "transfer dispatch"), by, id, seen, Departure{Arrives: arrives, Parts: parts,
		Transport: Transport{VehicleID: chosen(r, "vehicle_id"), DriverID: chosen(r, "driver_id"), CarrierID: chosen(r, "carrier_id")}})
}

func (h *TransferHandler) receive(r *http.Request, by Actor, id int64, seen string) error {
	arrived, err := quantitiesOf(r)
	if err != nil {
		return err
	}
	return h.service.Receive(shared.OnceOnly(r, "transfer receipt"), by, id, seen, arrived)
}

func (h *TransferHandler) back(r *http.Request, by Actor, id int64, seen string) error {
	back, err := quantitiesOf(r)
	if err != nil {
		return err
	}
	return h.service.ComeBack(shared.OnceOnly(r, "transfer receipt"), by, id, seen, r.PostFormValue("reason"), back)
}

// quantitiesOf is partsOf without the lots.
func quantitiesOf(r *http.Request) (map[int64]fx.Decimal, error) {
	parts, err := partsOf(r)
	quantities := make(map[int64]fx.Decimal, len(parts))
	for line, part := range parts {
		quantities[line] = part.Quantity
	}
	return quantities, err
}

func (h *TransferHandler) close(r *http.Request, by Actor, id int64, seen string) error {
	return h.service.Close(r.Context(), by, id, seen, r.PostFormValue("reason"))
}

func chosen(r *http.Request, name string) *int64 {
	if id := shared.FormID(r.PostFormValue(name)); id > 0 {
		return &id
	}
	return nil
}

func optionalDay(text string) (*time.Time, error) {
	if strings.TrimSpace(text) == "" {
		return nil, nil
	}
	day, err := shared.DayOr(text, time.Time{})
	return &day, err
}

// quantityOf reads a quantity with up to four decimals; empty is none.
func quantityOf(text string) (fx.Decimal, error) {
	if strings.TrimSpace(text) == "" {
		return fx.Decimal{}, nil
	}
	text, err := shared.ParseAmountText(text)
	if err != nil {
		return fx.Decimal{}, err
	}
	quantity, err := fx.ParseDecimal(text)
	if err != nil {
		return fx.Decimal{}, err
	}
	quantity = quantity.Round(4)
	if quantity.Cmp(fx.Decimal{}) < 0 || quantity.Cmp(fx.MustDecimal("9999999999")) > 0 {
		return fx.Decimal{}, shared.ErrInvalidAmount
	}
	return quantity, nil
}

// partsOf reads how much of each line leaves or arrives.
func partsOf(r *http.Request) (map[int64]Part, error) {
	_ = r.PostFormValue("") // parses the form
	at := func(name string, i int) string {
		if values := r.PostForm[name]; i < len(values) {
			return strings.TrimSpace(values[i])
		}
		return ""
	}
	parts := map[int64]Part{}
	for i, text := range r.PostForm["transfer_line_id"] {
		line := shared.FormID(text)
		quantity, err := quantityOf(at("quantity", i))
		if err != nil {
			return nil, choices.Problem(i, "jumlah tidak dapat dibaca", "the quantity cannot be read")
		}
		if _, twice := parts[line]; line <= 0 || twice {
			return nil, shared.ErrInvalidInput
		}
		parts[line] = Part{Quantity: quantity, Lot: at("lot_number", i)}
	}
	return parts, nil
}
