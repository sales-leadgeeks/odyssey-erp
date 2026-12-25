//go:build integration

// Package sqlcheck plans every static SQL statement in the module against the
// migrated schema. A statement naming a column that does not exist, or one
// PostgreSQL refuses for another reason, compiles fine and only fails for the
// first user who reaches it.
package sqlcheck

import (
	"context"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

// statement tells SQL from messages such as "update checklist".
var statement = regexp.MustCompile(`(?s)^\s*(--[^\n]*\n\s*)*(SELECT\s|(?i:select\s.*\sfrom\s|insert\s+into\s|delete\s+from\s|update\s+[\w.{}]+(\s+(as\s+)?\w+)?\s+set\s|with\s+(recursive\s+)?\w+(\s*\([^)]*\))?\s+as\s))`)

// placeholder is a table name that is filled in at run time, as in {ar}_payments.
var placeholder = regexp.MustCompile(`\{[a-z]+\}`)

// constants collects the string constants of a package, so a statement built
// from them can be put together.
type constants map[string]string

// text evaluates a string built only from literals and constants.
func (c constants) text(e ast.Expr) (string, bool) {
	switch e := e.(type) {
	case *ast.BasicLit:
		if e.Kind != token.STRING {
			return "", false
		}
		s, err := strconv.Unquote(e.Value)
		return s, err == nil
	case *ast.Ident:
		s, ok := c[e.Name]
		return s, ok
	case *ast.ParenExpr:
		return c.text(e.X)
	case *ast.BinaryExpr:
		left, ok := c.text(e.X)
		if !ok || e.Op != token.ADD {
			return "", false
		}
		right, ok := c.text(e.Y)
		return left + right, ok
	}
	return "", false
}

type found struct{ where, sql string }

// collect returns the statements it can evaluate, and where dynamic SQL starts
// that it cannot.
func collect(t *testing.T, root string) (out []found, dynamic []string) {
	t.Helper()
	require.NoError(t, filepath.WalkDir(root, func(dir string, d fs.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			return err
		}
		if name := d.Name(); strings.HasPrefix(name, ".") && dir != root || name == "graphify-out" || name == "staging" {
			return filepath.SkipDir
		}
		fset := token.NewFileSet()
		packages, err := parser.ParseDir(fset, dir, func(f fs.FileInfo) bool { return !strings.HasSuffix(f.Name(), "_test.go") }, 0)
		if err != nil {
			return err
		}
		for _, pkg := range packages {
			known := constants{}
			for range 3 { // constants may be built from others declared later
				for _, file := range pkg.Files {
					ast.Inspect(file, func(n ast.Node) bool {
						decl, ok := n.(*ast.GenDecl)
						if !ok || decl.Tok != token.CONST {
							return true
						}
						for _, spec := range decl.Specs {
							v := spec.(*ast.ValueSpec)
							for i, name := range v.Names {
								if i < len(v.Values) {
									if s, ok := known.text(v.Values[i]); ok {
										known[name.Name] = s
									}
								}
							}
						}
						return true
					})
				}
			}
			for _, file := range pkg.Files {
				ast.Inspect(file, func(n ast.Node) bool {
					e, ok := n.(ast.Expr)
					if !ok {
						return true
					}
					switch e := e.(type) {
					case *ast.BasicLit, *ast.BinaryExpr:
						s, ok := known.text(e)
						if !ok {
							// The leftmost fragment tells whether it was SQL.
							s, _ = known.text(leftmost(e))
						}
						switch where := fset.Position(e.Pos()).String(); {
						case !statement.MatchString(s):
						case ok && strings.Contains(s, "{ar}") && !strings.ContainsAny(strings.ReplaceAll(s, "{ar}", ""), "{}%"):
							// Receivables and payables have tables of the same form: both have to work.
							for _, side := range []string{"ar", "ap"} {
								out = append(out, found{where, strings.ReplaceAll(s, "{ar}", side)})
							}
						case !ok, strings.Contains(s, "%s"), strings.Contains(s, "%d"), strings.Contains(s, "%v"), placeholder.MatchString(s):
							dynamic = append(dynamic, strings.TrimPrefix(where, "../../"))
						default:
							out = append(out, found{where, s})
						}
						// A concatenation that cannot be evaluated is dynamic
						// SQL; its fragments are not statements.
						_, concat := e.(*ast.BinaryExpr)
						return !concat
					}
					return true
				})
			}
		}
		return nil
	}))
	return out, dynamic
}

func leftmost(e ast.Expr) ast.Expr {
	for {
		b, ok := e.(*ast.BinaryExpr)
		if !ok {
			return e
		}
		e = b.X
	}
}

// maxDynamic is how many statements are assembled at run time and therefore
// not checked here. Lower it when one becomes static; raising it needs a test
// that runs the new statement.
const maxDynamic = 98

func TestStaticSQLPlansAgainstTheSchema(t *testing.T) {
	if os.Getenv("PG_DSN") == "" {
		t.Skip("PG_DSN is required")
	}
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, os.Getenv("PG_DSN"))
	require.NoError(t, err)
	defer func() { _ = conn.Close(ctx) }()
	_, err = conn.Exec(ctx, `SET plan_cache_mode = force_generic_plan`)
	require.NoError(t, err)

	statements, dynamic := collect(t, filepath.Join("..", ".."))
	t.Logf("%d statements checked; %d assembled at run time are not:\n%s", len(statements), len(dynamic), strings.Join(dynamic, "\n"))
	require.LessOrEqual(t, len(dynamic), maxDynamic, "more dynamic SQL than before")
	require.Greater(t, len(statements), 1500, "the collector finds the module's statements")
	var broken []string
	for i, s := range statements {
		name := fmt.Sprintf("check_%d", i)
		description, err := conn.Prepare(ctx, name, s.sql)
		if err == nil {
			// EXPLAIN of a prepared statement plans it without running it,
			// which is where FOR UPDATE on an outer join is refused.
			call := name
			if n := len(description.ParamOIDs); n > 0 {
				call += "(" + strings.TrimSuffix(strings.Repeat("NULL,", n), ",") + ")"
			}
			_, err = conn.Exec(ctx, "EXPLAIN EXECUTE "+call)
			_, _ = conn.Exec(ctx, "DEALLOCATE "+name)
		}
		if err != nil {
			broken = append(broken, fmt.Sprintf("%s: %v", strings.TrimPrefix(s.where, "../../"), err))
		}
	}
	sort.Strings(broken)
	require.Empty(t, broken, "%d of %d statements do not plan:\n%s", len(broken), len(statements), strings.Join(broken, "\n"))
}
