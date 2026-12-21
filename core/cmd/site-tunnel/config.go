package main

import (
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"time"

	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"
	"sigs.k8s.io/yaml"
)

// File is the configuration file the chart renders from its values. Its
// tunnel list is empty (no pairing, or a Sovereign on one provider) or holds
// exactly one object: this region's end of the site tunnel.
type File struct {
	Tunnel []TunnelSpec `json:"tunnel"`
}

// TunnelSpec is this region's end of the tunnel as the chart writes it. Every
// number comes from the chart's values; the program holds no default for any
// of them.
type TunnelSpec struct {
	// NodeAddress is the address of the gateway node of this region. The node
	// whose address it is runs the tunnel; every other node stays idle.
	NodeAddress string `json:"nodeAddress"`
	// TunnelAddress is this end's address inside the tunnel (a /32).
	TunnelAddress string `json:"tunnelAddress"`
	// ListenPort is the UDP port the tunnel listens on.
	ListenPort int `json:"listenPort"`
	// MTU is the MTU of the tunnel link.
	MTU int `json:"mtu"`
	// RouteMTU is the MTU set on the routes to the peer; 0 sets none.
	RouteMTU int `json:"routeMTU"`
	// Keepalive is the persistent keepalive towards each peer, in seconds; 0
	// sends none.
	Keepalive int `json:"keepalive"`
	// ProbePort is the TCP port dialled on each peer's gateway address to
	// prove that the peer is reachable through the tunnel.
	ProbePort int `json:"probePort"`
	// Peers are the other regions' ends, written by the parent once both
	// regions published their public keys.
	Peers []PeerSpec `json:"peers"`
}

// PeerSpec is one other region's end of the tunnel.
type PeerSpec struct {
	Name           string `json:"name"`
	PublicKey      string `json:"publicKey"`
	Endpoint       string `json:"endpoint"`
	NodeCIDR       string `json:"nodeCIDR"`
	PodCIDR        string `json:"podCIDR"`
	TunnelAddress  string `json:"tunnelAddress"`
	GatewayAddress string `json:"gatewayAddress"`
}

// Tunnel is a TunnelSpec that passed every check.
type Tunnel struct {
	NodeAddress   netip.Addr
	TunnelAddress netip.Prefix
	ListenPort    int
	MTU           int
	RouteMTU      int
	Keepalive     time.Duration
	ProbePort     int
	Peers         []Peer
}

// Peer is a PeerSpec that passed every check. AllowedIPs holds the peer's node
// range, its pod range and its tunnel address, in that order; the same
// prefixes are routed through the tunnel link.
type Peer struct {
	Name           string
	PublicKey      wgtypes.Key
	Endpoint       netip.AddrPort
	AllowedIPs     []netip.Prefix
	GatewayAddress netip.Addr
}

// parseConfig reads the configuration file. It returns nil and no error when
// the tunnel list is empty.
func parseConfig(data []byte) (*Tunnel, error) {
	var f File
	if err := yaml.UnmarshalStrict(data, &f); err != nil {
		return nil, fmt.Errorf("parse: %w", err)
	}
	switch len(f.Tunnel) {
	case 0:
		return nil, nil
	case 1:
	default:
		return nil, fmt.Errorf("tunnel holds %d objects; it holds none or one", len(f.Tunnel))
	}
	s := f.Tunnel[0]
	t := &Tunnel{
		ListenPort: s.ListenPort,
		MTU:        s.MTU,
		RouteMTU:   s.RouteMTU,
		Keepalive:  time.Duration(s.Keepalive) * time.Second,
		ProbePort:  s.ProbePort,
	}
	var errs []error
	var err error
	if t.NodeAddress, err = address(s.NodeAddress); err != nil {
		errs = append(errs, fmt.Errorf("nodeAddress: %w", err))
	}
	if t.TunnelAddress, err = hostPrefix(s.TunnelAddress); err != nil {
		errs = append(errs, fmt.Errorf("tunnelAddress: %w", err))
	}
	if !validPort(s.ListenPort) {
		errs = append(errs, fmt.Errorf("listenPort %d is not a port", s.ListenPort))
	}
	if !validPort(s.ProbePort) {
		errs = append(errs, fmt.Errorf("probePort %d is not a port", s.ProbePort))
	}
	if s.MTU <= 0 {
		errs = append(errs, fmt.Errorf("mtu %d is not above zero", s.MTU))
	}
	if s.RouteMTU < 0 {
		errs = append(errs, fmt.Errorf("routeMTU %d is below zero", s.RouteMTU))
	}
	if s.Keepalive < 0 {
		errs = append(errs, fmt.Errorf("keepalive %d is below zero", s.Keepalive))
	}
	names := map[string]bool{}
	keys := map[wgtypes.Key]bool{}
	var ranges []netip.Prefix
	for i, ps := range s.Peers {
		p, err := parsePeer(ps)
		if err != nil {
			errs = append(errs, fmt.Errorf("peers[%d]: %w", i, err))
			continue
		}
		if names[p.Name] {
			errs = append(errs, fmt.Errorf("peers[%d]: the name %q is given twice", i, p.Name))
		}
		if keys[p.PublicKey] {
			errs = append(errs, fmt.Errorf("peers[%d]: the public key of %q is given twice", i, p.Name))
		}
		names[p.Name] = true
		keys[p.PublicKey] = true
		// A range routed to two peers, or twice to one, would leave the
		// device and the routes disagreeing on where it goes.
		for _, pfx := range p.AllowedIPs {
			for _, seen := range ranges {
				if pfx.Overlaps(seen) {
					errs = append(errs, fmt.Errorf("peers[%d]: the range %s of %q overlaps %s", i, pfx, p.Name, seen))
				}
			}
			ranges = append(ranges, pfx)
		}
		t.Peers = append(t.Peers, p)
	}
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return t, nil
}

func parsePeer(s PeerSpec) (Peer, error) {
	p := Peer{Name: strings.TrimSpace(s.Name)}
	var errs []error
	if p.Name == "" {
		errs = append(errs, errors.New("name is empty"))
	}
	k, err := wgtypes.ParseKey(s.PublicKey)
	if err != nil {
		errs = append(errs, fmt.Errorf("publicKey: %w", err))
	}
	p.PublicKey = k
	if p.Endpoint, err = netip.ParseAddrPort(s.Endpoint); err != nil {
		errs = append(errs, fmt.Errorf("endpoint: %w", err))
	} else if p.Endpoint.Port() == 0 || !p.Endpoint.Addr().Is4() {
		errs = append(errs, fmt.Errorf("endpoint %q is not an IPv4 address and port", s.Endpoint))
	}
	for _, r := range []struct{ field, value string }{{"nodeCIDR", s.NodeCIDR}, {"podCIDR", s.PodCIDR}} {
		pfx, err := netip.ParsePrefix(r.value)
		if err != nil || !pfx.Addr().Is4() {
			errs = append(errs, fmt.Errorf("%s %q is not an IPv4 range", r.field, r.value))
			continue
		}
		p.AllowedIPs = append(p.AllowedIPs, pfx.Masked())
	}
	ta, err := hostPrefix(s.TunnelAddress)
	if err != nil {
		errs = append(errs, fmt.Errorf("tunnelAddress: %w", err))
	}
	p.AllowedIPs = append(p.AllowedIPs, ta)
	if p.GatewayAddress, err = address(s.GatewayAddress); err != nil {
		errs = append(errs, fmt.Errorf("gatewayAddress: %w", err))
	}
	return p, errors.Join(errs...)
}

// address parses an IPv4 address.
func address(s string) (netip.Addr, error) {
	a, err := netip.ParseAddr(s)
	if err != nil {
		return netip.Addr{}, err
	}
	if !a.Is4() {
		return netip.Addr{}, fmt.Errorf("%q is not an IPv4 address", s)
	}
	return a, nil
}

// hostPrefix parses an IPv4 address written plain or as a /32 and returns it
// as a /32.
func hostPrefix(s string) (netip.Prefix, error) {
	if strings.Contains(s, "/") {
		p, err := netip.ParsePrefix(s)
		if err != nil {
			return netip.Prefix{}, err
		}
		if !p.Addr().Is4() || p.Bits() != p.Addr().BitLen() {
			return netip.Prefix{}, fmt.Errorf("%q is not one IPv4 address", s)
		}
		return p, nil
	}
	a, err := address(s)
	if err != nil {
		return netip.Prefix{}, err
	}
	return netip.PrefixFrom(a, a.BitLen()), nil
}

func validPort(p int) bool {
	return p > 0 && p <= 65535
}
