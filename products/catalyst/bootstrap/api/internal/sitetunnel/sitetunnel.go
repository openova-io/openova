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
//     public key, endpoint and ranges (a changed key is rewritten);
//  3. check: where a status object reports the tunnel's MTU, both sides of a
//     pair report the same value; a difference is reported by name and ends
//     the run without the mesh (the MTU is the packs' setting, fixed at first
//     boot: the wiring never writes one);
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

// TunnelPeer is one peer of the SITE_TUNNEL_JSON value.
type TunnelPeer struct {
	Name                string   `json:"name"`
	PublicKey           string   `json:"publicKey"`
	Endpoint            string   `json:"endpoint"`
	AllowedIPs          []string `json:"allowedIPs"`
	PersistentKeepalive int      `json:"persistentKeepalive"`
}

// TunnelValue is the one object of the SITE_TUNNEL_JSON value.
type TunnelValue struct {
	NodeAddress   string       `json:"nodeAddress"`
	TunnelAddress string       `json:"tunnelAddress"`
	ListenPort    int          `json:"listenPort"`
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
	for _, r := range regions {
		e := r.entry
		if e.ClusterName == "" || seen[e.ClusterName] {
			errs = append(errs, fmt.Errorf("site tunnel entry: cluster name %q empty or repeated", e.ClusterName))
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

func validEntry(e Entry) error {
	node, err := netip.ParsePrefix(e.NodeCIDR)
	if err != nil {
		return fmt.Errorf("node range: %w", err)
	}
	if _, err := netip.ParsePrefix(e.PodCIDR); err != nil {
		return fmt.Errorf("pod range: %w", err)
	}
	if e.MeshPort < 1 || e.MeshPort > 65535 {
		return fmt.Errorf("mesh port %d out of range", e.MeshPort)
	}
	t := e.SiteTunnel
	if _, err := netip.ParseAddr(t.Endpoint); err != nil {
		return fmt.Errorf("endpoint: %w", err)
	}
	gw, err := netip.ParseAddr(t.GatewayAddress)
	if err != nil {
		return fmt.Errorf("gateway address: %w", err)
	}
	tun, err := singleAddr(t.TunnelAddress)
	if err != nil {
		return fmt.Errorf("tunnel address: %w", err)
	}
	if !node.Contains(gw) || !node.Contains(tun) {
		return fmt.Errorf("gateway and tunnel addresses must sit inside the node range %s", node)
	}
	if t.ListenPort < 0 || t.ListenPort > 65535 {
		return fmt.Errorf("listen port %d out of range", t.ListenPort)
	}
	return nil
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
// The value is the packs' setting, fixed at first boot, so a difference
// (one side reporting a value the other does not) is a wrong pack: it is
// reported by name and the mesh is not wired. A side whose status object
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
	tun, _ := singleAddr(t.TunnelAddress)
	value := TunnelValue{
		NodeAddress:   t.GatewayAddress,
		TunnelAddress: netip.PrefixFrom(tun, tun.BitLen()).String(),
		ListenPort:    pick(t.ListenPort, DefaultListenPort),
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
		pt := p.entry.SiteTunnel
		ptun, _ := singleAddr(pt.TunnelAddress)
		value.Peers = append(value.Peers, TunnelPeer{
			Name:                p.entry.ClusterName,
			PublicKey:           key,
			Endpoint:            net.JoinHostPort(pt.Endpoint, strconv.Itoa(pick(pt.ListenPort, DefaultListenPort))),
			AllowedIPs:          []string{p.entry.NodeCIDR, p.entry.PodCIDR, netip.PrefixFrom(ptun, ptun.BitLen()).String()},
			PersistentKeepalive: Keepalive,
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
				r.problems = append(r.problems, fmt.Sprintf("last handshake with %q %s ago", p.entry.ClusterName, now.Sub(at).Round(time.Second)))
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
