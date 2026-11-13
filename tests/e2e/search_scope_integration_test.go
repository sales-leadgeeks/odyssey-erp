//go:build integration

package e2e

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/app"
	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	"github.com/odyssey-erp/odyssey-erp/internal/search"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

// The TestSearchScope suites check the global search tenant boundary against
// the real SQL (Phase 5, decision 6): customers, sales orders, quotations and
// purchase orders only match the active company (purchase orders with a NULL
// company are hidden); products and suppliers with a NULL company are shared.
// Like the other o2c suites they must not call t.Parallel() and run with -p 1.

// searchScopeRows are the rows one test seeds, all named with a unique token
// so the search only matches them.
type searchScopeRows struct {
	Token                                   string
	CustomerA, CustomerB                    int64
	ProductA, ProductB, ProductShared       int64
	SupplierA, SupplierB, SupplierShared    int64
	POA, POB, PONullCompany                 int64
	CustomerNameA, CustomerNameB, TokenName string
}

func seedSearchScope(t *testing.T, p *pgxpool.Pool, f o2cFixture) searchScopeRows {
	t.Helper()
	ctx := context.Background()
	suffix := f.RC11.Suffix
	rows := searchScopeRows{Token: "srchscope" + suffix}
	scan := func(dst *int64, sql string, args ...any) {
		t.Helper()
		require.NoError(t, p.QueryRow(ctx, sql, args...).Scan(dst), sql)
	}

	// Both companies get a customer with the same name.
	rows.TokenName = "SrchScope" + suffix + " Trading"
	scan(&rows.CustomerA, `INSERT INTO customers(code,name,company_id,created_by) VALUES($1,$2,$3,$4) RETURNING id`,
		"SRCH-A-"+suffix, rows.TokenName, f.A.ID, f.A.UserID)
	scan(&rows.CustomerB, `INSERT INTO customers(code,name,company_id,created_by) VALUES($1,$2,$3,$4) RETURNING id`,
		"SRCH-B-"+suffix, rows.TokenName, f.B.ID, f.B.UserID)

	var categoryID, unitID int64
	require.NoError(t, p.QueryRow(ctx, `SELECT category_id, unit_id FROM products WHERE id=$1`, f.SharedProductID).Scan(&categoryID, &unitID))
	product := func(dst *int64, sku string, companyID any) {
		scan(dst, `INSERT INTO products(sku,name,category_id,unit_id,price,company_id) VALUES($1,$2,$3,$4,100,$5) RETURNING id`,
			sku, rows.TokenName+" widget", categoryID, unitID, companyID)
	}
	product(&rows.ProductA, "SRCHSKU-A-"+suffix, f.A.ID)
	product(&rows.ProductB, "SRCHSKU-B-"+suffix, f.B.ID)
	product(&rows.ProductShared, "SRCHSKU-N-"+suffix, nil)

	supplier := func(dst *int64, code string, companyID any) {
		scan(dst, `INSERT INTO suppliers(code,name,company_id) VALUES($1,$2,$3) RETURNING id`, code, rows.TokenName+" supply", companyID)
	}
	supplier(&rows.SupplierA, "SRCHS-A-"+suffix, f.A.ID)
	supplier(&rows.SupplierB, "SRCHS-B-"+suffix, f.B.ID)
	supplier(&rows.SupplierShared, "SRCHS-N-"+suffix, nil)

	po := func(dst *int64, number string, companyID any) {
		scan(dst, `INSERT INTO pos(number,supplier_id,status,company_id) VALUES($1,$2,'DRAFT',$3) RETURNING id`,
			number, rows.SupplierShared, companyID)
	}
	po(&rows.POA, "PO-"+rows.Token+"-A", f.A.ID)
	po(&rows.POB, "PO-"+rows.Token+"-B", f.B.ID)
	po(&rows.PONullCompany, "PO-"+rows.Token+"-N", nil)
	return rows
}

type searchHit struct {
	Type string
	ID   int64
}

func searchHits(results []search.SearchResult) []searchHit {
	hits := make([]searchHit, 0, len(results))
	for _, r := range results {
		hits = append(hits, searchHit{Type: r.Type, ID: r.ID})
	}
	return hits
}

func allSearchTypes() map[string]bool {
	return map[string]bool{
		search.TypeCustomer: true, search.TypeSalesOrder: true, search.TypeQuotation: true,
		search.TypePurchaseOrder: true, search.TypeProduct: true, search.TypeSupplier: true,
	}
}

// TestSearchScopeService drives the real search service against Postgres.
func TestSearchScopeService(t *testing.T) {
	p, f := newO2CFixture(t)
	rows := seedSearchScope(t, p, f)
	svc := search.NewService(p)
	ctx := context.Background()

	gotA, err := svc.Search(ctx, search.Scope{CompanyID: f.A.ID, Types: allSearchTypes()}, rows.Token, 50)
	require.NoError(t, err)
	assert.ElementsMatch(t, []searchHit{
		{search.TypeCustomer, rows.CustomerA},
		{search.TypePurchaseOrder, rows.POA},
		{search.TypeProduct, rows.ProductA},
		{search.TypeProduct, rows.ProductShared},
		{search.TypeSupplier, rows.SupplierA},
		{search.TypeSupplier, rows.SupplierShared},
	}, searchHits(gotA), "company A sees its own rows and shared master data only; the NULL-company PO stays hidden")

	gotB, err := svc.Search(ctx, search.Scope{CompanyID: f.B.ID, Types: allSearchTypes()}, rows.Token, 50)
	require.NoError(t, err)
	assert.ElementsMatch(t, []searchHit{
		{search.TypeCustomer, rows.CustomerB},
		{search.TypePurchaseOrder, rows.POB},
		{search.TypeProduct, rows.ProductB},
		{search.TypeProduct, rows.ProductShared},
		{search.TypeSupplier, rows.SupplierB},
		{search.TypeSupplier, rows.SupplierShared},
	}, searchHits(gotB), "company B sees its own rows and shared master data only")

	// A restricted type set only returns those types.
	gotCust, err := svc.Search(ctx, search.Scope{CompanyID: f.A.ID, Types: map[string]bool{search.TypeCustomer: true}}, rows.Token, 50)
	require.NoError(t, err)
	assert.Equal(t, []searchHit{{search.TypeCustomer, rows.CustomerA}}, searchHits(gotCust))

	// LIKE metacharacters match literally: "%" between token parts finds nothing.
	gotWild, err := svc.Search(ctx, search.Scope{CompanyID: f.A.ID, Types: allSearchTypes()}, "srchscope%"+f.RC11.Suffix, 50)
	require.NoError(t, err)
	assert.Empty(t, gotWild)
}

// TestSearchScopeRouter drives GET /api/search through the real app router
// (default full profile, Redis-backed sessions, the real RBAC service reading
// user_roles/role_permissions) for a user of company A holding only
// sales.customer.view and master.view.
func TestSearchScopeRouter(t *testing.T) {
	p, f := newO2CFixture(t)
	rows := seedSearchScope(t, p, f)
	ctx := context.Background()

	var roleID int64
	require.NoError(t, p.QueryRow(ctx, `INSERT INTO roles(name,description) VALUES($1,'search scope test') RETURNING id`, "search-scope-"+f.RC11.Suffix).Scan(&roleID))
	for _, perm := range []string{shared.PermCustomerView, shared.PermMasterView} {
		_, err := p.Exec(ctx, `INSERT INTO permissions(name) VALUES($1) ON CONFLICT (name) DO NOTHING`, perm)
		require.NoError(t, err)
		_, err = p.Exec(ctx, `INSERT INTO role_permissions(role_id,permission_id) SELECT $1, id FROM permissions WHERE name=$2`, roleID, perm)
		require.NoError(t, err)
	}
	var userID int64
	require.NoError(t, p.QueryRow(ctx, `INSERT INTO users(email,password_hash) VALUES($1,'integration') RETURNING id`, "search-scope-"+f.RC11.Suffix+"@example.test").Scan(&userID))
	_, err := p.Exec(ctx, `INSERT INTO user_roles(user_id,role_id) VALUES($1,$2)`, userID, roleID)
	require.NoError(t, err)
	// Membership of company A only (company-wide assignment), which the
	// router's active-company resolution requires.
	_, err = p.Exec(ctx, `INSERT INTO rbac_user_role_assignments(company_id,user_id,role_id,branch_id) VALUES($1,$2,$3,NULL)`, f.A.ID, userID, roleID)
	require.NoError(t, err)

	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	templates, err := view.NewEngine()
	require.NoError(t, err)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	sessions := shared.NewSessionManager(client, "odyssey_session", "search-scope-secret", time.Hour, false)
	rbacMW := rbac.Middleware{Service: rbac.NewService(rbac.NewRepository(p)), Logger: logger}
	router := app.NewRouter(app.RouterParams{
		Logger:         logger,
		Templates:      templates,
		SessionManager: sessions,
		CSRFManager:    shared.NewCSRFManager("search-scope-csrf"),
		Pool:           p,
		RBACMiddleware: rbacMW,
		SearchHandler:  search.NewHandler(logger, search.NewService(p), rbacMW),
	})

	get := func(user, company string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/search?q="+url.QueryEscape(rows.Token), nil)
		if user != "" {
			seed := httptest.NewRequest(http.MethodGet, "/", nil)
			sess, err := sessions.Load(ctx, seed)
			require.NoError(t, err)
			sess.SetUser(user)
			if company != "" {
				sess.Set("company_id", company)
			}
			rec := httptest.NewRecorder()
			require.NoError(t, sessions.Commit(ctx, rec, seed, sess))
			for _, c := range rec.Result().Cookies() {
				if c.Name == sessions.CookieName() {
					req.AddCookie(c)
				}
			}
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	assert.Equal(t, http.StatusUnauthorized, get("", "").Code, "no session")

	// A user who is not a member of company A: the router's active-company
	// resolution drops the company, then requireActiveCompany refuses.
	noCompany := get(f.B.SessionUserID, "")
	assert.Equal(t, http.StatusForbidden, noCompany.Code, "session without an active company")

	wantA := []searchHit{
		{search.TypeCustomer, rows.CustomerA},
		{search.TypeProduct, rows.ProductA},
		{search.TypeProduct, rows.ProductShared},
		{search.TypeSupplier, rows.SupplierA},
		{search.TypeSupplier, rows.SupplierShared},
	}
	user := strconv.FormatInt(userID, 10)
	// A session pointing at company A, and one forged to point at company B
	// (not permitted, so the router falls back to company A): both only see
	// company A's rows, and no purchase orders without procurement.view.
	for _, company := range []string{f.A.SessionCompanyID, f.B.SessionCompanyID} {
		ok := get(user, company)
		require.Equal(t, http.StatusOK, ok.Code, ok.Body.String())
		assert.Contains(t, ok.Header().Get("Content-Type"), "application/json")
		var got []search.SearchResult
		require.NoError(t, json.Unmarshal(ok.Body.Bytes(), &got))
		assert.ElementsMatch(t, wantA, searchHits(got), "session company %s", company)
	}
}
