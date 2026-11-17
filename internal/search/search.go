package search

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// maxQueryLength is the longest accepted search query, in characters (runes),
// after trimming surrounding whitespace.
const maxQueryLength = 100

// Result types. They are both the JSON "type" field and the keys of
// Scope.Types.
const (
	TypeCustomer      = "customer"
	TypeSalesOrder    = "sales_order"
	TypeQuotation     = "quotation"
	TypePurchaseOrder = "purchase_order"
	TypeProduct       = "product"
	TypeSupplier      = "supplier"
)

// typePermissions maps each result type to the view permission that grants it.
var typePermissions = []struct {
	resultType string
	permission string
}{
	{TypeCustomer, shared.PermCustomerView},
	{TypeSalesOrder, shared.PermSalesOrderView},
	{TypeQuotation, shared.PermQuotationView},
	{TypePurchaseOrder, shared.PermProcurementView},
	{TypeProduct, shared.PermMasterView},
	{TypeSupplier, shared.PermMasterView},
}

type SearchResult struct {
	Type     string `json:"type"`
	ID       int64  `json:"id"`
	Title    string `json:"title"`
	Subtitle string `json:"subtitle"`
	URL      string `json:"url"`
}

// Scope restricts a search to one company and to the result types the caller
// may see.
type Scope struct {
	CompanyID int64
	Types     map[string]bool
}

type searchService interface {
	Search(ctx context.Context, scope Scope, query string, limit int) ([]SearchResult, error)
}

// querier is the subset of *pgxpool.Pool the service needs.
type querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// typeQuery is one per-type search statement. Every statement takes the
// escaped LIKE pattern as $1 and the company id as $2.
type typeQuery struct {
	resultType string
	sql        string
	subtitle   func(string) string
	url        func(int64) string
}

func idURL(prefix string) func(int64) string {
	return func(id int64) string { return prefix + strconv.FormatInt(id, 10) }
}

func plain(s string) string { return s }

func withPrefix(prefix string) func(string) string {
	return func(s string) string { return prefix + s }
}

var typeQueries = []typeQuery{
	{
		resultType: TypeCustomer,
		sql: `
		SELECT id, name AS title, COALESCE(code, '') AS subtitle
		FROM customers
		WHERE company_id = $2
		  AND (LOWER(name) LIKE $1 ESCAPE '\' OR LOWER(code) LIKE $1 ESCAPE '\')
		ORDER BY name, id
		LIMIT 5`,
		subtitle: plain,
		url:      idURL("/sales/customers/"),
	},
	{
		resultType: TypeSalesOrder,
		sql: `
		SELECT id, doc_number AS title, COALESCE(status::text, '') AS subtitle
		FROM sales_orders
		WHERE company_id = $2
		  AND LOWER(doc_number) LIKE $1 ESCAPE '\'
		ORDER BY doc_number, id
		LIMIT 5`,
		subtitle: withPrefix("Status: "),
		url:      idURL("/sales/orders/"),
	},
	{
		resultType: TypeQuotation,
		sql: `
		SELECT id, doc_number AS title, COALESCE(status::text, '') AS subtitle
		FROM quotations
		WHERE company_id = $2
		  AND LOWER(doc_number) LIKE $1 ESCAPE '\'
		ORDER BY doc_number, id
		LIMIT 5`,
		subtitle: withPrefix("Status: "),
		url:      idURL("/sales/quotations/"),
	},
	{
		// Purchase orders with a NULL company_id are deliberately hidden.
		// There is no GET detail route for a purchase order, so results link
		// to the list page.
		resultType: TypePurchaseOrder,
		sql: `
		SELECT id, number AS title, COALESCE(status::text, '') AS subtitle
		FROM pos
		WHERE company_id = $2
		  AND LOWER(number) LIKE $1 ESCAPE '\'
		ORDER BY number, id
		LIMIT 5`,
		subtitle: withPrefix("Status: "),
		url:      func(int64) string { return "/procurement/pos" },
	},
	{
		// Products with a NULL company_id are shared master data.
		resultType: TypeProduct,
		sql: `
		SELECT id, name AS title, COALESCE(sku, '') AS subtitle
		FROM products
		WHERE (company_id IS NULL OR company_id = $2)
		  AND (LOWER(name) LIKE $1 ESCAPE '\' OR LOWER(sku) LIKE $1 ESCAPE '\')
		ORDER BY name, id
		LIMIT 5`,
		subtitle: withPrefix("SKU: "),
		url:      idURL("/masterdata/products/"),
	},
	{
		// Suppliers with a NULL company_id are shared master data.
		resultType: TypeSupplier,
		sql: `
		SELECT id, name AS title, COALESCE(code, '') AS subtitle
		FROM suppliers
		WHERE (company_id IS NULL OR company_id = $2)
		  AND (LOWER(name) LIKE $1 ESCAPE '\' OR LOWER(code) LIKE $1 ESCAPE '\')
		ORDER BY name, id
		LIMIT 5`,
		subtitle: plain,
		url:      idURL("/masterdata/suppliers/"),
	},
}

type Service struct {
	db querier
}

// NewService builds the search service. A *pgxpool.Pool satisfies db.
func NewService(db querier) *Service {
	return &Service{db: db}
}

// escapeLike escapes the LIKE metacharacters (\, %, _) so they match
// literally under ESCAPE '\'.
func escapeLike(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch r {
		case '\\', '%', '_':
			b.WriteRune('\\')
		}
		b.WriteRune(r)
	}
	return b.String()
}

// Search runs the per-type queries allowed by scope, each restricted to
// scope.CompanyID, and returns at most limit results. The first query error
// is returned.
func (s *Service) Search(ctx context.Context, scope Scope, query string, limit int) ([]SearchResult, error) {
	query = strings.TrimSpace(query)
	results := []SearchResult{}
	if query == "" || scope.CompanyID <= 0 || len(scope.Types) == 0 {
		return results, nil
	}
	if limit <= 0 {
		limit = 20
	}

	pattern := "%" + escapeLike(strings.ToLower(query)) + "%"

	for _, q := range typeQueries {
		if !scope.Types[q.resultType] {
			continue
		}
		found, err := s.run(ctx, q, pattern, scope.CompanyID)
		if err != nil {
			return nil, err
		}
		results = append(results, found...)
	}

	if len(results) > limit {
		results = results[:limit]
	}
	return results, nil
}

func (s *Service) run(ctx context.Context, q typeQuery, pattern string, companyID int64) ([]SearchResult, error) {
	rows, err := s.db.Query(ctx, q.sql, pattern, companyID)
	if err != nil {
		return nil, fmt.Errorf("search %s: %w", q.resultType, err)
	}
	defer rows.Close()

	var out []SearchResult
	for rows.Next() {
		var (
			id       int64
			title    string
			subtitle string
		)
		if err := rows.Scan(&id, &title, &subtitle); err != nil {
			return nil, fmt.Errorf("search %s: scan: %w", q.resultType, err)
		}
		out = append(out, SearchResult{
			Type:     q.resultType,
			ID:       id,
			Title:    title,
			Subtitle: q.subtitle(subtitle),
			URL:      q.url(id),
		})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("search %s: rows: %w", q.resultType, err)
	}
	return out, nil
}

// permissionSource resolves the request user's effective permissions;
// rbac.Middleware satisfies it.
type permissionSource interface {
	Granted(r *http.Request) ([]string, error)
}

type Handler struct {
	logger      *slog.Logger
	service     searchService
	permissions permissionSource
}

func NewHandler(logger *slog.Logger, service searchService, permissions permissionSource) *Handler {
	return &Handler{logger: logger, service: service, permissions: permissions}
}

func (h *Handler) MountRoutes(r chi.Router) {
	r.Get("/api/search", h.handleSearch)
}

func sessionUserID(r *http.Request) (int64, bool) {
	sess := shared.SessionFromContext(r.Context())
	if sess == nil {
		return 0, false
	}
	id, err := strconv.ParseInt(strings.TrimSpace(sess.User()), 10, 64)
	if err != nil || id <= 0 {
		return 0, false
	}
	return id, true
}

func (h *Handler) handleSearch(w http.ResponseWriter, r *http.Request) {
	if _, ok := sessionUserID(r); !ok {
		http.Error(w, http.StatusText(http.StatusUnauthorized), http.StatusUnauthorized)
		return
	}
	identity, ok := shared.IdentityFromContext(r.Context())
	if !ok {
		http.Error(w, http.StatusText(http.StatusForbidden), http.StatusForbidden)
		return
	}

	query := r.URL.Query().Get("q")
	if utf8.RuneCountInString(strings.TrimSpace(query)) > maxQueryLength {
		http.Error(w, "query too long (max 100 characters)", http.StatusBadRequest)
		return
	}

	granted, err := h.permissions.Granted(r)
	if err != nil {
		switch {
		case errors.Is(err, rbac.ErrNoRequestUser):
			http.Error(w, http.StatusText(http.StatusUnauthorized), http.StatusUnauthorized)
		case errors.Is(err, rbac.ErrScopedRepositoryUnavailable),
			errors.Is(err, rbac.ErrInvalidScope),
			errors.Is(err, rbac.ErrInvalidEffectiveTime):
			http.Error(w, http.StatusText(http.StatusForbidden), http.StatusForbidden)
		default:
			h.logger.Error("search permission lookup", slog.Any("error", err))
			http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		}
		return
	}

	scope := Scope{CompanyID: identity.CompanyID, Types: typesFor(granted)}
	results := []SearchResult{}
	if len(scope.Types) > 0 {
		results, err = h.service.Search(r.Context(), scope, query, 20)
		if err != nil {
			h.logger.Error("search failed", slog.Any("error", err))
			http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			return
		}
		if results == nil {
			results = []SearchResult{}
		}
	}

	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(results); err != nil {
		h.logger.Error("encode search results", slog.Any("error", err))
	}
}

// typesFor returns the result types the granted permissions allow.
func typesFor(granted []string) map[string]bool {
	held := make(map[string]bool, len(granted))
	for _, p := range granted {
		held[strings.ToLower(strings.TrimSpace(p))] = true
	}
	types := make(map[string]bool)
	for _, tp := range typePermissions {
		if held[tp.permission] {
			types[tp.resultType] = true
		}
	}
	return types
}
