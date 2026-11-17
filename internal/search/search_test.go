package search

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/pashagolub/pgxmock/v4"

	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

type searchServiceStub struct {
	results []SearchResult
	err     error
	called  bool
	scope   Scope
	query   string
	limit   int
}

func (s *searchServiceStub) Search(_ context.Context, scope Scope, query string, limit int) ([]SearchResult, error) {
	s.called = true
	s.scope = scope
	s.query = query
	s.limit = limit
	return s.results, s.err
}

type permissionStub struct {
	perms []string
	err   error
}

func (p permissionStub) Granted(*http.Request) ([]string, error) { return p.perms, p.err }

func discardLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func allTypes() map[string]bool {
	return map[string]bool{
		TypeCustomer: true, TypeSalesOrder: true, TypeQuotation: true,
		TypePurchaseOrder: true, TypeProduct: true, TypeSupplier: true,
	}
}

func TestEscapeLike(t *testing.T) {
	cases := map[string]string{
		"acme":       "acme",
		"50%":        `50\%`,
		"a_b":        `a\_b`,
		`c:\dir`:     `c:\\dir`,
		`%_\`:        `\%\_\\`,
		"so-001 ünï": "so-001 ünï",
	}
	for in, want := range cases {
		if got := escapeLike(in); got != want {
			t.Errorf("escapeLike(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestEmptySearchDoesNotRequireDatabase(t *testing.T) {
	cases := []struct {
		name  string
		scope Scope
		query string
	}{
		{"blank query", Scope{CompanyID: 1, Types: allTypes()}, "   "},
		{"no company", Scope{CompanyID: 0, Types: allTypes()}, "acme"},
		{"no types", Scope{CompanyID: 1}, "acme"},
	}
	for _, tc := range cases {
		results, err := NewService(nil).Search(context.Background(), tc.scope, tc.query, 0)
		if err != nil || results == nil || len(results) != 0 {
			t.Fatalf("%s: results=%v err=%v", tc.name, results, err)
		}
	}
}

// expectation for each query, in issue order: a regexp that only matches when
// the statement reads the right table with its company_id predicate.
var queryExpectations = []struct {
	resultType string
	sqlRegexp  string
}{
	{TypeCustomer, `FROM customers\s+WHERE company_id = \$2\s`},
	{TypeSalesOrder, `FROM sales_orders\s+WHERE company_id = \$2\s`},
	{TypeQuotation, `FROM quotations\s+WHERE company_id = \$2\s`},
	{TypePurchaseOrder, `FROM pos\s+WHERE company_id = \$2\s`},
	{TypeProduct, `FROM products\s+WHERE \(company_id IS NULL OR company_id = \$2\)\s`},
	{TypeSupplier, `FROM suppliers\s+WHERE \(company_id IS NULL OR company_id = \$2\)\s`},
}

func newMockConn(t *testing.T) pgxmock.PgxConnIface {
	t.Helper()
	db, err := pgxmock.NewConn()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close(context.Background()) })
	return db
}

func TestServiceIssuesScopedQueriesForAllTypes(t *testing.T) {
	db := newMockConn(t)

	const companyID = int64(42)
	const wantPattern = `%50\%\_off%`
	for i, exp := range queryExpectations {
		db.ExpectQuery(exp.sqlRegexp+`(?s).*ESCAPE '\\'.*ORDER BY .*LIMIT 5`).
			WithArgs(wantPattern, companyID).
			WillReturnRows(pgxmock.NewRows([]string{"id", "title", "subtitle"}).AddRow(int64(i+1), "T", "S"))
	}

	results, err := NewService(db).Search(context.Background(), Scope{CompanyID: companyID, Types: allTypes()}, " 50%_OFF ", 20)
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if err := db.ExpectationsWereMet(); err != nil {
		t.Fatalf("expectations: %v", err)
	}
	wantURLs := []string{
		"/sales/customers/1", "/sales/orders/2", "/sales/quotations/3",
		"/procurement/pos", "/masterdata/products/5", "/masterdata/suppliers/6",
	}
	if len(results) != len(wantURLs) {
		t.Fatalf("got %d results, want %d: %+v", len(results), len(wantURLs), results)
	}
	for i, r := range results {
		if r.Type != queryExpectations[i].resultType || r.URL != wantURLs[i] {
			t.Errorf("result %d = %+v, want type %s url %s", i, r, queryExpectations[i].resultType, wantURLs[i])
		}
	}
}

func TestServiceIssuesOnlyAllowedQueries(t *testing.T) {
	db := newMockConn(t)

	// Only quotation and supplier are allowed; any other query fails the mock.
	db.ExpectQuery(queryExpectations[2].sqlRegexp).
		WithArgs("%acme%", int64(7)).
		WillReturnRows(pgxmock.NewRows([]string{"id", "title", "subtitle"}))
	db.ExpectQuery(queryExpectations[5].sqlRegexp).
		WithArgs("%acme%", int64(7)).
		WillReturnRows(pgxmock.NewRows([]string{"id", "title", "subtitle"}).AddRow(int64(9), "Acme", "SUP-1"))

	scope := Scope{CompanyID: 7, Types: map[string]bool{TypeQuotation: true, TypeSupplier: true}}
	results, err := NewService(db).Search(context.Background(), scope, "Acme", 20)
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if err := db.ExpectationsWereMet(); err != nil {
		t.Fatalf("expectations: %v", err)
	}
	want := []SearchResult{{Type: TypeSupplier, ID: 9, Title: "Acme", Subtitle: "SUP-1", URL: "/masterdata/suppliers/9"}}
	if !reflect.DeepEqual(results, want) {
		t.Fatalf("results = %+v, want %+v", results, want)
	}
}

func TestServiceReturnsFirstQueryError(t *testing.T) {
	db := newMockConn(t)

	boom := errors.New("relation does not exist")
	db.ExpectQuery(queryExpectations[0].sqlRegexp).
		WithArgs("%acme%", int64(3)).
		WillReturnRows(pgxmock.NewRows([]string{"id", "title", "subtitle"}).AddRow(int64(1), "Acme", "C-1"))
	db.ExpectQuery(queryExpectations[1].sqlRegexp).
		WithArgs("%acme%", int64(3)).
		WillReturnError(boom)
	// No further expectations: a query after the error would fail the mock.

	scope := Scope{CompanyID: 3, Types: allTypes()}
	results, err := NewService(db).Search(context.Background(), scope, "acme", 20)
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, want %v", err, boom)
	}
	if results != nil {
		t.Fatalf("results = %+v, want nil on error", results)
	}
	if err := db.ExpectationsWereMet(); err != nil {
		t.Fatalf("expectations: %v", err)
	}
}

func TestServiceTruncatesToLimit(t *testing.T) {
	db := newMockConn(t)

	rows := pgxmock.NewRows([]string{"id", "title", "subtitle"})
	for i := 1; i <= 5; i++ {
		rows.AddRow(int64(i), "Acme", "")
	}
	db.ExpectQuery(queryExpectations[0].sqlRegexp).WithArgs("%acme%", int64(1)).WillReturnRows(rows)

	results, err := NewService(db).Search(context.Background(), Scope{CompanyID: 1, Types: map[string]bool{TypeCustomer: true}}, "acme", 3)
	if err != nil || len(results) != 3 {
		t.Fatalf("results=%+v err=%v", results, err)
	}
}

func withSession(r *http.Request, userID, companyID string) *http.Request {
	sess := &shared.Session{}
	if userID != "" {
		sess.SetUser(userID)
	}
	if companyID != "" {
		sess.Set("company_id", companyID)
	}
	return r.WithContext(shared.ContextWithSession(r.Context(), sess))
}

func TestSearchHandler(t *testing.T) {
	allPerms := []string{
		shared.PermCustomerView, shared.PermSalesOrderView, shared.PermQuotationView,
		shared.PermProcurementView, shared.PermMasterView,
	}
	cases := []struct {
		name        string
		noSession   bool
		query       string // raw q value; defaults to "Acme"
		userID      string
		companyID   string
		perms       permissionStub
		svcErr      error
		wantStatus  int
		wantCalled  bool
		wantTypes   map[string]bool
		wantCompany int64
	}{
		{name: "no session", noSession: true, perms: permissionStub{perms: allPerms}, wantStatus: http.StatusUnauthorized},
		{name: "session without user", companyID: "5", perms: permissionStub{perms: allPerms}, wantStatus: http.StatusUnauthorized},
		{name: "no company", userID: "1", perms: permissionStub{perms: allPerms}, wantStatus: http.StatusForbidden},
		{name: "non-positive company", userID: "1", companyID: "0", perms: permissionStub{perms: allPerms}, wantStatus: http.StatusForbidden},
		{name: "granted reports no user", userID: "1", companyID: "5", perms: permissionStub{err: rbac.ErrNoRequestUser}, wantStatus: http.StatusUnauthorized},
		{name: "scoped repository unavailable", userID: "1", companyID: "5", perms: permissionStub{err: rbac.ErrScopedRepositoryUnavailable}, wantStatus: http.StatusForbidden},
		{name: "invalid scope", userID: "1", companyID: "5", perms: permissionStub{err: rbac.ErrInvalidScope}, wantStatus: http.StatusForbidden},
		{name: "invalid effective time", userID: "1", companyID: "5", perms: permissionStub{err: rbac.ErrInvalidEffectiveTime}, wantStatus: http.StatusForbidden},
		{name: "wrapped invalid scope", userID: "1", companyID: "5", perms: permissionStub{err: fmt.Errorf("wrap: %w", rbac.ErrInvalidScope)}, wantStatus: http.StatusForbidden},
		{
			name: "query at 100 characters", query: strings.Repeat("a", 100), userID: "1", companyID: "5", perms: permissionStub{perms: allPerms},
			wantStatus: http.StatusOK, wantCalled: true, wantTypes: allTypes(), wantCompany: 5,
		},
		{name: "query at 101 characters", query: strings.Repeat("a", 101), userID: "1", companyID: "5", perms: permissionStub{perms: allPerms}, wantStatus: http.StatusBadRequest},
		{
			name: "100 multibyte characters ok", query: strings.Repeat("é", 100), userID: "1", companyID: "5", perms: permissionStub{perms: allPerms},
			wantStatus: http.StatusOK, wantCalled: true, wantTypes: allTypes(), wantCompany: 5,
		},
		{name: "101 multibyte characters rejected", query: strings.Repeat("é", 101), userID: "1", companyID: "5", perms: permissionStub{perms: allPerms}, wantStatus: http.StatusBadRequest},
		{
			name: "padding whitespace not counted", query: "  " + strings.Repeat("a", 100) + "  ", userID: "1", companyID: "5", perms: permissionStub{perms: allPerms},
			wantStatus: http.StatusOK, wantCalled: true, wantTypes: allTypes(), wantCompany: 5,
		},
		{name: "permission lookup failure", userID: "1", companyID: "5", perms: permissionStub{err: errors.New("db down")}, wantStatus: http.StatusInternalServerError},
		{name: "no view permissions", userID: "1", companyID: "5", perms: permissionStub{perms: []string{"finance.gl.view"}}, wantStatus: http.StatusOK},
		{
			name: "all permissions", userID: "1", companyID: "5", perms: permissionStub{perms: allPerms},
			wantStatus: http.StatusOK, wantCalled: true, wantTypes: allTypes(), wantCompany: 5,
		},
		{
			name: "subset of permissions", userID: "1", companyID: "77",
			perms:      permissionStub{perms: []string{"SALES.ORDER.VIEW", shared.PermMasterView}},
			wantStatus: http.StatusOK, wantCalled: true, wantCompany: 77,
			wantTypes: map[string]bool{TypeSalesOrder: true, TypeProduct: true, TypeSupplier: true},
		},
		{
			name: "procurement only", userID: "1", companyID: "9", perms: permissionStub{perms: []string{shared.PermProcurementView}},
			wantStatus: http.StatusOK, wantCalled: true, wantCompany: 9,
			wantTypes: map[string]bool{TypePurchaseOrder: true},
		},
		{
			name: "service error", userID: "1", companyID: "5", perms: permissionStub{perms: allPerms}, svcErr: errors.New("boom"),
			wantStatus: http.StatusInternalServerError, wantCalled: true, wantTypes: allTypes(), wantCompany: 5,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc := &searchServiceStub{
				results: []SearchResult{{Type: TypeCustomer, ID: 8, Title: "Acme", URL: "/sales/customers/8"}},
				err:     tc.svcErr,
			}
			router := chi.NewRouter()
			NewHandler(discardLogger(), svc, tc.perms).MountRoutes(router)

			q := tc.query
			if q == "" {
				q = "Acme"
			}
			req := httptest.NewRequest(http.MethodGet, "/api/search?q="+url.QueryEscape(q), nil)
			if !tc.noSession {
				req = withSession(req, tc.userID, tc.companyID)
			}
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)

			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d; body=%s", rec.Code, tc.wantStatus, rec.Body.String())
			}
			if svc.called != tc.wantCalled {
				t.Fatalf("service called = %v, want %v", svc.called, tc.wantCalled)
			}
			if tc.wantCalled {
				if svc.scope.CompanyID != tc.wantCompany {
					t.Errorf("company = %d, want %d", svc.scope.CompanyID, tc.wantCompany)
				}
				if !reflect.DeepEqual(svc.scope.Types, tc.wantTypes) {
					t.Errorf("types = %v, want %v", svc.scope.Types, tc.wantTypes)
				}
				wantQuery := tc.query
				if wantQuery == "" {
					wantQuery = "Acme"
				}
				if svc.query != wantQuery || svc.limit != 20 {
					t.Errorf("query=%q limit=%d", svc.query, svc.limit)
				}
			}
			if tc.wantStatus == http.StatusOK {
				if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
					t.Fatalf("content type = %q", ct)
				}
				var got []SearchResult
				if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || got == nil {
					t.Fatalf("body %q is not a JSON array: %v", rec.Body.String(), err)
				}
				if tc.wantCalled && len(got) != 1 {
					t.Fatalf("results = %+v", got)
				}
				if !tc.wantCalled && len(got) != 0 {
					t.Fatalf("results = %+v, want empty", got)
				}
			}
		})
	}
}

func TestSearchHandlerEncodesEmptyArrayForNilResults(t *testing.T) {
	router := chi.NewRouter()
	NewHandler(discardLogger(), &searchServiceStub{}, permissionStub{perms: []string{shared.PermMasterView}}).MountRoutes(router)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, withSession(httptest.NewRequest(http.MethodGet, "/api/search?q=x", nil), "1", "2"))
	if rec.Code != http.StatusOK || rec.Body.String() != "[]\n" {
		t.Fatalf("status=%d body=%q", rec.Code, rec.Body.String())
	}
}

func TestRBACMiddlewareSatisfiesPermissionSource(t *testing.T) {
	var _ permissionSource = rbac.Middleware{}
}
