// Command tenancycheck flags SQL that finds or changes a row of a company
// without comparing the company with a parameter.
//
// It collects the tables and views that carry a company_id column from
// migrations/*.up.sql, and reads the queries in sql/queries/*.sql and the
// statements that are written in Go, also the known parts of those that are
// assembled at run time. rowOf in statement.go says what names a row, and
// saysWhose what counts as its company: that of the row, or of something that
// it cannot be there without. Known hits would live in
// scripts/tenancycheck/allowlist.txt as "file:QueryName # reason".
//
// It does not see:
//   - lists that are not limited to a company at all;
//   - records that have no company_id of their own: the lines of a document, or
//     those that are of a company through their warehouse or their account;
//   - statements in Go that are sent to a transaction: it goes on with a row
//     that it has found before;
//   - conditions that are collected in a slice and joined with strings.Join, or
//     written to a strings.Builder; += in the same function it does see;
//   - a SELECT from a table whose name is filled in at run time; an UPDATE or
//     DELETE of one counts as that of a company;
//   - a row that is named by several columns at once, (id, kind) = ($1, $2), or
//     inside of a function other than CAST;
//   - what the parts of an OR leave open, but for a company that may be NULL or
//     is skipped when a parameter is.
//
// Exit status: 0 clean, 1 unallowlisted hits, 2 usage or I/O error.
package main

import (
	"bufio"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/odyssey-erp/odyssey-erp/scripts/sqlcheck"
)

const defaultAllowlist = "scripts/tenancycheck/allowlist.txt"

func main() {
	root := flag.String("root", ".", "repository root")
	allowPath := flag.String("allowlist", defaultAllowlist, "allowlist file, relative to root")
	flag.Parse()
	os.Exit(run(*root, *allowPath, os.Stdout, os.Stderr))
}

func run(root, allowPath string, stdout, stderr io.Writer) int {
	tables, err := loadCompanyTables(filepath.Join(root, "migrations"))
	if err != nil {
		fmt.Fprintf(stderr, "tenancycheck: %v\n", err)
		return 2
	}
	blocks, err := loadQueryBlocks(root, filepath.Join("sql", "queries"))
	if err != nil {
		fmt.Fprintf(stderr, "tenancycheck: %v\n", err)
		return 2
	}
	inGo, err := loadGoStatements(root)
	if err != nil {
		fmt.Fprintf(stderr, "tenancycheck: %v\n", err)
		return 2
	}
	blocks = append(blocks, inGo...)
	tables[someTable] = true
	allow, err := loadAllowlist(filepath.Join(root, allowPath))
	if err != nil {
		fmt.Fprintf(stderr, "tenancycheck: %v\n", err)
		return 2
	}

	hits, stale := check(blocks, tables, allow)
	for _, key := range stale {
		fmt.Fprintf(stderr, "warning: allowlist entry %s no longer matches a flagged query\n", key)
	}
	for _, h := range hits {
		fmt.Fprintf(stdout, "%s:%d %s %s\n", h.File, h.Line, h.Name, h.Table)
	}
	if len(hits) > 0 {
		fmt.Fprintf(stderr, "tenancycheck: %d quer(ies) name a row of a company without its company; compare company_id with a parameter\n", len(hits))
		return 1
	}
	return 0
}

// queryBlock is one sqlc query ("-- name: X :cmd" up to the next one).
type queryBlock struct {
	File string // slash-separated path relative to the repository root
	Line int    // line of the "-- name:" comment
	Name string
	SQL  string // body with comments removed
	On   string // what a statement in Go is sent to
}

type hit struct {
	File  string
	Line  int
	Name  string
	Table string
}

func (h hit) key() string { return h.File + ":" + h.Name }

var (
	lineComment   = regexp.MustCompile(`--[^\n]*`)
	blockComment  = regexp.MustCompile(`(?s)/\*.*?\*/`)
	createTableRe = regexp.MustCompile(`(?i)\bCREATE\s+(?:(?:GLOBAL|LOCAL)\s+)?(?:(?:TEMP|TEMPORARY|UNLOGGED)\s+)?TABLE\s+(?:IF\s+NOT\s+EXISTS\s+)?([\w."]+)\s*\(`)
	alterTableRe  = regexp.MustCompile(`(?i)\bALTER\s+TABLE\s+(?:IF\s+EXISTS\s+)?(?:ONLY\s+)?([\w."]+)([^;]*)`)
	addCompanyRe  = regexp.MustCompile(`(?i)\bADD\s+(?:COLUMN\s+)?(?:IF\s+NOT\s+EXISTS\s+)?"?company_id"?\s`)
	dropCompanyRe = regexp.MustCompile(`(?i)\bDROP\s+(?:COLUMN\s+)?(?:IF\s+EXISTS\s+)?"?company_id"?\b`)
	viewRe        = regexp.MustCompile(`(?i)\bCREATE\s+(?:OR\s+REPLACE\s+)?(?:MATERIALIZED\s+)?VIEW\s+(?:IF\s+NOT\s+EXISTS\s+)?([\w."]+)\s*(?:\([^)]*\)\s*)?AS\b([^;]*)`)
	renameRe      = regexp.MustCompile(`(?i)^\s*RENAME\s+TO\s+([\w."]+)`)
	dropTableRe   = regexp.MustCompile(`(?i)\bDROP\s+(?:TABLE|(?:MATERIALIZED\s+)?VIEW)\s+(?:IF\s+EXISTS\s+)?([\w.", ]+?)\s*(?:CASCADE|RESTRICT)?\s*;`)
	companyColRe  = regexp.MustCompile(`(?i)\bcompany_id\b`)
	nameRe        = regexp.MustCompile(`^--\s*name:\s*(\w+)\s+:\w+`)
	// tx, t.tx, tx.tx; the pools are called pool or db
	inTransactionRe = regexp.MustCompile(`(?i)(^|\.)tx$`)
)

// Words that can follow FROM/UPDATE without naming a table
// (FOR UPDATE SKIP LOCKED, DO UPDATE SET, EXTRACT(x FROM col), FROM unnest(...)).
var notTables = map[string]bool{
	"set": true, "skip": true, "nowait": true, "of": true, "lateral": true,
	"unnest": true, "generate_series": true, "jsonb_array_elements": true,
	"jsonb_each": true, "json_each": true, "jsonb_to_recordset": true,
}

func stripComments(s string) string {
	return lineComment.ReplaceAllString(blockComment.ReplaceAllString(s, " "), "")
}

func normalizeName(raw string) string {
	name := strings.ToLower(strings.ReplaceAll(raw, `"`, ""))
	if i := strings.LastIndex(name, "."); i >= 0 {
		name = name[i+1:]
	}
	return name
}

// loadCompanyTables applies every *.up.sql in dir in file-name order.
func loadCompanyTables(dir string) (map[string]bool, error) {
	files, err := filepath.Glob(filepath.Join(dir, "*.up.sql"))
	if err != nil {
		return nil, fmt.Errorf("listing migrations: %w", err)
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("no migrations found in %s", dir)
	}
	sort.Strings(files)
	tables := map[string]bool{}
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			return nil, fmt.Errorf("reading migration: %w", err)
		}
		applyMigration(tables, string(data))
	}
	return tables, nil
}

type event struct {
	pos   int
	apply func()
}

// applyMigration updates tables, and views, with the company_id columns one
// migration creates, adds, drops or renames, in statement order.
func applyMigration(tables map[string]bool, sql string) {
	sql = stripComments(sql)
	var events []event

	for _, m := range createTableRe.FindAllStringSubmatchIndex(sql, -1) {
		name := normalizeName(sql[m[2]:m[3]])
		body := parenBody(sql, m[1]-1)
		has := companyColRe.MatchString(body)
		events = append(events, event{m[0], func() {
			if has {
				tables[name] = true
			}
		}})
	}
	for _, m := range alterTableRe.FindAllStringSubmatchIndex(sql, -1) {
		name := normalizeName(sql[m[2]:m[3]])
		rest := sql[m[4]:m[5]]
		switch {
		case addCompanyRe.MatchString(rest + " "):
			events = append(events, event{m[0], func() { tables[name] = true }})
		case dropCompanyRe.MatchString(rest):
			events = append(events, event{m[0], func() { delete(tables, name) }})
		}
		if r := renameRe.FindStringSubmatch(rest); r != nil {
			to := normalizeName(r[1])
			events = append(events, event{m[0] + 1, func() {
				if tables[name] {
					delete(tables, name)
					tables[to] = true
				}
			}})
		}
	}
	for _, m := range viewRe.FindAllStringSubmatchIndex(sql, -1) {
		name := normalizeName(sql[m[2]:m[3]])
		body := sql[m[4]:m[5]]
		events = append(events, event{m[0], func() {
			if delete(tables, name); returnsCompany(body, tables) {
				tables[name] = true
			}
		}})
	}
	for _, m := range dropTableRe.FindAllStringSubmatchIndex(sql, -1) {
		var names []string
		for _, n := range strings.Split(sql[m[2]:m[3]], ",") {
			names = append(names, normalizeName(strings.TrimSpace(n)))
		}
		events = append(events, event{m[0], func() {
			for _, n := range names {
				delete(tables, n)
			}
		}})
	}

	sort.SliceStable(events, func(i, j int) bool { return events[i].pos < events[j].pos })
	for _, e := range events {
		e.apply()
	}
}

// returnsCompany reports whether the query of a view has a company_id among its columns.
func returnsCompany(query string, tables map[string]bool) bool {
	s := scopes(query)[0]
	at := topLevel(filterRe, s.text)
	if at == nil {
		return false
	}
	list := s.text[:at[0]]
	if !strings.Contains(list, "*") {
		return companyColRe.MatchString(list)
	}
	for _, table := range s.tables {
		if tables[table] {
			return true
		}
	}
	return companyColRe.MatchString(list)
}

// parenBody returns the text between the "(" at open and its matching ")".
func parenBody(s string, open int) string {
	depth := 0
	for i := open; i < len(s); i++ {
		switch s[i] {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return s[open+1 : i]
			}
		}
	}
	return s[open+1:]
}

func loadQueryBlocks(root, rel string) ([]queryBlock, error) {
	files, err := filepath.Glob(filepath.Join(root, rel, "*.sql"))
	if err != nil {
		return nil, fmt.Errorf("listing queries: %w", err)
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("no query files found in %s", filepath.Join(root, rel))
	}
	sort.Strings(files)
	var blocks []queryBlock
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			return nil, fmt.Errorf("reading queries: %w", err)
		}
		relPath, err := filepath.Rel(root, f)
		if err != nil {
			return nil, fmt.Errorf("resolving %s: %w", f, err)
		}
		blocks = append(blocks, parseBlocks(filepath.ToSlash(relPath), string(data))...)
	}
	return blocks, nil
}

// loadGoStatements returns the SQL that the programs have in Go, named after the function that it is in.
func loadGoStatements(root string) ([]queryBlock, error) {
	var blocks []queryBlock
	for _, dir := range []string{"cmd", "internal", "jobs", "report"} {
		if _, err := os.Stat(filepath.Join(root, dir)); os.IsNotExist(err) {
			continue
		}
		statements, dynamic, err := sqlcheck.Collect(filepath.Join(root, dir))
		if err != nil {
			return nil, fmt.Errorf("reading SQL in %s: %w", dir, err)
		}
		for _, s := range append(statements, dynamic...) {
			if strings.HasPrefix(s.File, "sqlc/") { // generated from sql/queries
				continue
			}
			blocks = append(blocks, queryBlock{File: dir + "/" + s.File, Line: s.Line, Name: s.Func, SQL: stripComments(s.SQL + s.Later), On: s.On})
		}
	}
	return blocks, nil
}

// parseBlocks splits a sqlc query file into its "-- name:" blocks.
func parseBlocks(file, content string) []queryBlock {
	var (
		blocks []queryBlock
		cur    *queryBlock
		body   strings.Builder
	)
	flush := func() {
		if cur != nil {
			cur.SQL = stripComments(body.String())
			blocks = append(blocks, *cur)
		}
		body.Reset()
	}
	sc := bufio.NewScanner(strings.NewReader(content))
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for line := 1; sc.Scan(); line++ {
		text := sc.Text()
		if m := nameRe.FindStringSubmatch(strings.TrimSpace(text)); m != nil {
			flush()
			cur = &queryBlock{File: file, Line: line, Name: m[1]}
			continue
		}
		if cur != nil {
			body.WriteString(text)
			body.WriteByte('\n')
		}
	}
	flush()
	return blocks
}

// check returns the unallowlisted hits and the allowlist keys that matched
// no hit, both sorted.
func check(blocks []queryBlock, tables map[string]bool, allow map[string]bool) ([]hit, []string) {
	var hits []hit
	used := map[string]bool{}
	for _, b := range blocks {
		if inTransactionRe.MatchString(b.On) {
			continue
		}
		table := rowOf(b.SQL, tables, strings.HasSuffix(b.File, ".go"))
		if table == "" {
			continue
		}
		h := hit{File: b.File, Line: b.Line, Name: b.Name, Table: table}
		if allow[h.key()] {
			used[h.key()] = true
			continue
		}
		hits = append(hits, h)
	}
	var stale []string
	for key := range allow {
		if !used[key] {
			stale = append(stale, key)
		}
	}
	sort.Strings(stale)
	return hits, stale
}

// loadAllowlist reads "file:QueryName # reason" lines; blank lines and lines
// starting with # are ignored. A missing file is an empty allowlist.
func loadAllowlist(path string) (map[string]bool, error) {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return map[string]bool{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading allowlist: %w", err)
	}
	return parseAllowlist(string(data)), nil
}

func parseAllowlist(content string) map[string]bool {
	allow := map[string]bool{}
	for _, line := range strings.Split(content, "\n") {
		if i := strings.Index(line, "#"); i >= 0 {
			line = line[:i]
		}
		if line = strings.TrimSpace(line); line != "" {
			allow[line] = true
		}
	}
	return allow
}
