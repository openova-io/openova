package middleware

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Every service that holds the key of the access tokens asks the shared record
// of ended sessions. A nil record refuses nobody and is for tests only.
func TestEveryServiceThatTakesTheTokenAsksTheRecord(t *testing.T) {
	mains, err := filepath.Glob("../../*/main.go")
	if err != nil {
		t.Fatal(err)
	}
	var asked []string
	for _, path := range mains {
		src, err := os.ReadFile(path) //nolint:gosec // G304: a source file of this repository
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(src), `"JWT_SECRET"`) {
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), path, src, 0)
		if err != nil {
			t.Fatal(err)
		}
		made, given := false, 0
		ast.Inspect(file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			switch called(call) {
			case "ForServices":
				made = true
			case "JWTAuth", "NewProxyHandler", "NewStreamHandler", "handlers.Serve":
				for _, arg := range call.Args {
					if id, ok := arg.(*ast.Ident); ok && id.Name == "ended" {
						given++
						return true
					}
					if inner, ok := arg.(*ast.CallExpr); ok && called(inner) == "ForServices" {
						given++
						return true
					}
				}
				t.Errorf("%s: %s is not given the record of ended sessions", path, called(call))
			}
			return true
		})
		if !made || given == 0 {
			t.Errorf("%s takes the access token but does not ask the record of ended sessions", path)
		}
		asked = append(asked, filepath.Base(filepath.Dir(path)))
	}
	if len(asked) != 8 {
		t.Errorf("services that take the access token: %v, want 8; a new one belongs into this test's reach", asked)
	}
}

func called(call *ast.CallExpr) string {
	switch f := call.Fun.(type) {
	case *ast.Ident:
		return f.Name
	case *ast.SelectorExpr:
		if pkg, ok := f.X.(*ast.Ident); ok && f.Sel.Name == "Serve" {
			return pkg.Name + ".Serve"
		}
		return f.Sel.Name
	}
	return ""
}
