package suite

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// edgeFake is one region with two edge nodes and a third node. Each edge node
// has a front of its own; b's has the faults the knobs set.
type edgeFake struct {
	mu   sync.Mutex
	logs map[string][]string
	// faults of edge-b
	missing, mixed, open, denies, silent, noPod, down bool
	noEdge                                            bool
	ports                                             []int
}

const edgeBlock, edgeDetect = "console.example.com", "shop.example.com"

func (f *edgeFake) front(node string) http.Handler {
	b := node == "edge-b"
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		marked := strings.Contains(r.URL.RawQuery, "probe=")
		switch {
		case r.TLS.ServerName != r.Host && (!b || !f.mixed):
			w.WriteHeader(http.StatusMisdirectedRequest)
		case r.Host == edgeDetect && b && f.missing:
			w.WriteHeader(http.StatusNotFound)
		case marked && r.Host == edgeBlock && (!b || !f.open), marked && b && f.denies:
			w.WriteHeader(http.StatusForbidden)
		case marked && r.Host == edgeDetect && (!b || !f.silent):
			f.mu.Lock()
			f.logs[node] = append(f.logs[node], "Coraza: Warning. [uri "+r.URL.RequestURI()+"]")
			f.mu.Unlock()
		}
	})
}

func (f *edgeFake) kubectl(_ kube.Region, _ context.Context, _ io.Reader, args ...string) ([]byte, error) {
	proxy := func(node, phase string) obj {
		return obj{"metadata": obj{"name": "envoy-" + node, "namespace": "kube-system"}, "spec": obj{"nodeName": node}, "status": obj{"phase": phase}}
	}
	switch q := strings.Join(args, " "); {
	case q == "get nodes -o json":
		role := map[bool]string{false: "edge", true: "worker"}[f.noEdge]
		node := func(name, role string) obj {
			return obj{"metadata": obj{"name": name, "labels": obj{edgeLabel: role}}}
		}
		return []byte(kubeList(node("edge-b", role), node("worker", "worker"), node("edge-a", role))), nil
	case strings.HasPrefix(q, "get pods -A -l k8s-app=cilium-envoy"):
		return []byte(kubeList(proxy("worker", "Running"), proxy("edge-a", "Running"), proxy("edge-b", map[bool]string{false: "Running", true: "Pending"}[f.noPod]))), nil
	case strings.HasPrefix(q, "logs -n kube-system envoy-"):
		f.mu.Lock()
		defer f.mu.Unlock()
		return []byte(strings.Join(f.logs[strings.TrimPrefix(args[3], "envoy-")], "\n")), nil
	}
	return nil, errors.New("unexpected kubectl " + strings.Join(args, " "))
}

// TestEveryEdgeNodeIsAsked: the step passes when both edge nodes answer for both
// hosts, and a fault of the second node alone, which a request by name can miss,
// fails it with the node's name. The node of another role is not asked.
func TestEveryEdgeNodeIsAsked(t *testing.T) {
	if newWAFCheck().everyHost == nil {
		t.Error("the check of the run asks no node by itself")
	}
	corpus := []wafEntry{{Rule: 1, Method: "POST", Target: "/", Body: "x"}, {Rule: 930100, Method: "GET", Target: "/get?a=/../"}}
	for name, c := range map[string]struct {
		f       *edgeFake
		console bool
		want    string
	}{
		"both nodes answer":             {&edgeFake{}, false, ""},
		"both nodes, console's Gateway": {&edgeFake{}, true, ""},
		"a host is missing on one":      {&edgeFake{missing: true}, true, "edge-b: shop.example.com: a benign GET / answers HTTP 404"},
		"one does not judge":            {&edgeFake{open: true}, true, "edge-b: console.example.com: HTTP 200 for corpus rule 930100, not denied"},
		"one refuses in mode detect":    {&edgeFake{denies: true}, true, "edge-b: shop.example.com: HTTP 403, denied in mode detect"},
		"one judges nothing in detect":  {&edgeFake{silent: true}, true, "edge-b: shop.example.com: a corpus request passed and this node's log does not name it"},
		"one answers for another host":  {&edgeFake{mixed: true}, true, "edge-b: a request for shop.example.com with the TLS name console.example.com: HTTP 200"},
		"the front of one does not run": {&edgeFake{down: true}, true, "edge-b: console.example.com: "},
		"one has no running proxy":      {&edgeFake{noPod: true}, true, "edge-b: no running cilium-envoy Pod"},
		"the region has no edge node":   {&edgeFake{noEdge: true}, true, "region region-a has no node labelled " + edgeLabel + "=edge: not measured"},
	} {
		t.Run(name, func(t *testing.T) {
			f := c.f
			f.logs = map[string][]string{}
			at := map[string]string{}
			var transport http.RoundTripper
			for _, node := range []string{"edge-a", "edge-b"} {
				s := httptest.NewTLSServer(f.front(node))
				defer s.Close()
				at["pod/envoy-"+node], transport = s.Listener.Addr().String(), s.Client().Transport
				if node == "edge-b" && f.down {
					s.Close()
				}
			}
			check := wafCheck{kubectl: f.kubectl, transport: transport, now: time.Now, everyHost: func(_ context.Context, _ kube.Region, ns, target string, port int) (string, func(), error) {
				f.ports = append(f.ports, port)
				if at[target] == "" || ns != "kube-system" {
					return "", nil, errors.New("unexpected forward to " + ns + " " + target)
				}
				return at[target], func() {}, nil
			}}
			gateway, port := "cilium-gateway", 443
			if c.console {
				gateway, port = wafConsoleGateway, 8443
			}
			o := kube.Object{"spec": map[string]any{"gatewayRef": map[string]any{"name": gateway}}}
			err := check.edgeFronts(context.Background(), kube.Region{ID: "region-a"}, o, []string{edgeBlock, edgeDetect},
				map[string]string{edgeBlock: "block", edgeDetect: "detect"}, corpus, func(node, host int) string { return "probe=" + string(rune('a'+node)) + string(rune('a'+host)) + "-" }, Evidence{})
			switch {
			case c.want == "" && err != nil:
				t.Errorf("failed: %v", err)
			case c.want != "" && (err == nil || !strings.HasPrefix(err.Error(), c.want)):
				t.Errorf("got %v, want an error that starts with %q", err, c.want)
			}
			for _, p := range f.ports {
				if p != port {
					t.Errorf("port %d asked, want %d", p, port)
				}
			}
			if want := 2; c.want == "" && len(f.ports) != want {
				t.Errorf("%d nodes asked, want %d", len(f.ports), want)
			}
		})
	}
}
