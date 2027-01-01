package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const (
	servicePath = "github.com/openova-io/openova/core/services/tenant"
	storePath   = servicePath + "/store"
	driverPath  = "go.mongodb.org/mongo-driver/v2/mongo"
)

// driverWrites are the calls of the driver that change documents.
var driverWrites = []string{
	"InsertOne", "InsertMany", "UpdateOne", "UpdateMany", "UpdateByID", "ReplaceOne", "DeleteOne", "DeleteMany",
	"FindOneAndUpdate", "FindOneAndReplace", "FindOneAndDelete", "BulkWrite",
}

// launchSteps are the functions beside store.Organizations that write: the
// steps of a launch, which take Organizations.Launches().
var launchSteps = []string{"Launch", "FinishLaunch", "LaunchEnded", "LaunchGivenUp"}

// Every change of an Organization goes through store.Organizations and the
// launch steps beside it. A writing method or function of the store that is used
// outside the store's package is a change past them: its events are not handed
// over with it, and the move to another store would miss it.
//
// The test reads the types of the code, so a renamed method, an alias or a
// variable that holds the method is found as well. An interface of another
// package says nothing about what it holds, so the store itself is not let into
// one: outside its package it is made once and given to what asks it for the
// Organizations and for nothing else (heldPastTheSeam).
//
// The second store (store.Tables) is opened by no program at all until a later
// release moves the Organizations into it: a record written there is one that
// nobody reads. The rehearsal of that move (store.Rehearsal) writes into the
// tables inside the store's package and takes back what it wrote; a program can
// only start it and read its report.
func TestNoWriteOfTheStoreOutsideItsPackage(t *testing.T) {
	fset := token.NewFileSet()
	pkgs, exports := goList(t)
	from := importer.ForCompiler(fset, "gc", func(path string) (io.ReadCloser, error) {
		return os.Open(exports[path])
	})

	var writes, functions map[string]bool
	opensTables := false
	for _, p := range pkgs {
		if p.ImportPath == storePath {
			files, info := check(t, fset, from, p)
			writes, functions = writing(usesOf(files, info))
			for _, of := range info.Defs {
				opensTables = opensTables || of != nil && of.Name() == "NewTables"
			}
		}
	}
	names := slices.Sorted(maps.Keys(writes))
	t.Logf("the store's %d writing methods: %s", len(names), strings.Join(names, ", "))
	t.Logf("its writing functions: %s", strings.Join(slices.Sorted(maps.Keys(functions)), ", "))
	if !opensTables {
		t.Error("store.NewTables is not found: this test looks for the wrong name")
	}
	for _, known := range append([]string{"CreateOwned", "TakeUpUnpaid"}, launchSteps...) {
		if !functions[known] {
			t.Errorf("%s is not found as a writing function: this test looks for the wrong calls", known)
		}
	}
	for _, known := range []string{"CreateTenant", "UpdateTenant", "DeleteTenant", "LaunchTenant", "AddMember", "LockOrganization"} {
		if !writes[known] {
			t.Errorf("%s is not found as a writing method: this test looks for the wrong calls", known)
		}
	}

	read := 0
	for _, p := range pkgs {
		if p.ImportPath == storePath {
			continue
		}
		read++
		files, info := check(t, fset, from, p)
		for _, h := range heldPastTheSeam(t, from, files, info, writes) {
			t.Errorf("%s: %s: use store.Organizations", fset.Position(h.at), h.what)
		}
		for _, u := range usesOf(files, info) {
			pkg, on := methodOf(u.of)
			switch {
			case pkg == storePath && on != "Organizations" && writes[u.of.Name()]:
				t.Errorf("%s: %s.%s writes past the one seam: use store.Organizations", fset.Position(u.at), on, u.of.Name())
			case pkg == storePath && on == "" && functions[u.of.Name()] && !slices.Contains(launchSteps, u.of.Name()):
				t.Errorf("%s: store.%s writes past the one seam: use store.Organizations", fset.Position(u.at), u.of.Name())
			case u.of.FullName() == storePath+".NewTables":
				t.Errorf("%s: a program opens the tables of the Organizations before their move", fset.Position(u.at))
			case pkg == driverPath && slices.Contains(driverWrites, u.of.Name()):
				t.Errorf("%s: %s.%s writes to the document store itself", fset.Position(u.at), on, u.of.Name())
			}
		}
	}
	if read < 2 {
		t.Errorf("only %d packages were read", read)
	}
}

// held is a place that holds the store itself.
type held struct {
	at   token.Pos
	what string
}

// heldPastTheSeam finds every expression, variable and type outside the store's
// package that is the store or a held Organization. Let through are the
// variable that store.New is given to, and a field that takes the store as the
// source of the Organizations: an interface with that one method. A type
// assertion that would get the store back out of an interface is found too.
func heldPastTheSeam(t *testing.T, from types.Importer, files []*ast.File, info *types.Info, writes map[string]bool) []held {
	t.Helper()
	pkg, err := from.Import(storePath)
	if err != nil {
		t.Fatal(err)
	}
	itself := types.NewPointer(pkg.Scope().Lookup("Store").Type())
	writesAsStore := func(e ast.Expr) bool {
		asked, ok := info.TypeOf(e).Underlying().(*types.Interface)
		if !ok || !types.Implements(itself, asked) {
			return false
		}
		return slices.ContainsFunc(slices.Collect(asked.Methods()), func(m *types.Func) bool { return writes[m.Name()] })
	}

	var found []held
	through := map[ast.Expr]bool{}
	for _, f := range files {
		ast.Inspect(f, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.AssignStmt:
				if n.Tok == token.DEFINE && len(n.Lhs) == 1 && makesTheStore(n.Rhs[0], info) {
					through[n.Lhs[0]], through[n.Rhs[0]] = true, true
				}
			case *ast.KeyValueExpr:
				if key, ok := n.Key.(*ast.Ident); ok && givesOrganizationsOnly(info.Uses[key]) {
					through[n.Value] = true
				}
			case *ast.TypeAssertExpr:
				if n.Type != nil && writesAsStore(n.Type) {
					found = append(found, held{n.Pos(), "a type assertion to writes of the store"})
				}
			case *ast.CaseClause:
				for _, e := range n.List {
					if info.Types[e].IsType() && writesAsStore(e) {
						found = append(found, held{e.Pos(), "a type switch to writes of the store"})
					}
				}
			}
			e, ok := n.(ast.Expr)
			if !ok {
				return true
			}
			if through[e] {
				return false
			}
			if isTheStore(info.TypeOf(e)) {
				found = append(found, held{e.Pos(), "the store itself is held past the one seam"})
				return false
			}
			return true
		})
	}
	return found
}

func makesTheStore(e ast.Expr, info *types.Info) bool {
	call, ok := e.(*ast.CallExpr)
	if !ok {
		return false
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	of, ok := info.Uses[sel.Sel].(*types.Func)
	return ok && of.FullName() == storePath+".New"
}

// givesOrganizationsOnly says of a field whether all it can be asked for is the
// Organizations.
func givesOrganizationsOnly(of types.Object) bool {
	field, ok := of.(*types.Var)
	if !ok || !field.IsField() {
		return false
	}
	asked, ok := field.Type().Underlying().(*types.Interface)
	return ok && asked.NumMethods() == 1 && asked.Method(0).Name() == "Organizations"
}

func isTheStore(is types.Type) bool {
	if is == nil {
		return false
	}
	is = types.Unalias(is)
	if ptr, ok := is.(*types.Pointer); ok {
		is = types.Unalias(ptr.Elem())
	}
	named, ok := is.(*types.Named)
	if !ok || named.Obj().Pkg() == nil || named.Obj().Pkg().Path() != storePath {
		return false
	}
	return slices.Contains([]string{"Store", "LockedOrganization", "Tables"}, named.Obj().Name())
}

// interfaceOf is the interface a method belongs to; nil for any other function.
func interfaceOf(f *types.Func) *types.Interface {
	recv := f.Signature().Recv()
	if recv == nil {
		return nil
	}
	of, _ := recv.Type().Underlying().(*types.Interface)
	return of
}

// writing are the methods of the store and the functions of its package that
// change documents, by themselves or through another one, also one they call
// through an interface of the package. LockOrganization, which hands out the
// Organization they write, is one of the methods.
func writing(uses []use) (methods, functions map[string]bool) {
	methods, functions = map[string]bool{}, map[string]bool{}
	kind := func(f *types.Func) map[string]bool {
		switch pkg, on := methodOf(f); {
		case pkg != storePath:
			return nil
		case on == "":
			return functions
		case on == "Store", on == "LockedOrganization", interfaceOf(f) != nil && on != "Organizations":
			return methods
		}
		return nil
	}
	for grown := true; grown; {
		grown = false
		for _, u := range uses {
			if u.in == nil {
				continue
			}
			found := kind(u.in)
			if found == nil || found[u.in.Name()] {
				continue
			}
			pkg, _ := methodOf(u.of)
			byDriver := pkg == driverPath && slices.Contains(driverWrites, u.of.Name())
			if byDriver || kind(u.of)[u.of.Name()] {
				found[u.in.Name()], grown = true, true
			}
		}
	}
	if slices.ContainsFunc(uses, func(u use) bool { return u.in != nil && u.in.Name() == "LockOrganization" }) {
		methods["LockOrganization"] = true
	}
	return methods, functions
}

// use is one place that names a function.
type use struct {
	at token.Pos
	of *types.Func
	in *types.Func // the declared function around it; nil outside of one
}

// check reads a package and the types of its code.
func check(t *testing.T, fset *token.FileSet, from types.Importer, p listed) ([]*ast.File, *types.Info) {
	t.Helper()
	var files []*ast.File
	for _, name := range p.GoFiles {
		f, err := parser.ParseFile(fset, filepath.Join(p.Dir, name), nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, f)
	}
	info := &types.Info{
		Uses: map[*ast.Ident]types.Object{}, Defs: map[*ast.Ident]types.Object{},
		Types: map[ast.Expr]types.TypeAndValue{},
	}
	conf := types.Config{Importer: from}
	if _, err := conf.Check(p.ImportPath, fset, files, info); err != nil {
		t.Fatalf("%s: %v", p.ImportPath, err)
	}
	return files, info
}

func usesOf(files []*ast.File, info *types.Info) []use {
	var uses []use
	for _, f := range files {
		for _, d := range f.Decls {
			var in *types.Func
			if fn, ok := d.(*ast.FuncDecl); ok {
				in, _ = info.Defs[fn.Name].(*types.Func)
			}
			ast.Inspect(d, func(n ast.Node) bool {
				if id, ok := n.(*ast.Ident); ok {
					if of, ok := info.Uses[id].(*types.Func); ok {
						uses = append(uses, use{at: id.Pos(), of: of, in: in})
					}
				}
				return true
			})
		}
	}
	return uses
}

// methodOf names the package and the type a method belongs to; no type for a
// function.
func methodOf(f *types.Func) (pkg, on string) {
	if f.Pkg() != nil {
		pkg = f.Pkg().Path()
	}
	recv := f.Signature().Recv()
	if recv == nil {
		return pkg, ""
	}
	of := recv.Type()
	if ptr, ok := of.(*types.Pointer); ok {
		of = ptr.Elem()
	}
	if named, ok := of.(*types.Named); ok {
		return pkg, named.Obj().Name()
	}
	return pkg, of.String()
}

type listed struct {
	ImportPath, Dir, Export string
	GoFiles                 []string
}

// goList returns the packages of this service, and for every package they
// import the file with its types.
func goList(t *testing.T) (service []listed, exports map[string]string) {
	t.Helper()
	cmd := exec.Command("go", "list", "-export", "-deps", "-json=ImportPath,Dir,Export,GoFiles", "./...")
	cmd.Stderr = os.Stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(fmt.Errorf("go list: %w", err))
	}
	exports = map[string]string{}
	for dec := json.NewDecoder(strings.NewReader(string(out))); ; {
		var p listed
		if err := dec.Decode(&p); errors.Is(err, io.EOF) {
			return service, exports
		} else if err != nil {
			t.Fatal(err)
		}
		exports[p.ImportPath] = p.Export
		if p.ImportPath == servicePath || strings.HasPrefix(p.ImportPath, servicePath+"/") {
			service = append(service, p)
		}
	}
}
