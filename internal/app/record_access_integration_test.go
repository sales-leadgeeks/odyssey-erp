//go:build integration

package app

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

type ownedRow struct {
	id      string
	company int64
}

// anyOwned finds a record that a company owns with the query that names its
// owner, or none in the seeded data.
func anyOwned(t *testing.T, pool *pgxpool.Pool, query string, idType uint32) (ownedRow, bool) {
	t.Helper()
	all := strings.Replace(query, "= ANY($1)", "IS NOT NULL", 1)
	if all == query {
		t.Fatalf("no id to look for in %s", query)
	}
	rows, err := pool.Query(t.Context(), `SELECT id::text, company, id FROM (`+all+`) AS o(id, company) WHERE company IS NOT NULL ORDER BY 1 LIMIT 1`)
	if err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	defer rows.Close()
	if got := rows.FieldDescriptions()[2].DataTypeOID; got != idType && (idType != pgtype.Int8OID || got != pgtype.Int4OID) {
		t.Fatalf("%s selects ids of type %d, recordAccess expects %d", query, got, idType)
	}
	var row ownedRow
	if !rows.Next() {
		return row, false
	}
	if err := rows.Scan(&row.id, &row.company, nil); err != nil {
		t.Fatal(err)
	}
	return row, true
}

// TestRealisticRecordAccess runs the owner query of every route and
// field, and tries each seeded record as its company, as another one and as a
// user without any.
func TestRealisticRecordAccess(t *testing.T) {
	pool, err := pgxpool.New(t.Context(), os.Getenv("PG_DSN"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	router := chi.NewRouter()
	router.Use(recordAccess(pool, router, nil))
	ok := func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }
	for pattern := range pathRecords {
		router.Get(pattern, ok)
	}
	router.Post("/*", ok)
	router.Get("/accounting/journals/{id}", ok)

	send := func(method, target string, form url.Values, company int64) int {
		r := httptest.NewRequest(method, target, strings.NewReader(form.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		session := &shared.Session{}
		session.SetUser("1")
		if company > 0 {
			session.Set("company_id", strconv.FormatInt(company, 10))
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r.WithContext(shared.ContextWithSession(r.Context(), session)))
		return w.Code
	}
	tried := 0
	for pattern, query := range pathRecords {
		idType := uint32(pgtype.Int8OID)
		if uuidPaths[pattern] {
			idType = pgtype.UUIDOID
		}
		row, found := anyOwned(t, pool, query, idType)
		if !found {
			t.Logf("no owned record in the seed for %s", pattern)
			continue
		}
		tried++
		// Only the last parameter is under test; no record is number 0.
		_, params := recordKeys(pattern)
		target := pattern
		for i, param := range params {
			value := "0"
			if i == len(params)-1 {
				value = row.id
			}
			target = strings.Replace(target, "{"+param+"}", value, 1)
		}
		for company, want := range map[int64]int{row.company: http.StatusOK, row.company + 1000: http.StatusNotFound, 0: http.StatusNotFound} {
			if got := send(http.MethodGet, target, nil, company); got != want {
				t.Errorf("GET %s of company %d as company %d = %d, want %d", target, row.company, company, got, want)
			}
		}
	}
	for _, field := range recordFields {
		row, found := anyOwned(t, pool, field.query, pgtype.Int8OID)
		if !found {
			t.Logf("no owned record in the seed for %s %s", field.prefix, field.names)
			continue
		}
		tried++
		for _, name := range strings.Fields(field.names) {
			form := url.Values{name: {"", row.id}}
			for company, want := range map[int64]int{row.company: http.StatusOK, row.company + 1000: http.StatusBadRequest, 0: http.StatusBadRequest} {
				if got := send(http.MethodPost, field.prefix+"/x", form, company); got != want {
					t.Errorf("POST %s/x %s=%s of company %d as company %d = %d, want %d", field.prefix, name, row.id, row.company, company, got, want)
				}
			}
		}
	}
	t.Logf("%d records tried", tried)
	if tried < 100 {
		t.Errorf("only %d records tried, the seed no longer has them", tried)
	}
	if got := send(http.MethodGet, "/payroll/999999999", nil, 1); got != http.StatusOK {
		t.Errorf("a record that does not exist is the module's to answer, got %d", got)
	}
}
