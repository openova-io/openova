// Command timer-loops prints every wait on a timer inside a loop of the Go files under one folder, as
// a JSON object: file path -> line numbers. It judges nothing: scripts/check-no-new-polling.py calls it
// for its metric go_timer and compares the counts with the baseline.
//
//	cd tools/guards && go run ./cmd/timer-loops <folder>
//
// A wait is, in the body, the condition or the post statement of a for loop, or in the body of a range:
//
//   - time.After( or time.NewTimer(;
//   - .Reset( with an argument on a name that holds a timer of time.NewTimer;
//   - a call of a function of the same package that waits so for a time.Duration it is given;
//   - a call through a name of the same package to which time.After or time.NewTimer was assigned;
//     through the name After only where the result is received (<-c.After(d)), for a time.Time has a
//     method After too.
//
// So a timeout or a deadline outside a loop is none. Names are matched within one folder, without
// types: a wait function of another package is not seen. Files that end in _test.go, links and the
// folders .git and node_modules are not read. Exit 2 when the folder or a file cannot be read, a file
// that is not Go included: nothing is said about a tree that was read in part.
package main

import (
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) != 1 {
		_, _ = fmt.Fprintln(stderr, "usage: timer-loops <folder>")
		return 2
	}
	found, err := scan(args[0])
	if err == nil {
		err = json.NewEncoder(stdout).Encode(found)
	}
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "timer-loops:", err)
		return 2
	}
	return 0
}

// scan reads the tree package by package (one folder is one package).
func scan(root string) (map[string][]int, error) {
	fset, folders := token.NewFileSet(), map[string]map[string]*ast.File{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return err
		case d.IsDir() && (d.Name() == ".git" || d.Name() == "node_modules"):
			return filepath.SkipDir
		case !d.Type().IsRegular() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go"):
			return nil
		}
		file, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		folder := filepath.Dir(rel)
		if folders[folder] == nil {
			folders[folder] = map[string]*ast.File{}
		}
		folders[folder][filepath.ToSlash(rel)] = file
		return nil
	})
	if err != nil {
		return nil, err
	}
	found := map[string][]int{}
	for _, files := range folders {
		p := learn(files)
		for path, file := range files {
			if lines := p.loops(fset, file); len(lines) > 0 {
				found[path] = lines
			}
		}
	}
	return found, nil
}

// fn is a function by its name and its number of parameters: two types of one package may each have
// a method of the same name.
type fn struct {
	name   string
	params int
}

// pkg holds the names by which one package waits on a timer.
type pkg struct {
	timePkg  map[*ast.File]string // the name under which a file imports the package time
	timers   map[string]bool      // names that hold a timer
	aliases  map[string]bool      // names to which time.After or time.NewTimer was assigned
	waits    map[fn]bool          // functions that wait for a duration they are given
	received map[ast.Expr]bool    // what stands behind an arrow <-
}

func learn(files map[string]*ast.File) *pkg {
	p := &pkg{map[*ast.File]string{}, map[string]bool{}, map[string]bool{}, map[fn]bool{}, map[ast.Expr]bool{}}
	for _, file := range files {
		p.timePkg[file] = "time"
		for _, spec := range file.Imports {
			if path, _ := strconv.Unquote(spec.Path.Value); path == "time" && spec.Name != nil {
				p.timePkg[file] = spec.Name.Name
			}
		}
	}
	for _, file := range files {
		ast.Inspect(file, func(n ast.Node) bool {
			if arrow, ok := n.(*ast.UnaryExpr); ok && arrow.Op == token.ARROW {
				p.received[arrow.X] = true
			}
			return true
		})
		assigned(file, func(name string, value ast.Expr) {
			if p.isTimer(file, value) {
				p.aliases[name] = true
			}
			if call, ok := value.(*ast.CallExpr); ok && p.isTimer(file, call.Fun) && lastName(call.Fun) == "NewTimer" {
				p.timers[name] = true
			}
		})
	}
	// A function that hands its duration on to such a function waits too, so until nothing is new.
	for before := -1; before != len(p.waits); {
		before = len(p.waits)
		for _, file := range files {
			learnFunc := func(name string, typ *ast.FuncType, body *ast.BlockStmt) {
				if given := durations(typ, p.timePkg[file]); body != nil && len(given) > 0 && p.waitsFor(file, body, given) {
					p.waits[fn{name, typ.Params.NumFields()}] = true
				}
			}
			for _, decl := range file.Decls {
				if f, ok := decl.(*ast.FuncDecl); ok {
					learnFunc(f.Name.Name, f.Type, f.Body)
				}
			}
			assigned(file, func(name string, value ast.Expr) {
				if f, ok := value.(*ast.FuncLit); ok {
					learnFunc(name, f.Type, f.Body)
				}
			})
		}
	}
	return p
}

// assigned calls visit for every name that gets a value: an assignment, a var, a field of a literal.
func assigned(file *ast.File, visit func(name string, value ast.Expr)) {
	ast.Inspect(file, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.AssignStmt:
			for i := range n.Lhs {
				if len(n.Lhs) == len(n.Rhs) {
					visit(lastName(n.Lhs[i]), n.Rhs[i])
				}
			}
		case *ast.ValueSpec:
			for i := range n.Values {
				if len(n.Names) == len(n.Values) {
					visit(n.Names[i].Name, n.Values[i])
				}
			}
		case *ast.KeyValueExpr:
			if key, ok := n.Key.(*ast.Ident); ok {
				visit(key.Name, n.Value)
			}
		}
		return true
	})
}

// isTimer says whether an expression is time.After or time.NewTimer itself.
func (p *pkg) isTimer(file *ast.File, e ast.Expr) bool {
	sel, ok := e.(*ast.SelectorExpr)
	return ok && isName(sel.X, p.timePkg[file]) && (sel.Sel.Name == "After" || sel.Sel.Name == "NewTimer")
}

// isWait says whether a call waits on a timer, by the names this package has for it.
func (p *pkg) isWait(file *ast.File, call *ast.CallExpr) bool {
	if p.isTimer(file, call.Fun) {
		return true
	}
	name := lastName(call.Fun)
	if sel, ok := call.Fun.(*ast.SelectorExpr); ok {
		if isName(sel.X, p.timePkg[file]) {
			return false
		}
		if name == "Reset" && len(call.Args) == 1 && p.timers[lastName(sel.X)] {
			return true
		}
	}
	return p.waits[fn{name, len(call.Args)}] || p.aliases[name] && len(call.Args) == 1 && (name != "After" || p.received[call])
}

// waitsFor says whether a body holds a wait whose arguments name one of the given parameters.
func (p *pkg) waitsFor(file *ast.File, body ast.Node, given map[string]bool) bool {
	yes := false
	ast.Inspect(body, func(n ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok && p.isWait(file, call) {
			for _, arg := range call.Args {
				ast.Inspect(arg, func(n ast.Node) bool {
					id, ok := n.(*ast.Ident)
					yes = yes || ok && given[id.Name]
					return true
				})
			}
		}
		return !yes
	})
	return yes
}

// loops returns the line of every wait that a loop of the file repeats.
func (p *pkg) loops(fset *token.FileSet, file *ast.File) []int {
	at := map[token.Pos]bool{} // a wait in two nested loops is one wait
	repeated := func(n ast.Node) {
		ast.Inspect(n, func(n ast.Node) bool {
			if call, ok := n.(*ast.CallExpr); ok && p.isWait(file, call) {
				at[call.Pos()] = true
			}
			return true
		})
	}
	ast.Inspect(file, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.ForStmt:
			if n.Cond != nil {
				repeated(n.Cond)
			}
			if n.Post != nil {
				repeated(n.Post)
			}
			repeated(n.Body)
		case *ast.RangeStmt:
			repeated(n.Body)
		}
		return true
	})
	var lines []int
	for pos := range at {
		lines = append(lines, fset.Position(pos).Line)
	}
	sort.Ints(lines)
	return lines
}

// durations returns the names of the parameters of type time.Duration.
func durations(typ *ast.FuncType, timePkg string) map[string]bool {
	names := map[string]bool{}
	for _, field := range typ.Params.List {
		if sel, ok := field.Type.(*ast.SelectorExpr); ok && isName(sel.X, timePkg) && sel.Sel.Name == "Duration" {
			for _, name := range field.Names {
				names[name.Name] = true
			}
		}
	}
	return names
}

func isName(e ast.Expr, name string) bool {
	id, ok := e.(*ast.Ident)
	return ok && id.Name == name
}

// lastName is x for x and for a.b.x, and empty for anything else.
func lastName(e ast.Expr) string {
	switch e := e.(type) {
	case *ast.Ident:
		return e.Name
	case *ast.SelectorExpr:
		return e.Sel.Name
	}
	return ""
}
