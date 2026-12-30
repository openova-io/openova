package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// testKey is a virtual key of the form modelkeys.NewKey returns.
const testKey = "ovk_ABCDEFGHIJKLMNOPQRSTUVWXYZ234567ABCDEFGH"

const testPath = "model-gateway/sa/model-meter/upstream-key/e1"

// fakeOpenBao is the part of OpenBao the subcommand upstream-key talks to: the Kubernetes login
// of one role and one service account token, and the writes of the mount mounted.
type fakeOpenBao struct {
	mu          sync.Mutex
	loginStatus int
	loginBody   string
	writeStatus int
	logins      int
	writes      map[string]string // path below /v1/ to the raw body
	tokens      []string          // the X-Vault-Token of every write
}

func newFakeOpenBao(t *testing.T) (*fakeOpenBao, *httptest.Server) {
	t.Helper()
	return newFakeOpenBaoOn(t, httptest.NewServer)
}

// newFakeOpenBaoOn is the fake started by start: httptest.NewServer for a plain listener,
// httptest.NewTLSServer for the TLS listener.
func newFakeOpenBaoOn(t *testing.T, start func(http.Handler) *httptest.Server) (*fakeOpenBao, *httptest.Server) {
	t.Helper()
	f := &fakeOpenBao{loginStatus: http.StatusOK, loginBody: `{"auth":{"client_token":"s.client"}}`, writeStatus: http.StatusOK, writes: map[string]string{}}
	srv := start(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		body, _ := io.ReadAll(r.Body)
		if r.Method != http.MethodPost || r.Header.Get("Content-Type") != "application/json" {
			http.Error(w, "method or content type", http.StatusMethodNotAllowed)
			return
		}
		if r.URL.Path == "/v1/auth/kubernetes/login" {
			f.logins++
			var in map[string]string
			if err := json.Unmarshal(body, &in); err != nil || in["role"] != "producer-model-upstream-key" || in["jwt"] != "sa-token" || len(in) != 2 {
				http.Error(w, `{"errors":["invalid role or jwt"]}`, http.StatusBadRequest)
				return
			}
			w.WriteHeader(f.loginStatus)
			_, _ = io.WriteString(w, f.loginBody)
			return
		}
		f.tokens = append(f.tokens, r.Header.Get("X-Vault-Token"))
		if r.Header.Get("X-Vault-Token") != "s.client" {
			http.Error(w, `{"errors":["permission denied"]}`, http.StatusForbidden)
			return
		}
		f.writes[strings.TrimPrefix(r.URL.Path, "/v1/")] = string(body)
		w.WriteHeader(f.writeStatus)
		if f.writeStatus != http.StatusNoContent {
			_, _ = io.WriteString(w, `{"errors":["`+http.StatusText(f.writeStatus)+`"]}`)
		}
	}))
	t.Cleanup(srv.Close)
	return f, srv
}

// keyConfig is a configuration with the key file key and the token file sa-token.
func keyConfig(t *testing.T, addr, key string) upstreamKeyConfig {
	t.Helper()
	dir := t.TempDir()
	cfg := upstreamKeyConfig{
		KeyFile:   filepath.Join(dir, "key"),
		Addr:      addr,
		Role:      "producer-model-upstream-key",
		TokenFile: filepath.Join(dir, "token"),
		Path:      testPath,
		Client:    http.DefaultClient,
	}
	if err := os.WriteFile(cfg.KeyFile, []byte(key), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg.TokenFile, []byte("sa-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestStoreUpstreamKeyWritesTheKeyAtThePathTheMeterMounts(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusNoContent} {
		f, srv := newFakeOpenBao(t)
		f.writeStatus = status
		// The Secret's value may end in a line break; the stored key never does.
		if err := storeUpstreamKey(context.Background(), keyConfig(t, srv.URL+"/", testKey+"\n")); err != nil {
			t.Fatalf("write answered %d: %v", status, err)
		}
		want := `{"data":{"key":"` + testKey + `"}}`
		if len(f.writes) != 1 || f.writes["mounted/data/"+testPath] != want || f.logins != 1 {
			t.Fatalf("write answered %d: logins %d, writes %v, want one write of %s at mounted/data/%s", status, f.logins, f.writes, want, testPath)
		}
	}
}

func TestStoreUpstreamKeyRefusals(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*upstreamKeyConfig, *fakeOpenBao)
		want   string
		logins int
	}{
		{"an empty key", func(c *upstreamKeyConfig, _ *fakeOpenBao) { writeFile(t, c.KeyFile, " \n") },
			"is empty: the parent issued no virtual key for this Sovereign", 0},
		{"a key left unsubstituted", func(c *upstreamKeyConfig, _ *fakeOpenBao) { writeFile(t, c.KeyFile, "${MODEL_UPSTREAM_KEY}") },
			"does not hold a virtual key of a model gateway (ovk_ and 40 characters of A to Z and 2 to 7); it holds 21 characters", 0},
		{"a key one character short", func(c *upstreamKeyConfig, _ *fakeOpenBao) { writeFile(t, c.KeyFile, testKey[:len(testKey)-1]) },
			"does not hold a virtual key of a model gateway", 0},
		{"a key of lower-case base32", func(c *upstreamKeyConfig, _ *fakeOpenBao) { writeFile(t, c.KeyFile, strings.ToLower(testKey)) },
			"does not hold a virtual key of a model gateway", 0},
		{"two words", func(c *upstreamKeyConfig, _ *fakeOpenBao) { writeFile(t, c.KeyFile, testKey+" "+testKey) },
			"does not hold a virtual key of a model gateway", 0},
		{"no key file", func(c *upstreamKeyConfig, _ *fakeOpenBao) { c.KeyFile += ".absent" },
			"read the key handed down by the parent in ", 0},
		{"no path", func(c *upstreamKeyConfig, _ *fakeOpenBao) { c.Path = "" },
			`OPENBAO_PATH is ""; it must be the path below the mount mounted`, 0},
		{"a path that climbs", func(c *upstreamKeyConfig, _ *fakeOpenBao) { c.Path = "model-gateway/../secret/x" },
			`OPENBAO_PATH is "model-gateway/../secret/x"`, 0},
		{"a path with the mount", func(c *upstreamKeyConfig, _ *fakeOpenBao) { c.Path = "/mounted/data/" + testPath },
			"OPENBAO_PATH is ", 0},
		{"no token file", func(c *upstreamKeyConfig, _ *fakeOpenBao) { c.TokenFile += ".absent" },
			"read the service account token in ", 0},
		{"an empty token", func(c *upstreamKeyConfig, _ *fakeOpenBao) { writeFile(t, c.TokenFile, "\n") },
			"the service account token in ", 0},
		{"a login refused", func(_ *upstreamKeyConfig, f *fakeOpenBao) {
			f.loginStatus, f.loginBody = http.StatusForbidden, `{"errors":["permission denied"]}`
		}, `as role producer-model-upstream-key: status 403: {"errors":["permission denied"]}`, 1},
		{"a login of another role", func(c *upstreamKeyConfig, _ *fakeOpenBao) { c.Role = "producer-catalyst-api" },
			"as role producer-catalyst-api: status 400", 1},
		{"a login without a client token", func(_ *upstreamKeyConfig, f *fakeOpenBao) { f.loginBody = `{"auth":{}}` },
			"the answer holds no client token", 1},
		{"a login answer that is not JSON", func(_ *upstreamKeyConfig, f *fakeOpenBao) { f.loginBody = `<html>` },
			"the answer is not JSON", 1},
		{"a write refused", func(_ *upstreamKeyConfig, f *fakeOpenBao) { f.writeStatus = http.StatusInternalServerError },
			"write the key at mounted/" + testPath + " as role producer-model-upstream-key: status 500", 1},
		{"a write denied by the policy", func(_ *upstreamKeyConfig, f *fakeOpenBao) { f.writeStatus = http.StatusForbidden },
			"write the key at mounted/" + testPath + ` as role producer-model-upstream-key: status 403: {"errors":["Forbidden"]}`, 1},
		{"a write to a mount that is not there", func(_ *upstreamKeyConfig, f *fakeOpenBao) { f.writeStatus = http.StatusNotFound },
			"write the key at mounted/" + testPath + " as role producer-model-upstream-key: status 404", 1},
		{"a write answered 304, neither 200 nor 204", func(_ *upstreamKeyConfig, f *fakeOpenBao) { f.writeStatus = http.StatusNotModified },
			"write the key at mounted/" + testPath + " as role producer-model-upstream-key: status 304", 1},
		{"OpenBao unreachable", func(c *upstreamKeyConfig, _ *fakeOpenBao) { c.Addr = "http://127.0.0.1:1" },
			"sign in to OpenBao at http://127.0.0.1:1 as role producer-model-upstream-key: ", 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f, srv := newFakeOpenBao(t)
			cfg := keyConfig(t, srv.URL, testKey)
			tc.mutate(&cfg, f)
			err := storeUpstreamKey(context.Background(), cfg)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %v, want one that holds %q", err, tc.want)
			}
			if strings.Contains(err.Error(), testKey[4:]) {
				t.Fatalf("the error prints the key: %v", err)
			}
			if f.logins != tc.logins || (!strings.HasPrefix(tc.name, "a write ") && len(f.writes) != 0) {
				t.Fatalf("logins %d, writes %v; want %d logins and no write", f.logins, f.writes, tc.logins)
			}
		})
	}
}

func TestUpstreamKeySubcommand(t *testing.T) {
	f, srv := newFakeOpenBao(t)
	cfg := keyConfig(t, srv.URL, testKey)
	t.Setenv("UPSTREAM_KEY_FILE", cfg.KeyFile)
	t.Setenv("OPENBAO_ADDR", srv.URL)
	t.Setenv("OPENBAO_ROLE", "")
	t.Setenv("OPENBAO_TOKEN_FILE", cfg.TokenFile)
	t.Setenv("OPENBAO_PATH", testPath)
	var out, errOut bytes.Buffer
	if code := run([]string{"upstream-key"}, &out, &errOut); code != 0 || out.Len() != 0 ||
		errOut.String() != "model-meter upstream-key: the virtual key of the parent's model gateway is stored at mounted/"+testPath+"\n" {
		t.Fatalf("upstream-key: code %d, out %q, err %q", code, out.String(), errOut.String())
	}
	if f.writes["mounted/data/"+testPath] != `{"data":{"key":"`+testKey+`"}}` {
		t.Fatalf("writes %v", f.writes)
	}

	t.Setenv("OPENBAO_PATH", "")
	errOut.Reset()
	if code := run([]string{"upstream-key"}, &out, &errOut); code != 1 ||
		!strings.HasPrefix(errOut.String(), `model-meter upstream-key: OPENBAO_PATH is ""`) {
		t.Fatalf("upstream-key without OPENBAO_PATH: code %d, err %q", code, errOut.String())
	}
}

// writeCA writes, in a new directory, the PEM of a CA certificate of its own key: a CA that
// signed no server of the tests.
func writeCA(t *testing.T) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(7),
		Subject:               pkix.Name{CommonName: "another listener CA"},
		NotBefore:             time.Unix(0, 0),
		NotAfter:              time.Unix(1<<33, 0),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "ca.crt")
	writeFile(t, path, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})))
	return path
}

// serverCA writes the PEM of the certificate of srv, which signs itself, as the CA file.
func serverCA(t *testing.T, srv *httptest.Server) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "ca.crt")
	writeFile(t, path, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})))
	return path
}

func TestUpstreamKeyRefusesAServerTheCADidNotSign(t *testing.T) {
	f, srv := newFakeOpenBaoOn(t, httptest.NewTLSServer)

	// A server whose certificate the listener CA did not sign is refused before the login.
	client, err := openBaoClient(srv.URL, writeCA(t), 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	cfg := keyConfig(t, srv.URL, testKey)
	cfg.Client = client
	err = storeUpstreamKey(context.Background(), cfg)
	var unknown x509.UnknownAuthorityError
	if !errors.As(err, &unknown) {
		t.Fatalf("error %v, want one of a certificate signed by an unknown authority", err)
	}
	if f.logins != 0 || len(f.writes) != 0 {
		t.Fatalf("logins %d, writes %v against a server the CA did not sign; want none", f.logins, f.writes)
	}

	// The same server with its own CA in the file is trusted.
	client, err = openBaoClient(srv.URL, serverCA(t, srv), 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Client = client
	if err := storeUpstreamKey(context.Background(), cfg); err != nil || f.logins != 1 || len(f.writes) != 1 {
		t.Fatalf("with the server's CA: error %v, logins %d, writes %v", err, f.logins, f.writes)
	}

	// The subcommand reads the CA from OPENBAO_CA_FILE and refuses the server the same way.
	t.Setenv("UPSTREAM_KEY_FILE", cfg.KeyFile)
	t.Setenv("OPENBAO_ADDR", srv.URL)
	t.Setenv("OPENBAO_CA_FILE", writeCA(t))
	t.Setenv("OPENBAO_TOKEN_FILE", cfg.TokenFile)
	t.Setenv("OPENBAO_PATH", testPath)
	var out, errOut bytes.Buffer
	if code := run([]string{"upstream-key"}, &out, &errOut); code != 1 || !strings.Contains(errOut.String(), "certificate signed by unknown authority") {
		t.Fatalf("upstream-key against a server the CA did not sign: code %d, err %q", code, errOut.String())
	}
}

func TestOpenBaoClient(t *testing.T) {
	dir := t.TempDir()
	notPEM := filepath.Join(dir, "not-pem")
	writeFile(t, notPEM, "no certificate here\n")
	for _, tc := range []struct{ name, addr, caFile, want string }{
		{"an https address without its CA file", "https://openbao.openbao.svc.cluster.local:8202", filepath.Join(dir, "absent"), "read the CA of the OpenBao listener in "},
		{"an https address with a file of no certificate", "https://openbao.openbao.svc.cluster.local:8202", notPEM, "holds no PEM certificate"},
	} {
		if _, err := openBaoClient(tc.addr, tc.caFile, time.Second); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s: error %v, want one that holds %q", tc.name, err, tc.want)
		}
	}
	// A plain address, the stage both-clients-plain, reads no CA.
	c, err := openBaoClient("http://openbao.openbao.svc.cluster.local:8200", filepath.Join(dir, "absent"), time.Second)
	if err != nil || c.Transport != nil || c.Timeout != time.Second {
		t.Fatalf("plain address: client %+v, error %v", c, err)
	}
	// An https client never skips verification and trusts only the file's CA.
	c, err = openBaoClient("https://openbao.openbao.svc.cluster.local:8202", writeCA(t), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	tr, ok := c.Transport.(*http.Transport)
	if !ok || tr.TLSClientConfig == nil || tr.TLSClientConfig.InsecureSkipVerify || tr.TLSClientConfig.RootCAs == nil || tr.TLSClientConfig.MinVersion != tls.VersionTLS12 {
		t.Fatalf("https transport %+v", c.Transport)
	}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}
