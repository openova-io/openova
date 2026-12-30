package store_test

import (
	"go/ast"
	"go/constant"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// Account credit is payments and credit notes less their allocations. This
// guard is the Go equivalent of a grep, on the parsed source: across every
// non-test Go file of the module, a SQL text that inserts a payment or a
// credit note sits only in postAccountCreditTx, the one function that puts
// credit on the account and holds the wallet predicate; one that changes a
// payment or a credit note, or changes or removes an allocation (which frees
// credit), sits only in a writer named here, each of which takes no new
// money: the refund (refused for a wallet Organization first), the SLA
// credit's label of its own note, and the wallet booking's link of its
// payment. SQL is read the way it can be written: a table name with or
// without a schema and quotes, and a constant string concatenation folded to
// its value before it is matched.
var (
	moneyTable     = `(?:"?\w+"?\.)?"?(?:payments|credit_notes)\b"?`
	allocTable     = `(?:only\s+)?(?:"?\w+"?\.)?"?invoice_allocations\b"?`
	creditInsert   = regexp.MustCompile(`(?i)\binsert\s+into\s+` + moneyTable)
	creditChange   = regexp.MustCompile(`(?i)\b(?:update\s+(?:only\s+)?` + moneyTable + `|update\s+` + allocTable + `|delete\s+from\s+` + allocTable + `)`)
	creditChangers = map[string]bool{"RefundPayment": true, "IssueSLACredit": true, "bookWalletAttemptTx": true}
)

type goSource struct{ path, src string }

// scanCreditWriters returns every credit write outside its writer and the
// number of credit inserts found.
func scanCreditWriters(t *testing.T, srcs []goSource) (bad []string, inserts int) {
	t.Helper()
	type parsed struct {
		path string
		file *ast.File
	}
	var files []parsed
	consts := map[string]map[string]ast.Expr{} // package directory -> constant name -> value
	for _, s := range srcs {
		f, err := parser.ParseFile(token.NewFileSet(), s.path, s.src, 0)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, parsed{s.path, f})
		dir := filepath.Dir(s.path)
		if consts[dir] == nil {
			consts[dir] = map[string]ast.Expr{}
		}
		ast.Inspect(f, func(n ast.Node) bool {
			if g, ok := n.(*ast.GenDecl); ok && g.Tok == token.CONST {
				for _, sp := range g.Specs {
					vs := sp.(*ast.ValueSpec)
					for i, name := range vs.Names {
						if i < len(vs.Values) {
							consts[dir][name.Name] = vs.Values[i]
						}
					}
				}
			}
			return true
		})
	}
	for _, p := range files {
		known := consts[filepath.Dir(p.path)]
		var fold func(e ast.Expr, depth int) (constant.Value, bool)
		fold = func(e ast.Expr, depth int) (constant.Value, bool) {
			if depth > 16 {
				return nil, false
			}
			switch e := e.(type) {
			case *ast.BasicLit:
				if e.Kind != token.STRING {
					return nil, false
				}
				s, err := strconv.Unquote(e.Value)
				return constant.MakeString(s), err == nil
			case *ast.ParenExpr:
				return fold(e.X, depth+1)
			case *ast.Ident:
				if v, ok := known[e.Name]; ok {
					return fold(v, depth+1)
				}
			case *ast.BinaryExpr:
				if e.Op != token.ADD {
					return nil, false
				}
				x, okx := fold(e.X, depth+1)
				y, oky := fold(e.Y, depth+1)
				if okx && oky && x.Kind() == constant.String && y.Kind() == constant.String {
					return constant.BinaryOp(x, token.ADD, y), true
				}
			}
			return nil, false
		}
		check := func(owner string, n ast.Node) {
			ast.Inspect(n, func(n ast.Node) bool {
				e, ok := n.(ast.Expr)
				if !ok {
					return true
				}
				switch e.(type) {
				case *ast.BasicLit, *ast.BinaryExpr, *ast.ParenExpr:
				default:
					return true
				}
				v, ok := fold(e, 0)
				if !ok {
					return true
				}
				s := constant.StringVal(v)
				if creditInsert.MatchString(s) {
					if owner != "postAccountCreditTx" {
						bad = append(bad, p.path+": "+owner+" inserts "+creditInsert.FindString(s))
					}
					inserts++
				}
				if creditChange.MatchString(s) && !creditChangers[owner] {
					bad = append(bad, p.path+": "+owner+" runs "+creditChange.FindString(s))
				}
				return false // a folded expression is matched once, as a whole
			})
		}
		for _, d := range p.file.Decls {
			owner := "a package-level declaration"
			if fn, ok := d.(*ast.FuncDecl); ok {
				owner = fn.Name.Name
			}
			check(owner, d)
		}
	}
	return bad, inserts
}

func moduleSources(t *testing.T, root string) []goSource {
	t.Helper()
	var srcs []goSource
	err := filepath.WalkDir(root, func(path string, e fs.DirEntry, err error) error {
		if err != nil || e.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return err
		}
		b, err := os.ReadFile(filepath.Clean(path))
		if err != nil {
			return err
		}
		srcs = append(srcs, goSource{path, string(b)})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return srcs
}

func TestAccountCreditHasOneWriter(t *testing.T) {
	bad, inserts := scanCreditWriters(t, moduleSources(t, "../.."))
	if inserts != 2 || len(bad) != 0 {
		t.Fatalf("credit writers outside postAccountCreditTx: %v (inserts found: %d, want the two of postAccountCreditTx)", bad, inserts)
	}
}

// The shapes a writer nobody thought of could take: each is found.
func TestAccountCreditGuardReadsSQLAsItCanBeWritten(t *testing.T) {
	shapes := map[string]string{
		"W4 schema":         "func w(){ _ = `INSERT INTO public.payments (customer_id) VALUES ($1)` }",
		"W5 quoted":         "func w(){ _ = `insert into \"payments\" (customer_id) VALUES ($1)` }",
		"W5 schema quoted":  "func w(){ _ = `insert into \"public\".\"credit_notes\" (id) VALUES ($1)` }",
		"W6 concatenation":  "func w(){ _ = \"INSERT INTO \" + \"payments (customer_id) VALUES ($1)\" }",
		"W6 constant":       "const tbl = \"credit_notes\"\nfunc w(){ _ = (\"insert into \" + tbl) + \" (id) VALUES ($1)\" }",
		"W7 allocation":     "func w(){ _ = `UPDATE invoice_allocations SET amount = 0 WHERE id = $1` }",
		"W7 quoted":         "func w(){ _ = `update public.\"invoice_allocations\" set amount = 0` }",
		"delete allocation": "func w(){ _ = `DELETE FROM invoice_allocations WHERE id = $1` }",
		"change a payment":  "func w(){ _ = `UPDATE \"payments\" SET amount = 0` }",
	}
	names := make([]string, 0, len(shapes))
	for name := range shapes {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		bad, _ := scanCreditWriters(t, []goSource{{"x/w.go", "package x\n" + shapes[name] + "\n"}})
		if len(bad) == 0 {
			t.Errorf("%s: the guard did not find the credit write", name)
		}
	}
	// A table whose name only begins like a credit table is not one.
	if bad, n := scanCreditWriters(t, []goSource{{"x/w.go", "package x\nfunc w(){ _ = `INSERT INTO payments_archive (id) VALUES ($1)` }\n"}}); len(bad) != 0 || n != 0 {
		t.Errorf("payments_archive read as a credit table: %v", bad)
	}
	// The one writer may insert, once per literal.
	if bad, n := scanCreditWriters(t, []goSource{{"x/w.go", "package x\nfunc postAccountCreditTx(){ _ = \"INSERT INTO \" + \"payments (id) VALUES ($1)\" }\n"}}); len(bad) != 0 || n != 1 {
		t.Errorf("the one writer: bad %v, inserts %d; want none and one", bad, n)
	}
}

// Every transaction that passed postAccountCreditTx, refuseForTheWalletTx or
// markWalletCreditTx (the mark ApplyCredit sets before it lowers old credit)
// ends in commitTx, which reads the Organization's available credit in the
// same transaction: a function of the store that reaches any of them,
// directly or through functions that take the transaction, never calls
// Commit itself.
func TestWalletCreditTransactionsCommitThroughTheInvariant(t *testing.T) {
	type fn struct {
		calls  map[string]bool
		takeTx bool
		commit bool
	}
	funcs := map[string]*fn{}
	for _, s := range moduleSources(t, ".") {
		if filepath.Dir(s.path) != "." {
			continue
		}
		f, err := parser.ParseFile(token.NewFileSet(), s.path, s.src, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range f.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Body == nil {
				continue
			}
			x := &fn{calls: map[string]bool{}}
			for _, p := range fd.Type.Params.List {
				if star, ok := p.Type.(*ast.StarExpr); ok {
					if sel, ok := star.X.(*ast.SelectorExpr); ok && sel.Sel.Name == "Tx" {
						x.takeTx = true
					}
				}
			}
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				switch f := call.Fun.(type) {
				case *ast.Ident:
					x.calls[f.Name] = true
				case *ast.SelectorExpr:
					x.calls[f.Sel.Name] = true
					if f.Sel.Name == "Commit" {
						x.commit = true
					}
				}
				return true
			})
			funcs[fd.Name.Name] = x
		}
	}
	reach := map[string]bool{"postAccountCreditTx": true, "refuseForTheWalletTx": true, "markWalletCreditTx": true}
	owners := map[string]bool{}
	for changed := true; changed; {
		changed = false
		for name, x := range funcs {
			if reach[name] || owners[name] {
				continue
			}
			for callee := range x.calls {
				if !reach[callee] {
					continue
				}
				if x.takeTx {
					reach[name] = true
				} else {
					owners[name] = true
				}
				changed = true
				break
			}
		}
	}
	var bad []string
	for name := range owners {
		if funcs[name].commit {
			bad = append(bad, name)
		}
	}
	sort.Strings(bad)
	if len(owners) < 8 || len(bad) != 0 {
		t.Fatalf("transactions that pass the credit writer (%d) and commit without the invariant read: %v", len(owners), bad)
	}
}
