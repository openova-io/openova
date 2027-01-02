package boot

// No service ends itself on the first failed connect to a store.
//
// The rule reads every core/services/<name>/main.go, so a service added later
// is judged without a line here: a call that connects to a store, outside the
// function given to Until, must not be followed by the end of the process. A
// service that goes on without the store (the gateway without its cache, the
// meter without the bus) passes.

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// reaches matches the names of calls that fail while a store is away. The
// waiting forms, whose names end in Waiting, are left out where it is used.
var reaches = regexp.MustCompile(`^(Connect\w*|MustConnect\w*|Ping\w*|NewMultiSubscriber|Ensure\w*Stream)$`)

func TestNoServiceExitsOnTheFirstFailedConnect(t *testing.T) {
	mains, err := filepath.Glob("../../*/main.go")
	if err != nil || len(mains) < 10 {
		t.Fatalf("found %d services (%v): this test has lost what it judges", len(mains), err)
	}
	for _, path := range mains {
		src, err := os.ReadFile(path) //nolint:gosec // a path of the glob above
		if err != nil {
			t.Fatal(err)
		}
		for _, call := range exitsOnFirstFailure(t, string(src)) {
			t.Errorf("%s: %s ends the process on its first failure: while that store is away Kubernetes restarts the service with back-off. Reach it with boot.Until, after the port serves a boot.Gate",
				strings.TrimPrefix(path, "../../"), call)
		}
	}
}

func TestExitsOnFirstFailure(t *testing.T) {
	for name, c := range map[string]struct {
		body string
		want []string
	}{
		"exit after the error":          {`c, err := events.ConnectNATS(u); if err != nil { os.Exit(1) }; _ = c`, []string{"events.ConnectNATS"}},
		"exit in the if of the call":    {`if err := client.Ping(ctx, nil); err != nil { slog.Error("x"); os.Exit(1) }`, []string{"client.Ping"}},
		"a store nobody uses today":     {`c, err := queue.ConnectQueue(u); if err != nil { log.Fatalf("x") }; _ = c`, []string{"queue.ConnectQueue"}},
		"inside another block":          {`if u != "" { c, err := db.ConnectValkey(u); if err != nil { panic(err) }; _ = c }`, []string{"db.ConnectValkey"}},
		"two ways to one connect":       {`var err error; if p { c, err = db.ConnectValkeyWithAuth(u) } else { c, err = db.ConnectValkey(u) }; if err != nil { os.Exit(1) }`, []string{"db.ConnectValkeyWithAuth", "db.ConnectValkey"}},
		"a connect that panics itself":  {`pg := db.MustConnect(u); _ = pg`, []string{"db.MustConnect"}},
		"goes on without the store":     {`c, err := db.ConnectValkey(u); if err != nil { slog.Warn("x") }; _ = c`, nil},
		"inside Until":                  {`c, err := boot.Until(ctx, w, "x", func(context.Context) (T, error) { return db.ConnectValkey(u) }); if err != nil { os.Exit(1) }; _ = c`, nil},
		"the waiting form":              {`c, err := events.ConnectNATSWaiting(ctx, u, w); if err != nil { os.Exit(1) }; _ = c`, nil},
		"the lazy client of the driver": {`c, err := mongo.Connect(o); if err != nil { os.Exit(1) }; _ = c`, nil},
	} {
		t.Run(name, func(t *testing.T) {
			if got := exitsOnFirstFailure(t, "package main\nfunc main() { "+c.body+" }\n"); !slices.Equal(got, c.want) {
				t.Errorf("got %v, want %v", got, c.want)
			}
		})
	}
}

// exitsOnFirstFailure names the connects of src whose failure ends the process.
func exitsOnFirstFailure(t *testing.T, src string) []string {
	t.Helper()
	file, err := parser.ParseFile(token.NewFileSet(), "main.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	var found []string
	ast.Inspect(file, func(n ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok && callName(call) == "boot.Until" {
			return false
		}
		block, ok := n.(*ast.BlockStmt)
		if !ok {
			return true
		}
		for i, stmt := range block.List {
			ends := endsProcess(stmt)
			if i+1 < len(block.List) {
				if next, ok := block.List[i+1].(*ast.IfStmt); ok && next.Init == nil {
					ends = ends || endsProcess(next)
				}
			}
			for _, name := range connects(stmt) {
				if (ends || strings.Contains(name, ".Must")) && !slices.Contains(found, name) {
					found = append(found, name)
				}
			}
		}
		return true
	})
	return found
}

// connects names the calls of stmt that reach a store outside Until.
func connects(stmt ast.Stmt) []string {
	var names []string
	ast.Inspect(stmt, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		name := callName(call)
		if name == "boot.Until" {
			return false
		}
		// mongo.Connect only builds the client; its Ping is the first connect.
		if i := strings.LastIndex(name, "."); i > 0 && name != "mongo.Connect" && reaches.MatchString(name[i+1:]) && !strings.HasSuffix(name, "Waiting") {
			names = append(names, name)
		}
		return true
	})
	return names
}

func endsProcess(stmt ast.Stmt) bool {
	ends := false
	ast.Inspect(stmt, func(n ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok {
			name := callName(call)
			ends = ends || name == "os.Exit" || name == "panic" || strings.HasPrefix(name, "log.Fatal")
		}
		return !ends
	})
	return ends
}

func callName(call *ast.CallExpr) string {
	switch f := call.Fun.(type) {
	case *ast.Ident:
		return f.Name
	case *ast.SelectorExpr:
		if x, ok := f.X.(*ast.Ident); ok {
			return x.Name + "." + f.Sel.Name
		}
		return "." + f.Sel.Name
	}
	return ""
}
