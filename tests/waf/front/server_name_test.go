package front

// A request whose TLS name belongs to another host (ADR-0050, point 12). The
// front picks the filter chain and the certificate by the TLS name, the rules and
// the Gateway's routes judge by the request's host. Where the two differ the
// front answers 421: a browser that used one connection for two hosts of one
// certificate opens a second one and sends the request again (RFC 9110, 15.5.20).

import (
	"bufio"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

// through sends a GET for host on a connection opened with the TLS name server.
func (f *front) through(t *testing.T, h2 bool, server, host, path string) int {
	t.Helper()
	alpn := "http/1.1"
	if h2 {
		alpn = "h2"
	}
	tr := &http.Transport{ForceAttemptHTTP2: h2, DisableCompression: true, DialTLSContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		d := &tls.Dialer{Config: &tls.Config{ServerName: server, InsecureSkipVerify: true, NextProtos: []string{alpn}}} //nolint:gosec // G402: the certificate is not what is tested
		return d.DialContext(ctx, "tcp", fmt.Sprintf("127.0.0.1:%d", f.https))
	}}
	defer tr.CloseIdleConnections()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "https://"+server+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Host = host
	req.Header.Set("User-Agent", "front-test/1.0")
	req.Header.Set("Accept", "*/*")
	res, err := (&http.Client{Transport: tr, Timeout: 20 * time.Second}).Do(req)
	if err != nil {
		t.Errorf("TLS name %s, Host %q, h2=%v: %v", server, host, h2, err)
		return 0
	}
	defer func() { _ = res.Body.Close() }()
	_, _ = io.Copy(io.Discard, res.Body)
	return res.StatusCode
}

// TestARequestForAnotherHostThanItsTLSNameIsRefused on the shared Gateway and
// on the console's: between two hosts of one certificate, of one filter chain
// and of two chains, whatever the mode of either host, and in both directions.
func TestARequestForAnotherHostThanItsTLSNameIsRefused(t *testing.T) {
	orgConsole, other := "console."+organization, "shop."+organization
	for name, c := range map[string]struct {
		waf   object
		pairs [][2]string
		own   []string
	}{
		"shared": {firewall(), [][2]string{
			{"any." + fqdn, "block." + fqdn}, {"block." + fqdn, "any." + fqdn}, {"shop." + poolOne, "any." + fqdn}, {"any." + fqdn, "shop." + poolTwo},
			{"any." + fqdn, "elsewhere.test"}, {"any." + fqdn, "any." + fqdn + ".elsewhere.test"}, {"any." + fqdn, "many." + fqdn}, {"many." + fqdn, "any." + fqdn},
		}, []string{"any." + fqdn, "block." + fqdn, "shop." + poolOne, fqdn}},
		"console": {consoleFirewall(t, ""), [][2]string{
			{console, api}, {marketplace, console}, {console, marketplace}, {orgConsole, console}, {console, orgConsole}, {orgConsole, other}, {organization, orgConsole},
		}, []string{console, api, marketplace, orgConsole, other, organization}},
	} {
		t.Run(name, func(t *testing.T) {
			f := start(t, c.waf, nil, nil)
			for _, h2 := range []bool{false, true} {
				for _, p := range c.pairs {
					server, asked := p[0], p[1]
					for _, host := range []string{asked, asked + ":443", strings.ToUpper(asked)} {
						if code := f.through(t, h2, server, host, "/"); code != http.StatusMisdirectedRequest {
							t.Errorf("TLS name %s, Host %q, h2=%v: %d, want 421", server, host, h2, code)
						}
					}
				}
				for _, own := range c.own {
					for _, host := range []string{own, own + ":443", own + ":8443", own + ":", strings.ToUpper(own)} {
						if code := f.through(t, h2, own, host, "/"); code != http.StatusOK {
							t.Errorf("TLS name %s, Host %q, h2=%v: %d, want 200", own, host, h2, code)
						}
					}
					if code := f.through(t, h2, strings.ToUpper(own), own, "/"); code != http.StatusOK {
						t.Errorf("TLS name %s in capitals, h2=%v: %d, want 200", own, h2, code)
					}
				}
			}
			// What the rules refuse keeps its own answer.
			block := map[string]string{"shared": "block." + fqdn, "console": marketplace}[name]
			if code := f.through(t, true, block, block, attack); code != http.StatusForbidden {
				t.Errorf("an attack on %s: %d, want 403", block, code)
			}
		})
	}
}

// TestOneConnectionForTwoHosts: the refusal ends the request and not the
// connection, so the requests for the connection's own host go on.
func TestOneConnectionForTwoHosts(t *testing.T) {
	f := start(t, consoleFirewall(t, ""), nil, nil)
	conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 5 * time.Second}, "tcp", fmt.Sprintf("127.0.0.1:%d", f.https),
		&tls.Config{ServerName: console, InsecureSkipVerify: true, NextProtos: []string{"http/1.1"}}) //nolint:gosec // G402: the certificate is not what is tested
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(20 * time.Second))
	r := bufio.NewReader(conn)
	for _, step := range []struct {
		host string
		code int
	}{{console, http.StatusOK}, {api, http.StatusMisdirectedRequest}, {console, http.StatusOK}} {
		if _, err := fmt.Fprintf(conn, "GET / HTTP/1.1\r\nHost: %s\r\nUser-Agent: front-test/1.0\r\nAccept: */*\r\n\r\n", step.host); err != nil {
			t.Fatal(err)
		}
		res, err := http.ReadResponse(r, nil)
		if err != nil {
			t.Fatalf("Host %s: %v", step.host, err)
		}
		_, _ = io.Copy(io.Discard, res.Body)
		_ = res.Body.Close()
		if res.StatusCode != step.code {
			t.Errorf("Host %s on a connection for %s: %d, want %d", step.host, console, res.StatusCode, step.code)
		}
	}
}
