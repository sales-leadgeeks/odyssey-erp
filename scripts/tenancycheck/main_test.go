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
		{"insert skipped", `INSERT INTO work_orders (company_id, title) SELECT company_id, title FROM work_orders WHERE id = $1 ON CONFLICT (id) DO UPDATE SET title = EXCLUDED.title;`, false},
		{"for update is not a target", `SELECT id FROM work_order_tasks WHERE id = $1 FOR UPDATE;`, false},
		{"filter on other id column passes", `SELECT id FROM work_orders WHERE asset_id = $1;`, false},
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

	var out, errOut bytes.Buffer
	if code := run(root, "allow.txt", &out, &errOut); code != 1 {
		t.Fatalf("exit = %d, want 1 (stderr %q)", code, errOut.String())
	}
	if got, want := out.String(), "sql/queries/cmms.sql:1 GetWO work_orders\n"; got != want {
		t.Fatalf("stdout = %q, want %q", got, want)
	}

	write("allow.txt", "sql/queries/cmms.sql:GetWO # pre-existing\nsql/queries/cmms.sql:Old # stale\n")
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
