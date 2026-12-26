//go:build integration

package app

import (
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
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
	router.Use(recordAccess(pool, router, nil, nil))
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
	for _, form := range recordForms {
		for name, query := range form.fields {
			row, found := anyOwned(t, pool, query, pgtype.Int8OID)
			if !found {
				t.Logf("no owned record in the seed for %s %s", form.prefix, name)
				continue
			}
			tried++
			values := url.Values{name: {"", row.id}}
			for company, want := range map[int64]int{row.company: http.StatusOK, row.company + 1000: http.StatusBadRequest, 0: http.StatusBadRequest} {
				if got := send(http.MethodPost, form.prefix+"/x", values, company); got != want {
					t.Errorf("POST %s/x %s=%s of company %d as company %d = %d, want %d", form.prefix, name, row.id, row.company, company, got, want)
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

// TestRealisticRecordTablesFitTheirModules looks for a name that points to the
// table of another module, which no sample record could show. The table has to
// be one that the SQL of the module uses, or one that a column of that name
// refers to in a table the module uses.
func TestRealisticRecordTablesFitTheirModules(t *testing.T) {
	pool, err := pgxpool.New(t.Context(), os.Getenv("PG_DSN"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	rows, err := pool.Query(t.Context(), `SELECT c.conrelid::regclass::text, a.attname::text, c.confrelid::regclass::text
		FROM pg_constraint c JOIN pg_attribute a ON a.attrelid = c.conrelid AND a.attnum = ANY(c.conkey)
		WHERE c.contype = 'f' AND (ARRAY_LENGTH(c.conkey, 1) = 1 OR a.attname <> 'company_id')`)
	if err != nil {
		t.Fatal(err)
	}
	type reference struct{ From, Column, To string }
	references, err := pgx.CollectRows(rows, pgx.RowToStructByPos[reference])
	if err != nil {
		t.Fatal(err)
	}
	// Columns without a foreign key, or a name the module hands on. Each has been
	// read in the code.
	handedOn := map[string]string{
		"/api/freight load_id":      "freight_charges.load_id has no foreign key; the freight pages list loads",
		"/api/freight shipment_id":  "freight_charges.shipment_id has no foreign key; the freight pages list shipments",
		"/crm product_id":           "becomes a line of the quotation",
		"/distribution customer_id": "delivery_routes.customer_id has no foreign key",
		"/finance/ar connection_id": "the payment provider, handed to connectors",
		"/mrp serial_id":            "mrp_genealogy.consumed_serial_id",
		"/qms asset_id":             "the asset to calibrate, handed to cmms",
	}
	used := moduleTables(t, "../../internal", "../../sql/queries")
	owner := regexp.MustCompile(`FROM (\w+)`)
	for _, form := range recordForms {
		tables := map[string]bool{}
		for _, module := range form.modules {
			for table := range used[strings.TrimSuffix(module, "/http")] {
				tables[table] = true
			}
			for table := range used[module] {
				tables[table] = true
			}
		}
		for name, query := range form.fields {
			table := owner.FindStringSubmatch(query)[1]
			fits := tables[table]
			for _, r := range references {
				if tables[r.From] && plainName(r.Column) == plainName(name) {
					if r.To == table {
						fits = true
					} else if !tables[table] {
						t.Errorf("%s %s: %s.%s refers to %s, not to %s", form.prefix, name, r.From, r.Column, r.To, table)
					}
				}
			}
			if !fits && handedOn[form.prefix+" "+name] == "" {
				t.Errorf("%s %s: the module has nothing to do with %s", form.prefix, name, table)
			}
		}
	}
}

// moduleTables returns the words that may be tables in the SQL of each package
// below root: in its own strings, and in the sqlc queries it calls.
func moduleTables(t *testing.T, root, queries string) map[string]map[string]bool {
	t.Helper()
	word := regexp.MustCompile(`[a-z][a-z_0-9]+`)
	named := map[string]map[string]bool{}
	files, err := filepath.Glob(queries + "/*.sql")
	if err != nil || len(files) == 0 {
		t.Fatalf("no queries: %v", err)
	}
	for _, file := range files {
		content, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for _, query := range strings.Split(string(content), "-- name: ")[1:] {
			name, body, _ := strings.Cut(query, " ")
			named[name] = map[string]bool{}
			for _, w := range word.FindAllString(body, -1) {
				named[name][w] = true
			}
		}
	}
	call := regexp.MustCompile(`\.([A-Z]\w+)\(`)
	statement := regexp.MustCompile("(?s)`[^`]*`|\"[^\"\n]*\"")
	used := map[string]map[string]bool{}
	err = filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") || strings.Contains(path, "sqlc") {
			return err
		}
		content, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		dir, err := filepath.Rel(root, filepath.Dir(path))
		if err != nil {
			return err
		}
		if used[dir] == nil {
			used[dir] = map[string]bool{}
		}
		for _, s := range statement.FindAllString(string(content), -1) {
			for _, w := range word.FindAllString(s, -1) {
				used[dir][w] = true
			}
		}
		for _, m := range call.FindAllStringSubmatch(string(content), -1) {
			for w := range named[m[1]] {
				used[dir][w] = true
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return used
}
