package suite

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/api"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// migIntentFQDN is the Sovereign of the fake: it names the intent folder.
const migIntentFQDN = "t1.omani.works"

// migIntentFlavors are the flavors the fake Sovereign knows, in the order its
// refusal names them.
var migIntentFlavors = []any{"c1.small", "c2.large"}

// migIntentFakeKinds are the kinds the fake routes write, by route segment.
var migIntentFakeKinds = map[string]struct{ kind, plural, res string }{
	"source-providers": {"SourceProvider", "sourceproviders", "sourceprovider.migration.openova.io"},
	"storage-maps":     {"StorageMap", "storagemaps", "storagemap.migration.openova.io"},
	"network-maps":     {"NetworkMap", "networkmaps", "networkmap.migration.openova.io"},
	"plans":            {"MigrationPlan", "migrationplans", "migrationplan.migration.openova.io"},
	"migrations":       {"Migration", "migrations", "migration.migration.openova.io"},
}

// migIntentCurl is the one shape of the Gitea calls the fake answers: a read
// of the raw file or of its contents record of branch main, or the removal of
// a file with the request in $2.
var migIntentCurl = regexp.MustCompile(`^curl -sS -w '\\n%\{http_code\}'( -X DELETE)? -H "Authorization: token \$CATALYST_GITEA_TOKEN"( -H "Content-Type: application/json" --data "\$2")? "\$CATALYST_GITEA_URL/api/v1/repos/openova/sovereign-regions/(raw|contents)/\$1(\?ref=main)?"$`)

// migIntentPending is one reconcile of Flux that is due: it applies the file
// at path, or prunes the object when the file is gone.
type migIntentPending struct {
	at                  time.Time
	path, res, name, op string
}

// migIntentFake is the console API, the fleet repository and Flux of a
// Sovereign around the fake cluster. The routes commit a file per write; Flux
// applies the file three minutes later and prunes the object of a removed
// file. Its knobs are the faults of the scenarios.
type migIntentFake struct {
	c        *migrationCluster
	mu       sync.Mutex
	files    map[string]obj // path -> the document in Git
	pending  []migIntentPending
	n        int
	requests []string       // "METHOD <path after the routes>"
	bodies   map[string]obj // "PUT <route>", "POST start", "POST cutover", "POST cancel" -> the last body
	commits  []string       // "Kind name change op"
	startNow time.Time
	removals []obj // the requests that removed a file through Gitea

	noAPI, noBase, noRegions, noFQDN bool
	refusalStatus                    int    // the status of the refusal of an unknown flavor, 422 when 0
	refusal                          string // the body of that refusal, when set
	acceptUnknown                    bool
	abort                            string // the first call of this prefix loses its answer
	abortAfter                       bool   // that call is committed first
	reuse, mismatch, noHeader        bool
	nonJSON, noFile                  bool
	mangle                           func(kind, op string, doc obj) // changes the file a write commits
	mangleLive                       func(kind, op string, doc obj) // changes what Flux applies
	noApply                          string                         // "all" or the op whose commit Flux never applies
	ignoreCutover, shiftCutover      bool
	startStatus                      int // the start route answers this, when set
	deleteStatus                     int // the DELETE routes answer this, when set
	contentsStatus                   int // Gitea answers a contents read with this, when set
	noSHA                            bool
	removeStatus                     int // Gitea answers a removal with this, when set
	garbage, bare, execFails         bool
	fileText                         string // Gitea serves this as every file, when set
	keepLive                         string // Flux never prunes objects of this resource
	cancelPhase                      string // "" Canceled, "Failed", "Running", or "ignored"
	noCanceledReady                  bool
}

func newMigIntentFake() *migIntentFake {
	c := newMigrationCluster()
	// A clock off UTC and off the second: the cutover times are UTC and whole
	// seconds.
	c.now = time.Date(2026, 12, 19, 12, 0, 0, 500_000_000, time.FixedZone("GST", 4*3600))
	return &migIntentFake{c: c, files: map[string]obj{}, bodies: map[string]obj{}}
}

func (f *migIntentFake) path(plural, name string) string {
	return "clusters/" + migIntentFQDN + "/intent/migration/" + plural + "/" + name + ".yaml"
}

// base is the name all objects of the run start with.
func (f *migIntentFake) base() string {
	for _, call := range f.requests {
		if name, ok := strings.CutPrefix(call, "PUT source-providers/"); ok {
			return strings.TrimSuffix(name, "-source")
		}
	}
	return "<none>"
}

func (f *migIntentFake) env() migrationEnv {
	e := f.c.env()
	sleep := e.sleep
	e.kubectl = f.kubectl
	e.now = func() time.Time {
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.c.now
	}
	e.sleep = func(ctx context.Context, d time.Duration) error {
		f.mu.Lock()
		defer f.mu.Unlock()
		return sleep(ctx, d)
	}
	return e
}

// run runs the check against the fake and then the clean-ups it registered.
func (f *migIntentFake) run(t *testing.T) *runner {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	atEnd = nil
	cc := &CheckContext{RepoRoot: migrationRepo, API: api.New(srv.URL, "s")}
	if f.noBase {
		cc.API = api.New("", "s")
	}
	if f.noAPI {
		cc.API = nil
	}
	var before []*Step
	if !f.noFQDN {
		before = append(before, &Step{Journey: "D0", ID: "D0.1", Status: Pass, Evidence: Evidence{"sovereignFQDN": migIntentFQDN}})
	}
	check := migrationIntentCheck{env: f.env()}
	var r *runner
	if f.noRegions {
		t.Setenv(fakeKubectlEnv, "none")
		r = &runner{out: io.Discard, run: &Run{Mode: "run", Steps: before}}
		r.runChecks(context.Background(), &Manifest{Checks: []ManifestCheck{entry(check.ID(), StateExpectedFail)}}, []Check{check}, cc, true)
	} else {
		r = runCheck(t, "none", check, cc, before...)
	}
	r.runAtEnd(context.Background())
	return r
}

// ids are the ids of the steps of the check, in the order they ran.
func migIntentIDs(r *runner) []string {
	var out []string
	for _, s := range r.run.Steps {
		if strings.HasPrefix(s.ID, migrationIntentID+".") {
			out = append(out, strings.TrimPrefix(s.ID, migrationIntentID+"."))
		}
	}
	return out
}

func (f *migIntentFake) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	rest, ok := strings.CutPrefix(req.URL.Path, "/api/v1/migration/")
	if !ok {
		http.NotFound(w, req)
		return
	}
	call := req.Method + " " + rest
	f.requests = append(f.requests, call)
	var body obj
	if raw, _ := io.ReadAll(req.Body); len(raw) > 0 {
		if err := json.Unmarshal(raw, &body); err != nil {
			http.Error(w, `{"error":"bad-json"}`, http.StatusBadRequest)
			return
		}
	}
	lost := f.abort != "" && strings.HasPrefix(call, f.abort)
	if lost && !f.abortAfter {
		f.abort = ""
		panic(http.ErrAbortHandler)
	}
	status, out := f.route(req.Method, strings.Split(rest, "/"), body, w.Header())
	if lost {
		f.abort = ""
		panic(http.ErrAbortHandler)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(out))
}

// route answers one call of the migration routes.
func (f *migIntentFake) route(method string, seg []string, body obj, h http.Header) (int, string) {
	switch {
	case method == http.MethodPut && len(seg) == 2 && seg[0] != "migrations":
		if _, ok := migIntentFakeKinds[seg[0]]; !ok {
			return http.StatusNotFound, `{"error":"no-route"}`
		}
		f.bodies["PUT "+seg[0]] = body
		if unknown := migIntentUnknown(body); seg[0] == "plans" && len(unknown) > 0 && !f.acceptUnknown {
			out, _ := json.Marshal(obj{"error": "flavor-unknown", "unknown": unknown, "flavors": migIntentFlavors})
			return cmp.Or(f.refusalStatus, http.StatusUnprocessableEntity), nonEmpty(f.refusal, string(out))
		}
		return f.commit(h, seg[0], seg[1], body, "put")
	case method == http.MethodPost && len(seg) == 3 && seg[0] == "plans" && seg[2] == "migrations":
		f.bodies["POST start"] = body
		if f.startStatus != 0 {
			return f.startStatus, `{"error":"boom"}`
		}
		if _, ok := f.files[f.path("migrationplans", seg[1])]; !ok {
			return http.StatusNotFound, `{"error":"plan-not-found"}`
		}
		f.startNow = f.c.now
		name, _ := body["name"].(string)
		cutover, _ := body["cutover"].(string)
		if t, err := time.Parse(time.RFC3339, cutover); err == nil && f.shiftCutover {
			cutover = t.Add(time.Hour).Format(time.RFC3339)
		}
		return f.commit(h, "migrations", name, obj{"plan": seg[1], "vms": body["vms"], "cutover": cutover}, "start")
	case method == http.MethodPost && len(seg) == 3 && seg[0] == "migrations" && (seg[2] == "cutover" || seg[2] == "cancel"):
		f.bodies["POST "+seg[2]] = body
		doc, ok := f.files[f.path("migrations", seg[1])]
		if !ok {
			return http.StatusNotFound, `{"error":"migration-not-found"}`
		}
		spec := obj{}
		old, _ := doc["spec"].(obj)
		for k, v := range old {
			spec[k] = v
		}
		switch {
		case seg[2] == "cancel":
			spec["cancel"] = body["vms"]
		case !f.ignoreCutover:
			spec["cutover"] = body["at"]
		}
		return f.commit(h, "migrations", seg[1], spec, seg[2])
	case method == http.MethodDelete && len(seg) == 2 && seg[0] != "migrations":
		k, ok := migIntentFakeKinds[seg[0]]
		if !ok {
			return http.StatusNotFound, `{"error":"no-route"}`
		}
		path := f.path(k.plural, seg[1])
		if _, ok := f.files[path]; !ok {
			return http.StatusNotFound, `{"error":"not-found"}`
		}
		if f.deleteStatus != 0 {
			return f.deleteStatus, `{"error":"boom"}`
		}
		delete(f.files, path)
		f.reconcile(path, k.res, seg[1], "delete")
		return http.StatusAccepted, `{}`
	}
	return http.StatusMethodNotAllowed, `{"error":"no-route"}`
}

// migIntentUnknown are the flavors of a plan the fake does not know.
func migIntentUnknown(plan obj) []string {
	var out []string
	for _, vm := range kube.Object(plan).Objects("vms") {
		if flavor := vm.Str("flavor"); !slices.Contains(migIntentFlavors, any(flavor)) {
			out = append(out, flavor)
		}
	}
	return out
}

// commit writes the object of a route to Git as a change of its own.
func (f *migIntentFake) commit(h http.Header, route, name string, spec obj, op string) (int, string) {
	k := migIntentFakeKinds[route]
	f.n++
	change := fmt.Sprintf("chg-%d", f.n)
	if f.reuse {
		change = "chg-1"
	}
	doc := obj{"apiVersion": "migration.openova.io/v1alpha1", "kind": k.kind,
		"metadata": obj{"name": name, "namespace": "vm-migration-system", "annotations": obj{"catalyst.openova.io/change-id": change}},
		"spec":     spec}
	if f.mangle != nil {
		f.mangle(k.kind, op, doc)
	}
	path := f.path(k.plural, name)
	if !f.noFile {
		f.files[path] = doc
	}
	f.commits = append(f.commits, k.kind+" "+name+" "+change+" "+op)
	if f.noApply != "all" && f.noApply != op {
		f.reconcile(path, k.res, name, op)
	}
	if !f.noHeader {
		h.Set("Catalyst-Change-Id", change)
	}
	switch {
	case f.nonJSON:
		return http.StatusAccepted, "accepted"
	case f.mismatch:
		return http.StatusAccepted, `{"changeId":"chg-0"}`
	}
	return http.StatusAccepted, `{"changeId":"` + change + `"}`
}

// reconcile is a run of Flux three minutes from now.
func (f *migIntentFake) reconcile(path, res, name, op string) {
	f.pending = append(f.pending, migIntentPending{at: f.c.now.Add(3 * time.Minute), path: path, res: res, name: name, op: op})
}

// flush runs the reconciles that are due: the file in Git as it is then.
func (f *migIntentFake) flush() {
	keep := f.pending[:0]
	for _, p := range f.pending {
		if p.at.After(f.c.now) {
			keep = append(keep, p)
			continue
		}
		doc, ok := f.files[p.path]
		if !ok {
			if p.res != f.keepLive {
				delete(f.c.objects, migrationKey(p.res, "vm-migration-system", p.name))
			}
			continue
		}
		raw, _ := json.Marshal(doc)
		if f.mangleLive != nil {
			var live obj
			_ = json.Unmarshal(raw, &live)
			f.mangleLive(kube.Object(live).Str("kind"), p.op, live)
			raw, _ = json.Marshal(live)
		}
		f.c.write("apply", string(raw))
	}
	f.pending = keep
}

func (f *migIntentFake) kubectl(r kube.Region, ctx context.Context, stdin io.Reader, args ...string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.flush()
	fail := func(msg string) ([]byte, error) {
		return nil, fmt.Errorf("[%s] kubectl %s: exit status 1: %s", r.ID, strings.Join(args, " "), msg)
	}
	switch {
	case len(args) >= 10 && strings.Join(args[:7], " ") == "-n catalyst-system exec deploy/catalyst-api -- sh -c" && args[8] == "sh":
		f.c.calls = append(f.c.calls, strings.Join(args, " "))
		switch {
		case f.execFails:
			return fail("error: unable to upgrade connection: container not found")
		case f.garbage:
			return []byte("oops"), nil
		}
		return []byte(f.gitea(args[7], args[9:])), nil
	case strings.Join(args, " ") == "create --dry-run=client -o json -f -":
		if stdin == nil {
			return fail("error: no objects passed to create")
		}
		raw, err := io.ReadAll(stdin)
		if err != nil {
			return nil, err
		}
		if !json.Valid(raw) {
			return fail("error: error parsing STDIN: invalid YAML")
		}
		return raw, nil
	case len(args) == 7 && strings.Join(args[:4], " ") == "-n vm-migration-system get migration.migration.openova.io" && args[5] == "-o":
		if o, ok := f.c.objects[migrationKey(args[3], args[1], args[4])]; ok {
			f.control(o)
			return json.Marshal(o)
		}
	}
	return f.c.kubectl(r, ctx, stdin, args...)
}

// control is the vm-migration controller on a Migration: it runs the machine,
// and stops it when the Migration names it in spec.cancel.
func (f *migIntentFake) control(o obj) {
	spec, _ := o["spec"].(obj)
	status := obj{"phase": "Running", "vms": []any{obj{"id": "debian-12", "phase": "Copying"}}}
	if cancel, _ := spec["cancel"].([]any); slices.Contains(cancel, any("debian-12")) && f.cancelPhase != "ignored" {
		phase, ready := nonEmpty(f.cancelPhase, "Canceled"), "True"
		if f.noCanceledReady {
			ready = "False"
		}
		status = obj{"phase": phase, "vms": []any{obj{"id": "debian-12", "phase": phase}}, "conditions": kubeConditions("Ready", ready)}
	}
	o["status"] = status
}

// gitea answers one curl call of catalyst-api to the fleet repository, with
// the answer, a line break and the HTTP status, as curl prints them.
func (f *migIntentFake) gitea(script string, args []string) string {
	m := migIntentCurl.FindStringSubmatch(script)
	if m == nil || len(args) == 0 {
		return "the fake Gitea has no answer\n400"
	}
	del, data, endpoint, ref, path := m[1] != "", m[2] != "", m[3], m[4] != "", args[0]
	_, exists := f.files[path]
	switch {
	case !del && !data && endpoint == "raw" && ref && len(args) == 1:
		switch {
		case f.bare:
			return "200"
		case !exists:
			return "Not found\n404"
		case f.fileText != "":
			return f.fileText + "\n200"
		}
		raw, _ := json.Marshal(f.files[path])
		return string(raw) + "\n200"
	case !del && !data && endpoint == "contents" && ref && len(args) == 1:
		switch {
		case f.contentsStatus != 0:
			return fmt.Sprintf("{\"message\":\"boom\"}\n%d", f.contentsStatus)
		case !exists:
			return "{\"message\":\"Not Found\"}\n404"
		case f.noSHA:
			return "{\"path\":\"" + path + "\"}\n200"
		}
		return "{\"path\":\"" + path + "\",\"sha\":\"abc123\"}\n200"
	case del && data && endpoint == "contents" && !ref && len(args) == 2:
		var req obj
		if err := json.Unmarshal([]byte(args[1]), &req); err != nil {
			return "{\"message\":\"bad request\"}\n400"
		}
		f.removals = append(f.removals, req)
		switch {
		case f.removeStatus != 0:
			return fmt.Sprintf("{\"message\":\"boom\"}\n%d", f.removeStatus)
		case !exists:
			return "{\"message\":\"Not Found\"}\n404"
		case req["sha"] != "abc123" || req["branch"] != "main":
			return "{\"message\":\"sha does not match\"}\n422"
		}
		delete(f.files, path)
		f.reconcile(path, "migration.migration.openova.io", strings.TrimSuffix(path[strings.LastIndex(path, "/")+1:], ".yaml"), "delete")
		return "{\"commit\":{\"sha\":\"def456\"}}\n200"
	}
	return "the fake Gitea has no answer\n400"
}

func migIntentJSON(v any) string {
	raw, _ := json.Marshal(v)
	return string(raw)
}

func TestMigrationIntent_TheRoutesWriteTheIntentFluxAppliesItAndTheEndRemovesIt(t *testing.T) {
	f := newMigIntentFake()
	r := f.run(t)
	if failed := failedSteps(r); len(failed) != 0 {
		t.Fatalf("failed steps: %v", failed)
	}
	b := f.base()
	if len(b) <= len("mig-g09-") || !strings.HasPrefix(b, "mig-g09-") {
		t.Fatalf("the objects are named after %q; want a name of the run after mig-g09-", b)
	}
	wantIDs := []string{"1", "2", "3", "4", "5", "6", "7",
		"end-" + b + "-run", "end-" + b + "-plan", "end-" + b + "-network", "end-" + b + "-storage", "end-" + b + "-source",
		"end-gone", "end-pool", "end-bp-vm-migration", "end-bp-vm-migration-kinds"}
	if got := migIntentIDs(r); !slices.Equal(got, wantIDs) {
		t.Errorf("steps %v; want %v", got, wantIDs)
	}
	wantRequests := []string{
		"PUT source-providers/" + b + "-source", "PUT storage-maps/" + b + "-storage", "PUT network-maps/" + b + "-network",
		"PUT plans/" + b + "-plan", "PUT plans/" + b + "-plan", "POST plans/" + b + "-plan/migrations",
		"POST migrations/" + b + "-run/cutover", "POST migrations/" + b + "-run/cancel",
		"DELETE plans/" + b + "-plan", "DELETE network-maps/" + b + "-network", "DELETE storage-maps/" + b + "-storage",
		"DELETE source-providers/" + b + "-source",
	}
	if !slices.Equal(f.requests, wantRequests) {
		t.Errorf("requests %v; want %v", f.requests, wantRequests)
	}
	wantCommits := []string{
		"SourceProvider " + b + "-source chg-1 put", "StorageMap " + b + "-storage chg-2 put", "NetworkMap " + b + "-network chg-3 put",
		"MigrationPlan " + b + "-plan chg-4 put", "Migration " + b + "-run chg-5 start", "Migration " + b + "-run chg-6 cutover",
		"Migration " + b + "-run chg-7 cancel",
	}
	if !slices.Equal(f.commits, wantCommits) {
		t.Errorf("commits %v; want %v", f.commits, wantCommits)
	}
	start := f.startNow.UTC().Add(30 * 24 * time.Hour).Truncate(time.Second)
	source := obj{"id": "image", "name": "image"}
	for key, want := range map[string]obj{
		"PUT source-providers": {"type": "image"},
		"PUT storage-maps": {"provider": b + "-source", "map": []any{obj{"source": source,
			"destination": obj{"storageClass": "local-path"}}}},
		"PUT network-maps": {"provider": b + "-source", "map": []any{obj{"source": source,
			"destination": obj{"type": "subnet", "subnetId": "local", "cidr": "10.0.0.0/24"}}}},
		"PUT plans": {"provider": b + "-source", "type": "cold",
			"target": obj{"route": "cloud-server", "region": "region-b", "organization": "acceptance"},
			"map":    obj{"network": b + "-network", "storage": b + "-storage"},
			"vms": []any{obj{"id": "debian-12", "name": "debian-12", "flavor": "c1.small",
				"disks": []any{obj{"url": migrationDiskURL, "sha256": migrationDiskSHA256}}}}},
		"POST start":   {"name": b + "-run", "vms": []any{"debian-12"}, "cutover": start.Format(time.RFC3339)},
		"POST cutover": {"at": start.Add(24 * time.Hour).Format(time.RFC3339)},
		"POST cancel":  {"vms": []any{"debian-12"}},
	} {
		if got := migIntentJSON(f.bodies[key]); got != migIntentJSON(want) {
			t.Errorf("%s sent %s; want %s", key, got, migIntentJSON(want))
		}
	}
	wantRemovals := []obj{{"sha": "abc123", "branch": "main", "message": "test: remove Migration " + b + "-run of check MIG-G09"}}
	if migIntentJSON(f.removals) != migIntentJSON(wantRemovals) {
		t.Errorf("removals through Gitea %s; want %s", migIntentJSON(f.removals), migIntentJSON(wantRemovals))
	}
	if len(f.files) != 0 {
		t.Errorf("files left in Git: %v", migIntentJSON(f.files))
	}
	if left := f.c.leftBehind(); len(left) != 0 {
		t.Errorf("objects left in the cluster: %v", left)
	}
}

func TestMigrationIntent_AFaultFailsTheStepItBreaksAndTheEndStillRemovesTheRun(t *testing.T) {
	plan := func(set func(spec obj)) func(*migIntentFake) {
		return func(f *migIntentFake) {
			f.mangle = func(kind, op string, doc obj) {
				if kind == "MigrationPlan" && op == "put" {
					set(doc["spec"].(obj))
				}
			}
		}
	}
	provider := func(set func(doc obj)) func(*migIntentFake) {
		return func(f *migIntentFake) {
			f.mangle = func(kind, op string, doc obj) {
				if kind == "SourceProvider" {
					set(doc)
				}
			}
		}
	}
	refusal := func(body string) func(*migIntentFake) { return func(f *migIntentFake) { f.refusal = body } }
	const run = "clusters/t1.omani.works/intent/migration/migrations/{b}-run.yaml"
	for _, tc := range []struct {
		name  string
		set   func(f *migIntentFake)
		want  map[string]string // step -> a text of its error, or PASS
		quiet bool              // the check calls nothing
		noEnd bool              // the run wrote nothing, so no end-gone step
		dirty bool              // the end cannot remove all
	}{
		{name: "no console API", set: func(f *migIntentFake) { f.noAPI = true }, quiet: true, noEnd: true,
			want: map[string]string{"1": "the check needs the console API: its routes write the intent"}},
		{name: "a console API without a base", set: func(f *migIntentFake) { f.noBase = true }, quiet: true, noEnd: true,
			want: map[string]string{"1": "the check needs the console API"}},
		{name: "no region", set: func(f *migIntentFake) { f.noRegions = true }, quiet: true, noEnd: true,
			want: map[string]string{"1": "the check needs one region"}},
		{name: "no FQDN", set: func(f *migIntentFake) { f.noFQDN = true }, quiet: true, noEnd: true,
			want: map[string]string{"1": "the check needs the Sovereign's FQDN from step D0.1: it names the intent folder"}},
		{name: "a cluster that answers nothing", set: func(f *migIntentFake) { f.c.broken = "connection refused" }, noEnd: true,
			want: map[string]string{"1": "connection refused"}},
		{name: "no storage class", noEnd: true, set: func(f *migIntentFake) {
			f.c.fault = func(call string) string {
				if strings.HasPrefix(call, "get storageclass") {
					return "storageclasses is forbidden"
				}
				return ""
			}
		}, want: map[string]string{"2": "storageclasses is forbidden"}},
		{name: "no node network", noEnd: true, set: func(f *migIntentFake) {
			seen := false
			f.c.fault = func(call string) string {
				seen = seen || strings.HasPrefix(call, "get storageclass")
				if seen && strings.HasPrefix(call, "get node") {
					return "nodes is forbidden"
				}
				return ""
			}
		}, want: map[string]string{"2": "nodes is forbidden"}},
		{name: "a refusal of another status", set: func(f *migIntentFake) { f.refusalStatus = http.StatusBadRequest },
			want: map[string]string{"3": "a plan of flavor gate.no-such-flavor.1: HTTP 400, want 422 flavor-unknown", "end-{b}-plan": "PASS"}},
		{name: "a refusal that is not JSON", set: refusal("flavor unknown"),
			want: map[string]string{"3": "the refusal of flavor gate.no-such-flavor.1: decode 422 body"}},
		{name: "a refusal of another error", set: refusal(`{"error":"bad-request","unknown":["gate.no-such-flavor.1"],"flavors":["c1.small"]}`),
			want: map[string]string{"3": `is refused as "bad-request" of [gate.no-such-flavor.1]; want flavor-unknown of it`}},
		{name: "a refusal of no unknown flavor", set: refusal(`{"error":"flavor-unknown","unknown":["c3.huge"],"flavors":["c1.small"]}`),
			want: map[string]string{"3": `is refused as "flavor-unknown" of [c3.huge]`}},
		{name: "a refusal that names no known flavor", set: refusal(`{"error":"flavor-unknown","unknown":["gate.no-such-flavor.1"],"flavors":[]}`),
			want: map[string]string{"3": "the refusal names no flavor the Sovereign knows"}},
		{name: "a refusal that lists the flavor as known", set: refusal(`{"error":"flavor-unknown","unknown":["gate.no-such-flavor.1"],"flavors":["gate.no-such-flavor.1","c1.small"]}`),
			want: map[string]string{"3": "the refusal lists flavor gate.no-such-flavor.1 as known"}},
		{name: "an unknown flavor accepted", set: func(f *migIntentFake) { f.acceptUnknown = true },
			want: map[string]string{"3": "HTTP 202, want 422", "end-{b}-plan": "PASS"}},
		{name: "an answer lost before the write", set: func(f *migIntentFake) { f.abort = "PUT source-providers/" },
			want: map[string]string{"2": "PUT /api/v1/migration/source-providers/{b}-source: ", "end-{b}-source": "PASS"}},
		{name: "an answer lost after the write", set: func(f *migIntentFake) { f.abort, f.abortAfter = "PUT source-providers/", true },
			want: map[string]string{"2": "PUT /api/v1/migration/source-providers/{b}-source: ", "end-{b}-source": "PASS"}},
		{name: "a change of an earlier write", set: func(f *migIntentFake) { f.reuse = true },
			want: map[string]string{"2": "StorageMap {b}-storage: change chg-1 is the one of an earlier write"}},
		{name: "a body of another change", set: func(f *migIntentFake) { f.mismatch = true },
			want: map[string]string{"2": `SourceProvider {b}-source: the body names change "chg-0", the header "chg-1"`}},
		{name: "no change header", set: func(f *migIntentFake) { f.noHeader = true },
			want: map[string]string{"2": "SourceProvider {b}-source: the answer carries no Catalyst-Change-Id"}},
		{name: "an answer that is not JSON", set: func(f *migIntentFake) { f.nonJSON = true },
			want: map[string]string{"2": "SourceProvider {b}-source: decode 202 body"}},
		{name: "no file in Git", set: func(f *migIntentFake) { f.noFile = true },
			want: map[string]string{"4": "the fleet repository answers HTTP 404 for clusters/t1.omani.works/intent/migration/sourceproviders/{b}-source.yaml; want 200"}},
		{name: "a file of another kind", set: provider(func(doc obj) { doc["kind"] = "StorageMap" }),
			want: map[string]string{"4": `sourceproviders/{b}-source.yaml holds StorageMap vm-migration-system/{b}-source of change "chg-1"; want SourceProvider vm-migration-system/{b}-source of change chg-1`}},
		{name: "a file of another namespace", set: provider(func(doc obj) { doc["metadata"].(obj)["namespace"] = "default" }),
			want: map[string]string{"4": "holds SourceProvider default/{b}-source of change"}},
		{name: "a file of another name", set: provider(func(doc obj) { doc["metadata"].(obj)["name"] = "other" }),
			want: map[string]string{"4": "holds SourceProvider vm-migration-system/other of change"}},
		{name: "a file of another change", set: provider(func(doc obj) {
			doc["metadata"].(obj)["annotations"] = obj{"catalyst.openova.io/change-id": "chg-0"}
		}), want: map[string]string{"4": `of change "chg-0"; want SourceProvider vm-migration-system/{b}-source of change chg-1`}},
		{name: "a plan of another flavor", set: plan(func(spec obj) { spec["vms"].([]any)[0].(obj)["flavor"] = "c2.large" }),
			want: map[string]string{"4": "the plan in Git does not hold one machine of flavor c1.small"}},
		{name: "a plan of two machines", set: plan(func(spec obj) { spec["vms"] = append(spec["vms"].([]any), spec["vms"].([]any)[0]) }),
			want: map[string]string{"4": "the plan in Git does not hold one machine of flavor c1.small"}},
		{name: "a file that is not YAML", set: func(f *migIntentFake) { f.fileText = "kind: [" },
			want: map[string]string{"4": "decode clusters/t1.omani.works/intent/migration/sourceproviders/{b}-source.yaml: "}},
		{name: "a file that is a list", set: func(f *migIntentFake) { f.fileText = "[1]" },
			want: map[string]string{"4": "decode clusters/t1.omani.works/intent/migration/sourceproviders/{b}-source.yaml: json: cannot unmarshal array"}},
		{name: "a read that prints only the status", set: func(f *migIntentFake) { f.bare = true },
			want: map[string]string{"4": "sourceproviders/{b}-source.yaml: [region-a] kubectl create --dry-run=client -o json -f -: exit status 1: error: no objects passed to create"}},
		{name: "a plan that is not Ready", set: func(f *migIntentFake) { f.c.notReady = "migrationplan.migration.openova.io" },
			want: map[string]string{"4": "MigrationPlan {b}-plan Ready: not reached within 2m0s; last state: Ready=False DatastoreNotFound: no datastore image"}},
		{name: "Flux applies nothing", set: func(f *migIntentFake) { f.noApply = "all" },
			want: map[string]string{"4": "SourceProvider {b}-source of change chg-1 applied: not reached within 12m0s; last state: absent"}},
		{name: "the cluster holds no change", set: func(f *migIntentFake) {
			f.mangleLive = func(kind, _ string, doc obj) {
				if kind == "SourceProvider" {
					delete(doc["metadata"].(obj), "annotations")
				}
			}
		}, want: map[string]string{"4": "SourceProvider {b}-source of change chg-1 applied: not reached within 12m0s; last state: the cluster holds change none"}},
		{name: "the start is refused", set: func(f *migIntentFake) { f.startStatus = http.StatusInternalServerError },
			want: map[string]string{"5": "Migration {b}-run: HTTP 500, want 202", "end-{b}-run": "PASS"}},
		{name: "a Migration of another plan", set: func(f *migIntentFake) {
			f.mangle = func(kind, op string, doc obj) {
				if op == "start" {
					doc["spec"].(obj)["plan"] = "other-plan"
				}
			}
		}, want: map[string]string{"5": `the Migration in Git runs plan "other-plan"; want {b}-plan`}},
		{name: "the start shifts the cutover", set: func(f *migIntentFake) { f.shiftCutover = true },
			want: map[string]string{"5": "the Migration in Git: spec.cutover is"}},
		{name: "Flux does not apply the start", set: func(f *migIntentFake) { f.noApply = "start" },
			want: map[string]string{"5": "Migration {b}-run of change chg-5 applied: not reached within 12m0s; last state: absent"}},
		{name: "the cutover route keeps the old time", set: func(f *migIntentFake) { f.ignoreCutover = true },
			want: map[string]string{"6": "the Migration in Git: spec.cutover is"}},
		{name: "Flux does not apply the cutover", set: func(f *migIntentFake) { f.noApply = "cutover" },
			want: map[string]string{"6": "Migration {b}-run of change chg-6 applied: not reached within 12m0s; last state: the cluster holds change chg-5"}},
		{name: "the cluster holds another cutover", set: func(f *migIntentFake) {
			f.mangleLive = func(_, op string, doc obj) {
				if op == "cutover" {
					doc["spec"].(obj)["cutover"] = "2027-01-01T00:00:00Z"
				}
			}
		}, want: map[string]string{"6": `the Migration in the cluster: spec.cutover is "2027-01-01T00:00:00Z"`}},
		{name: "Flux does not apply the cancel", set: func(f *migIntentFake) { f.noApply = "cancel" },
			want: map[string]string{"7": "Migration {b}-run of change chg-7 applied: not reached within 12m0s; last state: the cluster holds change chg-6"}},
		{name: "the controller ignores the cancel", set: func(f *migIntentFake) { f.cancelPhase = "ignored" },
			want: map[string]string{"7": "Migration {b}-run Canceled and Ready: not reached within 5m0s; last state: phase=Running"}},
		{name: "a canceled Migration that is not Ready", set: func(f *migIntentFake) { f.noCanceledReady = true },
			want: map[string]string{"7": "Canceled and Ready: not reached within 5m0s; last state: phase=Canceled"}},
		{name: "a Ready Migration that keeps running", set: func(f *migIntentFake) { f.cancelPhase = "Running" },
			want: map[string]string{"7": "Migration {b}-run Canceled and Ready: not reached within 5m0s; last state: phase=Running"}},
		{name: "a Migration that fails instead", set: func(f *migIntentFake) { f.cancelPhase = "Failed" },
			want: map[string]string{"7": "Migration {b}-run Canceled and Ready: phase=Failed"}},
		{name: "catalyst-api prints no status", set: func(f *migIntentFake) { f.garbage = true },
			want: map[string]string{"4": `the fleet repository printed no HTTP status: "oops"`}},
		{name: "no exec into catalyst-api", set: func(f *migIntentFake) { f.execFails = true },
			want: map[string]string{"4": "the fleet repository through catalyst-api: [region-a] kubectl -n catalyst-system exec deploy/catalyst-api"}},
		{name: "a DELETE route that fails", set: func(f *migIntentFake) { f.deleteStatus = http.StatusInternalServerError }, dirty: true,
			want: map[string]string{"end-{b}-plan": "DELETE plans {b}-plan: HTTP 500, want 202 or 404"}},
		{name: "a contents read that fails", set: func(f *migIntentFake) { f.contentsStatus = http.StatusInternalServerError }, dirty: true,
			want: map[string]string{"end-{b}-run": "the fleet repository answers HTTP 500 for " + run + "; want 200 or 404"}},
		{name: "a contents record without a sha", set: func(f *migIntentFake) { f.noSHA = true }, dirty: true,
			want: map[string]string{"end-{b}-run": "the record of " + run + " carries no blob sha"}},
		{name: "a removal that fails", set: func(f *migIntentFake) { f.removeStatus = http.StatusInternalServerError }, dirty: true,
			want: map[string]string{"end-{b}-run": "removing " + run + ": HTTP 500, want 200"}},
		{name: "a removal of a file already gone", set: func(f *migIntentFake) { f.removeStatus = http.StatusNotFound }, dirty: true,
			want: map[string]string{"end-{b}-run": "PASS"}},
		{name: "an object Flux never prunes", set: func(f *migIntentFake) { f.keepLive = "migration.migration.openova.io" }, dirty: true,
			want: map[string]string{"end-gone": "the objects of this run pruned: not reached within 12m0s; last state: Migration {b}-run is still there"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newMigIntentFake()
			tc.set(f)
			r := f.run(t)
			steps, b := migrationSteps(r), f.base()
			for step, want := range tc.want {
				step, want = strings.ReplaceAll(step, "{b}", b), strings.ReplaceAll(want, "{b}", b)
				got, ran := steps[migrationIntentID+"."+step]
				switch {
				case want == "PASS" && got != "PASS":
					t.Errorf("step %s: %q (ran %v); want PASS", step, got, ran)
				case want != "PASS" && (!strings.HasPrefix(got, "FAIL: ") || !strings.Contains(got, want)):
					t.Errorf("step %s: %q (ran %v); want a failure naming %q", step, got, ran, want)
				}
				if n, err := strconv.Atoi(step); err == nil && want != "PASS" {
					if next, ran := steps[migrationIntentID+"."+strconv.Itoa(n+1)]; ran {
						t.Errorf("step %d ran after step %d failed: %s", n+1, n, next)
					}
				}
			}
			if _, ran := steps[migrationIntentID+".end-gone"]; ran == tc.noEnd {
				t.Errorf("step end-gone ran: %v; want %v", ran, !tc.noEnd)
			}
			if tc.quiet && (len(f.requests) != 0 || len(f.c.calls) != 0) {
				t.Errorf("the check called %v and kubectl %v; want nothing", f.requests, f.c.calls)
			}
			if tc.dirty {
				return
			}
			var ends []string
			for id, s := range steps {
				if strings.Contains(id, ".end-") && s != "PASS" {
					ends = append(ends, id+" "+s)
				}
			}
			sort.Strings(ends)
			if len(ends) != 0 {
				t.Errorf("the end failed: %v", ends)
			}
			if len(f.files) != 0 {
				t.Errorf("files left in Git: %s", migIntentJSON(f.files))
			}
			if left := f.c.leftBehind(); len(left) != 0 {
				t.Errorf("objects left in the cluster: %v", left)
			}
		})
	}
}
