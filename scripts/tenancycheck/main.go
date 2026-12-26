// Command tenancycheck flags sqlc queries that look up a row of a
// company-scoped table by id without comparing company_id with a parameter.
//
// It collects the tables that carry a company_id column from
// migrations/*.up.sql, splits sql/queries/*.sql into "-- name:" blocks and,
// for every non-INSERT block whose primary table (first FROM or UPDATE target)
// is company-scoped, reports the block when it filters on "id = <param>" and
// its filter does not compare a company_id with a parameter. To select the
// company, or to join by it, says nothing about whose row it is. Known hits live in
// scripts/tenancycheck/allowlist.txt as "file:QueryName # reason".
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
		fmt.Fprintf(stderr, "tenancycheck: %d by-id quer(ies) on company-scoped tables without company_id; scope them or add \"file:QueryName # reason\" to %s\n", len(hits), allowPath)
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
	renameRe      = regexp.MustCompile(`(?i)^\s*RENAME\s+TO\s+([\w."]+)`)
	dropTableRe   = regexp.MustCompile(`(?i)\bDROP\s+TABLE\s+(?:IF\s+EXISTS\s+)?([\w.", ]+?)\s*(?:CASCADE|RESTRICT)?\s*;`)
	companyColRe  = regexp.MustCompile(`(?i)\bcompany_id\b`)
	nameRe        = regexp.MustCompile(`^--\s*name:\s*(\w+)\s+:\w+`)
	insertRe      = regexp.MustCompile(`(?is)^\s*(?:WITH\b.*?\)\s*)?INSERT\s+INTO\b`)
	targetRe      = regexp.MustCompile(`(?i)\b(FROM|UPDATE)\s+(?:ONLY\s+)?([A-Za-z_"][\w."]*)`)
	whereRe       = regexp.MustCompile(`(?i)\bWHERE\b`)
	param         = `(?:\$\d+|@\w+|sqlc\.n?arg\(\s*'?\w+'?\s*\))`
	companyIsRe   = regexp.MustCompile(`(?i)\bcompany_id\b(?:\s|\)|::\w+|,\s*[\w.$@:]+)*(?:=|IS\s+NOT\s+DISTINCT\s+FROM)\s*(?:ANY\s*\(\s*)?` + param + `|` + param + `(?:::\w+)?\s*(?:=|IS\s+NOT\s+DISTINCT\s+FROM)\s*(?:COALESCE\(\s*)?(?:\w+\.)?company_id\b`)
	byIDRe        = regexp.MustCompile(`(?i)\bid\s*=\s*(\$\d+|sqlc\.n?arg\(\s*'?\w+'?\s*\)|@\w+)`)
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

// applyMigration updates tables with the company_id columns one migration
// creates, adds, drops or renames, in statement order.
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

// primaryTable returns the first FROM or UPDATE target, or "" for INSERT blocks
// and blocks without one.
func primaryTable(sql string) string {
	if insertRe.MatchString(sql) {
		return ""
	}
	for _, m := range targetRe.FindAllStringSubmatch(sql, -1) {
		name := normalizeName(m[2])
		if notTables[name] {
			continue
		}
		return name
	}
	return ""
}

var fromRe = regexp.MustCompile(`(?i)\bFROM\b|\bWHERE\b`)

// afterTarget cuts the list of a SELECT or the SET of an UPDATE off: what is there restricts nothing.
func afterTarget(sql string) string {
	if at := fromRe.FindStringIndex(sql); at != nil {
		return sql[at[0]:]
	}
	return ""
}

// check returns the unallowlisted hits and the allowlist keys that matched
// no hit, both sorted.
func check(blocks []queryBlock, tables map[string]bool, allow map[string]bool) ([]hit, []string) {
	var hits []hit
	used := map[string]bool{}
	for _, b := range blocks {
		table := primaryTable(b.SQL)
		if table == "" || !tables[table] {
			continue
		}
		if !whereRe.MatchString(b.SQL) || !byIDRe.MatchString(b.SQL) || companyIsRe.MatchString(afterTarget(b.SQL)) {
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
