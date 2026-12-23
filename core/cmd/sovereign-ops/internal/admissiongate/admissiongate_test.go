package admissiongate

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// region is an API server that behaves as the parts of Kubernetes the
// subcommand talks to: the kind is served once k3s was restarted with the
// drop-in, the policy appears after a forced upgrade, and a write of a
// Gateway's Service passes the policy.
type region struct {
	t          *testing.T
	host       string
	version    string
	served     bool
	peerServes bool
	policy     bool
	renders    bool
	broken     bool // k3s does not serve the kind with the drop-in either
	ports      map[string]int
	restarts   int
	forced     int
	writes     int
	self, peer *httptest.Server
}

func start(t *testing.T) *region {
	t.Helper()
	r := &region{t: t, host: t.TempDir(), version: "v1.35.10+k3s1", peerServes: true, renders: true,
		ports: map[string]int{"cilium-gateway-a": 31001, "cilium-gateway-b": 31002}}
	r.self = httptest.NewServer(http.HandlerFunc(r.answer))
	r.peer = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r.discovery(w, req, r.peerServes)
	}))
	oldServer, oldRestart, oldPause := localServer, restart, pause
	oldA, oldB, oldC := restartWait, renderWait, portsWait
	localServer, pause = r.self.URL, time.Millisecond
	restartWait, renderWait, portsWait = 50*time.Millisecond, 50*time.Millisecond, 50*time.Millisecond
	restart = func(_ context.Context, root string) ([]byte, error) {
		if root != r.host {
			t.Errorf("k3s restarted in the root %s", root)
		}
		r.restarts++
		b, err := os.ReadFile(filepath.Join(r.host, DropIn))
		r.served = err == nil && string(b) == Settings && !r.broken
		return nil, nil
	}
	t.Cleanup(func() {
		r.self.Close()
		r.peer.Close()
		localServer, restart, pause = oldServer, oldRestart, oldPause
		restartWait, renderWait, portsWait = oldA, oldB, oldC
	})
	return r
}

func (r *region) discovery(w http.ResponseWriter, req *http.Request, served bool) {
	switch req.URL.Path {
	case group + "v1":
		_, _ = io.WriteString(w, `{"resources":[{"name":"validatingadmissionpolicies"}]}`)
	case group + "v1beta1":
		if !served {
			http.NotFound(w, req)
			return
		}
		_, _ = io.WriteString(w, `{"resources":[{"name":"mutatingadmissionpolicies"}]}`)
	default:
		http.NotFound(w, req)
	}
}

func (r *region) service(name string) map[string]any {
	typ := "NodePort"
	if r.ports[name] == 0 {
		typ = "LoadBalancer"
	}
	return map[string]any{"metadata": map[string]any{"name": name},
		"spec": map[string]any{"type": typ, "ports": []any{map[string]any{"port": 443, "nodePort": r.ports[name]}}}}
}

func (r *region) answer(w http.ResponseWriter, req *http.Request) {
	const services = "/api/v1/namespaces/kube-system/services"
	send := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	if req.Header.Get("Authorization") != "Bearer t" {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	switch p := req.URL.Path; {
	case p == "/version":
		send(map[string]string{"gitVersion": r.version})
	case p == "/apis/discovery.k8s.io/v1/namespaces/default/endpointslices":
		var items []any
		for _, s := range []*httptest.Server{r.self, r.peer} {
			a := s.Listener.Addr().(*net.TCPAddr)
			items = append(items, map[string]any{"endpoints": []any{map[string]any{"addresses": []string{a.IP.String()}}}, "ports": []any{map[string]int{"port": a.Port}}})
		}
		send(map[string]any{"items": items})
	case p == group+"v1beta1/"+kind+"/gateway-policy" && r.policy:
		send(map[string]any{})
	case req.Method == http.MethodPatch && p == "/apis/helm.toolkit.fluxcd.io/v2/namespaces/flux-system/helmreleases/bp-cilium":
		var body struct {
			Metadata struct {
				Annotations map[string]string `json:"annotations"`
			} `json:"metadata"`
		}
		_ = json.NewDecoder(req.Body).Decode(&body)
		a := body.Metadata.Annotations
		if a["reconcile.fluxcd.io/forceAt"] == "" || a["reconcile.fluxcd.io/forceAt"] != a["reconcile.fluxcd.io/requestedAt"] {
			r.t.Errorf("helm-controller forces an upgrade only when both annotations hold one value, got %v", a)
		}
		r.forced++
		r.policy = r.renders && r.served
		send(map[string]any{})
	case req.Method == http.MethodGet && p == services:
		if req.URL.Query().Get("labelSelector") != gatewayLabel {
			r.t.Errorf("Services listed with the selector %q", req.URL.Query().Get("labelSelector"))
		}
		send(map[string]any{"items": []any{r.service("cilium-gateway-a"), r.service("cilium-gateway-b")}})
	case req.Method == http.MethodPatch && strings.HasPrefix(p, services+"/"):
		name := strings.TrimPrefix(p, services+"/")
		r.writes++
		if r.policy {
			r.ports[name] = 0
		}
		send(r.service(name))
	default:
		r.discovery(w, req, r.served)
	}
}

func (r *region) run() (string, error) {
	r.t.Helper()
	// The tests speak plain HTTP; the subcommand always asks for https.
	c := &client{token: "t", http: &http.Client{Transport: plain{}}}
	ev, err := converge(context.Background(), c, options{host: r.host, policy: "gateway-policy", releaseNamespace: "flux-system", releaseName: "bp-cilium", namespace: "kube-system"})
	return strings.Join(ev, "; "), err
}

type plain struct{}

func (plain) RoundTrip(req *http.Request) (*http.Response, error) {
	req.URL.Scheme = "http"
	return http.DefaultTransport.RoundTrip(req)
}

func (r *region) dropIn() bool {
	_, err := os.Stat(filepath.Join(r.host, DropIn))
	return err == nil
}

func TestAnInstalledRegionLosesItsNodePorts(t *testing.T) {
	r := start(t)
	ev, err := r.run()
	if err != nil {
		t.Fatal(err)
	}
	if r.restarts != 1 || r.forced != 1 || r.writes != 2 || r.ports["cilium-gateway-a"] != 0 || r.ports["cilium-gateway-b"] != 0 {
		t.Fatalf("restarts %d, forced upgrades %d, writes %d, ports %v", r.restarts, r.forced, r.writes, r.ports)
	}
	if !strings.Contains(ev, "node ports released: cilium-gateway-a, cilium-gateway-b") {
		t.Fatalf("evidence %q", ev)
	}
	b, err := os.ReadFile(filepath.Join(r.host, DropIn))
	if err != nil || string(b) != Settings {
		t.Fatalf("%s holds %q, %v", DropIn, b, err)
	}

	ev, err = r.run()
	if err != nil {
		t.Fatal(err)
	}
	if r.restarts != 1 || r.forced != 1 || r.writes != 2 {
		t.Fatalf("a second run changed something: restarts %d, forced upgrades %d, writes %d (%s)", r.restarts, r.forced, r.writes, ev)
	}
}

func TestAFreshInstallIsLeftAlone(t *testing.T) {
	r := start(t)
	r.served, r.policy = true, true
	r.ports = map[string]int{}
	if _, err := r.run(); err != nil {
		t.Fatal(err)
	}
	if r.restarts != 0 || r.forced != 0 || r.writes != 0 || r.dropIn() {
		t.Fatalf("restarts %d, forced upgrades %d, writes %d, drop-in %v", r.restarts, r.forced, r.writes, r.dropIn())
	}
}

func TestTheLastControlPlaneNodeCompletesTheChange(t *testing.T) {
	r := start(t)
	r.peerServes = false
	ev, err := r.run()
	if err != nil {
		t.Fatal(err)
	}
	if r.restarts != 1 || r.forced != 0 || r.writes != 0 || !strings.Contains(ev, "the last control-plane node completes") {
		t.Fatalf("restarts %d, forced upgrades %d, writes %d: %s", r.restarts, r.forced, r.writes, ev)
	}
}

func TestAServerWithoutTheBetaIsNotTouched(t *testing.T) {
	r := start(t)
	r.version = "v1.33.4+k3s1"
	ev, err := r.run()
	if err != nil {
		t.Fatal(err)
	}
	if r.restarts != 0 || r.dropIn() || !strings.Contains(ev, "Kubernetes 1.33") {
		t.Fatalf("restarts %d, drop-in %v: %s", r.restarts, r.dropIn(), ev)
	}
}

func TestAK3sThatDoesNotComeBackGetsItsOldConfiguration(t *testing.T) {
	r := start(t)
	r.broken = true
	if _, err := r.run(); err == nil || !strings.Contains(err.Error(), "restarted without it") {
		t.Fatalf("error %v", err)
	}
	if r.restarts != 2 || r.dropIn() {
		t.Fatalf("restarts %d, drop-in left %v", r.restarts, r.dropIn())
	}
}

func TestARestartThatFailsIsReported(t *testing.T) {
	r := start(t)
	restart = func(context.Context, string) ([]byte, error) {
		return []byte("no bus"), errors.New("exit status 1")
	}
	if _, err := r.run(); err == nil || !strings.Contains(err.Error(), "no bus") || r.dropIn() {
		t.Fatalf("error %v, drop-in left %v", err, r.dropIn())
	}
}

func TestAReleaseThatDoesNotCarryThePolicyIsReported(t *testing.T) {
	r := start(t)
	r.renders = false
	if _, err := r.run(); err == nil || !strings.Contains(err.Error(), "has not installed the policy") {
		t.Fatalf("error %v", err)
	}
	if r.writes != 0 {
		t.Fatalf("%d Services written without the policy", r.writes)
	}
}

func TestHoldsNodePort(t *testing.T) {
	for _, tc := range []struct {
		spec string
		want bool
	}{
		{`{"type":"NodePort","ports":[{"port":80}]}`, true},
		{`{"type":"LoadBalancer","ports":[{"port":80},{"port":443,"nodePort":31000}]}`, true},
		{`{"type":"LoadBalancer","healthCheckNodePort":31000}`, true},
		{`{"type":"LoadBalancer","ports":[{"port":80,"nodePort":0}]}`, false},
		{`{"type":"ClusterIP","ports":[{"port":80}]}`, false},
	} {
		var s service
		if err := json.Unmarshal([]byte(tc.spec), &s.Spec); err != nil {
			t.Fatal(err)
		}
		if s.holdsNodePort() != tc.want {
			t.Errorf("%s: holds a node port = %v", tc.spec, !tc.want)
		}
	}
}

func TestParse(t *testing.T) {
	good := []string{"--host", "/host", "--policy", "p", "--release", "ns/name", "--namespace", "kube-system"}
	if o, err := parse(good, io.Discard); err != nil || o.releaseNamespace != "ns" || o.releaseName != "name" {
		t.Fatalf("%+v, %v", o, err)
	}
	for i, bad := range [][]string{
		{}, {"x"}, append([]string{"--unknown"}, good...), append(append([]string{}, good...), "x"),
		{"--host", "host", "--policy", "p", "--release", "ns/name", "--namespace", "n"},
		{"--host", "/host", "--policy", "p", "--release", "name", "--namespace", "n"},
		{"--host", "/host", "--policy", "p", "--release", "a/b/c", "--namespace", "n"},
	} {
		if _, err := parse(bad, io.Discard); err == nil || err.Error() != usage {
			t.Errorf("case %s: error %v", strconv.Itoa(i), err)
		}
	}
}

func TestMainWithoutAServiceAccount(t *testing.T) {
	old := serviceAccount
	serviceAccount = t.TempDir()
	defer func() { serviceAccount = old }()
	if _, err := Main(context.Background(), []string{"--host", "/host", "--policy", "p", "--release", "ns/name", "--namespace", "n"}, io.Discard); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("error %v", err)
	}
}
