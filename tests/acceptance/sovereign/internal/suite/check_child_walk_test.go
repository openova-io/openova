package suite

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/api"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

const (
	// childWalkTestVars is a variables file as the fleet holds it: values
	// unquoted.
	childWalkTestVars = "apiVersion: v1\ndata:\n  SOVEREIGN_FQDN: t1.omani.works\n  SOVEREIGN_MODE: sovereign\nkind: ConfigMap\n" +
		"metadata:\n  name: sovereign-variables\n"
	childWalkTestList = "apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nresources:\n- sovereign-variables.yaml\n" +
		"- source-catalog.yaml\n"
	childWalkTestProbe = "open=kubernetes.default.svc closed=github.com closed=ghcr.io closed=harbor.openova.io closed=openova.io " +
		"closed=console.openova.io closed=registry-1.docker.io closed=quay.io closed=registry.k8s.io"
)

// childWalkTestModeOf is how the fake's Flux reads the mode of a variables
// file, quoted or not; it is not the check's own reading.
var childWalkTestModeOf = regexp.MustCompile(`(?m)^[ \t]+SOVEREIGN_MODE:[ \t]*["']?([a-z]*)["']?[ \t]*$`)

// childWalkTestAt is the path of a file of the fleet folder of a region.
func childWalkTestAt(region, file string) string {
	return "clusters/t1.omani.works/regions/" + region + "/" + file
}

func childWalkTestSHA(s string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(s))) }

// childWalkWorld is a parent and a child: the clusters through kubectl, the
// APIs through two HTTP servers. The parent's fleet holds one folder per
// region; a commit reaches the region's cluster at once.
type childWalkWorld struct {
	t         *testing.T
	mu        sync.Mutex
	clock     time.Time
	regions   []string
	files     map[string]string
	seed      map[string]string // the fleet as it should be after the walk
	commits   []string
	versions  map[string][]string // the content each commit gave a file
	fail      func(path string) bool
	during    func() // runs while the child installs, with the lock held
	mode      map[string]string
	ccnp      map[string]bool
	replicas  map[string]string
	probe     string
	pool      int
	resized   []int
	status    string
	phase     string
	childFQDN string
	origin    string
	custodyOf string
	poolError string
	noMax     bool
	apiStays  bool
	poolStays bool
	join      string // how the node a grown pool adds joins the child: Ready, "NotReady" or "never"
	modeStays bool
	posted    string
	refuse    int
	alias     string
	putStatus int // the answer to the next resize only
	installed string
	installAt string
	pem       []byte
	children  []*childWalkChild
	list      string            // regionsJson, the parent's own list of its regions
	provider  map[string]string // the provider each region of the parent runs on
	inputs    map[string]string // the base inputs each region of the parent holds
}

type childWalkChild struct {
	id  string
	err error
	got *CheckContext
}

func (f *childWalkChild) ID() string { return f.id }

func (f *childWalkChild) Run(_ context.Context, cc *CheckContext, rec StepRecorder) error {
	f.got = cc
	if _, err := os.Stat(cc.Regions[0].Kubeconfig); err != nil {
		return err
	}
	rec.Step(f.id+".1", "a step", func(Evidence) error { return nil })
	return f.err
}

func childWalkOut(v any) ([]byte, error) { return json.Marshal(v) }

// apply is Flux: each region runs the mode its variables file sets and the
// policy only while its folder holds the file and the kustomization lists it.
func (w *childWalkWorld) apply() {
	for _, id := range w.regions {
		if !w.modeStays || w.mode[id] != "mothership" {
			w.mode[id] = ""
			if m := childWalkTestModeOf.FindStringSubmatch(w.files[childWalkTestAt(id, childWalkVarsAt)]); m != nil {
				w.mode[id] = m[1]
			}
		}
		_, held := w.files[childWalkTestAt(id, childWalkPolicyAt)]
		w.ccnp[id] = held && strings.Contains("\n"+w.files[childWalkTestAt(id, childWalkListAt)], "\n- "+childWalkEntry+"\n")
	}
}

// put and drop set a file of the fleet as it is before the walk.
func (w *childWalkWorld) put(path, content string) {
	w.files[path], w.seed[path] = content, content
	w.apply()
}

func (w *childWalkWorld) drop(path string) {
	delete(w.files, path)
	delete(w.seed, path)
	w.apply()
}

func (w *childWalkWorld) kubectl(r kube.Region, _ context.Context, stdin io.Reader, args ...string) ([]byte, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	a := strings.Join(args, " ")
	child := r.Kubeconfig != ""
	// Only the first region of the parent runs catalyst-api and holds the
	// cutover status: a second region answers that neither exists.
	n, runs := w.replicas[r.ID]
	api := !child && strings.Contains(a, "catalyst-api")
	switch {
	case api && !runs && !strings.Contains(a, "--ignore-not-found"):
		w.t.Errorf("kubectl %s in region %s, which runs no catalyst-api", a, r.ID)
		return nil, errors.New(`Error from server (NotFound): deployments.apps "catalyst-api" not found`)
	case api && strings.Contains(" "+a+" ", " exec ") && n == "0":
		w.t.Errorf("kubectl %s in region %s while its API has no Pod", a, r.ID)
		return nil, errors.New("error: cannot exec into a container in a completed pod")
	case strings.Contains(a, "get configmap sovereign-variables -n flux-system"):
		if child {
			return childWalkOut(obj{"data": obj{"ORIGIN_PARENT_FQDN": w.origin}})
		}
		return childWalkOut(obj{"data": obj{"SOVEREIGN_FQDN": "t1.omani.works", "SOVEREIGN_MODE": w.mode[r.ID], "PROVIDER": w.provider[r.ID]}})
	case !child && strings.Contains(a, "get configmap sovereign-fqdn -n catalyst-system"):
		if r.ID != w.regions[0] {
			w.t.Errorf("kubectl %s in region %s, want the first region", a, r.ID)
		}
		data := obj{"fqdn": "t1.omani.works"}
		if w.list != "" {
			data["regionsJson"] = w.list
		}
		return childWalkOut(obj{"data": data})
	case !child && strings.Contains(a, "get configmap sovereign-base-inputs -n "+cldG04NS):
		data := obj{}
		if in, ok := w.inputs[r.ID]; ok {
			data["inputs.auto.tfvars.json"] = in
		}
		return childWalkOut(obj{"data": data})
	case strings.HasPrefix(a, "get "+cldG04Kustom):
		path := "./clusters/t1.omani.works/regions/" + r.ID
		if child {
			path = "./clusters/" + w.childFQDN + "/regions/b"
		}
		return childWalkOut(obj{"spec": obj{"path": path}})
	case strings.Contains(a, "metadata.name="+cutoverStatusName):
		phase := zeroTouchHandoverIndependent
		switch {
		case child:
			phase = w.phase
		case r.ID != w.regions[0]:
			return childWalkOut(obj{"items": []obj{}})
		}
		return childWalkOut(obj{"items": []obj{{"data": obj{"phase": phase, "cutoverComplete": "true"}}}})
	case strings.Contains(a, cldG04Write):
		return w.commit(stdin)
	case strings.Contains(a, cldG04Read):
		f, ok := w.files[args[len(args)-1]]
		if !ok {
			return []byte("{}\n404\n"), nil
		}
		return []byte(`{"sha":"` + childWalkTestSHA(f) + `","content":"` + base64.StdEncoding.EncodeToString([]byte(f)) + "\"}\n200\n"), nil
	case strings.HasPrefix(a, "get "+childWalkCCNP):
		if w.ccnp[r.ID] {
			return []byte(`{"kind":"CiliumClusterwideNetworkPolicy"}`), nil
		}
		return nil, nil
	case child && (strings.HasPrefix(a, "get "+cldG04Pools) || strings.HasPrefix(a, "get "+cldG04Workspaces)):
		return nil, nil
	case child && a == "get nodes -o json":
		return w.childNodes()
	case strings.HasPrefix(a, "get nodes"):
		return []byte("n1"), nil
	case strings.Contains(a, "/host egress"):
		return []byte(w.probe), nil
	case strings.HasPrefix(a, "create namespace"), strings.Contains(a, "create -f -"), strings.Contains(a, " wait "),
		strings.HasPrefix(a, "delete namespace"), strings.Contains(a, "rollout status"), strings.Contains(a, "CATALYST_PIN_ISSUER"):
		return nil, nil
	case strings.Contains(a, "--field-selector metadata.name=catalyst-api"):
		return childWalkOut(obj{"items": []obj{{"spec": obj{"template": obj{"spec": obj{"containers": []obj{{"name": "api"}}}}}}}})
	case strings.Contains(a, "-- cat "):
		return w.pem, nil
	case strings.Contains(a, "{.spec.replicas}"):
		return []byte(n), nil
	case strings.Contains(a, "scale deploy/catalyst-api --replicas="):
		w.replicas[r.ID] = strings.TrimPrefix(args[len(args)-1], "--replicas=")
		return nil, nil
	}
	w.t.Errorf("unexpected kubectl %s", a)
	return nil, errors.New("unexpected kubectl")
}

// childNodes is the child's node list: a node of no pool, one node per
// replica of each pool, labelled with its pool and Ready. The workers pool
// holds three nodes before the walk; the node it adds is as join says.
func (w *childWalkWorld) childNodes() ([]byte, error) {
	node := func(name, pool, ready string) obj {
		labels := obj{}
		if pool != "" {
			labels[cldG04PoolLabel] = pool
		}
		return obj{"metadata": obj{"name": name, "uid": "uid-" + name, "labels": labels},
			"status": obj{"conditions": []obj{{"type": "Ready", "status": ready}}}}
	}
	items := []obj{node("server-0", "", "True")}
	for i := range 10 {
		items = append(items, node(fmt.Sprintf("full-%d", i), "full", "True"))
	}
	for i := range w.pool {
		ready := "True"
		if i >= 3 && w.join == "never" {
			continue
		}
		if i >= 3 && w.join == "NotReady" {
			ready = "False"
		}
		items = append(items, node(fmt.Sprintf("workers-%d", i), "workers", ready))
	}
	return childWalkOut(obj{"apiVersion": "v1", "kind": "List", "items": items})
}

// commit is the change-files route: all changes or none, each against the
// file as it is now.
func (w *childWalkWorld) commit(stdin io.Reader) ([]byte, error) {
	var b struct {
		Files []map[string]string `json:"files"`
	}
	if err := json.NewDecoder(stdin).Decode(&b); err != nil {
		return nil, err
	}
	conflict := []byte(`{"message":"conflict"}` + "\n409\n")
	if len(b.Files) == 0 {
		w.t.Error("a commit with no change")
		return conflict, nil
	}
	what := []string{}
	for _, ch := range b.Files {
		path, op := ch["path"], ch["operation"]
		f, held := w.files[path]
		switch {
		case w.fail != nil && w.fail(path):
			return conflict, nil
		case op == "create" && (held || ch["sha"] != ""),
			(op == "update" || op == "delete") && (!held || ch["sha"] != childWalkTestSHA(f)):
			return conflict, nil
		case op != "create" && op != "update" && op != "delete":
			w.t.Errorf("a commit with the operation %q", op)
			return conflict, nil
		}
		if content, _ := base64.StdEncoding.DecodeString(ch["content"]); op == "update" && string(content) == f {
			w.t.Errorf("a commit that changes nothing in %s", path)
		}
		what = append(what, op+" "+path)
	}
	for _, ch := range b.Files {
		if ch["operation"] == "delete" {
			delete(w.files, ch["path"])
			continue
		}
		content, _ := base64.StdEncoding.DecodeString(ch["content"])
		w.files[ch["path"]] = string(content)
		w.versions[ch["path"]] = append(w.versions[ch["path"]], string(content))
	}
	w.commits = append(w.commits, strings.Join(what, ", "))
	w.apply()
	return []byte(fmt.Sprintf(`{"commit":{"sha":"c%d"}}`, len(w.commits)) + "\n201\n"), nil
}

func (w *childWalkWorld) send(rw http.ResponseWriter, status int, v any) {
	rw.Header().Set("Content-Type", "application/json")
	rw.WriteHeader(status)
	_ = json.NewEncoder(rw).Encode(v)
}

func (w *childWalkWorld) parentAPI() http.Handler {
	m := http.NewServeMux()
	m.HandleFunc("GET /api/v1/sovereign/self", func(rw http.ResponseWriter, _ *http.Request) {
		w.mu.Lock()
		defer w.mu.Unlock()
		stopped := true
		for _, n := range w.replicas {
			stopped = stopped && n == "0"
		}
		if stopped && !w.apiStays {
			rw.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.send(rw, http.StatusOK, obj{"mode": w.mode[w.regions[0]]})
	})
	m.HandleFunc("POST /api/v1/deployments", func(rw http.ResponseWriter, req *http.Request) {
		b, _ := io.ReadAll(req.Body)
		w.mu.Lock()
		defer w.mu.Unlock()
		w.posted = string(b)
		if w.refuse != 0 {
			w.send(rw, w.refuse, obj{"error": "refused"})
			return
		}
		w.send(rw, http.StatusCreated, obj{"id": "dep-1"})
	})
	m.HandleFunc("GET /api/v1/deployments/dep-1", func(rw http.ResponseWriter, _ *http.Request) {
		w.mu.Lock()
		defer w.mu.Unlock()
		w.send(rw, http.StatusOK, obj{"status": w.status})
	})
	m.HandleFunc("GET /api/v1/deployments/dep-1/kubeconfig", func(rw http.ResponseWriter, _ *http.Request) {
		_, _ = rw.Write([]byte("apiVersion: v1\nkind: Config\n"))
	})
	m.HandleFunc("GET /api/v1/deployments/dep-1/custody", func(rw http.ResponseWriter, _ *http.Request) {
		w.mu.Lock()
		defer w.mu.Unlock()
		w.send(rw, http.StatusOK, obj{"deploymentId": w.custodyOf, "state": "handed-over", "holds": obj{"dns": true}})
	})
	return m
}

func (w *childWalkWorld) childAPI() http.Handler {
	m := http.NewServeMux()
	m.HandleFunc("GET /api/v1/whoami", func(rw http.ResponseWriter, req *http.Request) {
		c, err := req.Cookie("catalyst_session")
		if err != nil {
			rw.WriteHeader(http.StatusUnauthorized)
			return
		}
		iss, email, err := sessionClaims(c.Value)
		if err != nil || iss != "https://console.c1.omani.works" {
			rw.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.mu.Lock()
		defer w.mu.Unlock()
		if w.alias != "" {
			email = w.alias
		}
		w.send(rw, http.StatusOK, obj{"email": email})
	})
	m.HandleFunc("GET /api/v1/sovereign/pools", func(rw http.ResponseWriter, _ *http.Request) {
		w.mu.Lock()
		defer w.mu.Unlock()
		l := obj{"pools": []obj{
			{"region": "b", "name": "full", "replicas": 10},
			{"region": "b", "name": "workers", "replicas": w.pool, "error": w.poolError},
		}}
		if !w.noMax {
			l["maxReplicas"] = 10
		}
		w.send(rw, http.StatusOK, l)
	})
	m.HandleFunc("PUT /api/v1/sovereign/pools/b/workers", func(rw http.ResponseWriter, req *http.Request) {
		var b struct {
			Replicas int `json:"replicas"`
		}
		_ = json.NewDecoder(req.Body).Decode(&b)
		w.mu.Lock()
		defer w.mu.Unlock()
		w.resized = append(w.resized, b.Replicas)
		if s := w.putStatus; s != 0 {
			w.putStatus = 0
			rw.WriteHeader(s)
			return
		}
		if !w.poolStays {
			w.pool = b.Replicas
		}
		rw.WriteHeader(http.StatusAccepted)
	})
	return m
}

// newChildWalk is a world where the walk passes over the regions of the
// parent (a when none is named), the check and its context.
func newChildWalk(t *testing.T, regions ...string) (*childWalkWorld, childWalkCheck, *CheckContext) {
	t.Helper()
	t.Setenv("TMPDIR", t.TempDir())
	if len(regions) == 0 {
		regions = []string{"a"}
	}
	_, pem := signInKey(t)
	w := &childWalkWorld{t: t, clock: time.Date(2026, 12, 18, 9, 0, 0, 0, time.UTC), regions: regions,
		files: map[string]string{}, versions: map[string][]string{}, mode: map[string]string{}, ccnp: map[string]bool{},
		replicas: map[string]string{regions[0]: "2"}, probe: childWalkTestProbe, pool: 3, status: "ready", phase: zeroTouchHandoverIndependent,
		childFQDN: "c1.omani.works", origin: "t1.omani.works", custodyOf: "dep-1", pem: pem,
		provider: map[string]string{}, inputs: map[string]string{}}
	var where []kube.Region
	var list []string
	for _, id := range regions {
		w.files[childWalkTestAt(id, childWalkVarsAt)] = childWalkTestVars
		w.files[childWalkTestAt(id, childWalkListAt)] = childWalkTestList
		where = append(where, kube.Region{ID: id, Kubectl: "kubectl"})
		list = append(list, `{"provider":"p","cloudRegion":"canonical","controlPlaneSize":"cp-p","workerSize":"w-p","workerCount":3}`)
		w.provider[id] = "p"
		w.inputs[id] = `{"regions":[{"code":"ra","cloud_region":"cloud-a"},{"code":"rb","cloud_region":"cloud-b"}]}`
	}
	w.list = "[" + strings.Join(list, ",") + "]"
	w.seed = maps.Clone(w.files)
	w.apply()
	w.children = []*childWalkChild{{id: "SOV-G03"}, {id: "SOV-G05"}}
	parent := httptest.NewServer(w.parentAPI())
	child := httptest.NewServer(w.childAPI())
	t.Cleanup(parent.Close)
	t.Cleanup(child.Close)
	request := `{"sovereignFQDN":"c1.omani.works","region":"b"}`
	c := childWalkCheck{kubectl: w.kubectl, now: func() time.Time { return w.clock },
		sleep:   func(_ context.Context, d time.Duration) error { w.clock = w.clock.Add(d); return nil },
		applied: 10 * time.Minute, born: time.Hour, independent: 2 * time.Hour, joined: 30 * time.Minute, every: time.Minute, cleanup: time.Minute,
		env: func(k string) string {
			if k == childWalkRequest {
				return "/request.json"
			}
			return ""
		},
		read: func(p string) ([]byte, error) {
			if p == "/request.json" {
				return []byte(request), nil
			}
			return nil, os.ErrNotExist
		},
		lookup: func(_ context.Context, h string) ([]string, error) {
			if h == "quay.io" {
				return []string{"2600:1f18::1", "3.3.3.3"}, nil
			}
			return []string{"1.2.3.4"}, nil
		},
		newAPI: func(base, s string) *api.Client {
			if base == "https://console.c1.omani.works" {
				return api.New(child.URL, s)
			}
			return api.New(base, s)
		},
		install: func(_ context.Context, cc *CheckContext, org, app string) error {
			w.mu.Lock()
			defer w.mu.Unlock()
			w.installed, w.installAt = cc.Regions[0].ID+" "+org+" "+app, fmt.Sprint(w.replicas)
			if w.during != nil {
				w.during()
			}
			return nil
		},
	}
	for _, ch := range w.children {
		c.child = append(c.child, ch)
	}
	tok := "x." + base64.RawURLEncoding.EncodeToString([]byte(`{"iss":"https://console.t1.omani.works","email":"owner@omani.homes"}`)) + ".y"
	cc := &CheckContext{RunIn: "cloud", Regions: where, API: api.New(parent.URL, tok)}
	return w, c, cc
}

func runChildWalk(c childWalkCheck, cc *CheckContext) *runner {
	r := &runner{out: io.Discard, run: &Run{Mode: "run"}}
	r.runChecks(context.Background(), &Manifest{Checks: []ManifestCheck{entry(childWalkID, StateExpectedFail)}}, []Check{c}, cc, true)
	return r
}

// childWalkStep is the step of r with name; nil when there is none.
func childWalkStep(r *runner, name string) *Step {
	for _, s := range r.run.Steps {
		if s.Name == name {
			return s
		}
	}
	return nil
}

// childWalkAllPass fails t unless every step of r passed.
func childWalkAllPass(t *testing.T, r *runner) {
	t.Helper()
	for _, s := range r.run.Steps {
		if s.Status != Pass {
			t.Errorf("step %s %q is %s: %s", s.ID, s.Name, s.Status, s.Error)
		}
	}
}

// childWalkTestCommits are the commits of a walk that passes over regions.
func childWalkTestCommits(regions ...string) string {
	var out []string
	for _, id := range regions {
		out = append(out, "update "+childWalkTestAt(id, childWalkVarsAt))
	}
	for _, id := range regions {
		out = append(out, "create "+childWalkTestAt(id, childWalkPolicyAt)+", update "+childWalkTestAt(id, childWalkListAt))
	}
	for _, id := range regions {
		out = append(out, "delete "+childWalkTestAt(id, childWalkPolicyAt)+", update "+childWalkTestAt(id, childWalkListAt))
	}
	for _, id := range regions {
		out = append(out, "update "+childWalkTestAt(id, childWalkVarsAt))
	}
	return strings.Join(out, "\n")
}

// assertRestored fails when the walk left the parent changed: the fleet is not
// as seed, a region runs another mode or the policy, or the first region
// fewer API replicas.
func (w *childWalkWorld) assertRestored(t *testing.T) {
	t.Helper()
	if got, want := fmt.Sprintf("%q", w.files), fmt.Sprintf("%q", w.seed); got != want {
		t.Errorf("the fleet is not as before the walk:\n%s\nwant\n%s", got, want)
	}
	for _, id := range w.regions {
		want := ""
		if m := childWalkTestModeOf.FindStringSubmatch(w.seed[childWalkTestAt(id, childWalkVarsAt)]); m != nil {
			want = m[1]
		}
		if w.mode[id] != want || w.ccnp[id] {
			t.Errorf("region %s is not restored: mode %q (want %q), policy %v", id, w.mode[id], want, w.ccnp[id])
		}
	}
	if want := map[string]string{w.regions[0]: "2"}; !maps.Equal(w.replicas, want) {
		t.Errorf("the API replicas are %v, want %v", w.replicas, want)
	}
	if left, _ := filepath.Glob(filepath.Join(os.TempDir(), "sov-g15-*")); len(left) > 0 {
		t.Errorf("the child's kubeconfig is not removed: %v", left)
	}
}

func TestChildWalkRefusesWithoutWhatItNeeds(t *testing.T) {
	for name, tc := range map[string]struct {
		mutate func(c *childWalkCheck, cc *CheckContext)
		want   string
	}{
		"no region":  {func(_ *childWalkCheck, cc *CheckContext) { cc.Regions = nil }, "no region"},
		"no session": {func(_ *childWalkCheck, cc *CheckContext) { cc.API = nil }, "--session"},
		"no request": {func(c *childWalkCheck, _ *CheckContext) { c.env = func(string) string { return " " } }, "names no file"},
		"unreadable": {func(c *childWalkCheck, _ *CheckContext) {
			c.read = func(string) ([]byte, error) { return nil, os.ErrNotExist }
		}, "not exist"},
		"null": {func(c *childWalkCheck, _ *CheckContext) {
			c.read = func(string) ([]byte, error) { return []byte("null"), nil }
		}, "not a JSON object"},
		"not an object": {func(c *childWalkCheck, _ *CheckContext) {
			c.read = func(string) ([]byte, error) { return []byte("[1]"), nil }
		}, "not a JSON object"},
		"not even JSON": {func(c *childWalkCheck, _ *CheckContext) {
			c.read = func(string) ([]byte, error) { return []byte("{"), nil }
		}, "not a JSON object"},
		"no orgEmail and a session without one": {func(_ *childWalkCheck, cc *CheckContext) {
			cc.API = api.New(cc.API.Base, "x."+base64.RawURLEncoding.EncodeToString([]byte(`{"iss":"https://console.t1.omani.works"}`))+".y")
		}, "names no orgEmail"},
	} {
		t.Run(name, func(t *testing.T) {
			w, c, cc := newChildWalk(t)
			tc.mutate(&c, cc)
			err := c.Run(context.Background(), cc, nil)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Run = %v, want an error with %q", err, tc.want)
			}
			if len(w.commits) > 0 {
				t.Errorf("a refused walk committed %v", w.commits)
			}
		})
	}
}

// A body that names its orgEmail and its regions is sent as it is: its keys keep their order,
// which a body the walk writes again would not.
func TestChildWalkKeepsTheOrgEmailOfTheBody(t *testing.T) {
	w, c, cc := newChildWalk(t)
	body := `{"sovereignFQDN":"c1.omani.works","regions":[{"cloudRegion":"r1"}],"orgEmail":"owner@omani.homes"}`
	c.read = func(string) ([]byte, error) { return []byte(body), nil }
	r := runChildWalk(c, cc)
	if f := failedSteps(r); len(f) > 0 {
		t.Fatalf("failed steps: %v", f)
	}
	if w.posted != body {
		t.Errorf("the parent was asked %q, want the body as it is: %q", w.posted, body)
	}
}

// The gate's workflow names the committed request body only in a run that asks
// for the walk (the input child_walk, off by default: the walk creates a
// Sovereign and outlasts a bounded run), and the walk passes with it: a byo request with a label and no FQDN, so the child is named
// inside the parent's own zone (<label>.<the parent's test Sovereign name of
// the domains canon of docs/DOD.md>) and no pool manager is asked; no
// company address, the regions of the parent, here two, and the e-mail of the
// owner's session.
func TestChildWalkRequestOfTheGate(t *testing.T) {
	root := filepath.Join("..", "..", "..", "..", "..")
	wf, err := os.ReadFile(filepath.Clean(filepath.Join(root, ".github", "workflows", "foundation-gate.yaml")))
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?m)^[ \t]+`+childWalkRequest+`:[ \t]*(\S.*?)[ \t]*$`).FindAllSubmatch(wf, -1)
	if len(m) != 1 {
		t.Fatalf("foundation-gate.yaml sets %s %d times, want once", childWalkRequest, len(m))
	}
	const at = "tests/acceptance/sovereign/fixtures/child-request.json"
	if got, want := string(m[0][1]), "${{ inputs.child_walk == true && '"+at+"' || '' }}"; got != want {
		t.Fatalf("foundation-gate.yaml sets %s to %q, want %q", childWalkRequest, got, want)
	}
	// Both triggers have the input, a boolean that is off.
	if n := len(regexp.MustCompile(`(?m)^      child_walk:\n(?:        description: .*\n)?        type: boolean\n        default: false$`).FindAll(wf, -1)); n != 2 {
		t.Errorf("foundation-gate.yaml has %d boolean inputs child_walk that are off by default, want two (dispatch and call)", n)
	}
	raw, err := os.ReadFile(filepath.Clean(filepath.Join(root, at)))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "openova.io") {
		t.Errorf("%s names openova.io, which the domains canon forbids in tests", at)
	}
	var req struct {
		OrgEmail            string           `json:"orgEmail"`
		SovereignFQDN       string           `json:"sovereignFQDN"`
		SovereignDomainMode string           `json:"sovereignDomainMode"`
		SovereignPoolDomain string           `json:"sovereignPoolDomain"`
		SovereignSubdomain  string           `json:"sovereignSubdomain"`
		Regions             []map[string]any `json:"regions"`
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		t.Fatalf("%s: %v", at, err)
	}
	// No pool: the parent creates the child without a pool manager.
	if req.SovereignFQDN != "" || req.SovereignDomainMode != "byo" || req.SovereignPoolDomain != "" ||
		!regexp.MustCompile(`^t[0-9]{2,3}$`).MatchString(req.SovereignSubdomain) {
		t.Errorf("%s asks for FQDN %q, mode %q, pool %q, label %q; want byo, no pool, a label t<NN> and no FQDN",
			at, req.SovereignFQDN, req.SovereignDomainMode, req.SovereignPoolDomain, req.SovereignSubdomain)
	}
	if req.OrgEmail != "" || len(req.Regions) != 0 {
		t.Errorf("%s names orgEmail %q and %d regions, want none (the session's) and none (the parent's)", at, req.OrgEmail, len(req.Regions))
	}
	w, c, cc := newChildWalk(t, "a", "b")
	c.env = func(k string) string {
		if k == childWalkRequest {
			return at
		}
		return ""
	}
	c.read = func(p string) ([]byte, error) { return os.ReadFile(filepath.Clean(filepath.Join(root, p))) }
	r := runChildWalk(c, cc)
	if f := failedSteps(r); len(f) > 0 {
		t.Fatalf("failed steps: %v", f)
	}
	// The body names no region: the child takes each region of the parent.
	// The child's name is the label inside the parent's own zone (the
	// parent of this test is t1.omani.works).
	var posted struct {
		OrgEmail            string `json:"orgEmail"`
		SovereignFQDN       string `json:"sovereignFQDN"`
		SovereignDomainMode string `json:"sovereignDomainMode"`
		Regions             []struct {
			CloudRegion string `json:"cloudRegion"`
			WorkerCount int    `json:"workerCount"`
		} `json:"regions"`
	}
	if err := json.Unmarshal([]byte(w.posted), &posted); err != nil || posted.OrgEmail != "owner@omani.homes" ||
		posted.SovereignFQDN != req.SovereignSubdomain+".t1.omani.works" || posted.SovereignDomainMode != "byo" ||
		len(posted.Regions) != 2 || posted.Regions[0].CloudRegion != "cloud-a" || posted.Regions[1].CloudRegion != "cloud-b" || posted.Regions[0].WorkerCount != 3 {
		t.Errorf("the parent was asked %q", w.posted)
	}
}

// A body without sovereignFQDN names the child <sovereignSubdomain>.<the
// parent's FQDN>, also when every region names its cloud region; a body
// without FQDN whose label is not a DNS label fails the request step and
// nothing is asked of the parent.
func TestChildWalkNamesTheChildInsideTheParentsZone(t *testing.T) {
	for name, tc := range map[string]struct {
		body, want, fails string
	}{
		"a label":                {body: `{"sovereignDomainMode":"byo","sovereignSubdomain":"t61","regions":[{"cloudRegion":"r1"}]}`, want: "t61.t1.omani.works"},
		"an FQDN of its own":     {body: `{"sovereignFQDN":"c1.omani.works","sovereignSubdomain":"t61"}`, want: "c1.omani.works"},
		"no label":               {body: `{"sovereignDomainMode":"byo"}`, fails: "is not a DNS label"},
		"a label that is a name": {body: `{"sovereignDomainMode":"byo","sovereignSubdomain":"t61.omani.works"}`, fails: "is not a DNS label"},
	} {
		t.Run(name, func(t *testing.T) {
			w, c, cc := newChildWalk(t)
			c.read = func(string) ([]byte, error) { return []byte(tc.body), nil }
			r := runChildWalk(c, cc)
			s := childWalkStep(r, "the parent's API accepts the request for a child")
			if tc.fails != "" {
				if s == nil || s.Status != Fail || !strings.Contains(s.Error, tc.fails) || w.posted != "" {
					t.Fatalf("the request step is %+v, the parent was asked %q", s, w.posted)
				}
				w.assertRestored(t)
				return
			}
			var posted struct {
				SovereignFQDN string `json:"sovereignFQDN"`
			}
			if err := json.Unmarshal([]byte(w.posted), &posted); err != nil || posted.SovereignFQDN != tc.want {
				t.Fatalf("the parent was asked %q, want the name %s", w.posted, tc.want)
			}
		})
	}
}

// A region of the body without cloudRegion that the parent has no region for
// fails the request step: nothing is asked of the parent.
func TestChildWalkRefusesARegionTheParentCannotPlace(t *testing.T) {
	w, c, cc := newChildWalk(t)
	c.read = func(string) ([]byte, error) {
		return []byte(`{"sovereignFQDN":"c1.omani.works","regions":[{"provider":"p"},{"provider":"p"},{"provider":"p"}]}`), nil
	}
	r := runChildWalk(c, cc)
	s := childWalkStep(r, "the parent's API accepts the request for a child")
	if s == nil || s.Status != Fail || !strings.Contains(s.Error, "region 2 of the request names no cloudRegion") {
		t.Fatalf("the request step is %+v", s)
	}
	if w.posted != "" {
		t.Errorf("the parent was asked %q", w.posted)
	}
	w.assertRestored(t)
}

const (
	childWalkTestHuawei = `{"provider":"huawei","cloudRegion":"canonical-1","controlPlaneSize":"cp-h","workerSize":"w-h","workerCount":3}`
	childWalkTestAWS    = `{"provider":"aws","cloudRegion":"canonical-2","controlPlaneSize":"","workerSize":"w-a","workerCount":2}`
)

// childWalkOnTwoClouds is a parent whose two regions run on two providers: the
// base inputs of each region hold the regions of its own provider alone.
func childWalkOnTwoClouds(t *testing.T) (*childWalkWorld, childWalkCheck, *CheckContext) {
	t.Helper()
	w, c, cc := newChildWalk(t, "a", "b")
	w.list = "[" + childWalkTestHuawei + "," + childWalkTestAWS + "]"
	w.provider = map[string]string{"a": "huawei", "b": "aws"}
	w.inputs = map[string]string{"a": `{"regions":[{"code":"ra","cloud_region":"cloud-h"}]}`, "b": `{"regions":[{"code":"rb","cloud_region":"cloud-w"}]}`}
	return w, c, cc
}

// A body without regions asks for the regions of the parent, in their order:
// provider, sizes and workers of the parent's own list, and the cloud region
// each region's own base inputs hold. What the body names stays.
func TestChildWalkTakesTheShapeOfTheParent(t *testing.T) {
	const (
		first  = `{"cloudRegion":"cloud-h","controlPlaneSize":"cp-h","provider":"huawei","workerCount":3,"workerSize":"w-h"}`
		second = `{"cloudRegion":"cloud-w","controlPlaneSize":"","provider":"aws","workerCount":2,"workerSize":"w-a"}`
		same   = `{"cloudRegion":"cloud-i","controlPlaneSize":"cp-h","provider":"huawei","workerCount":3,"workerSize":"w-h"}`
	)
	for name, tc := range map[string]struct {
		body, provider, regions, providers, clouds string
		change                                     func(w *childWalkWorld)
	}{
		"two clouds": {body: `{"sovereignFQDN":"c1.omani.works"}`, provider: "huawei",
			regions: "[" + first + "," + second + "]", providers: "[huawei aws]", clouds: "[cloud-h cloud-w]"},
		"two clouds, the list held as a string": {body: `{"sovereignFQDN":"c1.omani.works","regions":[]}`, provider: "huawei",
			regions: "[" + first + "," + second + "]", providers: "[huawei aws]", clouds: "[cloud-h cloud-w]",
			change: func(w *childWalkWorld) { w.list = strconv.Quote(w.list) }},
		"one cloud": {body: `{"sovereignFQDN":"c1.omani.works"}`, provider: "huawei",
			regions: "[" + first + "," + same + "]", providers: "[huawei huawei]", clouds: "[cloud-h cloud-i]",
			change: func(w *childWalkWorld) {
				w.list = "[" + childWalkTestHuawei + "," + childWalkTestHuawei + "]"
				w.provider["b"] = "huawei"
				w.inputs["a"] = `{"regions":[{"code":"ra","cloud_region":"cloud-h"},{"code":"rb","cloud_region":"cloud-i"}]}`
				w.inputs["b"] = w.inputs["a"]
			}},
		"a provider the body names stays": {body: `{"sovereignFQDN":"c1.omani.works","provider":"named"}`, provider: "named",
			regions: "[" + first + "," + second + "]", providers: "[huawei aws]", clouds: "[cloud-h cloud-w]"},
		"regions the body names stay": {body: `{"sovereignFQDN":"c1.omani.works","regions":[{"provider":"named"}]}`,
			regions: `[{"cloudRegion":"cloud-h","provider":"named"}]`, providers: "<nil>", clouds: "[cloud-h]",
			change: func(w *childWalkWorld) { w.list = "" }},
	} {
		t.Run(name, func(t *testing.T) {
			w, c, cc := childWalkOnTwoClouds(t)
			if tc.change != nil {
				tc.change(w)
			}
			c.read = func(string) ([]byte, error) { return []byte(tc.body), nil }
			r := runChildWalk(c, cc)
			if f := failedSteps(r); len(f) > 0 {
				t.Fatalf("failed steps: %v", f)
			}
			var posted struct {
				Provider string          `json:"provider"`
				Regions  json.RawMessage `json:"regions"`
			}
			if err := json.Unmarshal([]byte(w.posted), &posted); err != nil || posted.Provider != tc.provider || string(posted.Regions) != tc.regions {
				t.Errorf("the parent was asked %s\nwant the provider %q and the regions %s", w.posted, tc.provider, tc.regions)
			}
			s := childWalkStep(r, "the parent's API accepts the request for a child")
			if s == nil || fmt.Sprint(s.Evidence["child_providers"]) != tc.providers || fmt.Sprint(s.Evidence["parent_cloud_regions"]) != tc.clouds {
				t.Errorf("the request step is %+v, want the providers %s in the cloud regions %s", s, tc.providers, tc.clouds)
			}
			w.assertRestored(t)
		})
	}
}

// A parent whose shape cannot be read whole is refused before anything on it
// changes, and the refusal names the region.
func TestChildWalkRefusesARegionWithoutABase(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(w *childWalkWorld)
		want   string
	}{
		"no list":             {func(w *childWalkWorld) { w.list = "" }, "the parent holds no list of its regions"},
		"an empty string":     {func(w *childWalkWorld) { w.list = `""` }, "the parent holds no list of its regions"},
		"an empty list":       {func(w *childWalkWorld) { w.list = "[]" }, "names 0 regions, the run 2"},
		"a list that is none": {func(w *childWalkWorld) { w.list = "{" }, "the parent's list of its regions"},
		"one region too few":  {func(w *childWalkWorld) { w.list = "[" + childWalkTestHuawei + "]" }, "names 1 regions, the run 2"},
		"no base inputs":      {func(w *childWalkWorld) { delete(w.inputs, "b") }, "region 1 (b): the base inputs cannot be read"},
		"no cloud region in the base inputs": {func(w *childWalkWorld) { w.inputs["b"] = `{"regions":[{"code":"rb"}]}` },
			"region 1 (b): its base inputs hold no cloud region for it"},
		"no region in the base inputs": {func(w *childWalkWorld) { w.inputs["a"] = `{"regions":[]}` },
			"region 0 (a): its base inputs hold no cloud region for it"},
		"two different providers": {func(w *childWalkWorld) { w.provider["b"] = "huawei" },
			`region 1 (b): the parent's own list names the provider "aws", the region itself "huawei"`},
		"no provider in the region": {func(w *childWalkWorld) { delete(w.provider, "a") },
			`region 0 (a): the parent's own list names the provider "huawei", the region itself ""`},
	} {
		t.Run(name, func(t *testing.T) {
			w, c, cc := childWalkOnTwoClouds(t)
			tc.change(w)
			r := runChildWalk(c, cc)
			s := childWalkStep(r, "the parent's own list of regions gives the shape of the child")
			if s == nil || s.Status != Fail || !strings.Contains(s.Error, tc.want) {
				t.Fatalf("the shape step is %+v, want a failure with %q", s, tc.want)
			}
			if w.posted != "" || len(w.commits) > 0 {
				t.Errorf("a refused walk asked the parent %q and committed %v", w.posted, w.commits)
			}
		})
	}
}

// The committed body names no cloud: the shape of the child is the parent's.
func TestChildRequestFixtureNamesNoCloud(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "fixtures", "child-request.json"))
	if err != nil {
		t.Fatal(err)
	}
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"provider", "region", "regions", "controlPlaneSize", "workerSize", "workerCount"} {
		if v, ok := body[k]; ok {
			t.Errorf("the request of the gate names %s: %v", k, v)
		}
	}
}

func TestChildWalkPasses(t *testing.T) {
	w, c, cc := newChildWalk(t)
	r := runChildWalk(c, cc)
	if f := failedSteps(r); len(f) > 0 {
		t.Fatalf("failed steps: %v", f)
	}
	names := []string{}
	for i, s := range r.run.Steps {
		if s.ID != fmt.Sprintf("%s.%d", childWalkID, i+1) {
			t.Errorf("step %d has id %s", i+1, s.ID)
		}
		if s.Status != Pass {
			t.Errorf("step %s %q is %s", s.ID, s.Name, s.Status)
		}
		names = append(names, s.Name)
	}
	all := strings.Join(names, "\n")
	for _, want := range []string{"on the child, SOV-G03: a step", "on the child, SOV-G05: a step", "cleanup: the child's pool b/workers is back to 3 nodes",
		"cleanup: the parent's API runs again in region a", "cleanup: the egress policy leaves the fleet of region a",
		"cleanup: region a of the parent drops the egress policy", "cleanup: the fleet of region a holds its variables as before the walk",
		"cleanup: region a of the parent leaves mothership mode"} {
		if !strings.Contains(all, want) {
			t.Errorf("no step %q in\n%s", want, all)
		}
	}
	// The body names no orgEmail and no region: it takes the e-mail of the
	// owner's session and the region of the parent.
	if w.posted != `{"orgEmail":"owner@omani.homes","provider":"p","region":"b","regions":[{"cloudRegion":"cloud-a","controlPlaneSize":"cp-p","provider":"p","workerCount":3,"workerSize":"w-p"}],"sovereignFQDN":"c1.omani.works"}` {
		t.Errorf("the parent was asked %q", w.posted)
	}
	if !strings.HasPrefix(w.installed, "b gate-l2-") || !strings.HasSuffix(w.installed, " l2-site") || w.installAt != "map[a:0]" {
		t.Errorf("installed %q with the parent's replicas %s, want on region b with the parent stopped", w.installed, w.installAt)
	}
	if fmt.Sprint(w.resized) != "[4 3]" {
		t.Errorf("the pool was resized to %v, want [4 3]", w.resized)
	}
	for _, ch := range w.children {
		if ch.got == nil || ch.got.Deploy.ID != "dep-1" || ch.got.Deploy.ParentCustody.AllHolds["dns"] != true || ch.got.Regions[0].ID != "b" {
			t.Errorf("the check %s on the child got %+v", ch.id, ch.got)
		}
	}
	w.assertRestored(t)
	if got, want := strings.Join(w.commits, "\n"), childWalkTestCommits("a"); got != want {
		t.Errorf("commits\n%s\nwant\n%s", got, want)
	}
	if s := childWalkStep(r, "the fleet of region a holds and lists the egress policy"); s == nil || s.Evidence["action"] != "commit" {
		t.Errorf("the policy step is %+v, want the action commit", s)
	}
	if s := childWalkStep(r, "the child's node pool shows 4 Ready nodes"); s == nil ||
		fmt.Sprint(s.Evidence["ready_nodes"]) != "[workers-0 workers-1 workers-2 workers-3]" {
		t.Errorf("the node step is %+v, want the four Ready nodes of pool workers", s)
	}
	// Every address of every company host, each once, in the order looked up,
	// and nothing else: the policy committed is read whole.
	policyAt := childWalkTestAt("a", childWalkPolicyAt)
	if got := w.versions[policyAt]; len(got) != 1 {
		t.Errorf("the commits gave %s %d times, want once", policyAt, len(got))
	} else if d := childWalkTestPolicyDiff(got[0], "1.2.3.4/32", "2600:1f18::1/128", "3.3.3.3/32"); d != "" {
		t.Errorf("%s\nin\n%s", d, got[0])
	}
	policy := childWalkPolicyDoc([]string{"1.2.3.4/32", "2600:1f18::1/128", "3.3.3.3/32"})
	for path, want := range map[string][]string{
		childWalkTestAt("a", childWalkListAt): {childWalkTestList + "- " + childWalkEntry + "\n", childWalkTestList},
		childWalkTestAt("a", childWalkVarsAt): {
			strings.Replace(childWalkTestVars, "SOVEREIGN_MODE: sovereign", `SOVEREIGN_MODE: "mothership"`, 1), childWalkTestVars},
	} {
		if got := w.versions[path]; fmt.Sprintf("%q", got) != fmt.Sprintf("%q", want) {
			t.Errorf("the commits gave %s\n%q\nwant\n%q", path, got, want)
		}
	}

	t.Run("another writer changes the files during the walk", func(t *testing.T) {
		w, c, cc := newChildWalk(t)
		varsAt, listAt := childWalkTestAt("a", childWalkVarsAt), childWalkTestAt("a", childWalkListAt)
		k3s := func(s string) string { return strings.Replace(s, "data:\n", "data:\n  K3S_VERSION: v1.31.4+k3s1\n", 1) }
		w.during = func() {
			w.files[varsAt] = k3s(w.files[varsAt])
			w.files[listAt] += "- other.yaml\n"
			w.apply()
		}
		r := runChildWalk(c, cc)
		childWalkAllPass(t, r)
		// Only the walk's own line and entry go back: the other changes stay.
		w.seed[varsAt], w.seed[listAt] = k3s(childWalkTestVars), childWalkTestList+"- other.yaml\n"
		w.assertRestored(t)
	})

	t.Run("the file sets mothership mode already", func(t *testing.T) {
		w, c, cc := newChildWalk(t)
		w.put(childWalkTestAt("a", childWalkVarsAt), strings.Replace(childWalkTestVars, "SOVEREIGN_MODE: sovereign", "SOVEREIGN_MODE: mothership", 1))
		r := runChildWalk(c, cc)
		childWalkAllPass(t, r)
		if s := childWalkStep(r, "the fleet of region a sets mothership mode"); s == nil || s.Evidence["action"] != "none: the file sets mothership mode already" {
			t.Errorf("the mode step is %+v", s)
		}
		if s := childWalkStep(r, "cleanup: the fleet of region a holds its variables as before the walk"); s != nil {
			t.Errorf("the cleanup puts back a mode the walk did not set: %+v", s)
		}
		want := "create " + childWalkTestAt("a", childWalkPolicyAt) + ", update " + childWalkTestAt("a", childWalkListAt) + "\n" +
			"delete " + childWalkTestAt("a", childWalkPolicyAt) + ", update " + childWalkTestAt("a", childWalkListAt)
		if got := strings.Join(w.commits, "\n"); got != want {
			t.Errorf("commits\n%s\nwant\n%s", got, want)
		}
		w.assertRestored(t)
	})

	t.Run("an earlier walk left the policy", func(t *testing.T) {
		w, c, cc := newChildWalk(t)
		policyAt, listAt := childWalkTestAt("a", childWalkPolicyAt), childWalkTestAt("a", childWalkListAt)
		w.put(policyAt, policy)
		w.put(listAt, childWalkTestList+"- "+childWalkEntry+"\n")
		r := runChildWalk(c, cc)
		childWalkAllPass(t, r)
		if s := childWalkStep(r, "the fleet of region a holds and lists the egress policy"); s == nil ||
			s.Evidence["action"] != "none: the fleet holds and lists the policy already" {
			t.Errorf("the policy step is %+v", s)
		}
		want := "update " + childWalkTestAt("a", childWalkVarsAt) + "\n" + "delete " + policyAt + ", update " + listAt + "\n" +
			"update " + childWalkTestAt("a", childWalkVarsAt)
		if got := strings.Join(w.commits, "\n"); got != want {
			t.Errorf("commits\n%s\nwant\n%s", got, want)
		}
		// The policy is the walk's own: the cleanup removes it and its entry.
		delete(w.seed, policyAt)
		w.seed[listAt] = childWalkTestList
		w.assertRestored(t)
	})

	// Only the first region of a parent holds the cutover status, runs
	// catalyst-api and takes commits; the fake answers not found elsewhere.
	// The fleet folder, the mode, the policy and the probes stay per region.
	t.Run("two regions", func(t *testing.T) {
		w, c, cc := newChildWalk(t, "a", "b2")
		r := runChildWalk(c, cc)
		childWalkAllPass(t, r)
		if got, want := strings.Join(w.commits, "\n"), childWalkTestCommits("a", "b2"); got != want {
			t.Errorf("commits\n%s\nwant\n%s", got, want)
		}
		if w.installAt != "map[a:0]" {
			t.Errorf("the child installed with the parent's replicas %s, want region a stopped", w.installAt)
		}
		if s := childWalkStep(r, "the parent is Independent with its cutover complete"); s == nil || s.Evidence["region"] != "a" {
			t.Errorf("the independence step is %+v, want it read in region a", s)
		}
		if s := childWalkStep(r, "the parent's API is stopped in every region that runs it"); s == nil ||
			s.Evidence["a"] != "scale deploy/catalyst-api from 2 to 0 replicas" || s.Evidence["b2"] != "runs no catalyst-api" {
			t.Errorf("the stop step is %+v", s)
		}
		for _, name := range []string{"the fleet of region b2 sets mothership mode", "the fleet of region b2 holds and lists the egress policy"} {
			if s := childWalkStep(r, name); s == nil || s.Evidence["through"] != "a" {
				t.Errorf("the step %q is %+v, want it committed through region a", name, s)
			}
		}
		if s := childWalkStep(r, "cleanup: the parent's API runs again in region b2"); s != nil {
			t.Errorf("the cleanup starts an API region b2 never ran: %+v", s)
		}
		for _, id := range []string{"a", "b2"} {
			if got := w.versions[childWalkTestAt(id, childWalkPolicyAt)]; len(got) != 1 ||
				childWalkTestPolicyDiff(got[0], "1.2.3.4/32", "2600:1f18::1/128", "3.3.3.3/32") != "" {
				t.Errorf("the policy of region %s was committed as %q", id, got)
			}
		}
		w.assertRestored(t)
	})
}

// childWalkTestPolicyDiff reads doc as the cluster reads it and compares the
// whole document with the policy that denies egress to exactly cidrs, in that
// order, and denies nothing else; "" when they are the same.
func childWalkTestPolicyDiff(doc string, cidrs ...string) string {
	set := []any{}
	for _, c := range cidrs {
		set = append(set, map[string]any{"cidr": c})
	}
	want := map[string]any{
		"apiVersion": "cilium.io/v2",
		"kind":       "CiliumClusterwideNetworkPolicy",
		"metadata":   map[string]any{"name": childWalkPolicy, "labels": map[string]any{"app.kubernetes.io/managed-by": "flux"}},
		"spec": map[string]any{
			"endpointSelector":  map[string]any{},
			"enableDefaultDeny": map[string]any{"egress": "false", "ingress": "false"},
			"egressDeny":        []any{map[string]any{"toCIDRSet": set}},
		},
	}
	got, err := bornLocalYAML([]byte(doc))
	if err != nil {
		return "the policy does not read: " + err.Error()
	}
	if !reflect.DeepEqual(got, want) {
		return fmt.Sprintf("the policy reads %#v\nwant %#v", got, want)
	}
	return ""
}

// TestChildWalkPolicyDeniesEveryAddress pins the whole policy as the cluster
// reads it: a CIDR list one level off is valid YAML that Cilium reads as no
// address, an ingress default-deny cuts the parent's own traffic, and an
// address the walk did not look up denies more than the company's hosts.
func TestChildWalkPolicyDeniesEveryAddress(t *testing.T) {
	doc := childWalkPolicyDoc([]string{"1.2.3.4/32", "2600:1f18::1/128"})
	if d := childWalkTestPolicyDiff(doc, "1.2.3.4/32", "2600:1f18::1/128"); d != "" {
		t.Errorf("%s\nin\n%s", d, doc)
	}
	for name, bad := range map[string]string{
		"an ingress default-deny": strings.Replace(doc, "ingress: false", "ingress: true", 1),
		"an extra address":        doc + "        - cidr: 0.0.0.0/0\n",
		"a list one level off":    strings.Replace(doc, "        - cidr", "      - cidr", 1),
		"an address dropped":      strings.Replace(doc, "        - cidr: 2600:1f18::1/128\n", "", 1),
	} {
		if childWalkTestPolicyDiff(bad, "1.2.3.4/32", "2600:1f18::1/128") == "" {
			t.Errorf("the comparison accepts %s:\n%s", name, bad)
		}
	}
}

func TestChildWalkFailureSkipsTheRestAndRestores(t *testing.T) {
	varsAt, policyAt, listAt := childWalkTestAt("a", childWalkVarsAt), childWalkTestAt("a", childWalkPolicyAt), childWalkTestAt("a", childWalkListAt)
	for name, tc := range map[string]struct {
		mutate  func(w *childWalkWorld, c *childWalkCheck)
		want    string
		posted  bool
		commits string // the commits that land, when the case names them
	}{
		"a company host is open": {mutate: func(w *childWalkWorld, _ *childWalkCheck) {
			w.probe = strings.Replace(w.probe, "closed=github.com", "open=github.com", 1)
		}, want: "github.com open"},
		"a host does not resolve": {mutate: func(_ *childWalkWorld, c *childWalkCheck) {
			c.lookup = func(context.Context, string) ([]string, error) { return nil, errors.New("nxdomain") }
		}, want: "does not resolve"},
		"a host resolves to nothing": {mutate: func(_ *childWalkWorld, c *childWalkCheck) {
			c.lookup = func(context.Context, string) ([]string, error) { return nil, nil }
		}, want: "resolves to no address"},
		"a host resolves to a name": {mutate: func(_ *childWalkWorld, c *childWalkCheck) {
			c.lookup = func(context.Context, string) ([]string, error) { return []string{"github.com"}, nil }
		}, want: "not an address"},
		"the variables are absent": {mutate: func(w *childWalkWorld, _ *childWalkCheck) { w.drop(varsAt) },
			want: "the fleet holds no " + varsAt, commits: "-"},
		"the kustomization is absent": {mutate: func(w *childWalkWorld, _ *childWalkCheck) { w.drop(listAt) },
			want: "the fleet holds no " + listAt, commits: "update " + varsAt + "\nupdate " + varsAt},
		"the mode commit answers 409": {mutate: func(w *childWalkWorld, _ *childWalkCheck) {
			w.fail = func(p string) bool { return p == varsAt }
		}, want: "answers 409 to the commit of update " + varsAt, commits: "-"},
		"a policy commit answers 409": {mutate: func(w *childWalkWorld, _ *childWalkCheck) {
			w.fail = func(p string) bool { return p == policyAt }
		}, want: "answers 409 to the commit of create " + policyAt + ", update " + listAt, commits: "update " + varsAt + "\nupdate " + varsAt},
		"the parent refuses":         {mutate: func(w *childWalkWorld, _ *childWalkCheck) { w.refuse = http.StatusConflict }, want: "want 201", posted: true},
		"the deployment failed":      {mutate: func(w *childWalkWorld, _ *childWalkCheck) { w.status = "failed" }, want: "of the child failed", posted: true},
		"the child never hands over": {mutate: func(w *childWalkWorld, _ *childWalkCheck) { w.phase = "Provisioning" }, want: "not within", posted: true},
		"the child is the parent":    {mutate: func(w *childWalkWorld, _ *childWalkCheck) { w.childFQDN = "t1.omani.works" }, want: "reaches the parent", posted: true},
		"the child names another":    {mutate: func(w *childWalkWorld, _ *childWalkCheck) { w.origin = "x.omani.works" }, want: "names the parent", posted: true},
		"the child knows another":    {mutate: func(w *childWalkWorld, _ *childWalkCheck) { w.alias = "x@omani.homes" }, want: "knows the session as", posted: true},
		"the custody is of another":  {mutate: func(w *childWalkWorld, _ *childWalkCheck) { w.custodyOf = "dep-2" }, want: "custody report is of", posted: true},
		"a check on the child fails": {mutate: func(w *childWalkWorld, _ *childWalkCheck) { w.children[1].err = errors.New("held") }, want: "held", posted: true},
		"the parent's API stays":     {mutate: func(w *childWalkWorld, _ *childWalkCheck) { w.apiStays = true }, want: "it answers 200", posted: true},
		"no pool can grow":           {mutate: func(w *childWalkWorld, _ *childWalkCheck) { w.poolError = "quota" }, want: "no node pool it can grow", posted: true},
		"the pools name no maxReplicas": {mutate: func(w *childWalkWorld, _ *childWalkCheck) { w.noMax = true },
			want: "names no maxReplicas", posted: true},
		"the pool refuses":       {mutate: func(w *childWalkWorld, _ *childWalkCheck) { w.putStatus = http.StatusConflict }, want: "want 202", posted: true},
		"the pool does not grow": {mutate: func(w *childWalkWorld, _ *childWalkCheck) { w.poolStays = true }, want: "last seen: replicas 3", posted: true},
		"the count grows, no node joins": {mutate: func(w *childWalkWorld, _ *childWalkCheck) { w.join = "never" },
			want: "last seen: 3 Ready nodes", posted: true},
		"the node joins NotReady": {mutate: func(w *childWalkWorld, _ *childWalkCheck) { w.join = "NotReady" },
			want: "last seen: 3 Ready nodes", posted: true},
	} {
		t.Run(name, func(t *testing.T) {
			w, c, cc := newChildWalk(t)
			tc.mutate(w, &c)
			r := runChildWalk(c, cc)
			if f := strings.Join(failedSteps(r), "\n"); !strings.Contains(f, tc.want) {
				t.Fatalf("failed steps %q, want one with %q", f, tc.want)
			}
			if r.run.Checks[0].Status != Fail {
				t.Errorf("the check is %s, want %s", r.run.Checks[0].Status, Fail)
			}
			if (w.posted != "") != tc.posted {
				t.Errorf("the request for a child was sent: %v, want %v", w.posted != "", tc.posted)
			}
			for _, s := range r.run.Steps {
				if strings.HasPrefix(s.Name, "cleanup: ") && s.Status != Pass {
					t.Errorf("the cleanup step %q is %s: %s", s.Name, s.Status, s.Error)
				}
			}
			if got := nonEmpty(strings.Join(w.commits, "\n"), "-"); tc.commits != "" && got != tc.commits {
				t.Errorf("commits\n%s\nwant\n%s", got, tc.commits)
			}
			w.assertRestored(t)
			last := r.run.Steps[len(r.run.Steps)-1]
			if !strings.HasPrefix(last.Name, "cleanup: ") && !strings.HasPrefix(last.Name, "not run: ") {
				t.Errorf("the last step is %q", last.Name)
			}
		})
	}
}

func TestChildWalkSkipsTheStagesAfterAFailure(t *testing.T) {
	w, c, cc := newChildWalk(t)
	w.probe = "nc=missing"
	r := runChildWalk(c, cc)
	skipped := ""
	for _, s := range r.run.Steps {
		if s.Status == Skip {
			skipped += s.Name
		}
	}
	if !strings.HasPrefix(skipped, "not run: the parent creates the child; the child is born and Independent;") ||
		!strings.HasSuffix(skipped, "the child adds a node to a node pool") {
		t.Errorf("skipped %q", skipped)
	}
	if w.posted != "" {
		t.Error("the walk went on after a failure")
	}
	w.assertRestored(t)
}

// TestChildWalkCleanupWaitsForTheMode fails the check when the parent stays in
// mothership mode after the walk has put its variables back.
func TestChildWalkCleanupWaitsForTheMode(t *testing.T) {
	w, c, cc := newChildWalk(t)
	w.modeStays = true
	r := runChildWalk(c, cc)
	if f := strings.Join(failedSteps(r), "\n"); !strings.Contains(f, `last seen: SOVEREIGN_MODE "mothership"`) {
		t.Fatalf("failed steps %q, want the mode that stays", f)
	}
	if r.run.Checks[0].Status != Fail {
		t.Errorf("the check is %s, want %s", r.run.Checks[0].Status, Fail)
	}
	if got := w.files[childWalkTestAt("a", childWalkVarsAt)]; got != childWalkTestVars {
		t.Errorf("the variables were not put back: %q", got)
	}
}

func TestChildWalkJudge(t *testing.T) {
	good := childWalkTestProbe
	for name, tc := range map[string]struct{ out, want string }{
		"all closed":            {good, ""},
		"nc missing":            {"nc=missing", "no nc"},
		"API server closed":     {strings.Replace(good, "open=kubernetes", "closed=kubernetes", 1), "is closed from the Pod"},
		"API server unmeasured": {strings.Replace(good, "open=kubernetes.default.svc", "", 1), "is not measured"},
		"a host open":           {strings.Replace(good, "closed=quay.io", "open=quay.io", 1), "quay.io open"},
		"a host unmeasured":     {strings.Replace(good, "closed=ghcr.io", "", 1), "ghcr.io not measured"},
		"a host unresolved":     {strings.Replace(good, "closed=quay.io", "unresolved=quay.io", 1), "quay.io unresolved"},
	} {
		t.Run(name, func(t *testing.T) {
			err := childWalkJudge(parseProbe([]byte(tc.out)), Evidence{})
			if (err == nil) != (tc.want == "") || (err != nil && !strings.Contains(err.Error(), tc.want)) {
				t.Fatalf("judge = %v, want %q", err, tc.want)
			}
		})
	}
}

// TestChildWalkMothership covers the text edits of the walk: the mode line of
// a variables file and the policy's entry in a kustomization.
func TestChildWalkMothership(t *testing.T) {
	const m = `SOVEREIGN_MODE: "mothership"`
	t.Run("childWalkMothership", func(t *testing.T) {
		for name, tc := range map[string]struct{ in, want string }{
			"replace quoted":                  {"data:\n  SOVEREIGN_MODE: \"sovereign\"\n", "data:\n  " + m + "\n"},
			"replace unquoted with a comment": {"data:\n  SOVEREIGN_MODE: sovereign # the default\n", "data:\n  " + m + "\n"},
			"replace in the fixture":          {childWalkTestVars, strings.Replace(childWalkTestVars, "SOVEREIGN_MODE: sovereign", m, 1)},
			"insert with the indent of the first key": {"data:\n\n    SOVEREIGN_FQDN: t1.omani.works\n",
				"data:\n    " + m + "\n\n    SOVEREIGN_FQDN: t1.omani.works\n"},
			"insert into an empty data":       {"data:\nkind: ConfigMap\n", "data:\n  " + m + "\nkind: ConfigMap\n"},
			"insert at the end of the file":   {"kind: ConfigMap\ndata:", "kind: ConfigMap\ndata:\n  " + m},
			"no data":                         {"kind: ConfigMap\n", ""},
			"data is a flow mapping, refused": {"data: {}\n", ""},
		} {
			t.Run(name, func(t *testing.T) {
				got, err := childWalkMothership(tc.in)
				if tc.want == "" {
					if err == nil {
						t.Fatalf("childWalkMothership(%q) = %q, want an error", tc.in, got)
					}
					return
				}
				if err != nil || got != tc.want {
					t.Fatalf("childWalkMothership(%q) = %q, %v, want %q", tc.in, got, err, tc.want)
				}
			})
		}
	})
	t.Run("childWalkModeOf", func(t *testing.T) {
		for in, want := range map[string]string{
			"  SOVEREIGN_MODE: \"mothership\"\n":                   "mothership",
			"  SOVEREIGN_MODE: mothership\n":                       "mothership",
			"  SOVEREIGN_MODE: 'sovereign'\n":                      "sovereign",
			"  SOVEREIGN_MODE: sovereign # set by the installer\n": "sovereign",
			"  SOVEREIGN_MODE: \"a#b\" # c\n":                      "a#b",
			"  SOVEREIGN_MODE:\n":                                  "",
			"  SOVEREIGN_MODE: # none\n":                           "",
			"  OLD_SOVEREIGN_MODE: mothership\n":                   "absent",
			"  SOVEREIGN_FQDN: t1.omani.works\n":                   "absent",
		} {
			got, found := childWalkModeOf(in)
			if want == "absent" {
				if found {
					t.Errorf("childWalkModeOf(%q) = %q, found, want none", in, got)
				}
			} else if !found || got != want {
				t.Errorf("childWalkModeOf(%q) = %q, %v, want %q", in, got, found, want)
			}
		}
	})
	t.Run("childWalkPutMode", func(t *testing.T) {
		in := "data:\n  " + m + "\n  K: v\n"
		for _, tc := range []struct{ in, line, want string }{
			{in, "  SOVEREIGN_MODE: sovereign", "data:\n  SOVEREIGN_MODE: sovereign\n  K: v\n"},
			{in, "", "data:\n  K: v\n"},
			{"data:\n  K: v\n", "  SOVEREIGN_MODE: sovereign", "data:\n  K: v\n"},
		} {
			if got := childWalkPutMode(tc.in, tc.line); got != tc.want {
				t.Errorf("childWalkPutMode(%q, %q) = %q, want %q", tc.in, tc.line, got, tc.want)
			}
		}
	})
	t.Run("childWalkListed", func(t *testing.T) {
		e := "- " + childWalkEntry + "\n"
		for name, tc := range map[string]struct {
			in   string
			add  bool
			want string
		}{
			"add":                              {childWalkTestList, true, childWalkTestList + e},
			"add, listed already":              {childWalkTestList + e, true, childWalkTestList + e},
			"add, listed with ./":              {childWalkTestList + "- ./" + childWalkEntry + "\n", true, childWalkTestList + "- ./" + childWalkEntry + "\n"},
			"remove":                           {childWalkTestList + e, false, childWalkTestList},
			"remove with ./":                   {childWalkTestList + "- ./" + childWalkEntry + "\n", false, childWalkTestList},
			"remove, not listed":               {childWalkTestList, false, childWalkTestList},
			"add to an indented list":          {"resources:\n  - a.yaml\n", true, "resources:\n  - a.yaml\n  " + e},
			"add before the next key":          {"resources:\n- a.yaml\npatches:\n- path: p.yaml\n", true, "resources:\n- a.yaml\n" + e + "patches:\n- path: p.yaml\n"},
			"remove only from resources":       {"resources:\n- a.yaml\npatches:\n" + e, false, "resources:\n- a.yaml\npatches:\n" + e},
			"add with no newline at the end":   {"resources:\n- a.yaml", true, "resources:\n- a.yaml\n" + e},
			"add to an empty list":             {"resources:\n", true, "resources:\n" + e},
			"add past a comment":               {"resources: # the files\n# the base\n- a.yaml\n", true, "resources: # the files\n# the base\n- a.yaml\n" + e},
			"add with no resources":            {"kind: Kustomization\n", true, "kind: Kustomization\nresources:\n" + e},
			"remove with no resources":         {"kind: Kustomization\n", false, "kind: Kustomization\n"},
			"add to a flow list, refused":      {"resources: [a.yaml]\n", true, ""},
			"remove from a flow list, refused": {"resources: [a.yaml]\n", false, ""},
		} {
			t.Run(name, func(t *testing.T) {
				got, err := childWalkListed(tc.in, childWalkEntry, tc.add)
				if tc.want == "" {
					if err == nil || !strings.Contains(err.Error(), "not a block list") {
						t.Fatalf("childWalkListed(%q) = %q, %v, want an error", tc.in, got, err)
					}
					return
				}
				if err != nil || got != tc.want {
					t.Fatalf("childWalkListed(%q, %v) = %q, %v, want %q", tc.in, tc.add, got, err, tc.want)
				}
			})
		}
	})
}
