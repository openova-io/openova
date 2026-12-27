package nodehosts

import (
	"context"
	"encoding/pem"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	host      = "registry.example.test"
	clusterIP = "10.43.0.9"
	first     = "192.0.2.10"
	second    = "192.0.2.11"
)

func line(ip string) string { return ip + " " + host + " " + marker + "\n" }

func hostsFile(t *testing.T, body string) string {
	t.Helper()
	f := filepath.Join(t.TempDir(), "hosts")
	if err := os.WriteFile(f, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return f
}

func read(t *testing.T, file string) string {
	t.Helper()
	b, err := os.ReadFile(file) //nolint:gosec // G304: a file of this test's temporary folder
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestPin(t *testing.T) {
	const own = "127.0.0.1 localhost\n\n# a note on " + host + "\n10.0.0.2 api.example.test registry.example.test.other\n"
	for name, c := range map[string]struct {
		old, want string
		changed   bool
	}{
		"the line is added, the others stay":        {own, own + line(first), true},
		"the same line writes nothing":              {own + line(first), own + line(first), false},
		"an address that moved is replaced":         {own + line(second), own + line(first), true},
		"an address resolved at boot is replaced":   {"198.51.100.7 " + host + "\n" + own, own + line(first), true},
		"an alias on another line is replaced too":  {"198.51.100.7 other " + host + " # x\n" + own, own + line(first), true},
		"an empty file gets the line":               {"", line(first), true},
		"a file without a last newline stays whole": {strings.TrimSuffix(own, "\n"), own + line(first), true},
		"a line added after it is no difference":    {line(first) + own, line(first) + own, false},
		"the line twice becomes one":                {line(first) + own + line(first), own + line(first), true},
		"a shorter text leaves no old end":          {own + "198.51.100.7 " + strings.Repeat("x", 300) + " " + host + "\n", own + line(first), true},
	} {
		t.Run(name, func(t *testing.T) {
			f := hostsFile(t, c.old)
			before := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
			if err := os.Chtimes(f, before, before); err != nil {
				t.Fatal(err)
			}
			changed, err := pin(f, host, first)
			if err != nil || changed != c.changed || read(t, f) != c.want {
				t.Fatalf("changed=%v err=%v file:\n%s\nwant changed=%v:\n%s", changed, err, read(t, f), c.changed, c.want)
			}
			info, err := os.Stat(f)
			if err != nil {
				t.Fatal(err)
			}
			if written := !info.ModTime().Equal(before); written != c.changed {
				t.Fatalf("the file was written: %v, want %v", written, c.changed)
			}
		})
	}
	if _, err := pin(filepath.Join(t.TempDir(), "absent"), host, first); err == nil {
		t.Fatal("a missing hosts file is no error")
	}
}

func event(kind string, ips ...string) string {
	var ingress []string
	for _, ip := range ips {
		ingress = append(ingress, `{"ip":"`+ip+`"}`)
	}
	return `{"type":"` + kind + `","object":{"spec":{"clusterIP":"` + clusterIP + `"},"status":{"loadBalancer":{"ingress":[` + strings.Join(ingress, ",") + `]}}}}` + "\n"
}

// TestMain_FollowsTheService runs the subcommand against a stand-in API
// server: each request is one watch and gets the next answer; after the last
// one the test ends the program.
func TestMain_FollowsTheService(t *testing.T) {
	const own = "127.0.0.1 localhost\n"
	for name, c := range map[string]struct {
		old     string
		answers []string // "403" is a refusal, anything else a stream of events
		between func(file string)
		want    string
	}{
		"the first load balancer address":            {old: own, answers: []string{event("ADDED", first, second)}, want: own + line(first)},
		"no address yet: never the ClusterIP":        {old: own, answers: []string{event("ADDED")}, want: own},
		"an address that arrives during the watch":   {old: own, answers: []string{event("ADDED") + event("MODIFIED", first)}, want: own + line(first)},
		"a refused read leaves the line, then heals": {old: own + line(second), answers: []string{"403", event("ADDED", first)}, want: own + line(first)},
		"a deleted Service leaves the line":          {old: own + line(first), answers: []string{event("DELETED", second)}, want: own + line(first)},
		"an address that is none is never written":   {old: own, answers: []string{event("ADDED", "evil host")}, want: own},
		"a line taken out comes back at the next watch": {
			old: own, answers: []string{event("ADDED", first), event("ADDED", first)},
			between: func(f string) { _ = os.WriteFile(f, []byte(own), 0o600) }, want: own + line(first),
		},
	} {
		t.Run(name, func(t *testing.T) {
			file := hostsFile(t, c.old)
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			requests := 0
			serve(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/api/v1/namespaces/kube-system/services" || r.URL.Query().Get("fieldSelector") != "metadata.name=gateway" ||
					r.URL.Query().Get("watch") != "1" || r.Header.Get("Authorization") != "Bearer stand-in" {
					t.Errorf("unexpected request %s", r.URL)
				}
				n := requests
				requests++
				if n >= len(c.answers) {
					cancel()
					return
				}
				if n == 1 && c.between != nil {
					c.between(file)
				}
				if c.answers[n] == "403" {
					w.WriteHeader(http.StatusForbidden)
					return
				}
				_, _ = io.WriteString(w, c.answers[n])
			})
			if _, err := Main(ctx, []string{"--host", host, "--service", "kube-system/gateway", "--hosts-file", file, "--health-address", "127.0.0.1:0"}, io.Discard); err != nil {
				t.Fatal(err)
			}
			if requests <= len(c.answers) || read(t, file) != c.want {
				t.Fatalf("after %d requests:\n%s\nwant:\n%s", requests, read(t, file), c.want)
			}
		})
	}
}

func TestMain_Usage(t *testing.T) {
	for _, args := range [][]string{
		nil,
		{"--host", host},
		{"--host", "two words", "--service", "a/b"},
		{"--host", host, "--service", "gateway"},
		{"--host", host, "--service", "a/b", "more"},
		{"--host", host, "--service", "a/b", "--health-address", "no address"},
	} {
		if _, err := Main(context.Background(), args, io.Discard); err == nil {
			t.Errorf("%q is accepted", args)
		}
	}
}

// serve starts the stand-in API server and points the program at it.
func serve(t *testing.T, h http.HandlerFunc) {
	t.Helper()
	srv := httptest.NewTLSServer(h)
	t.Cleanup(srv.Close)
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	ip, port, _ := net.SplitHostPort(u.Host)
	t.Setenv("KUBERNETES_SERVICE_HOST", ip)
	t.Setenv("KUBERNETES_SERVICE_PORT", port)
	dir := t.TempDir()
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	for name, body := range map[string][]byte{"token": []byte("stand-in\n"), "ca.crt": ca} {
		if err := os.WriteFile(filepath.Join(dir, name), body, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	oldAccount, oldRetry := serviceAccount, retryAfter
	serviceAccount, retryAfter = dir, time.Millisecond
	t.Cleanup(func() { serviceAccount, retryAfter = oldAccount, oldRetry })
}
