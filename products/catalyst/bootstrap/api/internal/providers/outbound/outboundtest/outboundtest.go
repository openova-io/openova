// Package outboundtest lets a test put a stand-in of a given machine on the
// loopback address.
package outboundtest

import (
	"net"
	"net/netip"
	"sync/atomic"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers/outbound/internal/seam"
)

// StandIns makes own the networks of this installation until t ends and lets
// the packs reach a stand-in on a loopback address outside them. A test that
// calls it must not run in parallel with others of its package.
func StandIns(t testing.TB, own ...string) {
	t.Helper()
	n := &seam.Networks{}
	for _, o := range own {
		n.Own = append(n.Own, netip.MustParsePrefix(o))
	}
	before := seam.StandIns.Swap(n)
	t.Cleanup(func() { seam.StandIns.Store(before) })
}

// Listener is a machine that nobody may reach: it counts who does.
type Listener struct {
	Addr string
	came atomic.Int32
	l    net.Listener
}

// Listen opens a Listener on 127.0.0.1.
func Listen(t testing.TB) *Listener {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &Listener{Addr: l.Addr().String(), l: l}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			s.came.Add(1)
			_ = c.Close()
		}
	}()
	return s
}

// Untouched fails t when somebody connected. It connects once itself, so a
// connection that was still waiting is counted before it answers.
func (s *Listener) Untouched(t testing.TB) {
	t.Helper()
	c, err := net.Dial("tcp", s.Addr)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = c.Read(make([]byte, 1)) // returns when the listener closed it
	_ = c.Close()
	if n := s.came.Swap(0) - 1; n != 0 {
		t.Errorf("%d connections reached %s, want none", n, s.Addr)
	}
}
