package kubeconfigrules_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
)

// parsers are the functions of clientcmd that read a kubeconfig.
var parsers = map[string]bool{
	"Load": true, "LoadFromFile": true, "RESTConfigFromKubeConfig": true,
	"NewClientConfigFromBytes": true, "BuildConfigFromFlags": true,
	"BuildConfigFromKubeconfigGetter": true, "NewDefaultClientConfig": true,
	"NewNonInteractiveClientConfig": true, "NewInteractiveClientConfig": true,
	"NewNonInteractiveDeferredLoadingClientConfig": true,
	"NewInteractiveDeferredLoadingClientConfig":    true,
}

// TestOnlyThisPackageParsesAKubeconfig reads every Go file of the module. A
// loader that calls clientcmd itself would skip the rule of this package.
func TestOnlyThisPackageParsesAKubeconfig(t *testing.T) {
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	files := 0
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		rel, _ := filepath.Rel(root, path)
		if filepath.Dir(rel) == filepath.Join("internal", "kubeconfigrules") {
			return nil
		}
		files++
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return err
		}
		name := ""
		for _, imp := range f.Imports {
			switch p := strings.Trim(imp.Path.Value, "\""); {
			case p == "k8s.io/client-go/tools/clientcmd":
				name = "clientcmd"
				if imp.Name != nil {
					name = imp.Name.Name
				}
			case strings.HasSuffix(p, "/kubeconfigrulestest"):
				t.Errorf("%s imports the test helper %s", rel, p)
			}
		}
		if name == "" {
			return nil
		}
		if name == "." {
			t.Errorf("%s dot-imports clientcmd, so this test cannot read its calls", rel)
			return nil
		}
		ast.Inspect(f, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok || !parsers[sel.Sel.Name] {
				return true
			}
			if x, ok := sel.X.(*ast.Ident); ok && x.Name == name {
				t.Errorf("%s: clientcmd.%s; use package kubeconfigrules", fset.Position(sel.Pos()), sel.Sel.Name)
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if files < 100 {
		t.Fatalf("read %d files under %s; the module was not found", files, root)
	}
}
