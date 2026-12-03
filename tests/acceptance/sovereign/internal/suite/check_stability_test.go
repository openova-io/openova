package suite

import (
	"context"
	"encoding/json"
	"errors"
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

// TestCrashManifest: the seed cmp-crash is the seed of CMP-G01 with the name
// cmp-crash, one replica and the command /cmp-no-such-binary, nothing else.
func TestCrashManifest(t *testing.T) {
	var seed, crash map[string]any
	if err := json.Unmarshal([]byte(fmt.Sprintf(seedManifest, "ns", "img")), &seed); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(fmt.Sprintf(crashManifest, "ns", "img")), &crash); err != nil {
		t.Fatalf("the seed cmp-crash is not JSON: %v", err)
	}
	spec := seed["spec"].(map[string]any)
	seed["metadata"].(map[string]any)["name"], spec["replicas"] = crashSeed, 1.0
	spec["selector"].(map[string]any)["matchLabels"].(map[string]any)["app"] = crashSeed
	tmpl := spec["template"].(map[string]any)
	tmpl["metadata"].(map[string]any)["labels"].(map[string]any)["app"] = crashSeed
	tmpl["spec"].(map[string]any)["containers"].([]any)[0].(map[string]any)["command"] = []any{"/cmp-no-such-binary"}
	if !reflect.DeepEqual(seed, crash) {
		t.Fatalf("the seed cmp-crash is %v, want %v", crash, seed)
	}
}

// stabilityAPI answers the routes the check reads: the posture, the stream and
// the subject route of the seed, whose stable-7d row it sets once the seed is applied.
type stabilityAPI struct {
	sync.Mutex
	frames  chan string
	row     map[string]any // the stable-7d row of the seed; nil: the route answers 404
	waiting bool           // the seed is applied and its frame is not sent yet
	early   int            // requests that arrived while waiting
}

func (a *stabilityAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if strings.HasSuffix(r.URL.Path, "/stream") {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, ": connected\n\n")
		for {
			w.(http.Flusher).Flush()
			select {
			case text := <-a.frames:
				_, _ = fmt.Fprintf(w, "event: change\ndata: %s\n\n", text)
			case <-r.Context().Done():
				return
			}
		}
	}
	a.Lock()
	defer a.Unlock()
	if a.waiting {
		a.early++
	}
	var body any = map[string]any{"cluster": "c1"}
	if strings.Contains(r.URL.Path, "/subjects/c1/cmp-gate-") && strings.HasSuffix(r.URL.Path, "/Deployment/cmp-crash") {
		if a.row == nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		body = map[string]any{"findings": []any{map[string]any{"check": "probes-present", "reportedResult": "pass"}, a.row}}
	}
	_ = json.NewEncoder(w).Encode(body)
}

func TestStability(t *testing.T) {
	const image = "registry.example/proxy-ghcr/kyverno/kyverno:v1.18.0"
	for fault, want := range map[string]string{
		"":         "",
		"nocheck":  "the model of region-a has no check gitops-in-sync",
		"refused":  "admission webhook denied the request",
		"silent":   "the subject route lists no stable-7d row of the seed",
		"passes":   `stable-7d of the seed reports "pass"`,
		"otherpod": `stable-7d of the seed reports "fail" with the evidence &{Kind:Pod Namespace:other Name:cmp-crash-5d4-x}`,
		"workload": `stable-7d of the seed reports "fail" with the evidence &{Kind:Deployment`,
	} {
		t.Run("fault="+fault, func(t *testing.T) {
			a := &stabilityAPI{frames: make(chan string, 8)}
			model := `{"spec": {"severityWeights": {"high": 4, "medium": 2}, "groups": [{"id": "run", "weight": 1}], "checks": [
			  {"id": "stable-7d", "severity": "medium"}, {"id": "certificate-valid", "severity": "high"}, {"id": "gitops-in-sync", "severity": "medium"}]}}`
			if fault == "nocheck" {
				model = strings.Replace(model, `, {"id": "gitops-in-sync", "severity": "medium"}`, "", 1)
			}
			var calls []string
			kubectl := func(_ kube.Region, _ context.Context, stdin io.Reader, args ...string) ([]byte, error) {
				a.Lock()
				defer a.Unlock()
				calls = append(calls, strings.Join(args, " "))
				switch {
				case args[1] == modelResource:
					return []byte(model), nil
				case args[2] == "get":
					return []byte(image + "\n"), nil
				case args[2] == "apply":
					ns := args[1]
					b, _ := io.ReadAll(stdin)
					if want := fmt.Sprintf(crashManifest, ns, image); string(b) != want {
						t.Errorf("applied %s, want the seed cmp-crash of the namespace %s and the image %s", b, ns, image)
					}
					if fault == "refused" {
						return nil, errors.New("admission webhook denied the request")
					}
					a.waiting = true
					time.AfterFunc(50*time.Millisecond, func() { // the kubelet holds the container in a crash loop; the API judges its Pod
						a.Lock()
						defer a.Unlock()
						a.waiting = false
						evidence := map[string]any{"kind": "Pod", "namespace": ns, "name": "cmp-crash-5d4-x"}
						a.row = map[string]any{"check": "stable-7d", "reportedResult": "fail", "message": "containers in a crash loop: main", "evidence": evidence}
						switch fault {
						case "silent":
							a.row = nil
						case "passes":
							a.row["reportedResult"] = "pass"
						case "otherpod":
							evidence["namespace"] = "other"
						case "workload":
							evidence["kind"] = "Deployment"
						}
						a.frames <- `{"type":"change","scope":"namespace"}`
					})
				}
				return nil, nil
			}
			srv := httptest.NewServer(a)
			defer srv.Close()
			cc := &CheckContext{API: api.New(srv.URL, "session"), Deploy: &DeploymentInfo{ID: "dep"}, Regions: []kube.Region{{ID: "region-a"}}}
			r := &runner{out: io.Discard, run: &Run{Mode: "run"}}
			c := stabilityCheck{kubectl: kubectl, wait: 500 * time.Millisecond}
			r.runChecks(context.Background(), &Manifest{Checks: []ManifestCheck{entry(c.ID(), StateExpectedFail)}}, []Check{c}, cc, true)
			if res := r.run.Checks[0]; (want == "") != (res.Status == Pass) || !strings.Contains(res.Reason, want) {
				t.Fatalf("status %s, reason %q; want a reason that holds %q (empty: PASS)", res.Status, res.Reason, want)
			}
			wantCalls := []string{"get " + modelResource + " " + modelObject + " -o json"}
			if fault != "nocheck" { // the seed is applied once, in one namespace, and that namespace is always deleted
				ns := strings.TrimPrefix(calls[2], "create namespace ")
				wantCalls = append(wantCalls, "-n kyverno get deploy -o jsonpath={.items[0].spec.template.spec.containers[0].image}",
					"create namespace "+ns, "-n "+ns+" apply -f -", "delete namespace "+ns+" --wait=false --ignore-not-found")
			}
			if !reflect.DeepEqual(calls, wantCalls) || a.early != 0 {
				t.Errorf("kubectl calls %q, want %q; %d requests while waiting for a frame, want 0", calls, wantCalls, a.early)
			}
		})
	}
	c, ok := registry[stabilityID].(stabilityCheck)
	if !ok || c.kubectl == nil || c.wait != 240*time.Second {
		t.Fatalf("the registry must hold %s with kube.Region.Run and a wait of 240 seconds", stabilityID)
	}
}
