package mrp

import (
	"context"
	"errors"
	"fmt"
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

// fakeGovernanceStore is an in-memory GovernanceStore that records the
// arguments the handlers pass.
type fakeGovernanceStore struct {
	GovernanceStore // for what these pages do not use
	policies        []ControlledRecordPolicy
	policyErr       error
	auditRows       []AuditEventRow
	signatures      []SignatureRow
	version         string
	hash            string
	versionErr      error
	signErr         error

	signCalls      []SignatureInput
	lastFilter     AuditEventFilter
	policyLookups  []string
	signatureTypes []string
	versionTypes   []string
}

func (f *fakeGovernanceStore) Sign(_ context.Context, _, _ int64, in SignatureInput) error {
	f.signCalls = append(f.signCalls, in)
	return f.signErr
}

func (f *fakeGovernanceStore) ListControlledRecordPolicies(context.Context, int64) ([]ControlledRecordPolicy, error) {
	return f.policies, nil
}

func (f *fakeGovernanceStore) GetControlledRecordPolicy(_ context.Context, _ int64, recordType string) (ControlledRecordPolicy, error) {
	f.policyLookups = append(f.policyLookups, recordType)
	if f.policyErr != nil {
		return ControlledRecordPolicy{}, f.policyErr
	}
	for _, p := range f.policies {
		if strings.EqualFold(p.RecordType, recordType) {
			return p, nil
		}
	}
	return ControlledRecordPolicy{}, fmt.Errorf("%w: %s", ErrPolicyNotFound, recordType)
}

func (f *fakeGovernanceStore) ListAuditEvents(_ context.Context, _ int64, filter AuditEventFilter) ([]AuditEventRow, int, error) {
	f.lastFilter = filter
	start := filter.Offset
	if start > len(f.auditRows) {
		start = len(f.auditRows)
	}
	end := start + filter.Limit
	if end > len(f.auditRows) {
		end = len(f.auditRows)
	}
	return f.auditRows[start:end], len(f.auditRows), nil
}

func (f *fakeGovernanceStore) ListSignatures(_ context.Context, _ int64, recordType string, _ int64) ([]SignatureRow, error) {
	f.signatureTypes = append(f.signatureTypes, recordType)
	return f.signatures, nil
}

func (f *fakeGovernanceStore) CurrentRecordVersion(_ context.Context, _ int64, recordType string, _ int64) (string, string, error) {
	f.versionTypes = append(f.versionTypes, recordType)
	return f.version, f.hash, f.versionErr
}

// The only record of the fake store has the id 42.
const recordOnFile = "TABLE v1"

func (f *fakeGovernanceStore) FindRecord(_ context.Context, _ int64, _, name string) (int64, error) {
	if name != recordOnFile {
		return 0, ErrNotFound
	}
	return 42, nil
}

func (f *fakeGovernanceStore) RecordNames(_ context.Context, _ int64, _ string, ids ...int64) (map[int64]string, error) {
	names := map[int64]string{}
	if slices.Contains(ids, 42) {
		names[42] = recordOnFile
	}
	return names, nil
}

var (
	governanceEngineOnce sync.Once
	governanceEngine     *view.Engine
	governanceEngineErr  error
)

func governanceTemplates(t *testing.T) *view.Engine {
	t.Helper()
	governanceEngineOnce.Do(func() { governanceEngine, governanceEngineErr = view.NewEngine() })
	if governanceEngineErr != nil {
		t.Fatalf("parse templates: %v", governanceEngineErr)
	}
	return governanceEngine
}

var (
	allGovernancePerms = []string{"mrp.view", "mrp.manage", "mrp.quality.approve"}
	signerPerms        = []string{"mrp.view", "mrp.quality.approve"}
)

func bomPolicy() ControlledRecordPolicy {
	return ControlledRecordPolicy{ID: 1, RecordType: "BOM", RequiresSignature: true, ReauthenticationRequired: true, Active: true, RetentionDays: 2555, ApproverRoles: []string{"quality_lead"}}
}

// governancePages builds a handler with the real template engine, the fake
// store and a stub permission reader, plus a router over MountRoutes.
func governancePages(t *testing.T, store GovernanceStore, perms []string) (*Handler, http.Handler) {
	t.Helper()
	h := NewHandler(nil, rbac.Middleware{Service: stubGovernancePerms{perms: perms}}, nil)
	h.SetUI(governanceTemplates(t), nil)
	h.SetGovernanceStore(store)
	r := chi.NewRouter()
	r.Route("/mrp", h.MountRoutes)
	return h, r
}

func newGovernanceSession() *shared.Session {
	sess := &shared.Session{}
	sess.SetUser("7")
	sess.Set("company_id", "1")
	return sess
}

func sessionRequest(method, target string, form url.Values, sess *shared.Session) *http.Request {
	var req *http.Request
	if form != nil {
		req = httptest.NewRequest(method, target, strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	} else {
		req = httptest.NewRequest(method, target, nil)
	}
	if sess != nil {
		req = req.WithContext(shared.ContextWithSession(req.Context(), sess))
	}
	return req
}

func serve(router http.Handler, req *http.Request) *httptest.ResponseRecorder {
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, req)
	return rr
}

func validDecisionForm() url.Values {
	return url.Values{
		"record_type":  {"BOM"},
		"record":       {recordOnFile},
		"meaning":      {"Approve"},
		"reason":       {"structure verified"},
		"reauth_token": {"s3cret-token"},
	}
}

func assertContains(t *testing.T, body string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(body, want) {
			t.Fatalf("body does not contain %q:\n%s", want, body)
		}
	}
}

func assertNotContains(t *testing.T, body string, unwanted ...string) {
	t.Helper()
	for _, u := range unwanted {
		if strings.Contains(body, u) {
			t.Fatalf("body unexpectedly contains %q:\n%s", u, body)
		}
	}
}

func TestGovernanceDecisionFormGET(t *testing.T) {
	cases := []struct {
		name     string
		policies []ControlledRecordPolicy
		target   string
		want     []string
		notWant  []string
	}{
		{
			name:     "policies",
			policies: []ControlledRecordPolicy{bomPolicy()},
			target:   "/mrp/decisions/form",
			want:     []string{`<form method="post" action="/mrp/decisions"`, `name="reauth_token"`, `type="password"`, `<option value="BOM"`, "quality_lead", "signature required"},
			notWant:  []string{"Governance UI -", `name="record_version"`, "Signing record version", "onclick"},
		},
		{
			name:    "no policies",
			target:  "/mrp/decisions/form",
			want:    []string{"No controlled-record policies are configured for this company", `<input class="form-input" type="text" name="record_type"`},
			notWant: []string{"Governance UI -"},
		},
		{
			name:     "prefilled from gate link",
			policies: []ControlledRecordPolicy{bomPolicy()},
			target:   "/mrp/decisions/form?record_type=BOM&record_id=42&record_version=3",
			want:     []string{`<input type="hidden" name="record_version" value="3">`, "Signing record version: <code>3</code>", `<option value="BOM" selected>`, `value="TABLE v1"`},
		},
		{
			name:     "overlong record version ignored",
			policies: []ControlledRecordPolicy{bomPolicy()},
			target:   "/mrp/decisions/form?record_type=BOM&record_version=" + strings.Repeat("v", 201),
			notWant:  []string{`name="record_version"`},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, router := governancePages(t, &fakeGovernanceStore{policies: tc.policies}, signerPerms)
			rr := serve(router, sessionRequest(http.MethodGet, tc.target, nil, newGovernanceSession()))
			if rr.Code != http.StatusOK {
				t.Fatalf("status = %d, body = %s", rr.Code, rr.Body.String())
			}
			assertContains(t, rr.Body.String(), tc.want...)
			assertNotContains(t, rr.Body.String(), tc.notWant...)
		})
	}
}

func TestGovernanceSubmitDecisionValid(t *testing.T) {
	store := &fakeGovernanceStore{policies: []ControlledRecordPolicy{bomPolicy()}}
	_, router := governancePages(t, store, signerPerms)
	form := validDecisionForm()
	form.Set("record_version", "3")
	sess := newGovernanceSession()
	rr := serve(router, sessionRequest(http.MethodPost, "/mrp/decisions", form, sess))
	if rr.Code != http.StatusSeeOther {
		t.Fatalf("status = %d, body = %s", rr.Code, rr.Body.String())
	}
	if got := rr.Header().Get("Location"); got != "/mrp/gates/BOM/status?record_id=42" {
		t.Fatalf("Location = %q", got)
	}
	if len(store.signCalls) != 1 {
		t.Fatalf("Sign calls = %d, want 1", len(store.signCalls))
	}
	want := SignatureInput{RecordType: "BOM", RecordID: 42, RecordVersion: "3", Meaning: "Approve: structure verified", ReauthToken: "s3cret-token"}
	if got := store.signCalls[0]; got != want {
		t.Fatalf("SignatureInput = %+v, want %+v", got, want)
	}
	flash := sess.PopFlash()
	if flash == nil || flash.Kind != "success" || flash.Message != "Signature recorded for BOM TABLE v1" {
		t.Fatalf("flash = %+v", flash)
	}
}

func TestGovernanceSubmitDecisionAliasAndNoReason(t *testing.T) {
	store := &fakeGovernanceStore{}
	_, router := governancePages(t, store, signerPerms)
	form := validDecisionForm()
	form.Set("record_type", "work-order")
	form.Del("reason")
	form.Del("record")
	form.Set("record_id", "42") // as programs do
	rr := serve(router, sessionRequest(http.MethodPost, "/mrp/decisions", form, newGovernanceSession()))
	if rr.Code != http.StatusSeeOther || rr.Header().Get("Location") != "/mrp/gates/WORK_ORDER/status?record_id=42" {
		t.Fatalf("status = %d, Location = %q", rr.Code, rr.Header().Get("Location"))
	}
	if got := store.signCalls[0]; got.Meaning != "Approve" || got.RecordVersion != "" {
		t.Fatalf("SignatureInput = %+v", got)
	}
}

func TestGovernanceSubmitDecisionSignErrors(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want string
	}{
		{"reauth failed", ErrReauthFailed, "reauthentication failed"},
		{"version mismatch", fmt.Errorf("sign: %w", ErrRecordVersionMismatch), "record version does not match current server snapshot"},
		{"record not found", &ComplianceGateError{Code: "RECORD_NOT_FOUND", Message: "Controlled record was not found", Details: map[string]interface{}{"secret": "detail-value"}}, "Controlled record was not found"},
		{"unknown", errors.New("pq: internal detail"), "An unexpected error occurred"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := &fakeGovernanceStore{policies: []ControlledRecordPolicy{bomPolicy()}, signErr: tc.err}
			_, router := governancePages(t, store, signerPerms)
			sess := newGovernanceSession()
			rr := serve(router, sessionRequest(http.MethodPost, "/mrp/decisions", validDecisionForm(), sess))
			if rr.Code != http.StatusBadRequest {
				t.Fatalf("status = %d", rr.Code)
			}
			body := rr.Body.String()
			assertContains(t, body, html.EscapeString(tc.want), `value="TABLE v1"`, "structure verified")
			assertNotContains(t, body, "s3cret-token", "pq: internal detail", "detail-value")
			if tc.name != "unknown" {
				assertNotContains(t, body, "An unexpected error occurred")
			}
			if sess.PopFlash() != nil {
				t.Fatal("a failed signature must not add a flash")
			}
		})
	}
}

func TestGovernanceSubmitDecisionValidation(t *testing.T) {
	cases := []struct {
		name  string
		field string
		value string
		want  string
	}{
		{"no record", "record", "", "Record number is required"},
		{"unknown record", "record", "TABLE v9", "That number was not found"},
		{"missing record type", "record_type", "", "Record type is required"},
		{"unsupported record type", "record_type", "INVOICE", "Record type is not a supported controlled record type"},
		{"missing token", "reauth_token", "", "Enter your current password or authenticator code"},
		{"bad meaning", "meaning", "Bless", "Choose a valid meaning"},
		{"reason too long", "reason", strings.Repeat("é", 501), "Reason must be 500 characters or fewer"},
		{"record version too long", "record_version", strings.Repeat("v", 201), "Record version must be 200 characters or fewer"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := &fakeGovernanceStore{policies: []ControlledRecordPolicy{bomPolicy()}}
			_, router := governancePages(t, store, signerPerms)
			form := validDecisionForm()
			form.Set(tc.field, tc.value)
			rr := serve(router, sessionRequest(http.MethodPost, "/mrp/decisions", form, newGovernanceSession()))
			if rr.Code != http.StatusBadRequest {
				t.Fatalf("status = %d", rr.Code)
			}
			assertContains(t, rr.Body.String(), tc.want)
			assertNotContains(t, rr.Body.String(), "s3cret-token")
			if len(store.signCalls) != 0 {
				t.Fatalf("Sign called %d times on invalid input", len(store.signCalls))
			}
		})
	}
}

func TestGovernanceSubmitDecisionReasonAtCapAccepted(t *testing.T) {
	store := &fakeGovernanceStore{}
	_, router := governancePages(t, store, signerPerms)
	form := validDecisionForm()
	form.Set("reason", strings.Repeat("é", 500))
	rr := serve(router, sessionRequest(http.MethodPost, "/mrp/decisions", form, newGovernanceSession()))
	if rr.Code != http.StatusSeeOther || len(store.signCalls) != 1 {
		t.Fatalf("status = %d, sign calls = %d", rr.Code, len(store.signCalls))
	}
}

func TestGovernanceSubmitDecisionRateLimitThroughRouter(t *testing.T) {
	store := &fakeGovernanceStore{}
	_, router := governancePages(t, store, signerPerms)
	for i := 1; i <= 5; i++ {
		rr := serve(router, sessionRequest(http.MethodPost, "/mrp/decisions", validDecisionForm(), newGovernanceSession()))
		if rr.Code != http.StatusSeeOther {
			t.Fatalf("attempt %d status = %d", i, rr.Code)
		}
	}
	rr := serve(router, sessionRequest(http.MethodPost, "/mrp/decisions", validDecisionForm(), newGovernanceSession()))
	if rr.Code != http.StatusTooManyRequests {
		t.Fatalf("sixth attempt status = %d, want 429", rr.Code)
	}
	if len(store.signCalls) != 5 {
		t.Fatalf("Sign calls = %d, want 5", len(store.signCalls))
	}
}

func TestGovernanceFlashRoundTrip(t *testing.T) {
	store := &fakeGovernanceStore{policies: []ControlledRecordPolicy{bomPolicy()}, version: "v1", hash: strings.Repeat("a", 64)}
	_, router := governancePages(t, store, signerPerms)
	sess := newGovernanceSession()
	rr := serve(router, sessionRequest(http.MethodPost, "/mrp/decisions", validDecisionForm(), sess))
	if rr.Code != http.StatusSeeOther {
		t.Fatalf("POST status = %d", rr.Code)
	}
	location := rr.Header().Get("Location")
	rr = serve(router, sessionRequest(http.MethodGet, location, nil, sess))
	if rr.Code != http.StatusOK {
		t.Fatalf("gate status = %d", rr.Code)
	}
	assertContains(t, rr.Body.String(), `data-flash-message="Signature recorded for BOM TABLE v1"`)
	rr = serve(router, sessionRequest(http.MethodGet, location, nil, sess))
	assertNotContains(t, rr.Body.String(), "data-flash-message")

	for _, target := range []string{"/mrp/decisions/audit", "/mrp/decisions/form"} {
		t.Run(target, func(t *testing.T) {
			sess := newGovernanceSession()
			sess.AddFlash(shared.FlashMessage{Kind: "info", Message: "hello governance"})
			rr := serve(router, sessionRequest(http.MethodGet, target, nil, sess))
			if rr.Code != http.StatusOK {
				t.Fatalf("status = %d", rr.Code)
			}
			assertContains(t, rr.Body.String(), `data-flash-message="hello governance"`)
		})
	}
}

func auditRow(id int64) AuditEventRow {
	return AuditEventRow{ID: id, RecordType: "BOM", RecordID: 42, EventType: "ELECTRONIC_SIGNATURE", ActorID: 7, ActorEmail: "signer@example.test", Detail: map[string]any{"meaning": "Approve: ok", "auth_method": "password", "record_version": "v1"}, CreatedAt: time.Date(2026, 11, 13, 10, 0, 0, 0, time.UTC)}
}

func TestGovernanceAuditLog(t *testing.T) {
	sixty := make([]AuditEventRow, 60)
	for i := range sixty {
		sixty[i] = auditRow(int64(i + 1))
	}
	cases := []struct {
		name       string
		rows       []AuditEventRow
		perms      []string
		target     string
		wantFilter AuditEventFilter
		want       []string
		notWant    []string
	}{
		{
			name:       "one row with export",
			rows:       []AuditEventRow{auditRow(1)},
			perms:      allGovernancePerms,
			target:     "/mrp/decisions/audit",
			wantFilter: AuditEventFilter{Limit: 50},
			want:       []string{"ELECTRONIC_SIGNATURE", "signer@example.test", `href="/mrp/gates/BOM/status?record_id=42"`, "1–1 of 1", `href="/mrp/compliance/audit-export.csv"`, "Meaning: Approve: ok", "Auth: password", `href="/mrp/decisions/form"`},
			notWant:    []string{"Governance UI -", "QUALITY_LEAD", "onclick"},
		},
		{
			name:       "view only has no export and no sign link",
			rows:       []AuditEventRow{auditRow(1)},
			perms:      []string{"mrp.view"},
			target:     "/mrp/decisions/audit",
			wantFilter: AuditEventFilter{Limit: 50},
			want:       []string{"ELECTRONIC_SIGNATURE"},
			notWant:    []string{"audit-export.csv", "/mrp/decisions/form"},
		},
		{
			name:       "second page keeps filters",
			rows:       sixty,
			perms:      []string{"mrp.view"},
			target:     "/mrp/decisions/audit?page=2&record_type=bom&event_type=ELECTRONIC_SIGNATURE&record_id=42",
			wantFilter: AuditEventFilter{RecordType: "BOM", EventType: "ELECTRONIC_SIGNATURE", RecordID: 42, Limit: 50, Offset: 50},
			want:       []string{"51–60 of 60", `href="/mrp/decisions/audit?event_type=ELECTRONIC_SIGNATURE&amp;page=1&amp;record_id=42&amp;record_type=BOM"`, ">Previous<"},
			notWant:    []string{">Next<"},
		},
		{
			name:       "first of two pages",
			rows:       sixty,
			perms:      []string{"mrp.view"},
			target:     "/mrp/decisions/audit?page=abc",
			wantFilter: AuditEventFilter{Limit: 50},
			want:       []string{"1–50 of 60", `href="/mrp/decisions/audit?page=2"`},
			notWant:    []string{">Previous<"},
		},
		{
			name:       "empty",
			perms:      []string{"mrp.view"},
			target:     "/mrp/decisions/audit",
			wantFilter: AuditEventFilter{Limit: 50},
			want:       []string{"No governance events match these filters."},
			notWant:    []string{"<table"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := &fakeGovernanceStore{auditRows: tc.rows}
			_, router := governancePages(t, store, tc.perms)
			rr := serve(router, sessionRequest(http.MethodGet, tc.target, nil, newGovernanceSession()))
			if rr.Code != http.StatusOK {
				t.Fatalf("status = %d", rr.Code)
			}
			if store.lastFilter != tc.wantFilter {
				t.Fatalf("filter = %+v, want %+v", store.lastFilter, tc.wantFilter)
			}
			assertContains(t, rr.Body.String(), tc.want...)
			assertNotContains(t, rr.Body.String(), tc.notWant...)
		})
	}
}

var (
	submitHref    = regexp.MustCompile(`href="(/mrp/decisions/form\?[^"]*)"`)
	hiddenVersion = regexp.MustCompile(`<input type="hidden" name="record_version" value="([^"]*)">`)
)

func TestGovernanceGateStatus(t *testing.T) {
	signed := SignatureRow{ID: 1, RecordType: "BOM", RecordID: 42, RecordVersion: "v1", Meaning: "Approve: ok", SignerID: 7, SignerEmail: "signer@example.test", AuthMethod: "password", CreatedAt: time.Date(2026, 11, 13, 10, 0, 0, 0, time.UTC)}
	noSignature := bomPolicy()
	noSignature.RequiresSignature = false
	inactive := bomPolicy()
	inactive.Active = false
	noReauth := bomPolicy()
	noReauth.ReauthenticationRequired = false
	stale := signed
	stale.ID, stale.RecordVersion = 2, "v0"
	cases := []struct {
		name       string
		store      *fakeGovernanceStore
		perms      []string
		target     string
		status     int
		lookupType string
		want       []string
		notWant    []string
		submit     bool
	}{
		{name: "unknown type", store: &fakeGovernanceStore{}, perms: allGovernancePerms, target: "/mrp/gates/NOPE/status", status: http.StatusNotFound, want: []string{"unknown gate type"}},
		{
			name: "no policy keeps signatures", store: &fakeGovernanceStore{policyErr: ErrPolicyNotFound, signatures: []SignatureRow{signed}, version: "v1", hash: "abc"},
			perms: allGovernancePerms, target: "/mrp/gates/BOM/status?record_id=42", status: http.StatusOK, lookupType: "BOM",
			want:    []string{"No controlled-record policy is configured for BOM in this company", "signer@example.test", "SIGNED"},
			notWant: []string{"Submit decision"},
		},
		{
			name: "alias normalized", store: &fakeGovernanceStore{policies: []ControlledRecordPolicy{{RecordType: "WORK_ORDER", RequiresSignature: true, Active: true, ApproverRoles: []string{"planner"}}}},
			perms: allGovernancePerms, target: "/mrp/gates/work-order/status", status: http.StatusOK, lookupType: "WORK_ORDER",
			want: []string{"Certification gate: WORK_ORDER", "planner"},
		},
		{
			name: "policy without record id", store: &fakeGovernanceStore{policies: []ControlledRecordPolicy{bomPolicy()}},
			perms: allGovernancePerms, target: "/mrp/gates/BOM/status", status: http.StatusOK, lookupType: "BOM",
			want:    []string{"quality_lead", "Any one holder of these roles may sign", "2555"},
			notWant: []string{"<table", "Submit decision", "Governance UI -"},
		},
		{
			name: "pending", store: &fakeGovernanceStore{policies: []ControlledRecordPolicy{bomPolicy()}, version: "v1", hash: strings.Repeat("f", 64)},
			perms: allGovernancePerms, target: "/mrp/gates/BOM/status?record_id=42", status: http.StatusOK, lookupType: "BOM",
			want: []string{"PENDING", "No signatures recorded for this record.", "<code>v1</code>", "<code>ffffffffffff</code>"}, submit: true,
		},
		{
			name: "signed current", store: &fakeGovernanceStore{policies: []ControlledRecordPolicy{bomPolicy()}, signatures: []SignatureRow{signed}, version: "v1"},
			perms: allGovernancePerms, target: "/mrp/gates/BOM/status?record_id=42", status: http.StatusOK, lookupType: "BOM",
			want: []string{"SIGNED", "signer@example.test", "Approve: ok", "password"}, notWant: []string{"record changed since signing", "data-version-unknown", "This policy does not accept signatures"}, submit: true,
		},
		{
			name: "stale signature", store: &fakeGovernanceStore{policies: []ControlledRecordPolicy{bomPolicy()}, signatures: []SignatureRow{signed}, version: "v2"},
			perms: allGovernancePerms, target: "/mrp/gates/BOM/status?record_id=42", status: http.StatusOK, lookupType: "BOM",
			want: []string{"PENDING", "stale", "record changed since signing"}, notWant: []string{"SIGNED"}, submit: true,
		},
		{
			name: "current signature beside a stale one", store: &fakeGovernanceStore{policies: []ControlledRecordPolicy{bomPolicy()}, signatures: []SignatureRow{signed, stale}, version: "v1"},
			perms: allGovernancePerms, target: "/mrp/gates/BOM/status?record_id=42", status: http.StatusOK, lookupType: "BOM",
			want: []string{"SIGNED", "record changed since signing"}, notWant: []string{"PENDING"}, submit: true,
		},
		{
			name: "not required", store: &fakeGovernanceStore{policies: []ControlledRecordPolicy{noSignature}, version: "v1"},
			perms: allGovernancePerms, target: "/mrp/gates/BOM/status?record_id=42", status: http.StatusOK, lookupType: "BOM",
			want: []string{"NOT_REQUIRED", "This policy does not accept signatures"}, notWant: []string{"PENDING", "Submit decision"},
		},
		{
			name: "inactive policy", store: &fakeGovernanceStore{policies: []ControlledRecordPolicy{inactive}, version: "v1"},
			perms: allGovernancePerms, target: "/mrp/gates/BOM/status?record_id=42", status: http.StatusOK, lookupType: "BOM",
			want: []string{"INACTIVE", "This policy does not accept signatures"}, notWant: []string{"PENDING", "Submit decision"},
		},
		{
			name: "inactive policy with current signature", store: &fakeGovernanceStore{policies: []ControlledRecordPolicy{inactive}, signatures: []SignatureRow{signed}, version: "v1"},
			perms: allGovernancePerms, target: "/mrp/gates/BOM/status?record_id=42", status: http.StatusOK, lookupType: "BOM",
			want: []string{"INACTIVE", "signer@example.test"}, notWant: []string{"Submit decision"},
		},
		{
			name: "policy without reauthentication", store: &fakeGovernanceStore{policies: []ControlledRecordPolicy{noReauth}, version: "v1"},
			perms: allGovernancePerms, target: "/mrp/gates/BOM/status?record_id=42", status: http.StatusOK, lookupType: "BOM",
			want: []string{"PENDING", "This policy does not accept signatures"}, notWant: []string{"Submit decision"},
		},
		{
			name: "view only sees no policy note", store: &fakeGovernanceStore{policies: []ControlledRecordPolicy{inactive}, version: "v1"},
			perms: []string{"mrp.view"}, target: "/mrp/gates/BOM/status?record_id=42", status: http.StatusOK, lookupType: "BOM",
			want: []string{"INACTIVE"}, notWant: []string{"Submit decision", "This policy does not accept signatures"},
		},
		{
			name: "record not found", store: &fakeGovernanceStore{policies: []ControlledRecordPolicy{bomPolicy()}, signatures: []SignatureRow{signed}, versionErr: &ComplianceGateError{Code: "RECORD_NOT_FOUND", Message: "not found"}},
			perms: allGovernancePerms, target: "/mrp/gates/BOM/status?record_id=42", status: http.StatusOK, lookupType: "BOM",
			want: []string{"Record not found.", "SIGNED", `data-version-unknown="true"`}, notWant: []string{"record changed since signing", "Submit decision"},
		},
		{
			name: "snapshot load failure", store: &fakeGovernanceStore{policies: []ControlledRecordPolicy{bomPolicy()}, signatures: []SignatureRow{signed}, versionErr: &ComplianceGateError{Code: "SNAPSHOT_LOAD_FAILED", Message: "boom", Details: map[string]interface{}{"error": "secret-db-detail"}}},
			perms: allGovernancePerms, target: "/mrp/gates/BOM/status?record_id=42", status: http.StatusOK, lookupType: "BOM",
			want: []string{"Current version unavailable.", "signer@example.test", "SIGNED", `data-version-unknown="true"`}, notWant: []string{"record changed since signing", "Submit decision", "secret-db-detail"},
		},
		{
			name: "plain version error", store: &fakeGovernanceStore{policies: []ControlledRecordPolicy{bomPolicy()}, signatures: []SignatureRow{signed}, versionErr: errors.New("conn reset")},
			perms: allGovernancePerms, target: "/mrp/gates/BOM/status?record_id=42", status: http.StatusOK, lookupType: "BOM",
			want: []string{"Current version unavailable.", "signer@example.test"}, notWant: []string{"record changed since signing", "Submit decision", "conn reset"},
		},
		{
			name: "view only has no submit link", store: &fakeGovernanceStore{policies: []ControlledRecordPolicy{bomPolicy()}, version: "v1"},
			perms: []string{"mrp.view"}, target: "/mrp/gates/BOM/status?record_id=42", status: http.StatusOK, lookupType: "BOM",
			want: []string{"PENDING"}, notWant: []string{"Submit decision", "/mrp/decisions/form"},
		},
		{
			name: "quality hold label", store: &fakeGovernanceStore{policies: []ControlledRecordPolicy{{RecordType: "QUALITY_HOLD", RequiresSignature: true}}},
			perms: allGovernancePerms, target: "/mrp/gates/hold/status", status: http.StatusOK, lookupType: "QUALITY_HOLD",
			want: []string{"Number of its production order", `href="/mrp/gates/QUALITY_HOLD/status"`},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, router := governancePages(t, tc.store, tc.perms)
			rr := serve(router, sessionRequest(http.MethodGet, tc.target, nil, newGovernanceSession()))
			if rr.Code != tc.status {
				t.Fatalf("status = %d, want %d, body = %s", rr.Code, tc.status, rr.Body.String())
			}
			body := rr.Body.String()
			assertContains(t, body, tc.want...)
			assertNotContains(t, body, tc.notWant...)
			assertNotContains(t, body, "onclick")
			if tc.lookupType != "" && (len(tc.store.policyLookups) != 1 || tc.store.policyLookups[0] != tc.lookupType) {
				t.Fatalf("policy lookups = %v, want [%s]", tc.store.policyLookups, tc.lookupType)
			}
			if strings.Contains(tc.target, "record_id=") && tc.status == http.StatusOK {
				if len(tc.store.signatureTypes) != 1 || tc.store.signatureTypes[0] != tc.lookupType {
					t.Fatalf("signature lookups = %v", tc.store.signatureTypes)
				}
			}
			if got := submitHref.MatchString(body); got != tc.submit {
				t.Fatalf("submit link present = %v, want %v", got, tc.submit)
			}
		})
	}
}

// The "Submit decision" link carries the current version query-escaped, and
// following it pre-fills the form so the POST asserts that version.
func TestGovernanceSubmitLinkCarriesRecordVersion(t *testing.T) {
	const version = "ACTIVE:2026-11-13 10:00:00+00"
	store := &fakeGovernanceStore{policies: []ControlledRecordPolicy{bomPolicy()}, version: version}
	_, router := governancePages(t, store, signerPerms)
	rr := serve(router, sessionRequest(http.MethodGet, "/mrp/gates/BOM/status?record_id=42", nil, newGovernanceSession()))
	m := submitHref.FindStringSubmatch(rr.Body.String())
	if m == nil {
		t.Fatalf("no submit link:\n%s", rr.Body.String())
	}
	link, err := url.Parse(html.UnescapeString(m[1]))
	if err != nil {
		t.Fatalf("parse %q: %v", m[1], err)
	}
	q := link.Query()
	if q.Get("record_type") != "BOM" || q.Get("record_id") != "42" || q.Get("record_version") != version {
		t.Fatalf("submit link query = %v", q)
	}
	if !strings.Contains(strings.ToLower(link.RawQuery), "record_version=active%3a2026-11-13") {
		t.Fatalf("record_version not query-escaped: %q", link.RawQuery)
	}

	rr = serve(router, sessionRequest(http.MethodGet, link.String(), nil, newGovernanceSession()))
	assertContains(t, rr.Body.String(), "Signing record version")
	hidden := hiddenVersion.FindStringSubmatch(rr.Body.String())
	if hidden == nil || html.UnescapeString(hidden[1]) != version {
		t.Fatalf("hidden record_version = %v, want %q", hidden, version)
	}

	form := validDecisionForm()
	form.Set("record_version", version)
	rr = serve(router, sessionRequest(http.MethodPost, "/mrp/decisions", form, newGovernanceSession()))
	if rr.Code != http.StatusSeeOther || len(store.signCalls) != 1 || store.signCalls[0].RecordVersion != version {
		t.Fatalf("status = %d, sign calls = %+v", rr.Code, store.signCalls)
	}
}

func TestGovernancePageGuards(t *testing.T) {
	handlers := map[string]func(*Handler) http.HandlerFunc{
		"form":   func(h *Handler) http.HandlerFunc { return h.decisionSubmissionForm },
		"audit":  func(h *Handler) http.HandlerFunc { return h.auditLogViewer },
		"gate":   func(h *Handler) http.HandlerFunc { return h.gateStatusDisplay },
		"submit": func(h *Handler) http.HandlerFunc { return h.submitDecision },
	}
	for name, pick := range handlers {
		t.Run(name+" without templates", func(t *testing.T) {
			h := NewHandler(nil, rbac.Middleware{Service: stubGovernancePerms{perms: allGovernancePerms}}, nil)
			h.SetGovernanceStore(&fakeGovernanceStore{})
			rr := httptest.NewRecorder()
			pick(h)(rr, gateRequest(sessionRequest(http.MethodGet, "/mrp/x", nil, newGovernanceSession())))
			if rr.Code != http.StatusServiceUnavailable {
				t.Fatalf("status = %d, want 503", rr.Code)
			}
		})
		t.Run(name+" without user", func(t *testing.T) {
			h, _ := governancePages(t, &fakeGovernanceStore{}, allGovernancePerms)
			rr := httptest.NewRecorder()
			pick(h)(rr, gateRequest(sessionRequest(http.MethodGet, "/mrp/x", nil, &shared.Session{})))
			if rr.Code != http.StatusUnauthorized {
				t.Fatalf("status = %d, want 401", rr.Code)
			}
		})
	}
}

// gateRequest adds the chi route parameter gateStatusDisplay reads when a
// handler is called directly.
func gateRequest(req *http.Request) *http.Request {
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("gateType", "BOM")
	return req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))
}

func TestGovernancePagesRBACThroughRouter(t *testing.T) {
	cases := []struct {
		perms  []string
		method string
		path   string
		want   int
	}{
		{[]string{"mrp.manage"}, http.MethodGet, "/mrp/decisions/form", http.StatusForbidden},
		{[]string{"mrp.manage"}, http.MethodGet, "/mrp/decisions/audit", http.StatusOK},
		{[]string{"mrp.view"}, http.MethodGet, "/mrp/decisions/audit", http.StatusOK},
		{[]string{"mrp.view"}, http.MethodGet, "/mrp/gates/BOM/status", http.StatusOK},
		{[]string{"mrp.view"}, http.MethodGet, "/mrp/decisions/form", http.StatusForbidden},
		{[]string{"mrp.view"}, http.MethodPost, "/mrp/decisions", http.StatusForbidden},
		{[]string{"mrp.quality.approve"}, http.MethodGet, "/mrp/decisions/form", http.StatusOK},
		{nil, http.MethodGet, "/mrp/decisions/audit", http.StatusForbidden},
	}
	for _, tc := range cases {
		t.Run(strings.Join(tc.perms, ",")+" "+tc.method+" "+tc.path, func(t *testing.T) {
			store := &fakeGovernanceStore{policies: []ControlledRecordPolicy{bomPolicy()}}
			_, router := governancePages(t, store, tc.perms)
			var form url.Values
			if tc.method == http.MethodPost {
				form = validDecisionForm()
			}
			rr := serve(router, sessionRequest(tc.method, tc.path, form, newGovernanceSession()))
			if rr.Code != tc.want {
				t.Fatalf("status = %d, want %d", rr.Code, tc.want)
			}
			if tc.method == http.MethodPost && len(store.signCalls) != 0 {
				t.Fatal("forbidden POST reached Sign")
			}
		})
	}
}
