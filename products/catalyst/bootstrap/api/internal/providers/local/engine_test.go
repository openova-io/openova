package local

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

const (
	testFQDN = "t1.omani.works"
	testID   = "0123456789abcdef"
	// testPrefix is namePrefix(testFQDN, testID); otherPrefix that of another deployment.
	testPrefix  = "catalyst-t1-omani-works-01234567"
	otherPrefix = "catalyst-t1-omani-works-89abcdef"
)

// fakeContainer is a container of fakeEngine.
type fakeContainer struct {
	id, name, state, network, ip string
}

// fakeEngine answers the part of the container engine's API the adapter
// uses. The name filter matches anywhere in a name, as the engine's does.
type fakeEngine struct {
	mu         sync.Mutex
	ping       string // the body of /_ping
	containers []fakeContainer
	networks   []string
	volumes    []string
	fail       map[string]int // "METHOD /path" -> the status to answer instead
	deletes    []string       // "METHOD /path" of every delete, in order
	queries    []string       // the raw query of every listing
	open       atomic.Int64   // the connections the server holds open
}

// connState counts the connections the server holds open: new ones up,
// closed or hijacked ones down.
func (f *fakeEngine) connState(_ net.Conn, s http.ConnState) {
	switch s {
	case http.StateNew:
		f.open.Add(1)
	case http.StateClosed, http.StateHijacked:
		f.open.Add(-1)
	}
}

func (f *fakeEngine) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := r.Method + " " + r.URL.Path
	if code, ok := f.fail[key]; ok {
		http.Error(w, "refused by the test", code)
		return
	}
	filter := ""
	if raw := r.URL.Query().Get("filters"); raw != "" {
		var m map[string][]string
		if err := json.Unmarshal([]byte(raw), &m); err != nil || len(m["name"]) != 1 {
			http.Error(w, "bad filters "+raw, http.StatusBadRequest)
			return
		}
		filter = m["name"][0]
	}
	switch {
	case key == "GET /_ping":
		_, _ = w.Write([]byte(f.ping))
	case key == "GET /containers/json":
		f.queries = append(f.queries, r.URL.RawQuery)
		out := []map[string]any{}
		for _, c := range f.containers {
			if strings.Contains(c.name, filter) {
				out = append(out, map[string]any{"Id": c.id, "Names": []string{"/" + c.name}, "State": c.state,
					"NetworkSettings": map[string]any{"Networks": map[string]any{c.network: map[string]string{"IPAddress": c.ip}}}})
			}
		}
		_ = json.NewEncoder(w).Encode(out)
	case key == "GET /networks":
		f.queries = append(f.queries, r.URL.RawQuery)
		out := []map[string]string{}
		for _, n := range f.networks {
			if strings.Contains(n, filter) {
				out = append(out, map[string]string{"Id": "id-" + n, "Name": n})
			}
		}
		_ = json.NewEncoder(w).Encode(out)
	case key == "GET /volumes":
		f.queries = append(f.queries, r.URL.RawQuery)
		out := []map[string]string{}
		for _, v := range f.volumes {
			if strings.Contains(v, filter) {
				out = append(out, map[string]string{"Name": v})
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"Volumes": out})
	case r.Method == http.MethodDelete:
		f.deletes = append(f.deletes, key+"?"+r.URL.RawQuery)
		id := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		found := false
		switch {
		case strings.HasPrefix(r.URL.Path, "/containers/"):
			f.containers, found = without(f.containers, func(c fakeContainer) bool { return c.id == id })
		case strings.HasPrefix(r.URL.Path, "/networks/"):
			f.networks, found = without(f.networks, func(n string) bool { return "id-"+n == id })
		case strings.HasPrefix(r.URL.Path, "/volumes/"):
			f.volumes, found = without(f.volumes, func(v string) bool { return v == id })
		}
		if !found {
			http.Error(w, "no such object", http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		http.Error(w, "not served by the test: "+key, http.StatusNotImplemented)
	}
}

func without[T any](list []T, drop func(T) bool) ([]T, bool) {
	var out []T
	found := false
	for _, x := range list {
		if drop(x) {
			found = true
			continue
		}
		out = append(out, x)
	}
	return out, found
}

// serve starts f on a Unix socket and returns its address, unix://<path>.
func serve(t *testing.T, f *fakeEngine) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "le")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	path := filepath.Join(dir, "e.sock")
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: f, ConnState: f.connState} //nolint:gosec // a test server on a Unix socket of the test
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(func() { _ = srv.Close() })
	return "unix://" + path
}

// deployment returns the objects the module makes for testPrefix: two
// regions, the first with a worker, the second without.
func deployment() *fakeEngine {
	return &fakeEngine{
		ping: "OK",
		containers: []fakeContainer{
			{"c3", testPrefix + "-region-b-cp1", "created", testPrefix, "172.30.2.10"},
			{"c1", testPrefix + "-region-a-cp1", "running", testPrefix, "172.30.1.10"},
			{"c2", testPrefix + "-region-a-w1", "exited", testPrefix, "172.30.1.20"},
			{"o1", otherPrefix + "-region-a-cp1", "running", otherPrefix, "172.31.1.10"},
			{"o2", "x-" + testPrefix + "-region-a-cp1", "running", "bridge", "172.17.0.2"},
		},
		networks: []string{testPrefix, otherPrefix, testPrefix + "-extra"},
		volumes: []string{testPrefix + "-region-a-cp1-rancher", testPrefix + "-region-a-cp1-kubelet", otherPrefix + "-region-a-cp1-rancher",
			"x-" + testPrefix + "-region-a-cp1-rancher"},
	}
}

func creds(addr string) providers.ProviderCreds {
	return providers.ProviderCreds{Raw: map[string]string{credRunnerSocket: addr}}
}

func TestValidateCreds(t *testing.T) {
	ok := serve(t, &fakeEngine{ping: "OK"})
	wrong := serve(t, &fakeEngine{ping: "nope"})
	broken := serve(t, &fakeEngine{ping: "OK", fail: map[string]int{"GET /_ping": http.StatusInternalServerError}})
	tcp := httptest.NewServer(&fakeEngine{ping: "OK"})
	defer tcp.Close()

	cases := []struct {
		addr string
		ok   bool
	}{
		{ok, true},
		{"tcp://" + strings.TrimPrefix(tcp.URL, "http://"), true},
		{wrong, false},
		{broken, false},
		{"unix://" + filepath.Join(t.TempDir(), "absent.sock"), false},
		{"ssh://user@host", false},
		{"unix://", false},
		{"tcp://", false},
	}
	for _, tc := range cases {
		err := New().ValidateCreds(context.Background(), creds(tc.addr))
		if (err == nil) != tc.ok {
			t.Errorf("ValidateCreds(%q) = %v, want ok %t", tc.addr, err, tc.ok)
		}
	}

	// No credential: the module's default address is asked.
	var asked string
	p := New()
	p.engine = func(addr string) (*engine, error) { asked = addr; return newEngine(ok) }
	if err := p.ValidateCreds(context.Background(), providers.ProviderCreds{}); err != nil || asked != defaultRunnerSocket {
		t.Fatalf("ValidateCreds without a credential: %v, asked %q", err, asked)
	}

	// Each adapter call builds its own engine, over the transport newEngine
	// makes for a unix:// address; none may leave a connection open to the
	// machine driver once it has returned.
	t.Run("no connection stays open after a call", func(t *testing.T) {
		f := deployment()
		c := creds(serve(t, f))
		p := New()
		p.destroy = (&fakeDestroy{}).run
		calls := []struct {
			name string
			run  func() error
		}{
			{"ValidateCreds", func() error { return p.ValidateCreds(context.Background(), c) }},
			{"ListServers", func() error {
				_, err := p.ListServers(context.Background(), testID, testFQDN, c)
				return err
			}},
			{"HasLiveInfrastructure", func() error {
				_, err := p.HasLiveInfrastructure(context.Background(), testID, testFQDN, c)
				return err
			}},
			{"Wipe", func() error {
				_, err := p.Wipe(context.Background(), providers.WipeSpec{DeploymentID: testID, SovereignFQDN: testFQDN, Creds: c}, nil)
				return err
			}},
		}
		for _, call := range calls {
			for i := 1; i <= 3; i++ {
				if err := call.run(); err != nil {
					t.Fatalf("%s, call %d: %v", call.name, i, err)
				}
				// The server sees the close a moment after the answer: wait for it, one second at most.
				for deadline := time.Now().Add(time.Second); f.open.Load() != 0 && time.Now().Before(deadline); {
					time.Sleep(5 * time.Millisecond)
				}
				if n := f.open.Load(); n != 0 {
					t.Errorf("%s, call %d: %d connection(s) still open", call.name, i, n)
				}
			}
		}
	})
}

func TestListServers(t *testing.T) {
	f := deployment()
	addr := serve(t, f)
	got, err := New().ListServers(context.Background(), testID, testFQDN, creds(addr))
	if err != nil {
		t.Fatal(err)
	}
	want := []providers.ServerInfo{
		{ID: "c1", Name: testPrefix + "-region-a-cp1", Region: "region-a", PrivateIP: "172.30.1.10", Status: "running", Labels: map[string]string{"role": roleControlPlane}},
		{ID: "c2", Name: testPrefix + "-region-a-w1", Region: "region-a", PrivateIP: "172.30.1.20", Status: "stopped", Labels: map[string]string{"role": roleWorker}},
		{ID: "c3", Name: testPrefix + "-region-b-cp1", Region: "region-b", PrivateIP: "172.30.2.10", Status: "creating", Labels: map[string]string{"role": roleControlPlane}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ListServers\n got %+v\nwant %+v", got, want)
	}
	if len(f.queries) != 1 || !strings.Contains(f.queries[0], "all=true") {
		t.Fatalf("the listing %q does not ask for stopped machines too", f.queries)
	}

	// An error of the machine driver is an error, never an empty list.
	f.fail = map[string]int{"GET /containers/json": http.StatusInternalServerError}
	if got, err := New().ListServers(context.Background(), testID, testFQDN, creds(addr)); err == nil || got != nil {
		t.Fatalf("a failing machine driver: %v, %v", got, err)
	}
	// No FQDN or no deployment id: refused before the machine driver is asked.
	for _, in := range [][2]string{{"", testFQDN}, {testID, ""}} {
		if _, err := New().ListServers(context.Background(), in[0], in[1], creds(addr)); err == nil {
			t.Errorf("ListServers(%q, %q) is not refused", in[0], in[1])
		}
	}
}

func TestHasLiveInfrastructure(t *testing.T) {
	full := deployment()
	only := func(f func(e *fakeEngine)) *fakeEngine {
		e := &fakeEngine{ping: "OK", networks: []string{otherPrefix}, volumes: []string{otherPrefix + "-region-a-cp1-rancher"}}
		f(e)
		return e
	}
	cases := []struct {
		name  string
		f     *fakeEngine
		alive bool
		err   bool
	}{
		{"every kind", full, true, false},
		{"another deployment's objects only", only(func(*fakeEngine) {}), false, false},
		{"a machine", only(func(e *fakeEngine) {
			e.containers = []fakeContainer{{"c", testPrefix + "-local-1-cp1", "exited", "", ""}}
		}), true, false},
		{"the network", only(func(e *fakeEngine) { e.networks = append(e.networks, testPrefix) }), true, false},
		{"a volume", only(func(e *fakeEngine) { e.volumes = append(e.volumes, testPrefix+"-local-1-w1-kubelet") }), true, false},
		{"a network that only starts with the prefix", only(func(e *fakeEngine) { e.networks = append(e.networks, testPrefix+"-x") }), false, false},
		{"a failing machine listing", only(func(e *fakeEngine) { e.fail = map[string]int{"GET /containers/json": http.StatusInternalServerError} }), true, true},
		{"a failing volume listing", only(func(e *fakeEngine) { e.fail = map[string]int{"GET /volumes": http.StatusInternalServerError} }), true, true},
		{"a failing network listing", only(func(e *fakeEngine) { e.fail = map[string]int{"GET /networks": http.StatusBadGateway} }), true, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			alive, err := New().HasLiveInfrastructure(context.Background(), testID, testFQDN, creds(serve(t, tc.f)))
			if alive != tc.alive || (err != nil) != tc.err {
				t.Fatalf("HasLiveInfrastructure = %t, %v; want %t, error %t", alive, err, tc.alive, tc.err)
			}
		})
	}
	if alive, err := New().HasLiveInfrastructure(context.Background(), "", testFQDN, creds(serve(t, full))); !alive || err == nil {
		t.Fatalf("no deployment id: %t, %v; want true and an error", alive, err)
	}
}

// fakeDestroy records the request of the destroy step and answers err.
type fakeDestroy struct {
	called int
	req    provisioner.Request
	err    error
}

func (d *fakeDestroy) run(_ context.Context, req provisioner.Request, events chan<- provisioner.Event) error {
	d.called++
	d.req = req
	events <- provisioner.Event{Message: "destroying"}
	return d.err
}

// TestWipe: one row for every combination of the destroy step (it succeeds
// or fails) and the machine driver (every object removed, one removal
// refused, one removal answered 404 while the object stays, a listing that
// fails, an address that cannot be used). The destroy always runs, the sweep
// runs whatever the destroy did, and the verification decides
// VerifiedZeroOrphans.
func TestWipe(t *testing.T) {
	ours := map[string][]string{
		kindMachines: {testPrefix + "-region-a-cp1", testPrefix + "-region-a-w1", testPrefix + "-region-b-cp1"},
		kindNetworks: {testPrefix},
		kindVolumes:  {testPrefix + "-region-a-cp1-kubelet", testPrefix + "-region-a-cp1-rancher"},
	}
	butW1 := map[string][]string{kindMachines: {testPrefix + "-region-a-cp1", testPrefix + "-region-b-cp1"}, kindNetworks: ours[kindNetworks], kindVolumes: ours[kindVolumes]}
	refused := map[string]int{"DELETE /containers/c2": http.StatusConflict}
	gone := map[string]int{"DELETE /volumes/" + testPrefix + "-region-a-cp1-rancher": http.StatusNotFound}
	listing := map[string]int{"GET /networks": http.StatusInternalServerError}
	machineListing := map[string]int{"GET /containers/json": http.StatusInternalServerError}
	const failed = "tofu destroy: variables invalid"
	stillOne := "1 object(s) of " + testPrefix + " are still"
	cases := []struct {
		name       string
		destroyErr error
		fail       map[string]int
		unusable   bool // the credential names an address of a scheme the adapter cannot use
		purged     map[string][]string
		residual   map[string][]string
		verified   bool
		errs       []string // a part of each error, in order
		noDelete   bool     // no DELETE reaches the machine driver
	}{
		{name: "destroyed, every object removed", purged: ours, verified: true},
		{name: "destroy failed, every object removed", destroyErr: errors.New("variables invalid"), purged: ours, verified: true, errs: []string{failed}},
		{name: "destroyed, a removal refused", fail: refused, purged: butW1, residual: map[string][]string{kindMachines: {testPrefix + "-region-a-w1"}},
			errs: []string{"remove machine " + testPrefix + "-region-a-w1", stillOne}},
		{name: "destroy failed, a removal refused", destroyErr: errors.New("variables invalid"), fail: refused, purged: butW1,
			residual: map[string][]string{kindMachines: {testPrefix + "-region-a-w1"}}, errs: []string{failed, "remove machine " + testPrefix + "-region-a-w1", stillOne}},
		{name: "destroyed, a removal answered 404", fail: gone, purged: ours, residual: map[string][]string{kindVolumes: {testPrefix + "-region-a-cp1-rancher"}},
			errs: []string{stillOne}},
		{name: "destroy failed, a removal answered 404", destroyErr: errors.New("variables invalid"), fail: gone, purged: ours,
			residual: map[string][]string{kindVolumes: {testPrefix + "-region-a-cp1-rancher"}}, errs: []string{failed, stillOne}},
		{name: "destroyed, a listing fails", fail: listing, purged: map[string][]string{},
			errs: []string{"list the objects of " + testPrefix, "verify the wipe of " + testPrefix}},
		{name: "destroy failed, a listing fails", destroyErr: errors.New("variables invalid"), fail: listing, purged: map[string][]string{},
			errs: []string{failed, "list the objects of " + testPrefix, "verify the wipe of " + testPrefix}},
		{name: "destroyed, the machine listing fails", fail: machineListing, purged: map[string][]string{}, noDelete: true,
			errs: []string{"list the objects of " + testPrefix + ": GET /containers/json: status 500", "verify the wipe of " + testPrefix + ": GET /containers/json: status 500"}},
		{name: "destroyed, an address that cannot be used", unusable: true, purged: map[string][]string{}, errs: []string{"sweep and verification not run"}},
		{name: "destroy failed, an address that cannot be used", destroyErr: errors.New("variables invalid"), unusable: true, purged: map[string][]string{},
			errs: []string{failed, "sweep and verification not run"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := deployment()
			f.fail = tc.fail
			addr := serve(t, f)
			if tc.unusable {
				addr = "ssh://user@host"
			}
			d := &fakeDestroy{err: tc.destroyErr}
			p := New()
			p.destroy = d.run
			var progress []string
			res, err := p.Wipe(context.Background(), providers.WipeSpec{DeploymentID: testID, SovereignFQDN: testFQDN, Creds: creds(addr)},
				func(m string) { progress = append(progress, m) })
			if err != nil {
				t.Fatal(err)
			}
			if d.called != 1 || !reflect.DeepEqual(d.req, provisioner.Request{Provider: Name, DeploymentID: testID, SovereignFQDN: testFQDN, Recorded: &providers.RecordedPlace{},
				Credentials: map[string]string{credRunnerSocket: addr}}) {
				t.Fatalf("destroy called %d times with %+v", d.called, d.req)
			}
			if res.TofuDestroyed != (tc.destroyErr == nil) {
				t.Errorf("TofuDestroyed = %t", res.TofuDestroyed)
			}
			if !reflect.DeepEqual(res.ProviderPurge, tc.purged) {
				t.Errorf("ProviderPurge\n got %v\nwant %v", res.ProviderPurge, tc.purged)
			}
			if !reflect.DeepEqual(res.ResidualOrphans, tc.residual) {
				t.Errorf("ResidualOrphans = %v, want %v", res.ResidualOrphans, tc.residual)
			}
			if res.VerifiedZeroOrphans != tc.verified {
				t.Errorf("VerifiedZeroOrphans = %t", res.VerifiedZeroOrphans)
			}
			// What still stands and a listing that failed are both an account not found empty.
			if res.NotEmpty == tc.verified {
				t.Errorf("NotEmpty = %t", res.NotEmpty)
			}
			if read := tc.verified || tc.residual != nil; (len(res.KindsRead) == 3) != read || (len(res.KindsRead) == 0) == read || !contains(res.KindsNotRead, "images") {
				t.Errorf("read %v, not read %v", res.KindsRead, res.KindsNotRead)
			}
			if tc.noDelete && len(f.deletes) != 0 {
				t.Errorf("deletes after the failed listing: %q", f.deletes)
			}
			if len(res.Errors) != len(tc.errs) {
				t.Fatalf("Errors = %q, want %d", res.Errors, len(tc.errs))
			}
			for i, e := range tc.errs {
				if !strings.Contains(res.Errors[i], e) {
					t.Errorf("Errors[%d] = %q, want it to hold %q", i, res.Errors[i], e)
				}
			}
			if len(progress) == 0 || progress[0] != "tofu: destroying" {
				t.Errorf("progress = %q", progress)
			}
			if res.DeploymentID != testID || res.SovereignFQDN != testFQDN || res.WipedAt.IsZero() {
				t.Errorf("result identity %q %q %v", res.DeploymentID, res.SovereignFQDN, res.WipedAt)
			}
			// Another deployment's objects stay.
			var left []string
			for _, c := range f.containers {
				left = append(left, c.name)
			}
			left = append(append(left, f.networks...), f.volumes...)
			for _, o := range []string{otherPrefix + "-region-a-cp1", "x-" + testPrefix + "-region-a-cp1", otherPrefix, testPrefix + "-extra",
				otherPrefix + "-region-a-cp1-rancher", "x-" + testPrefix + "-region-a-cp1-rancher"} {
				if !contains(left, o) {
					t.Errorf("%s of another deployment was removed", o)
				}
			}
		})
	}
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// TestWipeOrder: machines go first, then the network, then the volumes, each
// removed with its own options.
func TestWipeOrder(t *testing.T) {
	f := deployment()
	p := New()
	p.destroy = (&fakeDestroy{}).run
	if _, err := p.Wipe(context.Background(), providers.WipeSpec{DeploymentID: testID, SovereignFQDN: testFQDN, Creds: creds(serve(t, f))}, nil); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"DELETE /containers/c1?force=true&v=true", "DELETE /containers/c2?force=true&v=true", "DELETE /containers/c3?force=true&v=true",
		"DELETE /networks/id-" + testPrefix + "?",
		"DELETE /volumes/" + testPrefix + "-region-a-cp1-kubelet?force=true", "DELETE /volumes/" + testPrefix + "-region-a-cp1-rancher?force=true",
	}
	if !reflect.DeepEqual(f.deletes, want) {
		t.Fatalf("deletes\n got %q\nwant %q", f.deletes, want)
	}
}

// TestWipeRefusals: without an FQDN or a deployment id nothing runs, not
// even the destroy.
func TestWipeRefusals(t *testing.T) {
	for _, spec := range []providers.WipeSpec{{SovereignFQDN: testFQDN}, {DeploymentID: testID}} {
		d := &fakeDestroy{}
		p := New()
		p.destroy = d.run
		if res, err := p.Wipe(context.Background(), spec, nil); err == nil || res != nil || d.called != 0 {
			t.Errorf("Wipe(%+v) = %v, %v; destroy called %d times", spec, res, err, d.called)
		}
	}
}

// TestLeftoversSorted: each kind is sorted by name, whatever order the
// machine driver answers in.
func TestLeftoversSorted(t *testing.T) {
	f := deployment()
	f.volumes = []string{testPrefix + "-b", testPrefix + "-a", testPrefix + "-c"}
	e, err := newEngine(serve(t, f))
	if err != nil {
		t.Fatal(err)
	}
	l, err := e.leftovers(context.Background(), testPrefix)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, o := range l[kindVolumes] {
		names = append(names, o.name)
	}
	if !sort.StringsAreSorted(names) || len(names) != 3 {
		t.Fatalf("volumes %v", names)
	}
	if l.count() != 3+3+1 {
		t.Fatalf("count %d", l.count())
	}
	if got := fmt.Sprint(l.kinds()); got != "[machines networks volumes]" {
		t.Fatalf("kinds %s", got)
	}
}
