package main

import (
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"sigs.k8s.io/yaml"
)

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
		got.ListenPort != 51820 || got.MTU != 1400 || got.RouteMTU != 1380 ||
		got.Keepalive != 25*time.Second || got.ProbePort != 6443 {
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
		p.GatewayAddress != netip.MustParseAddr("10.20.0.5") {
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

	// A plain tunnel address and a /32 are the same; ranges are masked;
	// zero peers, zero keepalive and zero routeMTU are allowed.
	s := testSpec(pub)
	s.TunnelAddress = "10.99.0.1"
	s.Peers[0].TunnelAddress = "10.99.0.2/32"
	s.Peers[0].NodeCIDR = "10.20.3.4/16"
	got, err := parseConfig(specYAML(t, s))
	if err != nil {
		t.Fatal(err)
	}
	if got.TunnelAddress != netip.MustParsePrefix("10.99.0.1/32") ||
		got.Peers[0].AllowedIPs[0] != netip.MustParsePrefix("10.20.0.0/16") ||
		got.Peers[0].AllowedIPs[2] != netip.MustParsePrefix("10.99.0.2/32") {
		t.Errorf("tunnel %+v", got)
	}
	s = testSpec(pub)
	s.Peers, s.Keepalive, s.RouteMTU = nil, 0, 0
	if got, err := parseConfig(specYAML(t, s)); err != nil || len(got.Peers) != 0 {
		t.Errorf("no peers: %+v, %v", got, err)
	}
}

func TestParseConfigRejects(t *testing.T) {
	pub := mustKey(t).PublicKey().String()
	pub2 := mustKey(t).PublicKey().String()
	second := PeerSpec{
		Name: "region-c", PublicKey: pub2, Endpoint: "203.0.113.4:51820",
		NodeCIDR: "10.30.0.0/16", PodCIDR: "10.245.0.0/16",
		TunnelAddress: "10.99.0.3", GatewayAddress: "10.30.0.5",
	}
	cases := []struct {
		name   string
		mutate func(s *TunnelSpec)
		want   string
	}{
		{"node address", func(s *TunnelSpec) { s.NodeAddress = "node-a" }, "nodeAddress: "},
		{"node address IPv6", func(s *TunnelSpec) { s.NodeAddress = "fd00::5" }, "nodeAddress: \"fd00::5\" is not an IPv4 address"},
		{"tunnel address range", func(s *TunnelSpec) { s.TunnelAddress = "10.99.0.0/24" }, "tunnelAddress: \"10.99.0.0/24\" is not one IPv4 address"},
		{"listen port zero", func(s *TunnelSpec) { s.ListenPort = 0 }, "listenPort 0 is not a port"},
		{"listen port high", func(s *TunnelSpec) { s.ListenPort = 65536 }, "listenPort 65536 is not a port"},
		{"probe port", func(s *TunnelSpec) { s.ProbePort = -1 }, "probePort -1 is not a port"},
		{"mtu", func(s *TunnelSpec) { s.MTU = 0 }, "mtu 0 is not above zero"},
		{"route mtu", func(s *TunnelSpec) { s.RouteMTU = -1 }, "routeMTU -1 is below zero"},
		{"keepalive", func(s *TunnelSpec) { s.Keepalive = -1 }, "keepalive -1 is below zero"},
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
		{"ranges overlap", func(s *TunnelSpec) {
			p := second
			p.PodCIDR = "10.244.128.0/17"
			s.Peers = append(s.Peers, p)
		}, "peers[1]: the range 10.244.128.0/17 of \"region-c\" overlaps 10.244.0.0/16"},
		{"tunnel address inside a range", func(s *TunnelSpec) { s.Peers[0].TunnelAddress = "10.20.0.9" }, "peers[0]: the range 10.20.0.9/32 of \"region-b\" overlaps 10.20.0.0/16"},
	}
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

	// Every fault is reported at once.
	s := testSpec(pub)
	s.ListenPort, s.MTU = 0, 0
	_, err := parseConfig(specYAML(t, s))
	if err == nil || !strings.Contains(err.Error(), "listenPort 0") || !strings.Contains(err.Error(), "mtu 0") {
		t.Errorf("error %v; want both faults", err)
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
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseConfig([]byte(tc.data))
			if err == nil || got != nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("%+v, %v; want an error saying %q", got, err, tc.want)
			}
		})
	}
}
