package notifications

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
)

// TestEveryKindThatIsSentCanBeChosen reads the code of every module: a notice is of a kind that is named here, and each of
// those is on the page on which people choose, with a name in both languages.
func TestEveryKindThatIsSentCanBeChosen(t *testing.T) {
	root := filepath.Join("..", "..")
	listed := map[string]bool{}
	for _, group := range Kinds {
		for _, kind := range group.Kinds {
			if listed[kind.Type] {
				t.Errorf("%s is listed twice", kind.Type)
			}
			listed[kind.Type] = true
			if !strings.Contains(kind.Name, " / ") || !strings.HasPrefix(kind.Route, "GET /") {
				t.Errorf("%s: name %q, route %q", kind.Type, kind.Name, kind.Route)
			}
		}
	}
	files := token.NewFileSet()
	named := map[string]string{} // by the constant
	domain, err := parser.ParseFile(files, "domain.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	ast.Inspect(domain, func(n ast.Node) bool {
		if spec, ok := n.(*ast.ValueSpec); ok && strings.HasPrefix(spec.Names[0].Name, "Type") {
			named[spec.Names[0].Name] = strings.Trim(spec.Values[0].(*ast.BasicLit).Value, `"`)
		}
		return true
	})
	for constant, kind := range named {
		if !listed[kind] {
			t.Errorf("%s is not in Kinds: nobody can choose how they get it", constant)
		}
	}
	if len(named) != len(listed) {
		t.Errorf("%d kinds are named, and %d are listed", len(named), len(listed))
	}

	// ofKind says whether an expression is one of the constants.
	ofKind := func(e ast.Expr, inside bool) bool {
		name := ""
		switch e := e.(type) {
		case *ast.SelectorExpr:
			if from, ok := e.X.(*ast.Ident); ok && from.Name == "notifications" {
				name = e.Sel.Name
			}
		case *ast.Ident:
			if inside {
				name = e.Name
			}
		}
		return named[name] != ""
	}
	sent := 0
	for _, dir := range []string{"internal", "cmd", "jobs"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(path string, entry fs.DirEntry, err error) error {
			if err != nil || entry.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return err
			}
			file, err := parser.ParseFile(files, path, nil, 0)
			if err != nil {
				return err
			}
			inside := file.Name.Name == "notifications"
			for _, d := range file.Decls {
				var chosen []ast.Expr // what the names in this declaration can be
				names := map[string][]ast.Expr{}
				ast.Inspect(d, func(n ast.Node) bool {
					switch n := n.(type) {
					case *ast.AssignStmt:
						if len(n.Lhs) == len(n.Rhs) {
							for i, left := range n.Lhs {
								if id, ok := left.(*ast.Ident); ok {
									names[id.Name] = append(names[id.Name], n.Rhs[i])
								}
							}
						}
					case *ast.CompositeLit:
						message, _ := n.Type.(*ast.Ident)
						if qualified, ok := n.Type.(*ast.SelectorExpr); ok {
							if from, ok := qualified.X.(*ast.Ident); ok && from.Name == "notifications" {
								message = qualified.Sel
							}
						} else if !inside {
							message = nil
						}
						if message == nil || message.Name != "Message" {
							return true
						}
						for _, element := range n.Elts {
							if pair := element.(*ast.KeyValueExpr); pair.Key.(*ast.Ident).Name == "Type" {
								chosen = append(chosen, pair.Value)
							}
						}
					}
					return true
				})
				for _, e := range chosen {
					sent++
					options := []ast.Expr{e}
					if id, ok := e.(*ast.Ident); ok && names[id.Name] != nil {
						options = names[id.Name]
					}
					for _, option := range options {
						if of, ok := option.(*ast.SelectorExpr); ok && file.Name.Name == "duties" && of.Sel.Name == "Kind" {
							continue // see TestDutiesAreOfKnownKinds
						}
						if !ofKind(option, inside) {
							t.Errorf("%s: a notice of a kind that is not one of notifications.Type…", files.Position(e.Pos()))
						}
					}
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if sent < 20 {
		t.Errorf("found %d notices only, the search no longer fits the code", sent)
	}
}
