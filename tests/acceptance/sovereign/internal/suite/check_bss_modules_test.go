package suite

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// modWorld is an engine with the module setting: stored is the stored list
// (nil: never written), on the modules on by default when it is nil.
type modWorld struct {
	mu        sync.Mutex
	stored    []string
	written   bool
	on        []string // the computed default
	scopes    string
	noList    bool   // /api/v1/me carries no list modules
	ignore    bool   // the guard does not follow the setting: capacity stays refused
	noGuard   bool   // there is no guard: capacity answers 200 while off
	refusal   string // the body of the refusal when it is not the engine's
	failWrite int    // PUTs that store the list and answer 502
	puts      []string
}

func (w *modWorld) enabled() []string {
	if !w.written {
		return w.on
	}
	return w.stored
}

func (w *modWorld) engine(rw http.ResponseWriter, r *http.Request) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if r.Header.Get("X-Forwarded-Email") != "owner@sov.test" {
		rw.WriteHeader(http.StatusUnauthorized)
		return
	}
	switch r.Method + " " + r.URL.Path {
	case "GET /api/v1/me":
		mods, _ := json.Marshal(append([]string{}, w.enabled()...)) // the engine answers a list, never null
		if w.noList {
			_, _ = fmt.Fprintf(rw, `{"email":"owner@sov.test","scopes":[%s]}`, w.scopes)
			return
		}
		_, _ = fmt.Fprintf(rw, `{"email":"owner@sov.test","scopes":[%s],"modules":%s}`, w.scopes, mods)
	case "GET /api/v1/billing-settings":
		stored := []byte("null")
		if w.written {
			stored, _ = json.Marshal(w.stored)
		}
		_, _ = fmt.Fprintf(rw, `{"discount_rule":"most-specific","modules":%s}`, stored)
	case "PUT /api/v1/billing-settings":
		var in struct {
			Rule    string          `json:"discount_rule"`
			Modules json.RawMessage `json:"modules"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		if in.Rule != "most-specific" {
			rw.WriteHeader(http.StatusBadRequest)
			return
		}
		w.puts = append(w.puts, string(in.Modules))
		w.written = string(in.Modules) != "null"
		w.stored = nil
		_ = json.Unmarshal(in.Modules, &w.stored)
		if w.failWrite--; w.failWrite >= 0 {
			rw.WriteHeader(http.StatusBadGateway)
			return
		}
		_, _ = io.WriteString(rw, "{}")
	case "GET /api/v1/capacity/regions":
		on := slices.Contains(w.enabled(), "capacity") && !w.ignore
		switch {
		case on || w.noGuard:
			_, _ = io.WriteString(rw, `{"regions":[]}`)
		case w.refusal != "":
			rw.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(rw, w.refusal)
		default:
			rw.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(rw, `{"error":"The Capacity module is off.","code":"module-disabled","module":"capacity"}`)
		}
	default:
		rw.WriteHeader(http.StatusNotFound)
	}
}

func (w *modWorld) run(t *testing.T) CheckResult {
	t.Helper()
	eng := httptest.NewServer(http.HandlerFunc(w.engine))
	t.Cleanup(eng.Close)
	kubectl := func(_ kube.Region, _ context.Context, _ io.Reader, args ...string) ([]byte, error) {
		if line := strings.Join(args, " "); strings.Contains(line, "get deploy chargeback") {
			return []byte("owner@sov.test,other@sov.test"), nil
		}
		return nil, fmt.Errorf("unexpected kubectl %v", args)
	}
	forward := func(_ context.Context, _ kube.Region, ns, svc string, port int) (string, func(), error) {
		if ns != "chargeback" || svc != "chargeback" || port != 8080 {
			return "", nil, fmt.Errorf("a forward to %s/%s:%d", ns, svc, port)
		}
		return strings.TrimPrefix(eng.URL, "http://"), func() {}, nil
	}
	c := modulesCheck{kubectl: kubectl, forward: forward, http: http.DefaultClient}
	r := &runner{out: io.Discard, run: &Run{Mode: "run"}}
	cc := &CheckContext{Regions: []kube.Region{{ID: "region-a"}}}
	r.runChecks(context.Background(), &Manifest{Checks: []ManifestCheck{entry(modulesID, StateExpectedFail)}}, []Check{c}, cc, true)
	return r.run.Checks[0]
}

func TestModulesCheck(t *testing.T) {
	for _, c := range []struct {
		name string
		w    *modWorld
		want string // "" is PASS
		puts []string
	}{
		{"the modules follow the setting", &modWorld{}, "", []string{`["capacity"]`, `[]`, `null`}},
		{"GET /api/v1/me carries no list modules", &modWorld{noList: true}, "carries no list modules", nil},
		{"a fresh Sovereign with a module on", &modWorld{on: []string{"partners"}}, "has the modules [partners] on; want none", nil},
		{"the address is no sovereign-admin", &modWorld{scopes: `"customer:c1"`}, "scopes [customer:c1]; want sovereign", nil},
		{"no guard: the route answers 200 while the module is off", &modWorld{noGuard: true}, "answered 200", nil},
		{"a plain 404", &modWorld{refusal: `{"error":"not found"}`}, "want 404 with code module-disabled", nil},
		{"a refusal without its code", &modWorld{refusal: `{"error":"The Capacity module is off.","module":"capacity"}`}, "want 404 with code module-disabled", nil},
		{"the refusal of another module", &modWorld{refusal: `{"error":"The Partners module is off.","code":"module-disabled","module":"partners"}`}, "want 404 with code module-disabled", nil},
		{"a refusal without its sentence", &modWorld{refusal: `{"error":"","code":"module-disabled","module":"capacity"}`}, "want 404 with code module-disabled", nil},
		{"the guard does not follow the setting", &modWorld{ignore: true}, "with capacity on answered 404", []string{`["capacity"]`, `null`}},
		{"the write stores the list and answers an error", &modWorld{failWrite: 1}, "answered 502", []string{`["capacity"]`, `null`}},
		{"a written setting is put back as written", &modWorld{written: true, stored: []string{}}, "", []string{`["capacity"]`, `[]`, `[]`}},
	} {
		if c.w.scopes == "" {
			c.w.scopes = `"sovereign"`
		}
		got := c.w.run(t)
		if (c.want == "") != (got.Status == Pass) || !strings.Contains(got.Reason, c.want) {
			t.Errorf("%s: %s %q; want a reason that holds %q (empty: PASS)", c.name, got.Status, got.Reason, c.want)
		}
		if !slices.Equal(c.w.puts, c.puts) {
			t.Errorf("%s: the writes were %v; want %v (the setting put back last)", c.name, c.w.puts, c.puts)
		}
	}
}
