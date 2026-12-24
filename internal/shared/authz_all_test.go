package shared

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestAllPermissionNamesIsComplete reads the permission constants of this
// package and the literal names passed to the RBAC middleware anywhere in the
// module.
func TestAllPermissionNamesIsComplete(t *testing.T) {
	all := AllPermissionNames()
	files, err := filepath.Glob("authz*.go")
	require.NoError(t, err)
	seen := 0
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		parsed, err := parser.ParseFile(token.NewFileSet(), file, nil, 0)
		require.NoError(t, err)
		ast.Inspect(parsed, func(n ast.Node) bool {
			spec, ok := n.(*ast.ValueSpec)
			if !ok || !strings.HasPrefix(spec.Names[0].Name, "Perm") || len(spec.Values) != 1 {
				return true
			}
			if literal, ok := spec.Values[0].(*ast.BasicLit); ok && literal.Kind == token.STRING {
				value, err := strconv.Unquote(literal.Value)
				require.NoError(t, err)
				require.True(t, slices.Contains(all, value), "%s (%s) is missing from AllPermissionNames", spec.Names[0].Name, value)
				seen++
			}
			return true
		})
	}
	require.Greater(t, seen, 100)

	call := regexp.MustCompile(`Require(?:Any|All)(?:InScope)?\(([^()]*)\)`)
	name := regexp.MustCompile(`"([a-z0-9_]+(?:\.[a-z0-9_]+)+)"`)
	require.NoError(t, filepath.WalkDir("..", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return err
		}
		source, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for _, c := range call.FindAllStringSubmatch(string(source), -1) {
			for _, n := range name.FindAllStringSubmatch(c[1], -1) {
				require.True(t, slices.Contains(all, n[1]), "%s requires %s, which is missing from AllPermissionNames", path, n[1])
			}
		}
		return nil
	}))
}
