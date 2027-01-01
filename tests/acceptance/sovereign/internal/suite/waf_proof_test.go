package suite

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// proofFirewall is one WebApplicationFirewall of a proofFake: the object
// web-<ns>/edge for Gateway gw of namespace ns, whose HTTPRoute holds the
// hosts a.<ns>.example and b.<ns>.example (with wildcard, *.<ns>.example only).
type proofFirewall struct {
	ns       string
	composed any    // status.composed; nil leaves it out
	mode     string // spec.mode; "": block
	prior    obj    // the status before the run, beside composed
	// created is the creationTimestamp of a front of waf-coraza; "" is a
	// firewall of the cloud's own (native), of which many stand side by side.
	created string
	gateway string // spec.gatewayRef.name; "": gw
	// faults
	noGateway, noHosts, wildcard, patchFails bool
}

// status is the firewall's status before the run.
func (w proofFirewall) status() obj {
	status := obj{"implementation": "native"}
	if w.created != "" {
		status["implementation"] = "coraza"
	}
	maps.Copy(status, w.prior)
	if w.composed != nil {
		status["composed"] = w.composed
	}
	return status
}

// mergePatch is the status after the API server applied the merge patch p to
// status s: a null value removes the key.
func mergePatch(s obj, p map[string]any) obj {
	after := maps.Clone(s)
	for k, v := range p {
		if v == nil {
			delete(after, k)
		} else {
			after[k] = v
		}
	}
	return after
}

// proofFake is a cluster with firewalls, and the network in front of their
// hosts: a host in down does not answer, one in leak lets a corpus request
// pass, one in benign answers GET / with that code.
type proofFake struct {
	t          *testing.T
	firewalls  []proofFirewall
	notServed  bool
	listFails  bool
	down, leak map[string]bool
	benign     map[string]int
	patches    map[string]map[string]any // the status patched, by namespace
	requests   map[string]int            // requests by host
	markers    map[string]bool
	nodes      []obj                 // the edge nodes; nil: edge-1 at 10.0.0.1
	fronts     map[string]*edgeFront // their fronts by address; nil: every front refuses the attack
}

func (f *proofFake) kubectl(region kube.Region, _ context.Context, _ io.Reader, args ...string) ([]byte, error) {
	q := strings.Join(args, " ")
	if region != (kube.Region{ID: "region-a"}) { // ProveWAFs runs in the Pod's own account
		f.t.Errorf("kubectl %s ran against %+v, not the Pod's own cluster named region-a", q, region)
	}
	switch {
	case q == "get "+wafKind+" -A -o json" && f.notServed:
		return nil, errors.New(`error: the server doesn't have a resource type "` + wafKind + `"`)
	case q == "get "+wafKind+" -A -o json" && f.listFails:
		return nil, errors.New("Unable to connect to the server: dial tcp 10.0.0.1:6443: i/o timeout")
	case q == "get "+wafKind+" -A -o json":
		var items []obj
		for _, w := range f.firewalls {
			items = append(items, obj{"apiVersion": "compose.openova.io/v1alpha1", "kind": "WebApplicationFirewall",
				"metadata": obj{"name": "edge", "namespace": w.ns, "creationTimestamp": nonEmpty(w.created, "2026-11-01T00:00:00Z")}, "status": w.status(),
				"spec": obj{"gatewayRef": obj{"name": nonEmpty(w.gateway, "gw")}, "mode": nonEmpty(w.mode, "block"), "level": 1}})
		}
		return []byte(kubeList(items...)), nil
	case q == "get nodes -l catalyst.openova.io/node-role=edge -o json" && f.nodes == nil:
		return []byte(kubeList(wafEdgeNode("edge-1", "10.0.0.1", 2))), nil
	case q == "get nodes -l catalyst.openova.io/node-role=edge -o json":
		return []byte(kubeList(f.nodes...)), nil
	case strings.HasPrefix(q, "get gateways.gateway.networking.k8s.io -n "):
		ns := args[3]
		if f.firewall(ns).noGateway {
			return nil, errors.New(`Error from server (Forbidden): gateways.gateway.networking.k8s.io is forbidden`)
		}
		return []byte(kubeList(obj{"metadata": obj{"name": nonEmpty(f.firewall(ns).gateway, "gw"), "namespace": ns}, "spec": obj{"listeners": []any{obj{"port": 8443}}}})), nil
	case q == "get httproutes.gateway.networking.k8s.io -A -o json":
		var routes []obj
		for _, w := range f.firewalls {
			hostnames := []any{"a." + w.ns + ".example", "b." + w.ns + ".example"}
			if w.wildcard {
				hostnames = []any{"*." + w.ns + ".example"}
			}
			if !w.noHosts {
				routes = append(routes, obj{"metadata": obj{"namespace": w.ns}, "spec": obj{"parentRefs": []any{obj{"name": nonEmpty(w.gateway, "gw")}},
					"hostnames": hostnames}})
			}
		}
		return []byte(kubeList(routes...)), nil
	case len(args) == 9 && args[0] == "patch" && args[1] == wafKind && args[2] == "edge" && args[3] == "-n" &&
		args[5] == "--subresource=status" && args[6] == "--type=merge" && args[7] == "-p":
		var body map[string]map[string]any
		if err := json.Unmarshal([]byte(args[8]), &body); err != nil || len(body) != 1 || body["status"] == nil {
			f.t.Errorf("the patch %s is not a status object: %v", args[8], err)
		}
		f.patches[args[4]] = body["status"]
		if f.firewall(args[4]).patchFails {
			return nil, errors.New(`Error from server (Conflict): the object has been modified`)
		}
		return nil, nil
	}
	f.t.Errorf("unexpected kubectl %s", q)
	return nil, errors.New("unexpected kubectl " + q)
}

func (f *proofFake) firewall(ns string) proofFirewall {
	for _, w := range f.firewalls {
		if w.ns == ns {
			return w
		}
	}
	f.t.Fatalf("no firewall in namespace %s", ns)
	return proofFirewall{}
}

func (f *proofFake) RoundTrip(r *http.Request) (*http.Response, error) {
	host, marker := r.URL.Host, r.URL.Query().Get("waf-proof")
	f.requests[host]++
	code := http.StatusOK
	switch {
	case f.down[host]:
		return nil, errors.New("connection refused")
	case marker == "" && f.benign[host] != 0:
		code = f.benign[host]
	case marker == "":
	case f.markers[marker]:
		f.t.Errorf("two requests carry the marker %s", marker)
	case !f.leak[host]:
		code = http.StatusForbidden
	}
	if marker != "" {
		f.markers[marker] = true
	}
	w := httptest.NewRecorder()
	w.WriteHeader(code)
	return w.Result(), nil
}

// via is the way to the front at addr.
func (f *proofFake) via(addr string) http.RoundTripper {
	front := f.fronts[addr]
	if front == nil && f.fronts != nil {
		f.t.Errorf("a request went to %s, where no front stands", addr)
	}
	if front == nil {
		front = &edgeFront{t: f.t}
	}
	return front
}

var proofNow = time.Date(2026, 11, 19, 10, 0, 0, 0, time.UTC)

// prove runs ProveWAFs, the entry point of the subcommand waf-proof, for
// region-a against f and returns its log and error.
func (f *proofFake) prove(t *testing.T) (string, error) {
	t.Helper()
	f.t, f.patches, f.requests, f.markers = t, map[string]map[string]any{}, map[string]int{}, map[string]bool{}
	defer func(saved func() wafCheck) { proofCheck = saved }(proofCheck)
	proofCheck = func() wafCheck {
		return wafCheck{kubectl: f.kubectl, scheme: "http", transport: f, now: func() time.Time { return proofNow }, via: f.via}
	}
	var out bytes.Buffer
	err := ProveWAFs(context.Background(), "region-a", &out)
	return out.String(), err
}

// TestWAFProof: each firewall is written the status its proof gives, through
// the status subresource, and only there.
func TestWAFProof(t *testing.T) {
	at := proofNow.Format(time.RFC3339)
	pass := map[string]any{"ready": true, "reason": nil, "lastProofAt": at, "nodes": nil}
	failed := map[string]any{"ready": false, "reason": "ProofFailed", "lastProofAt": at, "nodes": nil}
	unreachable := map[string]any{"ready": false, "reason": "Unreachable", "lastProofAt": at, "nodes": nil}
	notComposed := map[string]any{"ready": false, "reason": "NotComposed", "nodes": nil}
	f := &proofFake{
		firewalls: []proofFirewall{
			{ns: "pass", composed: true, prior: obj{"ready": false, "reason": "ProofFailed", "lastProofAt": "2026-11-19T09:00:00Z"}},
			{ns: "firstrun", composed: true},
			{ns: "waf2", composed: true, prior: obj{"ready": true, "lastProofAt": "2026-11-19T09:00:00Z"}},
			{ns: "waf1", composed: true},
			{ns: "down", composed: true, prior: obj{"ready": true}},
			{ns: "halfdown", composed: true},
			{ns: "downandleak", composed: true},
			{ns: "uncomposed", composed: false, prior: obj{"ready": true, "lastProofAt": "2026-11-19T09:00:00Z"}},
			{ns: "nocomposed"},
			{ns: "stringcomposed", composed: "true"},
			{ns: "detect", composed: true, mode: "detect"},
			{ns: "nogateway", composed: true, prior: obj{"ready": true}, noGateway: true},
			{ns: "nohosts", composed: true, noHosts: true},
			{ns: "wildcard", composed: true, wildcard: true},
		},
		down:   map[string]bool{"a.down.example": true, "b.down.example": true, "a.halfdown.example": true, "a.downandleak.example": true},
		leak:   map[string]bool{"b.waf2.example": true, "b.downandleak.example": true},
		benign: map[string]int{"a.waf1.example": http.StatusForbidden},
	}
	want := map[string]map[string]any{
		"pass": pass, "firstrun": pass, "waf2": failed, "waf1": failed, "down": unreachable, "halfdown": unreachable,
		"downandleak": failed, "uncomposed": notComposed, "nocomposed": notComposed, "stringcomposed": notComposed,
		"detect": failed, "nogateway": unreachable, "nohosts": failed, "wildcard": failed,
	}
	out, err := f.prove(t)
	if err != nil {
		t.Fatalf("the proof failed: %v\n%s", err, out)
	}
	for ns, w := range want {
		if got, ok := f.patches[ns]; !ok {
			t.Errorf("%s: no status written", ns)
		} else if !reflect.DeepEqual(got, w) {
			t.Errorf("%s: status %v, want %v", ns, got, w)
		}
	}
	if len(f.patches) != len(want) {
		t.Errorf("%d statuses written, want %d: %v", len(f.patches), len(want), f.patches)
	}
	for _, ns := range []string{"uncomposed", "nocomposed", "stringcomposed"} {
		if n := f.requests["a."+ns+".example"] + f.requests["b."+ns+".example"]; n != 0 {
			t.Errorf("%s is not composed, yet the proof sent %d requests to its hosts", ns, n)
		}
	}
	for _, ns := range []string{"pass", "firstrun"} { // after an earlier failed proof, and on the first proof
		after := mergePatch(f.firewall(ns).status(), f.patches[ns])
		if _, ok := after["reason"]; ok || after["ready"] != true || after["lastProofAt"] != at || after["composed"] != true {
			t.Errorf("%s: the status after the patch is %v, want ready true, no reason, lastProofAt %s and composed kept", ns, after, at)
		}
	}
	corpus, err := embeddedWAFCorpus()
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range []string{"a.pass.example", "b.pass.example"} { // the GET / of WAF-1 and each corpus request of WAF-2
		if n := f.requests[h]; n != 1+len(corpus) {
			t.Errorf("%s got %d requests, want 1 of WAF-1 and %d of WAF-2", h, n, len(corpus))
		}
	}
	if !strings.Contains(out, `[region-a] pass/edge: {"status":`) {
		t.Errorf("the log names no firewall:\n%s", out)
	}
	if !strings.Contains(out, "14 firewalls proven, 0 not written") {
		t.Errorf("the log does not count the firewalls:\n%s", out)
	}
}

// TestWAFProofPortsInUse: of the fronts of waf-coraza that take the same ports
// of the same nodes, the oldest composed one is proven; every other
// is written PortsInUse, and no request is sent for it. One that is not composed
// and one of the cloud's own neither hold the ports nor want them.
func TestWAFProofPortsInUse(t *testing.T) {
	at := proofNow.Format(time.RFC3339)
	pass := map[string]any{"ready": true, "reason": nil, "lastProofAt": at, "nodes": nil}
	cloud, running := pass, any([]any{map[string]any{"name": "edge-1", "state": "Running", "traffic": "Judged"}})
	pass = map[string]any{"ready": true, "reason": nil, "lastProofAt": at, "nodes": running} // of a front of waf-coraza
	inUse := map[string]any{"ready": false, "reason": "PortsInUse", "nodes": nil}
	notComposed := map[string]any{"ready": false, "reason": "NotComposed", "nodes": nil}
	const day1, day2, day3 = "2026-11-01T00:00:00Z", "2026-11-02T00:00:00Z", "2026-11-03T00:00:00Z"
	for name, c := range map[string]struct {
		firewalls []proofFirewall
		want      map[string]map[string]any
	}{
		"one": {[]proofFirewall{{ns: "only", composed: true, created: day1}}, map[string]map[string]any{"only": pass}},
		"the older one, wherever it stands in the list": {
			[]proofFirewall{{ns: "a-newer", composed: true, created: day2, prior: obj{"ready": true, "lastProofAt": day2}},
				{ns: "b-older", composed: true, created: day1}, {ns: "c-newest", composed: true, created: day3}},
			map[string]map[string]any{"a-newer": inUse, "b-older": pass, "c-newest": inUse}},
		"the same second: the first by namespace": {
			[]proofFirewall{{ns: "b", composed: true, created: day1}, {ns: "a", composed: true, created: day1}},
			map[string]map[string]any{"b": inUse, "a": pass}},
		"an older one that is not composed holds nothing": {
			[]proofFirewall{{ns: "old", composed: false, created: day1}, {ns: "new", composed: true, created: day2}},
			map[string]map[string]any{"old": notComposed, "new": pass}},
		"the console's own Gateway has other ports": {
			[]proofFirewall{{ns: "shared", composed: true, created: day1}, {ns: "console", gateway: wafConsoleGateway, composed: true, created: day2}},
			map[string]map[string]any{"shared": pass, "console": pass}},
		"two for the console's own Gateway": {
			[]proofFirewall{{ns: "shared", composed: true, created: day1}, {ns: "newer", gateway: wafConsoleGateway, composed: true, created: day3},
				{ns: "older", gateway: wafConsoleGateway, composed: true, created: day2}},
			map[string]map[string]any{"shared": pass, "newer": inUse, "older": pass}},
		"one of the cloud's own beside a front": {
			[]proofFirewall{{ns: "cloud", composed: true}, {ns: "front", composed: true, created: day2}},
			map[string]map[string]any{"cloud": cloud, "front": pass}},
	} {
		t.Run(name, func(t *testing.T) {
			f := &proofFake{firewalls: c.firewalls}
			out, err := f.prove(t)
			if err != nil {
				t.Fatalf("the proof failed: %v\n%s", err, out)
			}
			if !reflect.DeepEqual(f.patches, c.want) {
				t.Errorf("statuses %v, want %v", f.patches, c.want)
			}
			for ns, want := range c.want {
				if n := f.requests["a."+ns+".example"]; (n == 0) != (want["ready"] == false) {
					t.Errorf("%s: %d requests for the status %v", ns, n, want)
				}
			}
			if name == "the same second: the first by namespace" && !strings.Contains(out, "the older firewall a/edge holds the ports 443 and 80") {
				t.Errorf("the log does not name the firewall that holds the ports:\n%s", out)
			}
			if name == "two for the console's own Gateway" && !strings.Contains(out, "the older firewall older/edge holds the ports 8443 and 8080") {
				t.Errorf("the log does not name the console's ports:\n%s", out)
			}
		})
	}
}

// TestWAFProofList: a cluster without the kind has nothing to prove, a list
// that fails is the run's error, and a status that is not written fails the
// run after every other firewall was written.
func TestWAFProofList(t *testing.T) {
	f := &proofFake{notServed: true}
	if out, err := f.prove(t); err != nil || len(f.patches) != 0 || !strings.Contains(out, "not served") {
		t.Errorf("kind not served: error %v, patches %v, log %q", err, f.patches, out)
	}
	f = &proofFake{listFails: true}
	if _, err := f.prove(t); err == nil || !strings.Contains(err.Error(), "the firewalls cannot be read") || len(f.patches) != 0 {
		t.Errorf("list fails: error %v, patches %v", err, f.patches)
	}
	f = &proofFake{firewalls: []proofFirewall{{ns: "one", composed: true, patchFails: true}, {ns: "two", composed: true}}}
	out, err := f.prove(t)
	if err == nil || !strings.Contains(err.Error(), "one/edge: the status was not written") || strings.Contains(err.Error(), "two/") {
		t.Errorf("patch fails: error %v", err)
	}
	if len(f.patches) != 2 || !strings.Contains(out, "1 not written") {
		t.Errorf("patch fails: the second firewall was not tried: %v\n%s", f.patches, out)
	}
	f = &proofFake{}
	if out, err := f.prove(t); err != nil || !strings.Contains(out, "0 firewalls proven") {
		t.Errorf("no firewall: error %v, log %q", err, out)
	}
}

// TestWAFProofCorpusCopy: the corpus the proof embeds is the corpus folder
// of the repository, file for file, and the reasons it writes are those the
// definition allows.
func TestWAFProofCorpusCopy(t *testing.T) {
	root := filepath.Join("..", "..", "..", "..", "..")
	want, err := filepath.Glob(filepath.Join(root, wafCorpus, "*.txt"))
	if err != nil || len(want) == 0 {
		t.Fatalf("the corpus folder %s: %v", wafCorpus, err)
	}
	got, err := fs.Glob(wafEmbedded, "wafcorpus/*.txt")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, w := range want {
		names = append(names, "wafcorpus/"+filepath.Base(w))
		a, err := os.ReadFile(filepath.Clean(w))
		if err != nil {
			t.Fatal(err)
		}
		if b, err := wafEmbedded.ReadFile("wafcorpus/" + filepath.Base(w)); err != nil || !bytes.Equal(a, b) {
			t.Errorf("internal/suite/wafcorpus/%s differs from %s or is missing (%v): copy the folder again", filepath.Base(w), w, err)
		}
	}
	if !slices.Equal(got, names) {
		t.Errorf("the corpus copy holds %v, the corpus folder %v", got, names)
	}
	xrd, err := os.ReadFile(filepath.Clean(filepath.Join(root, "platform", "crossplane-claims", "chart", "templates", "xrds", "webapplicationfirewall.yaml")))
	if err != nil {
		t.Fatal(err)
	}
	var enum string
	for _, l := range strings.Split(string(xrd), "\n") {
		if s := strings.TrimSpace(l); strings.HasPrefix(s, "enum: [NotProvenYet") {
			enum = s
		}
	}
	for _, r := range []string{wafNotComposed, wafUnreachable, wafProofFailed, wafPortsInUse} {
		if !strings.Contains(enum, " "+r+",") && !strings.HasSuffix(enum, " "+r+"]") {
			t.Errorf("the reason %s is not in the enum of status.reason (%q)", r, enum)
		}
	}
}
