package handlers

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strings"
	"testing"
)

// This service writes no release: the Applications of an order go through the
// platform's API and the application-controller, which gives each release the
// account of its namespace (ADR-0078). It reads releases in one function and
// names them nowhere else, so a second way to write one fails here.
func TestTheServiceWritesNoRelease(t *testing.T) {
	const reader = "waitForHelmRelease"
	read := 0
	for _, dir := range []string{".", "../store", ".."} {
		files, err := filepath.Glob(filepath.Join(dir, "*.go"))
		if err != nil || len(files) == 0 {
			t.Fatalf("no Go file in %s (%v)", dir, err)
		}
		for _, name := range files {
			if strings.HasSuffix(name, "_test.go") {
				continue
			}
			file, err := parser.ParseFile(token.NewFileSet(), name, nil, 0)
			if err != nil {
				t.Fatal(err)
			}
			for _, decl := range file.Decls {
				fn, _ := decl.(*ast.FuncDecl)
				ast.Inspect(decl, func(n ast.Node) bool {
					lit, ok := n.(*ast.BasicLit)
					if !ok || lit.Kind != token.STRING || !strings.Contains(strings.ToLower(lit.Value), "helmrelease") {
						return true
					}
					if fn == nil || fn.Name.Name != reader {
						t.Errorf("%s names a release outside %s: %s", name, reader, lit.Value)
					}
					read++
					return true
				})
				if fn != nil && fn.Name.Name == reader {
					ast.Inspect(fn, func(n ast.Node) bool {
						if sel, ok := n.(*ast.SelectorExpr); ok && strings.HasPrefix(sel.Sel.Name, "k8s") && sel.Sel.Name != "k8sGet" {
							t.Errorf("%s calls %s: it only reads", reader, sel.Sel.Name)
						}
						return true
					})
				}
			}
		}
	}
	if read == 0 {
		t.Errorf("%s names no release: this test looks at nothing", reader)
	}
}
