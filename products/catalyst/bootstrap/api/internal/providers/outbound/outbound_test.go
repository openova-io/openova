package outbound_test

import (
	"context"
	"encoding/binary"
	"errors"
	"net"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers/outbound"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers/outbound/outboundtest"
)

// TestCheck: which addresses are another machine's. Outside a cluster the only
// networks of the installation are the addresses of this process.
func TestCheck(t *testing.T) {
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	for address, allowed := range map[string]bool{
		"127.0.0.1": false, "127.9.9.9": false, "0.0.0.0": false, "0.1.2.3": false, "169.254.10.10": false,
		"224.0.0.1": false, "239.1.2.3": false, "255.255.255.255": false, "240.0.0.1": false,
		"::1": false, "::": false, "fe80::1": false, "fe80::1%eth0": false, "ff02::1": false, "fd00:ec2::254": false,
		"::ffff:127.0.0.1": false, "::ffff:169.254.10.10": false, "::ffff:0.0.0.0": false, "::ffff:224.0.0.1": false,
		"::127.0.0.1": false, "64:ff9b::7f00:1": false, "64:ff9b::a9fe:a0a": false, "64:ff9b:1::1": false, "2002:7f00:1::1": false,
		"203.0.113.7": true, "10.200.3.4": true, "192.168.7.7": true, "2001:db8::7": true, "fd12:3456::7": true,
		"::ffff:203.0.113.7": true, "64:ff9b::cb00:7107": true,
	} {
		err := outbound.Check(context.Background(), netip.MustParseAddr(address))
		if allowed && err != nil || !allowed && !errors.Is(err, outbound.ErrRefused) {
			t.Errorf("Check(%s) = %v, want allowed %t", address, err, allowed)
		}
	}
	if err := outbound.Check(context.Background(), netip.Addr{}); !errors.Is(err, outbound.ErrRefused) {
		t.Errorf("Check of no address = %v", err)
	}
	mine, err := net.InterfaceAddrs()
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range mine {
		ip, _ := netip.AddrFromSlice(a.(*net.IPNet).IP)
		if err := outbound.Check(context.Background(), ip); !errors.Is(err, outbound.ErrRefused) {
			t.Errorf("Check of an address of this process = %v", err)
		}
	}
}

func dial(d net.Dialer, address string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	c, err := outbound.Dialer(d).DialContext(ctx, "tcp", address)
	if err == nil {
		_ = c.Close()
	}
	return err
}

// TestDialer: the check sees the address that is dialled, whatever the name.
func TestDialer(t *testing.T) {
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	l := outboundtest.Listen(t)
	_, port, _ := net.SplitHostPort(l.Addr)
	for _, address := range []string{l.Addr, "localhost:" + port, "[::ffff:127.0.0.1]:" + port, "0.0.0.0:" + port} {
		if err := dial(net.Dialer{}, address); !errors.Is(err, outbound.ErrRefused) {
			t.Errorf("dial %s = %v", address, err)
		}
	}
	l.Untouched(t)

	t.Run("the networks of the installation", func(t *testing.T) {
		outboundtest.StandIns(t, "127.0.0.0/8")
		if err := dial(net.Dialer{}, l.Addr); !errors.Is(err, outbound.ErrRefused) {
			t.Errorf("dial = %v", err)
		}
		l.Untouched(t)
	})
	t.Run("a stand-in outside them", func(t *testing.T) {
		outboundtest.StandIns(t, "10.0.0.0/8")
		if err := dial(net.Dialer{}, l.Addr); err != nil {
			t.Errorf("dial = %v", err)
		}
	})
}

// TestANameThatChangesItsMind: the first answer for the name is another
// machine, the next one is this host. The answer that is dialled is judged.
func TestANameThatChangesItsMind(t *testing.T) {
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	var asked atomic.Int32
	r := nameServer(t, func() [4]byte {
		if asked.Add(1) == 1 {
			return [4]byte{203, 0, 113, 7}
		}
		return [4]byte{127, 0, 0, 1}
	})
	l := outboundtest.Listen(t)
	_, port, _ := net.SplitHostPort(l.Addr)

	first, err := r.LookupNetIP(context.Background(), "ip4", "machine.example.test.")
	if err != nil || len(first) != 1 {
		t.Fatalf("the first answer: %v, %v", first, err)
	}
	if err := outbound.Check(context.Background(), first[0]); err != nil {
		t.Fatalf("the first answer is refused: %v", err)
	}
	if err := dial(net.Dialer{Resolver: r}, "machine.example.test.:"+port); !errors.Is(err, outbound.ErrRefused) || !strings.Contains(err.Error(), "127.0.0.1") {
		t.Errorf("dial = %v", err)
	}
	l.Untouched(t)
}

// nameServer answers every question for an IPv4 address with the next answer,
// and says that there is no IPv6 address.
func nameServer(t *testing.T, next func() [4]byte) *net.Resolver {
	t.Helper()
	c, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	go func() {
		b := make([]byte, 1500)
		for {
			n, from, err := c.ReadFrom(b)
			if err != nil {
				return
			}
			end := 12 // the header; then the question: labels, a zero, type and class
			for end < n && b[end] != 0 {
				end += int(b[end]) + 1
			}
			end += 5
			if end > n {
				continue
			}
			out := append([]byte{}, b[:end]...)
			copy(out[2:12], []byte{0x81, 0x80, 0, 1, 0, 0, 0, 0, 0, 0})
			if binary.BigEndian.Uint16(b[end-4:]) == 1 {
				ip := next()
				out[7] = 1
				out = append(out, 0xc0, 12, 0, 1, 0, 1, 0, 0, 0, 0, 0, 4)
				out = append(out, ip[:]...)
			}
			_, _ = c.WriteTo(out, from)
		}
	}()
	return &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "udp", c.LocalAddr().String())
	}}
}
