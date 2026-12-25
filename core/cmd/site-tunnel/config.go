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
	// Peers are the other regions' ends, written by the parent once both
	// regions published their public keys.
	Peers []PeerSpec `json:"peers"`
}

// PeerSpec is one other region's end of the tunnel, every field named: the
// program derives the allowed ranges from NodeCIDR, PodCIDR and
// TunnelAddress itself, so no field means anything by its position.
type PeerSpec struct {
	Name      string `json:"name"`
	PublicKey string `json:"publicKey"`
	// Endpoint is the peer's public address and UDP port, host:port.
	Endpoint string `json:"endpoint"`
	NodeCIDR string `json:"nodeCIDR"`
	PodCIDR  string `json:"podCIDR"`
	// TunnelAddress is the peer's address inside the tunnel (a /32); it lies
	// inside the peer's own node range by design.
	TunnelAddress string `json:"tunnelAddress"`
	// GatewayAddress is the address of the peer's gateway node, dialled
	// through the tunnel to prove the peer is reachable.
	GatewayAddress string `json:"gatewayAddress"`
	// Keepalive is the persistent keepalive towards the peer, in seconds; 0
	// sends none.
	Keepalive int `json:"keepalive"`
}

// Tunnel is a TunnelSpec that passed every check.
type Tunnel struct {
	NodeAddress   netip.Addr
	TunnelAddress netip.Prefix
	ListenPort    int
	MTU           int
	RouteMTU      int
	Peers         []Peer
}

// Peer is a PeerSpec that passed every check. AllowedIPs holds the peer's node
// range, its pod range and its tunnel address, in that order; the same
// prefixes are routed through the tunnel link.
type Peer struct {
	Name           string
	PublicKey      wgtypes.Key
	Endpoint       netip.AddrPort
	NodeCIDR       netip.Prefix
	PodCIDR        netip.Prefix
	TunnelAddress  netip.Prefix
	AllowedIPs     []netip.Prefix
	GatewayAddress netip.Addr
	Keepalive      time.Duration
}

// namedPrefix is a prefix with the field it came from, so a refusal names it.
type namedPrefix struct {
	field string
	pfx   netip.Prefix
}

// ranges returns the peer's three ranges with their field names.
func (p Peer) ranges() []namedPrefix {
	return []namedPrefix{{"nodeCIDR", p.NodeCIDR}, {"podCIDR", p.PodCIDR}, {"tunnelAddress", p.TunnelAddress}}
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
	}
	var errs []error
	var err error
	// own holds this region's addresses the file names, each as a /32: the
	// peers' ranges are checked against them.
	var own []namedPrefix
	if t.NodeAddress, err = address(s.NodeAddress); err != nil {
		errs = append(errs, fmt.Errorf("nodeAddress: %w", err))
	} else {
		own = append(own, namedPrefix{"nodeAddress", netip.PrefixFrom(t.NodeAddress, t.NodeAddress.BitLen())})
	}
	if t.TunnelAddress, err = hostPrefix(s.TunnelAddress); err != nil {
		errs = append(errs, fmt.Errorf("tunnelAddress: %w", err))
	} else {
		own = append(own, namedPrefix{"tunnelAddress", t.TunnelAddress})
	}
	if !validPort(s.ListenPort) {
		errs = append(errs, fmt.Errorf("listenPort %d is not a port", s.ListenPort))
	}
	if s.MTU <= 0 {
		errs = append(errs, fmt.Errorf("mtu %d is not above zero", s.MTU))
	}
	if s.RouteMTU < 0 {
		errs = append(errs, fmt.Errorf("routeMTU %d is below zero", s.RouteMTU))
	}
	names := map[string]bool{}
	keys := map[wgtypes.Key]bool{}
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
		errs = append(errs, overlapsOwn(i, p, own)...)
		for _, q := range t.Peers {
			errs = append(errs, overlapsPeer(i, p, q)...)
		}
		t.Peers = append(t.Peers, p)
	}
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return t, nil
}

// overlapsOwn refuses a peer whose node or pod range holds one of this
// region's own addresses, and a peer whose tunnel address is one of them: the
// route to the peer would capture this region's own traffic.
func overlapsOwn(i int, p Peer, own []namedPrefix) []error {
	var errs []error
	for _, r := range p.ranges() {
		for _, o := range own {
			if !r.pfx.Overlaps(o.pfx) {
				continue
			}
			if r.field == "tunnelAddress" {
				errs = append(errs, fmt.Errorf("peers[%d]: tunnelAddress %s of %q is the own %s", i, r.pfx, p.Name, o.field))
				continue
			}
			errs = append(errs, fmt.Errorf("peers[%d]: %s %s of %q overlaps the own %s %s", i, r.field, r.pfx, p.Name, o.field, o.pfx.Addr()))
		}
	}
	return errs
}

// overlapsPeer refuses two different peers with overlapping ranges: a range
// routed to two peers would leave the device and the routes disagreeing on
// where it goes. The ranges of one peer are not checked against each other:
// its tunnel address lies inside its own node range by design, and every one
// of its ranges goes to that same peer.
func overlapsPeer(i int, p, q Peer) []error {
	var errs []error
	for _, r := range p.ranges() {
		for _, s := range q.ranges() {
			if r.pfx.Overlaps(s.pfx) {
				errs = append(errs, fmt.Errorf("peers[%d]: %s %s of %q overlaps %s %s of the peer %q", i, r.field, r.pfx, p.Name, s.field, s.pfx, q.Name))
			}
		}
	}
	return errs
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
	for _, r := range []struct {
		field, value string
		into         *netip.Prefix
	}{{"nodeCIDR", s.NodeCIDR, &p.NodeCIDR}, {"podCIDR", s.PodCIDR, &p.PodCIDR}} {
		pfx, err := netip.ParsePrefix(r.value)
		if err != nil || !pfx.Addr().Is4() {
			errs = append(errs, fmt.Errorf("%s %q is not an IPv4 range", r.field, r.value))
			continue
		}
		*r.into = pfx.Masked()
	}
	if p.TunnelAddress, err = hostPrefix(s.TunnelAddress); err != nil {
		errs = append(errs, fmt.Errorf("tunnelAddress: %w", err))
	}
	if p.GatewayAddress, err = address(s.GatewayAddress); err != nil {
		errs = append(errs, fmt.Errorf("gatewayAddress: %w", err))
	}
	if s.Keepalive < 0 {
		errs = append(errs, fmt.Errorf("keepalive %d is below zero", s.Keepalive))
	}
	p.Keepalive = time.Duration(s.Keepalive) * time.Second
	p.AllowedIPs = []netip.Prefix{p.NodeCIDR, p.PodCIDR, p.TunnelAddress}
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
