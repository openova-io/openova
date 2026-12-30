package main

import (
	"io"
	"log/slog"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"sigs.k8s.io/yaml"
)

// parentGolden is the parent's output for the two-region pair, the file the
// parent's own test compares its real output with. The agent reads the SAME
// file, so the writer and the reader cannot drift apart again.
const parentGolden = "../../../products/catalyst/bootstrap/api/internal/sitetunnel/testdata/two-region-pair.json"

func specYAML(t *testing.T, specs ...TunnelSpec) []byte {
	t.Helper()
	b, err := yaml.Marshal(File{Tunnel: specs})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestParseConfigValid(t *testing.T) {
	pub := mustKey(t).PublicKey()
	got, err := parseConfig(specYAML(t, testSpec(pub.String())))
	if err != nil {
		t.Fatal(err)
	}
	if got.NodeAddress != netip.MustParseAddr("10.10.0.5") ||
		got.TunnelAddress != netip.MustParsePrefix("10.99.0.1/32") ||
		got.ListenPort != 51820 || got.MTU != 1400 || got.RouteMTU != 1380 {
		t.Errorf("tunnel %+v", got)
	}
	if len(got.Peers) != 1 {
		t.Fatalf("peers %+v", got.Peers)
	}
	p := got.Peers[0]
	wantAllowed := []netip.Prefix{
		netip.MustParsePrefix("10.20.0.0/16"),
		netip.MustParsePrefix("10.244.0.0/16"),
		netip.MustParsePrefix("10.99.0.2/32"),
	}
	if p.Name != "region-b" || p.PublicKey != pub ||
		p.Endpoint != netip.MustParseAddrPort("198.51.100.7:51820") ||
		!slices.Equal(p.AllowedIPs, wantAllowed) ||
		p.NodeCIDR != wantAllowed[0] || p.PodCIDR != wantAllowed[1] || p.TunnelAddress != wantAllowed[2] ||
		p.GatewayAddress != netip.MustParseAddr("10.20.0.5") ||
		p.Keepalive != 25*time.Second {
		t.Errorf("peer %+v", p)
	}
}

func TestParseConfigForms(t *testing.T) {
	pub := mustKey(t).PublicKey().String()

	// No pairing: no tunnel.
	for _, data := range []string{"", "tunnel: []\n", "{}\n"} {
		got, err := parseConfig([]byte(data))
		if err != nil || got != nil {
			t.Errorf("%q: %+v, %v; want no tunnel", data, got, err)
		}
	}

	// A plain tunnel address and a /32 are the same; ranges are masked; zero
	// keepalive and zero routeMTU are allowed.
	s := testSpec(pub)
	s.TunnelAddress = "10.99.0.1"
	s.RouteMTU = 0
	s.Peers[0].TunnelAddress = "10.99.0.2/32"
	s.Peers[0].NodeCIDR = "10.20.3.4/16"
	s.Peers[0].Keepalive = 0
	got, err := parseConfig(specYAML(t, s))
	if err != nil {
		t.Fatal(err)
	}
	if got.TunnelAddress != netip.MustParsePrefix("10.99.0.1/32") ||
		got.Peers[0].AllowedIPs[0] != netip.MustParsePrefix("10.20.0.0/16") ||
		got.Peers[0].AllowedIPs[2] != netip.MustParsePrefix("10.99.0.2/32") ||
		got.Peers[0].Keepalive != 0 || got.RouteMTU != 0 {
		t.Errorf("tunnel %+v", got)
	}
	// Zero peers are allowed.
	s = testSpec(pub)
	s.Peers = nil
	if got, err := parseConfig(specYAML(t, s)); err != nil || len(got.Peers) != 0 {
		t.Errorf("no peers: %+v, %v", got, err)
	}
}

// secondPeer is a peer that overlaps nothing of testSpec.
func secondPeer(pub string) PeerSpec {
	return PeerSpec{
		Name: "region-c", PublicKey: pub, Endpoint: "203.0.113.4:51820",
		NodeCIDR: "10.30.0.0/16", PodCIDR: "10.245.0.0/16",
		TunnelAddress: "10.99.0.3", GatewayAddress: "10.30.0.5", Keepalive: 25,
	}
}

type rejectCase struct {
	name   string
	mutate func(s *TunnelSpec)
	want   string
}

func runRejects(t *testing.T, pub string, cases []rejectCase) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := testSpec(pub)
			tc.mutate(&s)
			got, err := parseConfig(specYAML(t, s))
			if err == nil {
				t.Fatalf("accepted: %+v", got)
			}
			if got != nil {
				t.Errorf("a tunnel came back with the error: %+v", got)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q; want it to say %q", err, tc.want)
			}
		})
	}
}

func TestParseConfigRejects(t *testing.T) {
	pub := mustKey(t).PublicKey().String()
	second := secondPeer(mustKey(t).PublicKey().String())
	runRejects(t, pub, []rejectCase{
		{"node address", func(s *TunnelSpec) { s.NodeAddress = "node-a" }, "nodeAddress: "},
		{"node address IPv6", func(s *TunnelSpec) { s.NodeAddress = "fd00::5" }, "nodeAddress: \"fd00::5\" is not an IPv4 address"},
		{"tunnel address range", func(s *TunnelSpec) { s.TunnelAddress = "10.99.0.0/24" }, "tunnelAddress: \"10.99.0.0/24\" is not one IPv4 address"},
		{"listen port zero", func(s *TunnelSpec) { s.ListenPort = 0 }, "listenPort 0 is not a port"},
		{"listen port high", func(s *TunnelSpec) { s.ListenPort = 65536 }, "listenPort 65536 is not a port"},
		{"mtu", func(s *TunnelSpec) { s.MTU = 0 }, "mtu 0 is not above zero"},
		{"route mtu", func(s *TunnelSpec) { s.RouteMTU = -1 }, "routeMTU -1 is below zero"},
		{"peer keepalive", func(s *TunnelSpec) { s.Peers[0].Keepalive = -1 }, "peers[0]: keepalive -1 is below zero"},
		{"peer name", func(s *TunnelSpec) { s.Peers[0].Name = " " }, "peers[0]: name is empty"},
		{"peer key", func(s *TunnelSpec) { s.Peers[0].PublicKey = "not-a-key" }, "peers[0]: publicKey: "},
		{"peer endpoint", func(s *TunnelSpec) { s.Peers[0].Endpoint = "198.51.100.7" }, "peers[0]: endpoint: "},
		{"peer endpoint port", func(s *TunnelSpec) { s.Peers[0].Endpoint = "198.51.100.7:0" }, "peers[0]: endpoint \"198.51.100.7:0\" is not an IPv4 address and port"},
		{"peer endpoint IPv6", func(s *TunnelSpec) { s.Peers[0].Endpoint = "[2001:db8::7]:51820" }, "is not an IPv4 address and port"},
		{"node range", func(s *TunnelSpec) { s.Peers[0].NodeCIDR = "10.20.0.0" }, "peers[0]: nodeCIDR \"10.20.0.0\" is not an IPv4 range"},
		{"pod range", func(s *TunnelSpec) { s.Peers[0].PodCIDR = "fd00::/64" }, "peers[0]: podCIDR \"fd00::/64\" is not an IPv4 range"},
		{"peer tunnel address", func(s *TunnelSpec) { s.Peers[0].TunnelAddress = "" }, "peers[0]: tunnelAddress: "},
		{"gateway address", func(s *TunnelSpec) { s.Peers[0].GatewayAddress = "10.20.0.0/16" }, "peers[0]: gatewayAddress: "},
		{"name twice", func(s *TunnelSpec) {
			p := second
			p.Name = "region-b"
			s.Peers = append(s.Peers, p)
		}, "peers[1]: the name \"region-b\" is given twice"},
		{"key twice", func(s *TunnelSpec) {
			p := second
			p.PublicKey = pub
			s.Peers = append(s.Peers, p)
		}, "peers[1]: the public key of \"region-c\" is given twice"},
	})

	// Every fault is reported at once.
	s := testSpec(pub)
	s.ListenPort, s.MTU = 0, 0
	_, err := parseConfig(specYAML(t, s))
	if err == nil || !strings.Contains(err.Error(), "listenPort 0") || !strings.Contains(err.Error(), "mtu 0") {
		t.Errorf("error %v; want both faults", err)
	}
}

// Rule 1: a peer's node or pod range that overlaps this region's OWN ranges
// (its node address and its tunnel address) is refused.
func TestParseConfigRefusesAPeerRangeOverlappingTheOwnRanges(t *testing.T) {
	pub := mustKey(t).PublicKey().String()
	runRejects(t, pub, []rejectCase{
		{"node range holds the own node address", func(s *TunnelSpec) { s.Peers[0].NodeCIDR = "10.10.0.0/16" },
			"peers[0]: nodeCIDR 10.10.0.0/16 of \"region-b\" overlaps the own nodeAddress 10.10.0.5"},
		{"pod range holds the own tunnel address", func(s *TunnelSpec) { s.Peers[0].PodCIDR = "10.99.0.0/24" },
			"peers[0]: podCIDR 10.99.0.0/24 of \"region-b\" overlaps the own tunnelAddress 10.99.0.1"},
	})
}

// Rule 2: two different peers whose ranges overlap are refused.
func TestParseConfigRefusesTwoPeersOverlappingEachOther(t *testing.T) {
	pub := mustKey(t).PublicKey().String()
	second := secondPeer(mustKey(t).PublicKey().String())
	runRejects(t, pub, []rejectCase{
		{"pod ranges", func(s *TunnelSpec) {
			p := second
			p.PodCIDR = "10.244.128.0/17"
			s.Peers = append(s.Peers, p)
		}, "peers[1]: podCIDR 10.244.128.0/17 of \"region-c\" overlaps podCIDR 10.244.0.0/16 of the peer \"region-b\""},
		{"tunnel address inside the other peer's node range", func(s *TunnelSpec) {
			p := second
			p.TunnelAddress = "10.20.0.9"
			s.Peers = append(s.Peers, p)
		}, "peers[1]: tunnelAddress 10.20.0.9/32 of \"region-c\" overlaps nodeCIDR 10.20.0.0/16 of the peer \"region-b\""},
		{"same tunnel address", func(s *TunnelSpec) {
			p := second
			p.TunnelAddress = "10.99.0.2"
			s.Peers = append(s.Peers, p)
		}, "peers[1]: tunnelAddress 10.99.0.2/32 of \"region-c\" overlaps tunnelAddress 10.99.0.2/32 of the peer \"region-b\""},
	})
}

// Rule 3: a peer's tunnel /32 inside that SAME peer's node range is the design
// and is accepted.
func TestParseConfigAcceptsAPeerTunnelAddressInsideItsOwnNodeRange(t *testing.T) {
	s := testSpec(mustKey(t).PublicKey().String())
	s.Peers[0].TunnelAddress = "10.20.255.1/32"
	got, err := parseConfig(specYAML(t, s))
	if err != nil {
		t.Fatalf("refused: %v", err)
	}
	want := []netip.Prefix{
		netip.MustParsePrefix("10.20.0.0/16"),
		netip.MustParsePrefix("10.244.0.0/16"),
		netip.MustParsePrefix("10.20.255.1/32"),
	}
	if !slices.Equal(got.Peers[0].AllowedIPs, want) {
		t.Errorf("allowed %v; want %v", got.Peers[0].AllowedIPs, want)
	}
}

// Rule 4: a peer's tunnel /32 equal to the own tunnel address, or inside the
// OWN ranges (the own node address), is refused.
func TestParseConfigRefusesAPeerTunnelAddressThatIsOwn(t *testing.T) {
	pub := mustKey(t).PublicKey().String()
	runRejects(t, pub, []rejectCase{
		{"the own tunnel address", func(s *TunnelSpec) { s.Peers[0].TunnelAddress = "10.99.0.1" },
			"peers[0]: tunnelAddress 10.99.0.1/32 of \"region-b\" is the own tunnelAddress"},
		{"the own node address", func(s *TunnelSpec) { s.Peers[0].TunnelAddress = "10.10.0.5/32" },
			"peers[0]: tunnelAddress 10.10.0.5/32 of \"region-b\" is the own nodeAddress"},
	})
}

// The parent's golden file for the two-region pair is read by the same parser
// and passes the same checks: one fixture, read by the parent, the agent and
// the chart.
func TestParseConfigReadsTheParentsGoldenFile(t *testing.T) {
	data, err := os.ReadFile(filepath.FromSlash(parentGolden))
	if err != nil {
		t.Fatal(err)
	}
	got, err := parseConfig(data)
	if err != nil {
		t.Fatalf("the parent's output is refused: %v", err)
	}
	if got == nil {
		t.Fatal("the parent's output holds no tunnel")
	}
	if got.NodeAddress != netip.MustParseAddr("10.10.0.2") ||
		got.TunnelAddress != netip.MustParsePrefix("10.10.255.1/32") ||
		got.ListenPort != 51820 || got.MTU != 1420 || got.RouteMTU != 0 {
		t.Errorf("tunnel %+v", got)
	}
	if len(got.Peers) != 1 {
		t.Fatalf("peers %+v", got.Peers)
	}
	p := got.Peers[0]
	want := []netip.Prefix{
		netip.MustParsePrefix("10.20.0.0/16"),
		netip.MustParsePrefix("10.43.0.0/16"),
		netip.MustParsePrefix("10.20.255.1/32"),
	}
	if p.Name != "pair-b" ||
		p.Endpoint != netip.MustParseAddrPort("198.51.100.20:51820") ||
		!slices.Equal(p.AllowedIPs, want) ||
		p.GatewayAddress != netip.MustParseAddr("10.20.0.10") ||
		p.Keepalive != 25*time.Second {
		t.Errorf("peer %+v", p)
	}
}

func TestProbePortFlagIsRefusedByName(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	for _, port := range []string{"0", "65536"} {
		_, err := newAgent("site-tunnel", []string{"-node-ip", "10.10.0.5", "-probe-port", port}, log)
		if err == nil || !strings.Contains(err.Error(), "the probe port "+port+" (flag -probe-port) is not a port") {
			t.Errorf("-probe-port %s: %v; want it refused by name", port, err)
		}
	}
}

func TestProbeDialsTheAgentsProbePort(t *testing.T) {
	r := newRig(t)
	r.agent.ProbePort = 7443
	r.reconcile()
	if want := []string{"10.20.0.5:7443"}; !slices.Equal(r.probes.dials, want) {
		t.Errorf("probes dialled %q; want %q", r.probes.dials, want)
	}
}

func TestParseConfigRejectsTheFileShape(t *testing.T) {
	pub := mustKey(t).PublicKey().String()
	for _, tc := range []struct{ name, data, want string }{
		{"two tunnels", string(specYAML(t, testSpec(pub), testSpec(pub))), "tunnel holds 2 objects"},
		{"unknown field", "tunnel:\n- nodeAddress: 10.10.0.5\n  routes: []\n", "parse: "},
		{"unknown top field", "tunnels: []\n", "parse: "},
		{"not YAML", "tunnel: [\n", "parse: "},
		{"wrong type", "tunnel:\n- listenPort: many\n", "parse: "},
		{"the retired allowedIPs list", "tunnel:\n- nodeAddress: 10.10.0.5\n  peers:\n  - name: region-b\n    allowedIPs: [10.20.0.0/16]\n", "parse: "},
		{"the retired probePort", "tunnel:\n- nodeAddress: 10.10.0.5\n  probePort: 6443\n", "parse: "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseConfig([]byte(tc.data))
			if err == nil || got != nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("%+v, %v; want an error saying %q", got, err, tc.want)
			}
		})
	}
}
