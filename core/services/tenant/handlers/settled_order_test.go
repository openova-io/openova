package handlers

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/services/tenant/store"
)

// anOrder is a settled order that brings nothing but its own id.
var anOrder = settledOrder{purchase: store.Commerce{OrderID: "o-1"}}

// launchTenant announces the first launch of a record, for the tests of what is
// announced.
func (h *Handler) launchTenant(ctx context.Context, t *store.Tenant) error {
	return h.launchTenantRun(ctx, t, "")
}

// Without an order nothing is launched and nothing is written, also when a
// program passes the zero value.
func TestLaunch_TheZeroValueIsNoSettledOrder(t *testing.T) {
	s, prod := parkedOrder(), &recordingProducer{}
	h := &Handler{Producer: prod}
	if got, err := h.launchFrom(context.Background(), s, "t-1", statusPendingPayment, settledOrder{}); got != nil || !errors.Is(err, errNotSettled) {
		t.Errorf("launchFrom = %v, %v; want errNotSettled", got, err)
	}
	if got, err := h.finishLaunch(context.Background(), s, "t-1", settledOrder{}); got != nil || !errors.Is(err, errNotSettled) {
		t.Errorf("finishLaunch = %v, %v; want errNotSettled", got, err)
	}
	if s.t.Status != statusPendingPayment || len(prod.published) != 0 {
		t.Errorf("the record is %q and %d events went out", s.t.Status, len(prod.published))
	}
}

// onlyIn: where the service may name the parts of a start. A place that is not
// listed starts an Organization, or makes a settledOrder, past the rule.
var onlyIn = map[string][]string{
	"LaunchTenant":         {"handlers.launchFrom", "store.LaunchTenant"},
	"TakeOverAnnouncement": {"handlers.finishLaunch"},
	"announceLaunch":       {"handlers.launchFrom", "handlers.finishLaunch"},
	"launchTenantRun":      {"handlers.announceLaunch"},
	`"tenant.created"`:     {"handlers.launchTenantRun"},
	"settledOrder{}":       {"handlers.settledBy", "handlers.again"},
	"settledBy":            {"handlers.launchPaid", "handlers.askSettled"},
	"launchPaid":           {"handlers.InternalLaunchTenant"},
}

// The rule lies in one place: no other code of the service starts an
// Organization or makes a settledOrder of its own.
func TestOnlyASettledOrderStartsAnOrganization(t *testing.T) {
	seen := map[string]bool{}
	note := func(what, where string) {
		allowed, watched := onlyIn[what]
		if !watched {
			return
		}
		seen[what+" in "+where] = true
		if !has(allowed, where) {
			t.Errorf("%s names %s; only %s may: an Organization starts through settled_order.go", where, what, strings.Join(allowed, " and "))
		}
	}
	err := filepath.WalkDir("..", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return err
		}
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
		if err != nil {
			return err
		}
		for _, decl := range file.Decls {
			where := file.Name.Name + ", outside a function"
			var body ast.Node = decl
			if fn, ok := decl.(*ast.FuncDecl); ok {
				if fn.Body == nil {
					continue
				}
				where, body = file.Name.Name+"."+fn.Name.Name, fn.Body
			} else if g := decl.(*ast.GenDecl); g.Tok == token.TYPE {
				continue
			}
			ast.Inspect(body, func(n ast.Node) bool {
				switch x := n.(type) {
				case *ast.Ident:
					note(x.Name, where)
				case *ast.BasicLit:
					note(x.Value, where)
				case *ast.CompositeLit:
					// The zero value is refused where it is used.
					if name, ok := x.Type.(*ast.Ident); ok && name.Name == "settledOrder" && len(x.Elts) > 0 {
						note("settledOrder{}", where)
					}
				case *ast.AssignStmt:
					for _, to := range x.Lhs {
						if field, ok := to.(*ast.SelectorExpr); ok && strings.HasPrefix(selected(field), "purchase") {
							t.Errorf("%s writes into a settledOrder", where)
						}
					}
				}
				return true
			})
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for what, places := range onlyIn {
		for _, where := range places {
			if !seen[what+" in "+where] {
				t.Errorf("%s is no longer named in %s: this test looks for the wrong names", what, where)
			}
		}
	}
}

// selected is the path of a selector behind its variable: purchase.OrderID.
func selected(x *ast.SelectorExpr) string {
	if inner, ok := x.X.(*ast.SelectorExpr); ok {
		return selected(inner) + "." + x.Sel.Name
	}
	return x.Sel.Name
}
