// Package seam holds the one switch of package outbound for tests. Only a
// package below outbound can import it, and outboundtest is the only one that
// sets it: no code of the running service can.
package seam

import (
	"net/netip"
	"sync/atomic"
)

// Networks replaces the networks of this installation. While it is set, a
// loopback address counts as another machine unless Own holds it, because a
// stand-in of a test listens there.
type Networks struct {
	Own []netip.Prefix
}

// StandIns is nil in the running service.
var StandIns atomic.Pointer[Networks]
