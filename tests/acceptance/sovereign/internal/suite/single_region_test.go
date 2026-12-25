package suite

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/api"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/wordpress"
)

const (
	oneRegionApp       = "accept-one"
	oneRegionNamespace = "pack-example"
)

// The answers name the kubeconfig of region a and never "*": a step that reads
// a second region finds no answer and fails.
func init() {
	fakeAnswers["single-region-j2"] = map[string]string{
		"a " + hrResource: kubeList(obj{"metadata": kubeMeta(oneRegionNamespace, oneRegionApp),
			"spec": obj{"targetNamespace": oneRegionNamespace}}),
		"a pods " + oneRegionNamespace: kubeList(obj{"metadata": kubeMeta(oneRegionNamespace, oneRegionApp+"-0"),
			"status": obj{"phase": "Running", "containerStatuses": []obj{{"name": "wordpress", "ready": true}}}}),
		"a exec " + oneRegionApp + "-0": "APPPW:pass\n",
	}
}

// TestSingleRegionRefusals: a run that contradicts the capability stops before
// anything runs, and so does a run without the capability that has one
// kubeconfig. The mode is declared, never guessed.
func TestSingleRegionRefusals(t *testing.T) {
	cases := []struct {
		name   string
		change func(c *Config)
		want   string
	}{
		{"a second kubeconfig", func(c *Config) { c.KubeconfigB = "b" }, "--kubeconfig-b is given with the capability single-region"},
		{"a second region", func(c *Config) { c.RegionB = "region-b" }, "--region-b region-b is given with the capability single-region"},
		{"the capability multi-region", func(c *Config) { c.Capabilities = "single-region,multi-region" }, "the capabilities single-region and multi-region are both declared"},
		{"journey J3", func(c *Config) { c.Journeys = "J1,J3,J5" }, "journey J3 is requested with the capability single-region"},
		{"journey J4", func(c *Config) { c.Journeys = "j4" }, "journey J4 is requested with the capability single-region"},
		{"no kubeconfig", func(c *Config) { c.KubeconfigA = "" }, "--kubeconfig-a is required (region assertions are made on the cluster)"},
		{"one kubeconfig without the capability", func(c *Config) { c.Capabilities = "" }, "--kubeconfig-a and --kubeconfig-b are required (region assertions are made per cluster)"},
		{"one kubeconfig with another capability", func(c *Config) { c.Capabilities = "previous-wipe" }, "--kubeconfig-a and --kubeconfig-b are required (region assertions are made per cluster)"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cfg := Config{Env: "pack", Console: "http://127.0.0.1:0", Session: "x", KubeconfigA: "a",
				RunIn: string(RunInLocal), Capabilities: "single-region"}
			c.change(&cfg)
			run, err := Execute(context.Background(), cfg, io.Discard)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("the error is %v; want one with %q", err, c.want)
			}
			if run != nil {
				t.Errorf("a refused run left a record: %+v", run)
			}
		})
	}
	for caps, want := range map[string]string{
		"":                             "J1,J2,J3,J4,J5",
		"multi-region":                 "J1,J2,J3,J4,J5",
		"single-region":                "J1,J2,J5",
		"previous-wipe, single-region": "J1,J2,J5",
	} {
		if got := DefaultJourneys(caps); got != want {
			t.Errorf("the default journeys with the capabilities %q are %s; want %s", caps, got, want)
		}
	}
}

// oneRegionConsole is a console whose topology lists the given regions. The
// sample Blueprint declares the topology singleton only.
func oneRegionConsole(t *testing.T, regions ...string) string {
	t.Helper()
	listed := []obj{}
	for _, id := range regions {
		listed = append(listed, obj{"name": id})
	}
	answers := map[string]any{
		"/api/v1/whoami":                                  obj{"tier": "owner", "deploymentId": "dep", "sovereignFQDN": "pack.example", "mode": "sovereign"},
		"/api/v1/sovereigns/dep/regions":                  regions,
		"/api/v1/deployments/dep/infrastructure/topology": obj{"topology": obj{"regions": listed}},
		"/api/v1/organizations":                           obj{"items": []obj{{"subdomain": "own", "kind": "internal", "state": "active"}}},
		"/api/v1/sovereigns/dep/environments":             obj{"items": []obj{{"name": "own-cp", "organizationRef": "own", "placement": "single-region", "regions": []obj{{}}}}},
		"/api/v1/catalog/sample-app":                      obj{"name": "bp-sample-app", "version": "1.0.0"},
		"/api/v1/catalog/sample-app/versions/1.0.0":       obj{"raw": obj{"spec": obj{"topology": obj{"supported": []string{"singleton"}}}}},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		answer, ok := answers[strings.TrimPrefix(r.URL.Path, "/sovereign")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(answer)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// TestSingleRegionDiscover: the discovery takes exactly one region from the
// console, asks for the topology singleton and leaves the mesh step out.
func TestSingleRegionDiscover(t *testing.T) {
	t.Setenv(fakeKubectlEnv, "discover")
	discover := func(t *testing.T, regions ...string) (*runner, bool) {
		r := &runner{cfg: Config{Blueprint: "bp-sample-app"}, out: io.Discard, api: api.New(oneRegionConsole(t, regions...), "session"),
			run: &Run{Mode: "run", Subject: Evidence{}}, A: fakeRegions(t)[0], single: true}
		r.A.ID = ""
		return r, r.discover(context.Background())
	}

	r, ok := discover(t, "region-a")
	want := "D0 D0.1 PASS, D0 D0.2 PASS, D0 D0.3 PASS, D0 D0.4 PASS, D0 D0.5 PASS, D0 D0.6 PASS"
	if got := stepLine(r.run); !ok || got != want {
		t.Errorf("one region: the discovery is %t with %s, failing with %q; want true with %s", ok, got, failedSteps(r), want)
	}
	if got := r.regionIDs(); !reflect.DeepEqual(got, []string{"region-a"}) || r.B.ID != "" {
		t.Errorf("the run has the regions %v and B is %q; want region-a alone", got, r.B.ID)
	}

	r, ok = discover(t, "region-a", "region-b")
	want = "D0 D0.1 PASS, D0 D0.2 FAIL"
	if got := stepLine(r.run); ok || got != want {
		t.Errorf("two regions: the discovery is %t with %s; want false with %s", ok, got, want)
	}
	wantErr := "console topology lists 2 region(s) [region-a region-b] — the capability single-region needs exactly 1"
	if failed := failedSteps(r); len(failed) != 1 || !strings.Contains(failed[0], wantErr) {
		t.Errorf("two regions fail with %q; want %q", failed, wantErr)
	}
}

func TestPickOneRegionEnvironment(t *testing.T) {
	one := EnvInfo{Name: "own-one", Org: "own", Placement: "single-region", Regions: 1}
	two := EnvInfo{Name: "own-two", Org: "own", Placement: "multi-region", Regions: 2}
	other := EnvInfo{Name: "other-one", Org: "other", Placement: "single-region", Regions: 1}
	second := EnvInfo{Name: "own-more", Org: "own", Placement: "single-region", Regions: 1}
	for _, c := range []struct {
		name     string
		envs     []EnvInfo
		explicit string
		want     string
		err      string
	}{
		{name: "the only one", envs: []EnvInfo{two, other, one}, want: "own-one"},
		{name: "named among several", envs: []EnvInfo{one, second}, explicit: "own-more", want: "own-more"},
		{name: "several and none named", envs: []EnvInfo{one, second}, err: "2 one-region Environments in Organization own"},
		{name: "none", envs: []EnvInfo{two, other}, err: "0 one-region Environments in Organization own"},
		{name: "the named one has two regions", envs: []EnvInfo{one, two}, explicit: "own-two", err: "environment own-two is not a one-region Environment"},
	} {
		got, err := pickOneRegionEnvironment(c.envs, "own", c.explicit)
		if c.err == "" && (err != nil || got.Name != c.want) {
			t.Errorf("%s: got %q, %v; want %q", c.name, got.Name, err, c.want)
		}
		if c.err != "" && (err == nil || !strings.Contains(err.Error(), c.err)) {
			t.Errorf("%s: the error is %v; want one with %q", c.name, err, c.err)
		}
	}
}

// oneRegionSite is a WordPress that keeps one post and one media file.
func oneRegionSite(t *testing.T) *httptest.Server {
	t.Helper()
	var mu sync.Mutex
	var post string
	var media []byte
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		route := r.URL.Query().Get("rest_route")
		switch {
		case r.Method == http.MethodGet && route == "/wp/v2/users/me":
			_, _ = io.WriteString(w, "{}")
		case r.Method == http.MethodPost && route == "/wp/v2/posts":
			var in struct{ Content string }
			if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			post = in.Content
			w.WriteHeader(http.StatusCreated)
			_, _ = fmt.Fprintf(w, `{"id":7,"link":"%s/?p=7"}`, srv.URL)
		case r.Method == http.MethodPost && route == "/wp/v2/media":
			media, _ = io.ReadAll(r.Body)
			w.WriteHeader(http.StatusCreated)
			_, _ = fmt.Fprintf(w, `{"id":8,"source_url":"%s/media.png"}`, srv.URL)
		case r.Method == http.MethodGet && r.URL.Query().Get("p") == "7":
			w.Header().Set("Content-Type", "text/html")
			_, _ = io.WriteString(w, post)
		case r.Method == http.MethodGet && r.URL.Path == "/media.png":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(media)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestSingleRegionJourneys: J1 asks for one region and one Primary, J2 ends
// without a replica and records no step for it, and J5 looks in one region.
func TestSingleRegionJourneys(t *testing.T) {
	t.Run("J1 asks for the topology singleton on one region", func(t *testing.T) {
		r := &runner{cfg: Config{Blueprint: "bp-sample-app"}, A: fakeRegions(t)[0], single: true}
		body := r.createBody(oneRegionApp, "own", "own-cp", r.regionIDs())
		want := map[string]any{"blueprint": "bp-sample-app", "org": "own", "environment": "own-cp", "name": oneRegionApp,
			"topology": "singleton", "placement": map[string]any{"regions": []string{"region-a"}}}
		if !reflect.DeepEqual(body, want) {
			t.Errorf("the create body is %v; want %v", body, want)
		}
	})

	t.Run("J1 wants one target and it is the Primary", func(t *testing.T) {
		if err := expectOnePrimary([]Target{{Region: "region-a", Role: "Primary"}}, "region-a"); err != nil {
			t.Errorf("one Primary in region-a: %v", err)
		}
		for name, ts := range map[string][]Target{
			"no target":      nil,
			"another region": {{Region: "region-b", Role: "Primary"}},
			"a Standby":      {{Region: "region-a", Role: "Standby"}},
			"a second one":   {{Region: "region-a", Role: "Primary"}, {Region: "region-b", Role: "Standby"}},
		} {
			if err := expectOnePrimary(ts, "region-a"); err == nil || !strings.Contains(err.Error(), "want exactly one, region-a=Primary") {
				t.Errorf("%s: the error is %v; want a refusal that names region-a=Primary", name, err)
			}
		}
	})

	t.Run("J2 ends at the anonymous read", func(t *testing.T) {
		t.Setenv(fakeKubectlEnv, "single-region-j2")
		site := oneRegionSite(t)
		r := &runner{out: io.Discard, cfg: Config{CommitBudget: time.Minute}, run: &Run{Mode: "run", RunID: "r1"},
			dep: "dep-1", A: fakeRegions(t)[0], single: true,
			app: app{Name: oneRegionApp, Namespace: oneRegionNamespace, FQDN: "one.pack.example",
				Site: &wordpress.Site{Base: site.URL, HTTP: site.Client()}}}
		ok := r.j2(context.Background())
		want := "J2 J2.1 PASS, J2 J2.2 PASS, J2 J2.3 PASS, J2 J2.4 PASS"
		if got := stepLine(r.run); !ok || got != want {
			t.Errorf("J2 is %t with %s, failing with %q; want true with %s", ok, got, failedSteps(r), want)
		}
	})

	t.Run("J5 looks in the one region", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodDelete {
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		t.Cleanup(srv.Close)
		j5 := func(t *testing.T, scenario string) *runner {
			t.Setenv(fakeKubectlEnv, scenario)
			r := &runner{out: io.Discard, cfg: Config{DeleteTimeout: 200 * time.Millisecond}, api: api.New(srv.URL, "session"),
				run: &Run{Mode: "run"}, dep: "dep-1", A: fakeRegions(t)[0], single: true,
				app: app{Name: j5App, Namespace: j5Namespace, Created: true}}
			r.j5(context.Background())
			return r
		}
		if r := j5(t, "j5-clean"); stepLine(r.run) != "J5 J5.1 PASS, J5 J5.2 PASS" {
			t.Errorf("nothing left: J5 is %s, failing with %q", stepLine(r.run), failedSteps(r))
		}
		failed := failedSteps(j5(t, "j5-seed-secrets-left"))
		secret := "secrets/" + j5Namespace + "/" + j5App
		want := "last observed: map[region-a:[" + secret + "-bp-wordpress-tenant-media-s3 " + secret + "-db-replication-ca-seed]]"
		if len(failed) != 1 || !strings.Contains(failed[0], want) {
			t.Errorf("seeds left: J5 fails with %q; want one failure with %q", failed, want)
		}
	})
}
