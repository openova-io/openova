package firstboot

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strings"
	"testing"
)

// stagingNames are the names of the staging folders and the staged files.
var stagingNames = map[string]bool{"stagingDir": true, "stagedValues": true, "sealStaged": true}

// byPathUses lists the nodes of file that reach a staging folder other than
// through its handle: a use of a staging name that is not its declaration,
// an argument of openStage or part of a message (fmt.Errorf, fmt.Sprintf,
// logf), and a staging path written as a literal outside a declaration.
func byPathUses(file *ast.File) []ast.Node {
	var found, stack []ast.Node
	ast.Inspect(file, func(n ast.Node) bool {
		if n == nil {
			stack = stack[:len(stack)-1]
			return true
		}
		switch n := n.(type) {
		case *ast.Ident:
			if stagingNames[n.Name] && !allowedUse(stack, n) {
				found = append(found, n)
			}
		case *ast.BasicLit:
			if n.Kind == token.STRING && strings.Contains(n.Value, "/node-firstboot") && !inDeclaration(stack) {
				found = append(found, n)
			}
		}
		stack = append(stack, n)
		return true
	})
	return found
}

// inDeclaration tells whether the node under stack sits in a const or var
// declaration (a value spec).
func inDeclaration(stack []ast.Node) bool {
	for _, n := range stack {
		if _, ok := n.(*ast.ValueSpec); ok {
			return true
		}
	}
	return false
}

// allowedUse tells whether a staging name is declared, handed to openStage
// as an argument, or only named in a message.
func allowedUse(stack []ast.Node, id *ast.Ident) bool {
	if inDeclaration(stack) {
		return true
	}
	for i := len(stack) - 1; i >= 0; i-- {
		call, ok := stack[i].(*ast.CallExpr)
		if !ok {
			continue
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			return false
		}
		switch sel.Sel.Name {
		case "openStage":
			for _, a := range call.Args {
				if a == ast.Expr(id) {
					return true
				}
			}
		case "logf":
			return true
		case "Errorf", "Sprintf":
			pkg, ok := sel.X.(*ast.Ident)
			return ok && pkg.Name == "fmt"
		}
		return false
	}
	return false
}

// TestNoStagedFileOpenedByPath holds the one way a staged file is reached:
// through the folder's handle (stagedir.go), opened once by openStage. It
// reads every file of the package but stagedir.go and the tests, and fails
// on each by-path use, named by file and line: a new read of a staged file
// by its path is one.
func TestNoStagedFileOpenedByPath(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil || len(files) == 0 {
		t.Fatalf("no source files: %v", err)
	}
	fset := token.NewFileSet()
	checked := map[string]bool{}
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") || name == "stagedir.go" {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		checked[name] = true
		for _, n := range byPathUses(file) {
			t.Errorf("%s: a staging folder reached other than through openStage", fset.Position(n.Pos()))
		}
	}
	// The files that read staged files (staging.go) and compose the release
	// registry's login from them (login.go) are among the checked.
	for _, name := range []string{"staging.go", "login.go", "firstboot.go"} {
		if !checked[name] {
			t.Errorf("%s not checked", name)
		}
	}
}

// TestTheLintCatchesAReadByPath feeds the check a read of a staged file by
// its path and a staging path as a literal, beside the allowed uses, so the
// check is shown to fail where it must and only there.
func TestTheLintCatchesAReadByPath(t *testing.T) {
	const src = `package firstboot
func (b *boot) bad() {
	_, _ = os.ReadFile(b.path(sealStaged + "/x"))
	_, _ = b.openStage(stagingDir)
	b.logf("seal: %s", sealStaged)
	_ = fmt.Errorf("%s", stagedValues)
	_ = "/run/node-firstboot/x"
	_, _ = os.ReadFile(filepath.Join(b.root, stagingDir, seedName))
	v, _ := LoadValues(b.path(stagedValues))
	_ = v.Str("ghcr_pull_token")
}`
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "bad.go", src, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	var lines []int
	for _, n := range byPathUses(file) {
		lines = append(lines, fset.Position(n.Pos()).Line)
	}
	// Lines 8 and 9 read the seed and the release registry's token by path:
	// the reads the login's composition must make through the handle.
	if fmt.Sprint(lines) != "[3 7 8 9]" {
		t.Errorf("refused lines %v, want [3 7 8 9]", lines)
	}
}
