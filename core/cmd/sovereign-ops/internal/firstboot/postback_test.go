package firstboot

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"syscall"
	"testing"
	"time"
)

const (
	parentKC = "server: https://127.0.0.1:6443\ntoken: P\n"
	peerKC   = "server: https://127.0.0.1:6443\ntoken: Q\n"
)

// newPostServer answers 200, or the status given for a path.
func newPostServer(t *testing.T, secure bool, status map[string]int) *logServer {
	t.Helper()
	s := &logServer{}
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		s.reqs = append(s.reqs, r)
		s.body = append(s.body, string(data))
		s.mu.Unlock()
		code, ok := status[r.URL.Path]
		if !ok {
			code = http.StatusOK
		}
		w.WriteHeader(code)
	})
	if secure {
		s.Server = httptest.NewTLSServer(h)
	} else {
		s.Server = httptest.NewServer(h)
	}
	t.Cleanup(s.Close)
	return s
}

func postValues(url string) Values {
	return Values{"deployment_id": "dep-1", "catalyst_api_url": url + "/", "kubeconfig_bearer_token": "SECRET-BEARER",
		"sovereign_region_role": "secondary", "kubeconfig_put_url": url + "/put", "kubeconfig_channel": "always",
		"kubeconfig_region_key": "r-b", "kubeconfig_retries": "2", "kubeconfig_retry_seconds": "1", "fail_mark_cmd": ""}
}

func postBoot(t *testing.T, v Values) (*boot, *bytes.Buffer, *int) {
	t.Helper()
	var log bytes.Buffer
	sleeps := 0
	b := &boot{root: t.TempDir(), v: v, r: &fakeRunner{fail: map[string]int{}}, log: &log,
		sleep:    func(context.Context, time.Duration) error { sleeps++; return nil },
		hostname: func() (string, error) { return "cp1", nil }, nodeIP: "10.0.0.5", nodeExternalIP: "203.0.113.9"}
	return b, &log, &sleeps
}

func noToken(t *testing.T, log *bytes.Buffer) {
	t.Helper()
	for _, s := range []string{"SECRET-BEARER", "token: P", "token: Q"} {
		if strings.Contains(log.String(), s) {
			t.Errorf("%q in the log:\n%s", s, log)
		}
	}
}

func TestPostBackPutAndChannel(t *testing.T) {
	srv := newPostServer(t, false, nil)
	v := postValues(srv.URL)
	v["kubeconfig_channel_node_ip"] = true
	b, log, _ := postBoot(t, v)
	b.postBack(context.Background(), []byte(parentKC), []byte(peerKC))
	if len(srv.reqs) != 2 {
		t.Fatalf("%d requests, want the PUT and the channel:\n%s", len(srv.reqs), log)
	}
	want := strings.ReplaceAll(parentKC, "127.0.0.1", "203.0.113.9")
	put, ch := srv.reqs[0], srv.reqs[1]
	if put.Method != http.MethodPut || put.URL.Path != "/put" || put.Header.Get("Content-Type") != "application/x-yaml" ||
		put.Header.Get("Authorization") != "Bearer SECRET-BEARER" || srv.body[0] != want {
		t.Errorf("PUT %s %s %v %q", put.Method, put.URL, put.Header, srv.body[0])
	}
	var body channelBody
	if err := json.Unmarshal([]byte(srv.body[1]), &body); err != nil {
		t.Fatal(err)
	}
	if ch.Method != http.MethodPost || ch.URL.Path != channelPath || ch.Header.Get("Content-Type") != "application/json" ||
		ch.Header.Get("Authorization") != "Bearer SECRET-BEARER" {
		t.Errorf("channel %s %s %v", ch.Method, ch.URL, ch.Header)
	}
	if body != (channelBody{DeploymentID: "dep-1", RegionKey: "r-b", KubeconfigYAML: want,
		PeerKubeconfig: strings.ReplaceAll(peerKC, "127.0.0.1", "203.0.113.9"), NodeInternalIP: "10.0.0.5"}) {
		t.Errorf("channel body %+v", body)
	}
	for _, l := range []string{"secondary kubeconfig PUT-back -> HTTP 200", "secondary kubeconfig PUT-back channel -> HTTP 200"} {
		if !strings.Contains(log.String(), l) {
			t.Errorf("log lacks %q:\n%s", l, log)
		}
	}
	noToken(t, log)
}

func TestPostBackPrimarySendsNoPeer(t *testing.T) {
	srv := newPostServer(t, false, nil)
	v := postValues(srv.URL)
	v["sovereign_region_role"], v["kubeconfig_put_url"], v["kubeconfig_server_ip"] = "primary", "", "198.51.100.1"
	b, log, _ := postBoot(t, v)
	b.postBack(context.Background(), []byte(parentKC), nil)
	if len(srv.reqs) != 1 || srv.reqs[0].URL.Path != channelPath {
		t.Fatalf("%d requests, want the channel only:\n%s", len(srv.reqs), log)
	}
	if !strings.Contains(srv.body[0], `"kubeconfigYaml":"server: https://198.51.100.1:6443\n`) ||
		strings.Contains(srv.body[0], "peerKubeconfig") || strings.Contains(srv.body[0], "nodeInternalIp") {
		t.Errorf("body %s", srv.body[0])
	}
}

func TestPostBackFallsBackWhenThePutGivesUp(t *testing.T) {
	srv := newPostServer(t, false, map[string]int{"/put": http.StatusInternalServerError})
	v := postValues(srv.URL)
	v["kubeconfig_channel"] = "fallback"
	b, log, sleeps := postBoot(t, v)
	b.postBack(context.Background(), []byte(parentKC), []byte(peerKC))
	if len(srv.reqs) != 4 || srv.reqs[3].URL.Path != channelPath {
		t.Fatalf("%d requests, want three PUT tries and one fallback:\n%s", len(srv.reqs), log)
	}
	if *sleeps != 2 {
		t.Errorf("%d waits, want 2", *sleeps)
	}
	for _, l := range []string{"secondary kubeconfig PUT-back -> HTTP 500",
		"SECONDARY-KUBECONFIG-CAPTURE-FAILED region=r-b after 2 retries; GET /api/v1/deployments/dep-1/kubeconfig stays 409",
		"SECONDARY-KUBECONFIG-FALLBACK per-region-channel regionKey=r-b -> HTTP 200"} {
		if !strings.Contains(log.String(), l) {
			t.Errorf("log lacks %q:\n%s", l, log)
		}
	}
	if !exists(b.root, catalystDir+"/kubeconfig-put-FAILED") {
		t.Error("no kubeconfig-put-FAILED mark")
	}
	noToken(t, log)

	ok := newPostServer(t, false, nil)
	v = postValues(ok.URL)
	v["kubeconfig_channel"] = "fallback"
	b, log, _ = postBoot(t, v)
	b.postBack(context.Background(), []byte(parentKC), []byte(peerKC))
	if len(ok.reqs) != 1 || exists(b.root, catalystDir+"/kubeconfig-put-FAILED") {
		t.Errorf("after a good PUT: %d requests, mark %v\n%s", len(ok.reqs), exists(b.root, catalystDir+"/kubeconfig-put-FAILED"), log)
	}
}

func TestPostBackOnlyFromTheRegionsPrimaryNode(t *testing.T) {
	for _, role := range []string{"secondary", "primary"} {
		srv := newPostServer(t, false, nil)
		v := postValues(srv.URL)
		v["sovereign_region_role"] = role
		v["kubeconfig_primary_host"] = map[string]string{"secondary": "cp1", "primary": "cp9"}[role]
		b, log, _ := postBoot(t, v)
		b.postBack(context.Background(), []byte(parentKC), []byte(peerKC))
		if len(srv.reqs) != 0 || !strings.Contains(log.String(), role+" kubeconfig PUT-back skipped: this node is cp1") {
			t.Errorf("%s: %d requests\n%s", role, len(srv.reqs), log)
		}
	}
}

// The kubeconfig never leaves over a connection whose certificate is not
// known, also when the values carry the option that once switched the check off.
func TestPostBackTLS(t *testing.T) {
	for _, old := range []bool{false, true} {
		srv := newPostServer(t, true, nil)
		v := postValues(srv.URL)
		v["kubeconfig_retries"], v["kubeconfig_channel"] = "0", ""
		if old {
			v["kubeconfig_insecure_tls"] = true
		}
		b, log, _ := postBoot(t, v)
		b.postBack(context.Background(), []byte(parentKC), nil)
		if !strings.Contains(log.String(), "PUT-back -> HTTP 000") || len(srv.reqs) != 0 {
			t.Errorf("old option %v: %d requests passed a wrong certificate:\n%s", old, len(srv.reqs), log)
		}
	}
}

// refusingURL is an address that refuses every connection for the whole test:
// a socket that is bound and never listens. The port of a server that was
// closed is free again, and a server of another test can take it and answer.
func refusingURL(t *testing.T) string {
	t.Helper()
	fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = syscall.Close(fd) })
	if err := syscall.Bind(fd, &syscall.SockaddrInet4{Addr: [4]byte{127, 0, 0, 1}}); err != nil {
		t.Fatal(err)
	}
	sa, err := syscall.Getsockname(fd)
	if err != nil {
		t.Fatal(err)
	}
	in4, ok := sa.(*syscall.SockaddrInet4)
	if !ok {
		t.Fatalf("the socket's address is a %T", sa)
	}
	return fmt.Sprintf("http://127.0.0.1:%d", in4.Port)
}

func TestUnreachablePostBackNeverFailsTheBoot(t *testing.T) {
	gone := refusingURL(t)
	b, _, log := newTestBoot(t, gone, func(v Values) { v["kubeconfig_put_url"] = gone + "/put" })
	v, err := LoadValues(b.values)
	if err != nil {
		t.Fatal(err)
	}
	b.v = v
	if err := b.kubeconfig(context.Background()); err != nil {
		t.Fatalf("kubeconfig step failed on an unreachable catalyst-api: %v", err)
	}
	if !strings.Contains(log.String(), "PUT-back -> HTTP 000") || !strings.Contains(log.String(), "PUT-back channel -> HTTP 000") {
		t.Errorf("log:\n%s", log)
	}
	noToken(t, log)
}
