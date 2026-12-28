package firstboot

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
)

// nodeOf is the name under which the parent keeps the log of one node.
func nodeOf(t *testing.T, region, host string) string {
	t.Helper()
	tg, ok := newLogTarget(Values{"catalyst_api_url": "https://parent.example", "deployment_id": "dep-1",
		"kubeconfig_bearer_token": "tok", "region": region}, host)
	if !ok {
		t.Fatal("no target")
	}
	u, err := url.Parse(tg.url)
	if err != nil {
		t.Fatal(err)
	}
	return u.Query().Get("node")
}

// The parent keeps one log per node name, so two regions never share one.
func TestLogNameSaysTheRegion(t *testing.T) {
	for _, c := range []struct{ region, host, want string }{
		// Two private networks can hold the same address, and so the same name.
		{"region-a", "ip-10-0-1-10", "region-a-ip-10-0-1-10"},
		{"region-b", "ip-10-0-1-10", "region-b-ip-10-0-1-10"},
		// A name that says its region stays: the shell uploaders send it as it is.
		{"region-a", "example-Region-A-cp1", "example-Region-A-cp1"},
		{"region-a", "", "region-a"},
		{"", "cp-1", "cp-1"},
	} {
		if got := nodeOf(t, c.region, c.host); got != c.want {
			t.Errorf("region %q host %q: node %q, want %q", c.region, c.host, got, c.want)
		}
	}
}

// A stand-in for the parent whose certificate nobody signed gets nothing: not
// from the last send of the run, not from the uploader in the background, and
// also not when the values carry the option that once switched the check off.
func TestAWrongCertificateRefusesBothLogSenders(t *testing.T) {
	senders := map[string]func(*testing.T, *boot){
		"last send": func(t *testing.T, b *boot) {
			if _, err := runBoot(context.Background(), b, "v1"); err != nil {
				t.Fatal(err)
			}
		},
		"background": func(t *testing.T, b *boot) {
			if _, err := Main(context.Background(), []string{"log-push", "--root=" + b.root, "--values=" + b.values, "--every=1ms", "--times=3"}, io.Discard); err != nil {
				t.Fatal(err)
			}
		},
	}
	for name, send := range senders {
		t.Run(name, func(t *testing.T) {
			var got atomic.Int32
			srv := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { got.Add(1) }))
			srv.Config.ErrorLog = log.New(io.Discard, "", 0)
			srv.StartTLS()
			t.Cleanup(srv.Close)
			b, _, out := newTestBoot(t, srv.URL, func(v Values) { v["kubeconfig_insecure_tls"] = true })
			put(t, b.root, nodeLog, "line one\n")
			send(t, b)
			if n := got.Load(); n != 0 {
				t.Errorf("%d requests reached a server with a wrong certificate", n)
			}
			text, err := os.ReadFile(filepath.Join(b.root, nodeLog))
			if err != nil {
				t.Fatal(err)
			}
			if all := out.String() + string(text); !strings.Contains(all, "certificate") {
				t.Errorf("the node does not say why the log did not leave:\n%s", all)
			}
		})
	}
}

// The shell that a cloud adds runs beside the program: no curl in it skips the
// check of the certificate or carries the token in its arguments, which every
// process on the node can read.
func TestCloudShellChecksTheCertificateAndHidesTheToken(t *testing.T) {
	files, err := filepath.Glob("testdata/huawei-*/values.json")
	if err != nil || len(files) == 0 {
		t.Fatalf("no recorded values: %v", err)
	}
	skips := regexp.MustCompile(`curl( -4)? -[a-zA-Z]*k| --insecure`)
	for _, f := range files {
		raw, err := os.ReadFile(f) // #nosec G304 -- a fixture under testdata
		if err != nil {
			t.Fatal(err)
		}
		v := Values{}
		if err := json.Unmarshal(raw, &v); err != nil {
			t.Fatal(err)
		}
		for _, key := range []string{"provider_prelude", "kubeconfig_put_block"} {
			text := v.Str(key)
			if skips.MatchString(text) {
				t.Errorf("%s %s: a curl skips the certificate check", f, key)
			}
			if strings.Contains(text, `-H "Authorization`) || !strings.Contains(text, "-H @/var/lib/catalyst/push.header") {
				t.Errorf("%s %s: the token stands in the arguments of curl", f, key)
			}
		}
	}
}

// The detached uploader has no output, so its failure goes into the node's log,
// once while it stays the same.
func TestDetachedUploaderSaysWhyItFailed(t *testing.T) {
	srv := newLogServer(t, http.StatusUnauthorized)
	b, _, _ := newTestBoot(t, srv.URL, nil)
	put(t, b.root, nodeLog, "line one\n")
	if _, err := Main(context.Background(), []string{"log-push", "--root=" + b.root, "--values=" + b.values, "--every=1ms", "--times=3"}, io.Discard); err != nil {
		t.Fatal(err)
	}
	text, err := os.ReadFile(filepath.Join(b.root, nodeLog))
	if err != nil {
		t.Fatal(err)
	}
	if len(srv.reqs) != 3 || strings.Count(string(text), "401") != 1 || strings.Contains(string(text), "SECRET-BEARER") {
		t.Errorf("%d requests, node log:\n%s", len(srv.reqs), text)
	}
}

// A first boot that succeeds sends its whole log at the end.
func TestLogSentAfterASuccess(t *testing.T) {
	srv := newLogServer(t, http.StatusOK)
	b, _, _ := newTestBoot(t, srv.URL, nil)
	put(t, b.root, nodeLog, "the whole log\n")
	if _, err := runBoot(context.Background(), b, "v1"); err != nil {
		t.Fatal(err)
	}
	srv.mu.Lock()
	defer srv.mu.Unlock()
	n := len(srv.reqs)
	if n == 0 || !strings.HasSuffix(srv.reqs[n-1].URL.Path, "/cloudinit-log") || srv.body[n-1] != "the whole log\n" {
		t.Errorf("the last of %d requests is not the log", n)
	}
}

// The uploader that the provider hands to the node parses under sh: a loop that
// sh refuses sends nothing and says so nowhere.
func TestProviderPreludeParses(t *testing.T) {
	files, err := filepath.Glob(filepath.Join("testdata", "*", "values.json"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no layouts: %v", err)
	}
	loops := 0
	for _, f := range files {
		raw, err := os.ReadFile(f) // #nosec G304 -- a testdata file
		if err != nil {
			t.Fatal(err)
		}
		var v Values
		if err := json.Unmarshal(raw, &v); err != nil {
			t.Fatal(err)
		}
		_, rest, ok := strings.Cut(v.Str("provider_prelude"), "nohup sh -c '")
		if !ok {
			continue
		}
		loop, _, ok := strings.Cut(rest, "' >/dev/null")
		if !ok {
			t.Fatalf("%s: the uploader does not end", f)
		}
		loops++
		sh := exec.Command("sh", "-n")
		sh.Stdin = strings.NewReader(loop)
		if out, err := sh.CombinedOutput(); err != nil {
			t.Errorf("%s: sh refuses the uploader: %v %s", f, err, out)
		}
	}
	if loops == 0 {
		t.Error("no layout holds the uploader, so nothing was checked")
	}
}
