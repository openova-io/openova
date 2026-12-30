package sitetunnel

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"k8s.io/apimachinery/pkg/runtime"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

// packEntryPath is a region entry exactly as a provider pack publishes it in
// its network registry. The packs' cross-feed tests (infra/providers/huawei
// and infra/providers/aws, tests/cross-feed.tftest.hcl) assert their published
// entry equals these files, so this test reads what the packs publish today,
// never a hand-written copy that keeps passing after a pack changes.
func packEntryPath(file string) string {
	// the package sits six folders below the repository root
	return filepath.Join("..", "..", "..", "..", "..", "..", "infra", "providers", "_shared", "testdata", file)
}

// packEntryJSON is one pack's published region entry.
func packEntryJSON(t *testing.T, file string) json.RawMessage {
	t.Helper()
	raw, err := os.ReadFile(packEntryPath(file)) //nolint:gosec // a fixed path inside the repository
	if err != nil {
		t.Fatalf("pack entry %s: %v", file, err)
	}
	var probe map[string]any
	if err := json.NewDecoder(bytes.NewReader(raw)).Decode(&probe); err != nil {
		t.Fatalf("pack entry %s: %v", file, err)
	}
	return raw
}

// The registry the engine hands the parent for a two-cloud pair, made of the
// entries the two packs publish, passes every check of the parent's site
// tunnel and wires each region to the other with the packs' own values: the
// tunnel address the gateway agent configures lies inside the node range the
// same entry announces, and the mesh port is the one the pack published.
func TestRun_PackPublishedPairEntriesWireBothRegions(t *testing.T) {
	first, second := packEntryJSON(t, "huawei-entry.json"), packEntryJSON(t, "aws-entry.json")
	registry, err := json.Marshal(map[string]any{"regions": []json.RawMessage{first, second}})
	if err != nil {
		t.Fatal(err)
	}
	req := provisioner.Request{Regions: []provisioner.RegionSpec{
		{Provider: "huawei", Code: "region-a", CloudRegion: "cloud-region-1"},
		{Provider: "aws", Code: "region-b", CloudRegion: "cloud-region-1"},
	}}
	regs := (&provisioner.Result{NetworkRegistry: string(registry)}).RegistryEntries(req)
	entries := EntriesOf(regs)
	if len(entries) != 2 {
		t.Fatalf("%d entries from the pack registry, want 2: %+v", len(entries), regs)
	}
	for i, e := range entries {
		if err := validEntry(e); err != nil {
			t.Errorf("entry %d (%s) as the pack publishes it is refused: %v", i, e.ClusterName, err)
		}
	}
	if entries[0].Group == "" || entries[1].Group == "" || entries[0].Group == entries[1].Group {
		t.Fatalf("groups %q and %q, want two different provider groups", entries[0].Group, entries[1].Group)
	}
	if t.Failed() {
		return
	}

	a, b := entries[0], entries[1]
	keyA, keyB := key(0x1a), key(0x1b)
	e := newEnvNames(t, []string{a.ClusterName, b.ClusterName}, entries, map[string][]runtime.Object{
		a.ClusterName: {status(keyA, fresh(b.ClusterName))},
		b.ClusterName: {status(keyB, fresh(a.ClusterName))},
	})
	if err := e.w.Run(context.Background()); err != nil {
		t.Fatalf("Run on the pack-published entries: %v", err)
	}
	single := func(addr string) string {
		if p, err := parseSingle(addr); err == nil {
			return p.String()
		}
		return addr
	}
	value := func(own, peer Entry, peerKey string) TunnelValue {
		return TunnelValue{NodeAddress: own.SiteTunnel.GatewayAddress, TunnelAddress: single(own.SiteTunnel.TunnelAddress),
			ListenPort: own.SiteTunnel.ListenPort, MTU: TunnelMTU, RouteMTU: PairMeshMTU,
			Peers: []TunnelPeer{{Name: peer.ClusterName, PublicKey: peerKey,
				Endpoint: fmt.Sprintf("%s:%d", peer.SiteTunnel.Endpoint, peer.SiteTunnel.ListenPort),
				NodeCIDR: peer.NodeCIDR, PodCIDR: peer.PodCIDR, TunnelAddress: single(peer.SiteTunnel.TunnelAddress),
				GatewayAddress: peer.SiteTunnel.GatewayAddress, Keepalive: Keepalive}}}
	}
	if got, want := e.tunnel(t, a.ClusterName), value(a, b, keyB); !reflect.DeepEqual(got, want) {
		t.Errorf("value of %s = %+v, want %+v", a.ClusterName, got, want)
	}
	if got, want := e.tunnel(t, b.ClusterName), value(b, a, keyA); !reflect.DeepEqual(got, want) {
		t.Errorf("value of %s = %+v, want %+v", b.ClusterName, got, want)
	}
}
