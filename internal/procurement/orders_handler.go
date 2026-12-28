package procurement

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
	"github.com/odyssey-erp/odyssey-erp/internal/masterdata/choices"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
	"github.com/odyssey-erp/odyssey-erp/internal/units"
)

// asProduct is the tax of a line that has that of its product.
const asProduct = "product"

func (h *Handler) orderPage(id int64) string {
	if h.details {
		return "/procurement/pos/" + strconv.FormatInt(id, 10)
	}
	return "/procurement/pos"
}

// message is what a user reads about an error.
func message(err error) string {
	var invalid *shared.ValidationError
	if errors.As(err, &invalid) {
		return invalid.Error()
	}
	return shared.UserSafeMessage(err)
}

func (h *Handler) may(r *http.Request, permission string) bool {
	granted, err := h.rbac.Granted(r)
	if err != nil {
		h.logger.Error("procurement permissions", slog.Any("error", err))
	}
	return slices.Contains(granted, permission)
}

// form is what a form shows: first what is proposed, and after a mistake what was typed.
type form struct {
	template string
	values   map[string]string
	lines    []choices.Line
	extra    map[string]any
}

func typed(r *http.Request, template string, lines []choices.Line, extra map[string]any) form {
	values := map[string]string{}
	for name := range r.PostForm {
		values[name] = strings.TrimSpace(r.PostFormValue(name))
	}
	return form{template: template, values: values, lines: lines, extra: extra}
}

func (h *Handler) showForm(w http.ResponseWriter, r *http.Request, companyID int64, f form, problem error) {
	status := http.StatusOK
	blank := choices.Line{TaxID: asProduct}
	data := map[string]any{"Form": f.values, "Lines": f.lines, "Blank": blank, "Edits": h.may(r, "procurement.edit")}
	if len(f.lines) == 0 {
		data["Lines"] = []choices.Line{blank}
	}
	for name, value := range f.extra {
		data[name] = value
	}
	if problem != nil {
		h.logger.Warn("procurement form", slog.String("template", f.template), slog.Any("error", problem))
		status, data["Problem"] = http.StatusBadRequest, message(problem)
	}
	if h.choices != nil {
		ctx := r.Context()
		products, err := h.choices.Products(ctx, companyID)
		suppliers, err2 := h.choices.Suppliers(ctx, companyID)
		warehouses, err3 := h.choices.Warehouses(ctx, companyID)
		taxes, err4 := h.choices.Taxes(ctx)
		if err := errors.Join(err, err2, err3, err4); err != nil {
			h.logger.Error("choices of a procurement form", slog.Any("error", err))
		}
		if _, given := data["Products"]; !given {
			data["Products"] = products
		}
		data["Suppliers"], data["Warehouses"], data["Taxes"] = suppliers, warehouses, taxes
	}
	products, _ := data["Products"].([]choices.Product)
	used := make([]string, len(f.lines))
	for i, line := range f.lines {
		used[i] = line.Unit
	}
	data["Units"] = choices.UnitNames(products, choices.Buying, used...)
	h.render(w, r, f.template, data, status)
}

// valued is a line of a form that has been understood.
type valued struct {
	choices.Product
	Quantity, Price float64 // in the base unit
	Written         units.Written
	TaxID           int64
	Line            choices.Line
	Index           int // of the line in the form
}

// already is what a document has before it is changed: that stays, even if it could not be chosen any more.
type already struct{ products, units []int64 }

// tooLarge is more than the columns hold.
const tooLarge = 1e10

// understand looks the products of lines up and reads their numbers. Lines without a quantity
// are left out if the form proposes them. Products that are not active any more are refused,
// except those that were in the document before.
func (h *Handler) understand(r *http.Request, companyID int64, lines []choices.Line, proposed bool, before already) ([]valued, error) {
	names := make([]string, len(lines))
	for i, line := range lines {
		names[i] = line.Product
	}
	found, err := h.choices.Find(r.Context(), companyID, names)
	if err != nil {
		return nil, err
	}
	taxes, err := h.choices.Taxes(r.Context())
	if err != nil {
		return nil, err
	}
	problem := choices.InLine
	var values []valued
	for i, line := range lines {
		value := valued{Line: line, Index: i}
		if value.Quantity, err = shared.ParseOptionalAmount(line.Quantity); err != nil {
			return nil, problem(i, err)
		}
		if value.Quantity == 0 && proposed {
			continue
		}
		product, ok := found[line.Product]
		if !ok {
			return nil, choices.Problem(i, fmt.Sprintf("produk %q tidak ditemukan", line.Product), fmt.Sprintf("there is no product %q", line.Product))
		}
		if product.Inactive && !proposed && !slices.Contains(before.products, product.ID) {
			return nil, choices.Problem(i, fmt.Sprintf("produk %q tidak aktif lagi", product.SKU), fmt.Sprintf("the product %q is not active any more", product.SKU))
		}
		value.Product = product
		if value.Quantity <= 0 {
			return nil, choices.Problem(i, "isi jumlah di atas nol", "enter a quantity above zero")
		}
		if value.Price, err = shared.ParseOptionalMoney(line.Price); err != nil {
			return nil, problem(i, err)
		}
		if value.Price < 0 {
			return nil, choices.Problem(i, "harga tidak boleh negatif", "a price cannot be negative")
		}
		if value.Price >= tooLarge || value.Quantity >= tooLarge {
			return nil, choices.Problem(i, "jumlah atau harga terlalu besar", "the quantity or the price is too large")
		}
		unit, err := product.UnitNamed(line.Unit, choices.Buying, before.units...)
		if err != nil {
			return nil, problem(i, err)
		}
		if !unit.Base() {
			value.Price = fx.Exact(value.Price).Round(4).Float64()
		} else if len(product.Units) == 0 { // as it was before there were units
			if value.Quantity = fx.Exact(value.Quantity).Round(4).Float64(); value.Quantity == 0 {
				return nil, choices.Problem(i, "isi jumlah di atas nol", "enter a quantity above zero")
			}
		}
		if value.Quantity, value.Price, value.Written, err = unit.Write(value.Quantity, value.Price, product.Unit, 4); err != nil {
			return nil, problem(i, err)
		}
		if value.TaxID = product.TaxID; line.TaxID != asProduct && line.TaxID != "" {
			value.TaxID, err = strconv.ParseInt(line.TaxID, 10, 64)
			if err != nil || value.TaxID != 0 && !slices.ContainsFunc(taxes, func(tax choices.Tax) bool { return tax.ID == value.TaxID }) {
				return nil, choices.Problem(i, "pajak tidak dikenal", "unknown tax")
			}
		}
		values = append(values, value)
	}
	if len(values) == 0 {
		return nil, shared.NewValidationError("", "Isi paling sedikit satu baris / Fill in at least one line")
	}
	return values, nil
}

func number(text string) int64 {
	id, _ := strconv.ParseInt(text, 10, 64)
	return id
}

// day reads an optional date of a form.
func day(text string) (time.Time, error) {
	if strings.TrimSpace(text) == "" {
		return time.Time{}, nil
	}
	return shared.DayOr(text, time.Time{})
}

// ---- requests

const requestsPerPage = 50

func (h *Handler) showRequests(w http.ResponseWriter, r *http.Request) {
	companyID, ok := requireCompany(w, r)
	if !ok {
		return
	}
	f := form{values: map[string]string{}}
	if id := r.URL.Query().Get("product_id"); id != "" && h.choices != nil {
		if found, err := h.choices.Find(r.Context(), companyID, []string{"#" + id}); err == nil && len(found) == 1 {
			f.lines = []choices.Line{{Product: found["#"+id].Label(), Quantity: r.URL.Query().Get("qty")}}
		}
	}
	h.requestsPage(w, r, companyID, f, nil)
}

func (h *Handler) requestsPage(w http.ResponseWriter, r *http.Request, companyID int64, f form, problem error) {
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	page = min(max(page, 1), 1_000_000)
	status := r.URL.Query().Get("status")
	var requests []RequestListItem
	if h.documentsOf != nil {
		var err error
		if requests, err = h.documentsOf.ListRequests(r.Context(), companyID, status, requestsPerPage+1, (page-1)*requestsPerPage); err != nil {
			h.logger.Error("list purchase requests", slog.Any("error", err))
			shared.WriteHTTPError(w, http.StatusInternalServerError, "")
			return
		}
	}
	f.template = "pages/procurement/requests.html"
	f.extra = map[string]any{"Asks": h.suppliers != nil && h.may(r, shared.PermProcurementRFQManage), "Requests": requests[:min(len(requests), requestsPerPage)], "Status": status, "Previous": page - 1, "Next": 0}
	if len(requests) > requestsPerPage {
		f.extra["Next"] = page + 1
	}
	h.showForm(w, r, companyID, f, problem)
}

func (h *Handler) createRequest(w http.ResponseWriter, r *http.Request) {
	companyID, ok := requireCompany(w, r)
	if !ok {
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
		return
	}
	lines := choices.Lines(r.PostForm, "price")
	pr, err := func() (PurchaseRequest, error) {
		values, err := h.understand(r, companyID, lines, false, already{})
		if err != nil {
			return PurchaseRequest{}, err
		}
		input := CreatePRInput{CompanyID: companyID, Number: strings.TrimSpace(r.PostFormValue("number")), SupplierID: number(r.PostFormValue("supplier_id")), RequestBy: currentUser(r), Note: strings.TrimSpace(r.PostFormValue("note"))}
		for _, value := range values {
			input.Lines = append(input.Lines, PRLineInput{ProductID: value.ID, Qty: value.Quantity, Note: value.Line.Note, Written: value.Written})
		}
		return h.service.CreatePurchaseRequest(r.Context(), input)
	}()
	if err != nil {
		if !writeCompanyScopeError(w, r, err) {
			h.requestsPage(w, r, companyID, typed(r, "", lines, nil), err)
		}
		return
	}
	h.redirectWithFlash(w, r, "/procurement/prs", "success", "Permintaan "+pr.Number+" dibuat / Request "+pr.Number+" was made")
}

func (h *Handler) submitRequest(w http.ResponseWriter, r *http.Request) {
	companyID, ok := requireCompany(w, r)
	if !ok {
		return
	}
	if err := h.service.SubmitPurchaseRequest(r.Context(), companyID, number(chi.URLParam(r, "id")), currentUser(r)); err != nil {
		if writeCompanyScopeError(w, r, err) {
			return
		}
		h.logger.Warn("submit PR", slog.Any("error", err))
		h.redirectWithFlash(w, r, "/procurement/prs", "error", message(err))
		return
	}
	h.redirectWithFlash(w, r, "/procurement/prs", "success", "Permintaan diajukan; pesanan dapat dibuat / The request was submitted; an order can be made")
}

// ---- orders

// newOrder proposes the lines of a request at the prices the supplier took the last time.
func (h *Handler) newOrder(w http.ResponseWriter, r *http.Request) {
	companyID, ok := requireCompany(w, r)
	if !ok {
		return
	}
	currency := "IDR"
	if h.documentsOf != nil {
		if base, err := h.documentsOf.BaseCurrency(r.Context(), companyID); err != nil {
			h.logger.Error("currency of an order", slog.Any("error", err))
		} else if base != "" {
			currency = base
		}
	}
	f := form{template: "pages/procurement/po_form.html", values: map[string]string{"currency": currency}}
	id := number(r.URL.Query().Get("pr_id"))
	if id == 0 || h.choices == nil || h.documentsOf == nil {
		h.orderForm(w, r, companyID, f, nil)
		return
	}
	pr, lines, err := h.documentsOf.GetPR(r.Context(), companyID, id)
	if errors.Is(err, ErrNotFound) {
		shared.WriteHTTPError(w, http.StatusNotFound, "")
		return
	}
	names, ids := make([]string, len(lines)), make([]int64, len(lines))
	for i, line := range lines {
		names[i], ids[i] = "#"+strconv.FormatInt(line.ProductID, 10), line.ProductID
	}
	products, err2 := h.choices.Find(r.Context(), companyID, names)
	prices, err3 := h.choices.LastPrices(r.Context(), companyID, pr.SupplierID, currency, ids)
	if err := errors.Join(err, err2, err3); err != nil {
		h.logger.Error("propose an order", slog.Any("error", err), slog.Int64("pr_id", id))
		shared.WriteHTTPError(w, http.StatusInternalServerError, "")
		return
	}
	f.values["pr_id"], f.values["supplier_id"], f.values["note"] = strconv.FormatInt(id, 10), strconv.FormatInt(pr.SupplierID, 10), pr.Note
	for i, line := range lines {
		proposal := choices.Line{Product: products[names[i]].Label(), Quantity: strconv.FormatFloat(line.Qty, 'f', -1, 64), TaxID: asProduct, Note: line.Note}
		if !line.Written.Base() {
			proposal.Quantity, proposal.Unit = strconv.FormatFloat(line.Written.Quantity, 'f', -1, 64), line.Written.Name
		}
		if price, known := prices[line.ProductID]; known {
			proposal.Price, proposal.TaxID = price.Amount, strconv.FormatInt(price.TaxID, 10)
			if last, err := fx.ParseDecimal(price.Amount); err == nil && price.For.ID != line.Written.ID {
				proposal.Price = line.Written.PriceFrom(price.For, last, 4).Round(4).String()
			}
		}
		f.lines = append(f.lines, proposal)
	}
	if terms := h.service.contracts; terms != nil && pr.SupplierID != 0 {
		quantities := make([]string, len(lines))
		for i := range lines {
			quantities[i] = strconv.FormatFloat(lines[i].Qty, 'f', -1, 64)
		}
		agreed, err := terms.Terms(r.Context(), companyID, pr.SupplierID, currency, ids, quantities)
		if err != nil {
			h.logger.Error("contracts of a new order", slog.Any("error", err), slog.Int64("pr_id", id))
		}
		for i, term := range agreed {
			if term != nil && term.Own && term.Applies && term.Currency == currency {
				f.lines[i].Price = term.PriceFor(lines[i].Written.Unit)
			}
		}
	}
	h.orderForm(w, r, companyID, f, nil)
}

func (h *Handler) orderForm(w http.ResponseWriter, r *http.Request, companyID int64, f form, problem error) {
	if f.extra == nil {
		f.extra = map[string]any{}
	}
	if h.documentsOf != nil {
		requests, err := h.documentsOf.ListRequests(r.Context(), companyID, string(PRStatusSubmitted), 200, 0)
		if err != nil {
			h.logger.Error("list submitted requests", slog.Any("error", err))
		}
		f.extra["Requests"] = requests
	}
	h.showForm(w, r, companyID, f, problem)
}

// readOrder reads the form of an order. A program that only names a request gets its lines.
func (h *Handler) readOrder(r *http.Request, companyID int64, lines []choices.Line, before already) (CreatePOInput, error) {
	input := CreatePOInput{CompanyID: companyID, PRID: number(r.PostFormValue("pr_id")), SupplierID: number(r.PostFormValue("supplier_id")), Number: strings.TrimSpace(r.PostFormValue("number")),
		Currency: strings.ToUpper(strings.TrimSpace(r.PostFormValue("currency"))), ExpectedWarehouseID: number(r.PostFormValue("expected_warehouse_id")), Note: strings.TrimSpace(r.PostFormValue("note")), Service: r.PostFormValue("is_service") != ""}
	if input.Currency != "" && len(input.Currency) != 3 {
		return input, shared.NewValidationError("", "Mata uang ditulis dengan tiga huruf / A currency has three letters")
	}
	var err error
	if input.ExpectedDate, err = day(r.PostFormValue("expected_date")); err != nil {
		return input, err
	}
	if len(lines) == 0 && input.PRID != 0 {
		return input, nil
	}
	values, err := h.understand(r, companyID, lines, false, before)
	if err != nil {
		return input, err
	}
	unpriced := make([]bool, len(values))
	for i, value := range values {
		input.Lines = append(input.Lines, POLineInput{ProductID: value.ID, TaxID: value.TaxID, Qty: value.Quantity, Price: value.Price, Note: value.Line.Note, Written: value.Written})
		unpriced[i] = blank(value.Line.Price)
	}
	expected := input.ExpectedDate
	err = h.atContractTerms(r.Context(), &input, unpriced)
	if len(before.products) > 0 {
		input.ExpectedDate = expected // of an order that is there already it is what somebody wrote, or left out
	}
	return input, err
}

func (h *Handler) createOrder(w http.ResponseWriter, r *http.Request) {
	companyID, ok := requireCompany(w, r)
	if !ok {
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
		return
	}
	lines := choices.Lines(r.PostForm, "price")
	input, err := h.readOrder(r, companyID, lines, already{})
	var po PurchaseOrder
	if err == nil && !h.details && !slices.ContainsFunc(input.Lines, func(line POLineInput) bool { return line.Price > 0 }) {
		err = ErrOrderWithoutPrice // nobody could enter them later
	}
	if err == nil {
		po, err = h.service.CreatePurchaseOrder(r.Context(), input)
	}
	if err != nil {
		if !writeCompanyScopeError(w, r, err) {
			h.orderForm(w, r, companyID, typed(r, "pages/procurement/po_form.html", lines, nil), err)
		}
		return
	}
	h.redirectWithFlash(w, r, h.orderPage(po.ID), "success", "Pesanan "+po.Number+" dibuat / Order "+po.Number+" was made")
}

// order returns the order that a page is about, or answers that there is none.
func (h *Handler) order(w http.ResponseWriter, r *http.Request) (OrderDocument, bool) {
	companyID, ok := requireCompany(w, r)
	if !ok {
		return OrderDocument{}, false
	}
	doc, err := h.documentsOf.OrderDocument(r.Context(), companyID, number(chi.URLParam(r, "id")))
	if errors.Is(err, ErrNotFound) {
		shared.WriteHTTPError(w, http.StatusNotFound, "")
		return doc, false
	}
	if err != nil {
		h.logger.Error("show order", slog.Any("error", err))
		shared.WriteHTTPError(w, http.StatusInternalServerError, "")
		return doc, false
	}
	return doc, true
}

// ShowAdvances puts the advances for an order on its page.
func (h *Handler) ShowAdvances(of func(r *http.Request, id, party int64, fresh bool) any) {
	h.advances = of
}

func (h *Handler) showOrder(w http.ResponseWriter, r *http.Request) {
	doc, ok := h.order(w, r)
	if !ok {
		return
	}
	still, err := h.documentsOf.StillToCome(r.Context(), currentCompany(r), doc.ID)
	if err != nil {
		h.logger.Error("what is still to come", slog.Any("error", err))
	}
	contracts, actor := h.aboutContracts(r.Context(), currentCompany(r), doc.ID), currentUser(r)
	data := map[string]any{"Order": doc, "Contracts": contracts, "Accepts": h.may(r, "procurement.variance.approve"), "Mine": slices.Contains(contracts.Wrote, actor),
		"SeesContracts": h.may(r, shared.PermProcurementContractView), "SeesRequests": h.may(r, shared.PermProcurementRFQView), "Edits": h.may(r, "procurement.edit"), "Bills": h.may(r, "finance.ap.create"), "Arrives": len(still) > 0 && !doc.Service && h.may(r, h.receives())}
	if doc.Status == POStatusDraft || doc.Status == POStatusApproval {
		data["Mind"] = h.mind(r.Context(), currentCompany(r), doc.SupplierID)
	}
	if h.advances != nil && (doc.Status == "APPROVED" || doc.Status == "CLOSED") {
		data["Advances"] = h.advances(r, doc.ID, doc.SupplierID, doc.Status == "APPROVED")
	}
	h.render(w, r, "pages/procurement/po_detail.html", data, http.StatusOK)
}

func (h *Handler) editOrder(w http.ResponseWriter, r *http.Request) {
	doc, ok := h.order(w, r)
	if !ok {
		return
	}
	if doc.Status != POStatusDraft {
		h.redirectWithFlash(w, r, h.orderPage(doc.ID), "error", message(ErrInvalidState))
		return
	}
	f := form{template: "pages/procurement/po_form.html", extra: map[string]any{"Order": doc}, values: map[string]string{
		"supplier_id": strconv.FormatInt(doc.SupplierID, 10), "currency": doc.Currency, "expected_warehouse_id": strconv.FormatInt(doc.ExpectedWarehouseID, 10), "note": doc.Note}}
	if !doc.ExpectedDate.IsZero() {
		f.values["expected_date"] = doc.ExpectedDate.Format(time.DateOnly)
	}
	if doc.Service {
		f.values["is_service"] = "1"
	}
	for _, line := range doc.Lines {
		f.lines = append(f.lines, choices.Line{Product: line.Label(), Quantity: line.Qty, Unit: line.furtherUnit(), Price: line.Price, TaxID: strconv.FormatInt(line.TaxID, 10), Note: line.Note})
	}
	h.orderForm(w, r, doc.CompanyID, f, nil)
}

func (h *Handler) saveOrder(w http.ResponseWriter, r *http.Request) {
	doc, ok := h.order(w, r)
	if !ok {
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
		return
	}
	lines := choices.Lines(r.PostForm, "price")
	input, err := h.readOrder(r, doc.CompanyID, lines, doc.has())
	if stale := shared.StillAsSeen(r.Context()); stale != nil {
		err = stale
	}
	if err == nil {
		err = h.service.EditPurchaseOrder(r.Context(), doc.ID, input)
	}
	if err != nil {
		if !writeCompanyScopeError(w, r, err) {
			h.orderForm(w, r, doc.CompanyID, typed(r, "pages/procurement/po_form.html", lines, map[string]any{"Order": doc}), err)
		}
		return
	}
	h.redirectWithFlash(w, r, h.orderPage(doc.ID), "success", "Pesanan disimpan / The order was saved")
}

// orderAction does something with an order and returns to it.
func (h *Handler) orderAction(done string, act func(r *http.Request, id int64) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, ok := requireCompany(w, r); !ok {
			return
		}
		id := number(chi.URLParam(r, "id"))
		if err := act(r, id); err != nil {
			if writeCompanyScopeError(w, r, err) {
				return
			}
			h.logger.Warn("order", slog.Any("error", err), slog.Int64("id", id))
			h.redirectWithFlash(w, r, h.orderPage(id), "error", message(err))
			return
		}
		h.redirectWithFlash(w, r, h.orderPage(id), "success", done)
	}
}

// ---- receipts

// newReceipt proposes what has not arrived of an order.
func (h *Handler) newReceipt(w http.ResponseWriter, r *http.Request) {
	companyID, ok := requireCompany(w, r)
	if !ok {
		return
	}
	f := form{values: map[string]string{"received_at": time.Now().Format(time.DateOnly)}}
	order := number(r.URL.Query().Get("po_id"))
	if order == 0 || h.documentsOf == nil {
		h.receiptForm(w, r, companyID, 0, f, nil)
		return
	}
	still, err := h.documentsOf.StillToCome(r.Context(), companyID, order)
	if err != nil {
		h.logger.Error("what is still to come", slog.Any("error", err))
	}
	priced := slices.ContainsFunc(still, func(line sqlc.OrderIsStillToComeRow) bool { return strings.Trim(line.Price, "0.") != "" })
	for _, line := range still {
		if !priced {
			line.Price, line.UnitPrice = "", "" // an order of an earlier release: somebody has to know
		}
		proposal := choices.Line{Product: choices.Product{SKU: line.Sku, Name: line.Name}.Label(), Quantity: line.Qty, Price: line.Price}
		// In the unit of the order, unless what is left of it does not come out in that.
		if unit := (units.Unit{ID: line.UnitID, Name: line.Unit, Num: line.Num, Den: line.Den}); !unit.Base() {
			if left, err := shared.ParseAmount(line.Qty); err == nil {
				if left, ok := unit.FromBase(left); ok {
					proposal.Quantity, proposal.Unit, proposal.Price = strconv.FormatFloat(left, 'f', -1, 64), unit.Name, line.UnitPrice
				}
			}
		}
		f.lines = append(f.lines, proposal)
	}
	h.receiptForm(w, r, companyID, order, f, nil)
}

// setsCosts says whether somebody may say what received goods cost. Whoever only receives them does not see it either.
func (h *Handler) setsCosts(r *http.Request) bool { return h.may(r, shared.PermProcurementEdit) }

func (h *Handler) receiptForm(w http.ResponseWriter, r *http.Request, companyID, order int64, f form, problem error) {
	f.template = "pages/procurement/grn_form.html"
	f.extra = map[string]any{"Costs": h.setsCosts(r), "Receives": h.may(r, h.receives()), "Right": h.receives()}
	if h.documentsOf != nil {
		open, err := h.documentsOf.OpenOrders(r.Context(), companyID)
		if err != nil {
			h.logger.Error("open orders", slog.Any("error", err))
		}
		f.extra["Orders"] = open
		if order != 0 {
			doc, err := h.documentsOf.OrderDocument(r.Context(), companyID, order)
			if errors.Is(err, ErrNotFound) {
				shared.WriteHTTPError(w, http.StatusNotFound, "")
				return
			}
			if err != nil {
				h.logger.Error("order of a receipt", slog.Any("error", err))
			}
			f.extra["Order"] = doc
			if f.values["warehouse_id"] == "" {
				f.values["warehouse_id"] = strconv.FormatInt(doc.ExpectedWarehouseID, 10)
			}
			// Only what was ordered can arrive.
			var names []string
			for _, line := range doc.Lines {
				if name := "#" + strconv.FormatInt(line.ProductID, 10); !slices.Contains(names, name) {
					names = append(names, name)
				}
			}
			if h.choices != nil {
				found, err := h.choices.Find(r.Context(), companyID, names)
				if err != nil {
					h.logger.Error("products of a receipt", slog.Any("error", err))
				}
				products := make([]choices.Product, 0, len(names))
				for _, name := range names {
					if product, ok := found[name]; ok {
						products = append(products, product)
					}
				}
				f.extra["Products"] = products
			}
		}
	}
	h.showForm(w, r, companyID, f, problem)
}

func (h *Handler) createReceipt(w http.ResponseWriter, r *http.Request) {
	companyID, ok := requireCompany(w, r)
	if !ok {
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
		return
	}
	lines := choices.Lines(r.PostForm, "unit_cost")
	if !h.setsCosts(r) { // the price of the order counts
		for i := range lines {
			lines[i].Price = ""
		}
	}
	order := number(r.PostFormValue("po_id"))
	grn, err := func() (GoodsReceipt, error) {
		var before already // the units of the order
		if h.documentsOf != nil && order != 0 {
			doc, err := h.documentsOf.OrderDocument(r.Context(), companyID, order)
			if err != nil {
				return GoodsReceipt{}, err
			}
			before = doc.has()
		}
		values, err := h.understand(r, companyID, lines, true, before)
		if err != nil {
			return GoodsReceipt{}, err
		}
		input := CreateGRNInput{CompanyID: companyID, POID: order, WarehouseID: number(r.PostFormValue("warehouse_id")), SupplierID: number(r.PostFormValue("supplier_id")), Number: strings.TrimSpace(r.PostFormValue("number")), Note: strings.TrimSpace(r.PostFormValue("note"))}
		if input.ReceivedAt, err = day(r.PostFormValue("received_at")); err != nil {
			return GoodsReceipt{}, err
		}
		var products []int64
		var serials []string
		for _, value := range values {
			i := value.Index
			line := GRNLineInput{ProductID: value.ID, Qty: value.Quantity, UnitCost: value.Price, AtOrderPrice: strings.TrimSpace(value.Line.Price) == "", LotNumber: value.Line.Lot, Written: value.Written}
			expiry, err := day(value.Line.Expiry)
			if err != nil {
				return GoodsReceipt{}, choices.Problem(i, "tanggal kedaluwarsa tidak dikenal", "unknown expiry date")
			}
			if !expiry.IsZero() {
				line.ExpiryDate = &expiry
			}
			for _, serial := range strings.Split(value.Line.Serials, ",") {
				if serial = strings.TrimSpace(serial); serial != "" {
					if slices.Contains(serials, serial) {
						return GoodsReceipt{}, choices.Problem(i, fmt.Sprintf("nomor seri %q ditulis dua kali", serial), fmt.Sprintf("the serial number %q is written twice", serial))
					}
					products, serials = append(products, value.ID), append(serials, serial)
					line.SerialNumbers = append(line.SerialNumbers, serial)
				}
			}
			if value.Batch && line.LotNumber == "" {
				return GoodsReceipt{}, choices.Problem(i, "isi nomor lot", "enter the lot number")
			}
			if value.Serial && float64(len(line.SerialNumbers)) != line.Qty {
				return GoodsReceipt{}, choices.Problem(i, "isi satu nomor seri untuk setiap unit, dipisahkan koma", "enter one serial number for each unit, separated by commas")
			}
			input.Lines = append(input.Lines, line)
		}
		if h.documentsOf != nil && len(serials) > 0 {
			known, err := h.documentsOf.KnownSerials(r.Context(), companyID, products, serials)
			if err != nil {
				return GoodsReceipt{}, err
			}
			if len(known) > 0 {
				text := strings.Join(known, ", ")
				return GoodsReceipt{}, shared.NewValidationError("", "Nomor seri sudah ada: "+text+" / These serial numbers exist already: "+text)
			}
		}
		return h.service.CreateGoodsReceipt(r.Context(), input)
	}()
	if err != nil {
		if !writeCompanyScopeError(w, r, err) {
			h.receiptForm(w, r, companyID, order, typed(r, "", lines, nil), err)
		}
		return
	}
	h.redirectWithFlash(w, r, h.receiptPage(grn.ID), "success", "Penerimaan "+grn.Number+" dibuat; posting untuk menambah stok / Receipt "+grn.Number+" was made; post it to add the stock")
}
