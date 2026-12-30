package capools

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/x509"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const testPath = "ate-system/sa/signer/ca-pools"

// fakeBao is OpenBao as the role secrets-birth sees it: create-only.
type fakeBao struct {
	t            *testing.T
	refuseLogins int // logins answered 403 before the role is bound
	dropWrite    bool
	deleted      bool
	version      int
	writes       int
	data         map[string]string
}

func (f *fakeBao) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/v1/auth/kubernetes/login":
		var in map[string]string
		_ = json.NewDecoder(r.Body).Decode(&in)
		if in["role"] != "secrets-birth" || in["jwt"] != "the-jwt" {
			f.t.Errorf("login with %v", in)
		}
		if f.refuseLogins > 0 {
			f.refuseLogins--
			w.WriteHeader(http.StatusForbidden)
			return
		}
		_, _ = w.Write([]byte(`{"auth":{"client_token":"tok"}}`))
		return
	}
	if r.Header.Get("X-Vault-Token") != "tok" {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/v1/mounted/metadata/"+testPath:
		if f.version == 0 {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		deletion := ""
		if f.deleted {
			deletion = "2026-01-01T00:00:00Z"
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"current_version": f.version,
			"versions": map[string]any{"1": map[string]any{"deletion_time": deletion, "destroyed": false}}}})
	case r.Method == http.MethodPost && r.URL.Path == "/v1/mounted/data/"+testPath:
		var in struct {
			Options map[string]int
			Data    map[string]string
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		if cas, ok := in.Options["cas"]; !ok || cas != 0 {
			f.t.Errorf("the write is not create-only: %v", in.Options)
		}
		f.writes++
		f.version, f.data = 1, in.Data
		if f.dropWrite { // written, but the answer is lost
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		_, _ = w.Write([]byte(`{"data":{"version":1}}`))
	default:
		f.t.Errorf("unexpected call %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusForbidden)
	}
}

func runEnsure(t *testing.T, f *fakeBao) ([]string, string, error) {
	t.Helper()
	srv := httptest.NewServer(f)
	defer srv.Close()
	jwt := filepath.Join(t.TempDir(), "jwt")
	if err := os.WriteFile(jwt, []byte("the-jwt\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c := config{addr: srv.URL, role: "secrets-birth", jwtFile: jwt, path: testPath, pools: []string{"service-dns", "pod-identity", "postgres"}}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	var log bytes.Buffer
	ev, err := ensure(ctx, c, srv.Client(), time.Millisecond, &log)
	return ev, log.String(), err
}

// The first boot: the store does not bind the ServiceAccount yet, then does.
func TestWaitsForTheStoreThenCreatesThePools(t *testing.T) {
	f := &fakeBao{t: t, refuseLogins: 3}
	ev, log, err := runEnsure(t, f)
	if err != nil || len(ev) != 1 || f.writes != 1 {
		t.Fatalf("evidence %v, error %v, writes %d", ev, err, f.writes)
	}
	if n := strings.Count(log, "status 403"); n != 3 {
		t.Errorf("%d waits logged, want 3:\n%s", n, log)
	}
	if len(f.data) != 3 {
		t.Fatalf("%d keys written, want 3", len(f.data))
	}
	roots := map[string]bool{}
	for _, name := range []string{"service-dns", "pod-identity", "postgres"} {
		var p struct {
			CAs []struct {
				ID                 string
				SigningKeyPKCS8    []byte
				RootCertificateDER []byte
			}
			ActiveForSigning string
		}
		if err := json.Unmarshal([]byte(f.data[name]), &p); err != nil || len(p.CAs) != 1 || p.CAs[0].ID != p.ActiveForSigning {
			t.Fatalf("pool %s is not one active CA (%v)", name, err)
		}
		cert, err := x509.ParseCertificate(p.CAs[0].RootCertificateDER)
		if err != nil {
			t.Fatal(err)
		}
		key, err := x509.ParsePKCS8PrivateKey(p.CAs[0].SigningKeyPKCS8)
		if err != nil {
			t.Fatal(err)
		}
		ed, ok := key.(ed25519.PrivateKey)
		if !ok || !ed.Public().(ed25519.PublicKey).Equal(cert.PublicKey) {
			t.Errorf("pool %s: the key is not the certificate's ED25519 key", name)
		}
		if err := cert.CheckSignatureFrom(cert); err != nil {
			t.Errorf("pool %s: %v", name, err)
		}
		if !cert.IsCA || time.Until(cert.NotAfter) < 9*365*24*time.Hour {
			t.Errorf("pool %s: IsCA %v, ends %v", name, cert.IsCA, cert.NotAfter)
		}
		roots[string(p.CAs[0].RootCertificateDER)] = true
		if strings.Contains(log+ev[0], f.data[name]) {
			t.Errorf("pool %s is in the output", name)
		}
	}
	if len(roots) != 3 {
		t.Error("two pools share one CA")
	}
}

func TestLeavesAnEntryThatIsThere(t *testing.T) {
	f := &fakeBao{t: t, version: 1}
	if ev, _, err := runEnsure(t, f); err != nil || f.writes != 0 || !strings.Contains(ev[0], "left as it is") {
		t.Fatalf("evidence %v, error %v, writes %d", ev, err, f.writes)
	}
}

// A write whose answer is lost is found by the next attempt, not repeated.
func TestALostAnswerIsNotASecondWrite(t *testing.T) {
	f := &fakeBao{t: t, dropWrite: true}
	if _, _, err := runEnsure(t, f); err != nil || f.writes != 1 {
		t.Fatalf("error %v, writes %d", err, f.writes)
	}
}

func TestADeletedEntryIsAFailure(t *testing.T) {
	f := &fakeBao{t: t, version: 1, deleted: true}
	if _, _, err := runEnsure(t, f); err == nil || !strings.Contains(err.Error(), "deleted") || f.writes != 0 {
		t.Fatalf("error %v, writes %d", err, f.writes)
	}
}

func TestConfig(t *testing.T) {
	good := map[string]string{"BAO_ADDR": "https://store:8202/", "BAO_ROLE": "secrets-birth", "JWT_FILE": "/jwt", "CA_POOLS_PATH": testPath}
	with := func(k, v string) func(string) string {
		return func(n string) string {
			if n == k {
				return v
			}
			return good[n]
		}
	}
	if c, err := configFrom([]string{"service-dns"}, with("", "")); err != nil || c.addr != "https://store:8202" {
		t.Fatalf("%+v, %v", c, err)
	}
	for name, tc := range map[string]struct {
		args []string
		env  func(string) string
	}{
		"no pool":         {nil, with("", "")},
		"a pool twice":    {[]string{"a", "a"}, with("", "")},
		"not a pool name": {[]string{"--help"}, with("", "")},
		"no address":      {[]string{"a"}, with("BAO_ADDR", "")},
		"path with mount": {[]string{"a"}, with("CA_POOLS_PATH", "mounted/data/"+testPath)},
	} {
		if _, err := configFrom(tc.args, tc.env); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}
