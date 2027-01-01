package sitetunnel

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes"
	kfake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/crossregion"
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
	names    []string
}

func newEnv(t *testing.T, entries []Entry, coreObjs map[string][]runtime.Object) *env {
	t.Helper()
	return newEnvNames(t, []string{"mesh-a", "mesh-b"}, entries, coreObjs)
}

// newEnvNames is newEnv for regions whose clusters carry the given names;
// each region's key is the part of its name after the last dash.
func newEnvNames(t *testing.T, names []string, entries []Entry, coreObjs map[string][]runtime.Object) *env {
	t.Helper()
	e := &env{core: map[string]*kfake.Clientset{}, dyn: map[string]*dynamicfake.FakeDynamicClient{}, names: names}
	for _, name := range names {
		e.core[name] = kfake.NewClientset(coreObjs[name]...)
		e.dyn[name] = newDyn(kust(BootstrapKit), kust(SovereignTLS))
		e.w.Clusters = append(e.w.Clusters, Cluster{Key: name[strings.LastIndex(name, "-")+1:], Name: name, Kubeconfig: "/kc/" + name, Core: e.core[name]})
	}
	e.w.Entries = entries
	e.w.Dynamic = func(path string) (dynamic.Interface, error) {
		e.dynCalls++
		return e.dyn[strings.TrimPrefix(path, "/kc/")], nil
	}
	e.w.Write = func(ctx context.Context, c Cluster, dyn dynamic.Interface, kustomizations []string, values map[string]string) (bool, error) {
		return crossregion.Wiring{CallTimeout: time.Second}.Write(ctx, c.Core, dyn, kustomizations, values)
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
		"spec": map[string]any{"postBuild": map[string]any{
			"substitute":     map[string]any{"SOVEREIGN_FQDN": "t1.example.io"},
			"substituteFrom": []any{map[string]any{"kind": "ConfigMap", "name": crossregion.WiringConfigMap, "optional": true}},
		}},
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
	sub, err := crossregion.KitSubstitutes(context.Background(), e.core[cluster], obj, time.Second)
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

// written is the data of every write to the wiring's ConfigMap, in order.
func (e *env) written(t *testing.T, cluster string) (out []map[string]string) {
	t.Helper()
	for _, a := range e.core[cluster].Actions() {
		switch a := a.(type) {
		case k8stesting.CreateAction:
			out = append(out, a.GetObject().(*corev1.ConfigMap).Data)
		case k8stesting.PatchAction:
			var body struct {
				Data map[string]string `json:"data"`
			}
			if err := json.Unmarshal(a.GetPatch(), &body); err != nil {
				t.Fatalf("patch body: %v", err)
			}
			out = append(out, body.Data)
		}
	}
	return out
}

func (e *env) callCount() (n int) {
	for _, name := range e.names {
		n += len(e.core[name].Actions()) + len(e.dyn[name].Actions())
	}
	return n + e.dynCalls
}

func (e *env) noMeshKeys(t *testing.T) {
	t.Helper()
	for _, cluster := range e.names {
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

// Each missing or invalid field of a region's entry is refused by its
// registry name before anything is read or written, and so is an entry whose
// node or pod range overlaps another paired region's.
func TestRun_RefusesAnEntryFieldByName(t *testing.T) {
	with := func(change func(*Entry)) Entry {
		b := entryB()
		change(&b)
		return b
	}
	cases := map[string]struct {
		b    Entry
		want string
	}{
		"clusterName missing":     {with(func(b *Entry) { b.ClusterName = "" }), `entry 1 (group "g2"): clusterName is missing`},
		"clusterName repeated":    {with(func(b *Entry) { b.ClusterName = "mesh-a" }), `clusterName "mesh-a" is repeated`},
		"nodeCIDR missing":        {with(func(b *Entry) { b.NodeCIDR = "" }), "nodeCIDR is missing"},
		"nodeCIDR not a range":    {with(func(b *Entry) { b.NodeCIDR = "10.20.0.0" }), `nodeCIDR "10.20.0.0"`},
		"podCIDR missing":         {with(func(b *Entry) { b.PodCIDR = "" }), "podCIDR is missing"},
		"podCIDR not IPv4":        {with(func(b *Entry) { b.PodCIDR = "fd00::/64" }), `podCIDR "fd00::/64": not IPv4`},
		"meshPort missing":        {with(func(b *Entry) { b.MeshPort = 0 }), "meshPort is missing"},
		"meshPort not a port":     {with(func(b *Entry) { b.MeshPort = 70000 }), "meshPort 70000 is not a port"},
		"endpoint missing":        {with(func(b *Entry) { b.SiteTunnel.Endpoint = "" }), "siteTunnel.endpoint is missing"},
		"endpoint a name":         {with(func(b *Entry) { b.SiteTunnel.Endpoint = "peer.example.io" }), `siteTunnel.endpoint "peer.example.io"`},
		"gatewayAddress missing":  {with(func(b *Entry) { b.SiteTunnel.GatewayAddress = "" }), "siteTunnel.gatewayAddress is missing"},
		"gatewayAddress not IPv4": {with(func(b *Entry) { b.SiteTunnel.GatewayAddress = "fd00::5" }), `siteTunnel.gatewayAddress "fd00::5": not IPv4`},
		"gatewayAddress outside":  {with(func(b *Entry) { b.SiteTunnel.GatewayAddress = "10.99.0.5" }), "siteTunnel.gatewayAddress 10.99.0.5 lies outside nodeCIDR 10.20.0.0/16"},
		"tunnelAddress missing":   {with(func(b *Entry) { b.SiteTunnel.TunnelAddress = "" }), "siteTunnel.tunnelAddress is missing"},
		"tunnelAddress outside":   {with(func(b *Entry) { b.SiteTunnel.TunnelAddress = "10.99.0.1" }), "siteTunnel.tunnelAddress 10.99.0.1 lies outside nodeCIDR 10.20.0.0/16"},
		"listenPort not a port":   {with(func(b *Entry) { b.SiteTunnel.ListenPort = 70000 }), "siteTunnel.listenPort 70000 is not a port"},
		"pod ranges overlap":      {with(func(b *Entry) { b.PodCIDR = "10.110.0.0/16" }), `entries "mesh-a" and "mesh-b": podCIDR 10.110.0.0/16 of "mesh-a" overlaps podCIDR 10.110.0.0/16 of "mesh-b"`},
		"node and pod overlap":    {with(func(b *Entry) { b.PodCIDR = "10.10.0.0/20" }), `nodeCIDR 10.10.0.0/16 of "mesh-a" overlaps podCIDR 10.10.0.0/20 of "mesh-b"`},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, []Entry{entryA(), c.b}, answering())
			err := e.w.Run(context.Background())
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("Run = %v, want an error naming %s", err, c.want)
			}
			if n := e.callCount(); n != 0 {
				t.Fatalf("%d calls, want 0", n)
			}
		})
	}
	// Two regions of one group are both peers of the other group's region:
	// their ranges must not overlap either.
	t.Run("two peers of one region overlap", func(t *testing.T) {
		c := entryB()
		c.ClusterName = "mesh-c"
		c.SiteTunnel = &Tunnel{Endpoint: "198.51.100.30", GatewayAddress: "10.20.0.6", TunnelAddress: "10.20.255.2"}
		c.PodCIDR = "10.130.0.0/16"
		e := newEnvNames(t, []string{"mesh-a", "mesh-b", "mesh-c"}, []Entry{entryA(), entryB(), c}, answering())
		err := e.w.Run(context.Background())
		want := `entries "mesh-b" and "mesh-c": nodeCIDR 10.20.0.0/16 of "mesh-b" overlaps nodeCIDR 10.20.0.0/16 of "mesh-c"`
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("Run = %v, want an error naming %s", err, want)
		}
		if n := e.callCount(); n != 0 {
			t.Fatalf("%d calls, want 0", n)
		}
	})
	// A region without a site tunnel is never paired (see
	// TestRun_NoCrossGroupEntryMakesNoCall); the check itself still names it.
	if err := validEntry(Entry{ClusterName: "mesh-b", NodeCIDR: "10.20.0.0/16", PodCIDR: "10.120.0.0/16", MeshPort: 2379}); err == nil || !strings.Contains(err.Error(), "siteTunnel is missing") {
		t.Fatalf("validEntry = %v, want siteTunnel is missing", err)
	}
}

// update rewrites the golden file from the parent's real output.
var update = flag.Bool("update", false, "rewrite testdata/"+goldenName+" from the parent's output")

// goldenName is the parent's value for the first region of the two-region
// pair. The gateway agent's test (core/cmd/site-tunnel) and the chart's
// render test read this same file, so the three cannot drift apart.
const goldenName = "two-region-pair.json"

func pairEntries() []Entry {
	return []Entry{
		{Group: "g1", ClusterName: "pair-a", NodeCIDR: "10.10.0.0/16", PodCIDR: "10.42.0.0/16", MeshPort: 2379,
			SiteTunnel: &Tunnel{Endpoint: "203.0.113.10", GatewayAddress: "10.10.0.2", TunnelAddress: "10.10.255.1/32"}},
		{Group: "g2", ClusterName: "pair-b", NodeCIDR: "10.20.0.0/16", PodCIDR: "10.43.0.0/16", MeshPort: 2379,
			SiteTunnel: &Tunnel{Endpoint: "198.51.100.20", GatewayAddress: "10.20.0.10", TunnelAddress: "10.20.255.1/32"}},
	}
}

// The value the parent writes for the two-region pair is the golden file,
// byte for byte, and the other region's value is its mirror.
func TestRun_TwoRegionPairMatchesTheGoldenFile(t *testing.T) {
	keyA, keyB := key(0x0a), key(0x0b)
	e := newEnvNames(t, []string{"pair-a", "pair-b"}, pairEntries(), map[string][]runtime.Object{
		"pair-a": {status(keyA, fresh("pair-b"))},
		"pair-b": {status(keyB, fresh("pair-a"))},
	})
	if err := e.w.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	raw := e.substitute(t, "pair-a", BootstrapKit)[KeyTunnel]
	var values []TunnelValue
	if err := json.Unmarshal([]byte(raw), &values); err != nil {
		t.Fatalf("%s: %v", KeyTunnel, err)
	}
	// the re-encoding below loses nothing: it is the written value, indented
	if compact, _ := json.Marshal(values); string(compact) != raw {
		t.Fatalf("written value %s does not round-trip: %s", raw, compact)
	}
	got, err := json.MarshalIndent(struct {
		Tunnel []TunnelValue `json:"tunnel"`
	}{values}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	got = append(got, '\n')
	path := filepath.Join("testdata", goldenName)
	if *update {
		if err := os.MkdirAll("testdata", 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, got, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path) //nolint:gosec // a fixed path inside the package
	if err != nil {
		t.Fatalf("golden file: %v (run go test -run %s -update)", err, t.Name())
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("parent output differs from %s:\n%s\nwant:\n%s", path, got, want)
	}
	mirror := func(nodeAddr, tun, peer, pub, end, node, pod, ptun, pgw string) TunnelValue {
		return TunnelValue{NodeAddress: nodeAddr, TunnelAddress: tun, ListenPort: DefaultListenPort, MTU: TunnelMTU, RouteMTU: PairMeshMTU,
			Peers: []TunnelPeer{{Name: peer, PublicKey: pub, Endpoint: end, NodeCIDR: node, PodCIDR: pod, TunnelAddress: ptun, GatewayAddress: pgw, Keepalive: Keepalive}}}
	}
	wantA := mirror("10.10.0.2", "10.10.255.1/32", "pair-b", keyB, "198.51.100.20:51820", "10.20.0.0/16", "10.43.0.0/16", "10.20.255.1/32", "10.20.0.10")
	wantB := mirror("10.20.0.10", "10.20.255.1/32", "pair-a", keyA, "203.0.113.10:51820", "10.10.0.0/16", "10.42.0.0/16", "10.10.255.1/32", "10.10.0.2")
	if len(values) != 1 || !reflect.DeepEqual(values[0], wantA) {
		t.Errorf("value of pair-a = %+v, want %+v", values, wantA)
	}
	if got := e.tunnel(t, "pair-b"); !reflect.DeepEqual(got, wantB) {
		t.Errorf("value of pair-b = %+v, want %+v", got, wantB)
	}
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
	if v.NodeAddress != "10.10.0.5" || v.TunnelAddress != "10.10.255.1/32" || v.ListenPort != DefaultListenPort ||
		v.MTU != TunnelMTU || v.RouteMTU != PairMeshMTU || v.Peers == nil || len(v.Peers) != 0 {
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
	want := TunnelPeer{Name: "mesh-b", PublicKey: pubB, Endpoint: "198.51.100.20:51820", NodeCIDR: "10.20.0.0/16",
		PodCIDR: "10.120.0.0/16", TunnelAddress: "10.20.255.1/32", GatewayAddress: "10.20.0.5", Keepalive: Keepalive}
	if got := e.tunnel(t, "mesh-a").Peers; len(got) != 1 || got[0] != want {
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
		w := e.written(t, cluster)
		if len(w) < 2 || w[len(w)-1][KeyMeshEnabled] == "" {
			t.Fatalf("%s: last of %d writes is not the mesh wiring: %v", cluster, len(w), w)
		}
		for _, data := range w {
			if data[KeyMeshEnabled] != "" && data[KeyTunnel] != "" {
				t.Errorf("%s: tunnel and mesh keys in one write", cluster)
			}
		}
		// both Kustomizations are asked after the one mesh write, sovereign-tls first
		p := e.patches(cluster)
		if n := len(p); n < 2 || p[n-2].GetName() != SovereignTLS || p[n-1].GetName() != BootstrapKit {
			t.Errorf("%s: the mesh wiring did not ask sovereign-tls, then bootstrap-kit: %v", cluster, p)
		}
	}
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
		"stale handshake":       {status(pubB, stale), `last handshake with "mesh-a" at 2026-12-21T09:50:00Z`},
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
			// The first run writes the tunnel keys, and a region written in a
			// pass is reported until the next one. The budget is real time and
			// can end inside that first pass on a busy machine, so the run that
			// is judged is the second: it has nothing to write, and its first
			// pass, which the budget never cuts, already says it all.
			if err := e.w.Run(context.Background()); err == nil {
				t.Fatal("the first Run wired the mesh through a tunnel that does not answer")
			}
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
	e.core["mesh-a"].ClearActions()
	e.core["mesh-b"].ClearActions()
	if err := e.w.Run(ctx); err != nil {
		t.Fatalf("unchanged Run: %v", err)
	}
	if n := len(e.patches("mesh-a")) + len(e.patches("mesh-b")) + len(e.written(t, "mesh-a")) + len(e.written(t, "mesh-b")); n != 0 {
		t.Fatalf("%d writes for an unchanged state, want 0", n)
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

// deadGit is a crossregion.GitWiring whose server refuses every call.
type deadGit struct{ calls int }

func (g *deadGit) SetWiring(context.Context, kubernetes.Interface, map[string]string) (bool, error) {
	g.calls++
	return false, errors.New("the Git server does not answer")
}

// A working tunnel is reported as working while the Sovereign's Git is down.
func TestRun_AnsweringTunnelOutlivesAGitOutage(t *testing.T) {
	e := newEnv(t, []Entry{entryA(), entryB()}, answering())
	if err := e.w.Run(context.Background()); err != nil {
		t.Fatalf("first run: %v", err)
	}
	for _, name := range e.names {
		cms := e.core[name].CoreV1().ConfigMaps(FluxNamespace)
		cm, err := cms.Get(context.Background(), crossregion.WiringConfigMap, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		cm.Labels = map[string]string{"kustomize.toolkit.fluxcd.io/name": "sovereign-region"}
		if _, err := cms.Update(context.Background(), cm, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	git := &deadGit{}
	e.w.Budget = 200 * time.Millisecond
	e.w.Write = func(ctx context.Context, c Cluster, dyn dynamic.Interface, kustomizations []string, values map[string]string) (bool, error) {
		return crossregion.Wiring{Git: git, CallTimeout: time.Second}.Write(ctx, c.Core, dyn, kustomizations, values)
	}
	if err := e.w.Run(context.Background()); err != nil {
		t.Errorf("run while Git is down: %v", err)
	}
	if git.calls == 0 {
		t.Error("Git was never tried, so this proves nothing about its outage")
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
			if a.GetVerb() == "get" {
				continue
			}
			if a.GetNamespace() != FluxNamespace || a.GetResource().Resource != "configmaps" {
				t.Errorf("%s: %s on %s/%s; the status object is only read", cluster, a.GetVerb(), a.GetNamespace(), a.GetResource().Resource)
			}
		}
		for _, p := range e.patches(cluster) {
			if bytes.Contains(p.GetPatch(), []byte("postBuild")) {
				t.Errorf("%s: the Kustomization's own values were patched: %s", cluster, p.GetPatch())
			}
		}
		w := e.written(t, cluster)
		if len(w) == 0 {
			t.Fatalf("%s: nothing written", cluster)
		}
		for _, data := range w {
			for k, v := range data {
				seen += "\n" + k + "=" + v
				switch k {
				case KeyTunnel:
					var values []map[string]any
					if err := json.Unmarshal([]byte(v), &values); err != nil {
						t.Fatalf("%s: %v", k, err)
					}
					for _, value := range values {
						allowed(t, value, "nodeAddress", "tunnelAddress", "listenPort", "mtu", "routeMTU", "peers")
						for _, peer := range value["peers"].([]any) {
							allowed(t, peer.(map[string]any), "name", "publicKey", "endpoint", "nodeCIDR", "podCIDR", "tunnelAddress", "gatewayAddress", "keepalive")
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
