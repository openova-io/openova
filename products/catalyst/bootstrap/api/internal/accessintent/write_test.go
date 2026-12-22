package accessintent

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
)

// grantRows is GET /grants as a viewer, by grant name.
func grantRows(t *testing.T, e *env) map[string]map[string]any {
	t.Helper()
	status, _, body := e.do(viewer, "GET", "/grants", nil)
	if status != 200 {
		t.Fatalf("GET /grants = %d %v", status, body)
	}
	out := map[string]map[string]any{}
	for _, it := range items(body) {
		out[it["name"].(string)] = it
	}
	return out
}

// approvalsOf is spec.approvals of the file of grant shop/g1, by "by".
func approvalsOf(e *env) []any {
	var out []any
	a, _ := e.file(pluralGrants, "shop", "g1")["spec"].(map[string]any)["approvals"].([]any)
	for _, x := range a {
		out = append(out, x.(map[string]any)["by"])
	}
	return out
}

// TestRequestedIsNotGranted: an answer says "in force" only when the access
// controller of the primary region reports the grant Active for the spec the
// region holds now, read from that region's object, never from a commit.
func TestRequestedIsNotGranted(t *testing.T) {
	t.Run("a request on a target that needs no approval is approved, not yet in force, until the region reports it Active", func(t *testing.T) {
		e := newEnv(t)
		status, _, body := e.do(dev, "POST", "/grants", ask("shop", "open", 0, time.Hour))
		g, _ := body["grant"].(map[string]any)
		if status != 202 || body["state"] != "applied" || g["inForce"] != false || g["phase"] != "" || g["message"] != "approved, not yet in force" {
			t.Fatalf("answer = %d %v: the commit is applied, and still nothing is in force", status, body)
		}
		name := g["name"].(string)
		if row := grantRows(t, e)[name]; row["inForce"] != false || row["message"] != "approved, not yet in force" {
			t.Fatalf("row before the controller = %v", row)
		}
		e.cache.status("shop", name, "Active", "")
		if row := grantRows(t, e)[name]; row["inForce"] != true || row["phase"] != "Active" || row["message"] != "in force until 2026-12-01T11:00:00Z" {
			t.Fatalf("row once the region reports Active = %v", row)
		}
		e.now = testNow.Add(time.Hour)
		if row := grantRows(t, e)[name]; row["inForce"] != false || row["message"] != "ended at 2026-12-01T11:00:00Z" {
			t.Fatalf("row at the end of the window = %v, want not in force on the server's clock", row)
		}
	})
	t.Run("a status of an earlier generation says nothing of the spec now", func(t *testing.T) {
		e := newEnv(t)
		e.grant("shop", "g1", pending("dev@example.org").approved("admin@example.org"))
		if row := grantRows(t, e)["g1"]; row["inForce"] != true {
			t.Fatalf("row = %v, want in force", row)
		}
		o := e.cache.Get(testCluster, "accessgrant", "shop", "g1")
		o.SetGeneration(2) // the spec changed; the controller has not seen it
		e.cache.set(o)
		if row := grantRows(t, e)["g1"]; row["inForce"] != false || row["phase"] != "" || row["message"] != "approved, not yet in force" {
			t.Fatalf("row = %v, want not in force while the status is of generation 1", row)
		}
	})
	t.Run("an answer never reads the status of an object that does not carry its change", func(t *testing.T) {
		e := newEnv(t)
		e.grant("shop", "g1", pending("dev@example.org").status("Active", ""))
		e.git.off.Store(true) // Flux does not apply
		e.d.SyncWait = 50 * time.Millisecond
		status, _, body := e.do(admin, "POST", "/grants/shop/g1/approvals", nil)
		if g, _ := body["grant"].(map[string]any); status != 202 || body["state"] != intent.StateCommitted || g["inForce"] != false || g["phase"] != "" || g["message"] != "approved, not yet in force" {
			t.Fatalf("answer = %d %v: the region holds the change before, Active; the answer must not say so", status, body)
		}
		status, _, body = e.do(admin2, "POST", "/grants", ask("shop", "open", 0, time.Hour))
		if g, _ := body["grant"].(map[string]any); status != 202 || body["state"] != intent.StateCommitted || g["inForce"] != false || g["message"] != "approved, not yet in force" {
			t.Fatalf("answer = %d %v", status, body)
		}
	})
	t.Run("a removal not applied yet says so", func(t *testing.T) {
		e := newEnv(t)
		e.grant("shop", "g1", pending("dev@example.org").approved("admin@example.org"))
		e.git.off.Store(true)
		e.d.SyncWait = 50 * time.Millisecond
		if status, _, body := e.do(admin2, "DELETE", "/grants/shop/g1", nil); status != 202 || body["message"] != "revoked, not yet removed in the primary region" {
			t.Fatalf("answer = %d %v", status, body)
		}
	})
}

// TestTwoDecidersOneWins: another writer decides between the read of a
// decision and its commit. The commit at the old blob loses; the route reads
// the file again, checks again, and tells the caller what was decided. It
// never overwrites the other decision.
func TestTwoDecidersOneWins(t *testing.T) {
	other := func(e *env, change func(spec map[string]any)) func() {
		return func() {
			f := e.file(pluralGrants, "shop", "g1")
			change(f["spec"].(map[string]any))
			b, err := intent.Serialize(&unstructured.Unstructured{Object: f})
			if err != nil {
				t.Error(err)
				return
			}
			e.git.Put(intent.OfferRepo, pathOf(testFQDN, pluralGrants, "shop", "g1"), b)
		}
	}
	approval := func(by string) func(spec map[string]any) {
		return func(spec map[string]any) {
			list, _ := spec["approvals"].([]any)
			spec["approvals"] = append(list, map[string]any{"by": by, "at": "2026-12-01T10:00:00Z"})
		}
	}
	t.Run("the other approver decided first", func(t *testing.T) {
		e := newEnv(t)
		e.grant("shop", "g1", pending("dev@example.org"))
		e.git.before = other(e, approval("admin2@example.org"))
		before := len(e.git.Commits())
		status, _, body := e.do(admin, "POST", "/grants/shop/g1/approvals", nil)
		if status != 409 || body["error"] != "not-pending" || !strings.Contains(message(body), "already decided: approved by admin2@example.org") {
			t.Fatalf("answer = %d %v, want 409 not-pending naming the approver who won", status, body)
		}
		if n, a := len(e.git.Commits())-before, approvalsOf(e); n != 0 || fmt.Sprint(a) != "[admin2@example.org]" {
			t.Fatalf("the loser made %d commits; approvals %v, want the winner's alone", n, a)
		}
	})
	t.Run("the other approver gave the first of two approvals: this one adds the second", func(t *testing.T) {
		e := newEnv(t)
		e.grant("shop", "g1", pending("op@example.org").on("strict"))
		e.git.before = other(e, approval("owner2@example.org"))
		status, _, body := e.do(owner, "POST", "/grants/shop/g1/approvals", nil)
		if a := approvalsOf(e); status != 202 || message(body) != "approved, not yet in force" || fmt.Sprint(a) != "[owner2@example.org owner@example.org]" {
			t.Fatalf("answer = %d %v, approvals %v: want both, the other's kept", status, body, a)
		}
	})
	t.Run("a suspension committed between the read and the commit of an approval", func(t *testing.T) {
		e := newEnv(t)
		e.grant("shop", "g1", pending("dev@example.org"))
		e.git.before = other(e, func(spec map[string]any) { spec["suspended"], spec["suspendReason"] = true, why })
		status, _, body := e.do(admin, "POST", "/grants/shop/g1/approvals", nil)
		if status != 409 || body["error"] != "not-pending" || !strings.Contains(message(body), "suspended") {
			t.Fatalf("answer = %d %v", status, body)
		}
	})
	t.Run("a target changed between two reads is the conflict of an ETag", func(t *testing.T) {
		e := newEnv(t)
		_, hdr, _ := e.do(admin, "PUT", "/targets/shop/open", spec("a"))
		etag := hdr.Get("ETag")
		e.waitApplied("accesstarget", "shop", "open", hdr.Get("Catalyst-Change-Id"))
		_, hdr, _ = e.do(admin2, "PUT", "/targets/shop/open", spec("b"))
		e.waitApplied("accesstarget", "shop", "open", hdr.Get("Catalyst-Change-Id"))
		if status, _, body := e.do(admin, "PUT", "/targets/shop/open", spec("c"), "If-Match", etag); status != 409 || body["error"] != "conflict" {
			t.Fatalf("answer = %d %v, want 409 conflict at the stale ETag", status, body)
		}
	})
}

// TestTwoDecidersRace runs two decisions on one grant at once, many times:
// exactly one wins; the other is told; a suspension is never undone by an
// approval that ran beside it.
func TestTwoDecidersRace(t *testing.T) {
	for i := 0; i < 40; i++ {
		e := newEnv(t)
		e.grant("shop", "g1", pending("dev@example.org"))
		path, body := "/grants/shop/g1/approvals", any(nil)
		if i%2 == 1 { // a suspension beside an approval
			path, body = "/grants/shop/g1/suspend", map[string]any{"reason": why}
		}
		got := make([]string, 2)
		var wg sync.WaitGroup
		call := func(j int, p *auth.Claims, path string, body any) {
			defer wg.Done()
			s, _, b := e.do(p, "POST", path, body)
			got[j] = fmt.Sprint(s, " ", b["error"])
		}
		wg.Add(2)
		go call(0, admin, path, body)
		go call(1, admin2, "/grants/shop/g1/approvals", nil)
		wg.Wait()
		s := e.file(pluralGrants, "shop", "g1")["spec"].(map[string]any)
		sort.Strings(got)
		switch {
		case i%2 == 0 && (got[0] != "202 <nil>" || got[1] != "409 not-pending" || len(approvalsOf(e)) != 1):
			t.Fatalf("run %d: answers %v, approvals %v: want one 202, one 409 not-pending, one approval", i, got, approvalsOf(e))
		case i%2 == 1 && (s["suspended"] != true || s["approvals"] != nil):
			t.Fatalf("run %d: spec %v, want suspended with no approval", i, s)
		}
	}
}

// TestHousekeeping: a request's commit removes the files of grants of its
// namespace whose recorded end lies more than 90 days back on the server's
// clock, and nothing else: never a live grant, never by a phase.
func TestHousekeeping(t *testing.T) {
	e := newEnv(t)
	at := func(daysAgo float64) grantOpt {
		end := -time.Duration(daysAgo * float64(day))
		return pending("x@example.org").window(end-time.Hour, end).status("Expired", "")
	}
	x := pending("x@example.org")
	e.grant("shop", "future", x.window(-time.Hour, 59*time.Minute).approved("admin@example.org"))
	e.grant("shop", "future-said-expired", x.window(0, 30*time.Minute).status("Expired", ""))
	e.grant("shop", "future-pending", x.window(20*day, 20*day+time.Hour).status("", ""))
	e.grant("shop", "ended-89d", at(89))
	e.grant("shop", "ended-91d", at(91))
	e.grant("shop", "ended-200d", at(200))
	helm, nofile, north := at(300), at(300), at(300).on("vault")
	helm.helm, nofile.cacheOnly = true, true
	e.grant("shop", "helm-300d", helm)
	e.grant("shop", "nofile-300d", nofile)
	e.grant("north", "other-ns-300d", north)

	status, _, body := e.do(dev, "POST", "/grants", ask("shop", "open", 0, time.Hour))
	if status != 202 || body["removed"] != float64(2) {
		t.Fatalf("answer = %d %v, want 2 removed", status, body)
	}
	for name, kept := range map[string]bool{"future": true, "future-said-expired": true, "future-pending": true, "ended-89d": true, "ended-91d": false, "ended-200d": false, "helm-300d": true} {
		if got := e.file(pluralGrants, "shop", name) != nil; got != kept {
			t.Errorf("file of %s present = %v, want %v", name, got, kept)
		}
	}
	if e.file(pluralGrants, "north", "other-ns-300d") == nil {
		t.Error("a request in shop removed a file of north")
	}
	if cs := e.git.Commits(); len(cs[len(cs)-1].Paths) != 3 {
		t.Fatalf("commit paths = %v, want the grant and the two removals in one commit", cs[len(cs)-1].Paths)
	}
	if e.cache.Get(testCluster, "accessgrant", "shop", "future") == nil {
		t.Fatal("the live grant is gone from the primary region")
	}

	// the clock of the server moves on two days: the grant that ended 89
	// days ago passes 90 days; the grants that ended since stay
	e.now = testNow.Add(2 * day)
	status, _, body = e.do(dev, "POST", "/grants", ask("shop", "open", 2*day, 2*day+time.Hour))
	if status != 202 || body["removed"] != float64(1) || e.file(pluralGrants, "shop", "ended-89d") != nil || e.file(pluralGrants, "shop", "future") == nil {
		t.Fatalf("answer = %d %v, want the 89-day grant removed two days later and the rest kept", status, body)
	}
}

// TestHousekeepingCap: at most 50 files at a time, the oldest end first.
func TestHousekeepingCap(t *testing.T) {
	e := newEnv(t)
	for i := 0; i < MaxRemoved+5; i++ {
		end := -time.Duration(100+i) * day
		e.grant("shop", fmt.Sprintf("old-%03d", i), pending("x@example.org").window(end-time.Hour, end).status("Expired", ""))
	}
	if status, _, body := e.do(dev, "POST", "/grants", ask("shop", "open", 0, time.Hour)); status != 202 || body["removed"] != float64(MaxRemoved) {
		t.Fatalf("answer = %d %v, want %d removed", status, body, MaxRemoved)
	}
	for i := 0; i < MaxRemoved+5; i++ {
		if kept, want := e.file(pluralGrants, "shop", fmt.Sprintf("old-%03d", i)) != nil, i < 5; kept != want { // old-000..004 ended last
			t.Errorf("old-%03d kept = %v, want %v", i, kept, want)
		}
	}
}

// TestNoClusterWriter: the package writes nothing to a cluster and commits
// only through intent.Submit: it imports no cluster client, and of the
// commit library it calls only Read and List.
func TestNoClusterWriter(t *testing.T) {
	files, _ := filepath.Glob("*.go") // the pattern is valid
	submits := 0
	fs := token.NewFileSet()
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fs, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, imp := range f.Imports {
			p, _ := strconv.Unquote(imp.Path.Value)
			for _, banned := range []string{"k8s.io/client-go", "sigs.k8s.io/controller-runtime", "k8s.io/apimachinery/pkg/runtime/schema"} {
				if strings.HasPrefix(p, banned) {
					t.Errorf("%s imports %s", name, p)
				}
			}
		}
		ast.Inspect(f, func(n ast.Node) bool {
			var sel *ast.SelectorExpr
			if call, ok := n.(*ast.CallExpr); ok {
				sel, _ = call.Fun.(*ast.SelectorExpr)
			}
			if sel == nil {
				return true
			}
			if x, ok := sel.X.(*ast.Ident); ok && x.Name == "intent" && sel.Sel.Name == "Submit" {
				submits++
			}
			if x, ok := sel.X.(*ast.SelectorExpr); ok && x.Sel.Name == "Git" && sel.Sel.Name != "Read" && sel.Sel.Name != "List" {
				t.Errorf("%s: %s calls Git.%s; a write goes through intent.Submit", name, fs.Position(sel.Pos()), sel.Sel.Name)
			}
			if sel.Sel.Name == "Commit" {
				t.Errorf("%s: %s calls Commit", name, fs.Position(sel.Pos()))
			}
			return true
		})
	}
	if submits != 6 { // putTarget, deleteTarget, request, decide (approve, suspend, resume), remove, hold
		t.Errorf("intent.Submit is called at %d places, want 6", submits)
	}
}

// TestRouteTable: the table of doc.go names every registered route once,
// each place it cites holds the function it names, and every refusal it
// names is a row of TestRoutes (or, for the disposition route, of
// TestDispose_Refused).
func TestRouteTable(t *testing.T) {
	registered, inTable := map[string]bool{}, map[string]bool{}
	router := chi.NewRouter()
	(&Routes{}).Register(router)
	_ = chi.Walk(router, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		registered[method+" "+route] = true
		return nil
	})
	doc, err1 := os.ReadFile("doc.go")
	tests, err2 := os.ReadFile("routes_test.go")
	dispositions, err3 := os.ReadFile("dispositions_test.go") // the rows of the disposition route
	if err1 != nil || err2 != nil || err3 != nil {
		t.Fatal(err1, err2, err3)
	}
	tests = append(tests, dispositions...)
	cites, codes := 0, 0
	for _, line := range strings.Split(string(doc), "\n") {
		if cells := strings.Split(line, "|"); len(cells) >= 5 {
			if route := strings.Fields(cells[1]); len(route) == 2 && strings.Contains(" GET PUT POST DELETE ", " "+route[0]+" ") {
				r := route[0] + " " + Base + route[1]
				if inTable[r] || !registered[r] {
					t.Errorf("doc.go names %s twice, or it is not registered", r)
				}
				inTable[r] = true
			}
		}
		fs := strings.Fields(strings.NewReplacer("(", " ", ")", " ", ",", " ", ";", " ", "|", " ").Replace(line))
		for i, f := range fs {
			if file, rest, ok := strings.Cut(f, ".go:"); ok {
				n, _ := strconv.Atoi(rest)
				name := filepath.Clean(filepath.Base(file) + ".go") // a file of this package only
				src, err := os.ReadFile(name)
				lines := strings.Split(string(src), "\n")
				if err != nil || n < 1 || n > len(lines) || !strings.HasPrefix(lines[n-1], "func ") {
					t.Errorf("doc.go cites %s, which is not the line of a function (%v)", f, err)
				}
				cites++
			}
			if s, err := strconv.Atoi(f); err == nil && s >= 400 && s <= 599 && i+1 < len(fs) {
				code := strings.Trim(fs[i+1], ".")
				if code == "" || strings.ToLower(code) != code || !strings.Contains(code, "-") {
					continue
				}
				codes++
				if !strings.Contains(string(tests), `code: "`+code+`"`) {
					t.Errorf("doc.go names the refusal %s %s, and no row of TestRoutes answers it", f, code)
				}
			}
		}
	}
	for r := range registered {
		if !inTable[r] {
			t.Errorf("the route %s is registered and not in the table of doc.go", r)
		}
	}
	if cites < 8 || codes < 20 {
		t.Errorf("doc.go cites %d places of the rules and names %d refusals, want the rules and refusals of every route", cites, codes)
	}
}

// TestRequestNamesAnAccount: a request on a target that offers accounts (the
// principals of kind ssh, the modes of kind database) names one of them and
// the grant's file carries it; any other account, or none, is refused with
// the accounts offered. A target that offers none takes no account. The row
// of a target lists what it offers.
func TestRequestNamesAnAccount(t *testing.T) {
	e := newEnv(t)
	policy := map[string]interface{}{"requesters": map[string]interface{}{"minTier": "developer"}, "maxDuration": "55m"}
	for name, kind := range map[string]string{"vm": "ssh", "orders": "database", "desk": "rdp", "page": "web"} {
		e.target("shop", name, map[string]interface{}{"kind": kind, kind: kindSpecs()[kind], "policy": policy})
	}
	for _, c := range []struct{ target, account, offered string }{
		{"vm", "reader", ""},
		{"orders", "rw", ""},
		{"desk", "", ""},
		{"page", "", ""},
		{"open", "", ""},
		{"vm", "", "ops, reader"},
		{"vm", "root", "ops, reader"},
		{"orders", "", "ro, rw"},
		{"orders", "postgres", "ro, rw"},
		{"desk", "svc-a", "offers no account"},
		{"page", "me", "offers no account"},
		{"open", "root", "offers no account"},
	} {
		b := ask("shop", c.target, 0, 30*time.Minute)
		if c.account != "" {
			b["account"] = c.account
		}
		status, _, body := e.do(dev, "POST", "/grants", b)
		if c.offered != "" {
			if status != 422 || body["error"] != "account-not-allowed" || !strings.Contains(message(body), c.offered) {
				t.Errorf("%s as %q = %d %v, want 422 account-not-allowed with %q", c.target, c.account, status, body, c.offered)
			}
			continue
		}
		g, _ := body["grant"].(map[string]any)
		if status != 202 || g == nil {
			t.Errorf("%s as %q = %d %v, want 202", c.target, c.account, status, body)
			continue
		}
		if got, _ := spec1(t, e, pluralGrants, g["name"].(string))["account"].(string); got != c.account {
			t.Errorf("%s: the file names the account %q, want %q", c.target, got, c.account)
		}
	}
	_, _, body := e.do(dev, "GET", "/targets", nil)
	got := map[string]string{}
	for _, it := range items(body) {
		got[it["name"].(string)] = fmt.Sprint(it["accounts"])
	}
	for name, want := range map[string]string{"vm": "[ops reader]", "orders": "[ro rw]", "desk": "[]", "page": "[]", "open": "[]"} {
		if got[name] != want {
			t.Errorf("the row of %s offers %s, want %s", name, got[name], want)
		}
	}
}
