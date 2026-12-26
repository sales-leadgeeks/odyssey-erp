package connectors

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

const testSecret = "sk_live_DO_NOT_LEAK_4242"

type fakeAdminService struct {
	registered  map[string]bool
	connections []Connection
	createErr   error
	creates     []CreateConnectionParams
	statusSets  int
	statusCalls []statusCall
}

type statusCall struct {
	companyID, id int64
	status        string
}

func (f *fakeAdminService) ListConnections(context.Context, int64) ([]Connection, error) {
	return f.connections, nil
}

func (f *fakeAdminService) CreateConnection(_ context.Context, params CreateConnectionParams) (Connection, error) {
	f.creates = append(f.creates, params)
	if f.createErr != nil {
		return Connection{}, f.createErr
	}
	return Connection{ID: 1, CompanyID: params.CompanyID, Provider: params.Provider}, nil
}

func (f *fakeAdminService) UpdateConnectionStatus(_ context.Context, companyID, id int64, status string) (Connection, error) {
	f.statusSets++
	f.statusCalls = append(f.statusCalls, statusCall{companyID, id, status})
	return Connection{}, nil
}

func (f *fakeAdminService) ProviderRegistered(key string) bool { return f.registered[key] }

type fakePermissions map[int64][]string

func (f fakePermissions) EffectivePermissions(_ context.Context, userID int64) ([]string, error) {
	return f[userID], nil
}

// Users: 1 holds org.edit, 2 holds nothing relevant.
var testPermissions = fakePermissions{1: {shared.PermOrgEdit}, 2: {"org.view"}}

func newTestAdminHandler(t *testing.T, svc *fakeAdminService, logs *bytes.Buffer) http.Handler {
	t.Helper()
	h := &AdminHandler{
		service: svc,
		logger:  slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		rbac:    rbac.Middleware{Service: testPermissions},
	}
	r := chi.NewRouter()
	r.Route("/settings/integrations", h.MountSettingsRoutes)
	return r
}

func sessionRequest(t *testing.T, method, target string, form url.Values, user, company string) (*http.Request, *shared.Session) {
	t.Helper()
	var body *strings.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	} else {
		body = strings.NewReader("")
	}
	req := httptest.NewRequest(method, target, body)
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	sessions := shared.NewSessionManager(nil, "s", "secret", time.Hour, false)
	sess, err := sessions.Load(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if user != "" {
		sess.SetUser(user)
	}
	if company != "" {
		sess.Set("company_id", company)
	}
	return req.WithContext(shared.ContextWithSession(req.Context(), sess)), sess
}

func TestHandleCreate(t *testing.T) {
	registered := map[string]bool{"stripe": true, "oidc": true} // mockpay off: development mode disabled
	valid := url.Values{"provider": {"stripe"}, "type": {"payment"}, "name": {"Stripe live"}, "secret": {testSecret}}
	with := func(key, value string) url.Values {
		form := url.Values{}
		for k, v := range valid {
			form[k] = append([]string(nil), v...)
		}
		form.Set(key, value)
		return form
	}

	tests := []struct {
		name       string
		user       string
		company    string
		form       url.Values
		createErr  error
		wantStatus int
		wantFlash  string // flash kind; "" means no flash expected
		wantCreate *CreateConnectionParams
	}{
		{name: "no permission", user: "2", company: "42", form: valid, wantStatus: http.StatusForbidden},
		{name: "no company", user: "1", company: "", form: valid, wantStatus: http.StatusForbidden},
		{name: "invalid company", user: "1", company: "abc", form: valid, wantStatus: http.StatusForbidden},
		{name: "zero company", user: "1", company: "0", form: valid, wantStatus: http.StatusForbidden},
		{name: "provider not in catalog", user: "1", company: "42", form: with("provider", "paypal"), wantStatus: http.StatusSeeOther, wantFlash: "error"},
		{name: "awss3 in the catalog, but not registered in this profile", user: "1", company: "42", form: with("provider", "awss3"), wantStatus: http.StatusSeeOther, wantFlash: "error"},
		{name: "catalog provider not registered (mockpay, dev mode off)", user: "1", company: "42", form: with("provider", "mockpay"), wantStatus: http.StatusSeeOther, wantFlash: "error"},
		{name: "type does not match catalog", user: "1", company: "42", form: with("type", "shipping"), wantStatus: http.StatusSeeOther, wantFlash: "error"},
		{name: "missing secret", user: "1", company: "42", form: with("secret", "   "), wantStatus: http.StatusSeeOther, wantFlash: "error"},
		{name: "name too long", user: "1", company: "42", form: with("name", strings.Repeat("n", maxConnectionNameRunes+1)), wantStatus: http.StatusSeeOther, wantFlash: "error"},
		{name: "secret too long", user: "1", company: "42", form: with("secret", testSecret+strings.Repeat("x", maxConnectionSecretBytes)), wantStatus: http.StatusSeeOther, wantFlash: "error"},
		{
			name: "valid", user: "1", company: "42", form: valid, wantStatus: http.StatusSeeOther, wantFlash: "success",
			wantCreate: &CreateConnectionParams{CompanyID: 42, Provider: "stripe", Type: "payment", Name: "Stripe live", SecretPlaintext: testSecret},
		},
		{
			name: "valid with display-cased provider, derived type, padded input", user: "1", company: "42",
			form:       url.Values{"provider": {"  STRIPE "}, "name": {"  Stripe live  "}, "secret": {" " + testSecret + " "}},
			wantStatus: http.StatusSeeOther, wantFlash: "success",
			wantCreate: &CreateConnectionParams{CompanyID: 42, Provider: "stripe", Type: "payment", Name: "Stripe live", SecretPlaintext: testSecret},
		},
		{name: "nobody can come back from a sign-in without the address of the application", user: "1", company: "42", form: url.Values{"provider": {"oidc"}, "name": {"SSO"}, "secret": {testSecret}}, wantStatus: http.StatusSeeOther, wantFlash: "error"},
		{
			name: "service reports unknown provider", user: "1", company: "42", form: valid, createErr: ErrUnknownProvider,
			wantStatus: http.StatusSeeOther, wantFlash: "error",
			wantCreate: &CreateConnectionParams{CompanyID: 42, Provider: "stripe", Type: "payment", Name: "Stripe live", SecretPlaintext: testSecret},
		},
		{
			name: "service failure is logged without the secret", user: "1", company: "42", form: valid, createErr: errors.New("insert failed"),
			wantStatus: http.StatusSeeOther, wantFlash: "error",
			wantCreate: &CreateConnectionParams{CompanyID: 42, Provider: "stripe", Type: "payment", Name: "Stripe live", SecretPlaintext: testSecret},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			svc := &fakeAdminService{registered: registered, createErr: tc.createErr}
			var logs bytes.Buffer
			handler := newTestAdminHandler(t, svc, &logs)
			req, sess := sessionRequest(t, http.MethodPost, "/settings/integrations/", tc.form, tc.user, tc.company)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)

			if rec.Code != tc.wantStatus {
				t.Fatalf("status=%d, want %d (body %q)", rec.Code, tc.wantStatus, rec.Body.String())
			}
			flash := sess.PopFlash()
			switch {
			case tc.wantFlash == "" && flash != nil:
				t.Fatalf("unexpected flash %#v", flash)
			case tc.wantFlash != "" && (flash == nil || flash.Kind != tc.wantFlash):
				t.Fatalf("flash=%#v, want kind %q", flash, tc.wantFlash)
			}
			if tc.wantCreate == nil {
				if len(svc.creates) != 0 {
					t.Fatalf("service called %d times, want none", len(svc.creates))
				}
			} else if len(svc.creates) != 1 || svc.creates[0] != *tc.wantCreate {
				t.Fatalf("service calls=%#v, want %#v", svc.creates, *tc.wantCreate)
			}
			if strings.Contains(logs.String(), testSecret) {
				t.Fatalf("secret leaked into logs: %s", logs.String())
			}
			if flash != nil && strings.Contains(flash.Message, testSecret) {
				t.Fatalf("secret leaked into flash: %q", flash.Message)
			}
			if strings.Contains(rec.Body.String(), testSecret) || strings.Contains(rec.Header().Get("Location"), testSecret) {
				t.Fatal("secret leaked into the response")
			}
		})
	}
}

func TestHandleUpdateStatus(t *testing.T) {
	tests := []struct {
		name      string
		user      string
		company   string
		path      string
		status    string
		wantCode  int
		wantCall  *statusCall
		wantFlash string
	}{
		{name: "no org.edit", user: "2", company: "42", path: "7", status: "healthy", wantCode: http.StatusForbidden},
		{name: "no company", user: "1", company: "", path: "7", status: "healthy", wantCode: http.StatusForbidden},
		{name: "invalid company", user: "1", company: "abc", path: "7", status: "healthy", wantCode: http.StatusForbidden},
		{name: "zero company", user: "1", company: "0", path: "7", status: "healthy", wantCode: http.StatusForbidden},
		{name: "bad id", user: "1", company: "42", path: "x", status: "healthy", wantCode: http.StatusBadRequest},
		{name: "empty status", user: "1", company: "42", path: "7", status: "", wantCode: http.StatusBadRequest},
		{name: "unsupported status", user: "1", company: "42", path: "7", status: "degraded", wantCode: http.StatusBadRequest},
		{name: "healthy", user: "1", company: "42", path: "7", status: "healthy", wantCode: http.StatusSeeOther, wantFlash: "success", wantCall: &statusCall{42, 7, "healthy"}},
		{name: "disabled", user: "1", company: "43", path: "9", status: "disabled", wantCode: http.StatusSeeOther, wantFlash: "success", wantCall: &statusCall{43, 9, "disabled"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			svc := &fakeAdminService{}
			var logs bytes.Buffer
			handler := newTestAdminHandler(t, svc, &logs)
			req, sess := sessionRequest(t, http.MethodPost, "/settings/integrations/"+tc.path+"/status", url.Values{"status": {tc.status}}, tc.user, tc.company)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != tc.wantCode {
				t.Fatalf("status=%d, want %d", rec.Code, tc.wantCode)
			}
			if tc.wantCall == nil {
				if len(svc.statusCalls) != 0 {
					t.Fatalf("service called: %#v", svc.statusCalls)
				}
				return
			}
			if len(svc.statusCalls) != 1 || svc.statusCalls[0] != *tc.wantCall {
				t.Fatalf("calls=%#v, want %#v", svc.statusCalls, *tc.wantCall)
			}
			if f := sess.PopFlash(); f == nil || f.Kind != tc.wantFlash {
				t.Fatalf("flash=%#v, want %q", f, tc.wantFlash)
			}
		})
	}
}

func TestSettingsRoutesRedirectAnonymousToLogin(t *testing.T) {
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		svc := &fakeAdminService{}
		var logs bytes.Buffer
		handler := newTestAdminHandler(t, svc, &logs)
		req, _ := sessionRequest(t, method, "/settings/integrations/", url.Values{}, "", "42")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/auth/login" {
			t.Fatalf("%s anonymous: status=%d location=%q", method, rec.Code, rec.Header().Get("Location"))
		}
	}
}

// mentioned are the integrations that the page has also where they are not available.
func mentioned() []CatalogEntry {
	return slices.DeleteFunc(slices.Clone(Catalog), func(e CatalogEntry) bool { return e.Quiet })
}

func TestStorageIsOfferedWhereReportsAre(t *testing.T) {
	h := &AdminHandler{service: &fakeAdminService{registered: map[string]bool{"awss3": true}}}
	if views := h.catalogViews(nil); !slices.ContainsFunc(views, func(v CatalogView) bool { return v.Key == "awss3" && v.Available && v.Type == StorageType }) {
		t.Fatalf("%+v", views)
	}
}

func TestCatalogViewsMarkOnlyRegisteredProvidersAvailable(t *testing.T) {
	h := &AdminHandler{service: &fakeAdminService{registered: map[string]bool{"stripe": true, "oidc": true}}}
	views := h.catalogViews([]Connection{
		{Provider: "stripe", Status: StatusDisabled},
		{Provider: "Stripe", Status: StatusHealthy},
		{Provider: "oidc", Status: StatusDisabled},
	})
	if len(views) != len(mentioned()) {
		t.Fatalf("views=%d, want %d", len(views), len(mentioned()))
	}
	for _, v := range views {
		want := v.Key == "stripe" // oidc is registered, but the address of the application is not known
		if v.Available != want {
			t.Errorf("%s available=%v, want %v", v.Key, v.Available, want)
		}
		wantCount, wantConnected := 0, false
		switch v.Key {
		case "stripe":
			wantCount, wantConnected = 2, true
		case "oidc":
			wantCount = 1 // only a disabled connection: not "Connected"
		}
		if v.Connections != wantCount || v.Connected != wantConnected {
			t.Errorf("%s: connections=%d connected=%v, want %d/%v", v.Key, v.Connections, v.Connected, wantCount, wantConnected)
		}
	}
}

func TestCatalogKeysAreLowercaseAndUnique(t *testing.T) {
	seen := map[string]bool{}
	for _, entry := range Catalog {
		if entry.Key == "" || entry.Key != strings.ToLower(strings.TrimSpace(entry.Key)) || seen[entry.Key] {
			t.Fatalf("bad or duplicate catalog key %q", entry.Key)
		}
		seen[entry.Key] = true
		if got, ok := LookupCatalog(strings.ToUpper(entry.Key)); !ok || got != entry {
			t.Fatalf("LookupCatalog(%q) = %#v, %v", entry.Key, got, ok)
		}
	}
	for _, key := range []string{"mockpay", "stripe", "oidc"} {
		if !seen[key] {
			t.Fatalf("catalog is missing %q", key)
		}
	}
}

func TestHandleListRendersExistingTemplate(t *testing.T) {
	templates, err := view.NewEngine()
	if err != nil {
		t.Fatal(err)
	}
	svc := &fakeAdminService{registered: map[string]bool{"stripe": true}}
	h := &AdminHandler{
		service:   svc,
		logger:    slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)),
		templates: templates,
		rbac:      rbac.Middleware{Service: testPermissions},
	}
	r := chi.NewRouter()
	r.Route("/settings/integrations", h.MountSettingsRoutes)

	// GET stays open to any logged-in user (no org.edit required).
	req, _ := sessionRequest(t, http.MethodGet, "/settings/integrations/", nil, "2", "42")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%q", rec.Code, rec.Body.String())
	}
	for _, name := range []string{"Stripe", "MockPay", "OIDC/SSO"} {
		if !strings.Contains(rec.Body.String(), name) {
			t.Fatalf("rendered page missing %q", name)
		}
	}
}

func TestHandleListRendersFormAndConnections(t *testing.T) {
	templates, err := view.NewEngine()
	if err != nil {
		t.Fatal(err)
	}
	twoConnections := []Connection{
		{ID: 11, Provider: "stripe", Type: "payment", Name: "Stripe live", Status: StatusDisabled},
		{ID: 12, Provider: "oidc", Type: "identity", Name: "Corporate SSO", Status: StatusHealthy},
	}

	tests := []struct {
		name        string
		user        string // "1" holds org.edit, "2" does not
		connections []Connection
		query       string
		wantIn      []string
		wantOut     []string
	}{
		{
			name: "manager, zero connections", user: "1",
			wantIn: []string{
				`id="new-integration"`, `action="/settings/integrations"`, `name="csrf_token"`,
				`type="password"`, `name="secret"`, `<option value="stripe"`, `href="#new-integration"`,
				`/settings/integrations?provider=stripe#new-integration`, "No connections yet.",
			},
			wantOut: []string{`<option value="mockpay"`, `<option value="shopify"`, "/status", "Connected</span>"},
		},
		{
			name: "manager, two connections", user: "1", connections: twoConnections,
			wantIn: []string{
				`id="new-integration"`, "Stripe live", "Corporate SSO",
				`action="/settings/integrations/11/status"`, `name="status" value="healthy"`, "Enable",
				`action="/settings/integrations/12/status"`, `name="status" value="disabled"`, "Disable",
				"Connected</span>", "Disabled</span>",
			},
			wantOut: []string{"No connections yet."},
		},
		{
			name: "viewer, zero connections", user: "2",
			wantIn:  []string{"No connections yet.", "Not available"},
			wantOut: []string{`id="new-integration"`, `action="/settings/integrations"`, `name="secret"`, `href="#new-integration"`, `?provider=`},
		},
		{
			name: "viewer, two connections", user: "2", connections: twoConnections,
			wantIn:  []string{"Stripe live", "Corporate SSO", "Connected</span>"},
			wantOut: []string{`id="new-integration"`, `action="/settings/integrations"`, "/status", ">Enable<", ">Disable<"},
		},
		{
			name: "provider query preselects an available provider", user: "1", query: "?provider=STRIPE",
			wantIn: []string{`<option value="stripe" selected>`},
		},
		{
			name: "provider query ignores an unavailable provider", user: "1", query: "?provider=mockpay",
			wantOut: []string{" selected>", `<option value="mockpay"`},
		},
		{
			name: "provider query ignores a sign-in without the address of the application", user: "1", query: "?provider=oidc",
			wantOut: []string{" selected>", `<option value="oidc"`},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// stripe and oidc registered; mockpay (dev mode off) and the rest are not.
			svc := &fakeAdminService{registered: map[string]bool{"stripe": true, "oidc": true}, connections: tc.connections}
			h := &AdminHandler{
				service:   svc,
				logger:    slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)),
				templates: templates,
				rbac:      rbac.Middleware{Service: testPermissions},
			}
			r := chi.NewRouter()
			r.Route("/settings/integrations", h.MountSettingsRoutes)

			req, _ := sessionRequest(t, http.MethodGet, "/settings/integrations/"+tc.query, nil, tc.user, "42")
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("status=%d body=%q", rec.Code, rec.Body.String())
			}
			body := rec.Body.String()
			if strings.Contains(body, "onclick=") {
				t.Fatal("rendered page contains an inline onclick handler")
			}
			for _, want := range tc.wantIn {
				if !strings.Contains(body, want) {
					t.Errorf("rendered page missing %q", want)
				}
			}
			for _, unwanted := range tc.wantOut {
				if strings.Contains(body, unwanted) {
					t.Errorf("rendered page unexpectedly contains %q", unwanted)
				}
			}
		})
	}
}

func TestHandleListMarksUnregisteredProviderNotAvailable(t *testing.T) {
	templates, err := view.NewEngine()
	if err != nil {
		t.Fatal(err)
	}
	h := &AdminHandler{
		service:   &fakeAdminService{registered: map[string]bool{}},
		logger:    slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)),
		templates: templates,
		rbac:      rbac.Middleware{Service: testPermissions},
	}
	r := chi.NewRouter()
	r.Route("/settings/integrations", h.MountSettingsRoutes)

	req, _ := sessionRequest(t, http.MethodGet, "/settings/integrations/", nil, "1", "42")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	body := rec.Body.String()
	if got := strings.Count(body, "Not available"); got != len(mentioned()) || strings.Contains(body, "Amazon S3") {
		t.Fatalf("Not available rendered %d times, want %d (one per card), and storage only where it is of use", got, len(mentioned()))
	}
	for _, entry := range Catalog {
		if strings.Contains(body, `<option value="`+entry.Key+`"`) {
			t.Fatalf("unregistered provider %q offered in the select", entry.Key)
		}
	}
	if strings.Contains(body, "?provider=") {
		t.Fatal("unregistered providers must not be linked")
	}
}
