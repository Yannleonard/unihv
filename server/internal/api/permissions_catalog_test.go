package api

import (
	"context"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// gatingFuncs are the calls that ACTUALLY enforce a permission in this package:
//
//	az.RequirePermission("vm.power", scopeFn)  — route middleware (authz/rbac.go:112)
//	u.Can("docker.container.exec", scope)      — in-handler check (ws.go, workloads.go)
//
// A new gating helper must be added here, otherwise the permissions it enforces
// look orphaned to TestEveryCatalogPermissionIsEnforced and the build goes red —
// which is the correct outcome: this list is what "enforced" MEANS in this
// package, and a check the test cannot see is a check nobody can audit.
var gatingFuncs = map[string]struct{}{
	"RequirePermission": {},
	"Can":               {},
}

// enforcedPermissions parses every non-test .go file of this package and returns
// the permission strings that appear as the first argument of a gating call,
// mapped to the file:line where each was found.
//
// It works on the AST, not on text, for one reason that matters: a permission
// mentioned only in a COMMENT ("// gated by tenant.write") produces no
// ast.BasicLit, so prose cannot satisfy the test. Build constraints are ignored on
// purpose — every file is parsed whatever GOOS is compiling — because a route
// gated only on Windows still enforces its permission.
func enforcedPermissions(t *testing.T) map[string]string {
	t.Helper()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read package directory: %v", err)
	}
	out := make(map[string]string)
	fset := token.NewFileSet()
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, perr := parser.ParseFile(fset, name, nil, 0)
		if perr != nil {
			t.Fatalf("parse %s: %v", name, perr)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok || len(call.Args) == 0 {
				return true
			}
			var fn string
			switch c := call.Fun.(type) {
			case *ast.SelectorExpr:
				fn = c.Sel.Name
			case *ast.Ident:
				fn = c.Name
			}
			if _, gating := gatingFuncs[fn]; !gating {
				return true
			}
			lit, ok := call.Args[0].(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				// A computed permission (bulk.go passes a variable). The literals it
				// can hold are enforced elsewhere too; if that ever stops being true
				// the orphan test below is what says so.
				return true
			}
			perm, uerr := strconv.Unquote(lit.Value)
			if uerr != nil || perm == "" {
				return true
			}
			if _, seen := out[perm]; !seen {
				out[perm] = fmt.Sprintf("%s:%d", name, fset.Position(lit.Pos()).Line)
			}
			return true
		})
	}
	return out
}

// TestEveryCatalogPermissionIsEnforced fails when the catalogue advertises a
// permission that no route and no handler check.
//
// This is the durable half of wave V1 item 9. Removing vm.export,
// docker.container.pause/unpause and tenant.* was a one-off; this test is what
// stops them — or their successors — coming back. A permission with no call site
// is a user-visible lie of the same family as a capability bit with no
// implementation: an admin grants it, the role editor lists it, the UI unhides a
// feature, and nothing enforces anything.
func TestEveryCatalogPermissionIsEnforced(t *testing.T) {
	enforced := enforcedPermissions(t)
	if len(enforced) == 0 {
		t.Fatal("found 0 permission call sites in this package: the AST walk is broken, not the catalogue " +
			"(a green run here would mean nothing)")
	}
	var orphans []string
	for _, p := range permissionCatalog {
		// "*" is the superuser grant. It is never REQUIRED by a route — it satisfies
		// every requirement instead (authz.User.Can) — so it has no call site by
		// construction and is the one legitimate exemption.
		if p == "*" {
			continue
		}
		if _, ok := enforced[p]; !ok {
			orphans = append(orphans, p)
		}
	}
	sort.Strings(orphans)
	if len(orphans) > 0 {
		t.Fatalf("%d permission(s) in permissionCatalog are enforced by no RequirePermission/Can call:\n  %s\n"+
			"Either mount the route that enforces each one, or delete it from permissionCatalog (and from "+
			"store/seed.go and ui/src/lib/rbac.ts). Shipping a grantable permission that gates nothing tells "+
			"an operator a capability exists when it does not.",
			len(orphans), strings.Join(orphans, "\n  "))
	}
}

// TestEveryEnforcedPermissionIsInCatalog is the mirror image: a route gated on a
// permission the catalogue does not contain can never be granted to anyone but
// admin (whose "*" matches everything), because validatePermissions rejects it on
// role create/update. That route is then admin-only by accident rather than by
// decision — and a typo ("vm.snapshots") produces exactly that, silently.
func TestEveryEnforcedPermissionIsInCatalog(t *testing.T) {
	for perm, where := range enforcedPermissions(t) {
		if _, ok := catalogSet[perm]; !ok {
			t.Errorf("%s enforces %q, which is not in permissionCatalog: no role except admin can ever be granted it",
				where, perm)
		}
	}
}

// TestPermissionCatalogHasNoDuplicates keeps the role editor's list clean: the
// catalogue is served verbatim to the UI (GET /permissions), so a repeated entry
// shows up as a repeated checkbox. vm.storage.read was listed twice until
// 2026-08-09.
func TestPermissionCatalogHasNoDuplicates(t *testing.T) {
	seen := make(map[string]int, len(permissionCatalog))
	for i, p := range permissionCatalog {
		if first, dup := seen[p]; dup {
			t.Errorf("permissionCatalog[%d] = %q duplicates index %d", i, p, first)
			continue
		}
		seen[p] = i
	}
}

// TestSeededRolesGrantOnlyCatalogPermissions closes the other half of the same
// hole: Seed writes the built-in roles' permission sets directly into the roles
// table without passing through validatePermissions, so a grant for a permission
// the catalogue does not know is persisted silently. That is how the operator role
// came to grant docker.container.pause, docker.container.unpause and vm.export —
// three verbs with no route behind them.
func TestSeededRolesGrantOnlyCatalogPermissions(t *testing.T) {
	e := newTestEnv(t)
	roles, err := e.st.ListRoles(context.Background())
	if err != nil {
		t.Fatalf("ListRoles: %v", err)
	}
	if len(roles) == 0 {
		t.Fatal("no roles seeded")
	}
	for _, r := range roles {
		for _, p := range r.Permissions {
			// validatePermissions accepts "*" and hierarchical wildcards, which is
			// exactly the rule the role editor applies to a human-authored role.
			if err := validatePermissions([]string{p}); err != nil {
				t.Errorf("seeded role %q grants %q: %v", r.Name, p, err)
			}
		}
	}
}
