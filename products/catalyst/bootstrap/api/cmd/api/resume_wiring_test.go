package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"strconv"
	"strings"
	"testing"
)

// TestMainWiresResumeAfterRestart guards the one seam the handler tests cannot see.
//
// handler.New holds every piece of background work it restores from the store
// (resumed Phase-1 watches, orphaned PDM releases (#489), mesh reconciles,
// retry-call delivery, converged-late rescue, spine enrolment) until
// handler.StartRestored opens the gate. The only production call that opens it
// is main -> resumeAfterRestart -> handler.StartRestored. The handler tests call
// StartRestored directly, so deleting or moving that call leaves them green
// while the shipped binary never resumes the work, and the SIGTERM drain hangs:
// GoJoined counts held work at once, so WaitOrphanReleases waits for releases
// that never start.
//
// The order matters both ways. Before buildRouter, main has not yet applied
// the options the restored work reads (console gate, k8s cache, signer, ...),
// which is the race the gate exists to close. After ListenAndServe, the call
// never runs: ListenAndServe blocks until shutdown.
//
// Asserted on the parsed AST like TestMainWiresDrainOnSignal: each call must be
// a real CallExpr, and resumeAfterRestart must be a statement of main's own
// body (not inside a func literal, a goroutine or a branch).
func TestMainWiresResumeAfterRestart(t *testing.T) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "main.go", nil, parser.SkipObjectResolution)
	if err != nil {
		t.Fatalf("parse main.go: %v", err)
	}
	mainFn := findFunc(file, "main")
	if mainFn == nil {
		t.Fatal("no func main in main.go")
	}

	// The handler main builds: the left-hand side of `h := handler.New(...)`.
	handlerVar := ""
	for _, stmt := range mainFn.Body.List {
		as, ok := stmt.(*ast.AssignStmt)
		if !ok || len(as.Lhs) != 1 || len(as.Rhs) != 1 {
			continue
		}
		if call, ok := as.Rhs[0].(*ast.CallExpr); ok && isPkgCall(call, "handler", "New") {
			if id, ok := as.Lhs[0].(*ast.Ident); ok {
				handlerVar = id.Name
			}
		}
	}
	if handlerVar == "" {
		t.Fatal("main() has no top-level `<h> := handler.New(...)` — cannot tell which handler resumeAfterRestart must receive")
	}

	buildAt, resumeAt, listenAt := -1, -1, -1
	for i, stmt := range mainFn.Body.List {
		if buildAt < 0 && stmtCalls(stmt, func(c *ast.CallExpr) bool { return isIdentCall(c, "buildRouter") }) {
			buildAt = i
		}
		if listenAt < 0 && stmtCalls(stmt, func(c *ast.CallExpr) bool { return isMethodCall(c, "ListenAndServe") }) {
			listenAt = i
		}
		es, ok := stmt.(*ast.ExprStmt)
		if !ok {
			continue
		}
		call, ok := es.X.(*ast.CallExpr)
		if !ok || !isIdentCall(call, "resumeAfterRestart") {
			continue
		}
		passesHandler := false
		for _, arg := range call.Args {
			if id, ok := arg.(*ast.Ident); ok && id.Name == handlerVar {
				passesHandler = true
			}
		}
		if !passesHandler {
			t.Fatalf("main() calls resumeAfterRestart without the handler %q that handler.New returned — "+
				"the restored work of that handler stays held", handlerVar)
		}
		if resumeAt < 0 {
			resumeAt = i
		}
	}

	if buildAt < 0 {
		t.Fatal("main() has no top-level statement calling buildRouter — the ordering guard has lost its anchor")
	}
	if listenAt < 0 {
		t.Fatal("main() has no top-level statement calling ListenAndServe — the ordering guard has lost its anchor")
	}
	if resumeAt < 0 {
		t.Fatal("main() does not call resumeAfterRestart as a statement of its own body — handler.New holds " +
			"the restored work forever: no Phase-1 watch resumes, no orphaned PDM reservation is released (#489), " +
			"and the SIGTERM drain waits on releases that never start")
	}
	if resumeAt < buildAt {
		t.Fatalf("main() calls resumeAfterRestart (line %d) before buildRouter (line %d) — the restored work "+
			"starts before main has applied the handler options it reads",
			fset.Position(mainFn.Body.List[resumeAt].Pos()).Line, fset.Position(mainFn.Body.List[buildAt].Pos()).Line)
	}
	if resumeAt > listenAt {
		t.Fatalf("main() calls resumeAfterRestart (line %d) after ListenAndServe (line %d) — ListenAndServe "+
			"blocks until shutdown, so the restored work never starts",
			fset.Position(mainFn.Body.List[resumeAt].Pos()).Line, fset.Position(mainFn.Body.List[listenAt].Pos()).Line)
	}
}

// TestResumeAfterRestartStartsRestoredWork pins the second half of the seam:
// resumeAfterRestart must open the gate of the handler it was given, as a
// statement of its own body.
func TestResumeAfterRestartStartsRestoredWork(t *testing.T) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "resume.go", nil, parser.SkipObjectResolution)
	if err != nil {
		t.Fatalf("parse resume.go: %v", err)
	}

	// The local name of the internal/handler import (normally "handler").
	handlerPkg := ""
	for _, imp := range file.Imports {
		path, err := strconv.Unquote(imp.Path.Value)
		if err != nil || !strings.HasSuffix(path, "/internal/handler") {
			continue
		}
		handlerPkg = "handler"
		if imp.Name != nil {
			handlerPkg = imp.Name.Name
		}
	}
	if handlerPkg == "" {
		t.Fatal("resume.go does not import the internal/handler package")
	}

	fn := findFunc(file, "resumeAfterRestart")
	if fn == nil {
		t.Fatal("no func resumeAfterRestart in resume.go")
	}
	params := map[string]bool{}
	for _, field := range fn.Type.Params.List {
		for _, name := range field.Names {
			params[name.Name] = true
		}
	}

	for _, stmt := range fn.Body.List {
		es, ok := stmt.(*ast.ExprStmt)
		if !ok {
			continue
		}
		call, ok := es.X.(*ast.CallExpr)
		if !ok || !isPkgCall(call, handlerPkg, "StartRestored") || len(call.Args) != 1 {
			continue
		}
		if id, ok := call.Args[0].(*ast.Ident); ok && params[id.Name] {
			return
		}
	}
	t.Fatal("resumeAfterRestart does not call " + handlerPkg + ".StartRestored(<its handler parameter>) as a " +
		"statement of its body — main's only path to start the restored work is gone")
}

// TestResumeAfterRestartFinishesTheReleases: the start goes on from the notes
// of the released children, after the restored work has started.
func TestResumeAfterRestartFinishesTheReleases(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "resume.go", nil, parser.SkipObjectResolution)
	if err != nil {
		t.Fatalf("parse resume.go: %v", err)
	}
	started := false
	for _, stmt := range findFunc(file, "resumeAfterRestart").Body.List {
		if stmtCalls(stmt, func(c *ast.CallExpr) bool { return isMethodCall(c, "StartRestored") }) {
			started = true
		}
		if g, ok := stmt.(*ast.GoStmt); ok && started && isMethodCall(g.Call, "Resume") {
			return
		}
	}
	t.Fatal("resumeAfterRestart does not start Custody.Resume after StartRestored: what a release left to remove stays")
}

func findFunc(file *ast.File, name string) *ast.FuncDecl {
	for _, decl := range file.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok && fn.Recv == nil && fn.Name.Name == name {
			return fn
		}
	}
	return nil
}

// stmtCalls reports whether stmt itself makes a matching call, not counting
// calls inside func literals (those run later or elsewhere, not in order).
func stmtCalls(stmt ast.Stmt, match func(*ast.CallExpr) bool) bool {
	found := false
	ast.Inspect(stmt, func(n ast.Node) bool {
		if found {
			return false
		}
		switch x := n.(type) {
		case *ast.FuncLit:
			return false
		case *ast.CallExpr:
			if match(x) {
				found = true
				return false
			}
		}
		return true
	})
	return found
}

func isIdentCall(call *ast.CallExpr, name string) bool {
	id, ok := call.Fun.(*ast.Ident)
	return ok && id.Name == name
}

func isMethodCall(call *ast.CallExpr, name string) bool {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	return ok && sel.Sel.Name == name
}

func isPkgCall(call *ast.CallExpr, pkg, name string) bool {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != name {
		return false
	}
	id, ok := sel.X.(*ast.Ident)
	return ok && id.Name == pkg
}
