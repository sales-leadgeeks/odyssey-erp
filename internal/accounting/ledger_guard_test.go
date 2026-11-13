package accounting

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
)

// With an empty form, disposeFixedAsset and createFixedAsset reject the input
// with 400 before touching any dependency, so 400 proves the handler was
// reached; the journal routes answer 401 without a session actor, which
// likewise proves the handler was reached. The P&L PDF handler answers 503
// without a PDF client for the GET case.
func TestLedgerMutationGuardRouting(t *testing.T) {
	denied := false
	deny := func(http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			denied = true
			http.Error(w, "forbidden", http.StatusForbidden)
		})
	}
	allow := func(next http.Handler) http.Handler { return next }

	tests := []struct {
		name       string
		guard      func(http.Handler) http.Handler
		method     string
		path       string
		wantStatus int
		wantDenied bool
	}{
		{"dispose without guard fails closed", nil, http.MethodPost, "/fixed-assets/1/dispose", http.StatusForbidden, false},
		{"dispose guard denies", deny, http.MethodPost, "/fixed-assets/1/dispose", http.StatusForbidden, true},
		{"dispose guard allows", allow, http.MethodPost, "/fixed-assets/1/dispose", http.StatusBadRequest, false},
		{"journal void without guard fails closed", nil, http.MethodPost, "/journals/1/void", http.StatusForbidden, false},
		{"journal void guard denies", deny, http.MethodPost, "/journals/1/void", http.StatusForbidden, true},
		{"journal void guard allows", allow, http.MethodPost, "/journals/1/void", http.StatusUnauthorized, false},
		{"journal reverse without guard fails closed", nil, http.MethodPost, "/journals/1/reverse", http.StatusForbidden, false},
		{"journal reverse guard denies", deny, http.MethodPost, "/journals/1/reverse", http.StatusForbidden, true},
		{"journal reverse guard allows", allow, http.MethodPost, "/journals/1/reverse", http.StatusUnauthorized, false},
		{"GET unaffected without guard", nil, http.MethodGet, "/finance/reports/pl/pdf", http.StatusServiceUnavailable, false},
		{"GET unaffected by denying guard", deny, http.MethodGet, "/finance/reports/pl/pdf", http.StatusServiceUnavailable, false},
		{"create asset unaffected without guard", nil, http.MethodPost, "/fixed-assets", http.StatusBadRequest, false},
		{"create asset unaffected by denying guard", deny, http.MethodPost, "/fixed-assets", http.StatusBadRequest, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			denied = false
			h := NewHandler(slog.Default(), nil, nil, nil, nil, nil)
			r := chi.NewRouter()
			h.MountRoutes(r)
			if tt.guard != nil {
				h.SetLedgerMutationGuard(tt.guard) // set after MountRoutes
			}
			w := httptest.NewRecorder()
			r.ServeHTTP(w, httptest.NewRequest(tt.method, tt.path, nil))
			if w.Code != tt.wantStatus {
				t.Fatalf("status = %d, want %d", w.Code, tt.wantStatus)
			}
			if denied != tt.wantDenied {
				t.Fatalf("guard denied = %v, want %v", denied, tt.wantDenied)
			}
		})
	}
}
