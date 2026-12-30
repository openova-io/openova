package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"
)

const (
	wireguardType = "wireguard"
	ipForward     = "net.ipv4.ip_forward"
	// reasonForwardingOff is the status reason, and the log line, when the
	// node does not forward IPv4.
	reasonForwardingOff = "forwarding is off on this node"
	// handshakeStaleAfter is WireGuard's reject-after time: a session older
	// than this carries no traffic, so a handshake older than this is stale.
	handshakeStaleAfter = 180 * time.Second
)

// Agent keeps the tunnel link of this node in the state its configuration
// asks for. Reconcile is level triggered: every run reads the configuration
// and the node's state, changes only what differs and publishes the status.
type Agent struct {
	Host   Host
	Status StatusWriter
	// Probe dials an address through the tunnel; nil error means reachable.
	Probe func(ctx context.Context, addr string) error
	Log   *slog.Logger
	Now   func() time.Time

	LinkName   string
	ConfigPath string
	KeyPath    string
	// NodeIP is the address of the node the agent runs on. The node is the
	// gateway when the configuration's nodeAddress is this address.
	NodeIP netip.Addr
	// ProbePort is the TCP port dialled on each peer's gateway address to
	// prove that the peer is reachable through the tunnel.
	ProbePort int

	// reachable holds the last probe result per peer, so only a change is
	// logged.
	reachable map[string]bool
	// statusRemoved is set once this process removed the status object after
	// the pairing was removed, so it is not removed again on every run.
	statusRemoved bool
	// forwardingOff is the last forwarding setting read as off, so only a
	// change is logged.
	forwardingOff bool

	// linkIndex is the index of the link at the last reconcile, 0 when there
	// was none; the events of addresses and routes carry only an index.
	linkIndex atomic.Int64
	// configChanged is set by an event of the configuration and taken by the
	// reconcile that follows, which logs it.
	configChanged atomic.Bool
	// retryFirst is the wait before the first retry of a failed reconcile;
	// 0 means defaultRetryFirst (tests set a short one).
	retryFirst time.Duration
	// onReconcile, when set, is called after each reconcile of Run (tests).
	onReconcile func()
}

// Reconcile brings the node to the state the configuration asks for. A
// configuration that is missing or does not pass its checks changes nothing.
func (a *Agent) Reconcile(ctx context.Context) error {
	data, _, err := a.Host.ReadFile(a.ConfigPath)
	if err != nil {
		return fmt.Errorf("read the configuration %s: %w", a.ConfigPath, err)
	}
	t, err := parseConfig(data)
	if err != nil {
		return fmt.Errorf("configuration %s: %w", a.ConfigPath, err)
	}
	if t == nil {
		return a.removePairing(ctx)
	}
	if t.NodeAddress != a.NodeIP {
		// Not the gateway: nothing runs here. A link left from a time this
		// node was the gateway is removed; the status belongs to the gateway.
		return a.removeLink("this node is not the gateway")
	}
	return a.apply(ctx, t)
}

// removePairing removes the link and the status object once the pairing is
// removed. Only a node that holds a key file was ever the gateway; every
// other node does nothing.
func (a *Agent) removePairing(ctx context.Context) error {
	if err := a.removeLink("the pairing is removed"); err != nil {
		return err
	}
	if a.statusRemoved {
		return nil
	}
	if _, _, err := a.Host.ReadFile(a.KeyPath); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("read the private key file %s: %w", a.KeyPath, err)
	}
	if err := a.Status.Delete(ctx); err != nil {
		return fmt.Errorf("remove the status: %w", err)
	}
	a.statusRemoved = true
	a.reachable = nil
	a.Log.Info("removed the status of the tunnel")
	return nil
}

func (a *Agent) removeLink(reason string) error {
	_, ok, err := a.Host.Link(a.LinkName)
	if err != nil || !ok {
		return err
	}
	// Deleting the link removes its address and its routes with it.
	if err := a.Host.DeleteLink(a.LinkName); err != nil {
		return fmt.Errorf("remove the link %s: %w", a.LinkName, err)
	}
	a.Log.Info("removed the tunnel link", "link", a.LinkName, "reason", reason)
	return nil
}

func (a *Agent) apply(ctx context.Context, t *Tunnel) error {
	on, err := a.forwarding()
	if err != nil {
		return err
	}
	if !on {
		// The agent never writes the setting. It changes nothing on the node
		// and reports the tunnel not ready, so the parent does not wire it.
		st := Status{ListenPort: t.ListenPort, Reason: reasonForwardingOff, Peers: []PeerStatus{}}
		if err := a.Status.Write(ctx, st); err != nil {
			return fmt.Errorf("write the status: %w", err)
		}
		a.statusRemoved = false
		return nil
	}
	key, err := ensureKey(a.Host, a.KeyPath, a.Log)
	if err != nil {
		return err
	}
	if err := a.ensureLink(t); err != nil {
		return err
	}
	if err := a.ensureAddress(t); err != nil {
		return err
	}
	dev, err := a.ensureDevice(t, key)
	if err != nil {
		return err
	}
	if err := a.ensureRoutes(t); err != nil {
		return err
	}
	if err := a.Status.Write(ctx, a.status(ctx, t, dev)); err != nil {
		return fmt.Errorf("write the status: %w", err)
	}
	a.statusRemoved = false
	return nil
}

// forwarding reads whether the node forwards IPv4. It only reads: the agent
// has no way to write a kernel setting. A change of the setting is logged once.
func (a *Agent) forwarding() (bool, error) {
	v, err := a.Host.ReadSysctl(ipForward)
	if err != nil {
		return false, fmt.Errorf("read %s: %w", ipForward, err)
	}
	on := strings.TrimSpace(v) == "1"
	switch {
	case !on && !a.forwardingOff:
		a.Log.Warn(reasonForwardingOff, "setting", ipForward, "value", strings.TrimSpace(v))
	case on && a.forwardingOff:
		a.Log.Info("forwarding is on again on this node", "setting", ipForward)
	}
	a.forwardingOff = !on
	return on, nil
}

func (a *Agent) ensureLink(t *Tunnel) error {
	name := a.LinkName
	l, ok, err := a.Host.Link(name)
	if err != nil {
		return err
	}
	if ok && l.Type != wireguardType {
		if err := a.Host.DeleteLink(name); err != nil {
			return fmt.Errorf("remove the link %s of type %s: %w", name, l.Type, err)
		}
		a.Log.Warn("removed a link of the wrong type", "link", name, "type", l.Type)
		ok = false
	}
	if !ok {
		if err := a.Host.AddWireGuardLink(name); err != nil {
			return fmt.Errorf("add the link %s: %w", name, err)
		}
		a.Log.Info("added the tunnel link", "link", name)
		if l, ok, err = a.Host.Link(name); err != nil {
			return err
		} else if !ok {
			return fmt.Errorf("the link %s is missing after it was added", name)
		}
	}
	if l.MTU != t.MTU {
		if err := a.Host.SetLinkMTU(name, t.MTU); err != nil {
			return fmt.Errorf("set the MTU of %s: %w", name, err)
		}
		a.Log.Info("set the MTU of the tunnel link", "link", name, "mtu", t.MTU, "was", l.MTU)
	}
	if !l.Up {
		if err := a.Host.SetLinkUp(name); err != nil {
			return fmt.Errorf("set the link %s up: %w", name, err)
		}
		a.Log.Info("set the tunnel link up", "link", name)
	}
	return nil
}

func (a *Agent) ensureAddress(t *Tunnel) error {
	addrs, err := a.Host.Addresses(a.LinkName)
	if err != nil {
		return fmt.Errorf("list the addresses of %s: %w", a.LinkName, err)
	}
	have := false
	for _, p := range addrs {
		if p == t.TunnelAddress {
			have = true
			continue
		}
		if err := a.Host.DeleteAddress(a.LinkName, p); err != nil {
			return fmt.Errorf("remove the address %s from %s: %w", p, a.LinkName, err)
		}
		a.Log.Info("removed an address the configuration does not hold", "link", a.LinkName, "address", p.String())
	}
	if have {
		return nil
	}
	if err := a.Host.AddAddress(a.LinkName, t.TunnelAddress); err != nil {
		return fmt.Errorf("add the address %s to %s: %w", t.TunnelAddress, a.LinkName, err)
	}
	a.Log.Info("added the tunnel address", "link", a.LinkName, "address", t.TunnelAddress.String())
	return nil
}

// ensureDevice sets the device's private key, listen port and peers in one
// call, and only when something differs. A peer whose public key changed is
// removed and its replacement added in that call; the link stays.
func (a *Agent) ensureDevice(t *Tunnel, key wgtypes.Key) (Device, error) {
	dev, err := a.Host.Device(a.LinkName)
	if err != nil {
		return Device{}, fmt.Errorf("read the device %s: %w", a.LinkName, err)
	}
	var cfg wgtypes.Config
	var changes []string
	if dev.PublicKey != key.PublicKey() {
		cfg.PrivateKey = &key
		changes = append(changes, "private key")
	}
	if dev.ListenPort != t.ListenPort {
		port := t.ListenPort
		cfg.ListenPort = &port
		changes = append(changes, "listen port "+strconv.Itoa(port))
	}
	want := map[wgtypes.Key]bool{}
	for _, p := range t.Peers {
		want[p.PublicKey] = true
	}
	have := map[wgtypes.Key]DevicePeer{}
	for _, dp := range dev.Peers {
		have[dp.PublicKey] = dp
		if !want[dp.PublicKey] {
			cfg.Peers = append(cfg.Peers, wgtypes.PeerConfig{PublicKey: dp.PublicKey, Remove: true})
			changes = append(changes, "remove peer "+dp.PublicKey.String())
		}
	}
	for _, p := range t.Peers {
		if dp, ok := have[p.PublicKey]; ok && peerInState(dp, p) {
			continue
		}
		cfg.Peers = append(cfg.Peers, peerConfig(p))
		changes = append(changes, "set peer "+p.Name)
	}
	if len(changes) == 0 {
		return dev, nil
	}
	if err := a.Host.ConfigureDevice(a.LinkName, cfg); err != nil {
		return Device{}, fmt.Errorf("configure the device %s: %w", a.LinkName, err)
	}
	a.Log.Info("configured the tunnel device", "link", a.LinkName, "changes", changes)
	if dev, err = a.Host.Device(a.LinkName); err != nil {
		return Device{}, fmt.Errorf("read the device %s: %w", a.LinkName, err)
	}
	return dev, nil
}

func peerInState(dp DevicePeer, p Peer) bool {
	return dp.Endpoint == p.Endpoint && dp.Keepalive == p.Keepalive && samePrefixes(dp.AllowedIPs, p.AllowedIPs)
}

func peerConfig(p Peer) wgtypes.PeerConfig {
	ka := p.Keepalive
	pc := wgtypes.PeerConfig{
		PublicKey:                   p.PublicKey,
		Endpoint:                    net.UDPAddrFromAddrPort(p.Endpoint),
		PersistentKeepaliveInterval: &ka,
		ReplaceAllowedIPs:           true,
	}
	for _, pfx := range p.AllowedIPs {
		pc.AllowedIPs = append(pc.AllowedIPs, *ipNetOf(pfx))
	}
	return pc
}

func samePrefixes(a, b []netip.Prefix) bool {
	if len(a) != len(b) {
		return false
	}
	x, y := slices.Clone(a), slices.Clone(b)
	cmp := func(p, q netip.Prefix) int {
		if c := p.Addr().Compare(q.Addr()); c != 0 {
			return c
		}
		return p.Bits() - q.Bits()
	}
	slices.SortFunc(x, cmp)
	slices.SortFunc(y, cmp)
	return slices.Equal(x, y)
}

// ensureRoutes keeps one route per peer range on the link, from this node's
// address, so traffic the kernel answers leaves with an address the peer can
// route back.
func (a *Agent) ensureRoutes(t *Tunnel) error {
	var want []Route
	wantByDst := map[netip.Prefix]Route{}
	for _, p := range t.Peers {
		for _, pfx := range p.AllowedIPs {
			r := Route{Dst: pfx, Src: t.NodeAddress, MTU: t.RouteMTU}
			want = append(want, r)
			wantByDst[pfx] = r
		}
	}
	have, err := a.Host.Routes(a.LinkName)
	if err != nil {
		return fmt.Errorf("list the routes of %s: %w", a.LinkName, err)
	}
	count := map[netip.Prefix]int{}
	for _, r := range have {
		count[r.Dst]++
	}
	haveByDst := map[netip.Prefix]Route{}
	for _, r := range have {
		if _, wanted := wantByDst[r.Dst]; wanted && count[r.Dst] == 1 {
			haveByDst[r.Dst] = r
			continue
		}
		// A route the configuration does not hold, or one of several routes
		// to one destination. A delete selects by destination only, so every
		// route to a doubled destination goes and the wanted one is set again
		// below.
		if err := a.Host.DeleteRoute(a.LinkName, r); err != nil {
			return fmt.Errorf("remove the route to %s: %w", r.Dst, err)
		}
		a.Log.Info("removed a route the configuration does not hold", "link", a.LinkName, "destination", r.Dst.String())
	}
	for _, w := range want {
		if r, ok := haveByDst[w.Dst]; ok && r == w {
			continue
		}
		if err := a.Host.ReplaceRoute(a.LinkName, w); err != nil {
			return fmt.Errorf("set the route to %s: %w", w.Dst, err)
		}
		a.Log.Info("set a route through the tunnel", "link", a.LinkName, "destination", w.Dst.String(), "source", w.Src.String(), "mtu", w.MTU)
	}
	return nil
}

// status measures each peer: the age of its latest handshake and a dial to
// its gateway address, which goes through the tunnel. The tunnel is ready when
// it has peers and every peer has a fresh handshake and answers.
func (a *Agent) status(ctx context.Context, t *Tunnel, dev Device) Status {
	now := a.Now()
	byKey := map[wgtypes.Key]DevicePeer{}
	for _, dp := range dev.Peers {
		byKey[dp.PublicKey] = dp
	}
	if a.reachable == nil {
		a.reachable = map[string]bool{}
	}
	st := Status{PublicKey: dev.PublicKey.String(), ListenPort: dev.ListenPort, Peers: []PeerStatus{}}
	ready := len(t.Peers) > 0
	if !ready {
		st.Reason = "the configuration holds no peer"
	}
	names := map[string]bool{}
	for _, p := range t.Peers {
		names[p.Name] = true
		ps := PeerStatus{Name: p.Name, PublicKey: p.PublicKey.String()}
		if dp, ok := byKey[p.PublicKey]; ok && !dp.LastHandshake.IsZero() {
			ps.LatestHandshake = dp.LastHandshake.UTC().Format(time.RFC3339)
			ps.HandshakeFresh = now.Sub(dp.LastHandshake) <= handshakeStaleAfter
		}
		addr := net.JoinHostPort(p.GatewayAddress.String(), strconv.Itoa(a.ProbePort))
		err := a.Probe(ctx, addr)
		ps.PeerReachable = err == nil
		a.logReachability(p.Name, addr, err)
		ready = ready && ps.HandshakeFresh && ps.PeerReachable
		switch {
		case st.Reason != "":
		case !ps.HandshakeFresh:
			st.Reason = "no fresh handshake with the peer " + p.Name
		case !ps.PeerReachable:
			st.Reason = "the peer " + p.Name + " does not answer through the tunnel"
		}
		st.Peers = append(st.Peers, ps)
	}
	for name := range a.reachable {
		if !names[name] {
			delete(a.reachable, name)
		}
	}
	st.Ready = ready
	return st
}

func (a *Agent) logReachability(name, addr string, err error) {
	up := err == nil
	if prev, seen := a.reachable[name]; seen && prev == up {
		return
	}
	a.reachable[name] = up
	if up {
		a.Log.Info("the peer answers through the tunnel", "peer", name, "address", addr)
		return
	}
	a.Log.Warn("the peer does not answer through the tunnel", "peer", name, "address", addr, "error", err.Error())
}

// The waits before a failed reconcile is tried again: the first one, doubled
// after each further failure up to the longest.
const (
	defaultRetryFirst = time.Second
	retryLongest      = time.Minute
)

// nextRetry gives the wait after a failed reconcile that followed the wait
// last (0 for the first failure).
func (a *Agent) nextRetry(last time.Duration) time.Duration {
	first := a.retryFirst
	if first <= 0 {
		first = defaultRetryFirst
	}
	return min(max(2*last, first), retryLongest)
}

// withJitter gives a wait between three quarters of d and d, so the agents of
// two regions that failed together do not try again in step.
func withJitter(d time.Duration) time.Duration {
	return d - rand.N(d/4+1) //nolint:gosec // spreads retries, guards nothing
}

// Run reconciles at start and then on events: a change of the configuration,
// a change of the agent's own link or of an address or route on it, the node's
// own address coming or going on any link, and a change of the forwarding
// setting. A reconcile that failed is tried again after a growing wait until
// one succeeds, because what made it fail need not send an event when it is
// over; after a success nothing runs on a timer. A burst of events is one
// reconcile: the events set a pending mark of size one, and the reconcile that
// takes the mark reads the whole state. It returns nil when the context ends
// (the link stays as it is), and an error when the events are lost, so the
// restart subscribes again.
func (a *Agent) Run(ctx context.Context) error {
	events, err := a.Host.Watch(ctx, a.ConfigPath)
	if err != nil {
		return fmt.Errorf("subscribe to the events: %w", err)
	}
	// retry is nil, and never fires, while the last reconcile succeeded.
	var retry <-chan time.Time
	var wait time.Duration
	reconcile := func() {
		if a.reconcileAndLog(ctx) {
			retry, wait = nil, 0
			return
		}
		wait = a.nextRetry(wait)
		retry = time.After(withJitter(wait))
	}
	reconcile()
	pending := make(chan struct{}, 1)
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		a.forward(events, pending)
	}()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-stopped:
			if ctx.Err() != nil {
				return nil
			}
			return errors.New("the events from the node stopped")
		case <-pending:
			if a.configChanged.Swap(false) {
				a.Log.Info("the configuration changed", "path", a.ConfigPath)
			}
			reconcile()
		case <-retry:
			reconcile()
		}
	}
}

// forward takes the events until their channel is closed and marks a
// reconcile pending for each event about what the agent owns. The mark holds
// one: more events before the reconcile takes it change nothing.
func (a *Agent) forward(events <-chan Event, pending chan<- struct{}) {
	for ev := range events {
		if !a.owns(ev) {
			continue
		}
		if ev.Kind == EventConfig {
			a.configChanged.Store(true)
		}
		select {
		case pending <- struct{}{}:
		default:
		}
	}
}

// owns tells whether an event is about what the agent keeps: the
// configuration, the forwarding setting, its link (by name, or by the index
// it had at the last reconcile, for a link that is gone or renamed), the
// addresses and routes on that link, and the node's own address on whatever
// link carries it: it is the source of the tunnel's routes, and the kernel
// removes them with it and does not bring them back. Every other link, address
// and route of the node is not the agent's.
func (a *Agent) owns(ev Event) bool {
	idx := int(a.linkIndex.Load())
	switch ev.Kind {
	case EventConfig, EventForwarding:
		return true
	case EventLink:
		return ev.Name == a.LinkName || (idx != 0 && ev.LinkIndex == idx)
	case EventAddress:
		return (ev.Addr.IsValid() && ev.Addr == a.NodeIP) || (idx != 0 && ev.LinkIndex == idx)
	case EventRoute:
		return idx != 0 && ev.LinkIndex == idx
	default:
		return false
	}
}

// reconcileAndLog reconciles once and tells whether that succeeded.
func (a *Agent) reconcileAndLog(ctx context.Context) bool {
	err := a.Reconcile(ctx)
	if err != nil {
		a.Log.Error("reconcile failed", "error", err.Error())
	}
	// The index of the link ties the node's address and route events to it;
	// 0 when there is no link.
	idx := 0
	if l, ok, err := a.Host.Link(a.LinkName); err == nil && ok {
		idx = l.Index
	}
	a.linkIndex.Store(int64(idx))
	if a.onReconcile != nil {
		a.onReconcile()
	}
	return err == nil
}

// Exit codes of `site-tunnel probe`, as PROBE.md gives them to the chart.
const (
	probeAnswers  = 0
	probeNoAnswer = 1
	probeFailed   = 2
)

// ProbeOnce is one run of `site-tunnel probe`, the pod's readiness probe: it
// reads the tunnel's state (the forwarding setting, each peer's latest
// handshake from the WireGuard control interface and a dial of each peer
// through the tunnel), writes the status only when it changed, and returns
// the exit code: probeAnswers when the tunnel answers or there is nothing to
// measure on this node, probeNoAnswer with the reason when it does not,
// probeFailed with the error when it could not measure or write. It changes
// nothing on the node.
func (a *Agent) ProbeOnce(ctx context.Context) (code int, reason string, err error) {
	data, _, err := a.Host.ReadFile(a.ConfigPath)
	if err != nil {
		return probeFailed, "", fmt.Errorf("read the configuration %s: %w", a.ConfigPath, err)
	}
	t, err := parseConfig(data)
	if err != nil {
		return probeFailed, "", fmt.Errorf("configuration %s: %w", a.ConfigPath, err)
	}
	if t == nil || t.NodeAddress != a.NodeIP {
		return probeAnswers, "", nil
	}
	on, err := a.forwarding()
	if err != nil {
		return probeFailed, "", err
	}
	st := Status{ListenPort: t.ListenPort, Reason: reasonForwardingOff, Peers: []PeerStatus{}}
	if on {
		dev, err := a.Host.Device(a.LinkName)
		if err != nil {
			return probeFailed, "", fmt.Errorf("read the device %s: %w", a.LinkName, err)
		}
		st = a.status(ctx, t, dev)
	}
	if err := a.Status.Write(ctx, st); err != nil {
		return probeFailed, "", fmt.Errorf("write the status: %w", err)
	}
	if !st.Ready {
		return probeNoAnswer, st.Reason, nil
	}
	return probeAnswers, "", nil
}
