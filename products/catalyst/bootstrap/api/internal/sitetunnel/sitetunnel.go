// Package sitetunnel wires the site tunnel between the regions of one
// deployment that sit in two provider groups, before the mesh is wired
// across them. It lives outside the handler package because that package
// may only shrink (scripts/check-api-structure.py).
//
// The order, level-triggered on every pass:
//
//  1. read each gateway's public key and handshake state from the status
//     object kube-system/site-tunnel-status of its own cluster;
//  2. write into each region's bootstrap-kit Kustomization its own tunnel
//     addresses and, for every peer whose key is known, only the peer's
//     public key, endpoint, ranges and addresses (a changed key is
//     rewritten), all as named fields of TunnelValue;
//  3. check: where a status object reports the tunnel's MTU, both sides of a
//     pair report the same value; a difference is reported by name and ends
//     the run without the mesh (both ends are written the same TunnelMTU; the
//     nodes' own MTU is the packs' setting, which the wiring never writes);
//  4. probe: every region holds a fresh handshake with every peer and
//     reaches the peer's gateway through the tunnel;
//  5. only then write the mesh keys into the sovereign-tls and bootstrap-kit
//     Kustomizations of every paired region.
//
// A deployment with no entry pairing two groups makes no call at all. A
// gateway's private key never leaves its node: of the status object only
// the publicKey, peers and mtu fields are read, and nothing else is written.
// Every write goes through the caller's Kustomization writer (Wiring.Write).
package sitetunnel

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
)

// Names of the status object the gateway agent publishes in its region.
const (
	StatusNamespace    = "kube-system"
	StatusName         = "site-tunnel-status"
	StatusKeyPublicKey = "publicKey" // the gateway's public key, standard base64 of 32 bytes
	StatusKeyPeers     = "peers"     // JSON array of PeerStatus
	StatusKeyMTU       = "mtu"       // the tunnel device's MTU, decimal; optional
)

// Names of the Flux objects the wiring writes into and reads from.
const (
	FluxNamespace         = "flux-system"
	BootstrapKit          = "bootstrap-kit"
	SovereignTLS          = "sovereign-tls"
	VariablesName         = "sovereign-variables"
	requestedAtAnnotation = "reconcile.fluxcd.io/requestedAt"
)

// Substitute keys the wiring owns.
const (
	KeyEnabled      = "SITE_TUNNEL_ENABLED"
	KeyTunnel       = "SITE_TUNNEL_JSON"
	KeyMeshEnabled  = "CILIUM_MESH_ENABLED"
	KeyMeshAuthMode = "CILIUM_MESH_AUTH_MODE"
	KeyMeshPeers    = "CILIUM_MESH_PEERS_JSON"
)

// Tunables.
const (
	DefaultListenPort  = 51820
	Keepalive          = 25
	HandshakeMaxAge    = 180 * time.Second
	ProbeBudget        = 3 * time.Minute
	DefaultInterval    = 10 * time.Second
	DefaultCallTimeout = 30 * time.Second
	// TunnelMTU is the MTU of the gateway's tunnel device, the same at both
	// ends of a pair.
	TunnelMTU = 1420
	// PairMeshMTU is the MTU the gateway sets on its routes to the peer
	// ranges; 0 sets none. It stays unset until the pair's path is measured.
	PairMeshMTU = 0
)

var kustomizationGVR = schema.GroupVersionResource{
	Group: "kustomize.toolkit.fluxcd.io", Version: "v1", Resource: "kustomizations",
}

// Tunnel is the siteTunnel block of one region's registry entry.
type Tunnel struct {
	Endpoint       string `json:"endpoint"`             // public address the peer dials
	GatewayAddress string `json:"gatewayAddress"`       // private gateway node address: next hop and mesh endpoint
	TunnelAddress  string `json:"tunnelAddress"`        // the gateway's single address inside NodeCIDR
	ListenPort     int    `json:"listenPort,omitempty"` // zero means DefaultListenPort
}

// Entry is one region of the deployment's registry, as the engine's record
// hands it over.
type Entry struct {
	Group       string  // provider group; the regions of one group share a network
	ClusterName string  // the region's mesh cluster name
	NodeCIDR    string  // the region's node range
	PodCIDR     string  // the region's pod range
	MeshPort    int     // port of the region's mesh endpoint
	SiteTunnel  *Tunnel // nil: the region takes no part in a site tunnel
}

// Cluster is one reachable (or not) region of the deployment.
type Cluster struct {
	Key        string               // region key, for messages
	Name       string               // mesh cluster name; matches Entry.ClusterName
	Kubeconfig string               // passed to Wiring.Dynamic
	Core       kubernetes.Interface // typed client of the region
	Err        error                // non-nil when the region's client could not be built
}

// PeerStatus is one entry of the status object's peers array.
type PeerStatus struct {
	Name            string `json:"name"`            // the peer's mesh cluster name
	LatestHandshake string `json:"latestHandshake"` // RFC 3339; empty before the first handshake
	PeerReachable   bool   `json:"peerReachable"`   // the peer's gateway answers through the tunnel
}

// Wiring holds what one run needs. Only Entries, Clusters, Dynamic and Write
// are required; the rest default.
type Wiring struct {
	Entries  []Entry
	Clusters []Cluster
	Dynamic  func(kubeconfig string) (dynamic.Interface, error)
	// Write is the caller's one merge patch of a flux-system Kustomization in a
	// region (the parent's existing writer of the kit's substitutes): this
	// package computes what to write and never patches a region itself.
	Write       func(ctx context.Context, dyn dynamic.Interface, name string, body []byte) error
	CallTimeout time.Duration // per API call; DefaultCallTimeout
	Budget      time.Duration // until the tunnel must answer; ProbeBudget
	Interval    time.Duration // between passes; DefaultInterval
	Now         func() time.Time
	Emit        func(level, msg string)
}

type region struct {
	entry    Entry
	cluster  Cluster
	dyn      dynamic.Interface
	peers    []*region
	key      string                // public key read this pass; "" when unknown
	status   map[string]PeerStatus // by peer name, read this pass; nil when no status object was read
	mtu      string                // the tunnel MTU the status object reports; "" when it reports none
	problems []string
}

func (r *region) label() string {
	return fmt.Sprintf("region %q (cluster %q)", r.cluster.Key, r.entry.ClusterName)
}

// TunnelPeer is one peer of the SITE_TUNNEL_JSON value. Every field is
// named; the gateway agent derives the peer's allowed ranges from NodeCIDR,
// PodCIDR and TunnelAddress itself. The shape is the agent's configuration
// (core/cmd/site-tunnel) and is pinned by testdata/two-region-pair.json.
type TunnelPeer struct {
	Name           string `json:"name"`           // the peer's mesh cluster name
	PublicKey      string `json:"publicKey"`      // read from the peer's status object
	Endpoint       string `json:"endpoint"`       // the peer's public address and listen port
	NodeCIDR       string `json:"nodeCIDR"`       // the peer's node range
	PodCIDR        string `json:"podCIDR"`        // the peer's pod range
	TunnelAddress  string `json:"tunnelAddress"`  // the peer gateway's tunnel address, a /32
	GatewayAddress string `json:"gatewayAddress"` // the peer's gateway node address; the probe dials it
	Keepalive      int    `json:"keepalive"`      // persistent keepalive, seconds
}

// TunnelValue is the one object of the SITE_TUNNEL_JSON value.
type TunnelValue struct {
	NodeAddress   string       `json:"nodeAddress"`   // this region's gateway node address
	TunnelAddress string       `json:"tunnelAddress"` // this gateway's tunnel address, a /32
	ListenPort    int          `json:"listenPort"`
	MTU           int          `json:"mtu"`      // the tunnel device's MTU; TunnelMTU
	RouteMTU      int          `json:"routeMTU"` // MTU of the routes to the peers; PairMeshMTU
	Peers         []TunnelPeer `json:"peers"`
}

type meshPeer struct {
	Name string   `json:"name"`
	Port int      `json:"port"`
	IPs  []string `json:"ips"`
}

// Run wires the tunnel, waits until it answers in both directions, then
// wires the mesh through it. It returns nil without any call when no
// entry pairs two groups. When the tunnel does not answer within the
// budget it reports each region that is missing something, writes no mesh
// key and returns an error naming those regions; each region stays up alone.
// Two sides reporting different tunnel MTUs end the run at once, likewise.
func (w Wiring) Run(ctx context.Context) error {
	regions := w.paired()
	if len(regions) == 0 {
		return nil
	}
	if err := w.bind(regions); err != nil {
		return err
	}
	w.emit("info", fmt.Sprintf("Site tunnel: wiring %d regions across provider groups before the mesh", len(regions)))
	// The budget bounds the wait, never a call: the last pass is whole.
	budget := time.NewTimer(pick(w.Budget, ProbeBudget))
	defer budget.Stop()
	for {
		w.pass(ctx, regions)
		if err := w.mtuDiffers(regions); err != nil {
			return err
		}
		if w.probe(regions) {
			break
		}
		select {
		case <-ctx.Done():
			return w.notAnswering(regions)
		case <-budget.C:
			return w.notAnswering(regions)
		case <-time.After(pick(w.Interval, DefaultInterval)):
		}
	}
	w.emit("info", "Site tunnel: answering in both directions; wiring the mesh through it")
	return w.wireMesh(ctx, regions)
}

// paired returns the regions that have a site tunnel and at least one
// peer with a site tunnel in another group.
func (w Wiring) paired() []*region {
	var all []*region
	for _, e := range w.Entries {
		if e.SiteTunnel != nil && e.Group != "" {
			all = append(all, &region{entry: e})
		}
	}
	var out []*region
	for _, r := range all {
		for _, p := range all {
			if p.entry.Group != r.entry.Group {
				r.peers = append(r.peers, p)
			}
		}
		if len(r.peers) > 0 {
			out = append(out, r)
		}
	}
	return out
}

// bind validates the entries, matches each to its cluster and builds the
// dynamic clients. Nothing is read or written before the entries are valid.
func (w Wiring) bind(regions []*region) error {
	var errs []error
	seen := map[string]bool{}
	for i, r := range regions {
		e := r.entry
		if e.ClusterName == "" {
			errs = append(errs, fmt.Errorf("site tunnel entry %d (group %q): clusterName is missing", i, e.Group))
			continue
		}
		if seen[e.ClusterName] {
			errs = append(errs, fmt.Errorf("site tunnel entry: clusterName %q is repeated", e.ClusterName))
			continue
		}
		seen[e.ClusterName] = true
		if err := validEntry(e); err != nil {
			errs = append(errs, fmt.Errorf("site tunnel entry %q: %w", e.ClusterName, err))
			continue
		}
		found := false
		for _, c := range w.Clusters {
			if c.Name == e.ClusterName {
				r.cluster, found = c, true
				break
			}
		}
		switch {
		case !found:
			errs = append(errs, fmt.Errorf("site tunnel entry %q: no region of the deployment carries that cluster name", e.ClusterName))
		case r.cluster.Err != nil:
			errs = append(errs, fmt.Errorf("site tunnel: %s unreachable: %w", r.label(), r.cluster.Err))
		case r.cluster.Core == nil:
			errs = append(errs, fmt.Errorf("site tunnel: %s has no client", r.label()))
		}
	}
	errs = append(errs, overlaps(regions)...)
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	if w.Dynamic == nil {
		return errors.New("site tunnel: no dynamic client factory")
	}
	if w.Write == nil {
		return errors.New("site tunnel: no Kustomization writer")
	}
	for _, r := range regions {
		dyn, err := w.Dynamic(r.cluster.Kubeconfig)
		if err != nil {
			errs = append(errs, fmt.Errorf("site tunnel: %s: dynamic client: %w", r.label(), err))
			continue
		}
		r.dyn = dyn
	}
	return errors.Join(errs...)
}

// validEntry refuses each missing or invalid field of a region's entry by its
// registry name. Every address and range is IPv4, as the gateway agent
// requires, and the gateway and tunnel addresses lie inside the node range.
func validEntry(e Entry) error {
	node, nodeErr := v4Field("nodeCIDR", e.NodeCIDR, parseRange)
	_, podErr := v4Field("podCIDR", e.PodCIDR, parseRange)
	errs := []error{nodeErr, podErr}
	switch {
	case e.MeshPort == 0:
		errs = append(errs, errors.New("meshPort is missing"))
	case e.MeshPort < 1 || e.MeshPort > 65535:
		errs = append(errs, fmt.Errorf("meshPort %d is not a port", e.MeshPort))
	}
	t := e.SiteTunnel
	if t == nil {
		return errors.Join(append(errs, errors.New("siteTunnel is missing"))...)
	}
	_, endErr := v4Field("siteTunnel.endpoint", t.Endpoint, parseAddr)
	gw, gwErr := v4Field("siteTunnel.gatewayAddress", t.GatewayAddress, parseAddr)
	tun, tunErr := v4Field("siteTunnel.tunnelAddress", t.TunnelAddress, parseSingle)
	errs = append(errs, endErr, gwErr, tunErr)
	if nodeErr == nil && gwErr == nil && !node.Contains(gw.Addr()) {
		errs = append(errs, fmt.Errorf("siteTunnel.gatewayAddress %s lies outside nodeCIDR %s", gw.Addr(), node))
	}
	if nodeErr == nil && tunErr == nil && !node.Contains(tun.Addr()) {
		errs = append(errs, fmt.Errorf("siteTunnel.tunnelAddress %s lies outside nodeCIDR %s", tun.Addr(), node))
	}
	if t.ListenPort < 0 || t.ListenPort > 65535 {
		errs = append(errs, fmt.Errorf("siteTunnel.listenPort %d is not a port", t.ListenPort))
	}
	return errors.Join(errs...)
}

// v4Field parses one field of an entry and names it in the error: missing
// when empty, invalid when it does not parse or is not IPv4.
func v4Field(name, value string, parse func(string) (netip.Prefix, error)) (netip.Prefix, error) {
	if strings.TrimSpace(value) == "" {
		return netip.Prefix{}, fmt.Errorf("%s is missing", name)
	}
	p, err := parse(value)
	if err == nil && !p.Addr().Is4() {
		err = errors.New("not IPv4")
	}
	if err != nil {
		return netip.Prefix{}, fmt.Errorf("%s %q: %w", name, value, err)
	}
	return p, nil
}

func parseRange(s string) (netip.Prefix, error) {
	p, err := netip.ParsePrefix(s)
	return p.Masked(), err
}

func parseAddr(s string) (netip.Prefix, error) {
	a, err := netip.ParseAddr(s)
	return netip.PrefixFrom(a, a.BitLen()), err
}

func parseSingle(s string) (netip.Prefix, error) {
	a, err := singleAddr(s)
	return netip.PrefixFrom(a, a.BitLen()), err
}

// overlaps refuses two paired regions whose node or pod ranges overlap: each
// gateway routes every peer range to that peer only, so an overlapping range
// would be claimed by two peers, or by a peer and the region itself.
func overlaps(regions []*region) []error {
	var errs []error
	for i, r := range regions {
		for _, p := range regions[i+1:] {
			for _, a := range entryRanges(r.entry) {
				for _, b := range entryRanges(p.entry) {
					if a.pfx.Overlaps(b.pfx) {
						errs = append(errs, fmt.Errorf("site tunnel entries %q and %q: %s %s of %q overlaps %s %s of %q",
							r.entry.ClusterName, p.entry.ClusterName, a.name, a.pfx, r.entry.ClusterName, b.name, b.pfx, p.entry.ClusterName))
					}
				}
			}
		}
	}
	return errs
}

type namedRange struct {
	name string
	pfx  netip.Prefix
}

// entryRanges returns the entry's node and pod ranges that parse; a range
// that does not is refused by validEntry.
func entryRanges(e Entry) []namedRange {
	var out []namedRange
	for _, f := range [...]struct{ name, value string }{{"nodeCIDR", e.NodeCIDR}, {"podCIDR", e.PodCIDR}} {
		if pfx, err := parseRange(f.value); err == nil {
			out = append(out, namedRange{f.name, pfx})
		}
	}
	return out
}

// singleAddr accepts an address or a single-address prefix.
func singleAddr(s string) (netip.Addr, error) {
	if !strings.Contains(s, "/") {
		return netip.ParseAddr(s)
	}
	p, err := netip.ParsePrefix(s)
	if err != nil {
		return netip.Addr{}, err
	}
	if !p.IsSingleIP() {
		return netip.Addr{}, fmt.Errorf("%s is not a single address", s)
	}
	return p.Addr(), nil
}

// pass reads every status object, then writes every region's tunnel keys.
// A region written this pass is not ready: its gateway has yet to apply it.
func (w Wiring) pass(ctx context.Context, regions []*region) {
	for _, r := range regions {
		r.problems, r.key, r.status, r.mtu = nil, "", nil, ""
		w.readStatus(ctx, r)
	}
	for _, r := range regions {
		changed, err := w.writeTunnel(ctx, r)
		switch {
		case err != nil:
			r.problems = append(r.problems, fmt.Sprintf("tunnel keys not written: %v", err))
		case changed:
			r.problems = append(r.problems, "tunnel keys written; waiting for the gateway to apply them")
		}
	}
}

// readStatus reads only the publicKey, peers and mtu fields of the status object.
func (w Wiring) readStatus(ctx context.Context, r *region) {
	cctx, cancel := context.WithTimeout(ctx, pick(w.CallTimeout, DefaultCallTimeout))
	defer cancel()
	cm, err := r.cluster.Core.CoreV1().ConfigMaps(StatusNamespace).Get(cctx, StatusName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		r.problems = append(r.problems, "no status object "+StatusNamespace+"/"+StatusName+" yet")
		return
	}
	if err != nil {
		r.problems = append(r.problems, fmt.Sprintf("status object not readable: %v", err))
		return
	}
	if raw, decErr := base64.StdEncoding.DecodeString(cm.Data[StatusKeyPublicKey]); decErr == nil && len(raw) == 32 {
		r.key = cm.Data[StatusKeyPublicKey]
	} else {
		r.problems = append(r.problems, "no valid public key in the status object")
	}
	var peers []PeerStatus
	if s := cm.Data[StatusKeyPeers]; s != "" {
		if err := json.Unmarshal([]byte(s), &peers); err != nil {
			r.problems = append(r.problems, "peers of the status object not readable")
		}
	}
	r.status = make(map[string]PeerStatus, len(peers))
	for _, p := range peers {
		r.status[p.Name] = p
	}
	r.mtu = strings.TrimSpace(cm.Data[StatusKeyMTU])
}

// mtuDiffers compares the tunnel MTU the two sides of every pair report.
// Both ends are written the same TunnelMTU, so a difference (one side
// reporting a value the other does not) is a gateway running another value:
// it is reported by name and the mesh is not wired. A side whose status object
// was not read this pass is compared on a later pass.
func (w Wiring) mtuDiffers(regions []*region) error {
	var diffs []string
	for i, r := range regions {
		for _, p := range regions[i+1:] {
			if r.status == nil || p.status == nil || r.mtu == p.mtu || !isPeer(r, p) {
				continue
			}
			diffs = append(diffs, fmt.Sprintf("%s reports tunnel MTU %q, %s reports %q", r.label(), r.mtu, p.label(), p.mtu))
		}
	}
	if len(diffs) == 0 {
		return nil
	}
	for _, d := range diffs {
		w.emit("warn", fmt.Sprintf("Site tunnel: %s; the packs disagree, the mesh is not wired and each region stays up alone", d))
	}
	return fmt.Errorf("site tunnel MTU differs between paired regions, mesh not wired: %s", strings.Join(diffs, " | "))
}

func isPeer(r, p *region) bool {
	for _, q := range r.peers {
		if q == p {
			return true
		}
	}
	return false
}

// writeTunnel patches the region's bootstrap-kit with its tunnel keys. A
// peer whose key is not readable this pass keeps the key written before,
// so a status object that is briefly absent never tears the tunnel down.
func (w Wiring) writeTunnel(ctx context.Context, r *region) (bool, error) {
	t := r.entry.SiteTunnel
	tun, _ := parseSingle(t.TunnelAddress)
	gw, _ := netip.ParseAddr(t.GatewayAddress)
	value := TunnelValue{
		NodeAddress:   gw.String(),
		TunnelAddress: tun.String(),
		ListenPort:    pick(t.ListenPort, DefaultListenPort),
		MTU:           TunnelMTU,
		RouteMTU:      PairMeshMTU,
		Peers:         []TunnelPeer{},
	}
	have, err := w.substitute(ctx, r.dyn, BootstrapKit)
	if err != nil {
		return false, err
	}
	written := writtenKeys(have)
	for _, p := range r.peers {
		key := p.key
		if key == "" {
			key = written[p.entry.ClusterName]
		}
		if key == "" {
			continue
		}
		// Every value was validated by bind; it is written in its canonical
		// form (masked ranges, a /32 tunnel address).
		pt := p.entry.SiteTunnel
		node, _ := parseRange(p.entry.NodeCIDR)
		pod, _ := parseRange(p.entry.PodCIDR)
		ptun, _ := parseSingle(pt.TunnelAddress)
		pgw, _ := netip.ParseAddr(pt.GatewayAddress)
		end, _ := netip.ParseAddr(pt.Endpoint)
		value.Peers = append(value.Peers, TunnelPeer{
			Name:           p.entry.ClusterName,
			PublicKey:      key,
			Endpoint:       net.JoinHostPort(end.String(), strconv.Itoa(pick(pt.ListenPort, DefaultListenPort))),
			NodeCIDR:       node.String(),
			PodCIDR:        pod.String(),
			TunnelAddress:  ptun.String(),
			GatewayAddress: pgw.String(),
			Keepalive:      Keepalive,
		})
	}
	encoded, err := json.Marshal([]TunnelValue{value})
	if err != nil {
		return false, err
	}
	want := map[string]string{KeyEnabled: "true", KeyTunnel: string(encoded)}
	return w.patchKeys(ctx, r.dyn, BootstrapKit, have, want)
}

// writtenKeys returns the peer keys of the SITE_TUNNEL_JSON value already
// inline on a bootstrap-kit, by peer name.
func writtenKeys(have map[string]string) map[string]string {
	out := map[string]string{}
	var values []TunnelValue
	if json.Unmarshal([]byte(have[KeyTunnel]), &values) == nil {
		for _, v := range values {
			for _, p := range v.Peers {
				out[p.Name] = p.PublicKey
			}
		}
	}
	return out
}

// probe checks every region's handshake with, and reach of, every peer.
func (w Wiring) probe(regions []*region) bool {
	now := time.Now()
	if w.Now != nil {
		now = w.Now()
	}
	for _, r := range regions {
		for _, p := range r.peers {
			st, ok := r.status[p.entry.ClusterName]
			at, err := time.Parse(time.RFC3339, st.LatestHandshake)
			switch {
			case r.status == nil:
				// no status object: already a problem of this pass
			case !ok || err != nil:
				r.problems = append(r.problems, fmt.Sprintf("no handshake with %q", p.entry.ClusterName))
			case now.Sub(at) > HandshakeMaxAge:
				// The time and not the age: the record leaves out a line that
				// stays the same, and an age is another one at each pass.
				r.problems = append(r.problems, fmt.Sprintf("last handshake with %q at %s", p.entry.ClusterName, at.UTC().Format(time.RFC3339)))
			case !st.PeerReachable:
				r.problems = append(r.problems, fmt.Sprintf("gateway of %q (%s) not reachable through the tunnel", p.entry.ClusterName, p.entry.SiteTunnel.GatewayAddress))
			}
		}
	}
	for _, r := range regions {
		if len(r.problems) > 0 {
			return false
		}
	}
	return true
}

func (w Wiring) notAnswering(regions []*region) error {
	var names []string
	for _, r := range regions {
		if len(r.problems) == 0 {
			continue
		}
		names = append(names, fmt.Sprintf("%s: %s", r.label(), strings.Join(r.problems, "; ")))
		w.emit("warn", fmt.Sprintf("Site tunnel: %s not answering (%s); the mesh is not wired and the region stays up alone",
			r.label(), strings.Join(r.problems, "; ")))
	}
	return fmt.Errorf("site tunnel not answering in both directions, mesh not wired: %s", strings.Join(names, " | "))
}

// wireMesh writes the mesh keys into the sovereign-tls and bootstrap-kit
// Kustomizations of every paired region: the in-pack peers of the region's
// sovereign-variables plus each cross-group peer, dialled at its gateway
// address through the tunnel.
func (w Wiring) wireMesh(ctx context.Context, regions []*region) error {
	var errs []error
	for _, r := range regions {
		err := w.wireMeshRegion(ctx, r)
		if err != nil {
			w.emit("warn", fmt.Sprintf("Site tunnel: mesh keys not written in %s: %v", r.label(), err))
			errs = append(errs, fmt.Errorf("%s: %w", r.label(), err))
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("mesh keys not written through the site tunnel: %w", errors.Join(errs...))
	}
	return nil
}

func (w Wiring) wireMeshRegion(ctx context.Context, r *region) error {
	peers, err := w.meshPeers(ctx, r)
	if err != nil {
		return err
	}
	want := map[string]string{KeyMeshEnabled: "true", KeyMeshAuthMode: "cluster", KeyMeshPeers: peers}
	for _, name := range []string{SovereignTLS, BootstrapKit} {
		if _, err := w.patchDiff(ctx, r.dyn, name, want); err != nil {
			return fmt.Errorf("kustomization %s/%s: %w", FluxNamespace, name, err)
		}
	}
	return nil
}

// meshPeers merges the cross-group peers into the region's in-pack list by name.
func (w Wiring) meshPeers(ctx context.Context, r *region) (string, error) {
	cctx, cancel := context.WithTimeout(ctx, pick(w.CallTimeout, DefaultCallTimeout))
	defer cancel()
	var list []json.RawMessage
	cm, err := r.cluster.Core.CoreV1().ConfigMaps(FluxNamespace).Get(cctx, VariablesName, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
	case err != nil:
		return "", fmt.Errorf("configmap %s/%s: %w", FluxNamespace, VariablesName, err)
	case strings.TrimSpace(cm.Data[KeyMeshPeers]) != "":
		if err := json.Unmarshal([]byte(cm.Data[KeyMeshPeers]), &list); err != nil {
			return "", fmt.Errorf("configmap %s/%s %s is not a JSON array: %w", FluxNamespace, VariablesName, KeyMeshPeers, err)
		}
	}
	for _, p := range r.peers {
		raw, err := json.Marshal(meshPeer{Name: p.entry.ClusterName, Port: p.entry.MeshPort, IPs: []string{p.entry.SiteTunnel.GatewayAddress}})
		if err != nil {
			return "", err
		}
		replaced := false
		for i, item := range list {
			var named struct {
				Name string `json:"name"`
			}
			if json.Unmarshal(item, &named) == nil && named.Name == p.entry.ClusterName {
				list[i], replaced = raw, true
			}
		}
		if !replaced {
			list = append(list, raw)
		}
	}
	out, err := json.Marshal(list)
	return string(out), err
}

func (w Wiring) substitute(ctx context.Context, dyn dynamic.Interface, name string) (map[string]string, error) {
	cctx, cancel := context.WithTimeout(ctx, pick(w.CallTimeout, DefaultCallTimeout))
	defer cancel()
	obj, err := dyn.Resource(kustomizationGVR).Namespace(FluxNamespace).Get(cctx, name, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	have, _, err := unstructured.NestedStringMap(obj.Object, "spec", "postBuild", "substitute")
	if err != nil {
		return nil, fmt.Errorf("kustomization %s/%s postBuild.substitute: %w", FluxNamespace, name, err)
	}
	return have, nil
}

// patchDiff merge-patches only the keys whose inline value differs, with a
// reconcile stamp, through the caller's writer (Wiring.Write). It reports
// whether a patch was sent.
func (w Wiring) patchDiff(ctx context.Context, dyn dynamic.Interface, name string, want map[string]string) (bool, error) {
	have, err := w.substitute(ctx, dyn, name)
	if err != nil {
		return false, err
	}
	return w.patchKeys(ctx, dyn, name, have, want)
}

// patchKeys is patchDiff against substitute values already read.
func (w Wiring) patchKeys(ctx context.Context, dyn dynamic.Interface, name string, have, want map[string]string) (bool, error) {
	diff := map[string]any{}
	for k, v := range want {
		if cur, ok := have[k]; !ok || cur != v {
			diff[k] = v
		}
	}
	if len(diff) == 0 {
		return false, nil
	}
	now := time.Now()
	if w.Now != nil {
		now = w.Now()
	}
	body, err := json.Marshal(map[string]any{
		"metadata": map[string]any{"annotations": map[string]any{requestedAtAnnotation: now.UTC().Format(time.RFC3339Nano)}},
		"spec":     map[string]any{"postBuild": map[string]any{"substitute": diff}},
	})
	if err != nil {
		return false, err
	}
	cctx, cancel := context.WithTimeout(ctx, pick(w.CallTimeout, DefaultCallTimeout))
	defer cancel()
	if err := w.Write(cctx, dyn, name, body); err != nil {
		return false, err
	}
	return true, nil
}

func (w Wiring) emit(level, msg string) {
	if w.Emit != nil {
		w.Emit(level, msg)
	}
}

func pick[T comparable](v, def T) T {
	var zero T
	if v == zero {
		return def
	}
	return v
}
