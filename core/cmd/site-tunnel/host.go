package main

import (
	"context"
	"io/fs"
	"net/netip"
	"time"

	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"
)

// Host is every call the agent makes on the node: the network links, their
// addresses and routes, the WireGuard device, files and kernel settings. The
// real one (netHost) speaks netlink and the WireGuard control interface; the
// tests use an in-memory one, so they need neither root nor a network.
type Host interface {
	// Link returns the named link; ok is false when there is none.
	Link(name string) (l Link, ok bool, err error)
	AddWireGuardLink(name string) error
	DeleteLink(name string) error
	SetLinkMTU(name string, mtu int) error
	SetLinkUp(name string) error

	// Addresses returns the IPv4 addresses of the link.
	Addresses(link string) ([]netip.Prefix, error)
	AddAddress(link string, p netip.Prefix) error
	DeleteAddress(link string, p netip.Prefix) error

	// Routes returns the IPv4 routes of the main table that leave by the link.
	Routes(link string) ([]Route, error)
	// ReplaceRoute adds the route, or replaces the route to the same
	// destination.
	ReplaceRoute(link string, r Route) error
	DeleteRoute(link string, r Route) error

	// Device returns the WireGuard device of the link. It carries the
	// device's public key, never its private key.
	Device(name string) (Device, error)
	ConfigureDevice(name string, cfg wgtypes.Config) error

	// ReadFile returns the file's content and permission bits; a missing
	// file is an error that matches fs.ErrNotExist.
	ReadFile(path string) ([]byte, fs.FileMode, error)
	// WriteFile replaces the file at once with the given permission bits,
	// creating its folder when it is missing.
	WriteFile(path string, data []byte, perm fs.FileMode) error
	Chmod(path string, perm fs.FileMode) error

	// ReadSysctl reads a kernel setting by its dotted name, such as
	// net.ipv4.ip_forward. There is deliberately no call that writes one: the
	// agent runs with NET_ADMIN only and a read-only /proc/sys, and a node of
	// this platform forwards already, so the agent only reads the setting.
	ReadSysctl(name string) (string, error)

	// Watch reports the events the agent reconciles on: a change in the
	// folder of the configuration file, a change of any link, address or
	// route, and a change of net.ipv4.ip_forward. The channel is closed when
	// the context ends or a source of events is lost.
	Watch(ctx context.Context, configPath string) (<-chan Event, error)
}

// EventKind is what an Event is about.
type EventKind int

const (
	// EventConfig is a change of the configuration file or of the link the
	// mounted ConfigMap swaps (..data).
	EventConfig EventKind = iota + 1
	// EventLink is a link added, changed or removed.
	EventLink
	// EventAddress is an address added to or removed from a link.
	EventAddress
	// EventRoute is a route added, changed or removed.
	EventRoute
	// EventForwarding is a change of net.ipv4.ip_forward.
	EventForwarding
)

// Event is one notification from the node. Name is the link's name for a link
// event and the file's name for a configuration event; LinkIndex is the index
// of the link the link, address or route belongs to. Addr is the address of an
// address event, set for one that appears and for one that goes.
type Event struct {
	Kind      EventKind
	Name      string
	LinkIndex int
	Addr      netip.Addr
}

// Link is the part of a network link the agent keeps in state, and its index,
// which ties the node's address and route notifications to it.
type Link struct {
	Type  string
	MTU   int
	Up    bool
	Index int
}

// Route is a route that leaves by the tunnel link.
type Route struct {
	Dst netip.Prefix
	Src netip.Addr
	// MTU is the route's MTU; 0 means the route sets none.
	MTU int
}

// Device is the state of a WireGuard device, without its private key.
type Device struct {
	PublicKey  wgtypes.Key
	ListenPort int
	Peers      []DevicePeer
}

// DevicePeer is one peer of a WireGuard device.
type DevicePeer struct {
	PublicKey     wgtypes.Key
	Endpoint      netip.AddrPort
	AllowedIPs    []netip.Prefix
	Keepalive     time.Duration
	LastHandshake time.Time
}
