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
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

const auditModelJSON = `{"spec": {"severityWeights": {"critical": 8, "high": 4, "medium": 2, "low": 1},
  "mandatoryCap": {"value": 74, "environmentTypes": ["prod"]}, "groups": [{"id": "security", "weight": 1}],
  "checks": [{"id": "config-audit-critical", "severity": "critical"}, {"id": "config-audit-high", "severity": "high"},
    {"id": "exposed-secret-none", "severity": "critical"}, {"id": "rbac-no-critical", "severity": "high"}]}}`

// auditAPI answers the routes the check reads, for one fault.
type auditAPI struct {
	sync.Mutex
	fault, seeded string
	frames        chan string
	paths         []string
}

func (a *auditAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/api/v1/sovereigns/dep/compliance")
	if path == "/stream" {
		w.Header().Set("Content-Type", "text/event-stream")
		for {
			w.(http.Flusher).Flush()
			select {
			case text := <-a.frames:
				_, _ = io.WriteString(w, "id: 1\nevent: change\ndata: "+text+"\n\n")
			case <-r.Context().Done():
				return
			}
		}
	}
	a.Lock()
	defer a.Unlock()
	a.paths = append(a.paths, r.URL.RequestURI())
	q := r.URL.Query()
	row := func(check, result, message string) map[string]any {
		return map[string]any{"check": check, "result": result, "message": message, "evidence": map[string]any{"name": "rep"}}
	}
	var body any
	switch {
	case path == "/posture":
		body = map[string]any{"cluster": "c1"}
	case path == "/subjects/c1/"+a.seeded+"/Deployment/cmp-priv" && a.seeded != "":
		high := row("config-audit-high", "fail", "2 high checks of the configuration audit failed: KSV014,KSV017")
		if a.fault == "other" {
			high = row("config-audit-high", "fail", "1 high checks of the configuration audit failed: KSV014")
		}
		body = map[string]any{"findings": []any{row("config-audit-critical", "pass", "none failed"), high}}
	case path == "/findings" && q.Get("limit") == "500" && q.Get("cursor") == "":
		body = map[string]any{"items": []any{row("config-audit-high", "fail", "x")}, "nextCursor": "p2"}
	case path == "/findings" && q.Get("cursor") == "p2":
		secret := row("exposed-secret-none", "fail", "1 secrets found")
		if a.fault == "nosecrets" {
			secret["evidence"] = nil
		}
		if a.fault == "findingsmatch" {
			secret["properties"] = map[string]any{"match": "KEY=..."}
		}
		body = map[string]any{"items": []any{secret}, "nextCursor": ""}
	case path == "/subjects" && q.Get("limit") == "500":
		body = map[string]any{"items": []any{map[string]any{"subject": map[string]any{"cluster": "c1", "namespace": "ns", "kind": "Deployment", "name": "web"}},
			map[string]any{"subject": map[string]any{"cluster": "c1", "namespace": "", "kind": "ClusterRole", "name": "view"}}}}
	case path == "/subjects/c1/ns/Deployment/web":
		body = map[string]any{"findings": []any{row("exposed-secret-none", "fail", "1 secrets found")}}
	case path == "/subjects/c1/_/ClusterRole/view":
		r := row("rbac-no-critical", "pass", "none")
		if a.fault == "subjectmatch" {
			r["evidence"] = map[string]any{"name": "rep", "match": "token"}
		}
		body = map[string]any{"findings": []any{r}}
	default:
		w.WriteHeader(http.StatusNotFound)
		body = map[string]any{"error": "scope-not-found"}
	}
	_ = json.NewEncoder(w).Encode(body)
}

// The scanner reports a Deployment only through a ReplicaSet that has a Pod
// (CMP-G14 waits for that report), so the seed has one replica. Everything the
// enforcing policies read stays as in cmp-bad, and no process ever runs.
func TestPrivilegedSeedHasOnePodThatNeverRuns(t *testing.T) {
	type manifest struct {
		Metadata struct {
			Name, Namespace string
			Labels          map[string]string
		}
		Spec struct {
			Replicas *int
			Selector struct{ MatchLabels map[string]string }
			Template struct {
				Metadata struct{ Labels map[string]string }
				Spec     struct{ Containers []map[string]any }
			}
		}
	}
	read := func(text string) (m manifest) {
		t.Helper()
		if err := json.Unmarshal([]byte(fmt.Sprintf(text, "ns-1", "registry.test/engine:v1")), &m); err != nil {
			t.Fatal(err)
		}
		if m.Spec.Replicas == nil || len(m.Spec.Template.Spec.Containers) != 1 {
			t.Fatalf("the seed states no replicas or not one container: %+v", m)
		}
		return m
	}
	bad, priv := read(seedManifest), read(privilegedManifest)
	if *bad.Spec.Replicas != 0 {
		t.Errorf("cmp-bad has %d replicas, want 0", *bad.Spec.Replicas)
	}
	if *priv.Spec.Replicas != 1 {
		t.Errorf("cmp-priv has %d replicas, want 1: the scanner reports nothing for a ReplicaSet with no Pod", *priv.Spec.Replicas)
	}
	if priv.Metadata.Name != privilegedSeed || priv.Metadata.Namespace != "ns-1" || !reflect.DeepEqual(priv.Metadata.Labels, bad.Metadata.Labels) ||
		priv.Spec.Selector.MatchLabels["app"] != privilegedSeed || priv.Spec.Template.Metadata.Labels["app"] != privilegedSeed ||
		priv.Spec.Template.Metadata.Labels["policy.cilium.io/enforced"] != "true" {
		t.Errorf("cmp-priv is not cmp-bad renamed: %+v", priv)
	}
	want := bad.Spec.Template.Spec.Containers[0]
	want["command"] = []any{"/cmp-no-such-binary"}
	want["securityContext"] = map[string]any{"privileged": true}
	if got := priv.Spec.Template.Spec.Containers[0]; !reflect.DeepEqual(got, want) {
		t.Errorf("the container of cmp-priv is %v, want %v", got, want)
	}
}

func TestConfigAudit(t *testing.T) {
	var seed map[string]any
	if err := json.Unmarshal([]byte(strings.ReplaceAll(privilegedManifest, "%q", `"x"`)), &seed); err != nil ||
		!strings.Contains(privilegedManifest, `"name": "cmp-priv"`) || strings.Contains(privilegedManifest, complianceSeed) ||
		strings.Count(privilegedManifest, `"securityContext": {"privileged": true}`) != 1 {
		t.Fatalf("the privileged seed is not cmp-bad renamed with one privileged container (%v): %s", err, privilegedManifest)
	}
	for fault, want := range map[string]string{
		"":              "",
		"nocheck":       "the model of region-a has no check rbac-no-critical",
		"other":         "no config-audit-high or config-audit-critical failure of the seed names [KSV017 AVD-KSV-0017]",
		"nosecrets":     "nothing was measured: the findings route lists no row of exposed-secret-none with evidence",
		"findingsmatch": "the body holds the key $.items[0].properties.match",
		"subjectmatch":  "/subjects/c1/_/ClusterRole/view: the body holds the key $.findings[0].evidence.match",
	} {
		t.Run("fault="+fault, func(t *testing.T) {
			a := &auditAPI{fault: fault, frames: make(chan string, 8)}
			var calls []string
			kubectl := func(_ kube.Region, _ context.Context, _ io.Reader, args ...string) ([]byte, error) {
				a.Lock()
				defer a.Unlock()
				calls = append(calls, strings.Join(args, " "))
				switch {
				case args[0] == "get" && args[1] == modelResource && fault == "nocheck":
					return []byte(strings.Replace(auditModelJSON, `, {"id": "rbac-no-critical", "severity": "high"}`, "", 1)), nil
				case args[0] == "get" && args[1] == modelResource:
					return []byte(auditModelJSON), nil
				case len(args) > 2 && args[2] == "get":
					return []byte("registry.example/kyverno:v1\n"), nil
				case len(args) > 2 && args[2] == "apply":
					a.seeded = args[1]
					a.frames <- `{"kinds":["finding"]}`
				}
				return nil, nil
			}
			srv := httptest.NewServer(a)
			defer srv.Close()
			cc := &CheckContext{API: api.New(srv.URL, "session"), Deploy: &DeploymentInfo{ID: "dep"}, Regions: []kube.Region{{ID: "region-a"}}}
			r := &runner{out: io.Discard, run: &Run{Mode: "run"}}
			r.runChecks(context.Background(), &Manifest{Checks: []ManifestCheck{entry(configAuditID, StateExpectedFail)}},
				[]Check{configAuditCheck{kubectl: kubectl, wait: 300 * time.Millisecond}}, cc, true)
			if res := r.run.Checks[0]; (want == "") != (res.Status == Pass) || !strings.Contains(res.Reason, want) {
				t.Fatalf("status %s, reason %q; want a reason that holds %q (empty: PASS)", res.Status, res.Reason, want)
			}
			if fault == "" || fault == "other" { // the seed is applied once, and its namespace is always deleted
				ns := strings.TrimPrefix(calls[2], "create namespace ")
				wantCalls := []string{"get compliancemodels.compliance.openova.io default -o json",
					"-n kyverno get deploy -o jsonpath={.items[0].spec.template.spec.containers[0].image}",
					"create namespace " + ns, "-n " + ns + " apply -f -", "delete namespace " + ns + " --wait=false --ignore-not-found"}
				if !reflect.DeepEqual(calls, wantCalls) {
					t.Errorf("kubectl calls %q, want %q", calls, wantCalls)
				}
			}
			if fault == "" { // every page of both listings and the subject route of each subject are read
				for _, p := range []string{"/findings?limit=500&cursor=p2", "/subjects?limit=500", "/subjects/c1/ns/Deployment/web", "/subjects/c1/_/ClusterRole/view"} {
					found := false
					for _, got := range a.paths {
						found = found || got == "/api/v1/sovereigns/dep/compliance"+p
					}
					if !found {
						t.Errorf("the check never read %s; it read %q", p, a.paths)
					}
				}
			}
		})
	}
}
