package quotations

import (
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/odyssey-erp/odyssey-erp/internal/masterdata/choices"
	"github.com/odyssey-erp/odyssey-erp/internal/masterdata/products"
	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	"github.com/odyssey-erp/odyssey-erp/internal/sales/customers"
	"github.com/odyssey-erp/odyssey-erp/internal/sales/prices"
	salesshared "github.com/odyssey-erp/odyssey-erp/internal/sales/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

type Handler struct {
	logger          *slog.Logger
	service         *Service
	customerService *customers.Service
	productService  *products.Service
	templates       *view.Engine
	csrf            *shared.CSRFManager
	rbac            rbac.Middleware
	forms           salesshared.Forms
}

// SetForms offers the records of the company to the forms.
func (h *Handler) SetForms(forms salesshared.Forms) { h.forms = forms }

func NewHandler(
	logger *slog.Logger,
	service *Service,
	customerService *customers.Service,
	productService *products.Service,
	templates *view.Engine,
	csrf *shared.CSRFManager,
	rbac rbac.Middleware,
) *Handler {
	return &Handler{
		logger:          logger,
		service:         service,
		customerService: customerService,
		productService:  productService,
		templates:       templates,
		csrf:            csrf,
		rbac:            rbac,
	}
}

func init() {
	shared.RegisterUserSafeMessage(ErrProductNotAvailable, "A product on this quotation is not available to the active company.")
	shared.RegisterUserSafeMessage(ErrInvalidStatus, "Status penawaran tidak mengizinkan itu / The status of the quotation does not allow that")
	shared.RegisterUserSafeMessage(ErrExpired, "Masa berlaku penawaran sudah lewat. Bila pelanggan memesan sebelumnya, isi hari itu; bila tidak, buat penawaran baru dari yang ini / The quotation has expired. If the customer ordered before, enter that day; otherwise make a new quotation from this one")
}

type formErrors map[string]string

func (h *Handler) List(w http.ResponseWriter, r *http.Request) {
	ident, ok := identity(r)
	if !ok {
		unauthorized(w)
		return
	}

	companyID := ident.CompanyID

	status := r.URL.Query().Get("status")
	var statusPtr *QuotationStatus
	if status != "" {
		if s := QuotationStatus(status); s.IsValid() {
			statusPtr = &s
		}
	}

	dateFrom := h.parseDate(r.URL.Query().Get("date_from"))
	dateTo := h.parseDate(r.URL.Query().Get("date_to"))

	limit, offset := shared.ParseLimitOffset(r, 50, 200)

	quotations, total, err := h.service.List(r.Context(), ListQuotationsRequest{
		CompanyID: companyID,
		Status:    statusPtr,
		DateFrom:  dateFrom,
		DateTo:    dateTo,
		SortBy:    r.URL.Query().Get("sort"),
		SortDir:   r.URL.Query().Get("dir"),
		Limit:     limit,
		Offset:    offset,
	})
	if err != nil {
		h.logger.Error("list quotations failed", "error", err)
		http.Error(w, "Failed to load quotations", http.StatusInternalServerError)
		return
	}

	h.render(w, r, "pages/sales/quotations_list.html", map[string]any{
		"Quotations": quotations,
		"Total":      total,
		"Limit":      limit,
		"Offset":     offset,
		"Filters": map[string]any{
			"Status":   status,
			"DateFrom": r.URL.Query().Get("date_from"),
			"DateTo":   r.URL.Query().Get("date_to"),
			"SortBy":   r.URL.Query().Get("sort"),
			"SortDir":  r.URL.Query().Get("dir"),
		},
	}, http.StatusOK)
}

func (h *Handler) Show(w http.ResponseWriter, r *http.Request) {
	ident, ok := identity(r)
	if !ok {
		unauthorized(w)
		return
	}

	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		http.Error(w, "Invalid quotation ID", http.StatusBadRequest)
		return
	}

	quotation, err := h.service.Get(r.Context(), ident.CompanyID, id)
	if err != nil {
		h.logger.Error("get quotation failed", "error", err)
		http.Error(w, "Quotation not found", http.StatusNotFound)
		return
	}

	customer, _ := h.customerService.Get(r.Context(), ident.CompanyID, quotation.CustomerID)

	data := map[string]any{
		"Quotation": quotation,
		"Customer":  customer,
		"Expired":   quotation.Status != QuotationStatusConverted && quotation.Status != QuotationStatusRejected && quotation.Expired(shared.BusinessToday()),
		"Today":     shared.BusinessToday(),
	}
	approved, err := h.forms.Choices.Who(r.Context(), quotation.ApprovedBy)
	ended, err2 := h.forms.Choices.Who(r.Context(), quotation.RejectedBy)
	if err := errors.Join(err, err2); err != nil {
		h.logger.Error("people of a quotation", slog.Any("error", err))
	}
	data["ApprovedBy"], data["EndedBy"] = approved, ended
	if h.forms.Choices != nil && quotation.Status == QuotationStatusApproved {
		if data["Warehouses"], err = h.forms.Choices.Warehouses(r.Context(), ident.CompanyID); err != nil {
			h.logger.Error("warehouses for an order", slog.Any("error", err))
		}
	}
	h.render(w, r, "pages/sales/quotation_detail.html", data, http.StatusOK)
}

// ShowForm shows an empty form, or one with what another quotation offered (from).
func (h *Handler) ShowForm(w http.ResponseWriter, r *http.Request) {
	ident, ok := identity(r)
	if !ok {
		unauthorized(w)
		return
	}
	values := map[string]string{"quote_date": shared.BusinessToday().Format(time.DateOnly), "customer_id": r.URL.Query().Get("customer_id")}
	var lines []salesshared.FormLine
	if from, err := strconv.ParseInt(r.URL.Query().Get("from"), 10, 64); err == nil {
		old, err := h.service.Get(r.Context(), ident.CompanyID, from)
		if err != nil {
			http.Error(w, "Not found", http.StatusNotFound)
			return
		}
		values["customer_id"], values["currency"], values["notes"] = strconv.FormatInt(old.CustomerID, 10), old.Currency, getString(old.Notes)
		lines = formLines(old)
	}
	h.form(w, r, ident.CompanyID, nil, values, lines, nil)
}

func formLines(q *Quotation) []salesshared.FormLine {
	lines := make([]salesshared.FormLine, len(q.Lines))
	for i, l := range q.Lines {
		lines[i] = salesshared.FormLine{Product: choices.Product{SKU: l.ProductSKU, Name: l.ProductName}.Label(), Quantity: salesshared.Number(l.Sold().Quantity), Price: salesshared.Number(l.Sold().Price),
			Discount: salesshared.Number(l.DiscountPercent), Tax: salesshared.Number(l.TaxPercent), Note: getString(l.Notes), Description: getString(l.Description), Unit: l.SoldBy()}
		lines[i].UnitOf = lines[i].Product
		salesshared.FromBasis(&lines[i], l.Basis)
	}
	return lines
}

// form shows what is proposed or was typed, for a new quotation or a draft.
func (h *Handler) form(w http.ResponseWriter, r *http.Request, companyID int64, quotation *Quotation, values map[string]string, lines []salesshared.FormLine, problem error) {
	data, err := h.forms.Data(r.Context(), companyID, values, lines)
	if err != nil {
		h.logger.Error("choices of the quotation form", slog.Any("error", err))
	}
	status := http.StatusOK
	data["Errors"], data["Quotation"] = formErrors{}, quotation
	if quotation != nil {
		data["Customer"], _ = h.customerService.Get(r.Context(), companyID, quotation.CustomerID)
	}
	if problem != nil {
		status, data["Errors"] = http.StatusBadRequest, formErrors{"general": salesshared.UserMessage(problem)}
	}
	h.render(w, r, "pages/sales/quotation_form.html", data, status)
}

func (h *Handler) may(r *http.Request, permission string) bool {
	if h.rbac.Service == nil {
		return false
	}
	granted, err := h.rbac.Granted(r)
	if err != nil {
		h.logger.Error("sales permissions", slog.Any("error", err))
	}
	return slices.Contains(granted, permission)
}

// typed shows a form again as it was sent, with what is wrong.
func (h *Handler) typed(w http.ResponseWriter, r *http.Request, companyID int64, quotation *Quotation, problem error) {
	h.form(w, r, companyID, quotation, salesshared.Typed(r.PostForm), salesshared.FormLines(r.PostForm), problem)
}

// lines reads the lines of a form; before are the products that the quotation had.
func (h *Handler) lines(r *http.Request, companyID int64, currency string, before ...int64) ([]CreateQuotationLineReq, error) {
	if !salesshared.Named(r.PostForm) {
		lines, err := h.parseQuotationLines(r)
		if err == nil && len(lines) == 0 {
			// The CRM conversion may create a zero-line quotation; the form may not.
			err = salesshared.NoLines()
		}
		return lines, err
	}
	understood, err := h.forms.Understand(r.Context(), companyID, currency, salesshared.FormLines(r.PostForm), false, before...)
	return LinesOf(understood), err
}

// LinesOf returns the lines of a form for a quotation.
func LinesOf(understood []salesshared.Line) []CreateQuotationLineReq {
	lines := make([]CreateQuotationLineReq, len(understood))
	for i, l := range understood {
		lines[i] = CreateQuotationLineReq{ProductID: l.ProductID, Description: l.Description, Quantity: l.Quantity, UOM: l.Unit, UnitPrice: l.Price, DiscountPercent: l.Discount, TaxPercent: l.Tax, Notes: l.Note, LineOrder: l.Number, Auto: l.Auto, Basis: prices.Basis{Reason: l.Reason}}
	}
	return lines
}

func (h *Handler) Create(w http.ResponseWriter, r *http.Request) {
	ident, ok := identity(r)
	if !ok {
		unauthorized(w)
		return
	}

	if err := r.ParseForm(); err != nil {
		http.Error(w, "Bad request", http.StatusBadRequest)
		return
	}

	companyID := ident.CompanyID
	userID := ident.UserID

	customerID, err := salesshared.ParseHeaderID("customer_id", r.PostFormValue("customer_id"))
	if err != nil {
		h.typed(w, r, ident.CompanyID, nil, err)
		return
	}
	quoteDate, err := salesshared.ParseHeaderDate("quote_date", r.PostFormValue("quote_date"))
	if err != nil {
		h.typed(w, r, ident.CompanyID, nil, err)
		return
	}
	validUntil, err := salesshared.ParseHeaderDate("valid_until", r.PostFormValue("valid_until"))
	if err != nil {
		h.typed(w, r, ident.CompanyID, nil, err)
		return
	}

	currency := strings.ToUpper(strings.TrimSpace(r.PostFormValue("currency")))
	lines, err := h.lines(r, companyID, currency)
	if err != nil {
		h.typed(w, r, ident.CompanyID, nil, err)
		return
	}

	req := CreateQuotationRequest{
		CompanyID:  companyID,
		CustomerID: customerID,
		QuoteDate:  quoteDate,
		ValidUntil: validUntil,
		Currency:   currency,
		Lines:      lines,
		MayPrice:   h.may(r, shared.PermSalesPriceOverride),
	}
	if notes := r.PostFormValue("notes"); notes != "" {
		req.Notes = &notes
	}

	quotation, err := h.service.Create(r.Context(), req, userID)
	if err != nil {
		h.logger.Error("create quotation failed", "error", err)
		h.typed(w, r, ident.CompanyID, nil, err)
		return
	}

	h.redirectWithFlash(w, r, "/sales/quotations/"+strconv.FormatInt(quotation.ID, 10), "success", "Quotation created successfully")
}

func (h *Handler) ShowEditForm(w http.ResponseWriter, r *http.Request) {
	ident, ok := identity(r)
	if !ok {
		unauthorized(w)
		return
	}

	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		http.Error(w, "Invalid ID", http.StatusBadRequest)
		return
	}

	quotation, err := h.service.Get(r.Context(), ident.CompanyID, id)
	if err != nil {
		http.Error(w, "Not found", http.StatusNotFound)
		return
	}

	if quotation.Status != QuotationStatusDraft {
		h.redirectWithFlash(w, r, "/sales/quotations/"+strconv.FormatInt(id, 10), "error", "Hanya draf yang dapat diubah / Only a draft can be edited")
		return
	}
	values := map[string]string{"currency": quotation.Currency, "quote_date": quotation.QuoteDate.Format(time.DateOnly), "valid_until": quotation.ValidUntil.Format(time.DateOnly), "notes": getString(quotation.Notes)}
	h.form(w, r, ident.CompanyID, quotation, values, formLines(quotation), nil)
}

func (h *Handler) Update(w http.ResponseWriter, r *http.Request) {
	ident, ok := identity(r)
	if !ok {
		unauthorized(w)
		return
	}

	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		http.Error(w, "Invalid ID", http.StatusBadRequest)
		return
	}

	if err := r.ParseForm(); err != nil {
		http.Error(w, "Bad request", http.StatusBadRequest)
		return
	}

	if err := shared.StillAsSeen(r.Context()); err != nil {
		h.renderUpdateError(w, r, ident.CompanyID, id, err)
		return
	}

	req := UpdateQuotationRequest{MayPrice: h.may(r, shared.PermSalesPriceOverride)}

	if req.QuoteDate, err = salesshared.ParseOptionalDate("quote_date", r.PostFormValue("quote_date")); err != nil {
		h.renderUpdateError(w, r, ident.CompanyID, id, err)
		return
	}
	if req.ValidUntil, err = salesshared.ParseOptionalDate("valid_until", r.PostFormValue("valid_until")); err != nil {
		h.renderUpdateError(w, r, ident.CompanyID, id, err)
		return
	}
	// The page sends the whole quotation. A program may leave out what stays, also all of the lines.
	whole := salesshared.Named(r.PostForm)
	if n := r.PostFormValue("notes"); n != "" || whole {
		req.Notes = &n
	}
	if whole || len(r.PostForm["product_id"]) > 0 {
		quotation, err := h.service.Get(r.Context(), ident.CompanyID, id)
		if err != nil {
			h.renderUpdateError(w, r, ident.CompanyID, id, err)
			return
		}
		var before []int64
		for _, line := range quotation.Lines {
			before = append(before, line.ProductID)
		}
		lines, err := h.lines(r, ident.CompanyID, quotation.Currency, before...)
		if err != nil {
			h.renderUpdateError(w, r, ident.CompanyID, id, err)
			return
		}
		req.Lines = &lines
	}

	quotation, err := h.service.Update(r.Context(), ident.CompanyID, id, req)
	if err != nil {
		h.logger.Error("update quotation failed", "error", err)
		h.renderUpdateError(w, r, ident.CompanyID, id, err)
		return
	}

	h.redirectWithFlash(w, r, "/sales/quotations/"+strconv.FormatInt(quotation.ID, 10), "success", "Quotation updated successfully")
}

func (h *Handler) Submit(w http.ResponseWriter, r *http.Request) {
	ident, ok := identity(r)
	if !ok {
		unauthorized(w)
		return
	}

	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		shared.WriteHTTPError(w, http.StatusBadRequest, "Invalid quotation ID")
		return
	}
	userID := ident.UserID

	_, err = h.service.Submit(r.Context(), ident.CompanyID, id, userID)
	if err != nil {
		h.logger.Error("submit quotation failed", "error", err, "id", id)
		h.redirectWithFlash(w, r, "/sales/quotations/"+strconv.FormatInt(id, 10), "error", salesshared.UserMessage(err))
		return
	}
	h.redirectWithFlash(w, r, "/sales/quotations/"+strconv.FormatInt(id, 10), "success", "Quotation submitted")
}

func (h *Handler) Approve(w http.ResponseWriter, r *http.Request) {
	ident, ok := identity(r)
	if !ok {
		unauthorized(w)
		return
	}

	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		shared.WriteHTTPError(w, http.StatusBadRequest, "Invalid quotation ID")
		return
	}
	userID := ident.UserID

	_, err = h.service.Approve(r.Context(), ident.CompanyID, id, userID)
	if err != nil {
		h.logger.Error("approve quotation failed", "error", err, "id", id)
		h.redirectWithFlash(w, r, "/sales/quotations/"+strconv.FormatInt(id, 10), "error", salesshared.UserMessage(err))
		return
	}
	h.redirectWithFlash(w, r, "/sales/quotations/"+strconv.FormatInt(id, 10), "success", "Quotation approved")
}

func (h *Handler) Reject(w http.ResponseWriter, r *http.Request) {
	ident, ok := identity(r)
	if !ok {
		unauthorized(w)
		return
	}

	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		shared.WriteHTTPError(w, http.StatusBadRequest, "Invalid quotation ID")
		return
	}
	userID := ident.UserID
	reason := r.PostFormValue("reason")

	_, err = h.service.Reject(r.Context(), ident.CompanyID, id, userID, reason)
	if err != nil {
		h.logger.Error("reject quotation failed", "error", err, "id", id)
		h.redirectWithFlash(w, r, "/sales/quotations/"+strconv.FormatInt(id, 10), "error", salesshared.UserMessage(err))
		return
	}
	h.redirectWithFlash(w, r, "/sales/quotations/"+strconv.FormatInt(id, 10), "success", "Quotation rejected")
}

// Helpers

// parseQuotationLines reads the posted line arrays. Every array must have one
// value per product_id ("line %d is incomplete" otherwise); a blank
// discount_percent or tax_percent means 0 (the form default) and any other
// unparsable value is an error naming the field and line. No product_id
// values means no lines; the caller decides whether that is allowed.
func (h *Handler) parseQuotationLines(r *http.Request) ([]CreateQuotationLineReq, error) {
	productIDs := r.PostForm["product_id"]
	quantities := r.PostForm["quantity"]
	uoms := r.PostForm["uom"]
	unitPrices := r.PostForm["unit_price"]
	discountPercents := r.PostForm["discount_percent"]
	taxPercents := r.PostForm["tax_percent"]

	n := len(productIDs)
	for _, values := range [][]string{quantities, uoms, unitPrices, discountPercents, taxPercents} {
		if len(values) != n {
			return nil, salesshared.LineIncomplete(min(len(values), n) + 1)
		}
	}

	lines := make([]CreateQuotationLineReq, 0, n)
	for i := range productIDs {
		line := i + 1
		pid, err := salesshared.ParseFormID("product_id", line, productIDs[i])
		if err != nil {
			return nil, err
		}
		qty, err := salesshared.ParseFormNumber("quantity", line, quantities[i], false)
		if err != nil {
			return nil, err
		}
		price, err := salesshared.ParseFormNumber("unit_price", line, unitPrices[i], false)
		if err != nil {
			return nil, err
		}
		discount, err := salesshared.ParseFormNumber("discount_percent", line, discountPercents[i], true)
		if err != nil {
			return nil, err
		}
		tax, err := salesshared.ParseFormNumber("tax_percent", line, taxPercents[i], true)
		if err != nil {
			return nil, err
		}

		lines = append(lines, CreateQuotationLineReq{
			ProductID:       pid,
			Quantity:        qty,
			UOM:             uoms[i],
			Basis:           prices.Basis{Reason: salesshared.At(r.PostForm["price_reason"], i)},
			UnitPrice:       price,
			DiscountPercent: discount,
			TaxPercent:      tax,
			LineOrder:       line,
		})
	}
	return lines, nil
}

// renderUpdateError shows the form of quotation id again as it was sent, with a 400.
func (h *Handler) renderUpdateError(w http.ResponseWriter, r *http.Request, companyID, id int64, err error) {
	q, _ := h.service.Get(r.Context(), companyID, id)
	h.typed(w, r, companyID, q, err)
}

func (h *Handler) render(w http.ResponseWriter, r *http.Request, tmpl string, data map[string]any, status int) {
	// ... (Same helpers as customer handler, or use shared base)
	// I'll implementing them inline to be self contained as per pattern
	sess := shared.SessionFromContext(r.Context())
	csrfToken, _ := h.csrf.EnsureToken(r.Context(), sess)
	var flash *shared.FlashMessage
	if sess != nil {
		flash = sess.PopFlash()
	}

	viewData := view.TemplateData{
		Title:       "Sales",
		CSRFToken:   csrfToken,
		Flash:       flash,
		CurrentPath: r.URL.Path,
		Data:        data,
	}
	if err := h.templates.RenderStatus(w, tmpl, viewData, status); err != nil {
		h.logger.Error("render template", slog.Any("error", err), slog.String("template", tmpl))
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
	}
}

func (h *Handler) redirectWithFlash(w http.ResponseWriter, r *http.Request, url, flashType, message string) {
	sess := shared.SessionFromContext(r.Context())
	if sess != nil {
		sess.AddFlash(shared.FlashMessage{Kind: flashType, Message: message})
	}
	http.Redirect(w, r, url, http.StatusSeeOther)
}

func (h *Handler) parseDate(s string) *time.Time {
	if s == "" {
		return nil
	}
	t, err := time.Parse("2006-01-02", s)
	if err != nil {
		return nil
	}
	return &t
}

// identity returns the session user and active company. ok is false when the
// request has no complete tenant identity; there is no fallback user or
// company, and callers answer 401.
func identity(r *http.Request) (shared.RequestIdentity, bool) {
	return shared.IdentityFromContext(r.Context())
}

// unauthorized answers a request without a session user and active company.
func unauthorized(w http.ResponseWriter) {
	shared.WriteHTTPError(w, http.StatusUnauthorized, "")
}
