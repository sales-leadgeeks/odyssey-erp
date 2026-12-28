package credits

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/odyssey-erp/odyssey-erp/internal/finance/banking"
	"github.com/odyssey-erp/odyssey-erp/internal/masterdata/choices"
	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

// Handler serves the pages of unused money.
type Handler struct {
	logger    *slog.Logger
	service   *Service
	templates *view.Engine
	rbac      rbac.Middleware
}

// NewHandler returns a handler.
func NewHandler(logger *slog.Logger, service *Service, templates *view.Engine, rbac rbac.Middleware) *Handler {
	return &Handler{logger: logger, service: service, templates: templates, rbac: rbac}
}

// access is what somebody needs to see and to use money, and to record an advance.
type access struct{ view, use, record string }

// rights are those for the money of a side: the same as for its payments. No invoice backs money that a supplier gets in
// advance, so that has a right of its own.
var rights = map[Side]access{
	Receivable: {shared.PermFinanceARView, shared.PermFinanceAREdit, shared.PermFinanceAREdit},
	Payable:    {shared.PermFinanceAPView, shared.PermFinanceAPPayment, shared.PermFinanceAPAdvance},
}

// MountRoutes registers the pages of both sides.
func (h *Handler) MountRoutes(r chi.Router) {
	for side, right := range rights {
		for _, kind := range []string{"credits", "advances"} {
			of := pages{side, kind == "advances"}
			r.Route("/finance/"+string(side)+"/"+kind, func(r chi.Router) { h.mount(r, of, right) })
		}
	}
	r.Route("/accounting/advances", func(r chi.Router) {
		r.With(h.rbac.RequireAny(shared.PermFinanceGLView)).Get("/", func(w http.ResponseWriter, r *http.Request) { h.settings(w, r, nil) })
		r.With(h.rbac.RequireAll(shared.PermFinanceGLEdit)).Post("/", h.saveSettings)
	})
}

// pages are those of the unused money of a side, or of its advances. Both show a payment and what became of it.
type pages struct {
	side    Side
	advance bool
}

func (p pages) path() string {
	if p.advance {
		return "/finance/" + string(p.side) + "/advances"
	}
	return "/finance/" + string(p.side) + "/credits"
}

func (h *Handler) mount(r chi.Router, of pages, right access) {
	side := of.side
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAny(right.view))
		if of.advance {
			r.Get("/", func(w http.ResponseWriter, r *http.Request) { h.advances(w, r, side) })
		} else {
			r.Get("/", func(w http.ResponseWriter, r *http.Request) { h.list(w, r, of) })
		}
		r.Get("/{id}", func(w http.ResponseWriter, r *http.Request) { h.page(w, r, of, nil) })
	})
	if of.advance {
		r.Group(func(r chi.Router) {
			r.Use(h.rbac.RequireAll(right.record))
			r.Get("/new", func(w http.ResponseWriter, r *http.Request) { h.form(w, r, side, nil) })
			r.Post("/", func(w http.ResponseWriter, r *http.Request) { h.record(w, r, side) })
		})
		r.With(h.rbac.RequireAll(right.use)).Post("/{id}/invoices/{invoiceID}/release", h.act(of, "Pemakaian uang muka dibatalkan; faktur terbuka lagi / The use was taken back; the invoice is open again", func(r *http.Request, company, user, id int64) error {
			invoice, _ := strconv.ParseInt(chi.URLParam(r, "invoiceID"), 10, 64)
			return h.service.Release(r.Context(), side, company, user, id, invoice, r.PostFormValue("note"))
		}))
		r.With(h.rbac.RequireAll(right.use)).Post("/{id}/plans", func(w http.ResponseWriter, r *http.Request) { h.plan(w, r, side, r.PostFormValue("invoice_id"), true) })
		r.With(h.rbac.RequireAll(right.use)).Post("/{id}/plans/{invoiceID}/remove", func(w http.ResponseWriter, r *http.Request) { h.plan(w, r, side, chi.URLParam(r, "invoiceID"), false) })
	}
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAll(right.use))
		r.Post("/{id}/settle", h.act(of, "Dana dipakai untuk faktur / The money was used for the invoice", func(r *http.Request, company, user, id int64) error {
			invoice, _ := strconv.ParseInt(r.PostFormValue("invoice_id"), 10, 64)
			return h.service.Settle(r.Context(), side, company, user, id, invoice, r.PostFormValue("amount"), r.PostFormValue("note"))
		}))
		r.Post("/{id}/refund", h.act(of, "Pengembalian dana dicatat / The refund was recorded", func(r *http.Request, company, user, id int64) error {
			day, err := shared.DayOr(r.PostFormValue("day"), shared.BusinessToday())
			if err != nil {
				return err
			}
			bank, _ := strconv.ParseInt(r.PostFormValue("bank_account_id"), 10, 64)
			return h.service.Refund(r.Context(), side, company, user, id, r.PostFormValue("amount"), day, r.PostFormValue("note"), bank)
		}))
		r.Post("/{id}/refunds/{refundID}/reverse", h.act(of, "Pengembalian dana dibatalkan / The refund was taken back", func(r *http.Request, company, user, id int64) error {
			refund, _ := strconv.ParseInt(chi.URLParam(r, "refundID"), 10, 64)
			return h.service.TakeBack(r.Context(), side, company, user, id, refund, r.PostFormValue("note"))
		}))
	})
}

func (h *Handler) render(w http.ResponseWriter, r *http.Request, template string, of pages, data map[string]any, status int) {
	data["Side"], data["Path"], data["Advance"] = string(of.side), of.path(), of.advance
	title, current := "Dana yang belum dipakai / Unused money", "/finance/"+string(of.side)+"/payments"
	if of.advance {
		title, current = "Uang muka / Advances", of.path()
	}
	var flash *shared.FlashMessage
	if sess := shared.SessionFromContext(r.Context()); sess != nil {
		flash = sess.PopFlash()
	}
	if err := h.templates.RenderStatus(w, template, view.TemplateData{Title: title, CSRFToken: shared.CSRFTokenFromContext(r.Context()), Flash: flash, CurrentPath: current, Data: data}, status); err != nil {
		h.logger.Error("render unused money", slog.Any("error", err))
	}
}

func (h *Handler) list(w http.ResponseWriter, r *http.Request, of pages) {
	company, _ := shared.CompanyIDFromContext(r.Context())
	credits, err := h.service.List(r.Context(), of.side, company)
	if err != nil {
		h.logger.Error("list unused money", slog.Any("error", err))
		shared.WriteHTTPError(w, http.StatusInternalServerError, "")
		return
	}
	h.render(w, r, "pages/finance/credits.html", of, map[string]any{"Credits": credits}, http.StatusOK)
}

func (h *Handler) page(w http.ResponseWriter, r *http.Request, of pages, problem error) {
	company, _ := shared.CompanyIDFromContext(r.Context())
	id, _ := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	detail, err := h.service.Detail(r.Context(), of.side, company, id)
	if errors.Is(err, ErrNotFound) || err == nil && detail.Advance != of.advance {
		shared.WriteHTTPError(w, http.StatusNotFound, "")
		return
	}
	if err != nil {
		h.logger.Error("show unused money", slog.Any("error", err))
		shared.WriteHTTPError(w, http.StatusInternalServerError, "")
		return
	}
	granted, err := h.rbac.Granted(r)
	if err != nil {
		h.logger.Error("permissions for unused money", slog.Any("error", err))
	}
	_ = r.ParseForm() // a link from an invoice says which
	data, status := map[string]any{"Credit": detail, "Uses": slices.Contains(granted, rights[of.side].use), "Form": r.Form, "Today": shared.BusinessToday().Format("2006-01-02")}, http.StatusOK
	if problem != nil {
		data["Problem"], status = shared.UserSafeMessage(problem), http.StatusBadRequest
	}
	h.render(w, r, "pages/finance/credit.html", of, data, status)
}

// act serves a form of a payment's page.
func (h *Handler) act(of pages, done string, act func(r *http.Request, company, user, id int64) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		identity, ok := shared.IdentityFromContext(r.Context())
		if !ok {
			shared.WriteHTTPError(w, http.StatusForbidden, "")
			return
		}
		id, _ := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
		if err := act(r, identity.CompanyID, identity.UserID, id); err != nil {
			h.logger.Warn("unused money", slog.String("side", string(of.side)), slog.Int64("payment", id), slog.Any("error", err))
			h.page(w, r, of, err)
			return
		}
		if sess := shared.SessionFromContext(r.Context()); sess != nil {
			sess.AddFlash(shared.FlashMessage{Kind: "success", Message: done})
		}
		http.Redirect(w, r, of.path()+"/"+strconv.FormatInt(id, 10), http.StatusSeeOther)
	}
}

// advances lists the advances of a side, with what the ledger has at the end of a day.
func (h *Handler) advances(w http.ResponseWriter, r *http.Request, side Side) {
	company, _ := shared.CompanyIDFromContext(r.Context())
	day, err := shared.DayOr(r.FormValue("day"), shared.BusinessToday())
	data, status := map[string]any{"Day": day.Format(time.DateOnly)}, http.StatusOK
	if err != nil {
		data["Problem"], status = shared.UserSafeMessage(err), http.StatusBadRequest
	}
	list, err := h.service.Advances(r.Context(), side, company)
	if err == nil {
		data["Balances"], err = h.service.Balances(r.Context(), side, company, day)
	}
	if err != nil {
		h.logger.Error("list advances", slog.Any("error", err))
		shared.WriteHTTPError(w, http.StatusInternalServerError, "")
		return
	}
	granted, err := h.rbac.Granted(r)
	if err != nil {
		h.logger.Error("permissions for advances", slog.Any("error", err))
	}
	data["Advances"], data["Records"], data["Settings"] = list, slices.Contains(granted, rights[side].record), slices.Contains(granted, shared.PermFinanceGLView)
	h.render(w, r, "pages/finance/advances.html", pages{side, true}, data, status)
}

// form shows the page for a new advance, maybe for a row of a statement.
func (h *Handler) form(w http.ResponseWriter, r *http.Request, side Side, problem error) {
	company, _ := shared.CompanyIDFromContext(r.Context())
	_ = r.ParseForm()
	data, status := map[string]any{"Form": r.Form, "Today": shared.BusinessToday().Format(time.DateOnly)}, http.StatusOK
	if text := r.Form.Get("row"); text != "" {
		id, err := uuid.Parse(text)
		if err != nil {
			shared.WriteHTTPError(w, http.StatusNotFound, "")
			return
		}
		row, err := h.service.Row(r.Context(), side, company, id)
		switch {
		case errors.Is(err, banking.ErrNotFound):
			shared.WriteHTTPError(w, http.StatusNotFound, "")
			return
		case err != nil && problem == nil:
			problem = err
		}
		data["Row"] = row
	}
	lists := choices.NewService(h.service.pool)
	parties, err := lists.Customers, error(nil)
	if side == Payable {
		parties = lists.Suppliers
	}
	if data["Parties"], err = parties(r.Context(), company); err == nil {
		data["Orders"], err = h.service.Orders(r.Context(), side, company)
	}
	if err == nil {
		data["Banks"], err = lists.BankAccounts(r.Context(), company, "")
	}
	if err == nil {
		data["Base"], err = lists.BaseCurrency(r.Context(), company)
	}
	if err == nil {
		err = h.vatChoice(r, side, company, data)
	}
	if err != nil {
		h.logger.Error("show form of an advance", slog.Any("error", err))
		shared.WriteHTTPError(w, http.StatusInternalServerError, "")
		return
	}
	if problem != nil {
		data["Problem"], status = shared.UserSafeMessage(problem), http.StatusBadRequest
	}
	h.render(w, r, "pages/finance/advance_new.html", pages{side, true}, data, status)
}

// vatChoice offers the rates of today, or of the day that was typed or is on the statement, if the company has VAT on advances
// then or will have it: the service looks at the day that is sent.
func (h *Handler) vatChoice(r *http.Request, side Side, company int64, data map[string]any) error {
	set, err := h.service.Settings(r.Context(), company)
	if err != nil {
		return err
	}
	day, err := shared.DayOr(r.Form.Get("day"), shared.BusinessToday())
	if err != nil {
		day = shared.BusinessToday()
	}
	if row, there := data["Row"].(banking.Unclaimed); there {
		day = row.Day
	}
	if !set.vatted(side, day) {
		return nil
	}
	data["VAT"] = true
	data["Rates"], err = h.service.VATRates(r.Context(), day)
	return err
}

func (h *Handler) record(w http.ResponseWriter, r *http.Request, side Side) {
	identity, ok := shared.IdentityFromContext(r.Context())
	if !ok {
		shared.WriteHTTPError(w, http.StatusForbidden, "")
		return
	}
	number := func(text string) int64 { n, _ := strconv.ParseInt(text, 10, 64); return n }
	in := Advance{PartyID: number(r.PostFormValue("customer_id")), OrderID: number(r.PostFormValue("sales_order_id")), BankAccountID: number(r.PostFormValue("bank_account_id")), Currency: r.PostFormValue("currency"), Amount: r.PostFormValue("amount"), Method: r.PostFormValue("method"), Note: r.PostFormValue("note"),
		VATRate: r.PostFormValue("vat_rate"), TaxNumber: r.PostFormValue("tax_number")}
	if side == Payable {
		in.PartyID, in.OrderID = number(r.PostFormValue("supplier_id")), number(r.PostFormValue("purchase_order_id"))
	}
	var err error
	if text := r.PostFormValue("row"); text != "" {
		if in.Statement, err = uuid.Parse(text); err != nil {
			shared.WriteHTTPError(w, http.StatusNotFound, "")
			return
		}
	} else {
		in.Day, err = shared.DayOr(r.PostFormValue("day"), shared.BusinessToday())
	}
	var id int64
	if err == nil {
		id, err = h.service.Record(shared.OnceOnly(r, "advance "+string(side)), side, identity.CompanyID, identity.UserID, in)
	}
	if err != nil {
		h.logger.Warn("record advance", slog.String("side", string(side)), slog.Any("error", err))
		h.form(w, r, side, err)
		return
	}
	h.done(w, r, "Uang muka dicatat / The advance was recorded", (pages{side, true}).path()+"/"+strconv.FormatInt(id, 10))
}

func (h *Handler) done(w http.ResponseWriter, r *http.Request, message, path string) {
	if sess := shared.SessionFromContext(r.Context()); sess != nil {
		sess.AddFlash(shared.FlashMessage{Kind: "success", Message: message})
	}
	http.Redirect(w, r, path, http.StatusSeeOther)
}

// settings shows what the accountant of the company chooses about advances.
func (h *Handler) settings(w http.ResponseWriter, r *http.Request, problem error) {
	company, _ := shared.CompanyIDFromContext(r.Context())
	set, err := h.service.Settings(r.Context(), company)
	if err != nil {
		h.logger.Error("settings of advances", slog.Any("error", err))
		shared.WriteHTTPError(w, http.StatusInternalServerError, "")
		return
	}
	granted, err := h.rbac.Granted(r)
	if err != nil {
		h.logger.Error("permissions for settings of advances", slog.Any("error", err))
	}
	data, status := map[string]any{"Settings": set, "Changes": slices.Contains(granted, shared.PermFinanceGLEdit)}, http.StatusOK
	if problem != nil {
		data["Problem"], status = shared.UserSafeMessage(problem), http.StatusBadRequest
	}
	h.render(w, r, "pages/finance/advance_settings.html", pages{Receivable, true}, data, status)
}

func (h *Handler) saveSettings(w http.ResponseWriter, r *http.Request) {
	identity, ok := shared.IdentityFromContext(r.Context())
	if !ok {
		shared.WriteHTTPError(w, http.StatusForbidden, "")
		return
	}
	set, err := h.service.Settings(r.Context(), identity.CompanyID)
	// A page that was open since before an update does not have every field, and says nothing about the others.
	if chosen := r.PostFormValue("revalued"); chosen != "" {
		set.Revalued = chosen == "yes"
	}
	from := func(name, text string, into **time.Time) {
		if err != nil || !r.PostForm.Has(name) {
			return
		}
		if *into = nil; text != "" {
			var day time.Time
			day, err = shared.DayOr(text, time.Time{})
			*into = &day
		}
	}
	from("customer_vat_from", r.PostFormValue("customer_vat_from"), &set.CustomerVAT)
	from("supplier_vat_from", r.PostFormValue("supplier_vat_from"), &set.SupplierVAT)
	if err == nil {
		err = h.service.SetSettings(r.Context(), identity.CompanyID, identity.UserID, set)
	}
	if err != nil {
		h.logger.Warn("change settings of advances", slog.Any("error", err))
		h.settings(w, r, err)
		return
	}
	h.done(w, r, "Pilihan disimpan / The choice was saved", "/accounting/advances")
}

// ForInvoice returns what the page of an invoice says about the advances of its party, which it can use.
func (h *Handler) ForInvoice(side Side) func(r *http.Request, id int64, draft bool) any {
	return func(r *http.Request, id int64, draft bool) any {
		shown := Shown{InvoiceID: id, Draft: draft}
		if company, _ := shared.CompanyIDFromContext(r.Context()); draft {
			var err error
			if shown.Plans, err = h.service.Plans(r.Context(), side, company, id); err != nil {
				h.logger.Error("planned advances of an invoice", slog.String("side", string(side)), slog.Any("error", err))
			}
		}
		if company, _ := shared.CompanyIDFromContext(r.Context()); !draft {
			var err error
			if shown.Settled, err = h.service.OnlyAdvances(r.Context(), side, company, id); err != nil {
				h.logger.Error("what has settled an invoice", slog.String("side", string(side)), slog.Any("error", err))
			}
		}
		return h.shown(r, side, shown, func(company int64) ([]Credit, error) {
			return h.service.Of(r.Context(), side, company, id)
		})
	}
}

// ForOrder returns what the page of an order says about the advances for it. fresh says that it takes new ones.
func (h *Handler) ForOrder(side Side) func(r *http.Request, id, party int64, fresh bool) any {
	return func(r *http.Request, id, party int64, fresh bool) any {
		shown := Shown{}
		if fresh {
			shown.New = fmt.Sprintf("%s/new?customer_id=%d&sales_order_id=%d", pages{side, true}.path(), party, id)
			if side == Payable {
				shown.New = fmt.Sprintf("%s/new?supplier_id=%d&purchase_order_id=%d", pages{side, true}.path(), party, id)
			}
		}
		return h.shown(r, side, shown, func(company int64) ([]Credit, error) { return h.service.OfOrder(r.Context(), side, company, id) })
	}
}

// shown reads advances for somebody who may see them, or nothing.
func (h *Handler) shown(r *http.Request, side Side, shown Shown, read func(company int64) ([]Credit, error)) any {
	granted, err := h.rbac.Granted(r)
	if err != nil || !slices.Contains(granted, rights[side].view) {
		return nil
	}
	company, _ := shared.CompanyIDFromContext(r.Context())
	if shown.Advances, err = read(company); err != nil {
		h.logger.Error("advances of a record", slog.String("side", string(side)), slog.Any("error", err))
		return nil
	}
	shown.Path, shown.Uses = pages{side, true}.path(), slices.Contains(granted, rights[side].use)
	if !slices.Contains(granted, rights[side].record) {
		shown.New = ""
	}
	return shown
}

// plan changes what an invoice in draft is to use, and goes back to its page with what came of it.
func (h *Handler) plan(w http.ResponseWriter, r *http.Request, side Side, invoice string, use bool) {
	identity, ok := shared.IdentityFromContext(r.Context())
	if !ok {
		shared.WriteHTTPError(w, http.StatusForbidden, "")
		return
	}
	id, _ := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	invoiceID, err := strconv.ParseInt(invoice, 10, 64)
	if err != nil {
		shared.WriteHTTPError(w, http.StatusNotFound, "")
		return
	}
	said := shared.FlashMessage{Kind: "success", Message: "Uang muka dipakai saat faktur ini diposting / The advance is used when this invoice is posted"}
	if use {
		err = h.service.Plan(r.Context(), side, identity.CompanyID, identity.UserID, id, invoiceID, r.PostFormValue("amount"), r.PostFormValue("note"))
	} else {
		said.Message = "Uang muka tidak lagi dipakai saat faktur ini diposting / The advance is not used any more when this invoice is posted"
		err = h.service.Unplan(r.Context(), side, identity.CompanyID, identity.UserID, id, invoiceID)
	}
	if err != nil {
		h.logger.Warn("plan an advance", slog.String("side", string(side)), slog.Int64("payment", id), slog.Any("error", err))
		said = shared.FlashMessage{Kind: "error", Message: shared.UserSafeMessage(err)}
	}
	if sess := shared.SessionFromContext(r.Context()); sess != nil {
		sess.AddFlash(said)
	}
	http.Redirect(w, r, fmt.Sprintf("/finance/%s/invoices/%d", side, invoiceID), http.StatusSeeOther)
}

// Records says of which sides the viewer may record advances.
func (h *Handler) Records(r *http.Request) (customers, suppliers bool) {
	granted, err := h.rbac.Granted(r)
	if err != nil {
		h.logger.Error("permissions for advances", slog.Any("error", err))
	}
	return slices.Contains(granted, rights[Receivable].record), slices.Contains(granted, rights[Payable].record)
}
