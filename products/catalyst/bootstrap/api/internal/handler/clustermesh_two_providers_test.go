package handler

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/sitetunnel"
)

// twoProviderRecord gives the deployment two providers and the record the
// engine leaves behind (Result.NetworkRegistry, the contract's field names),
// and returns the entries the parent's wiring must take from it. No seam is
// replaced: the wiring reads the record through sitetunnel.EntriesOf.
func twoProviderRecord(t *testing.T, fx *testFixture) []sitetunnel.Entry {
	t.Helper()
	want := tunnelEntries(fixtureSlots(t, fx), "cloud-one", "cloud-two")
	for i := range want {
		want[i].SiteTunnel.ListenPort = sitetunnel.DefaultListenPort
	}
	useSiteTunnelEntries(t, fx, want)
	if got := sitetunnel.EntriesOf(fx.dep.Result.RegistryEntries(fx.dep.Request)); !reflect.DeepEqual(got, want) {
		t.Fatalf("hand-over: the wiring takes %+v from the record, want %+v", got, want)
	}
	return want
}

// TestTwoProviders_EndToEnd_Parent — the parent's half of the end-to-end test
// of a deployment of two providers (the engine's half is
// TestTwoProviders_EndToEnd_Engine): the record the engine leaves is handed to
// the parent's wiring through the real seam, the wiring writes the tunnel,
// probes it and wires the mesh only once the tunnel answers in both
// directions; with the tunnel not answering, both regions end up alone, the
// deployment's record says so and no mesh key is written.
func TestTwoProviders_EndToEnd_Parent(t *testing.T) {
	t.Run("answering", func(t *testing.T) {
		fx := newTestFixture(t, []bool{true, true})
		defer installClusterMeshClientFactory(fx.clients)()
		slots := fixtureSlots(t, fx)
		entries := twoProviderRecord(t, fx)
		keys := []string{
			base64.StdEncoding.EncodeToString([]byte(strings.Repeat("c", 32))),
			base64.StdEncoding.EncodeToString([]byte(strings.Repeat("d", 32))),
		}
		for i, s := range slots {
			peer := 1 - i
			pe, pt := entries[peer], entries[peer].SiteTunnel
			value := []sitetunnel.TunnelValue{{
				NodeAddress: entries[i].SiteTunnel.GatewayAddress, TunnelAddress: entries[i].SiteTunnel.TunnelAddress,
				ListenPort: sitetunnel.DefaultListenPort, MTU: sitetunnel.TunnelMTU, RouteMTU: sitetunnel.PairMeshMTU,
				Peers: []sitetunnel.TunnelPeer{{Name: pe.ClusterName, PublicKey: keys[peer],
					Endpoint: net.JoinHostPort(pt.Endpoint, strconv.Itoa(sitetunnel.DefaultListenPort)),
					NodeCIDR: pe.NodeCIDR, PodCIDR: pe.PodCIDR, TunnelAddress: pt.TunnelAddress, GatewayAddress: pt.GatewayAddress,
					Keepalive: sitetunnel.Keepalive}},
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
				Data:       map[string]string{sitetunnel.StatusKeyPublicKey: keys[i], sitetunnel.StatusKeyPeers: string(peers), sitetunnel.StatusKeyMTU: "1420"},
			}
			if _, err := fx.clients[s.kubeconfigPath].CoreV1().ConfigMaps(sitetunnel.StatusNamespace).Create(context.Background(), cm, metav1.CreateOptions{}); err != nil {
				t.Fatal(err)
			}
		}
		defer installClusterMeshDynamicClientFactory(fx.dynClients)()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		statuses, converged, err := fx.handler.autoEstablishClusterMesh(ctx, fx.dep)
		if err != nil || !converged {
			t.Fatalf("autoEstablishClusterMesh: converged=%v err=%v\n%s", converged, err, dumpClusterMeshEvents(fx.dep))
		}
		requireFullyMeshed(t, statuses)
		// The tunnel's passes and the probe come before the answer; the mesh
		// is wired after it.
		answered, lastTunnel := -1, -1
		for i, ev := range fx.dep.snapshotEvents() {
			if strings.Contains(ev.Message, "answering in both directions") && answered < 0 {
				answered = i
			}
			if strings.Contains(ev.Message, "Site tunnel") {
				lastTunnel = i
			}
		}
		if answered < 0 || answered != lastTunnel {
			t.Errorf("the answer (event %d) must close the tunnel's events (last %d):\n%s", answered, lastTunnel, dumpClusterMeshEvents(fx.dep))
		}
		for i, s := range slots {
			peer := entries[1-i]
			for _, name := range []string{sitetunnel.SovereignTLS, bootstrapKitKustomizationName} {
				sub := substituteOf(t, fx, s.kubeconfigPath, name)
				if sub[sitetunnel.KeyMeshEnabled] != "true" || !strings.Contains(sub[sitetunnel.KeyMeshPeers], strconv.Quote(peer.SiteTunnel.GatewayAddress)) {
					t.Errorf("region %q %s: mesh not wired to %s: %v", s.key, name, peer.SiteTunnel.GatewayAddress, sub)
				}
			}
			assertGateFlipped(t, fx.dynClients[s.kubeconfigPath], s.key)
		}
	})

	t.Run("not answering", func(t *testing.T) {
		fx := newTestFixture(t, []bool{true, true})
		defer installClusterMeshClientFactory(fx.clients)()
		defer installClusterMeshDynamicClientFactory(fx.dynClients)()
		slots := fixtureSlots(t, fx)
		twoProviderRecord(t, fx)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_, converged, err := fx.handler.autoEstablishClusterMesh(ctx, fx.dep)
		if err == nil || converged || !strings.Contains(err.Error(), "not answering in both directions") {
			t.Fatalf("converged=%v err=%v, want the not-answering error", converged, err)
		}
		for _, s := range slots {
			if !hasClusterMeshEvent(fx.dep, "warn", strconv.Quote(s.clusterName), "not answering", "stays up alone") {
				t.Errorf("the record does not say cluster %q stays up alone:\n%s", s.clusterName, dumpClusterMeshEvents(fx.dep))
			}
			sub := substituteOf(t, fx, s.kubeconfigPath, bootstrapKitKustomizationName)
			if sub[sitetunnel.KeyEnabled] != "true" {
				t.Errorf("region %q: tunnel keys not written: %v", s.key, sub)
			}
			if _, ok := sub[sitetunnel.KeyMeshEnabled]; ok {
				t.Errorf("region %q: mesh wired although the tunnel never answered", s.key)
			}
		}
	})
}
