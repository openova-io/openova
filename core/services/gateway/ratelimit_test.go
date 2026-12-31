package main

import (
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestParseTrustedProxies(t *testing.T) {
	cases := []struct {
		name    string
		input   string
		wantLen int
	}{
		{"empty", "", 0},
		{"whitespace", "   ", 0},
		{"single cidr", "10.42.0.0/16", 1},
		{"multiple cidrs", "10.42.0.0/16, 192.168.0.0/24", 2},
		{"bare ipv4 is normalised to /32", "10.1.2.3", 1},
		{"bare ipv6 is normalised to /128", "fd00::1", 1},
		{"invalid entries are skipped", "not-a-cidr, 10.42.0.0/16, 999.999.999.999/16", 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := parseTrustedProxies(tc.input)
			if len(got) != tc.wantLen {
				t.Fatalf("parseTrustedProxies(%q) returned %d nets, want %d", tc.input, len(got), tc.wantLen)
			}
		})
	}
}

func TestClientIP(t *testing.T) {
	regions := parseTrustedProxies("10.42.0.0/15")
	forwarded := func(v ...string) http.Header { return http.Header{"X-Forwarded-For": v} }
	const proxy = "10.42.0.174:54321"
	for _, c := range []struct {
		name, peer string
		trusted    []*net.IPNet
		header     http.Header
		want       string
	}{
		{"what the platform's proxy sends", proxy, regions, forwarded("203.0.113.99"), "203.0.113.99"},
		{"the same from the second region", "10.43.0.9:54321", regions, forwarded("203.0.113.99"), "203.0.113.99"},
		{"over IPv6", proxy, regions, forwarded("2001:db8::7"), "2001:db8::7"},
		{"the caller's own entries before the proxy's", proxy, regions, forwarded("192.0.2.1, 10.42.0.5, 203.0.113.99"), "203.0.113.99"},
		{"the caller's own entries on a line of their own", proxy, regions, forwarded("192.0.2.1", "203.0.113.99"), "203.0.113.99"},
		{"a Pod that came through the public name", proxy, regions, forwarded("192.0.2.1, 10.43.7.7"), "10.43.7.7"},
		{"X-Real-IP beside the proxy's word", proxy, regions, http.Header{"X-Real-Ip": {"192.0.2.1"}, "X-Forwarded-For": {"203.0.113.99"}}, "203.0.113.99"},
		{"X-Real-IP alone", proxy, regions, http.Header{"X-Real-Ip": {"192.0.2.1"}}, "10.42.0.174"},
		{"no address in the last place", proxy, regions, forwarded("192.0.2.1, not-an-ip"), "10.42.0.174"},
		{"an empty last place", proxy, regions, forwarded("192.0.2.1, "), "10.42.0.174"},
		{"a peer that is no proxy of ours", "203.0.113.5:54321", regions, http.Header{"X-Real-Ip": {"192.0.2.1"}, "X-Forwarded-For": {"192.0.2.2"}}, "203.0.113.5"},
		{"no trusted range", proxy, nil, forwarded("203.0.113.99"), "10.42.0.174"},
	} {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.RemoteAddr, r.Header = c.peer, c.header
		if got := clientIP(r, c.trusted); got != c.want {
			t.Errorf("%s: counted under %q, want %q", c.name, got, c.want)
		}
	}
}

func TestIsTrustedProxy(t *testing.T) {
	trusted := parseTrustedProxies("10.42.0.0/16,192.168.1.0/24")

	cases := []struct {
		ip   string
		want bool
	}{
		{"10.42.0.174", true},
		{"10.42.255.1", true},
		{"192.168.1.50", true},
		{"192.168.2.1", false},
		{"203.0.113.5", false},
		{"", false},
	}
	for _, tc := range cases {
		t.Run(tc.ip, func(t *testing.T) {
			got := isTrustedProxy(parseIP(tc.ip), trusted)
			if got != tc.want {
				t.Fatalf("isTrustedProxy(%q): got %v, want %v", tc.ip, got, tc.want)
			}
		})
	}
}

// parseIP is a local helper that returns nil for the empty string so the
// table-driven test above stays compact.
func parseIP(s string) (result net.IP) {
	if s == "" {
		return nil
	}
	return net.ParseIP(s)
}
