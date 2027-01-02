// Package outbound opens the connections of a provider pack whose address the
// caller names: the machine its owner gives (pack given-server) and the machine
// driver behind a TCP address (pack local). One check, Check, says which
// addresses such a pack may name: an address of another machine, outside this
// installation. Dialer applies it to the address that is dialled, after the
// name is resolved and for every attempt, so what was checked is what the
// connection goes to; a name is never resolved a second time in between.
//
// This installation's own networks come from its own cluster and from this
// process's interfaces, never from a request. A private address outside them
// is a usual address of a given machine and stays allowed.
package outbound

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"syscall"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers/outbound/internal/seam"
)

// ErrRefused is an address that no pack may name.
var ErrRefused = errors.New("not the address of another machine")

// ErrUnknown: the networks of this installation could not be read.
var ErrUnknown = errors.New("the networks of this installation are not known, so no address is dialled")

// never are the ranges beside those that netip tells apart: "this network",
// the reserved rest of IPv4, the local form of the translation prefix, and a
// cloud's instance service under a unique local address.
var never = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("fd00:ec2::/32"),
}

// carriers are the IPv6 ranges whose addresses carry an IPv4 address, with the
// place of its first byte.
var carriers = map[netip.Prefix]int{
	netip.MustParsePrefix("::/96"):        12, // IPv4-compatible
	netip.MustParsePrefix("64:ff9b::/96"): 12, // NAT64
	netip.MustParsePrefix("2002::/16"):    2,  // 6to4
}

// Check says whether a pack may connect to a. The error wraps ErrRefused for
// an address of this installation or of no other machine; any other error
// means that the networks of this installation could not be read, and then
// nothing is allowed.
func Check(ctx context.Context, a netip.Addr) error {
	a = a.Unmap().WithZone("")
	stand := seam.StandIns.Load()
	if stand == nil || !a.IsLoopback() {
		if !a.IsValid() || !a.IsGlobalUnicast() || in(a, never) {
			return refused(a)
		}
		for carrier, at := range carriers {
			if carrier.Contains(a) {
				b := a.As16()
				return Check(ctx, netip.AddrFrom4([4]byte(b[at:at+4])))
			}
		}
	}
	networks, err := ownNetworks(ctx, stand)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrUnknown, err)
	}
	if in(a, networks) {
		return refused(a)
	}
	return nil
}

func ownNetworks(ctx context.Context, stand *seam.Networks) ([]netip.Prefix, error) {
	if stand != nil {
		return stand.Own, nil
	}
	return own.networks(ctx)
}

func refused(a netip.Addr) error { return fmt.Errorf("%s: %w", a, ErrRefused) }

func in(a netip.Addr, networks []netip.Prefix) bool {
	for _, n := range networks {
		if n.Contains(a) {
			return true
		}
	}
	return false
}

// Dialer is d with Check in front of every connection it opens.
func Dialer(d net.Dialer) *net.Dialer {
	d.Control = nil
	d.ControlContext = func(ctx context.Context, _, address string, _ syscall.RawConn) error {
		to, err := netip.ParseAddrPort(address)
		if err != nil {
			return fmt.Errorf("%q: %w", address, ErrRefused)
		}
		return Check(ctx, to.Addr())
	}
	return &d
}
