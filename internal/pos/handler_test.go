package pos

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

func requestWithSession(t *testing.T, method, target, body, user, company string, withSession bool) *http.Request {
	t.Helper()
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	if !withSession {
		return req
	}
	sessions := shared.NewSessionManager(nil, "s", "secret", time.Hour, false)
	sess, err := sessions.Load(context.Background(), req)
	require.NoError(t, err)
	if user != "" {
		sess.SetUser(user)
	}
	if company != "" {
		sess.Set("company_id", company)
	}
	return req.WithContext(shared.ContextWithSession(req.Context(), sess))
}

func TestIDs(t *testing.T) {
	cases := []struct {
		name        string
		withSession bool
		user        string
		company     string
		wantUser    int64
		wantCompany int64
		wantOK      bool
	}{
		{"nil session", false, "", "", 0, 0, false},
		{"no user", true, "", "3", 0, 0, false},
		{"non-numeric user", true, "abc", "3", 0, 0, false},
		{"empty company", true, "7", "", 0, 0, false},
		{"company zero", true, "7", "0", 0, 0, false},
		{"company negative", true, "7", "-3", 0, 0, false},
		{"company non-numeric", true, "7", "abc", 0, 0, false},
		{"valid", true, "7", "3", 7, 3, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := requestWithSession(t, http.MethodGet, "/pos/catalog", "", tc.user, tc.company, tc.withSession)
			u, c, ok := ids(req)
			require.Equal(t, tc.wantOK, ok)
			if !ok {
				require.Zero(t, u)
				require.Zero(t, c)
				return
			}
			require.Equal(t, tc.wantUser, u)
			require.Equal(t, tc.wantCompany, c)
		})
	}
}

// A signed-in user without an active company must never reach POS data.
func TestHandlersRejectMissingCompany(t *testing.T) {
	// The pool is never used: both handlers return before touching it.
	h := NewHandler(NewService(&memoryRepo{}), rbac.Middleware{}, &pgxpool.Pool{})
	cases := []struct {
		name    string
		method  string
		target  string
		body    string
		handler http.HandlerFunc
	}{
		{"catalog", http.MethodGet, "/pos/catalog", "", h.catalog},
		{"openSession", http.MethodPost, "/pos/terminals/1/open", `{}`, h.openSession},
		{"createTicket", http.MethodPost, "/pos/tickets", `{}`, h.createTicket},
		{"refund", http.MethodPost, "/pos/tickets/1/refund", `{}`, h.refund},
		{"createTerminal", http.MethodPost, "/pos/terminals", `{"code":"T1","name":"Till"}`, h.createTerminal},
		{"createHardware", http.MethodPost, "/pos/hardware", `{"terminal_id":1,"device_type":"PRINTER"}`, h.createHardware},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := requestWithSession(t, tc.method, tc.target, tc.body, "7", "", true)
			rec := httptest.NewRecorder()
			tc.handler(rec, req)
			require.Equal(t, http.StatusUnauthorized, rec.Code)
		})
	}
}

func TestCreateHardwareTerminalOfAnotherCompany(t *testing.T) {
	repo := &memoryRepo{hardwareErr: ErrNotFound}
	h := NewHandler(NewService(repo), rbac.Middleware{})
	req := requestWithSession(t, http.MethodPost, "/pos/hardware", `{"TerminalID":9,"DeviceType":"PRINTER"}`, "7", "3", true)
	rec := httptest.NewRecorder()
	h.createHardware(rec, req)
	require.Equal(t, http.StatusNotFound, rec.Code)
	require.Equal(t, int64(3), repo.hardwareCompany)
}
