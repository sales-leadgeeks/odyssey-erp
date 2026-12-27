package freight

import (
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/masterdata/choices"
	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

// Pages serves freight charges, and what an order has cost altogether.
type Pages struct {
	logger    *slog.Logger
	charges   *Charges
	rbac      rbac.Middleware
	templates *view.Engine
	csrf      *shared.CSRFManager
	offers    func(route string) bool
	bill      Bill
}

// Bill answers a request for the supplier invoice of one or several charges. The first is the one on whose page it was made.
type Bill func(w http.ResponseWriter, r *http.Request, charges []int64)

// NewPages builds the handler. offers says which routes the release profile serves, and bill makes the supplier invoice of
// a charge.
func NewPages(logger *slog.Logger, charges *Charges, middleware rbac.Middleware, templates *view.Engine, csrf *shared.CSRFManager, offers func(route string) bool, bill Bill) *Pages {
	return &Pages{logger: logger, charges: charges, rbac: middleware, templates: templates, csrf: csrf, offers: offers, bill: bill}
}

// MountRoutes registers the routes. Who prepares a charge does not post it: that takes the permission to post to the ledger.
func (h *Pages) MountRoutes(r chi.Router) {
	view, manage := r.With(h.rbac.RequireAny(shared.PermLogisticsFreightView, shared.PermLogisticsFreightManage)), r.With(h.rbac.RequireAny(shared.PermLogisticsFreightManage))
	view.Get("/logistics/freight", h.list)
	manage.Get("/logistics/freight/new", h.form)
	manage.Post("/logistics/freight/new", h.save)
	view.Get("/logistics/freight/{id}", h.show)
	manage.Get("/logistics/freight/{id}/edit", h.form)
	manage.Post("/logistics/freight/{id}/edit", h.save)
	step := func(r chi.Router, name, done string, do func(r *http.Request, by Actor, id int64, seen string) error) {
		r.Post("/logistics/freight/{id}/"+name, func(w http.ResponseWriter, r *http.Request) {
			id, seen := shared.FormID(chi.URLParam(r, "id")), r.PostFormValue("version")
			h.outcome(w, r, pathOf(id), done, do(r, actorOf(r), id, seen))
		})
	}
	step(manage, "cancel", "Biaya dikesampingkan / The charge was set aside", func(r *http.Request, by Actor, id int64, seen string) error {
		return h.charges.SetAside(r.Context(), by, id, seen, r.PostFormValue("reason"))
	})
	step(manage, "reopen", "Biaya dibuka lagi / The charge is open again", func(r *http.Request, by Actor, id int64, seen string) error {
		return h.charges.TakeUp(r.Context(), by, id, seen)
	})
	ledger := view.With(h.rbac.RequireAny(shared.PermFinanceGLEdit))
	step(ledger, "post", "Biaya dibukukan / The charge was posted", func(r *http.Request, by Actor, id int64, seen string) error {
		return h.charges.Post(r.Context(), by, id, seen)
	})
	step(ledger, "undo", "Pembukuan ditarik kembali / The posting was undone", func(r *http.Request, by Actor, id int64, seen string) error {
		return h.charges.Undo(r.Context(), by, id, seen, r.PostFormValue("reason"))
	})
	r.With(h.rbac.RequireAny("finance.ap.create")).Post("/logistics/freight/{id}/invoice", func(w http.ResponseWriter, r *http.Request) {
		charges := []int64{shared.FormID(chi.URLParam(r, "id"))}
		_ = r.PostFormValue("") // reads the form
		for _, other := range r.PostForm["charge_id"] {
			charges = append(charges, shared.FormID(other))
		}
		h.bill(w, r, charges)
	})
	r.With(h.rbac.RequireAny("procurement.view")).Get("/procurement/pos/{id}/trace", h.trace)
}

func actorOf(r *http.Request) Actor {
	identity, _ := shared.IdentityFromContext(r.Context())
	return Actor{UserID: identity.UserID, CompanyID: identity.CompanyID}
}

func pathOf(id int64) string { return "/logistics/freight/" + strconv.FormatInt(id, 10) }

func text(r *http.Request, name string) string { return strings.TrimSpace(r.PostFormValue(name)) }

func (h *Pages) can(r *http.Request) map[string]bool {
	granted, err := h.rbac.Granted(r)
	if err != nil {
		h.logger.ErrorContext(r.Context(), "freight permissions", slog.Any("error", err))
	}
	can := map[string]bool{}
	for name, permissions := range map[string][]string{
		"Manage": {shared.PermLogisticsFreightManage}, "Post": {shared.PermFinanceGLEdit}, "Bill": {"finance.ap.create"}, "Ledger": {shared.PermFinanceGLView, shared.PermFinanceGLEdit},
		"Freight": {shared.PermLogisticsFreightView, shared.PermLogisticsFreightManage}, "Payables": {"finance.ap.view"}, "Mapping": {shared.PermFinanceGLEdit}, "Trips": shared.TripReaders(),
		"Transfers": shared.TransferReaders(), "Loads": shared.LoadReaders(), "Orders": {"procurement.view"},
	} {
		can[name] = slices.ContainsFunc(permissions, func(p string) bool {
			return slices.ContainsFunc(granted, func(g string) bool { return strings.EqualFold(g, p) })
		})
	}
	return can
}

func (h *Pages) render(w http.ResponseWriter, r *http.Request, status int, page, title string, data map[string]any) {
	sess := shared.SessionFromContext(r.Context())
	token, _ := h.csrf.EnsureToken(r.Context(), sess)
	var flash *shared.FlashMessage
	if sess != nil {
		flash = sess.PopFlash()
	}
	data["Can"] = h.can(r)
	if err := h.templates.RenderStatus(w, page, view.TemplateData{Title: title, CSRFToken: token, Flash: flash, CurrentPath: r.URL.Path, Data: data}, status); err != nil {
		h.logger.ErrorContext(r.Context(), "render freight", slog.Any("error", err))
	}
}

func (h *Pages) fail(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, ErrChargeNotFound) {
		shared.WriteHTTPError(w, http.StatusNotFound, "")
		return
	}
	h.logger.ErrorContext(r.Context(), "freight", slog.String("path", r.URL.Path), slog.Any("error", err))
	shared.WriteHTTPError(w, http.StatusInternalServerError, "")
}

// outcome goes to a page with what happened.
func (h *Pages) outcome(w http.ResponseWriter, r *http.Request, path, done string, err error) {
	if errors.Is(err, ErrChargeNotFound) {
		shared.WriteHTTPError(w, http.StatusNotFound, "")
		return
	}
	message := shared.FlashMessage{Kind: "success", Message: done}
	if err != nil {
		h.logger.WarnContext(r.Context(), "freight: refused", slog.String("path", r.URL.Path), slog.Any("error", err))
		message = shared.FlashMessage{Kind: "danger", Message: shared.UserMessage(err)}
	}
	if sess := shared.SessionFromContext(r.Context()); sess != nil {
		sess.AddFlash(message)
	}
	http.Redirect(w, r, path, http.StatusSeeOther)
}

func (h *Pages) list(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	stage, page := query.Get("status"), 1
	if !slices.Contains(Stages, stage) {
		stage = ""
	}
	if n, err := strconv.Atoi(query.Get("page")); err == nil {
		page = min(max(n, 1), 100000)
	}
	list, more, err := h.charges.List(r.Context(), actorOf(r).CompanyID, stage, query.Get("q"), page)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	data := map[string]any{"Charges": list, "Status": stage, "Search": query.Get("q"), "Statuses": Stages}
	if page > 1 {
		data["Before"] = page - 1
	}
	if more {
		data["After"] = page + 1
	}
	h.render(w, r, http.StatusOK, "pages/logistics/freight_charges.html", "Biaya pengiriman / Freight charges", data)
}

func (h *Pages) show(w http.ResponseWriter, r *http.Request) {
	ctx, company := r.Context(), actorOf(r).CompanyID
	c, err := h.charges.Get(ctx, company, shared.FormID(chi.URLParam(r, "id")))
	if err != nil {
		h.fail(w, r, err)
		return
	}
	data := map[string]any{"C": c, "Due": shared.BusinessToday().AddDate(0, 0, 30)}
	base, err := choices.NewService(h.charges.pool).BaseCurrency(ctx, company)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	data["BaseCurrency"] = base
	shares, waits := h.charges.Shares(ctx, c, company)
	data["Shares"] = shares
	if c.Is(FreightChargeStatusCalculated) && waits == nil {
		waits = h.charges.Ready(ctx, company, c)
	}
	if waits != nil {
		h.logger.InfoContext(ctx, "freight waits", slog.Int64("charge", c.ID), slog.Any("error", waits))
		data["Waits"] = shared.UserMessage(waits)
	}
	if data["SameBill"], data["SameNumber"], err = h.charges.SameBill(ctx, company, c); err != nil {
		h.fail(w, r, err)
		return
	}
	for name, get := range map[string]func() (any, error){
		"History": func() (any, error) { return h.charges.History(ctx, company, c.ID) },
		"Journals": func() (any, error) {
			if !h.can(r)["Ledger"] {
				return nil, nil
			}
			return h.charges.Journals(ctx, company, c)
		},
		"Others": func() (any, error) {
			if c.Stage() != "ACCRUED" || c.SupplierID == 0 {
				return nil, nil
			}
			return h.charges.ToBillWith(ctx, company, c)
		},
	} {
		if data[name], err = get(); err != nil {
			h.fail(w, r, err)
			return
		}
	}
	h.render(w, r, http.StatusOK, "pages/logistics/freight_charge.html", c.Number, data)
}

func (h *Pages) form(w http.ResponseWriter, r *http.Request) {
	id := shared.FormID(chi.URLParam(r, "id"))
	values := url.Values{"source": {SourceBill}, "purpose": {ForGoods}, "basis": {ByValue}}
	if id == 0 {
		for _, name := range []string{"goods", "carrier_id", "trip_id", "source", "purpose", "amount", "currency", "notes"} { // links fill the form in
			if given := r.URL.Query()[name]; len(given) > 0 {
				values[name] = given
			}
		}
	} else {
		c, err := h.charges.Get(r.Context(), actorOf(r).CompanyID, id)
		if err == nil && !c.Is(FreightChargeStatusCalculated) {
			h.outcome(w, r, pathOf(id), "", errMovedOn)
			return
		}
		var labels []string
		if err == nil {
			labels, err = h.charges.Labels(r.Context(), actorOf(r).CompanyID, id)
		}
		if err != nil {
			h.fail(w, r, err)
			return
		}
		values = url.Values{"source": {c.Source}, "purpose": {c.Purpose}, "basis": {c.Basis}, "carrier_id": {strconv.FormatInt(c.CarrierID, 10)}, "rate_card_id": {strconv.FormatInt(c.RateCardID, 10)}, "trip_id": {strconv.FormatInt(c.TripID, 10)},
			"amount": {c.Amount}, "currency": {c.Currency}, "tax_pct": {c.TaxPct}, "document_number": {c.Document}, "weight": {c.Weight}, "volume": {c.Volume}, "notes": {c.Notes}, "goods": labels}
		if c.DocumentDate != nil {
			values.Set("document_date", c.DocumentDate.Format(time.DateOnly))
		}
	}
	h.showForm(w, r, values, nil)
}

func (h *Pages) showForm(w http.ResponseWriter, r *http.Request, values url.Values, problem error) {
	ctx, company, id := r.Context(), actorOf(r).CompanyID, shared.FormID(chi.URLParam(r, "id"))
	offers := choices.NewService(h.charges.pool)
	data := map[string]any{"Form": values, "ID": id, "Sources": Sources, "Purposes": Purposes, "Bases": Bases}
	status := http.StatusOK
	if problem != nil {
		status, data["Problem"] = http.StatusBadRequest, shared.UserMessage(problem)
	}
	for name, get := range map[string]func() (any, error){
		"Carriers":     func() (any, error) { return h.charges.Carriers(ctx, company) },
		"Cards":        func() (any, error) { return h.charges.Cards(ctx, company) },
		"Trips":        func() (any, error) { return h.charges.OpenTrips(ctx, company, id) },
		"Goods":        func() (any, error) { return h.charges.Goods(ctx, company, values["goods"]) },
		"Taxes":        func() (any, error) { return offers.Taxes(ctx) },
		"BaseCurrency": func() (any, error) { return offers.BaseCurrency(ctx, company) },
	} {
		var err error
		if data[name], err = get(); err != nil {
			h.fail(w, r, err)
			return
		}
	}
	h.render(w, r, status, "pages/logistics/freight_form.html", "Biaya pengiriman / Freight charge", data)
}

func (h *Pages) save(w http.ResponseWriter, r *http.Request) {
	id := shared.FormID(chi.URLParam(r, "id"))
	in := Draft{Source: text(r, "source"), Purpose: text(r, "purpose"), Basis: text(r, "basis"), CarrierID: shared.FormID(text(r, "carrier_id")), RateCardID: shared.FormID(text(r, "rate_card_id")), TripID: shared.FormID(text(r, "trip_id")),
		Currency: strings.ToUpper(text(r, "currency")), Document: shared.CleanText(text(r, "document_number"), 100), Goods: append(slices.Clone(r.PostForm["goods"]), strings.FieldsFunc(r.PostFormValue("goods_numbers"), func(c rune) bool { return c == ',' || c == ';' || c == '\n' })...), Notes: shared.CleanText(text(r, "notes"), 1000)}
	err := func() (err error) {
		if in.Source == SourceBill {
			if in.Amount, err = shared.ParseMoneyText(text(r, "amount")); err != nil {
				return err
			}
		}
		for name, value := range map[string]*string{"weight": &in.Weight, "volume": &in.Volume, "tax_pct": &in.TaxPct} {
			if typed := text(r, name); typed != "" {
				if _, err := shared.ParseAmountText(typed); err != nil {
					return err
				}
				*value = typed
			}
		}
		if text(r, "document_date") != "" {
			day, err := shared.DayOr(text(r, "document_date"), time.Time{})
			if err != nil {
				return err
			}
			in.DocumentDate = &day
		}
		ctx := r.Context()
		if id == 0 {
			ctx = shared.OnceOnly(r, "freight charge")
		}
		id, err = h.charges.Save(ctx, actorOf(r), id, in)
		return err
	}()
	switch {
	case errors.Is(err, ErrChargeNotFound), errors.Is(err, shared.ErrSentTwice), errors.Is(err, errMovedOn):
		h.outcome(w, r, "/logistics/freight", "", err)
	case err != nil:
		h.logger.WarnContext(r.Context(), "freight: form refused", slog.Any("error", err))
		h.showForm(w, r, r.PostForm, err)
	default:
		h.saved(w, r, id)
	}
}

// saved leads to the page of a charge, and says when the number of its bill is somewhere else already.
func (h *Pages) saved(w http.ResponseWriter, r *http.Request, id int64) {
	ctx, company := r.Context(), actorOf(r).CompanyID
	c, err := h.charges.Get(ctx, company, id)
	var others []Charge
	var numbers []string
	if err == nil {
		others, numbers, err = h.charges.SameBill(ctx, company, c)
	}
	if err != nil {
		h.logger.WarnContext(ctx, "freight: same bill", slog.Int64("charge", id), slog.Any("error", err))
	}
	for _, other := range others {
		numbers = append(numbers, other.Number)
	}
	if sess := shared.SessionFromContext(ctx); sess != nil && len(numbers) > 0 {
		found := c.Document + ": " + strings.Join(numbers, ", ")
		sess.AddFlash(shared.FlashMessage{Kind: "warning", Message: "Biaya disimpan, tetapi nomor tagihan ini sudah dipakai. " + found + " / The charge was saved, but this bill number is in use already. " + found})
		http.Redirect(w, r, pathOf(id), http.StatusSeeOther)
		return
	}
	h.outcome(w, r, pathOf(id), "Biaya disimpan / The charge was saved", nil)
}
