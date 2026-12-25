package provisioner

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// overlaySitePacks repoints ProvidersDir and the module path at a folder that reads as the real
// packs, except that each pack named in declaring also declares the contract's
// regions[].siteTunnel in its registry entry: its output network_registry is
// the JSON of a registry of its own (a file site_tunnel.tf), whose entry has
// the key. Every other entry is a link to the real one, so the profiles, the
// contract and the shared files read as before.
func overlaySitePacks(t *testing.T, declaring ...string) {
	t.Helper()
	real, err := filepath.Abs(ProvidersDir)
	if err != nil {
		t.Fatal(err)
	}
	tmp := t.TempDir()
	entries, err := os.ReadDir(real)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		src, dst := filepath.Join(real, e.Name()), filepath.Join(tmp, e.Name())
		if !slices.Contains(declaring, e.Name()) {
			if err := os.Symlink(src, dst); err != nil {
				t.Fatal(err)
			}
			continue
		}
		files, err := os.ReadDir(src)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(dst, 0o700); err != nil {
			t.Fatal(err)
		}
		const registry, declared = "jsonencode(local.network_registry)", "jsonencode(local.network_registry_declared)"
		repointed := false
		for _, f := range files {
			from, to := filepath.Join(src, f.Name()), filepath.Join(dst, f.Name())
			if f.IsDir() {
				if err := os.Symlink(from, to); err != nil {
					t.Fatal(err)
				}
				continue
			}
			b, err := os.ReadFile(filepath.Clean(from))
			if err != nil {
				t.Fatal(err)
			}
			if f.Name() == "outputs.tf" && strings.Contains(string(b), registry) {
				b, repointed = []byte(strings.Replace(string(b), registry, declared, 1)), true
			}
			if err := os.WriteFile(to, b, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if !repointed {
			t.Fatalf("the outputs.tf of the pack of %q holds no %s", e.Name(), registry)
		}
		decl := "locals {\n  network_registry_declared = {\n    regions = [for r in var.regions : { code = r.code, siteTunnel = null }]\n  }\n}\n"
		if err := os.WriteFile(filepath.Join(dst, "site_tunnel.tf"), []byte(decl), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	prev := ProvidersDir
	ProvidersDir = tmp
	t.Cleanup(func() { ProvidersDir = prev })
	modulePathIn(t, tmp)
}

// The registries each group's module reports in the end-to-end test: the
// fixture's regions, each with its siteTunnel values as a pack outputs them.
const (
	e2eRegistryA = `{"regions":[{"code":"zone-tag-a","clusterID":1,"clusterName":"a-zone-tag-a","nodeCIDR":"10.0.0.0/16","podCIDR":"10.240.0.0/16","serviceCIDR":"10.96.0.0/16","edgeAddress":"192.0.2.20/32","egressAddresses":["192.0.2.21/32"],"meshEndpoint":{"ips":["192.0.2.22/32"],"port":2379},"siteTunnel":{"endpoint":"192.0.2.23","port":51820,"gatewayAddress":"10.0.0.10","tunnelAddress":"10.255.0.1/32"}}],"mtu":1450,"podSupernet":"10.240.0.0/12"}`
	e2eRegistryB = `{"regions":[{"code":"fsn1","clusterID":2,"clusterName":"b-fsn1","nodeCIDR":"10.1.0.0/16","podCIDR":"10.241.0.0/16","serviceCIDR":"10.97.0.0/16","edgeAddress":"198.51.100.50/32","egressAddresses":["198.51.100.51/32"],"meshEndpoint":{"ips":["198.51.100.52/32"],"port":2379},"siteTunnel":{"endpoint":"198.51.100.53","port":51821,"gatewayAddress":"10.1.0.10","tunnelAddress":"10.255.0.2/32"}}],"mtu":1400,"podSupernet":"10.240.0.0/12"}`
)

// TestTwoProviders_EndToEnd_Engine — the engine's half of the end-to-end test
// of a deployment of two providers, through Provision with the port double and
// the recording runner (no cloud, no binary): the request passes validation
// (each pack declares the site tunnel, each provider has its credentials), the
// engine runs the first group, the second, then the first again for the peer
// rules, merges the outputs, and the record hands the parent's wiring one
// entry per region with the contract's values. Each provider's credentials
// reach only its own adapter, checked by value. With the second pack declaring
// no site tunnel, validation refuses the request by name and no tofu command
// runs. The parent's half is TestTwoProviders_EndToEnd_Parent (package handler).
func TestTwoProviders_EndToEnd_Engine(t *testing.T) {
	provision := func(t *testing.T, declaring ...string) (*twoGroupFixture, *recordingRunner, *Result, error) {
		f := newTwoGroupFixture(t)
		overlaySitePacks(t, declaring...)
		f.p.ModulePath = filepath.Join(ProvidersDir, "hetzner")
		f.outA = tofuOutputDocument(t, map[string]any{
			"control_plane_ip": "192.0.2.10", "load_balancer_ip": "192.0.2.20", "console_load_balancer_ip": "192.0.2.30",
			"control_plane_ips_per_region": map[string]string{"zone-tag-a": "192.0.2.10"}, "network_registry": e2eRegistryA,
		})
		f.outB = tofuOutputDocument(t, map[string]any{
			"control_plane_ip": "198.51.100.40", "load_balancer_ip": "198.51.100.50", "console_load_balancer_ip": "198.51.100.60",
			"control_plane_ips_per_region": map[string]string{"fsn1": "198.51.100.40"}, "network_registry": e2eRegistryB,
		})
		f.req.BcpTopology = BcpTopologyActiveActive // two regions: Validate refuses single-region
		runner := f.runner(nil, nil)
		f.p.tofu = runner
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		events := make(chan Event, 4096)
		res, err := f.p.Provision(ctx, f.req, events)
		return f, runner, res, err
	}

	t.Run("accepted and handed over", func(t *testing.T) {
		f, runner, res, err := provision(t, "huawei", "hetzner")
		if err != nil {
			t.Fatalf("Provision: %v", err)
		}
		// The engine order: first group, second group, the first again.
		if got := f.sequence(runner.recorded()); !slices.Equal(got, []string{"A", "B", "A"}) {
			t.Errorf("engine order = %v, want [A B A]", got)
		}
		// The merged outputs and the hand-over to the parent's wiring.
		want := []RegistryEntry{
			{Group: f.groups[0].Provider, Code: "zone-tag-a", ClusterName: "a-zone-tag-a", ClusterID: 1, NodeCIDR: "10.0.0.0/16", PodCIDR: "10.240.0.0/16", MeshEndpoint: RegistryEndpoint{Port: 2379},
				SiteTunnel: &RegistrySiteTunnel{Endpoint: "192.0.2.23", Port: 51820, GatewayAddress: "10.0.0.10", TunnelAddress: "10.255.0.1/32"}},
			{Group: f.groups[1].Provider, Code: "fsn1", ClusterName: "b-fsn1", ClusterID: 2, NodeCIDR: "10.1.0.0/16", PodCIDR: "10.241.0.0/16", MeshEndpoint: RegistryEndpoint{Port: 2379},
				SiteTunnel: &RegistrySiteTunnel{Endpoint: "198.51.100.53", Port: 51821, GatewayAddress: "10.1.0.10", TunnelAddress: "10.255.0.2/32"}},
		}
		if got := res.RegistryEntries(f.req); !reflect.DeepEqual(got, want) {
			t.Errorf("hand-over entries = %+v\nwant %+v\n(registry %s)", got, want, res.NetworkRegistry)
		}
		if f.groups[0].Provider == f.groups[1].Provider {
			t.Errorf("both entries in one group %q", f.groups[0].Provider)
		}
		// One provider: the same record hands over nothing.
		one := f.req
		one.Regions = f.req.Regions[:1]
		if got := res.RegistryEntries(one); got != nil {
			t.Errorf("one provider: entries = %+v, want none", got)
		}
		// Each provider's credentials reached only its own adapter.
		secretsA := []string{"TESTAK1234567890", loadedAValue}
		secretsB := []string{"TEST-TOKEN-NOT-REAL", loadedBValue}
		f.mu.Lock()
		creds := maps.Clone(f.creds)
		f.mu.Unlock()
		var sawA, sawB bool
		for key, seen := range creds {
			for _, raw := range seen {
				for name, value := range raw {
					for _, s := range secretsA {
						if key == "fsn1" && strings.Contains(value, s) {
							t.Errorf("the second adapter got %s = a credential of the first provider", name)
						}
					}
					for _, s := range secretsB {
						if key == "zone-tag-a" && strings.Contains(value, s) {
							t.Errorf("the first adapter got %s = a credential of the second provider", name)
						}
					}
				}
				sawA = sawA || key == "zone-tag-a" && raw["access_key"] == "TESTAK1234567890" && raw["loaded_a_only"] == loadedAValue
				sawB = sawB || key == "fsn1" && raw["hcloud_token"] == "TEST-TOKEN-NOT-REAL" && raw["loaded_b_only"] == loadedBValue
			}
		}
		if !sawA || !sawB {
			t.Errorf("each adapter must get its own credentials: first %v, second %v", sawA, sawB)
		}
	})

	t.Run("a pack without the site tunnel is refused by name", func(t *testing.T) {
		_, runner, _, err := provision(t, "huawei")
		if err == nil || !strings.Contains(err.Error(), `provider "hetzner": its pack declares no regions[].siteTunnel of the contract`) {
			t.Fatalf("Provision: err = %v, want the refusal naming the pack", err)
		}
		if cmds := runner.recorded(); len(cmds) != 0 {
			t.Errorf("validation refused, yet %d tofu commands ran", len(cmds))
		}
	})
}
