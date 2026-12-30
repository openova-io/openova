package main

import (
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"

	"github.com/vishvananda/netlink"
	"golang.zx2c4.com/wireguard/wgctrl"
	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"
)

// netHost is the Host of a real node: netlink for links, addresses and
// routes, the WireGuard control interface for the device, the file system for
// files and /proc/sys for kernel settings.
type netHost struct{}

func (netHost) link(name string) (netlink.Link, bool, error) {
	l, err := netlink.LinkByName(name)
	if err != nil {
		var nf netlink.LinkNotFoundError
		if errors.As(err, &nf) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("look up link %s: %w", name, err)
	}
	return l, true, nil
}

func (h netHost) mustLink(name string) (netlink.Link, error) {
	l, ok, err := h.link(name)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("link %s: %w", name, fs.ErrNotExist)
	}
	return l, nil
}

func (h netHost) Link(name string) (Link, bool, error) {
	l, ok, err := h.link(name)
	if err != nil || !ok {
		return Link{}, ok, err
	}
	a := l.Attrs()
	return Link{Type: l.Type(), MTU: a.MTU, Up: a.Flags&net.FlagUp != 0, Index: a.Index}, true, nil
}

func (netHost) AddWireGuardLink(name string) error {
	return netlink.LinkAdd(&netlink.Wireguard{LinkAttrs: netlink.LinkAttrs{Name: name}})
}

func (h netHost) DeleteLink(name string) error {
	l, err := h.mustLink(name)
	if err != nil {
		return err
	}
	return netlink.LinkDel(l)
}

func (h netHost) SetLinkMTU(name string, mtu int) error {
	l, err := h.mustLink(name)
	if err != nil {
		return err
	}
	return netlink.LinkSetMTU(l, mtu)
}

func (h netHost) SetLinkUp(name string) error {
	l, err := h.mustLink(name)
	if err != nil {
		return err
	}
	return netlink.LinkSetUp(l)
}

func (h netHost) Addresses(name string) ([]netip.Prefix, error) {
	l, err := h.mustLink(name)
	if err != nil {
		return nil, err
	}
	addrs, err := netlink.AddrList(l, netlink.FAMILY_V4)
	if err != nil {
		return nil, err
	}
	var out []netip.Prefix
	for _, a := range addrs {
		if p, ok := prefixOf(a.IPNet); ok {
			out = append(out, p)
		}
	}
	return out, nil
}

func (h netHost) AddAddress(name string, p netip.Prefix) error {
	l, err := h.mustLink(name)
	if err != nil {
		return err
	}
	return netlink.AddrAdd(l, &netlink.Addr{IPNet: ipNetOf(p)})
}

func (h netHost) DeleteAddress(name string, p netip.Prefix) error {
	l, err := h.mustLink(name)
	if err != nil {
		return err
	}
	return netlink.AddrDel(l, &netlink.Addr{IPNet: ipNetOf(p)})
}

func (h netHost) Routes(name string) ([]Route, error) {
	l, err := h.mustLink(name)
	if err != nil {
		return nil, err
	}
	// RouteList returns the routes of the main table only.
	rs, err := netlink.RouteList(l, netlink.FAMILY_V4)
	if err != nil {
		return nil, err
	}
	var out []Route
	for _, r := range rs {
		dst := netip.PrefixFrom(netip.IPv4Unspecified(), 0)
		if r.Dst != nil {
			p, ok := prefixOf(r.Dst)
			if !ok {
				continue
			}
			dst = p
		}
		src, _ := netip.AddrFromSlice(r.Src.To4())
		out = append(out, Route{Dst: dst, Src: src, MTU: r.MTU})
	}
	return out, nil
}

func (h netHost) route(name string, r Route) (*netlink.Route, error) {
	l, err := h.mustLink(name)
	if err != nil {
		return nil, err
	}
	nr := &netlink.Route{
		LinkIndex: l.Attrs().Index,
		Dst:       ipNetOf(r.Dst),
		Scope:     netlink.SCOPE_LINK,
		MTU:       r.MTU,
	}
	if r.Src.IsValid() {
		nr.Src = net.IP(r.Src.AsSlice())
	}
	return nr, nil
}

func (h netHost) ReplaceRoute(name string, r Route) error {
	nr, err := h.route(name, r)
	if err != nil {
		return err
	}
	return netlink.RouteReplace(nr)
}

func (h netHost) DeleteRoute(name string, r Route) error {
	nr, err := h.route(name, r)
	if err != nil {
		return err
	}
	// Only the link and the destination select the route to delete; the
	// scope "nowhere" matches a route of any scope, as `ip route del` does.
	nr.Src, nr.MTU, nr.Scope = nil, 0, netlink.SCOPE_NOWHERE
	return netlink.RouteDel(nr)
}

// withClient opens the WireGuard control interface for one call. A client
// opened before the kernel module was loaded never sees a WireGuard device,
// so no client is kept between calls.
func withClient(fn func(*wgctrl.Client) error) error {
	c, err := wgctrl.New()
	if err != nil {
		return fmt.Errorf("open the WireGuard control interface: %w", err)
	}
	defer func() { _ = c.Close() }()
	return fn(c)
}

func (netHost) Device(name string) (Device, error) {
	var out Device
	err := withClient(func(c *wgctrl.Client) error {
		d, err := c.Device(name)
		if err != nil {
			return err
		}
		out = Device{PublicKey: d.PublicKey, ListenPort: d.ListenPort}
		for _, p := range d.Peers {
			dp := DevicePeer{
				PublicKey:     p.PublicKey,
				Keepalive:     p.PersistentKeepaliveInterval,
				LastHandshake: p.LastHandshakeTime,
			}
			if p.Endpoint != nil {
				ap := p.Endpoint.AddrPort()
				dp.Endpoint = netip.AddrPortFrom(ap.Addr().Unmap(), ap.Port())
			}
			for i := range p.AllowedIPs {
				if pfx, ok := prefixOf(&p.AllowedIPs[i]); ok {
					dp.AllowedIPs = append(dp.AllowedIPs, pfx)
				}
			}
			out.Peers = append(out.Peers, dp)
		}
		return nil
	})
	return out, err
}

func (netHost) ConfigureDevice(name string, cfg wgtypes.Config) error {
	return withClient(func(c *wgctrl.Client) error {
		return c.ConfigureDevice(name, cfg)
	})
}

func (netHost) ReadFile(path string) ([]byte, fs.FileMode, error) {
	path = filepath.Clean(path)
	fi, err := os.Stat(path)
	if err != nil {
		return nil, 0, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, 0, err
	}
	return data, fi.Mode().Perm(), nil
}

func (netHost) WriteFile(path string, data []byte, perm fs.FileMode) (err error) {
	path = filepath.Clean(path)
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = f.Close()
			_ = os.Remove(f.Name())
		}
	}()
	if err = f.Chmod(perm); err != nil {
		return err
	}
	if _, err = f.Write(data); err != nil {
		return err
	}
	if err = f.Sync(); err != nil {
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

func (netHost) Chmod(path string, perm fs.FileMode) error {
	return os.Chmod(filepath.Clean(path), perm)
}

func sysctlPath(name string) string {
	return filepath.Join("/proc/sys", filepath.Clean(strings.ReplaceAll(name, ".", "/")))
}

func (netHost) ReadSysctl(name string) (string, error) {
	data, err := os.ReadFile(filepath.Clean(sysctlPath(name)))
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(data)), nil
}

// prefixOf turns an IPv4 net.IPNet into a prefix; ok is false for any other.
func prefixOf(n *net.IPNet) (netip.Prefix, bool) {
	if n == nil {
		return netip.Prefix{}, false
	}
	ip4 := n.IP.To4()
	if ip4 == nil {
		return netip.Prefix{}, false
	}
	ones, bits := n.Mask.Size()
	if bits != net.IPv4len*8 {
		return netip.Prefix{}, false
	}
	a, _ := netip.AddrFromSlice(ip4)
	return netip.PrefixFrom(a, ones), true
}

func ipNetOf(p netip.Prefix) *net.IPNet {
	return &net.IPNet{
		IP:   net.IP(p.Addr().AsSlice()),
		Mask: net.CIDRMask(p.Bits(), p.Addr().BitLen()),
	}
}
