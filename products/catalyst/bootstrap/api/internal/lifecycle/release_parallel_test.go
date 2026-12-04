package lifecycle

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strings"
	"testing"
)

// The release tests run processes for their whole time (release_scripts_test.go):
// one after another they were the package's 290 s under -race, side by side 50 s
// (4 December 2026). This holds them side by side: every top-level test of the
// release files but the route ones, and every subtest that builds a fixture of its
// own, calls t.Parallel() first. A test that calls t.Setenv cannot (t.Parallel
// refuses it) and is left alone.
func TestReleaseTestsRunSideBySide(t *testing.T) {
	t.Parallel()
	files, err := filepath.Glob("release_*_test.go")
	if err != nil {
		t.Fatal(err)
	}
	fixtures := map[string]bool{"newFixture": true, "credentialFixture": true, "realChartDryRun": true}
	fset := token.NewFileSet()
	var serial []string
	tests, subtests := 0, 0
	for _, name := range files {
		if strings.HasPrefix(name, "release_route_") {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range file.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || fn.Recv != nil || fn.Body == nil || !strings.HasPrefix(fn.Name.Name, "Test") {
				continue
			}
			tests++
			if !startsParallel(fn.Body) && !callsAny(fn.Body, map[string]bool{"Setenv": true}) {
				serial = append(serial, fset.Position(fn.Pos()).String()+": "+fn.Name.Name)
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok || !isCallOf(call, "Run") || len(call.Args) != 2 {
					return true
				}
				if lit, ok := call.Args[1].(*ast.FuncLit); ok && callsAny(lit.Body, fixtures) {
					subtests++
					if !startsParallel(lit.Body) {
						serial = append(serial, fset.Position(call.Pos()).String()+": a subtest of "+fn.Name.Name+" with a fixture of its own")
					}
				}
				return true
			})
		}
	}
	if tests == 0 || subtests == 0 {
		t.Fatalf("read %d release tests and %d subtests with a fixture of their own in %v: nothing to hold", tests, subtests, files)
	}
	if len(serial) > 0 {
		t.Errorf("%d release tests run one after another; each calls t.Parallel() first:\n%s", len(serial), strings.Join(serial, "\n"))
	}
}

func startsParallel(body *ast.BlockStmt) bool {
	if len(body.List) == 0 {
		return false
	}
	stmt, ok := body.List[0].(*ast.ExprStmt)
	if !ok {
		return false
	}
	call, ok := stmt.X.(*ast.CallExpr)
	return ok && isCallOf(call, "Parallel")
}

// isCallOf is a call t.<method>(...).
func isCallOf(call *ast.CallExpr, method string) bool {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != method {
		return false
	}
	id, ok := sel.X.(*ast.Ident)
	return ok && id.Name == "t"
}

// callsAny is a call in body of a function or a t method named in names.
func callsAny(body *ast.BlockStmt, names map[string]bool) bool {
	found := false
	ast.Inspect(body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return !found
		}
		switch fun := call.Fun.(type) {
		case *ast.Ident:
			found = found || names[fun.Name]
		case *ast.SelectorExpr:
			if id, ok := fun.X.(*ast.Ident); ok && id.Name == "t" {
				found = found || names[fun.Sel.Name]
			}
		}
		return !found
	})
	return found
}
