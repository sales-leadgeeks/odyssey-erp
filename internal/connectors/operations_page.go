package connectors

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

// SignInRules says who has to sign in with an identity provider, on the page of its connection.
type SignInRules interface {
	Show(ctx context.Context, companyID, connectionID int64) (any, error)
	Mount(r chi.Router)
}

// SetSignInRules adds them. It has to be called before the routes are registered.
func (h *AdminHandler) SetSignInRules(rules SignInRules) { h.rules = rules }

// ShopSettings is what a company lets a shop do, on the page of its connection.
type ShopSettings interface {
	// Show returns what the page shows. typed is what somebody has just typed, if that was refused.
	Show(ctx context.Context, companyID, connectionID int64, typed url.Values) (any, error)
	Save(ctx context.Context, companyID, actorID, connectionID int64, form url.Values) error
	// Resume ends the pause that a shop is given after a failure.
	Resume(ctx context.Context, companyID, actorID, connectionID int64) error
}

// SetShops adds them. It has to be called before the routes are registered.
func (h *AdminHandler) SetShops(shops ShopSettings) { h.shops = shops }

// MessageSettings is what a company has said about a connection through which messages go to phones, on its page.
type MessageSettings interface {
	// Show returns what the page shows. manages says that whoever looks may change it. typed is as for ShopSettings.
	Show(ctx context.Context, companyID, connectionID int64, manages bool, typed url.Values) (any, error)
	Save(ctx context.Context, companyID, actorID, connectionID int64, form url.Values) error
	// Fetch asks the provider for the texts that it has approved.
	Fetch(ctx context.Context, companyID, connectionID int64) error
}

// SetMessages adds them. It has to be called before the routes are registered.
func (h *AdminHandler) SetMessages(messages MessageSettings) { h.messages = messages }

// CarrierSettings is what a company lets the interface of a carrier do, on the page of its connection.
type CarrierSettings interface {
	// Show returns what the page shows. typed is what somebody has just typed, if that was refused.
	Show(ctx context.Context, companyID, connectionID int64, typed url.Values) (any, error)
	Save(ctx context.Context, companyID, actorID, connectionID int64, form url.Values) error
}

// SetCarriers adds them. It has to be called before the routes are registered.
func (h *AdminHandler) SetCarriers(carriers CarrierSettings) { h.carriers = carriers }

// SetOperations adds the page of each connection, and the news that have stopped.
func (h *AdminHandler) SetOperations(operations *Operations) { h.operations = operations }

func (h *AdminHandler) mountOperations(r chi.Router) {
	r.With(h.rbac.RequireAny(shared.PermOrgView, shared.PermOrgEdit)).Get("/{id}", func(w http.ResponseWriter, r *http.Request) {
		h.detail(w, r, http.StatusOK, nil)
	})
	edit := r.With(h.rbac.RequireAny(shared.PermOrgEdit))
	if h.rules != nil {
		h.rules.Mount(edit)
	}
	if h.shops != nil {
		edit.Post("/{id}/shop", h.saveShop)
		edit.Post("/{id}/shop/resume", h.press("Dicoba lagi dalam beberapa menit / It is tried again within some minutes", "id", func(ctx context.Context, companyID, actorID, connectionID, _ int64) error {
			return h.shops.Resume(ctx, companyID, actorID, connectionID)
		}))
	}
	if h.messages != nil {
		edit.Post("/{id}/messages", h.changeMessages("Disimpan / Saved", h.messages.Save))
		edit.Post("/{id}/messages/templates", h.changeMessages("Daftar templat diambil / The list of templates was fetched", func(ctx context.Context, companyID, _, connectionID int64, _ url.Values) error {
			return h.messages.Fetch(ctx, companyID, connectionID)
		}))
	}
	if h.carriers != nil {
		edit.Post("/{id}/carrier", h.saveCarrier)
	}
	edit.Post("/{id}/test", h.test)
	edit.Post("/{id}/secret", h.replaceSecret)
	edit.Post("/{id}/mappings", h.addMapping)
	edit.Post("/{id}/mappings/{mapping}/remove", h.press("Pemetaan dihapus / The mapping was removed", "mapping", h.operations.Unmap))
	edit.Post("/{id}/commands/{command}/repeat", h.press("Dikirim lagi dalam semenit / It is sent again within a minute", "command", h.operations.SendAgain))
	edit.Post("/{id}/commands/{command}/close", h.press("Ditutup / Closed", "command", h.operations.GiveUp))
	news := func(do func(ctx context.Context, companyID, actorID, eventID int64) error) func(ctx context.Context, companyID, actorID, _, eventID int64) error {
		return func(ctx context.Context, companyID, actorID, _, eventID int64) error {
			return do(ctx, companyID, actorID, eventID)
		}
	}
	edit.Post("/events/{event}/repeat", h.press("Dicoba lagi dalam semenit / It is tried again within a minute", "event", news(h.operations.HandleAgain)))
	edit.Post("/events/{event}/close", h.press("Ditutup / Closed", "event", news(h.operations.Leave)))
}

func number(r *http.Request, name string) int64 {
	id, _ := strconv.ParseInt(chi.URLParam(r, name), 10, 64)
	return id
}

// detail shows a connection. shown has what somebody typed and what was wrong with it.
func (h *AdminHandler) detail(w http.ResponseWriter, r *http.Request, status int, shown map[string]any) {
	who, _ := shared.IdentityFromContext(r.Context())
	search := r.URL.Query().Get("q")
	found, err := h.operations.Detail(r.Context(), who.CompanyID, number(r, "id"), search)
	if errors.Is(err, pgx.ErrNoRows) {
		shared.WriteHTTPError(w, http.StatusNotFound, "")
		return
	}
	if err != nil {
		h.logger.ErrorContext(r.Context(), "show a connection", slog.Any("error", err))
		shared.WriteHTTPError(w, http.StatusInternalServerError, "")
		return
	}
	entry, _ := LookupCatalog(found.Connection.Provider)
	data := map[string]any{
		"Connection": h.connectionViews([]Connection{found.Connection})[0], "Provider": entry, "Detail": found, "CanManage": h.canManage(r),
		"Maps": entry.Type == MarketplaceType, "Kinds": MappedKinds, "Search": search, "Form": r.PostForm,
	}
	if entry.SignIn && h.rules != nil {
		if data["Rule"], err = h.rules.Show(r.Context(), who.CompanyID, found.Connection.ID); err != nil {
			h.logger.ErrorContext(r.Context(), "show who signs in how", slog.Any("error", err))
			shared.WriteHTTPError(w, http.StatusInternalServerError, "")
			return
		}
	}
	if entry.Type == MarketplaceType && h.shops != nil {
		data["SeesOrders"] = h.holds(r, shared.PermSalesOrderView)
		typed, _ := shown["Typed"].(url.Values)
		if data["Shop"], err = h.shops.Show(r.Context(), who.CompanyID, found.Connection.ID, typed); err != nil {
			h.logger.ErrorContext(r.Context(), "show what a shop may do", slog.Any("error", err))
			shared.WriteHTTPError(w, http.StatusInternalServerError, "")
			return
		}
	}
	if entry.Type == MessagingType && h.messages != nil {
		typed, _ := shown["Typed"].(url.Values)
		if data["Messages"], err = h.messages.Show(r.Context(), who.CompanyID, found.Connection.ID, h.canManage(r), typed); err != nil {
			h.logger.ErrorContext(r.Context(), "show how messages go out", slog.Any("error", err))
			shared.WriteHTTPError(w, http.StatusInternalServerError, "")
			return
		}
	}
	if entry.Type == ShippingType && h.carriers != nil {
		data["SeesLoads"] = h.holds(r, shared.LoadReaders()...)
		typed, _ := shown["Typed"].(url.Values)
		if data["Carrier"], err = h.carriers.Show(r.Context(), who.CompanyID, found.Connection.ID, typed); err != nil {
			h.logger.ErrorContext(r.Context(), "show what a carrier may do", slog.Any("error", err))
			shared.WriteHTTPError(w, http.StatusInternalServerError, "")
			return
		}
	}
	for name, value := range shown {
		data[name] = value
	}
	var flash *shared.FlashMessage
	if sess := shared.SessionFromContext(r.Context()); sess != nil {
		flash = sess.PopFlash()
	}
	if err := h.templates.RenderStatus(w, "pages/integration.html", view.TemplateData{Title: found.Connection.Name, CSRFToken: shared.CSRFTokenFromContext(r.Context()), Flash: flash, CurrentPath: "/settings/integrations", Data: data}, status); err != nil {
		h.logger.ErrorContext(r.Context(), "render a connection", slog.Any("error", err))
	}
}

// changeMessages does something to a connection through which messages go out.
func (h *AdminHandler) changeMessages(message string, do func(ctx context.Context, companyID, actorID, connectionID int64, form url.Values) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		who, _ := shared.IdentityFromContext(r.Context())
		id := number(r, "id")
		conn, err := h.operations.service.repo.GetConnection(r.Context(), who.CompanyID, id)
		if entry, _ := LookupCatalog(conn.Provider); err == nil && entry.Type != MessagingType {
			err = ErrNothingToDo
		}
		if err == nil {
			err = do(r.Context(), who.CompanyID, who.UserID, id, r.PostForm)
		}
		if err != nil {
			shown := map[string]any{}
			if r.PostForm.Has("month_limit") {
				shown["Typed"] = r.PostForm
			}
			h.refusedWith(w, r, err, shown)
			return
		}
		h.done(w, r, "success", message)
	}
}

func (h *AdminHandler) saveShop(w http.ResponseWriter, r *http.Request) {
	h.save(w, r, MarketplaceType, h.shops.Save)
}

func (h *AdminHandler) saveCarrier(w http.ResponseWriter, r *http.Request) {
	h.save(w, r, ShippingType, h.carriers.Save)
}

// save stores the settings of a connection of a type.
func (h *AdminHandler) save(w http.ResponseWriter, r *http.Request, kind string, store func(ctx context.Context, companyID, actorID, connectionID int64, form url.Values) error) {
	who, _ := shared.IdentityFromContext(r.Context())
	id := number(r, "id")
	conn, err := h.operations.service.repo.GetConnection(r.Context(), who.CompanyID, id)
	if entry, _ := LookupCatalog(conn.Provider); err == nil && entry.Type != kind {
		err = ErrNothingToDo
	}
	if err == nil {
		err = store(r.Context(), who.CompanyID, who.UserID, id, r.PostForm)
	}
	if err != nil {
		h.refusedWith(w, r, err, map[string]any{"Typed": r.PostForm})
		return
	}
	h.done(w, r, "success", "Disimpan / Saved")
}

func (h *AdminHandler) refused(w http.ResponseWriter, r *http.Request, err error) {
	h.refusedWith(w, r, err, map[string]any{})
}

func (h *AdminHandler) refusedWith(w http.ResponseWriter, r *http.Request, err error, shown map[string]any) {
	if errors.Is(err, pgx.ErrNoRows) {
		shared.WriteHTTPError(w, http.StatusNotFound, "")
		return
	}
	h.logger.WarnContext(r.Context(), "change a connection", slog.String("path", r.URL.Path), slog.Any("error", err))
	shown["Problem"] = shared.UserMessage(err)
	h.detail(w, r, http.StatusUnprocessableEntity, shown)
}

func (h *AdminHandler) done(w http.ResponseWriter, r *http.Request, kind, message string) {
	if sess := shared.SessionFromContext(r.Context()); sess != nil {
		sess.AddFlash(shared.FlashMessage{Kind: kind, Message: message})
	}
	page := "/settings/integrations"
	if id := number(r, "id"); id > 0 {
		page = fmt.Sprintf("%s/%d", page, id)
	}
	http.Redirect(w, r, page, http.StatusSeeOther)
}

func (h *AdminHandler) test(w http.ResponseWriter, r *http.Request) {
	who, _ := shared.IdentityFromContext(r.Context())
	problem, err := h.operations.Test(r.Context(), who.CompanyID, number(r, "id"))
	switch {
	case err != nil:
		h.refused(w, r, err)
	case problem != "":
		h.detail(w, r, http.StatusOK, map[string]any{"Problem": "Koneksi ini tidak bekerja. Kata penyedia: / This connection does not work. The provider says:", "Said": problem})
	default:
		h.done(w, r, "success", "Koneksi ini bekerja / This connection works")
	}
}

func (h *AdminHandler) replaceSecret(w http.ResponseWriter, r *http.Request) {
	who, _ := shared.IdentityFromContext(r.Context())
	anyway := r.PostFormValue("anyway") != ""
	refusal, err := h.operations.ReplaceSecret(r.Context(), who.CompanyID, number(r, "id"), r.PostFormValue("secret"), anyway)
	switch {
	case err != nil:
		h.refused(w, r, err)
	case refusal != "" && !anyway:
		h.detail(w, r, http.StatusUnprocessableEntity, map[string]any{"Problem": "Rahasia ini tidak disimpan. Kata penyedia: / This secret was not stored. The provider says:", "Said": refusal})
	case refusal != "":
		h.done(w, r, "warning", "Disimpan, tetapi penyedia belum menerimanya / Stored, but the provider does not take it yet")
	default:
		h.done(w, r, "success", "Rahasia diganti, dan penyedia menerimanya / The secret was replaced, and the provider takes it")
	}
}

func (h *AdminHandler) addMapping(w http.ResponseWriter, r *http.Request) {
	who, _ := shared.IdentityFromContext(r.Context())
	if err := h.operations.Map(r.Context(), who.CompanyID, who.UserID, number(r, "id"), r.PostFormValue("kind"), r.PostFormValue("code"), r.PostFormValue("remote")); err != nil {
		h.refused(w, r, err)
		return
	}
	h.done(w, r, "success", "Dipetakan / Mapped")
}

// press does something to a record of a connection that needs nothing else to be said.
func (h *AdminHandler) press(message, record string, do func(ctx context.Context, companyID, actorID, connectionID, id int64) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		who, _ := shared.IdentityFromContext(r.Context())
		if err := do(r.Context(), who.CompanyID, who.UserID, number(r, "id"), number(r, record)); err != nil {
			h.logger.WarnContext(r.Context(), "press a button of a connection", slog.String("path", r.URL.Path), slog.Any("error", err))
			h.done(w, r, "danger", shared.UserMessage(err))
			return
		}
		h.done(w, r, "success", message)
	}
}
