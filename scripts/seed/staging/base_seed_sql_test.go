package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/odyssey-erp/odyssey-erp/internal/app"
)

// baseSeedSourceFiles are the files that hold base seeder SQL.
var baseSeedSourceFiles = []string{"base_seed.go", "base_seed_prereqs.go", "base_seed_tax.go"}

// baseSQLLiterals returns the string literals of the base seeder files that
// start with a SQL keyword.
func baseSQLLiterals(t *testing.T) []string {
	t.Helper()
	var out []string
	for _, file := range baseSeedSourceFiles {
		out = append(out, sqlLiteralsOf(t, file)...)
	}
	if len(out) < 20 {
		t.Fatalf("found only %d SQL literals in %v; the scan is not looking at the right files", len(out), baseSeedSourceFiles)
	}
	return out
}

func sqlLiteralsOf(t *testing.T, file string) []string {
	t.Helper()
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, file, nil, 0)
	if err != nil {
		t.Fatalf("parse %s: %v", file, err)
	}
	sqlStart := regexp.MustCompile(`(?is)^\s*(select|insert|update|delete|with|alter|drop|truncate|merge|grant|create|set)\b`)
	var out []string
	ast.Inspect(f, func(n ast.Node) bool {
		bl, ok := n.(*ast.BasicLit)
		if !ok || bl.Kind != token.STRING {
			return true
		}
		v, err := strconv.Unquote(bl.Value)
		if err != nil {
			t.Fatalf("unquote %s: %v", bl.Value, err)
		}
		// Error and log messages can start with "set"/"create"; SQL never
		// contains a printf verb.
		if sqlStart.MatchString(v) && !regexp.MustCompile(`%[wqdsv]`).MatchString(v) {
			out = append(out, v)
		}
		return true
	})
	return out
}

// TestBaseSeedSQLNeverModifiesRows is the static fail-closed check: the base
// seeder may only SELECT and INSERT ... ON CONFLICT DO NOTHING, so it can
// never rebind or change a row it did not create in this run. The single
// reviewed exception is baseRevokeRoleOneSQL, which must appear exactly once.
func TestBaseSeedSQLNeverModifiesRows(t *testing.T) {
	forbidden := regexp.MustCompile(`(?i)\b(update|delete|truncate|alter|drop|merge|grant|create)\b`)
	first := regexp.MustCompile(`(?is)^\s*(\w+)`)
	revokes := 0
	for _, lit := range baseSQLLiterals(t) {
		if lit == baseRevokeRoleOneSQL {
			revokes++
			continue
		}
		if m := forbidden.FindString(lit); m != "" {
			t.Errorf("SQL literal contains %q: %s", m, lit)
		}
		switch kw := strings.ToLower(first.FindStringSubmatch(lit)[1]); kw {
		case "select", "insert":
		case "set":
			if !regexp.MustCompile(`(?i)^\s*set\s+local\b`).MatchString(lit) {
				t.Errorf("only SET LOCAL is allowed: %s", lit)
			}
		default:
			t.Errorf("unexpected SQL statement kind %q: %s", kw, lit)
		}
	}
	if revokes != 1 {
		t.Errorf("baseRevokeRoleOneSQL appears %d times; want exactly 1", revokes)
	}
	for _, file := range baseSeedSourceFiles {
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(strings.ToUpper(string(raw)), "DO UPDATE") {
			t.Errorf("%s contains DO UPDATE", file)
		}
	}
}

// TestBaseSeedRevokeIsScopedToRoleOne pins the shape of the only DELETE: role
// id 1, never an admin/administrator role, only cmms/qms/documents grants.
func TestBaseSeedRevokeIsScopedToRoleOne(t *testing.T) {
	for _, want := range []string{
		"DELETE FROM role_permissions rp",
		"rp.role_id = 1",
		"NOT IN ('admin', 'administrator')",
		"(p.name LIKE 'cmms.%' OR p.name LIKE 'qms.%' OR p.name LIKE 'documents.%')",
		"RETURNING r.name, p.name",
	} {
		if !strings.Contains(baseRevokeRoleOneSQL, want) {
			t.Errorf("baseRevokeRoleOneSQL lacks %q", want)
		}
	}
}

// baseCertifiedRouteHandlers are the route files whose RequireAny/RequireAll
// permissions the certification admin must hold.
var baseCertifiedRouteHandlers = []string{
	"internal/ar/handler.go",
	"internal/ap/handler.go",
	"internal/sales/customers/routes.go",
	"internal/sales/orders/routes.go",
	"internal/sales/quotations/routes.go",
	"internal/delivery/orders/handler.go",
	"internal/inventory/handler.go",
	"internal/documents/http/handler.go",
	"internal/cmms/http/handler.go",
	"internal/approvals/handler.go",
}

// baseV011OnlyRoutePermissions are permissions required by routes that live in
// a certified handler file but are excluded from the v0.10-core profile (the
// v0.11 AP exception workbench, see coreOnlyBlockedPrefixes in
// internal/app/capabilities.go). The v0.10-core seeder must not grant them, so
// its admin set stays equal to the certified rc.11 set.
var baseV011OnlyRoutePermissions = map[string]bool{
	"procurement.p2p_exception.resolve": true,
	"procurement.p2p_exception.view":    true,
}

// resolvePermissionArg returns the permission named by a RequireAny/RequireAll
// argument: a string literal or an internal/shared constant.
func resolvePermissionArg(t *testing.T, rel string, arg ast.Expr, consts map[string]string) (string, bool) {
	t.Helper()
	switch a := arg.(type) {
	case *ast.BasicLit:
		v, err := strconv.Unquote(a.Value)
		if err != nil {
			t.Fatalf("%s: unquote %s: %v", rel, a.Value, err)
		}
		return v, true
	case *ast.SelectorExpr:
		v, ok := consts[a.Sel.Name]
		if !ok {
			t.Fatalf("%s: cannot resolve permission constant %s", rel, a.Sel.Name)
		}
		return v, true
	default:
		t.Fatalf("%s: unsupported permission argument %T", rel, arg)
	}
	return "", false
}

var routeRegistrationMethods = map[string]bool{
	"Get": true, "Post": true, "Put": true, "Patch": true, "Delete": true,
	"Head": true, "Options": true, "Connect": true, "Trace": true,
	"Handle": true, "HandleFunc": true, "Method": true, "MethodFunc": true,
}

// routePathOf returns the literal path of a chi route registration call such
// as r.Get("/exceptions", h), or false when call is not one.
func routePathOf(call *ast.CallExpr) (string, bool) {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || !routeRegistrationMethods[sel.Sel.Name] || len(call.Args) == 0 {
		return "", false
	}
	// Method/MethodFunc take the HTTP method first and the path second.
	arg := call.Args[0]
	if (sel.Sel.Name == "Method" || sel.Sel.Name == "MethodFunc") && len(call.Args) > 1 {
		arg = call.Args[1]
	}
	bl, ok := arg.(*ast.BasicLit)
	if !ok || bl.Kind != token.STRING {
		return "", false
	}
	v, err := strconv.Unquote(bl.Value)
	if err != nil {
		return "", false
	}
	return v, true
}

// apMountPrefix is where internal/ap mounts its routes.
const apMountPrefix = "/finance/ap"

// checkV011OnlyPermissionRoute fails the test unless the RequireAny/RequireAll
// call carrying a v0.11-only permission guards nothing but /exceptions routes
// of internal/ap/handler.go that the v0.10-core profile blocks. parents are the
// ancestors of call, outermost first. Two registration shapes are understood:
//
//	r.With(h.rbac.RequireAny(P)).Post("/exceptions/{id}/resolve", ...)
//	r.Group(func(r chi.Router) { r.Use(h.rbac.RequireAny(P)); r.Get("/exceptions", ...) })
//
// Anything else is rejected so a new shape cannot slip past the exclusion.
func checkV011OnlyPermissionRoute(t *testing.T, rel, perm string, parents []ast.Node, call *ast.CallExpr) {
	t.Helper()
	if rel != "internal/ap/handler.go" {
		t.Errorf("%s: %q is excluded as v0.11-only but is required outside internal/ap/handler.go", rel, perm)
		return
	}
	if len(parents) == 0 {
		t.Errorf("%s: %q: RequireAny call has no parent", rel, perm)
		return
	}
	var paths []string
	switch parent := parents[len(parents)-1].(type) {
	case *ast.CallExpr:
		sel, ok := parent.Fun.(*ast.SelectorExpr)
		if !ok {
			t.Errorf("%s: %q: unsupported use of the permission", rel, perm)
			return
		}
		switch sel.Sel.Name {
		case "With":
			// r.With(RequireAny(P)).<Method>("/path", ...)
			if len(parents) < 3 {
				t.Errorf("%s: %q: With(...) is not followed by a route registration", rel, perm)
				return
			}
			outer, ok := parents[len(parents)-3].(*ast.CallExpr)
			if !ok || outer.Fun != parents[len(parents)-2] {
				t.Errorf("%s: %q: With(...) is not followed by a route registration", rel, perm)
				return
			}
			path, ok := routePathOf(outer)
			if !ok {
				t.Errorf("%s: %q: With(...) is not followed by a literal-path route registration", rel, perm)
				return
			}
			paths = append(paths, path)
		case "Use":
			// r.Use(RequireAny(P)) guards every route of the enclosing group.
			var body *ast.BlockStmt
			for i := len(parents) - 1; i >= 0; i-- {
				if fn, ok := parents[i].(*ast.FuncLit); ok {
					body = fn.Body
					break
				}
			}
			if body == nil {
				t.Errorf("%s: %q: Use(...) is not inside a route group func literal", rel, perm)
				return
			}
			ast.Inspect(body, func(n ast.Node) bool {
				if c, ok := n.(*ast.CallExpr); ok {
					if path, ok := routePathOf(c); ok {
						paths = append(paths, path)
					}
				}
				return true
			})
		default:
			t.Errorf("%s: %q: unsupported use of the permission (%s)", rel, perm, sel.Sel.Name)
			return
		}
	default:
		t.Errorf("%s: %q: unsupported use of the permission (%T)", rel, perm, parent)
		return
	}
	if len(paths) == 0 {
		t.Errorf("%s: %q guards no route registration the test can see", rel, perm)
		return
	}
	for _, path := range paths {
		if path != "/exceptions" && !strings.HasPrefix(path, "/exceptions/") {
			t.Errorf("%s: %q is excluded as v0.11-only but also guards route %q, which is not under /exceptions", rel, perm, path)
			continue
		}
		full := apMountPrefix + strings.NewReplacer("{id}", "1").Replace(path)
		if app.ReleaseProfileV010Core.AllowsPath(full) {
			t.Errorf("%s: %q guards %s, which the v0.10-core profile admits", rel, perm, full)
		}
	}
}

// TestBaseSeedV011OnlyExclusionIsBlockedByCoreProfile pins the profile side of
// the exclusion: the AP exception workbench must stay unreachable under
// v0.10-core, and reachable under v0.11-finance.
func TestBaseSeedV011OnlyExclusionIsBlockedByCoreProfile(t *testing.T) {
	if app.ReleaseProfileV010Core.AllowsPath("/finance/ap/exceptions") {
		t.Error("v0.10-core admits /finance/ap/exceptions; the v0.10-core seeder would then lack p2p_exception permissions its routes require")
	}
	if !app.ReleaseProfileV011Finance.AllowsPath("/finance/ap/exceptions") {
		t.Error("v0.11-finance must serve /finance/ap/exceptions")
	}
}

// TestBaseSeedAdminPermissionsMatchRouteHandlers re-derives the admin
// permission set from the RequireAny/RequireAll calls of the certified route
// handlers (string literals and internal/shared constants), so a route
// permission added later cannot be missed by the seeder silently.
func TestBaseSeedAdminPermissionsMatchRouteHandlers(t *testing.T) {
	root := filepath.Join("..", "..", "..")
	consts := map[string]string{}
	sharedFiles, err := filepath.Glob(filepath.Join(root, "internal", "shared", "*.go"))
	if err != nil || len(sharedFiles) == 0 {
		t.Fatalf("glob internal/shared: %v (%d files)", err, len(sharedFiles))
	}
	for _, file := range sharedFiles {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(token.NewFileSet(), file, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", file, err)
		}
		for _, decl := range f.Decls {
			gd, ok := decl.(*ast.GenDecl)
			if !ok || gd.Tok != token.CONST {
				continue
			}
			for _, spec := range gd.Specs {
				vs := spec.(*ast.ValueSpec)
				for i, name := range vs.Names {
					if i < len(vs.Values) {
						if bl, ok := vs.Values[i].(*ast.BasicLit); ok && bl.Kind == token.STRING {
							v, _ := strconv.Unquote(bl.Value)
							consts[name.Name] = v
						}
					}
				}
			}
		}
	}

	want := map[string]bool{}
	for _, rel := range baseCertifiedRouteHandlers {
		file := filepath.Join(root, filepath.FromSlash(rel))
		f, err := parser.ParseFile(token.NewFileSet(), file, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", file, err)
		}
		calls := 0
		var stack []ast.Node
		ast.Inspect(f, func(n ast.Node) bool {
			if n == nil {
				stack = stack[:len(stack)-1]
				return true
			}
			parents := append([]ast.Node(nil), stack...)
			stack = append(stack, n)
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || (sel.Sel.Name != "RequireAny" && sel.Sel.Name != "RequireAll") {
				return true
			}
			calls++
			for _, arg := range call.Args {
				if perm, ok := resolvePermissionArg(t, rel, arg, consts); ok && baseV011OnlyRoutePermissions[perm] {
					checkV011OnlyPermissionRoute(t, rel, perm, parents, call)
				}
			}
			for _, arg := range call.Args {
				if perm, ok := resolvePermissionArg(t, rel, arg, consts); ok {
					want[perm] = true
				}
			}
			return true
		})
		if calls == 0 {
			t.Fatalf("%s has no RequireAny/RequireAll calls; the scan is not looking at the right file", rel)
		}
	}

	for p := range baseV011OnlyRoutePermissions {
		if !want[p] {
			t.Errorf("baseV011OnlyRoutePermissions lists %q, which no certified route handler requires; drop the exclusion", p)
		}
		delete(want, p)
	}

	got := map[string]bool{}
	for _, p := range baseAdminPermissions {
		if got[p] {
			t.Errorf("baseAdminPermissions lists %q twice", p)
		}
		got[p] = true
	}
	for p := range want {
		if !got[p] {
			t.Errorf("route permission %q is missing from baseAdminPermissions", p)
		}
	}
	for p := range got {
		if !want[p] {
			t.Errorf("baseAdminPermissions lists %q, which no certified route handler requires", p)
		}
	}
	if !sort.StringsAreSorted(baseAdminPermissions) {
		t.Error("baseAdminPermissions must stay sorted")
	}
}

func TestBaseSeedInsertsAreDoNothingReturning(t *testing.T) {
	insert := regexp.MustCompile(`(?i)\binsert\s+into\b`)
	doNothing := regexp.MustCompile(`(?is)ON\s+CONFLICT\s+DO\s+NOTHING\s+RETURNING\s+\w+`)
	found := 0
	for _, lit := range baseSQLLiterals(t) {
		if !insert.MatchString(lit) {
			continue
		}
		found++
		if !doNothing.MatchString(lit) {
			t.Errorf("INSERT without ON CONFLICT DO NOTHING RETURNING: %s", lit)
		}
	}
	if found < 15 {
		t.Fatalf("found only %d INSERT statements; the scan is not looking at the right file", found)
	}
}

// TestBaseSeederOnlyReachedThroughGuard keeps the unguarded seeding function
// out of main.go: the only caller must be runBaseSeed, which runs the guard.
func TestBaseSeederOnlyReachedThroughGuard(t *testing.T) {
	mainFile, err := parser.ParseFile(token.NewFileSet(), "main.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	ast.Inspect(mainFile, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok && id.Name == "seedStagingFixtures" {
			t.Error("main.go must reach the base seeder only through runBaseSeed (staging guard)")
		}
		return true
	})
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "base_seed.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, decl := range f.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Name.Name != "runBaseSeed" {
			continue
		}
		var guard, seed token.Pos
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			if id, ok := n.(*ast.Ident); ok {
				switch id.Name {
				case "checkStagingStatic":
					guard = id.Pos()
				case "seedStagingFixtures":
					seed = id.Pos()
				}
			}
			return true
		})
		if guard == token.NoPos || seed == token.NoPos || guard > seed {
			t.Error("runBaseSeed must run checkStagingStatic before seedStagingFixtures")
		}
		return
	}
	t.Fatal("runBaseSeed not found in base_seed.go")
}

func TestBaseSeedRejectsDuplicateIdentityEmails(t *testing.T) {
	// The check runs before any database access, so a nil pool is safe.
	creds := baseCredentials{
		AdminEmail: "Same@staging.local", BranchEmail: "same@staging.local", NoAccessEmail: "other@staging.local",
	}
	if _, err := seedStagingFixtures(t.Context(), nil, creds, false); err == nil || !strings.Contains(err.Error(), "must be distinct") {
		t.Fatalf("expected duplicate email refusal, got %v", err)
	}
	creds.BranchEmail = ""
	if _, err := seedStagingFixtures(t.Context(), nil, creds, false); err == nil || !strings.Contains(err.Error(), "is empty") {
		t.Fatalf("expected empty email refusal, got %v", err)
	}
}
