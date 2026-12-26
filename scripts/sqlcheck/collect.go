// Package sqlcheck finds the SQL that is written in Go. Its test plans every static statement in the module against the
// migrated schema, and scripts/tenancycheck asks whose rows they are about.
package sqlcheck

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"io/fs"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// statement tells SQL from messages such as "update checklist".
var statement = regexp.MustCompile(`(?s)^\s*(--[^\n]*\n\s*)*(SELECT\s|(?i:select\s.*\sfrom\s|insert\s+into\s|delete\s+from\s|update\s+[\w.{}]+(\s+(as\s+)?\w+)?\s+set\s|with\s+(recursive\s+)?\w+(\s*\([^)]*\))?\s+as\s))`)

// placeholder is a table name that is filled in at run time, as in {ar}_payments.
var placeholder = regexp.MustCompile(`\{[a-z]+\}`)

// constants collects the string constants that a package can name, its own and
// those of other packages of the module (signin.RuleHolds), so a statement
// built from them can be put together.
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
	case *ast.SelectorExpr:
		s, ok := c[types.ExprString(e)]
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

// Statement is SQL written in Go: where, in which function or declaration, and what. On is what it is sent to, such as
// r.pool or tx, empty when it is stored first.
// Later is what the function may add to it with +=.
type Statement struct {
	File, Func, On, SQL, Later string
	Line                       int
}

// Hole stands for a part of a statement that is only known at run time.
const Hole = " \u2026 "

// outline is text with a Hole for every part that cannot be evaluated.
func (c constants) outline(e ast.Expr) string {
	if s, ok := c.text(e); ok {
		return s
	}
	switch e := e.(type) {
	case *ast.ParenExpr:
		return c.outline(e.X)
	case *ast.BinaryExpr:
		return c.outline(e.X) + c.outline(e.Y)
	}
	return Hole
}

// fragment is the outline of what is added to a statement, also of the format of a Sprintf.
func (c constants) fragment(e ast.Expr) string {
	if call, ok := e.(*ast.CallExpr); ok && len(call.Args) > 0 {
		if s, ok := c.text(call.Args[0]); ok {
			return s
		}
	}
	return c.outline(e)
}

// Where is the place of a statement, as compilers write it.
func (s Statement) Where() string { return s.File + ":" + strconv.Itoa(s.Line) }

// parse reads the files of a directory without the tests, by package.
func parse(fset *token.FileSet, dir string) (map[string][]*ast.File, error) {
	names, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil {
		return nil, err
	}
	packages := map[string][]*ast.File{}
	for _, name := range names {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			return nil, err
		}
		packages[file.Name.Name] = append(packages[file.Name.Name], file)
	}
	return packages, nil
}

// module is the import path of the packages below root.
const module = "github.com/odyssey-erp/odyssey-erp/"

// reader reads the constants of packages once each.
type reader struct {
	root string
	read map[string]constants
}

// imported returns the constants of the package in a directory of the module.
func (r *reader) imported(dir string) (constants, error) {
	if known, ok := r.read[dir]; ok {
		return known, nil
	}
	packages, err := parse(token.NewFileSet(), filepath.Join(r.root, dir))
	if err != nil {
		return nil, err
	}
	for _, files := range packages { // one, as it is imported
		if r.read[dir], err = r.of(files); err != nil {
			return nil, err
		}
	}
	return r.read[dir], nil
}

// of returns the constants that the files of a package can name.
func (r *reader) of(files []*ast.File) (constants, error) {
	known := constants{}
	for _, file := range files {
		for _, spec := range file.Imports {
			path, err := strconv.Unquote(spec.Path.Value)
			if err != nil || !strings.HasPrefix(path, module) {
				continue
			}
			theirs, err := r.imported(strings.TrimPrefix(path, module))
			if err != nil {
				return nil, err
			}
			name := path[strings.LastIndex(path, "/")+1:]
			if spec.Name != nil {
				name = spec.Name.Name
			}
			for constant, text := range theirs {
				if ast.IsExported(constant) {
					known[name+"."+constant] = text
				}
			}
		}
	}
	for range 3 { // constants may be built from others declared later
		for _, file := range files {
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
	return known, nil
}

// Collect returns the statements of the module in root: those that it can evaluate, and the outlines of those that are
// assembled at run time.
func Collect(root string) (out, dynamic []Statement, err error) {
	constantsOf := reader{root: root, read: map[string]constants{}}
	err = filepath.WalkDir(root, func(dir string, d fs.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			return err
		}
		if name := d.Name(); strings.HasPrefix(name, ".") && dir != root || name == "graphify-out" || name == "staging" {
			return filepath.SkipDir
		}
		fset := token.NewFileSet()
		packages, err := parse(fset, dir)
		if err != nil {
			return err
		}
		for _, files := range packages {
			known, err := constantsOf.of(files)
			if err != nil {
				return err
			}
			for _, file := range files {
				in, on := "", map[token.Pos]string{}
				// The statements that wait in a variable of the function, by the place where they are put into it.
				kept, waiting := map[token.Pos]string{}, map[string][]func(string){}
				ast.Inspect(file, func(n ast.Node) bool {
					switch d := n.(type) {
					case *ast.CallExpr:
						// tx.Query(ctx, side.sql(`...`)) goes to tx.
						to := on[d.Pos()]
						if fun, ok := d.Fun.(*ast.SelectorExpr); ok && to == "" {
							to = types.ExprString(fun.X)
						}
						for _, arg := range d.Args {
							on[arg.Pos()] = to
							kept[arg.Pos()] = kept[d.Pos()]
						}
					case *ast.AssignStmt:
						for i, value := range d.Rhs {
							if name, ok := d.Lhs[min(i, len(d.Lhs)-1)].(*ast.Ident); ok && d.Tok == token.ADD_ASSIGN {
								for _, add := range waiting[name.Name] {
									add(known.fragment(value))
								}
							} else if ok {
								kept[value.Pos()], waiting[name.Name] = name.Name, nil
							}
						}
					case *ast.FuncDecl:
						in, waiting = d.Name.Name, map[string][]func(string){}
					case *ast.GenDecl:
						if d.Tok == token.CONST || d.Tok == token.VAR {
							if v, ok := d.Specs[0].(*ast.ValueSpec); ok && fset.Position(d.Pos()).Column == 1 {
								in = v.Names[0].Name
							}
						}
					}
					e, ok := n.(ast.Expr)
					if !ok {
						return true
					}
					switch e := e.(type) {
					case *ast.BasicLit, *ast.BinaryExpr:
						s, ok := known.text(e)
						if !ok {
							s = known.outline(e)
						}
						at := fset.Position(e.Pos())
						name, err := filepath.Rel(root, at.Filename)
						if err != nil {
							name = at.Filename
						}
						here := func(sql string) Statement {
							return Statement{File: filepath.ToSlash(name), Func: in, On: on[e.Pos()], SQL: sql, Line: at.Line}
						}
						keep := func(list *[]Statement) {
							if name, at := kept[e.Pos()], len(*list)-1; name != "" {
								waiting[name] = append(waiting[name], func(more string) { (*list)[at].Later += more })
							}
						}
						switch {
						case !statement.MatchString(s):
						case ok && strings.Contains(s, "{ar}") && !strings.ContainsAny(strings.ReplaceAll(s, "{ar}", ""), "{}%"):
							// Receivables and payables have tables of the same form: both have to work.
							for _, side := range []string{"ar", "ap"} {
								out = append(out, here(strings.ReplaceAll(s, "{ar}", side)))
								keep(&out)
							}
						case !ok, strings.Contains(s, "%s"), strings.Contains(s, "%d"), strings.Contains(s, "%v"), placeholder.MatchString(s):
							dynamic = append(dynamic, here(s))
							keep(&dynamic)
						default:
							out = append(out, here(s))
							keep(&out)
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
	})
	return out, dynamic, err
}
