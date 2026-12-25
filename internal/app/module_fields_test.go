package app

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// moduleFields returns, for each package below root, the names of the ids its
// handlers read from forms and JSON. JSON names come from the fields of every
// type that a call with "decode" in its name fills.
func moduleFields(t *testing.T, root string) map[string]map[string]bool {
	t.Helper()
	fset := token.NewFileSet()
	packages := map[string]*sourcePackage{}
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") || strings.Contains(path, "sqlc") {
			return err
		}
		file, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return err
		}
		dir, err := filepath.Rel(root, filepath.Dir(path))
		if err != nil {
			return err
		}
		dir = filepath.ToSlash(dir)
		if packages[dir] == nil {
			packages[dir] = &sourcePackage{types: map[string]*ast.StructType{}}
		}
		packages[dir].add(file)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	found := map[string]map[string]bool{}
	for dir, pkg := range packages {
		add := func(name string) {
			if recordName.MatchString(name) {
				if found[dir] == nil {
					found[dir] = map[string]bool{}
				}
				found[dir][name] = true
			}
		}
		for _, file := range pkg.files {
			formBodies(file, add)
			for _, decl := range file.Decls {
				if fn, ok := decl.(*ast.FuncDecl); ok && fn.Body != nil {
					readBy(t, packages, dir, file, fn, add)
				}
			}
		}
	}
	return found
}

// formBodies adds the fields that a shared.FormBody of a file names.
func formBodies(file *ast.File, add func(string)) {
	ast.Inspect(file, func(n ast.Node) bool {
		body, ok := n.(*ast.CompositeLit)
		if !ok {
			return true
		}
		if kind, ok := body.Type.(*ast.SelectorExpr); !ok || kind.Sel.Name != "FormBody" {
			return true
		}
		ast.Inspect(body, func(n ast.Node) bool {
			if text, ok := n.(*ast.BasicLit); ok && text.Kind == token.STRING {
				if name, _ := strconv.Unquote(text.Value); strings.HasSuffix(name, "_id") {
					add(name)
				}
			}
			return true
		})
		return false
	})
}

// recordName is what the name of an id looks like.
var (
	recordName = regexp.MustCompile(`(?i)(_id|id|_ids|ids|warehouse|account|supplier|customer|product|branch)(\[\])?$`)
	formName   = regexp.MustCompile(`^[a-z][a-z_0-9]*(\[\])?$`)
)

type sourcePackage struct {
	files []*ast.File
	types map[string]*ast.StructType
}

func (p *sourcePackage) add(file *ast.File) {
	p.files = append(p.files, file)
	for _, decl := range file.Decls {
		if group, ok := decl.(*ast.GenDecl); ok {
			for _, spec := range group.Specs {
				if named, ok := spec.(*ast.TypeSpec); ok {
					if fields, ok := named.Type.(*ast.StructType); ok {
						p.types[named.Name.Name] = fields
					}
				}
			}
		}
	}
}

func readBy(t *testing.T, packages map[string]*sourcePackage, dir string, file *ast.File, fn *ast.FuncDecl, add func(string)) {
	imports := map[string]*sourcePackage{}
	for _, spec := range file.Imports {
		path, _ := strconv.Unquote(spec.Path.Value)
		if _, internal, ok := strings.Cut(path, "/internal/"); ok {
			name := internal[strings.LastIndex(internal, "/")+1:]
			if spec.Name != nil {
				name = spec.Name.Name
			}
			imports[name] = packages[internal]
		}
	}
	variables := map[string]ast.Expr{}
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.ValueSpec:
			for _, name := range n.Names {
				variables[name.Name] = n.Type
			}
		case *ast.AssignStmt:
			for i, left := range n.Lhs {
				if name, ok := left.(*ast.Ident); ok && i < len(n.Rhs) {
					if literal, ok := n.Rhs[i].(*ast.CompositeLit); ok {
						variables[name.Name] = literal.Type
					}
				}
			}
		}
		return true
	})
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.IndexExpr:
			if isForm(n.X) {
				addLiteral(n.Index, add)
			}
		case *ast.CallExpr:
			name := calledName(n)
			if strings.Contains(strings.ToLower(name), "decode") {
				for _, arg := range n.Args {
					if target, ok := arg.(*ast.UnaryExpr); ok && target.Op == token.AND {
						if variable, ok := target.X.(*ast.Ident); ok {
							if variables[variable.Name] == nil {
								t.Errorf("%s: cannot tell what %s decodes into %s", dir, fn.Name.Name, variable.Name)
								continue
							}
							jsonNames(packages[dir], imports, variables[variable.Name], 0, add)
						}
					}
				}
				return true
			}
			// Helpers for the address: chi.URLParam, pathID, treasuryParamID.
			if strings.Contains(name, "Param") || strings.Contains(strings.ToLower(name), "path") {
				return true
			}
			reads := name == "FormValue" || name == "PostFormValue"
			for _, arg := range n.Args {
				if request, ok := arg.(*ast.Ident); ok && request.Name == "r" {
					reads = true
				}
				reads = reads || isForm(arg)
			}
			if reads {
				for _, arg := range n.Args {
					addLiteral(arg, add)
				}
			}
		}
		return true
	})
}

func isForm(e ast.Expr) bool {
	selector, ok := e.(*ast.SelectorExpr)
	return ok && (selector.Sel.Name == "PostForm" || selector.Sel.Name == "Form")
}

func addLiteral(e ast.Expr, add func(string)) {
	if literal, ok := e.(*ast.BasicLit); ok && literal.Kind == token.STRING {
		if name, _ := strconv.Unquote(literal.Value); formName.MatchString(name) {
			add(name)
		}
	}
}

func calledName(call *ast.CallExpr) string {
	switch f := call.Fun.(type) {
	case *ast.SelectorExpr:
		return f.Sel.Name
	case *ast.Ident:
		return f.Name
	}
	return ""
}

func jsonNames(pkg *sourcePackage, imports map[string]*sourcePackage, e ast.Expr, depth int, add func(string)) {
	if pkg == nil || depth > 6 {
		return
	}
	switch e := e.(type) {
	case *ast.StarExpr:
		jsonNames(pkg, imports, e.X, depth, add)
	case *ast.ArrayType:
		jsonNames(pkg, imports, e.Elt, depth, add)
	case *ast.MapType:
		jsonNames(pkg, imports, e.Value, depth, add)
	case *ast.Ident:
		if fields := pkg.types[e.Name]; fields != nil {
			jsonNames(pkg, imports, fields, depth+1, add)
		}
	case *ast.SelectorExpr:
		if name, ok := e.X.(*ast.Ident); ok {
			jsonNames(imports[name.Name], nil, e.Sel, depth+1, add)
		}
	case *ast.StructType:
		for _, field := range e.Fields.List {
			tag := ""
			if field.Tag != nil {
				raw, _ := strconv.Unquote(field.Tag.Value)
				tag, _, _ = strings.Cut(reflect.StructTag(raw).Get("json"), ",")
			}
			if tag == "-" {
				continue
			}
			for _, name := range field.Names {
				switch {
				case !name.IsExported():
				case tag != "":
					add(tag)
				default:
					add(name.Name)
				}
			}
			jsonNames(pkg, imports, field.Type, depth+1, add)
		}
	}
}
