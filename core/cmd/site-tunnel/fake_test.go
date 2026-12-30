package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"net/netip"
	"slices"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"
)

// fakeHost is the node in memory. It keeps links, addresses, routes, the
// WireGuard device, files and kernel settings, and records every call that
// changes something. The record never holds key material: a device change is
// recorded by what kind of change it is.
type fakeHost struct {
	mu         sync.Mutex
	links      map[string]*fakeLink
	files      map[string]fakeFile
	sysctl     map[string]string
	handshakes map[wgtypes.Key]time.Time
	calls      []string
	// failConfigure, when set, is returned by ConfigureDevice, which then
	// changes nothing.
	failConfigure error
	// sourceGone stands for a node that lost its own address: the kernel
	// refuses a route whose preferred source is not an address of the node.
	sourceGone bool
	// nextIndex is the index the next new link gets, as the kernel numbers
	// links.
	nextIndex int
	// events is what Watch hands the agent: the test sends the node's events
	// on it and closes it to stand for a lost source.
	events chan Event
}

type fakeLink struct {
	link   Link
	addrs  []netip.Prefix
	routes []Route
	// dev is nil for a link that is not a WireGuard link.
	dev *fakeDevice
}

type fakeDevice struct {
	priv       wgtypes.Key
	hasKey     bool
	listenPort int
	peers      []DevicePeer
}

type fakeFile struct {
	data []byte
	mode fs.FileMode
}

// fakeDefaultMTU is the MTU a new link gets, as the kernel gives one.
const fakeDefaultMTU = 1420

func newFakeHost() *fakeHost {
	return &fakeHost{
		links: map[string]*fakeLink{},
		files: map[string]fakeFile{},
		// A node of this platform forwards already (k3s requires it).
		sysctl:     map[string]string{ipForward: "1"},
		handshakes: map[wgtypes.Key]time.Time{},
		nextIndex:  10,
		events:     make(chan Event),
	}
}

// Watch hands the agent the test's event channel. It is unbuffered, so a send
// from the test returns only once the agent has taken the event.
func (h *fakeHost) Watch(_ context.Context, _ string) (<-chan Event, error) {
	return h.events, nil
}

func (h *fakeHost) record(format string, args ...any) {
	h.calls = append(h.calls, fmt.Sprintf(format, args...))
}

func (h *fakeHost) link(name string) (*fakeLink, error) {
	l, ok := h.links[name]
	if !ok {
		return nil, fmt.Errorf("link %s: no such link", name)
	}
	return l, nil
}

func (h *fakeHost) Link(name string) (Link, bool, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	l, ok := h.links[name]
	if !ok {
		return Link{}, false, nil
	}
	return l.link, true, nil
}

func (h *fakeHost) AddWireGuardLink(name string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.record("AddWireGuardLink %s", name)
	if _, ok := h.links[name]; ok {
		return fmt.Errorf("link %s: file exists", name)
	}
	h.links[name] = &fakeLink{link: Link{Type: wireguardType, MTU: fakeDefaultMTU, Index: h.nextIndex}, dev: &fakeDevice{}}
	h.nextIndex++
	return nil
}

func (h *fakeHost) DeleteLink(name string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.record("DeleteLink %s", name)
	if _, err := h.link(name); err != nil {
		return err
	}
	delete(h.links, name)
	return nil
}

func (h *fakeHost) SetLinkMTU(name string, mtu int) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.record("SetLinkMTU %s %d", name, mtu)
	l, err := h.link(name)
	if err != nil {
		return err
	}
	l.link.MTU = mtu
	return nil
}

func (h *fakeHost) SetLinkUp(name string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.record("SetLinkUp %s", name)
	l, err := h.link(name)
	if err != nil {
		return err
	}
	l.link.Up = true
	return nil
}

func (h *fakeHost) Addresses(link string) ([]netip.Prefix, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	l, err := h.link(link)
	if err != nil {
		return nil, err
	}
	return slices.Clone(l.addrs), nil
}

func (h *fakeHost) AddAddress(link string, p netip.Prefix) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.record("AddAddress %s %s", link, p)
	l, err := h.link(link)
	if err != nil {
		return err
	}
	if slices.Contains(l.addrs, p) {
		return fmt.Errorf("address %s: file exists", p)
	}
	l.addrs = append(l.addrs, p)
	return nil
}

func (h *fakeHost) DeleteAddress(link string, p netip.Prefix) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.record("DeleteAddress %s %s", link, p)
	l, err := h.link(link)
	if err != nil {
		return err
	}
	i := slices.Index(l.addrs, p)
	if i < 0 {
		return fmt.Errorf("address %s: cannot assign requested address", p)
	}
	l.addrs = slices.Delete(l.addrs, i, i+1)
	return nil
}

func (h *fakeHost) Routes(link string) ([]Route, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	l, err := h.link(link)
	if err != nil {
		return nil, err
	}
	return slices.Clone(l.routes), nil
}

func (h *fakeHost) ReplaceRoute(link string, r Route) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.record("ReplaceRoute %s %s src %s mtu %d", link, r.Dst, r.Src, r.MTU)
	if h.sourceGone {
		return syscall.EINVAL
	}
	l, err := h.link(link)
	if err != nil {
		return err
	}
	for i := range l.routes {
		if l.routes[i].Dst == r.Dst {
			l.routes[i] = r
			return nil
		}
	}
	l.routes = append(l.routes, r)
	return nil
}

func (h *fakeHost) DeleteRoute(link string, r Route) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.record("DeleteRoute %s %s", link, r.Dst)
	l, err := h.link(link)
	if err != nil {
		return err
	}
	for i := range l.routes {
		if l.routes[i].Dst == r.Dst {
			l.routes = slices.Delete(l.routes, i, i+1)
			return nil
		}
	}
	return fmt.Errorf("route %s: no such process", r.Dst)
}

func (h *fakeHost) Device(name string) (Device, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	l, err := h.link(name)
	if err != nil {
		return Device{}, err
	}
	if l.dev == nil {
		return Device{}, fmt.Errorf("device %s: not a WireGuard device", name)
	}
	d := Device{ListenPort: l.dev.listenPort}
	if l.dev.hasKey {
		d.PublicKey = l.dev.priv.PublicKey()
	}
	for _, p := range l.dev.peers {
		p.AllowedIPs = slices.Clone(p.AllowedIPs)
		p.LastHandshake = h.handshakes[p.PublicKey]
		d.Peers = append(d.Peers, p)
	}
	return d, nil
}

// ConfigureDevice applies the configuration as the kernel does.
func (h *fakeHost) ConfigureDevice(name string, cfg wgtypes.Config) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	removes, sets := 0, 0
	for _, pc := range cfg.Peers {
		if pc.Remove {
			removes++
		} else {
			sets++
		}
	}
	port := "unchanged"
	if cfg.ListenPort != nil {
		port = fmt.Sprint(*cfg.ListenPort)
	}
	h.record("ConfigureDevice %s privateKey=%t listenPort=%s replacePeers=%t remove=%d set=%d",
		name, cfg.PrivateKey != nil, port, cfg.ReplacePeers, removes, sets)
	if h.failConfigure != nil {
		return h.failConfigure
	}
	l, err := h.link(name)
	if err != nil {
		return err
	}
	if l.dev == nil {
		return fmt.Errorf("device %s: not a WireGuard device", name)
	}
	d := l.dev
	if cfg.PrivateKey != nil {
		d.priv, d.hasKey = *cfg.PrivateKey, true
	}
	if cfg.ListenPort != nil {
		d.listenPort = *cfg.ListenPort
	}
	if cfg.ReplacePeers {
		d.peers = nil
	}
	for _, pc := range cfg.Peers {
		i := slices.IndexFunc(d.peers, func(p DevicePeer) bool { return p.PublicKey == pc.PublicKey })
		if pc.Remove {
			if i >= 0 {
				d.peers = slices.Delete(d.peers, i, i+1)
			}
			continue
		}
		if i < 0 {
			if pc.UpdateOnly {
				continue
			}
			d.peers = append(d.peers, DevicePeer{PublicKey: pc.PublicKey})
			i = len(d.peers) - 1
		}
		p := &d.peers[i]
		if pc.Endpoint != nil {
			ap := pc.Endpoint.AddrPort()
			p.Endpoint = netip.AddrPortFrom(ap.Addr().Unmap(), ap.Port())
		}
		if pc.PersistentKeepaliveInterval != nil {
			p.Keepalive = *pc.PersistentKeepaliveInterval
		}
		if pc.ReplaceAllowedIPs {
			p.AllowedIPs = nil
		}
		for _, n := range pc.AllowedIPs {
			pfx, ok := prefixOf(&n)
			if !ok {
				return fmt.Errorf("allowed IP %s is not IPv4", n.String())
			}
			p.AllowedIPs = append(p.AllowedIPs, pfx)
		}
	}
	return nil
}

func (h *fakeHost) ReadFile(path string) ([]byte, fs.FileMode, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	f, ok := h.files[path]
	if !ok {
		return nil, 0, &fs.PathError{Op: "open", Path: path, Err: fs.ErrNotExist}
	}
	return bytes.Clone(f.data), f.mode, nil
}

func (h *fakeHost) WriteFile(path string, data []byte, perm fs.FileMode) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.record("WriteFile %s %s", path, perm)
	h.files[path] = fakeFile{data: bytes.Clone(data), mode: perm}
	return nil
}

func (h *fakeHost) Chmod(path string, perm fs.FileMode) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.record("Chmod %s %s", path, perm)
	f, ok := h.files[path]
	if !ok {
		return &fs.PathError{Op: "chmod", Path: path, Err: fs.ErrNotExist}
	}
	f.mode = perm
	h.files[path] = f
	return nil
}

func (h *fakeHost) ReadSysctl(name string) (string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	v, ok := h.sysctl[name]
	if !ok {
		return "", errors.New("no such setting " + name)
	}
	return v + "\n", nil
}

// mutate changes the node's state under the lock, as drift from outside the
// agent would.
func (h *fakeHost) mutate(f func(h *fakeHost)) {
	h.mu.Lock()
	defer h.mu.Unlock()
	f(h)
}

func (h *fakeHost) takeCalls() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	c := h.calls
	h.calls = nil
	return c
}

func (h *fakeHost) allCalls() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.calls)
}

func (h *fakeHost) file(path string) (fakeFile, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	f, ok := h.files[path]
	return fakeFile{data: bytes.Clone(f.data), mode: f.mode}, ok
}

func (h *fakeHost) hasLink(name string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	_, ok := h.links[name]
	return ok
}

// snapshot is the whole node state as sorted text. A device is written with
// its public key and a file with the digest of its content, so the snapshot
// never holds key material.
func (h *fakeHost) snapshot() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	var lines []string
	for name, l := range h.links {
		lines = append(lines, fmt.Sprintf("link %s type=%s mtu=%d up=%t", name, l.link.Type, l.link.MTU, l.link.Up))
		for _, a := range l.addrs {
			lines = append(lines, fmt.Sprintf("address %s %s", name, a))
		}
		for _, r := range l.routes {
			lines = append(lines, fmt.Sprintf("route %s %s src=%s mtu=%d", name, r.Dst, r.Src, r.MTU))
		}
		if l.dev == nil {
			continue
		}
		pub := "none"
		if l.dev.hasKey {
			pub = l.dev.priv.PublicKey().String()
		}
		lines = append(lines, fmt.Sprintf("device %s publicKey=%s listenPort=%d", name, pub, l.dev.listenPort))
		for _, p := range l.dev.peers {
			allowed := make([]string, 0, len(p.AllowedIPs))
			for _, a := range p.AllowedIPs {
				allowed = append(allowed, a.String())
			}
			sort.Strings(allowed)
			lines = append(lines, fmt.Sprintf("peer %s %s endpoint=%s keepalive=%s allowed=%s",
				name, p.PublicKey, p.Endpoint, p.Keepalive, strings.Join(allowed, ",")))
		}
	}
	for path, f := range h.files {
		sum := sha256.Sum256(f.data)
		lines = append(lines, fmt.Sprintf("file %s mode=%s sha256=%s", path, f.mode, hex.EncodeToString(sum[:])))
	}
	for k, v := range h.sysctl {
		lines = append(lines, fmt.Sprintf("sysctl %s=%s", k, v))
	}
	sort.Strings(lines)
	return strings.Join(lines, "\n")
}

// syncBuffer is a log sink the agent's goroutine and the test share.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
