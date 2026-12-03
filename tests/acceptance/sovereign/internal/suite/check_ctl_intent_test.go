package suite

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/api"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// intentAPI answers the routes the checks of batch A call, as catalyst-api
// does after CTL-162: each write answers with a new change identifier.
type intentAPI struct {
	mu        sync.Mutex
	calls     []string
	noChange  bool // the create answers no Catalyst-Change-Id
	reconcile int  // the status of the reconcile route; 0 is 200
}

func (f *intentAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, r.Method+" "+r.URL.RequestURI())
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/catalyst/v1/apps/instances":
		if !f.noChange {
			w.Header().Set("Catalyst-Change-Id", "CREATE")
		}
		w.WriteHeader(http.StatusCreated)
	case r.Method == http.MethodPut:
		w.Header().Set("Catalyst-Change-Id", "EDIT")
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/reconcile") && f.reconcile != 0:
		w.WriteHeader(f.reconcile)
	}
	_, _ = w.Write([]byte(`{}`))
}

// intentKubectl plays kubectl: the live object has spec live, the file in
// Git decodes to spec file, and a server-side dry run applies defaults to a
// new name and merges into the live object an existing one, as the API server
// does; after the delete the object comes back with spec back.
type intentKubectl struct {
	mu               sync.Mutex
	calls            []string
	live, file, back string
	defaults         map[string]any // of the CRD, by property path
	name             string         // the Application whose file was read
	deleted          bool
	clock            *time.Time
	backAfter        time.Duration
}

func (k *intentKubectl) run(r kube.Region, _ context.Context, stdin io.Reader, args ...string) ([]byte, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	line := r.ID + ": " + strings.Join(args, " ")
	k.calls = append(k.calls, line)
	switch {
	case strings.Contains(line, " get application "):
		if k.deleted {
			return []byte(`{"spec":` + k.back + `}`), nil
		}
		return []byte(`{"kind":"Application","spec":` + k.live + `}`), nil
	case strings.Contains(line, " exec deploy/catalyst-api "):
		_, path, _ := strings.Cut(line, "/raw/intent/applications/")
		k.name, _, _ = strings.Cut(path, ".yaml")
		return []byte("spec: {}\n"), nil
	case strings.Contains(line, "create --dry-run=client"):
		b, _ := io.ReadAll(stdin)
		if string(b) != "spec: {}\n" {
			return nil, io.ErrUnexpectedEOF
		}
		return []byte(`{"kind":"Application","metadata":{"name":"` + k.name + `","namespace":"acme"},"spec":` + k.file + `}`), nil
	case strings.Contains(line, "apply --dry-run=server -o json -f -"):
		var obj map[string]any
		if err := json.NewDecoder(stdin).Decode(&obj); err != nil {
			return nil, err
		}
		if md, _ := obj["metadata"].(map[string]any); md["name"] == k.name {
			return []byte(`{"spec":` + k.live + `}`), nil
		}
		for p, v := range k.defaults {
			withDefault(obj, strings.Split(p, "."), v)
		}
		return json.Marshal(obj)
	case strings.Contains(line, " delete application/"):
		k.deleted = true
	case k.deleted && strings.Contains(line, "--for=create"):
		*k.clock = k.clock.Add(k.backAfter)
	}
	return nil, nil
}

// crdDefaults are the defaults of the schema of the Application CRD the chart
// installs, read without a YAML library: each "default:" under openAPIV3Schema
// by the path of property names that leads to it ("[]" for the items of an
// array), with its value as JSON reads it. In block YAML the first line above
// a line that is indented less is its parent.
func crdDefaults(t *testing.T) map[string]any {
	t.Helper()
	b, err := os.ReadFile("../../../../../products/catalyst/chart/crds/application.yaml")
	if err != nil {
		t.Fatal(err)
	}
	lines, out := strings.Split(string(b), "\n"), map[string]any{}
	indent := func(l string) int { return len(l) - len(strings.TrimLeft(l, " ")) }
	for i, l := range lines {
		value, ok := strings.CutPrefix(strings.TrimSpace(l), "default:")
		var path []string
		for j, want := i-1, indent(l); ok && j >= 0 && want > 0; j-- {
			key, isKey := strings.CutSuffix(strings.TrimSpace(lines[j]), ":")
			if !isKey || indent(lines[j]) >= want {
				continue
			}
			switch want = indent(lines[j]); key {
			case "openAPIV3Schema":
				var v any
				if json.Unmarshal([]byte(strings.TrimSpace(value)), &v) != nil {
					v = strings.TrimSpace(value)
				}
				slices.Reverse(path)
				out[strings.Join(path, ".")], want = v, 0
			case "items":
				path = append(path, "[]")
			case "properties":
			default:
				path = append(path, key)
			}
		}
	}
	return out
}

// withDefault sets default v at path of node as structural defaulting does:
// it fills a missing field of an object that exists, never the object around it.
func withDefault(node any, path []string, v any) {
	switch n := node.(type) {
	case map[string]any:
		if len(path) == 1 {
			if _, ok := n[path[0]]; !ok {
				n[path[0]] = v
			}
		} else if child, ok := n[path[0]]; ok {
			withDefault(child, path[1:], v)
		}
	case []any:
		for _, e := range n {
			withDefault(e, path[1:], v)
		}
	}
}

// j1Create is step J1.1 as journey J1 records it.
func j1Create() *Step {
	return &Step{Journey: "J1", ID: "J1.1", Status: Pass, Evidence: Evidence{"request": map[string]any{
		"blueprint": "bp-wordpress", "org": "acme", "environment": "acme-prod", "name": "accept-1"}}}
}

func runIntentCheck(t *testing.T, c Check, f *intentAPI, prior ...*Step) *runner {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return runCheck(t, "none", c, &CheckContext{API: api.New(srv.URL, "session-value"), Deploy: &DeploymentInfo{ID: "dep-1"}}, prior...)
}

func stepStatuses(r *runner, id string) []string {
	out := []string{}
	for _, s := range r.run.Steps {
		if strings.HasPrefix(s.ID, id+".") {
			out = append(out, s.ID+" "+s.Status)
		}
	}
	return out
}

func joined(calls []string) string { return strings.Join(calls, "\n") }

// The API server stores the CRD's defaults on the live object and catalyst-api
// does not write them into the file: the check compares the live spec with the
// file as a server-side dry run defaults it, with the defaults of the CRD the
// chart installs, so a new default in that CRD is part of this test.
func TestIntentFromGitPassesWhenTheLiveSpecIsTheFile(t *testing.T) {
	now := time.Now()
	defaults := crdDefaults(t)
	if defaults["spec.bootstrap"] != false || defaults["spec.isolationLevel"] != "namespace" {
		t.Fatalf("defaults read from the CRD: %v; want spec.bootstrap false and spec.isolationLevel namespace among them", defaults)
	}
	file := `{"regions":["region-a"],"blueprintRef":{"version":"1.0.0","name":"bp-wordpress"}}`
	live := map[string]any{}
	_ = json.Unmarshal([]byte(`{"spec":`+file+`}`), &live)
	for p, v := range defaults {
		withDefault(live, strings.Split(p, "."), v)
	}
	liveSpec, _ := json.Marshal(live["spec"])
	k := &intentKubectl{live: string(liveSpec), file: file, defaults: defaults, clock: &now}
	f := &intentAPI{}
	r := runIntentCheck(t, intentFromGitCheck{kubectl: k.run}, f, j1Create())
	if got := stepStatuses(r, intentFromGitID); strings.Join(got, ",") != "CTL-G02.1 PASS,CTL-G02.2 PASS,CTL-G02.3 PASS" {
		t.Fatalf("steps %v, failures %v", got, failedSteps(r))
	}
	calls := joined(f.calls)
	if !strings.Contains(calls, "POST /catalyst/v1/apps/instances") || !strings.Contains(calls, "PUT /api/v1/sovereigns/dep-1/applications/ctl-intent-") ||
		!strings.Contains(calls, "DELETE /api/v1/sovereigns/dep-1/applications/ctl-intent-") || !strings.Contains(calls, "?namespace=acme") {
		t.Fatalf("API calls:\n%s", calls)
	}
	if kc := joined(k.calls); !strings.Contains(kc, `--for=jsonpath={.metadata.annotations.catalyst\.openova\.io/change-id}=EDIT`) ||
		!strings.Contains(kc, "region-a: -n catalyst-system exec deploy/catalyst-api -- sh -c curl") || !strings.Contains(kc, "/api/v1/repos/acme/catalyst-tenant/raw/intent/applications/ctl-intent-") ||
		!strings.Contains(kc, "region-a: apply --dry-run=server -o json -f -") {
		t.Fatalf("kubectl calls:\n%s", kc)
	}
	var ev Evidence
	for _, s := range r.run.Steps {
		if s.ID == "CTL-G02.2" {
			ev = s.Evidence
		}
	}
	if ev["live_spec_sha256"] != digest(string(liveSpec)) || ev["live_spec_sha256"] != ev["file_spec_sha256"] {
		t.Fatalf("evidence %v", ev)
	}
}

func TestIntentFromGitFailsWhenTheLiveSpecDiffersFromTheFile(t *testing.T) {
	now := time.Now()
	k := &intentKubectl{live: `{"a":1}`, file: `{"a":2}`, defaults: crdDefaults(t), clock: &now}
	f := &intentAPI{}
	r := runIntentCheck(t, intentFromGitCheck{kubectl: k.run}, f, j1Create())
	failed := failedSteps(r)
	if len(failed) != 1 || !strings.Contains(failed[0], "is not the spec of its file in Git") {
		t.Fatalf("failures %v; want the one of step 2", failed)
	}
	if !strings.Contains(joined(f.calls), "DELETE /api/v1/sovereigns/dep-1/applications/ctl-intent-") {
		t.Fatalf("the check left its Application: %v", f.calls)
	}
}

func TestIntentFromGitFailsWhenTheCreateIsNotACommit(t *testing.T) {
	now := time.Now()
	k := &intentKubectl{live: `{"a":1}`, file: `{"a":1}`, clock: &now}
	f := &intentAPI{noChange: true}
	r := runIntentCheck(t, intentFromGitCheck{kubectl: k.run}, f, j1Create())
	failed := failedSteps(r)
	if len(failed) != 1 || !strings.Contains(failed[0], "no Catalyst-Change-Id") || strings.Contains(joined(f.calls), "PUT ") {
		t.Fatalf("failures %v, calls %v; want step 1 failed and no edit", failed, f.calls)
	}
	if !strings.Contains(joined(f.calls), "DELETE ") {
		t.Fatalf("the check left its Application: %v", f.calls)
	}
}

func TestIntentChecksFailWithoutTheCreateOfJourneyJ1(t *testing.T) {
	now := time.Now()
	k := &intentKubectl{live: `{"a":1}`, file: `{"a":1}`, clock: &now}
	for _, c := range []Check{intentFromGitCheck{kubectl: k.run}, gitWinsCheck{kubectl: k.run, now: time.Now}} {
		f := &intentAPI{}
		r := runIntentCheck(t, c, f)
		failed := failedSteps(r)
		if len(failed) != 1 || !strings.Contains(failed[0], "step J1.1") || len(f.calls) != 0 {
			t.Fatalf("%s: failures %v, calls %v; want one failure naming step J1.1 and no call", c.ID(), failed, f.calls)
		}
	}
}

func gitWinsRun(t *testing.T, back string, backAfter time.Duration, f *intentAPI) (*runner, *intentKubectl) {
	t.Helper()
	now := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	k := &intentKubectl{live: `{"a":1,"b":2}`, back: back, clock: &now, backAfter: backAfter}
	c := gitWinsCheck{kubectl: k.run, now: func() time.Time { k.mu.Lock(); defer k.mu.Unlock(); return now }}
	return runIntentCheck(t, c, f, j1Create()), k
}

func TestGitWinsPassesWhenTheObjectIsBackWithTheSameSpec(t *testing.T) {
	f := &intentAPI{}
	r, k := gitWinsRun(t, `{"b":2,"a":1}`, 12*time.Second, f)
	if got := stepStatuses(r, gitWinsID); strings.Join(got, ",") != "CTL-G03.1 PASS,CTL-G03.2 PASS,CTL-G03.3 PASS" {
		t.Fatalf("steps %v, failures %v", got, failedSteps(r))
	}
	kc := joined(k.calls)
	for _, want := range []string{"annotate application/ctl-gitwins-", "catalyst.openova.io/break-glass-reason=CTL-G03",
		"delete application/ctl-gitwins-", "--as-group=catalyst:break-glass", "wait --for=create application/ctl-gitwins-"} {
		if !strings.Contains(kc, want) {
			t.Fatalf("kubectl calls lack %q:\n%s", want, kc)
		}
	}
	if !strings.Contains(joined(f.calls), "POST /api/v1/deployments/dep-1/reconcilers/Kustomization/flux-system/catalyst-tenant-acme-intent/reconcile") {
		t.Fatalf("API calls:\n%s", joined(f.calls))
	}
	for _, s := range r.run.Steps {
		if s.ID == "CTL-G03.2" && (s.Evidence["back_after_seconds"] != 12.0 || s.Evidence["spec_sha256_after"] != s.Evidence["spec_sha256_before"]) {
			t.Fatalf("evidence %v", s.Evidence)
		}
	}
}

func TestGitWinsFailsWhenTheObjectIsBackTooLate(t *testing.T) {
	r, _ := gitWinsRun(t, `{"a":1,"b":2}`, 61*time.Second, &intentAPI{})
	if failed := failedSteps(r); len(failed) != 1 || !strings.Contains(failed[0], "came back 61.0 s after the reconcile") {
		t.Fatalf("failures %v; want back too late", failed)
	}
}

func TestGitWinsFailsWhenTheSpecChanged(t *testing.T) {
	r, _ := gitWinsRun(t, `{"a":1,"b":3}`, time.Second, &intentAPI{})
	if failed := failedSteps(r); len(failed) != 1 || !strings.Contains(failed[0], "came back with spec") {
		t.Fatalf("failures %v; want a changed spec", failed)
	}
}

func TestGitWinsFailsWhenTheReconcileIsRefused(t *testing.T) {
	f := &intentAPI{reconcile: http.StatusForbidden}
	r, _ := gitWinsRun(t, `{"a":1,"b":2}`, time.Second, f)
	if failed := failedSteps(r); len(failed) != 1 || !strings.Contains(failed[0], "HTTP 403 (want 200)") {
		t.Fatalf("failures %v; want the refused reconcile", failed)
	}
	if !strings.Contains(joined(f.calls), "DELETE ") {
		t.Fatalf("the check left its Application: %v", f.calls)
	}
}
