package front

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
)

// echo is a gRPC service in shape: it answers each line while the request
// stays open. On .../quiet it falls silent for as long as the query names.
func echo(w http.ResponseWriter, r *http.Request) {
	rc := http.NewResponseController(w)
	_ = rc.EnableFullDuplex()
	w.WriteHeader(http.StatusOK)
	_ = rc.Flush()
	if quiet, err := time.ParseDuration(r.URL.Query().Get("quiet")); err == nil {
		time.Sleep(quiet)
		_, _ = fmt.Fprintln(w, "after the silence")
		return
	}
	lines := bufio.NewScanner(r.Body)
	for lines.Scan() {
		_, _ = fmt.Fprintln(w, "echo "+lines.Text())
		_ = rc.Flush()
	}
}

// open starts a two-way HTTP/2 request that has sent one line and stays open.
// It gives the code and the first line of the answer; a front that holds the
// request back until its end never answers, and the error is the time limit.
// Envoy refuses a gRPC request with 200 and the gRPC status 7, permission
// denied: that reads as 403 here.
func (f *front) open(t *testing.T, host, path string, header http.Header) (int, string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	tr := &http.Transport{ForceAttemptHTTP2: true, DisableCompression: true,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "tcp", fmt.Sprintf("127.0.0.1:%d", f.https))
		},
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true, NextProtos: []string{"h2"}}} //nolint:gosec // G402: a certificate of this test
	defer tr.CloseIdleConnections()
	body, client := io.Pipe()
	defer func() { _ = client.Close() }()
	// The HTTP/2 client waits for an open request body past the context's end.
	defer context.AfterFunc(ctx, func() { _ = client.CloseWithError(context.Cause(ctx)) })()
	go func() { _, _ = io.WriteString(client, attackBody+"\n") }()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://"+host+path, body)
	if err != nil {
		t.Fatal(err)
	}
	req.Header = header
	res, err := tr.RoundTrip(req)
	if err != nil {
		return 0, "", err
	}
	defer func() { _ = res.Body.Close() }()
	if res.Header.Get("Grpc-Status") == "7" {
		return http.StatusForbidden, "", nil
	}
	line, err := bufio.NewReader(res.Body).ReadString('\n')
	if errors.Is(err, io.EOF) {
		err = nil
	}
	return res.StatusCode, strings.TrimSpace(line), err
}

func grpc(contentType ...string) http.Header {
	return http.Header{"Content-Type": contentType, "Te": {"trailers"}, "User-Agent": {"grpc-go/1.80.0"}, "Accept": {"*/*"}}
}

// TestAGRPCStreamIsNeverHeldBack: a gRPC stream has no end the filter could
// wait for. It passes in mode detect, on a host whose bodies pass and, in mode
// block, on a path whose exclusion names rule 920420. On any other host in
// mode block it is refused at once, not left waiting.
func TestAGRPCStreamIsNeverHeldBack(t *testing.T) {
	f := start(t, firewall(), nil, nil)
	for host, want := range map[string]int{
		"any.": http.StatusOK, "upload-detect.": http.StatusOK, "upload-block.": http.StatusOK, "mesh.": http.StatusOK,
		"block.": http.StatusForbidden, "inspect-block.": http.StatusForbidden,
	} {
		for _, contentType := range []string{"application/grpc", "Application/gRPC+proto"} {
			code, line, err := f.open(t, host+fqdn, service+"Exchange", grpc(contentType))
			if err != nil || code != want || (want == http.StatusOK && line != "echo "+attackBody) {
				t.Errorf("%s %s: %d %q %v, want %d", host, contentType, code, line, err, want)
			}
		}
	}
}

// TestTheContentTypeOfGRPCOpensNoWay: in mode block a body that is not read
// is not let through because the client calls it gRPC, and the exclusion of
// one path holds for that path only and leaves the other rules on it.
func TestTheContentTypeOfGRPCOpensNoWay(t *testing.T) {
	f := start(t, firewall(), nil, nil)
	form := "application/x-www-form-urlencoded"
	for _, header := range []http.Header{grpc("application/grpc", form), grpc(form, "application/grpc"), grpc("application/grpc;" + form), grpc("application/grpc-web-text")} {
		// A body that is read is held back: no answer until the limit is a refusal too.
		code, line, err := f.open(t, "block."+fqdn, service+"Exchange", header)
		if code != http.StatusForbidden && !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("content types %v: %d %q %v, want 403", header["Content-Type"], code, line, err)
		}
		for _, h2 := range []bool{false, true} {
			f.want(t, http.StatusForbidden, request{method: "POST", host: "block." + fqdn, path: "/f", body: attackBody, h2: h2,
				header: map[string]string{"Content-Type": strings.Join(header["Content-Type"], ",")}})
		}
	}
	for _, path := range []string{"/other", service + "Exchange?q=%3Cscript%3Ealert(1)%3C/script%3E"} {
		if code, line, err := f.open(t, "mesh."+fqdn, path, grpc("application/grpc")); err != nil || code != http.StatusForbidden {
			t.Errorf("mesh %s: %d %q %v, want 403", path, code, line, err)
		}
	}
	f.want(t, http.StatusForbidden, request{method: "POST", host: "mesh." + fqdn, path: "/f", body: attackBody, header: map[string]string{"Content-Type": form}})
}

// TestAnUnreadGRPCBodyIsLogged: where a body passes unread because it claims
// gRPC, the log says so, in mode detect and on the path of an exclusion. The
// same body under another content type is judged on that path.
func TestAnUnreadGRPCBodyIsLogged(t *testing.T) {
	for _, host := range []string{"any.", "mesh."} {
		f := start(t, firewall(), nil, nil)
		if host == "mesh." {
			f.want(t, http.StatusForbidden, request{method: "POST", host: host + fqdn, path: service + "Exchange", body: attackBody,
				header: map[string]string{"Content-Type": "application/x-www-form-urlencoded"}})
		} else {
			f.want(t, http.StatusOK, request{method: "GET", host: host + fqdn, path: "/f"})
		}
		if slices.Contains(f.rules(), "10033") {
			t.Errorf("%s: a line of rule 10033 without a gRPC request: %v", host, f.rules())
		}
		if code, line, err := f.open(t, host+fqdn, service+"Exchange", grpc("application/grpc")); err != nil || code != http.StatusOK || line != "echo "+attackBody {
			t.Errorf("%s: %d %q %v, want 200", host, code, line, err)
		}
		if !slices.Contains(f.rules(), "10033") {
			t.Errorf("%s: an unread gRPC body left no line of rule 10033 in the log: %v", host, f.rules())
		}
	}
}

// TestASilentStreamLivesAsLongAsAtTheGateway: the idle time of both listeners
// is the Gateway's, read from the values of bp-cilium, and it is the setting
// that ends a silent stream: at 2 seconds one of 4 is cut and one of 1 lives.
func TestASilentStreamLivesAsLongAsAtTheGateway(t *testing.T) {
	idle := text(readJSON(t, input("gateway.json"))["streamIdleTimeoutDurationSeconds"]) + "s"
	const field = "filterChains[0].filters[0].typedConfig.streamIdleTimeout"
	for name, l := range compose(t, firewall()) {
		if got, _ := get(l, field); got != idle {
			t.Errorf("%s ends a silent stream after %v, the Gateway after %s", name, got, idle)
		}
	}
	f := startWith(t, firewall(), nil, func(l object) { set(t, l, field, "2s") })
	for quiet, lives := range map[string]bool{"1s": true, "4s": false} {
		for _, h2 := range []bool{false, true} {
			a, err := f.send(t, request{method: "GET", host: "any." + fqdn, path: service + "Watch?quiet=" + quiet, h2: h2})
			if got := err == nil && strings.Contains(a.body, "after the silence"); got != lives {
				t.Errorf("silent for %s, h2=%v: whole answer %v, want %v (%q, %v)", quiet, h2, got, lives, a.body, err)
			}
		}
	}
}
