package sitetunnel

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net"
	"net/netip"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kfake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

var (
	t0      = time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	pubA    = key(1)
	pubB    = key(2)
	pubB2   = key(3)
	privA   = key(9) // planted next to the public key; must never travel
	privTag = "PRIVATE-KEY-MARKER"
)

func key(b byte) string { return base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{b}, 32)) }

func entryA() Entry {
	return Entry{Group: "g1", ClusterName: "mesh-a", NodeCIDR: "10.10.0.0/16", PodCIDR: "10.110.0.0/16", MeshPort: 2379,
		SiteTunnel: &Tunnel{Endpoint: "203.0.113.10", GatewayAddress: "10.10.0.5", TunnelAddress: "10.10.255.1/32"}}
}

func entryB() Entry {
	return Entry{Group: "g2", ClusterName: "mesh-b", NodeCIDR: "10.20.0.0/16", PodCIDR: "10.120.0.0/16", MeshPort: 2379,
		SiteTunnel: &Tunnel{Endpoint: "198.51.100.20", GatewayAddress: "10.20.0.5", TunnelAddress: "10.20.255.1"}}
}

// env is a two-region deployment of fakes that record every call.
type env struct {
	w        Wiring
	core     map[string]*kfake.Clientset
	dyn      map[string]*dynamicfake.FakeDynamicClient
	dynCalls int
	events   []string
}

func newEnv(t *testing.T, entries []Entry, coreObjs map[string][]runtime.Object) *env {
	t.Helper()
	e := &env{core: map[string]*kfake.Clientset{}, dyn: map[string]*dynamicfake.FakeDynamicClient{}}
	for _, name := range []string{"mesh-a", "mesh-b"} {
		e.core[name] = kfake.NewClientset(coreObjs[name]...)
		e.dyn[name] = newDyn(kust(BootstrapKit), kust(SovereignTLS))
		e.w.Clusters = append(e.w.Clusters, Cluster{Key: strings.TrimPrefix(name, "mesh-"), Name: name, Kubeconfig: "/kc/" + name, Core: e.core[name]})
	}
	e.w.Entries = entries
	e.w.Dynamic = func(path string) (dynamic.Interface, error) {
		e.dynCalls++
		return e.dyn[strings.TrimPrefix(path, "/kc/")], nil
	}
	e.w.Write = func(ctx context.Context, dyn dynamic.Interface, name string, body []byte) error {
		_, err := dyn.Resource(kustomizationGVR).Namespace(FluxNamespace).Patch(ctx, name, types.MergePatchType, body, metav1.PatchOptions{})
		return err
	}
	e.w.Budget, e.w.Interval = 5*time.Second, 10*time.Millisecond
	e.w.Now = func() time.Time { return t0 }
	e.w.Emit = func(level, msg string) { e.events = append(e.events, level+": "+msg) }
	return e
}

func newDyn(objs ...runtime.Object) *dynamicfake.FakeDynamicClient {
	scheme := runtime.NewScheme()
	scheme.AddKnownTypeWithName(schema.GroupVersionKind{Group: kustomizationGVR.Group, Version: "v1", Kind: "Kustomization"}, &unstructured.Unstructured{})
	scheme.AddKnownTypeWithName(schema.GroupVersionKind{Group: kustomizationGVR.Group, Version: "v1", Kind: "KustomizationList"}, &unstructured.UnstructuredList{})
	return dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme, map[schema.GroupVersionResource]string{kustomizationGVR: "KustomizationList"}, objs...)
}

func kust(name string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "kustomize.toolkit.fluxcd.io/v1", "kind": "Kustomization",
		"metadata": map[string]any{"name": name, "namespace": FluxNamespace},
		"spec":     map[string]any{"postBuild": map[string]any{"substitute": map[string]any{"SOVEREIGN_FQDN": "t1.example.io"}}},
	}}
}

func status(pub string, peers ...PeerStatus) *corev1.ConfigMap {
	raw, _ := json.Marshal(peers)
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: StatusNamespace, Name: StatusName},
		Data:       map[string]string{StatusKeyPublicKey: pub, StatusKeyPeers: string(raw), "privateKey": privA, "private": privTag},
	}
}

func fresh(name string) PeerStatus {
	return PeerStatus{Name: name, LatestHandshake: t0.Add(-30 * time.Second).Format(time.RFC3339), PeerReachable: true}
}

// answering is the status of two gateways that hold a fresh handshake and reach each other.
func answering() map[string][]runtime.Object {
	return map[string][]runtime.Object{
		"mesh-a": {status(pubA, fresh("mesh-b"))},
		"mesh-b": {status(pubB, fresh("mesh-a"))},
	}
}

func (e *env) substitute(t *testing.T, cluster, name string) map[string]string {
	t.Helper()
	obj, err := e.dyn[cluster].Resource(kustomizationGVR).Namespace(FluxNamespace).Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get %s/%s: %v", cluster, name, err)
	}
	sub, _, err := unstructured.NestedStringMap(obj.Object, "spec", "postBuild", "substitute")
	if err != nil {
		t.Fatalf("substitute %s/%s: %v", cluster, name, err)
	}
	return sub
}

func (e *env) tunnel(t *testing.T, cluster string) TunnelValue {
	t.Helper()
	var v []TunnelValue
	if err := json.Unmarshal([]byte(e.substitute(t, cluster, BootstrapKit)[KeyTunnel]), &v); err != nil || len(v) != 1 {
		t.Fatalf("%s %s: %v (%d values)", cluster, KeyTunnel, err, len(v))
	}
	return v[0]
}

func (e *env) patches(cluster string) []k8stesting.PatchAction {
	var out []k8stesting.PatchAction
	for _, a := range e.dyn[cluster].Actions() {
		if p, ok := a.(k8stesting.PatchAction); ok {
			out = append(out, p)
		}
	}
	return out
}

func (e *env) callCount() (n int) {
	for _, name := range []string{"mesh-a", "mesh-b"} {
		n += len(e.core[name].Actions()) + len(e.dyn[name].Actions())
	}
	return n + e.dynCalls
}

func (e *env) noMeshKeys(t *testing.T) {
	t.Helper()
	for _, cluster := range []string{"mesh-a", "mesh-b"} {
		for _, a := range e.dyn[cluster].Actions() {
			if named, ok := a.(interface{ GetName() string }); !ok || named.GetName() == SovereignTLS {
				t.Errorf("%s: %s on %s before the tunnel answered", cluster, a.GetVerb(), a.GetResource().Resource)
			}
		}
		for _, a := range e.core[cluster].Actions() {
			if g, ok := a.(k8stesting.GetAction); ok && g.GetName() == VariablesName {
				t.Errorf("%s: mesh peers read before the tunnel answered", cluster)
			}
		}
		for _, name := range []string{BootstrapKit, SovereignTLS} {
			for k := range e.substitute(t, cluster, name) {
				if strings.HasPrefix(k, "CILIUM_MESH_") {
					t.Errorf("%s %s carries %s before the tunnel answered", cluster, name, k)
				}
			}
		}
	}
}

// With no entry pairing two groups the wiring makes no call at all: no
// client is built, nothing is read, nothing is written, nothing is emitted.
func TestRun_NoCrossGroupEntryMakesNoCall(t *testing.T) {
	sameGroup := entryB()
	sameGroup.Group = "g1"
	noTunnel := entryB()
	noTunnel.SiteTunnel = nil
	noGroup := entryB()
	noGroup.Group = ""
	cases := map[string][]Entry{
		"no entries":           nil,
		"one group":            {entryA(), sameGroup},
		"peer without tunnel":  {entryA(), noTunnel},
		"peer without a group": {entryA(), noGroup},
		"tunnels absent":       {{Group: "g1", ClusterName: "mesh-a"}, {Group: "g2", ClusterName: "mesh-b"}},
	}
	for name, entries := range cases {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, entries, answering())
			if err := e.w.Run(context.Background()); err != nil {
				t.Fatalf("Run: %v", err)
			}
			if n := e.callCount(); n != 0 {
				t.Fatalf("%d calls for a deployment with no cross-group entry, want 0", n)
			}
			if len(e.events) != 0 {
				t.Fatalf("events %q, want none", e.events)
			}
		})
	}
}

// An invalid entry or an unreachable region stops the run before any call.
func TestRun_InvalidEntryMakesNoCall(t *testing.T) {
	outside := entryB()
	outside.SiteTunnel = &Tunnel{Endpoint: "198.51.100.20", GatewayAddress: "10.20.0.5", TunnelAddress: "10.99.0.1/32"}
	wide := entryB()
	wide.SiteTunnel = &Tunnel{Endpoint: "198.51.100.20", GatewayAddress: "10.20.0.5", TunnelAddress: "10.20.255.0/24"}
	badEndpoint := entryB()
	badEndpoint.SiteTunnel = &Tunnel{Endpoint: "peer.example.io", GatewayAddress: "10.20.0.5", TunnelAddress: "10.20.255.1"}
	unknown := entryB()
	unknown.ClusterName = "mesh-z"
	for name, b := range map[string]Entry{"tunnel outside node range": outside, "tunnel not one address": wide, "endpoint not an address": badEndpoint, "no such cluster": unknown} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, []Entry{entryA(), b}, answering())
			if err := e.w.Run(context.Background()); err == nil {
				t.Fatal("Run accepted an invalid entry")
			}
			if n := e.callCount(); n != 0 {
				t.Fatalf("%d calls, want 0", n)
			}
		})
	}
	t.Run("unreachable region", func(t *testing.T) {
		e := newEnv(t, []Entry{entryA(), entryB()}, answering())
		e.w.Clusters[1].Err = errors.New("kubeconfig not found")
		err := e.w.Run(context.Background())
		if err == nil || !strings.Contains(err.Error(), `region "b"`) {
			t.Fatalf("Run = %v, want an error naming region b", err)
		}
		if n := e.callCount(); n != 0 {
			t.Fatalf("%d calls, want 0", n)
		}
	})
}

// Before any gateway has published, each region gets its own addresses and
// no peer; the run reports both regions and wires no mesh.
func TestRun_WritesOwnAddressesBeforeAnyPeerKey(t *testing.T) {
	e := newEnv(t, []Entry{entryA(), entryB()}, nil)
	e.w.Budget = 60 * time.Millisecond
	err := e.w.Run(context.Background())
	if err == nil {
		t.Fatal("Run succeeded with no gateway published")
	}
	for _, want := range []string{`region "a"`, `region "b"`, "no status object"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q lacks %q", err, want)
		}
	}
	sub := e.substitute(t, "mesh-a", BootstrapKit)
	if sub[KeyEnabled] != "true" {
		t.Errorf("%s = %q, want true", KeyEnabled, sub[KeyEnabled])
	}
	v := e.tunnel(t, "mesh-a")
	if v.NodeAddress != "10.10.0.5" || v.TunnelAddress != "10.10.255.1/32" || v.ListenPort != DefaultListenPort || v.Peers == nil || len(v.Peers) != 0 {
		t.Errorf("tunnel value of mesh-a = %+v", v)
	}
	if got := e.tunnel(t, "mesh-b").TunnelAddress; got != "10.20.255.1/32" {
		t.Errorf("tunnel address of mesh-b = %q, want the single-address prefix", got)
	}
	if _, ok := sub["CILIUM_MTU"]; ok {
		t.Error("CILIUM_MTU written; the MTU is the pack's setting, never the parent's")
	}
	e.noMeshKeys(t)
	warns := 0
	for _, ev := range e.events {
		if strings.HasPrefix(ev, "warn: ") && strings.Contains(ev, "stays up alone") {
			warns++
		}
	}
	if warns != 2 {
		t.Errorf("%d per-region warnings, want 2: %q", warns, e.events)
	}
}

// Once both gateways answer, each region carries only its peer's public
// key, endpoint and ranges, and then the mesh keys, merged into the in-pack
// peers by name.
func TestRun_WiresPeerThenMesh(t *testing.T) {
	objs := answering()
	objs["mesh-a"] = append(objs["mesh-a"], &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: FluxNamespace, Name: VariablesName},
		Data:       map[string]string{KeyMeshPeers: `[{"name":"mesh-a2","port":2379,"ips":["10.10.0.6"]},{"name":"mesh-b","port":1,"ips":["192.0.2.1"]}]`},
	})
	e := newEnv(t, []Entry{entryA(), entryB()}, objs)
	if err := e.w.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	want := TunnelPeer{Name: "mesh-b", PublicKey: pubB, Endpoint: "198.51.100.20:51820",
		AllowedIPs: []string{"10.20.0.0/16", "10.120.0.0/16", "10.20.255.1/32"}, PersistentKeepalive: Keepalive}
	if got := e.tunnel(t, "mesh-a").Peers; len(got) != 1 || !samePeer(got[0], want) {
		t.Fatalf("peers of mesh-a = %+v, want [%+v]", got, want)
	}
	if got := e.tunnel(t, "mesh-b").Peers; len(got) != 1 || got[0].PublicKey != pubA || got[0].Endpoint != "203.0.113.10:51820" {
		t.Fatalf("peers of mesh-b = %+v", got)
	}
	meshA := `[{"name":"mesh-a2","port":2379,"ips":["10.10.0.6"]},{"name":"mesh-b","port":2379,"ips":["10.20.0.5"]}]`
	meshB := `[{"name":"mesh-a","port":2379,"ips":["10.10.0.5"]}]`
	for cluster, peers := range map[string]string{"mesh-a": meshA, "mesh-b": meshB} {
		for _, name := range []string{SovereignTLS, BootstrapKit} {
			sub := e.substitute(t, cluster, name)
			if sub[KeyMeshEnabled] != "true" || sub[KeyMeshAuthMode] != "cluster" || sub[KeyMeshPeers] != peers {
				t.Errorf("%s %s mesh keys = %q %q %q, want true cluster %s", cluster, name, sub[KeyMeshEnabled], sub[KeyMeshAuthMode], sub[KeyMeshPeers], peers)
			}
		}
		// the mesh keys come after every tunnel write
		p := e.patches(cluster)
		last := p[len(p)-1]
		if !bytes.Contains(last.GetPatch(), []byte(KeyMeshEnabled)) {
			t.Errorf("%s: last patch is not the mesh wiring: %s", cluster, last.GetPatch())
		}
		for _, a := range p {
			if bytes.Contains(a.GetPatch(), []byte(KeyMeshEnabled)) && bytes.Contains(a.GetPatch(), []byte(KeyTunnel)) {
				t.Errorf("%s: tunnel and mesh keys in one patch", cluster)
			}
		}
	}
}

func samePeer(a, b TunnelPeer) bool {
	return a.Name == b.Name && a.PublicKey == b.PublicKey && a.Endpoint == b.Endpoint &&
		a.PersistentKeepalive == b.PersistentKeepalive && strings.Join(a.AllowedIPs, ",") == strings.Join(b.AllowedIPs, ",")
}

// The probe gates the mesh: a tunnel that does not answer in both
// directions wires no mesh key, and the error names only the region that is
// missing something.
func TestRun_ProbeGatesMesh(t *testing.T) {
	stale := fresh("mesh-a")
	stale.LatestHandshake = t0.Add(-10 * time.Minute).Format(time.RFC3339)
	unreachable := fresh("mesh-a")
	unreachable.PeerReachable = false
	cases := map[string]struct {
		b    *corev1.ConfigMap
		want string
	}{
		"stale handshake":       {status(pubB, stale), "last handshake"},
		"peer not reachable":    {status(pubB, unreachable), "not reachable through the tunnel"},
		"one direction only":    {status(pubB), "no handshake"},
		"no valid public key":   {status("not-a-key", fresh("mesh-a")), "no valid public key"},
		"handshake not a time":  {status(pubB, PeerStatus{Name: "mesh-a", LatestHandshake: "soon", PeerReachable: true}), "no handshake"},
		"status object missing": {nil, "no status object"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			objs := map[string][]runtime.Object{"mesh-a": {status(pubA, fresh("mesh-b"))}}
			if c.b != nil {
				objs["mesh-b"] = []runtime.Object{c.b}
			}
			e := newEnv(t, []Entry{entryA(), entryB()}, objs)
			e.w.Budget = 60 * time.Millisecond
			err := e.w.Run(context.Background())
			if err == nil {
				t.Fatal("Run wired the mesh through a tunnel that does not answer")
			}
			if !strings.Contains(err.Error(), `region "b"`) || !strings.Contains(err.Error(), c.want) {
				t.Errorf("error %q, want region b and %q", err, c.want)
			}
			if strings.Contains(err.Error(), `region "a"`) {
				t.Errorf("error %q names region a, which answers", err)
			}
			e.noMeshKeys(t)
		})
	}
	t.Run("context ends", func(t *testing.T) {
		e := newEnv(t, []Entry{entryA(), entryB()}, nil)
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		if err := e.w.Run(ctx); err == nil || !strings.Contains(err.Error(), "mesh not wired") {
			t.Fatalf("Run = %v, want the not-answering error", err)
		}
		e.noMeshKeys(t)
	})
}

// A changed key is rewritten; an unchanged state sends no patch; a status
// object briefly absent keeps the key written before.
func TestRun_KeyLifecycle(t *testing.T) {
	e := newEnv(t, []Entry{entryA(), entryB()}, answering())
	ctx := context.Background()
	if err := e.w.Run(ctx); err != nil {
		t.Fatalf("first Run: %v", err)
	}

	e.dyn["mesh-a"].ClearActions()
	e.dyn["mesh-b"].ClearActions()
	if err := e.w.Run(ctx); err != nil {
		t.Fatalf("unchanged Run: %v", err)
	}
	if n := len(e.patches("mesh-a")) + len(e.patches("mesh-b")); n != 0 {
		t.Fatalf("%d patches for an unchanged state, want 0", n)
	}

	if _, err := e.core["mesh-b"].CoreV1().ConfigMaps(StatusNamespace).Update(ctx, status(pubB2, fresh("mesh-a")), metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := e.w.Run(ctx); err != nil {
		t.Fatalf("Run after the key changed: %v", err)
	}
	if got := e.tunnel(t, "mesh-a").Peers; len(got) != 1 || got[0].PublicKey != pubB2 {
		t.Fatalf("peers of mesh-a = %+v, want the changed key", got)
	}

	if err := e.core["mesh-b"].CoreV1().ConfigMaps(StatusNamespace).Delete(ctx, StatusName, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	e.w.Budget = 60 * time.Millisecond
	if err := e.w.Run(ctx); err == nil {
		t.Fatal("Run succeeded with a status object missing")
	}
	if got := e.tunnel(t, "mesh-a").Peers; len(got) != 1 || got[0].PublicKey != pubB2 {
		t.Fatalf("peers of mesh-a = %+v, want the key written before", got)
	}
}

func withMTU(cm *corev1.ConfigMap, mtu string) *corev1.ConfigMap {
	cm.Data[StatusKeyMTU] = mtu
	return cm
}

// The parent writes no MTU; it only checks that the two sides' status
// objects report the same one. A difference, or one side reporting none, is
// reported by name and holds the mesh at once; equal values, or neither side
// reporting, wire it.
func TestRun_MTUDifferenceHoldsMesh(t *testing.T) {
	cases := map[string]struct {
		a, b string
		want string // "" when the mesh is wired
	}{
		"equal":                 {"1420", "1420", ""},
		"neither reports":       {"", "", ""},
		"different":             {"1420", "1500", `"1420", region "b" (cluster "mesh-b") reports "1500"`},
		"only one side reports": {"1420", "", `"1420", region "b" (cluster "mesh-b") reports ""`},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			objs := map[string][]runtime.Object{
				"mesh-a": {withMTU(status(pubA, fresh("mesh-b")), c.a)},
				"mesh-b": {withMTU(status(pubB, fresh("mesh-a")), c.b)},
			}
			e := newEnv(t, []Entry{entryA(), entryB()}, objs)
			err := e.w.Run(context.Background())
			// read after the call checks: the test's own reads are recorded too
			defer func() {
				for _, cluster := range []string{"mesh-a", "mesh-b"} {
					for _, name := range []string{BootstrapKit, SovereignTLS} {
						if _, ok := e.substitute(t, cluster, name)["CILIUM_MTU"]; ok {
							t.Errorf("%s %s carries CILIUM_MTU; the parent writes no MTU", cluster, name)
						}
					}
				}
			}()
			if c.want == "" {
				if err != nil {
					t.Fatalf("Run: %v", err)
				}
				if e.substitute(t, "mesh-a", SovereignTLS)[KeyMeshEnabled] != "true" {
					t.Fatal("mesh not wired with matching MTUs")
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), c.want) || !strings.Contains(err.Error(), `region "a" (cluster "mesh-a")`) {
				t.Fatalf("Run = %v, want an error naming both regions and %s", err, c.want)
			}
			warned := false
			for _, ev := range e.events {
				warned = warned || strings.HasPrefix(ev, "warn: ") && strings.Contains(ev, "tunnel MTU") && strings.Contains(ev, "mesh-b")
			}
			if !warned {
				t.Errorf("no warning naming the MTU difference: %q", e.events)
			}
			e.noMeshKeys(t)
		})
	}
}

// The parent never reads, moves or logs a private key: the status object is
// only read, and every value the fakes received is a public key, an
// endpoint, a range, an address, a name, a port or a fixed flag.
func TestRun_NeverPassesAPrivateKey(t *testing.T) {
	e := newEnv(t, []Entry{entryA(), entryB()}, answering())
	err := e.w.Run(context.Background())
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	seen := strings.Join(e.events, "\n")
	for _, cluster := range []string{"mesh-a", "mesh-b"} {
		for _, a := range e.core[cluster].Actions() {
			if a.GetVerb() != "get" {
				t.Errorf("%s: %s on %s; the status object is only read", cluster, a.GetVerb(), a.GetResource().Resource)
			}
		}
		for _, p := range e.patches(cluster) {
			seen += "\n" + string(p.GetPatch())
			var body struct {
				Spec struct {
					PostBuild struct {
						Substitute map[string]string `json:"substitute"`
					} `json:"postBuild"`
				} `json:"spec"`
			}
			if err := json.Unmarshal(p.GetPatch(), &body); err != nil {
				t.Fatalf("patch body: %v", err)
			}
			for k, v := range body.Spec.PostBuild.Substitute {
				switch k {
				case KeyTunnel:
					var values []map[string]any
					if err := json.Unmarshal([]byte(v), &values); err != nil {
						t.Fatalf("%s: %v", k, err)
					}
					for _, value := range values {
						allowed(t, value, "nodeAddress", "tunnelAddress", "listenPort", "peers")
						for _, peer := range value["peers"].([]any) {
							allowed(t, peer.(map[string]any), "name", "publicKey", "endpoint", "allowedIPs", "persistentKeepalive")
						}
					}
				case KeyMeshPeers:
					var peers []map[string]any
					if err := json.Unmarshal([]byte(v), &peers); err != nil {
						t.Fatalf("%s: %v", k, err)
					}
					for _, peer := range peers {
						allowed(t, peer, "name", "port", "ips")
					}
				case KeyEnabled, KeyMeshEnabled, KeyMeshAuthMode:
					if v != "true" && v != "cluster" {
						t.Errorf("%s = %q", k, v)
					}
				default:
					t.Errorf("key %s written; the wiring owns only its own keys", k)
				}
			}
		}
	}
	if strings.Contains(seen, privA) || strings.Contains(seen, privTag) {
		t.Fatal("a private key reached a fake or an event")
	}
}

// allowed checks an object's fields are only the named ones and every leaf
// is a public key, an address, a range, an endpoint, a name or a number.
func allowed(t *testing.T, obj map[string]any, fields ...string) {
	t.Helper()
	for k, v := range obj {
		if !contains(fields, k) {
			t.Errorf("field %q not allowed", k)
		}
		leaves(t, k, v)
	}
}

func leaves(t *testing.T, k string, v any) {
	t.Helper()
	switch x := v.(type) {
	case float64:
	case []any:
		if k == "peers" {
			return // checked field by field by the caller
		}
		for _, item := range x {
			leaves(t, k, item)
		}
	case string:
		if !publicValue(x) {
			t.Errorf("value %q of %q is not a public key, address, range, endpoint or name", x, k)
		}
	default:
		t.Errorf("value %v of %q has type %T", v, k, v)
	}
}

func publicValue(s string) bool {
	if s == pubA || s == pubB || s == pubB2 || s == "mesh-a" || s == "mesh-b" {
		return true
	}
	if _, err := netip.ParseAddr(s); err == nil {
		return true
	}
	if _, err := netip.ParsePrefix(s); err == nil {
		return true
	}
	if host, _, err := net.SplitHostPort(s); err == nil {
		_, err = netip.ParseAddr(host)
		return err == nil
	}
	return false
}

func contains(list []string, s string) bool {
	for _, item := range list {
		if item == s {
			return true
		}
	}
	return false
}
