package connectors

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"
	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

// adminService is the part of *Service the settings handler uses.
type adminService interface {
	ListConnections(ctx context.Context, companyID int64) ([]Connection, error)
	CreateConnection(ctx context.Context, params CreateConnectionParams) (Connection, error)
	UpdateConnectionStatus(ctx context.Context, companyID int64, connectionID int64, status string) (Connection, error)
	ProviderRegistered(key string) bool
}

// Input limits for connection creation. Some providers need several keys, or a private
// one, in one secret.
const (
	maxConnectionNameRunes   = 100
	maxConnectionSecretBytes = 8000
)

type AdminHandler struct {
	service   adminService
	logger    *slog.Logger
	templates *view.Engine
	csrf      *shared.CSRFManager
	rbac      rbac.Middleware
	publicURL string
	// operations are nil in tests of the list.
	operations *Operations
	rules      SignInRules
	shops      ShopSettings
	messages   MessageSettings
	carriers   CarrierSettings
}

func NewAdminHandler(service *Service, logger *slog.Logger, templates *view.Engine, csrf *shared.CSRFManager, rbacMiddleware rbac.Middleware) *AdminHandler {
	return &AdminHandler{
		service:   service,
		logger:    logger,
		templates: templates,
		csrf:      csrf,
		rbac:      rbacMiddleware,
	}
}

func (h *AdminHandler) MountSettingsRoutes(r chi.Router) {
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			sess := shared.SessionFromContext(r.Context())
			if sess == nil || sess.User() == "" {
				http.Redirect(w, r, "/auth/login", http.StatusSeeOther)
				return
			}
			next.ServeHTTP(w, r)
		})
	})

	r.With(h.rbac.RequireAny(shared.PermOrgView, shared.PermOrgEdit)).Get("/", h.handleList)
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAny(shared.PermOrgEdit))
		r.Post("/", h.handleCreate)
		r.Post("/{id}/status", h.handleUpdateStatus)
	})
	if h.operations != nil {
		h.mountOperations(r)
	}
}

// CatalogView is a catalog entry as rendered on the settings page.
// Available is true only when the entry's adapter is registered in the live
// registry. Connections counts the company's connections for this provider,
// and Connected is true when at least one of them is not disabled.
type CatalogView struct {
	CatalogEntry
	Available   bool
	Connections int
	Connected   bool
}

// ConnectionView is a connection as rendered on the settings page.
type ConnectionView struct {
	Connection
	Callback string // where the provider sends its notices, if it does
	SignIn   string // the link with which people sign in, and
	Return   string // where the provider sends them back to
}

func (h *AdminHandler) connectionViews(connections []Connection) []ConnectionView {
	views := make([]ConnectionView, len(connections))
	for i, c := range connections {
		views[i].Connection = c
		entry, _ := LookupCatalog(c.Provider)
		if entry.Callbacks {
			views[i].Callback = fmt.Sprintf("%s/webhooks/connectors/%d/%d", h.publicURL, c.CompanyID, c.ID)
		}
		if entry.SignIn {
			views[i].SignIn = fmt.Sprintf("%s/auth/provider/%d", h.publicURL, c.ID)
			views[i].Return = views[i].SignIn + "/return"
		}
	}
	return views
}

// SetPublicURL is the address of the application on the internet.
func (h *AdminHandler) SetPublicURL(url string) { h.publicURL = strings.TrimRight(url, "/") }

// available reports whether the company can connect a provider.
func (h *AdminHandler) available(entry CatalogEntry) bool {
	return h.service.ProviderRegistered(entry.Key) && (!entry.SignIn || h.publicURL != "")
}

func (h *AdminHandler) catalogViews(connections []Connection) []CatalogView {
	views := make([]CatalogView, 0, len(Catalog))
	for _, entry := range Catalog {
		v := CatalogView{
			CatalogEntry: entry,
			Available:    h.available(entry),
		}
		if entry.Quiet && !v.Available {
			continue
		}
		for _, conn := range connections {
			if !strings.EqualFold(strings.TrimSpace(conn.Provider), entry.Key) {
				continue
			}
			v.Connections++
			if conn.Status != StatusDisabled {
				v.Connected = true
			}
		}
		views = append(views, v)
	}
	return views
}

// canManage reports whether the current user may create or toggle
// connections (org.edit). Lookup failures render the page read-only.
func (h *AdminHandler) canManage(r *http.Request) bool { return h.holds(r, shared.PermOrgEdit) }

func (h *AdminHandler) holds(r *http.Request, permissions ...string) bool {
	perms, err := h.rbac.Granted(r)
	if err != nil {
		return false
	}
	for _, perm := range perms {
		if slices.ContainsFunc(permissions, func(one string) bool { return strings.EqualFold(strings.TrimSpace(perm), one) }) {
			return true
		}
	}
	return false
}

// sessionCompanyID returns the active company from the session, or false
// when it is missing or not a positive integer.
func sessionCompanyID(sess *shared.Session) (int64, bool) {
	if sess == nil {
		return 0, false
	}
	companyID, err := strconv.ParseInt(strings.TrimSpace(sess.Get("company_id")), 10, 64)
	if err != nil || companyID <= 0 {
		return 0, false
	}
	return companyID, true
}

func (h *AdminHandler) handleList(w http.ResponseWriter, r *http.Request) {
	sess := shared.SessionFromContext(r.Context())
	companyID, ok := sessionCompanyID(sess)
	if !ok {
		h.logger.Error("no active company selected")
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}

	connections, err := h.service.ListConnections(r.Context(), companyID)
	if err != nil {
		h.logger.Error("list connections", slog.Any("error", err))
		http.Error(w, "Failed to load connections", http.StatusInternalServerError)
		return
	}

	var csrfToken string
	if h.csrf != nil {
		csrfToken, _ = h.csrf.EnsureToken(r.Context(), sess)
	}

	var parked []sqlc.ParkedEventsRow
	if h.operations != nil {
		if parked, err = h.operations.Parked(r.Context(), companyID); err != nil {
			h.logger.Error("list parked events", slog.Any("error", err))
			http.Error(w, "Failed to load connections", http.StatusInternalServerError)
			return
		}
	}

	catalog := h.catalogViews(connections)
	canManage := h.canManage(r)
	// ?provider=<key> (from a card link) preselects an available provider.
	var selected string
	if entry, ok := LookupCatalog(r.URL.Query().Get("provider")); ok && h.available(entry) {
		selected = entry.Key
	}

	_ = h.templates.Render(w, "pages/integrations.html", view.TemplateData{
		Title:       "Integrations",
		CurrentPath: "/settings/integrations",
		CSRFToken:   csrfToken,
		Data: map[string]any{
			"Connections":      h.connectionViews(connections),
			"Catalog":          catalog,
			"CanManage":        canManage,
			"SelectedProvider": selected,
			"Parked":           parked,
			"Detailed":         h.operations != nil,
		},
		Flash: sess.PopFlash(),
	})
}

func (h *AdminHandler) createFailed(w http.ResponseWriter, r *http.Request, sess *shared.Session, message string) {
	sess.AddFlash(shared.FlashMessage{Kind: "error", Message: message})
	http.Redirect(w, r, "/settings/integrations", http.StatusSeeOther)
}

func (h *AdminHandler) handleCreate(w http.ResponseWriter, r *http.Request) {
	sess := shared.SessionFromContext(r.Context())
	companyID, ok := sessionCompanyID(sess)
	if !ok {
		shared.WriteHTTPError(w, http.StatusForbidden, "")
		return
	}

	provider := strings.ToLower(strings.TrimSpace(r.FormValue("provider")))
	connType := strings.ToLower(strings.TrimSpace(r.FormValue("type")))
	name := strings.TrimSpace(r.FormValue("name"))
	secret := strings.TrimSpace(r.FormValue("secret"))

	if provider == "" || name == "" || secret == "" {
		h.createFailed(w, r, sess, "All fields are required")
		return
	}
	entry, ok := LookupCatalog(provider)
	if !ok || (connType != "" && connType != entry.Type) {
		h.createFailed(w, r, sess, "Unknown integration provider")
		return
	}
	if !h.available(entry) {
		h.createFailed(w, r, sess, "This integration is not available")
		return
	}
	if utf8.RuneCountInString(name) > maxConnectionNameRunes {
		h.createFailed(w, r, sess, fmt.Sprintf("Name must be at most %d characters", maxConnectionNameRunes))
		return
	}
	if len(secret) > maxConnectionSecretBytes {
		h.createFailed(w, r, sess, fmt.Sprintf("Secret must be at most %d characters", maxConnectionSecretBytes))
		return
	}

	_, err := h.service.CreateConnection(r.Context(), CreateConnectionParams{
		CompanyID:       companyID,
		Provider:        entry.Key,
		Type:            entry.Type,
		Name:            name,
		SecretPlaintext: secret,
	})

	switch {
	case errors.Is(err, ErrUnknownProvider):
		h.createFailed(w, r, sess, "This integration is not available")
		return
	case err != nil:
		h.logger.Error("create connection", slog.String("provider", entry.Key), slog.Any("error", err))
		h.createFailed(w, r, sess, "Failed to create connection")
		return
	}

	sess.AddFlash(shared.FlashMessage{Kind: "success", Message: "Connection created successfully"})
	http.Redirect(w, r, "/settings/integrations", http.StatusSeeOther)
}

func (h *AdminHandler) handleUpdateStatus(w http.ResponseWriter, r *http.Request) {
	sess := shared.SessionFromContext(r.Context())
	companyID, ok := sessionCompanyID(sess)
	if !ok {
		shared.WriteHTTPError(w, http.StatusForbidden, "")
		return
	}

	idStr := chi.URLParam(r, "id")
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		http.Error(w, "Invalid ID", http.StatusBadRequest)
		return
	}

	status := strings.TrimSpace(r.FormValue("status"))
	if status != string(StatusHealthy) && status != string(StatusDisabled) {
		http.Error(w, "Status must be healthy or disabled", http.StatusBadRequest)
		return
	}

	conn, err := h.service.UpdateConnectionStatus(r.Context(), companyID, id, status)
	switch {
	case err != nil:
		h.logger.Error("update connection status", slog.Any("error", err))
		sess.AddFlash(shared.FlashMessage{Kind: "error", Message: "Failed to update connection status"})
	case conn.Status == StatusActionRequired:
		sess.AddFlash(shared.FlashMessage{Kind: "error", Message: "Koneksi aktif, tetapi penyedia menolaknya; alasannya ada di tabel / The connection is enabled, but the provider refuses it; the table says why"})
	default:
		sess.AddFlash(shared.FlashMessage{Kind: "success", Message: "Connection status updated"})
	}

	page := "/settings/integrations"
	if h.operations != nil && r.PostFormValue("back") == "detail" {
		page = fmt.Sprintf("%s/%d", page, id)
	}
	http.Redirect(w, r, page, http.StatusSeeOther)
}
