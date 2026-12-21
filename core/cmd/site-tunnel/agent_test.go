package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/kubernetes/fake"
	"sigs.k8s.io/yaml"
)

const (
	testLink   = "wg-site"
	testConfig = "/etc/site-tunnel/config.yaml"
	testKey    = "/var/lib/site-tunnel/private.key"
	testNS     = "kube-system"
	testCM     = "site-tunnel-status"
	testProbe  = "10.20.0.5:6443"
)

var (
	testNow     = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	testGateway = netip.MustParseAddr("10.10.0.5")
)

// probeSet answers the agent's probes: every address answers unless an error
// is set for it.
type probeSet struct {
	mu    sync.Mutex
	errs  map[string]error
	dials []string
}

func (p *probeSet) probe(_ context.Context, addr string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.dials = append(p.dials, addr)
	return p.errs[addr]
}

func (p *probeSet) set(addr string, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.errs[addr] = err
}

// rig is one gateway node with its agent, a fake cluster and a captured log.
type rig struct {
	t       *testing.T
	host    *fakeHost
	client  *fake.Clientset
	logs    *syncBuffer
	probes  *probeSet
	agent   *Agent
	spec    TunnelSpec
	peerPub wgtypes.Key
}

func mustKey(t *testing.T) wgtypes.Key {
	t.Helper()
	k, err := wgtypes.GeneratePrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func testSpec(peerPub string) TunnelSpec {
	return TunnelSpec{
		NodeAddress:   "10.10.0.5",
		TunnelAddress: "10.99.0.1/32",
		ListenPort:    51820,
		MTU:           1400,
		RouteMTU:      1380,
		Keepalive:     25,
		ProbePort:     6443,
		Peers: []PeerSpec{{
			Name:           "region-b",
			PublicKey:      peerPub,
			Endpoint:       "198.51.100.7:51820",
			NodeCIDR:       "10.20.0.0/16",
			PodCIDR:        "10.244.0.0/16",
			TunnelAddress:  "10.99.0.2",
			GatewayAddress: "10.20.0.5",
		}},
	}
}

func newRig(t *testing.T) *rig {
	t.Helper()
	r := &rig{
		t:       t,
		host:    newFakeHost(),
		client:  fake.NewClientset(),
		logs:    &syncBuffer{},
		probes:  &probeSet{errs: map[string]error{}},
		peerPub: mustKey(t).PublicKey(),
	}
	r.spec = testSpec(r.peerPub.String())
	r.writeConfig(File{Tunnel: []TunnelSpec{r.spec}})
	r.handshakeAt(r.peerPub, testNow.Add(-10*time.Second))
	r.agent = r.newAgent(testGateway)
	return r
}

func (r *rig) newAgent(nodeIP netip.Addr) *Agent {
	return &Agent{
		Host:       r.host,
		Status:     configMapStatus{Client: r.client, Namespace: testNS, Name: testCM},
		Probe:      r.probes.probe,
		Log:        slog.New(slog.NewJSONHandler(r.logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		Now:        func() time.Time { return testNow },
		LinkName:   testLink,
		ConfigPath: testConfig,
		KeyPath:    testKey,
		NodeIP:     nodeIP,
	}
}

func (r *rig) writeConfig(f File) {
	r.t.Helper()
	data, err := yaml.Marshal(f)
	if err != nil {
		r.t.Fatal(err)
	}
	r.host.mutate(func(h *fakeHost) { h.files[testConfig] = fakeFile{data: data, mode: 0o644} })
}

func (r *rig) setSpec(mutate func(s *TunnelSpec)) {
	r.t.Helper()
	mutate(&r.spec)
	r.writeConfig(File{Tunnel: []TunnelSpec{r.spec}})
}

func (r *rig) handshakeAt(k wgtypes.Key, at time.Time) {
	r.host.mutate(func(h *fakeHost) { h.handshakes[k] = at })
}

func (r *rig) reconcile() {
	r.t.Helper()
	if err := r.agent.Reconcile(context.Background()); err != nil {
		r.t.Fatalf("reconcile: %v", err)
	}
}

// reset forgets the calls and the cluster actions seen so far.
func (r *rig) reset() {
	r.host.takeCalls()
	r.client.ClearActions()
}

func (r *rig) statusMap() (*corev1.ConfigMap, bool) {
	r.t.Helper()
	cm, err := r.client.Tracker().Get(corev1.SchemeGroupVersion.WithResource("configmaps"), testNS, testCM)
	if apierrors.IsNotFound(err) {
		return nil, false
	}
	if err != nil {
		r.t.Fatal(err)
	}
	return cm.(*corev1.ConfigMap), true
}

func (r *rig) peerStatuses() []PeerStatus {
	r.t.Helper()
	cm, ok := r.statusMap()
	if !ok {
		r.t.Fatal("the status ConfigMap is missing")
	}
	var ps []PeerStatus
	if err := json.Unmarshal([]byte(cm.Data["peers"]), &ps); err != nil {
		r.t.Fatalf("peers %q: %v", cm.Data["peers"], err)
	}
	return ps
}

func (r *rig) nodeKey() wgtypes.Key {
	r.t.Helper()
	f, ok := r.host.file(testKey)
	if !ok {
		r.t.Fatal("the key file is missing")
	}
	k, err := wgtypes.ParseKey(strings.TrimSpace(string(f.data)))
	if err != nil {
		r.t.Fatalf("the key file does not hold a key: %v", err)
	}
	return k
}

func (r *rig) verbs() []string {
	var out []string
	for _, a := range r.client.Actions() {
		out = append(out, a.GetVerb()+" "+a.GetResource().Resource)
	}
	return out
}

func wantCalls(t *testing.T, got, want []string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Fatalf("calls:\n got  %q\n want %q", got, want)
	}
}

// createCalls are the calls that build the tunnel on a node that has none.
var createCalls = []string{
	"AddWireGuardLink wg-site",
	"SetLinkMTU wg-site 1400",
	"SetLinkUp wg-site",
	"AddAddress wg-site 10.99.0.1/32",
	"ConfigureDevice wg-site privateKey=true listenPort=51820 replacePeers=false remove=0 set=1",
	"ReplaceRoute wg-site 10.20.0.0/16 src 10.10.0.5 mtu 1380",
	"ReplaceRoute wg-site 10.244.0.0/16 src 10.10.0.5 mtu 1380",
	"ReplaceRoute wg-site 10.99.0.2/32 src 10.10.0.5 mtu 1380",
}

func TestReconcileCreatesTheTunnel(t *testing.T) {
	r := newRig(t)
	r.reconcile()

	want := append([]string{
		"WriteFile /var/lib/site-tunnel/private.key -rw-------",
	}, createCalls...)
	wantCalls(t, r.host.takeCalls(), want)

	pub := r.nodeKey().PublicKey().String()
	snap := r.host.snapshot()
	for _, line := range []string{
		"link wg-site type=wireguard mtu=1400 up=true",
		"address wg-site 10.99.0.1/32",
		"device wg-site publicKey=" + pub + " listenPort=51820",
		"peer wg-site " + r.peerPub.String() + " endpoint=198.51.100.7:51820 keepalive=25s allowed=10.20.0.0/16,10.244.0.0/16,10.99.0.2/32",
		"route wg-site 10.20.0.0/16 src=10.10.0.5 mtu=1380",
		"route wg-site 10.244.0.0/16 src=10.10.0.5 mtu=1380",
		"route wg-site 10.99.0.2/32 src=10.10.0.5 mtu=1380",
		"sysctl net.ipv4.ip_forward=1",
	} {
		if !strings.Contains(snap, line+"\n") && !strings.HasSuffix(snap, line) {
			t.Errorf("the node lacks %q:\n%s", line, snap)
		}
	}

	cm, ok := r.statusMap()
	if !ok {
		t.Fatal("the status ConfigMap was not created")
	}
	if cm.Data["publicKey"] != pub || cm.Data["listenPort"] != "51820" || cm.Data["ready"] != "true" {
		t.Errorf("status data %v; want publicKey %s, listenPort 51820, ready true", cm.Data, pub)
	}
	if cm.Labels[statusLabel] != "site-tunnel" {
		t.Errorf("status labels %v", cm.Labels)
	}
	wantPeer := PeerStatus{
		Name:            "region-b",
		PublicKey:       r.peerPub.String(),
		LatestHandshake: "2026-12-01T11:59:50Z",
		HandshakeFresh:  true,
		PeerReachable:   true,
	}
	if ps := r.peerStatuses(); len(ps) != 1 || ps[0] != wantPeer {
		t.Errorf("peers %+v; want %+v", ps, wantPeer)
	}
	if !slices.Equal(r.probes.dials, []string{testProbe}) {
		t.Errorf("probes dialled %q; want %q", r.probes.dials, testProbe)
	}
}

// logLines returns the captured log lines that carry msg.
func (r *rig) logLines(msg string) []string {
	var out []string
	for line := range strings.SplitSeq(r.logs.String(), "\n") {
		if strings.Contains(line, `"msg":"`+msg+`"`) {
			out = append(out, line)
		}
	}
	return out
}

// TestForwardingOffChangesNothingOnTheNode: the agent never writes the
// forwarding setting. With it off, no call changes the node (no key file, no
// link, no setting), the status says not ready with the reason, and one line
// is logged however often the loop runs.
func TestForwardingOffChangesNothingOnTheNode(t *testing.T) {
	r := newRig(t)
	r.host.mutate(func(h *fakeHost) { h.sysctl[ipForward] = "0" })
	before := r.host.snapshot()

	for range 3 {
		r.reconcile()
	}
	wantCalls(t, r.host.takeCalls(), nil)
	if got := r.host.snapshot(); got != before {
		t.Errorf("the node changed:\n%s\nwas\n%s", got, before)
	}
	if _, ok, _ := r.host.Link(testLink); ok {
		t.Error("a tunnel link was created with forwarding off")
	}
	if _, ok := r.host.file(testKey); ok {
		t.Error("a key file was written with forwarding off")
	}
	cm, ok := r.statusMap()
	if !ok {
		t.Fatal("the status ConfigMap was not written")
	}
	if cm.Data["ready"] != "false" || cm.Data["reason"] != reasonForwardingOff || cm.Data["publicKey"] != "" {
		t.Errorf("status data %v; want ready false, reason %q, no public key", cm.Data, reasonForwardingOff)
	}
	if n := len(r.logLines(reasonForwardingOff)); n != 1 {
		t.Errorf("%d log lines say %q; want 1:\n%s", n, reasonForwardingOff, r.logs.String())
	}
	if len(r.probes.dials) != 0 {
		t.Errorf("probes dialled %q with forwarding off", r.probes.dials)
	}

	// Forwarding turned on by the node's owner: the agent proceeds as usual.
	r.host.mutate(func(h *fakeHost) { h.sysctl[ipForward] = "1" })
	r.reconcile()
	want := append([]string{"WriteFile /var/lib/site-tunnel/private.key -rw-------"}, createCalls...)
	wantCalls(t, r.host.takeCalls(), want)
	cm, _ = r.statusMap()
	if cm.Data["ready"] != "true" || cm.Data["reason"] != "" {
		t.Errorf("status data %v after forwarding came on; want ready true, no reason", cm.Data)
	}
}

// TestForwardingOffLeavesAnExistingTunnelAlone: forwarding switched off
// under a running tunnel. The agent touches nothing on the node and reports
// not ready with the reason.
func TestForwardingOffLeavesAnExistingTunnelAlone(t *testing.T) {
	r := newRig(t)
	r.reconcile()
	before := r.host.snapshot()
	r.reset()

	r.host.mutate(func(h *fakeHost) { h.sysctl[ipForward] = "0" })
	off := r.host.snapshot()
	r.reconcile()
	wantCalls(t, r.host.takeCalls(), nil)
	if got := r.host.snapshot(); got != off {
		t.Errorf("the node changed:\n%s\nwas\n%s", got, off)
	}
	if off == before {
		t.Fatal("switching forwarding off changed nothing in the fake")
	}
	cm, _ := r.statusMap()
	if cm.Data["ready"] != "false" || cm.Data["reason"] != reasonForwardingOff {
		t.Errorf("status data %v; want ready false, reason %q", cm.Data, reasonForwardingOff)
	}
}

func TestReconcileInStateChangesNothing(t *testing.T) {
	r := newRig(t)
	r.reconcile()
	before := r.host.snapshot()
	r.reset()

	for range 3 {
		r.reconcile()
	}
	wantCalls(t, r.host.takeCalls(), nil)
	if got := r.host.snapshot(); got != before {
		t.Errorf("the node changed:\n%s\nwas\n%s", got, before)
	}
	for _, v := range r.verbs() {
		if v != "get configmaps" {
			t.Errorf("cluster action %q in state; only reads are expected", v)
		}
	}
}

func routeTo(l *fakeLink, dst string) *Route {
	for i := range l.routes {
		if l.routes[i].Dst == netip.MustParsePrefix(dst) {
			return &l.routes[i]
		}
	}
	panic("no route to " + dst)
}

func TestReconcileCorrectsDrift(t *testing.T) {
	setPeer := "ConfigureDevice wg-site privateKey=false listenPort=unchanged replacePeers=false remove=0 set=1"
	other := mustKey(t)
	cases := []struct {
		name  string
		drift func(h *fakeHost)
		want  []string
	}{
		{"link MTU", func(h *fakeHost) { h.links[testLink].link.MTU = 1500 }, []string{"SetLinkMTU wg-site 1400"}},
		{"link down", func(h *fakeHost) { h.links[testLink].link.Up = false }, []string{"SetLinkUp wg-site"}},
		{"extra address", func(h *fakeHost) {
			l := h.links[testLink]
			l.addrs = append(l.addrs, netip.MustParsePrefix("10.99.0.9/32"))
		}, []string{"DeleteAddress wg-site 10.99.0.9/32"}},
		{"missing address", func(h *fakeHost) { h.links[testLink].addrs = nil }, []string{"AddAddress wg-site 10.99.0.1/32"}},
		{"route source", func(h *fakeHost) {
			routeTo(h.links[testLink], "10.20.0.0/16").Src = netip.MustParseAddr("10.10.0.9")
		}, []string{"ReplaceRoute wg-site 10.20.0.0/16 src 10.10.0.5 mtu 1380"}},
		{"route MTU", func(h *fakeHost) {
			routeTo(h.links[testLink], "10.244.0.0/16").MTU = 0
		}, []string{"ReplaceRoute wg-site 10.244.0.0/16 src 10.10.0.5 mtu 1380"}},
		{"extra route", func(h *fakeHost) {
			l := h.links[testLink]
			l.routes = append(l.routes, Route{Dst: netip.MustParsePrefix("10.30.0.0/16"), Src: testGateway})
		}, []string{"DeleteRoute wg-site 10.30.0.0/16"}},
		{"missing route", func(h *fakeHost) {
			l := h.links[testLink]
			l.routes = slices.DeleteFunc(l.routes, func(r Route) bool { return r.Dst == netip.MustParsePrefix("10.99.0.2/32") })
		}, []string{"ReplaceRoute wg-site 10.99.0.2/32 src 10.10.0.5 mtu 1380"}},
		{"doubled route", func(h *fakeHost) {
			l := h.links[testLink]
			l.routes = append(l.routes, Route{Dst: netip.MustParsePrefix("10.20.0.0/16"), Src: netip.MustParseAddr("10.10.0.9")})
		}, []string{
			"DeleteRoute wg-site 10.20.0.0/16",
			"DeleteRoute wg-site 10.20.0.0/16",
			"ReplaceRoute wg-site 10.20.0.0/16 src 10.10.0.5 mtu 1380",
		}},
		{"peer endpoint", func(h *fakeHost) {
			h.links[testLink].dev.peers[0].Endpoint = netip.MustParseAddrPort("203.0.113.9:51820")
		}, []string{setPeer}},
		{"peer allowed ranges", func(h *fakeHost) {
			p := &h.links[testLink].dev.peers[0]
			p.AllowedIPs = p.AllowedIPs[:1]
		}, []string{setPeer}},
		{"peer keepalive", func(h *fakeHost) { h.links[testLink].dev.peers[0].Keepalive = 0 }, []string{setPeer}},
		{"extra peer", func(h *fakeHost) {
			d := h.links[testLink].dev
			d.peers = append(d.peers, DevicePeer{
				PublicKey:  other.PublicKey(),
				Endpoint:   netip.MustParseAddrPort("192.0.2.4:51820"),
				AllowedIPs: []netip.Prefix{netip.MustParsePrefix("10.50.0.0/16")},
			})
		}, []string{"ConfigureDevice wg-site privateKey=false listenPort=unchanged replacePeers=false remove=1 set=0"}},
		{"missing peer", func(h *fakeHost) { h.links[testLink].dev.peers = nil }, []string{setPeer}},
		{"listen port", func(h *fakeHost) { h.links[testLink].dev.listenPort = 51821 },
			[]string{"ConfigureDevice wg-site privateKey=false listenPort=51820 replacePeers=false remove=0 set=0"}},
		{"device key", func(h *fakeHost) { h.links[testLink].dev.priv = other },
			[]string{"ConfigureDevice wg-site privateKey=true listenPort=unchanged replacePeers=false remove=0 set=0"}},
		{"key file mode", func(h *fakeHost) {
			f := h.files[testKey]
			f.mode = 0o644
			h.files[testKey] = f
		}, []string{"Chmod /var/lib/site-tunnel/private.key -rw-------"}},
		{"link deleted", func(h *fakeHost) { delete(h.links, testLink) }, createCalls},
		{"link of another type", func(h *fakeHost) {
			h.links[testLink] = &fakeLink{link: Link{Type: "dummy", MTU: 1500, Up: true}}
		}, append([]string{"DeleteLink wg-site"}, createCalls...)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t)
			r.reconcile()
			baseline := r.host.snapshot()
			cm, _ := r.statusMap()
			baseData := cm.Data
			r.reset()

			r.host.mutate(tc.drift)
			if r.host.snapshot() == baseline {
				t.Fatal("the drift changed nothing")
			}
			r.reconcile()
			wantCalls(t, r.host.takeCalls(), tc.want)
			if got := r.host.snapshot(); got != baseline {
				t.Errorf("after the correction:\n%s\nwant\n%s", got, baseline)
			}
			if cm, _ := r.statusMap(); !maps.Equal(cm.Data, baseData) {
				t.Errorf("status %v; want %v", cm.Data, baseData)
			}
			r.reconcile()
			wantCalls(t, r.host.takeCalls(), nil)
		})
	}
}

// withoutConfig drops the configuration file from a snapshot, for tests that
// change only that file.
func withoutConfig(snap string) string {
	lines := strings.Split(snap, "\n")
	lines = slices.DeleteFunc(lines, func(l string) bool { return strings.HasPrefix(l, "file "+testConfig+" ") })
	return strings.Join(lines, "\n")
}

func TestReconcileBadConfigurationChangesNothing(t *testing.T) {
	for _, tc := range []struct {
		name string
		data string
	}{
		{"not YAML", "tunnel: [\n"},
		{"unknown field", "tunnel:\n- nodeAddress: 10.10.0.5\n  colour: blue\n"},
		{"bad peer", "tunnel:\n- nodeAddress: 10.10.0.5\n  tunnelAddress: 10.99.0.1\n  listenPort: 51820\n  mtu: 1400\n  probePort: 6443\n  peers:\n  - name: region-b\n    publicKey: nope\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t)
			r.reconcile()
			before := r.host.snapshot()
			r.reset()
			r.host.mutate(func(h *fakeHost) { h.files[testConfig] = fakeFile{data: []byte(tc.data), mode: 0o644} })
			if err := r.agent.Reconcile(context.Background()); err == nil {
				t.Fatal("a configuration that does not pass its checks was accepted")
			}
			wantCalls(t, r.host.takeCalls(), nil)
			if got := withoutConfig(r.host.snapshot()); got != withoutConfig(before) {
				t.Errorf("the node changed:\n%s\nwas\n%s", got, before)
			}
			if len(r.client.Actions()) != 0 {
				t.Errorf("cluster actions %q", r.verbs())
			}
			if !r.host.hasLink(testLink) {
				t.Error("the link was removed")
			}
		})
	}
	r := newRig(t)
	r.host.mutate(func(h *fakeHost) { delete(h.files, testConfig) })
	if err := r.agent.Reconcile(context.Background()); err == nil {
		t.Fatal("a missing configuration file was accepted")
	}
	wantCalls(t, r.host.takeCalls(), nil)
}

func TestNotTheGatewayStaysIdle(t *testing.T) {
	r := newRig(t)
	r.agent = r.newAgent(netip.MustParseAddr("10.10.0.6"))
	before := r.host.snapshot()
	for range 2 {
		r.reconcile()
	}
	wantCalls(t, r.host.takeCalls(), nil)
	if got := r.host.snapshot(); got != before {
		t.Errorf("the node changed:\n%s\nwas\n%s", got, before)
	}
	if len(r.client.Actions()) != 0 {
		t.Errorf("cluster actions %q off the gateway", r.verbs())
	}
	if _, ok := r.host.file(testKey); ok {
		t.Error("a key was generated off the gateway")
	}

	// No pairing at all, on a node that never was the gateway.
	r.writeConfig(File{})
	r.reconcile()
	wantCalls(t, r.host.takeCalls(), nil)
	if len(r.client.Actions()) != 0 {
		t.Errorf("cluster actions %q without a pairing", r.verbs())
	}
}

func TestPairingRemovedRemovesTheLinkAndTheStatus(t *testing.T) {
	r := newRig(t)
	r.reconcile()
	key, _ := r.host.file(testKey)
	pub := r.nodeKey().PublicKey().String()
	r.reset()

	r.writeConfig(File{})
	r.reconcile()
	wantCalls(t, r.host.takeCalls(), []string{"DeleteLink wg-site"})
	if v := r.verbs(); !slices.Equal(v, []string{"delete configmaps"}) {
		t.Errorf("cluster actions %q; want one delete", v)
	}
	if _, ok := r.statusMap(); ok {
		t.Error("the status ConfigMap is still there")
	}
	if f, ok := r.host.file(testKey); !ok || string(f.data) != string(key.data) || f.mode != keyFileMode {
		t.Error("the key file was changed; it is kept for a later pairing")
	}

	r.reset()
	r.reconcile()
	wantCalls(t, r.host.takeCalls(), nil)
	if len(r.client.Actions()) != 0 {
		t.Errorf("cluster actions %q on the second run", r.verbs())
	}

	// The pairing comes back: the same key is used and published again.
	r.writeConfig(File{Tunnel: []TunnelSpec{r.spec}})
	r.reconcile()
	wantCalls(t, r.host.takeCalls(), createCalls)
	if cm, ok := r.statusMap(); !ok || cm.Data["publicKey"] != pub {
		t.Errorf("status after the pairing came back: %v; want publicKey %s", cm, pub)
	}
}

func TestGatewayMovedRemovesOnlyTheLink(t *testing.T) {
	r := newRig(t)
	r.reconcile()
	r.reset()
	r.setSpec(func(s *TunnelSpec) { s.NodeAddress = "10.10.0.6" })
	r.reconcile()
	wantCalls(t, r.host.takeCalls(), []string{"DeleteLink wg-site"})
	if len(r.client.Actions()) != 0 {
		t.Errorf("cluster actions %q; the status belongs to the new gateway", r.verbs())
	}
	if _, ok := r.statusMap(); !ok {
		t.Error("the status ConfigMap was removed")
	}
}

func TestPeerKeyChangeReplacesThePeerAndKeepsTheLink(t *testing.T) {
	r := newRig(t)
	r.reconcile()
	r.reset()

	newPub := mustKey(t).PublicKey()
	r.handshakeAt(newPub, testNow.Add(-5*time.Second))
	r.setSpec(func(s *TunnelSpec) { s.Peers[0].PublicKey = newPub.String() })
	r.reconcile()
	wantCalls(t, r.host.takeCalls(), []string{
		"ConfigureDevice wg-site privateKey=false listenPort=unchanged replacePeers=false remove=1 set=1",
	})
	snap := r.host.snapshot()
	if strings.Contains(snap, r.peerPub.String()) {
		t.Errorf("the old peer is still on the device:\n%s", snap)
	}
	if !strings.Contains(snap, "peer wg-site "+newPub.String()+" endpoint=198.51.100.7:51820 keepalive=25s allowed=10.20.0.0/16,10.244.0.0/16,10.99.0.2/32") {
		t.Errorf("the new peer is not on the device:\n%s", snap)
	}
	if ps := r.peerStatuses(); len(ps) != 1 || ps[0].PublicKey != newPub.String() || !ps[0].HandshakeFresh {
		t.Errorf("peers %+v; want the new key with a fresh handshake", ps)
	}
}

func TestReadiness(t *testing.T) {
	cases := []struct {
		name      string
		handshake time.Duration // before now; 0 is no handshake
		probeErr  error
		noPeers   bool
		ready     bool
		fresh     bool
		reachable bool
		latest    string
	}{
		{name: "fresh and answering", handshake: 10 * time.Second, ready: true, fresh: true, reachable: true, latest: "2026-12-01T11:59:50Z"},
		{name: "handshake at the limit", handshake: 180 * time.Second, ready: true, fresh: true, reachable: true, latest: "2026-12-01T11:57:00Z"},
		{name: "stale handshake", handshake: 181 * time.Second, reachable: true, latest: "2026-12-01T11:56:59Z"},
		{name: "no handshake", reachable: true},
		{name: "not answering", handshake: 10 * time.Second, probeErr: errors.New("connection refused"), fresh: true, latest: "2026-12-01T11:59:50Z"},
		{name: "no peers", noPeers: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t)
			r.host.mutate(func(h *fakeHost) { delete(h.handshakes, r.peerPub) })
			if tc.handshake > 0 {
				r.handshakeAt(r.peerPub, testNow.Add(-tc.handshake))
			}
			r.probes.set(testProbe, tc.probeErr)
			if tc.noPeers {
				r.setSpec(func(s *TunnelSpec) { s.Peers = nil })
			}
			r.reconcile()
			cm, _ := r.statusMap()
			if got := cm.Data["ready"]; got != map[bool]string{true: "true", false: "false"}[tc.ready] {
				t.Errorf("ready %s; want %t", got, tc.ready)
			}
			ps := r.peerStatuses()
			if tc.noPeers {
				if cm.Data["peers"] != "[]" {
					t.Errorf("peers %q; want []", cm.Data["peers"])
				}
				return
			}
			want := PeerStatus{Name: "region-b", PublicKey: r.peerPub.String(), LatestHandshake: tc.latest, HandshakeFresh: tc.fresh, PeerReachable: tc.reachable}
			if len(ps) != 1 || ps[0] != want {
				t.Errorf("peers %+v; want %+v", ps, want)
			}
		})
	}
}

func TestReachabilityIsLoggedOnChangeOnly(t *testing.T) {
	r := newRig(t)
	r.probes.set(testProbe, errors.New("connection refused"))
	for range 3 {
		r.reconcile()
	}
	r.probes.set(testProbe, nil)
	for range 2 {
		r.reconcile()
	}
	logs := r.logs.String()
	if n := strings.Count(logs, "the peer does not answer through the tunnel"); n != 1 {
		t.Errorf("%d lines saying the peer does not answer; want 1", n)
	}
	if n := strings.Count(logs, "the peer answers through the tunnel"); n != 1 {
		t.Errorf("%d lines saying the peer answers; want 1", n)
	}
}
