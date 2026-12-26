package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const testMigrations = `
-- suppliers (currently global, should be per-company)
ALTER TABLE suppliers
    ADD COLUMN IF NOT EXISTS company_id BIGINT REFERENCES companies(id) ON DELETE CASCADE;

CREATE TABLE IF NOT EXISTS work_orders (
    id BIGSERIAL PRIMARY KEY,
    company_id BIGINT NOT NULL REFERENCES companies(id),
    title TEXT NOT NULL
);

CREATE TABLE work_order_tasks (
    id BIGSERIAL PRIMARY KEY,
    work_order_id BIGINT NOT NULL REFERENCES work_orders(id),
    note TEXT
);

CREATE TABLE units (
    id BIGSERIAL PRIMARY KEY,
    code TEXT NOT NULL
);
`

func testTables(t *testing.T) map[string]bool {
	t.Helper()
	tables := map[string]bool{}
	applyMigration(tables, testMigrations)
	return tables
}

func TestCompanyTablesFromMigrations(t *testing.T) {
	tables := testTables(t)
	tests := []struct {
		table string
		want  bool
	}{
		{"suppliers", true},         // multi-line ALTER TABLE ... ADD COLUMN IF NOT EXISTS company_id (000017:9-10)
		{"work_orders", true},       // CREATE TABLE IF NOT EXISTS with company_id
		{"work_order_tasks", false}, // child table, no company_id column
		{"units", false},
	}
	for _, tc := range tests {
		if got := tables[tc.table]; got != tc.want {
			t.Errorf("tables[%q] = %v, want %v", tc.table, got, tc.want)
		}
	}
}

func TestCompanyTablesDropAndRename(t *testing.T) {
	tables := map[string]bool{}
	applyMigration(tables, `
CREATE TABLE a (id BIGINT, company_id BIGINT);
CREATE TABLE b (id BIGINT, company_id BIGINT);
CREATE TABLE c (id BIGINT, company_id BIGINT);
ALTER TABLE a DROP COLUMN company_id;
ALTER TABLE b RENAME TO b2;
DROP TABLE IF EXISTS c CASCADE;
`)
	if tables["a"] || tables["b"] || tables["c"] || !tables["b2"] {
		t.Fatalf("tables = %v, want only b2", tables)
	}
}

func TestParseBlocks(t *testing.T) {
	blocks := parseBlocks("sql/queries/x.sql", `-- header comment
-- name: GetOne :one
SELECT id FROM work_orders -- trailing comment with company_id
WHERE id = $1;

-- name: ListAll :many
SELECT id FROM work_orders WHERE company_id = $1;
`)
	if len(blocks) != 2 {
		t.Fatalf("got %d blocks, want 2", len(blocks))
	}
	if blocks[0].Name != "GetOne" || blocks[0].Line != 2 || blocks[1].Name != "ListAll" || blocks[1].Line != 6 {
		t.Fatalf("unexpected blocks: %+v", blocks)
	}
	if strings.Contains(blocks[0].SQL, "company_id") {
		t.Fatalf("comments must be stripped, got %q", blocks[0].SQL)
	}
}

func TestCheck(t *testing.T) {
	tables := testTables(t)
	tests := []struct {
		name    string
		sql     string
		flagged bool
	}{
		{"scoped query passes", `SELECT id, title FROM work_orders WHERE id = $1 AND company_id = $2;`, false},
		{"scoped query with sqlc.arg passes", `UPDATE work_orders SET title = $1 WHERE id = sqlc.arg('id') AND company_id = sqlc.arg('company_id');`, false},
		{"by-id on company table flagged", `SELECT id, title FROM work_orders WHERE id = $1;`, true},
		{"by-id update flagged", `UPDATE work_orders SET title = $2 WHERE id = $1;`, true},
		{"by-id delete via sqlc.arg flagged", `DELETE FROM suppliers WHERE id = sqlc.arg(id);`, true},
		{"by-id with quoted sqlc.arg flagged", `SELECT * FROM suppliers WHERE id = sqlc.arg('id');`, true},
		{"by-id with named param flagged", `SELECT * FROM suppliers WHERE id = @id;`, true},
		{"aliased by-id flagged", `SELECT wo.title FROM work_orders wo WHERE wo.id = $1;`, true},
		{"by-id on table without company_id passes", `SELECT id, code FROM units WHERE id = $1;`, false},
		{"child table by-id passes", `UPDATE work_order_tasks SET note = $2 WHERE id = $1;`, false},
		{"child-join query passes", `SELECT t.id, t.note FROM work_orders wo JOIN work_order_tasks t ON t.work_order_id = wo.id WHERE t.id = $1 AND wo.company_id = $2;`, false},
		{"plain insert passes", `INSERT INTO work_orders (company_id, title) VALUES ($1, $2) ON CONFLICT (id) DO UPDATE SET title = EXCLUDED.title;`, false},
		{"insert that copies a row flagged", `INSERT INTO work_orders (company_id, title) SELECT company_id, title FROM work_orders WHERE id = $1;`, true},
		{"for update is not a target", `SELECT id FROM work_order_tasks WHERE id = $1 FOR UPDATE;`, false},
		{"rows of a parent flagged", `SELECT id FROM work_orders WHERE asset_id = $1;`, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			blocks := []queryBlock{{File: "sql/queries/x.sql", Line: 1, Name: "Q", SQL: tc.sql}}
			hits, stale := check(blocks, tables, map[string]bool{})
			if got := len(hits) == 1; got != tc.flagged {
				t.Fatalf("flagged = %v, want %v (hits %+v)", got, tc.flagged, hits)
			}
			if len(stale) != 0 {
				t.Fatalf("unexpected stale entries %v", stale)
			}
		})
	}
}

func TestCheckAllowlist(t *testing.T) {
	tables := testTables(t)
	blocks := []queryBlock{{File: "sql/queries/x.sql", Line: 3, Name: "GetWO", SQL: `SELECT * FROM work_orders WHERE id = $1;`}}
	allow := parseAllowlist(`# comment line

sql/queries/x.sql:GetWO # pre-existing (audit 2026-11-04), tracked elsewhere
sql/queries/x.sql:Gone # no longer flagged
`)

	hits, stale := check(blocks, tables, allow)
	if len(hits) != 0 {
		t.Fatalf("allowlisted hit was reported: %+v", hits)
	}
	if len(stale) != 1 || stale[0] != "sql/queries/x.sql:Gone" {
		t.Fatalf("stale = %v, want [sql/queries/x.sql:Gone]", stale)
	}
}

func TestRun(t *testing.T) {
	root := t.TempDir()
	write := func(rel, content string) {
		t.Helper()
		path := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("migrations/000001_init.up.sql", testMigrations)
	write("migrations/000001_init.down.sql", "DROP TABLE work_orders;")
	write("sql/queries/cmms.sql", `-- name: GetWO :one
SELECT * FROM work_orders WHERE id = $1;

-- name: GetWOScoped :one
SELECT * FROM work_orders WHERE id = $1 AND company_id = $2;
`)
	write("internal/cmms/repository.go", `package cmms

func (r *Repo) Title(ctx context.Context, id int64) {
	r.db.QueryRow(ctx, "SELECT title FROM work_orders WHERE id=$1", id)
}

func (r *Repo) Rename(ctx context.Context, companyID, id int64) {
	r.db.Exec(ctx, "UPDATE work_orders SET title='x' WHERE id=$1 AND company_id=$2", id, companyID)
}

func close(ctx context.Context, tx pgx.Tx, id int64) {
	tx.Exec(ctx, "UPDATE work_orders SET title='x' WHERE id=$1", id)
}

func (r *Repo) List(ctx context.Context, order string, id int64) {
	r.db.Query(ctx, "SELECT id FROM work_orders WHERE id=$1 ORDER BY "+order, id)
}
`)
	write("internal/cmms/repository_test.go", `package cmms

func seed(db DB) { db.Exec(ctx, "DELETE FROM work_orders WHERE id=$1", 1) }
`)
	write("internal/sqlc/cmms.sql.go", `package sqlc

func (q *Queries) GetWO(ctx context.Context, id int64) {
	q.db.QueryRow(ctx, "SELECT * FROM work_orders WHERE id = $1", id)
}
`)

	const inGo = "internal/cmms/repository.go:4 Title work_orders\ninternal/cmms/repository.go:16 List work_orders\n"
	var out, errOut bytes.Buffer
	if code := run(root, "allow.txt", &out, &errOut); code != 1 {
		t.Fatalf("exit = %d, want 1 (stderr %q)", code, errOut.String())
	}
	if got, want := out.String(), "sql/queries/cmms.sql:1 GetWO work_orders\n"+inGo; got != want {
		t.Fatalf("stdout = %q, want %q", got, want)
	}

	write("allow.txt", "internal/cmms/repository.go:Title # pre-existing\ninternal/cmms/repository.go:List # pre-existing\nsql/queries/cmms.sql:GetWO # pre-existing\nsql/queries/cmms.sql:Old # stale\n")
	out.Reset()
	errOut.Reset()
	if code := run(root, "allow.txt", &out, &errOut); code != 0 {
		t.Fatalf("exit = %d, want 0 (stdout %q stderr %q)", code, out.String(), errOut.String())
	}
	if !strings.Contains(errOut.String(), "warning: allowlist entry sql/queries/cmms.sql:Old no longer matches") {
		t.Fatalf("missing stale warning, stderr %q", errOut.String())
	}
}

// TestTheFilterHasToNameTheCompany: to select it, to set it or to join by it says nothing about whose row it is.
func TestTheFilterHasToNameTheCompany(t *testing.T) {
	tables := map[string]bool{"work_orders": true, "suppliers": true}
	for sql, flagged := range map[string]bool{
		`SELECT id, company_id FROM work_orders WHERE id = $1`:                                                   true,
		`SELECT w.id FROM work_orders w JOIN companies c ON c.id = w.company_id WHERE w.id = $1`:                 true,
		`UPDATE work_orders SET company_id = $2 WHERE id = $1`:                                                   true,
		`SELECT id FROM work_orders WHERE id = $1 ORDER BY company_id`:                                           true,
		`SELECT id FROM work_orders WHERE id = $1 AND company_id = $2`:                                           false,
		`SELECT id FROM work_orders WHERE id = @id AND (company_id = @company_id::bigint OR company_id IS NULL)`: false,
		`SELECT id FROM work_orders WHERE id = sqlc.arg(id) AND company_id = sqlc.arg('company_id')`:             false,
		`SELECT i.id FROM work_orders i JOIN suppliers s ON s.id = i.id AND s.company_id = $2 WHERE i.id = $1`:   false,
		`SELECT id FROM work_orders WHERE id = $1 AND $2::bigint = company_id`:                                   false,
		`SELECT id FROM work_orders WHERE id = $1 AND COALESCE(company_id, 0) = $2`:                              false,
		`UPDATE work_orders SET title = $3 WHERE id = $1 AND company_id = $2 RETURNING company_id`:               false,
	} {
		hits, _ := check([]queryBlock{{File: "x.sql", Name: "Q", SQL: sql}}, tables, nil)
		if (len(hits) == 1) != flagged {
			t.Errorf("flagged = %v, want %v: %s", len(hits) == 1, flagged, sql)
		}
	}
}

// TestWhatNamesARow: other ways than its id to name a row, or the rows of one that has a company.
func TestWhatNamesARow(t *testing.T) {
	tables := map[string]bool{"work_orders": true, "suppliers": true, "branches": true}
	for sql, table := range map[string]string{
		`SELECT id FROM work_orders WHERE $1 = id`:                                                                                               "work_orders",
		`SELECT id FROM work_orders WHERE id = ANY($1)`:                                                                                          "work_orders",
		`SELECT id FROM work_orders WHERE id = ANY(@ids::bigint[]) ORDER BY id`:                                                                  "work_orders",
		`SELECT id FROM work_orders WHERE id IN ($1, $2)`:                                                                                        "work_orders",
		`SELECT id FROM work_orders WHERE number = $1`:                                                                                           "work_orders",
		`SELECT id FROM suppliers s WHERE s.tax_code = sqlc.arg(tax_code)`:                                                                       "suppliers",
		`UPDATE work_orders SET status = 'DONE' WHERE plan_id = $1`:                                                                              "work_orders",
		`SELECT u.id FROM units u JOIN work_orders w ON w.unit_id = u.id WHERE u.id = $1`:                                                        "work_orders", // the id of something else than the table of a company
		`SELECT w.title FROM units u JOIN work_orders w ON w.unit_id = u.id WHERE w.id = $1`:                                                     "work_orders",
		`SELECT u.code, (SELECT w.title FROM work_orders w WHERE w.id = $1) FROM units u`:                                                        "work_orders", // in the list
		`SELECT EXISTS (SELECT 1 FROM work_orders WHERE id = $1)`:                                                                                "work_orders",
		`WITH w AS (SELECT * FROM work_orders WHERE id = $1) SELECT title FROM w`:                                                                "work_orders",
		`SELECT id FROM work_orders WHERE id = $1 AND company_id = $2 UNION ALL SELECT id FROM suppliers WHERE id = $1`:                          "suppliers", // a part of its own
		`DELETE FROM work_orders USING suppliers s WHERE work_orders.id = $1 AND s.id = work_orders.supplier_id`:                                 "work_orders",
		`SELECT EXTRACT(YEAR FROM w.day) FROM work_orders w WHERE w.id = $1`:                                                                     "work_orders",
		`UPDATE work_orders SET title = $2, supplier_id = $3 WHERE company_id = $1`:                                                              "", // to set a column names nothing
		`SELECT id FROM work_orders WHERE status = $1 AND user_id = $2`:                                                                          "", // somebody's, in every company
		`SELECT id FROM work_orders WHERE role_id = $1`:                                                                                          "",
		`SELECT code FROM units WHERE code = $1`:                                                                                                 "",
		`SELECT id FROM work_orders WHERE title = 'WHERE id = $1'`:                                                                               "", // a text
		`SELECT t.note FROM work_order_tasks t WHERE t.id = $1 AND EXISTS (SELECT 1 FROM work_orders w WHERE w.id = t.work_order_id)`:            "", // by the id of its task
		`SELECT w.id FROM work_orders w WHERE w.company_id = $1 AND EXISTS (SELECT 1 FROM suppliers s WHERE s.id = w.supplier_id AND s.id = $2)`: "", // around it
	} {
		if got := rowOf(sql, tables, true); got != table {
			t.Errorf("rowOf = %q, want %q: %s", got, table, sql)
		}
	}
}

// TestWhatSaysWhose: what counts as naming the company, and what only looks like it.
func TestWhatSaysWhose(t *testing.T) {
	tables := map[string]bool{"work_orders": true, "suppliers": true, "branches": true, "elimination_rules": true, "journal_lines": true}
	const row = `SELECT w.id FROM work_orders w WHERE w.id = $1 AND `
	for sql, flagged := range map[string]bool{
		row + `w.company_id = $2`:                                               false,
		row + `w.company_id = ANY($2)`:                                          false,
		row + `w.company_id IS NOT DISTINCT FROM NULLIF($2::bigint, 0)`:         false,
		row + `COALESCE(w.company_id, $2) = $2`:                                 false,
		row + `(w.company_id = $2 OR w.company_id IS NULL)`:                     false,
		row + `($2 = 0 OR w.company_id = $2)`:                                   true, // everybody's for a 0
		row + `($2::bigint IS NULL OR w.company_id = $2)`:                       true,
		row + `(w.company_id = $2 OR $2 = 0)`:                                   true,
		row + `($3 OR w.company_id = $2)`:                                       true,
		row + `w.company_id IS DISTINCT FROM $2`:                                true,
		row + `w.company_id <> $2`:                                              true,
		row + `w.company_id = (SELECT company_id FROM suppliers WHERE id = $2)`: true, // that of another row
		row + `w.company_id = (SELECT b.company_id FROM warehouses h JOIN branches b ON b.id = h.branch_id WHERE h.id = $2)`:         false,
		row + `w.company_id = ANY(SELECT b.company_id FROM warehouses h JOIN branches b ON b.id = h.branch_id WHERE h.id = ANY($2))`: false,
		row + `w.approver_id = 1 AND w.user_id = $2`: false, // somebody asks for their own
		row + `(w.user_id = $2 OR w.done)`:           true,
		`SELECT w.id FROM work_orders w JOIN companies c ON c.id = w.company_id WHERE w.id = $1 AND c.id = $2`: false,
		`SELECT id FROM elimination_rules WHERE id = $1 AND $2 IN (source_company_id, target_company_id)`:      false,
		`SELECT je_id FROM journal_lines WHERE account_id = $1 AND dim_company_id = $2`:                        false,
	} {
		if got := rowOf(sql, tables, true) != ""; got != flagged {
			t.Errorf("flagged = %v, want %v: %s", got, flagged, sql)
		}
	}
}

// TestWhoAsksForTheOwner has to compare the answer. A query in sql/queries says in its name and its list that it returns
// the company, and nothing else.
func TestWhoAsksForTheOwner(t *testing.T) {
	tables := map[string]bool{"work_orders": true}
	for sql, flagged := range map[string][2]bool{ // in sql/queries, in Go
		`SELECT c.id FROM companies c JOIN work_orders w ON w.company_id = c.id WHERE w.id = $1`: {false, false},
		`SELECT company_id FROM work_orders WHERE id = $1`:                                       {true, false},
		`SELECT id, company_id, branch_id FROM work_orders WHERE id = ANY($1)`:                   {true, false},
		`SELECT COALESCE(w.company_id, w.branch_id) FROM work_orders w WHERE w.id = $1`:          {true, false},
		`SELECT company_id, title FROM work_orders WHERE id = $1`:                                {true, true},
		`SELECT id FROM work_orders WHERE id = $1`:                                               {true, true},
		`SELECT COALESCE(company_id, supplier_id) FROM work_orders WHERE id = $1`:                {true, true},
		`UPDATE work_orders SET title = $2 WHERE id = $1 RETURNING company_id`:                   {true, true},
	} {
		for i, inGo := range []bool{false, true} {
			if got := rowOf(sql, tables, inGo) != ""; got != flagged[i] {
				t.Errorf("in Go %v: flagged = %v, want %v: %s", inGo, got, flagged[i], sql)
			}
		}
	}
}

// TestStatementsInGo: a transaction goes on with a row that it has found, and what is assembled at run time is checked as
// far as it is known.
func TestStatementsInGo(t *testing.T) {
	tables := map[string]bool{"work_orders": true}
	byID := `UPDATE work_orders SET title = $2 WHERE id = $1`
	for _, c := range []struct {
		on, sql string
		flagged bool
	}{
		{"tx", byID, false},
		{"t.tx", byID, false},
		{"r.pool", byID, true},
		{"db", byID, true},
		{"r.ctx", byID, true},
		{"", byID, true}, // kept in a variable
		{"r.pool", "SELECT … FROM work_orders WHERE id=$ … AND company_id=$ … ", false},
		{"r.pool", "SELECT … FROM work_orders WHERE id=$ … ", true},
		{"r.pool", "SELECT id FROM work_orders WHERE … ", false},
	} {
		hits, _ := check([]queryBlock{{File: "internal/x/y.go", Name: "F", On: c.on, SQL: c.sql}}, tables, nil)
		if (len(hits) == 1) != c.flagged {
			t.Errorf("sent to %q: flagged = %v, want %v: %s", c.on, len(hits) == 1, c.flagged, c.sql)
		}
	}
}
