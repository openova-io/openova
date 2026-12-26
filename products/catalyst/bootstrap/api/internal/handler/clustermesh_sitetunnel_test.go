// Tests of the site tunnel step inside the ClusterMesh step: for regions in
// two provider groups the parent wires the tunnel and waits until it answers
// in both directions before the mesh is wired; a deployment whose regions sit
// in one provider group makes no new call at all.
package handler

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	ktesting "k8s.io/client-go/testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/sitetunnel"
)

// recorder is what both fakes (core and dynamic) offer.
type recorder interface {
	Actions() []ktesting.Action
	ClearActions()
}

// recordedCall is one call a fake received: its identity and the text it
// carried (a patch body or a created/updated object).
type recordedCall struct {
	id   string
	body string
}

func recordedCalls(t *testing.T, fx *testFixture) []recordedCall {
	t.Helper()
	var out []recordedCall
	collect := func(c any) {
		r, ok := c.(recorder)
		if !ok {
			t.Fatalf("client %T records no actions", c)
		}
		for _, a := range r.Actions() {
			call := recordedCall{}
			name := ""
			switch v := a.(type) {
			case ktesting.PatchAction:
				name, call.body = v.GetName(), string(v.GetPatch())
			case interface{ GetObject() runtime.Object }:
				if o, ok := v.GetObject().(metav1.Object); ok {
					name = o.GetName()
				}
				raw, _ := json.Marshal(v.GetObject())
				call.body = string(raw)
			case interface{ GetName() string }:
				name = v.GetName()
			}
			call.id = fmt.Sprintf("%s %s %s/%s", a.GetVerb(), a.GetResource().Resource, a.GetNamespace(), name)
			out = append(out, call)
		}
	}
	for _, c := range fx.clients {
		collect(c)
	}
	for _, c := range fx.dynClients {
		collect(c)
	}
	return out
}

func clearRecordedCalls(fx *testFixture) {
	for _, c := range fx.clients {
		c.(recorder).ClearActions()
	}
	for _, c := range fx.dynClients {
		c.(recorder).ClearActions()
	}
}

// fixtureSlots returns the fixture's region slots as the step builds them
// (the factories must be installed).
func fixtureSlots(t *testing.T, fx *testFixture) []regionSlot {
	t.Helper()
	slots := fx.handler.buildRegionSlots(fx.dep, fx.dep.Request.Regions, fx.dep.Result.RegistryEntries(fx.dep.Request), fx.primaryKubeconfigPath, fx.dep.secondaryKubeconfigPaths)
	if len(slots) != 2 {
		t.Fatalf("slots = %d, want 2", len(slots))
	}
	for _, s := range slots {
		if s.err != nil || s.clusterName == "" {
			t.Fatalf("slot %q: err=%v cluster=%q", s.key, s.err, s.clusterName)
		}
	}
	return slots
}

// tunnelEntries returns one registry entry per slot; groups[i] is the
// provider group of slot i.
func tunnelEntries(slots []regionSlot, groups ...string) []sitetunnel.Entry {
	out := make([]sitetunnel.Entry, len(slots))
	for i, s := range slots {
		out[i] = sitetunnel.Entry{
			Group:       groups[i],
			ClusterName: s.clusterName,
			NodeCIDR:    fmt.Sprintf("10.%d.0.0/16", i),
			PodCIDR:     fmt.Sprintf("10.%d.0.0/16", 100+i),
			MeshPort:    2379,
			SiteTunnel: &sitetunnel.Tunnel{
				Endpoint:       fmt.Sprintf("192.0.2.%d", 10+i),
				GatewayAddress: fmt.Sprintf("10.%d.0.10", i),
				TunnelAddress:  fmt.Sprintf("10.%d.255.1/32", i),
			},
		}
	}
	return out
}

// useSiteTunnelEntries gives region i of the deployment the provider group of
// entries[i] and the record the engine leaves behind (Result.NetworkRegistry,
// the contract's field names), so the wiring reads the entries from the record
// as it does in production. Entries all in one group read back as none.
func useSiteTunnelEntries(t *testing.T, fx *testFixture, entries []sitetunnel.Entry) {
	t.Helper()
	type region struct {
		Code         string         `json:"code"`
		ClusterName  string         `json:"clusterName"`
		NodeCIDR     string         `json:"nodeCIDR"`
		PodCIDR      string         `json:"podCIDR"`
		MeshEndpoint map[string]any `json:"meshEndpoint"`
		SiteTunnel   map[string]any `json:"siteTunnel"`
	}
	var regions []region
	for i, e := range entries {
		rs := &fx.dep.Request.Regions[i]
		rs.Provider = e.Group
		code := strings.TrimSpace(rs.Code)
		if code == "" {
			code = rs.CloudRegion
		}
		r := region{Code: code, ClusterName: e.ClusterName, NodeCIDR: e.NodeCIDR, PodCIDR: e.PodCIDR, MeshEndpoint: map[string]any{"port": e.MeshPort}}
		if st := e.SiteTunnel; st != nil {
			r.MeshEndpoint["ips"] = []string{st.GatewayAddress + "/32"}
			r.SiteTunnel = map[string]any{"endpoint": st.Endpoint, "port": st.ListenPort, "gatewayAddress": st.GatewayAddress, "tunnelAddress": st.TunnelAddress}
		}
		regions = append(regions, r)
	}
	b, err := json.Marshal(map[string]any{"regions": regions, "mtu": 1400})
	if err != nil {
		t.Fatal(err)
	}
	fx.dep.Result = &provisioner.Result{NetworkRegistry: string(b)}
}

func substituteOf(t *testing.T, fx *testFixture, kcPath, name string) map[string]string {
	t.Helper()
	ks, err := fx.dynClients[kcPath].Resource(fluxKustomizationGVR).Namespace(fluxSystemNamespace).
		Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Get %s/%s on %q: %v", fluxSystemNamespace, name, kcPath, err)
	}
	sub, _, _ := unstructured.NestedStringMap(ks.Object, "spec", "postBuild", "substitute")
	return sub
}

// tunnelProblemKeys are the keys only the site tunnel step writes, plus the
// MTU key no step of the parent may write.
var tunnelProblemKeys = []string{sitetunnel.KeyEnabled, sitetunnel.KeyTunnel, sitetunnel.KeyMeshEnabled, sitetunnel.KeyMeshPeers, "CILIUM_MTU"}

// TestAutoEstablishClusterMesh_OneProviderMakesNoTunnelCall — a deployment
// whose regions sit in one provider group makes exactly the calls it made
// before: with no record and with a record of an entry per region in the same
// group, the recorded calls are the same multiset, none touches the status
// object, the variables or sovereign-tls, and none carries a tunnel or mesh key.
func TestAutoEstablishClusterMesh_OneProviderMakesNoTunnelCall(t *testing.T) {
	run := func(t *testing.T, oneGroup bool) []recordedCall {
		fx := newTestFixture(t, []bool{true, true})
		defer installClusterMeshClientFactory(fx.clients)()
		defer installClusterMeshDynamicClientFactory(fx.dynClients)()
		if oneGroup {
			useSiteTunnelEntries(t, fx, tunnelEntries(fixtureSlots(t, fx), "g1", "g1"))
		}
		clearRecordedCalls(fx)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		statuses, converged, err := fx.handler.autoEstablishClusterMesh(ctx, fx.dep)
		if err != nil || !converged {
			t.Fatalf("autoEstablishClusterMesh: converged=%v err=%v", converged, err)
		}
		requireFullyMeshed(t, statuses)
		if hasClusterMeshEvent(fx.dep, "", "Site tunnel") {
			t.Errorf("a site tunnel event on a one-group deployment:\n%s", dumpClusterMeshEvents(fx.dep))
		}
		return recordedCalls(t, fx)
	}
	ids := func(calls []recordedCall) []string {
		out := make([]string, 0, len(calls))
		for _, c := range calls {
			out = append(out, c.id)
		}
		sort.Strings(out)
		return out
	}
	before := run(t, false)
	after := run(t, true)
	if got, want := strings.Join(ids(after), "\n"), strings.Join(ids(before), "\n"); got != want {
		t.Errorf("one-group entries changed the calls:\n got:\n%s\n want:\n%s", got, want)
	}
	for _, c := range append(before, after...) {
		for _, s := range []string{sitetunnel.StatusName, sitetunnel.VariablesName, sitetunnel.SovereignTLS} {
			if strings.Contains(c.id, s) {
				t.Errorf("call %q touches %s", c.id, s)
			}
		}
		for _, k := range tunnelProblemKeys {
			if strings.Contains(c.body, k) {
				t.Errorf("call %q carries %s", c.id, k)
			}
		}
	}
}

// TestAutoEstablishClusterMesh_SiteTunnelNotAnsweringHoldsTheMesh — regions
// in two provider groups whose gateways never answer: the step writes the
// tunnel keys, reports each region as not answering and staying up alone,
// returns an error, writes no mesh key and leaves the cnpg-pair gate off.
func TestAutoEstablishClusterMesh_SiteTunnelNotAnsweringHoldsTheMesh(t *testing.T) {
	fx := newTestFixture(t, []bool{true, true})
	defer installClusterMeshClientFactory(fx.clients)()
	defer installClusterMeshDynamicClientFactory(fx.dynClients)()
	slots := fixtureSlots(t, fx)
	useSiteTunnelEntries(t, fx, tunnelEntries(slots, "g1", "g2"))

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	statuses, converged, err := fx.handler.autoEstablishClusterMesh(ctx, fx.dep)
	if err == nil || converged || statuses != nil {
		t.Fatalf("got statuses=%v converged=%v err=%v, want an error and no statuses", statuses, converged, err)
	}
	if !strings.Contains(err.Error(), "not answering in both directions") {
		t.Errorf("err = %v", err)
	}
	for _, s := range slots {
		if !strings.Contains(err.Error(), strconv.Quote(s.clusterName)) {
			t.Errorf("err does not name cluster %q: %v", s.clusterName, err)
		}
		if !hasClusterMeshEvent(fx.dep, "warn", strconv.Quote(s.clusterName), "not answering", "stays up alone") {
			t.Errorf("no not-answering event for cluster %q:\n%s", s.clusterName, dumpClusterMeshEvents(fx.dep))
		}
		sub := substituteOf(t, fx, s.kubeconfigPath, bootstrapKitKustomizationName)
		if sub[sitetunnel.KeyEnabled] != "true" || sub[sitetunnel.KeyTunnel] == "" {
			t.Errorf("region %q: tunnel keys not written: %v", s.key, sub)
		}
		if _, ok := sub[sitetunnel.KeyMeshEnabled]; ok {
			t.Errorf("region %q: mesh wired although the tunnel never answered", s.key)
		}
		if _, ok := sub[clusterMeshCNPGPairSubstituteKey]; ok {
			t.Errorf("region %q: cnpg-pair gate flipped although the tunnel never answered", s.key)
		}
	}
}

// TestAutoEstablishClusterMesh_SiteTunnelNotAnsweringStillDeliversTheRegistry:
// the network registry travels before the site tunnel. A tunnel that does not
// answer ends every attempt, so a delivery behind it would never happen.
func TestAutoEstablishClusterMesh_SiteTunnelNotAnsweringStillDeliversTheRegistry(t *testing.T) {
	fx := newTestFixture(t, []bool{true, true})
	defer installClusterMeshClientFactory(fx.clients)()
	defer installClusterMeshDynamicClientFactory(fx.dynClients)()
	useSiteTunnelEntries(t, fx, tunnelEntries(fixtureSlots(t, fx), "g1", "g2"))
	writeNetworkRegistryState(t, fx)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, _, err := fx.handler.autoEstablishClusterMesh(ctx, fx.dep); err == nil || !strings.Contains(err.Error(), "not answering in both directions") {
		t.Fatalf("err = %v, want the tunnel step to fail", err)
	}
	if got := regionsGivenTheRegistry(fx); got != 2 {
		t.Errorf("%d of 2 regions were given the network registry although only the tunnel failed", got)
	}
}

// TestAutoEstablishClusterMesh_SiteTunnelAnsweringWiresMeshThenObserves —
// both gateways answer: the mesh keys land on sovereign-tls and bootstrap-kit
// with the peer dialled at its gateway address, the mesh is observed and the
// cnpg-pair gate flips. A private key planted in the status objects reaches
// no call and no event.
func TestAutoEstablishClusterMesh_SiteTunnelAnsweringWiresMeshThenObserves(t *testing.T) {
	const planted = "cHJpdmF0ZS1rZXktbmV2ZXItbGVhdmVzLXRoZS1yZWdpb24="
	fx := newTestFixture(t, []bool{true, true})
	defer installClusterMeshClientFactory(fx.clients)()
	slots := fixtureSlots(t, fx)
	entries := tunnelEntries(slots, "g1", "g2")
	useSiteTunnelEntries(t, fx, entries)

	keys := []string{
		base64.StdEncoding.EncodeToString([]byte(strings.Repeat("a", 32))),
		base64.StdEncoding.EncodeToString([]byte(strings.Repeat("b", 32))),
	}
	for i, s := range slots {
		peer := 1 - i
		// The tunnel keys as an earlier pass wrote them, so the step finds
		// nothing to change and the first probe decides.
		pe, pt := entries[peer], entries[peer].SiteTunnel
		value := []sitetunnel.TunnelValue{{
			NodeAddress:   entries[i].SiteTunnel.GatewayAddress,
			TunnelAddress: entries[i].SiteTunnel.TunnelAddress,
			ListenPort:    sitetunnel.DefaultListenPort, MTU: sitetunnel.TunnelMTU, RouteMTU: sitetunnel.PairMeshMTU,
			Peers: []sitetunnel.TunnelPeer{{
				Name: pe.ClusterName, PublicKey: keys[peer],
				Endpoint: net.JoinHostPort(pt.Endpoint, strconv.Itoa(sitetunnel.DefaultListenPort)),
				NodeCIDR: pe.NodeCIDR, PodCIDR: pe.PodCIDR, TunnelAddress: pt.TunnelAddress, GatewayAddress: pt.GatewayAddress,
				Keepalive: sitetunnel.Keepalive,
			}},
		}}
		encoded, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		sub := defaultBootstrapKitSubstitute()
		sub[sitetunnel.KeyEnabled] = "true"
		sub[sitetunnel.KeyTunnel] = string(encoded)
		tls := buildBootstrapKitKustomization(map[string]any{"SOVEREIGN_FQDN": "tcm.example.io"})
		tls.SetName(sitetunnel.SovereignTLS)
		fx.dynClients[s.kubeconfigPath] = newFakeKustomizationDynClient(t, buildBootstrapKitKustomization(sub), tls)

		peers, err := json.Marshal([]sitetunnel.PeerStatus{{Name: pe.ClusterName, LatestHandshake: time.Now().UTC().Format(time.RFC3339), PeerReachable: true}})
		if err != nil {
			t.Fatal(err)
		}
		cm := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Namespace: sitetunnel.StatusNamespace, Name: sitetunnel.StatusName},
			Data: map[string]string{sitetunnel.StatusKeyPublicKey: keys[i], sitetunnel.StatusKeyPeers: string(peers),
				sitetunnel.StatusKeyMTU: "1420", "privateKey": planted},
		}
		if _, err := fx.clients[s.kubeconfigPath].CoreV1().ConfigMaps(sitetunnel.StatusNamespace).Create(context.Background(), cm, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	defer installClusterMeshDynamicClientFactory(fx.dynClients)()
	clearRecordedCalls(fx)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	start := time.Now()
	statuses, converged, err := fx.handler.autoEstablishClusterMesh(ctx, fx.dep)
	if err != nil || !converged {
		t.Fatalf("autoEstablishClusterMesh: converged=%v err=%v\n%s", converged, err, dumpClusterMeshEvents(fx.dep))
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("step took %s: the first probe did not decide", d)
	}
	requireFullyMeshed(t, statuses)
	if !hasClusterMeshEvent(fx.dep, "info", "Site tunnel", "answering in both directions") {
		t.Errorf("no answering event:\n%s", dumpClusterMeshEvents(fx.dep))
	}
	for i, s := range slots {
		peer := entries[1-i]
		for _, name := range []string{sitetunnel.SovereignTLS, bootstrapKitKustomizationName} {
			sub := substituteOf(t, fx, s.kubeconfigPath, name)
			if sub[sitetunnel.KeyMeshEnabled] != "true" || sub[sitetunnel.KeyMeshAuthMode] != "cluster" {
				t.Errorf("region %q %s: mesh not wired: %v", s.key, name, sub)
			}
			var list []struct {
				Name string   `json:"name"`
				Port int      `json:"port"`
				IPs  []string `json:"ips"`
			}
			if err := json.Unmarshal([]byte(sub[sitetunnel.KeyMeshPeers]), &list); err != nil || len(list) != 1 ||
				list[0].Name != peer.ClusterName || list[0].Port != peer.MeshPort || len(list[0].IPs) != 1 || list[0].IPs[0] != peer.SiteTunnel.GatewayAddress {
				t.Errorf("region %q %s: mesh peers = %q, want %q at %s", s.key, name, sub[sitetunnel.KeyMeshPeers], peer.ClusterName, peer.SiteTunnel.GatewayAddress)
			}
		}
		assertGateFlipped(t, fx.dynClients[s.kubeconfigPath], s.key)
	}
	for _, c := range recordedCalls(t, fx) {
		if strings.Contains(c.body, sitetunnel.KeyTunnel) {
			t.Errorf("call %q rewrote unchanged tunnel keys", c.id)
		}
		if strings.Contains(c.body, planted) {
			t.Errorf("call %q carries the private key", c.id)
		}
		if strings.Contains(c.body, "CILIUM_MTU") {
			t.Errorf("call %q writes an MTU; the MTU is the pack's setting", c.id)
		}
	}
	for _, ev := range fx.dep.snapshotEvents() {
		if strings.Contains(ev.Message, planted) {
			t.Errorf("event carries the private key: %q", ev.Message)
		}
	}
}

// TestAutoEstablishClusterMesh_SaysWhyNoSiteTunnelIsWired: regions in two
// provider groups whose record holds no network registry are not linked, and
// the deployment's events say so instead of nothing.
func TestAutoEstablishClusterMesh_SaysWhyNoSiteTunnelIsWired(t *testing.T) {
	fx := newTestFixture(t, []bool{true, true})
	defer installClusterMeshClientFactory(fx.clients)()
	defer installClusterMeshDynamicClientFactory(fx.dynClients)()
	useSiteTunnelEntries(t, fx, tunnelEntries(fixtureSlots(t, fx), "g1", "g2"))
	fx.dep.Result.NetworkRegistry = ""
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, _, _ = fx.handler.autoEstablishClusterMesh(ctx, fx.dep)
	if !hasClusterMeshEvent(fx.dep, "warn", "Site tunnel", "no network registry") {
		t.Errorf("no event says why the site tunnel is missing:\n%s", dumpClusterMeshEvents(fx.dep))
	}
}
