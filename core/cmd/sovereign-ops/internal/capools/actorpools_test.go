package capools

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

const (
	masterPath = "mounted/ate-system/sa/birth/actor-pools"
	apiPath    = "mounted/ate-system/sa/api/actor-pools"
	idpPath    = "mounted/ate-system/sa/idp/actor-pools"
	egressPath = "mounted/ate-system/sa/egress/actor-pools"
	esoPath    = "secret/openova/apps/ate-system/egress-mitm-ca-pool"
)

// roleBao is OpenBao with its two roles: secrets-birth creates and reads
// metadata, workload reads the subtree of the ServiceAccount "birth" only.
type roleBao struct {
	t         *testing.T
	docs      map[string]map[string]string
	deleted   string
	failAfter int // writes answered before the store goes away once; 0: never
	writes    int
}

func (b *roleBao) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/v1/auth/kubernetes/login" {
		var in map[string]string
		_ = json.NewDecoder(r.Body).Decode(&in)
		_, _ = fmt.Fprintf(w, `{"auth":{"client_token":%q}}`, in["role"])
		return
	}
	mount, rest, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/v1/"), "/")
	kind, path, _ := strings.Cut(rest, "/")
	path = mount + "/" + path
	doc, there := b.docs[path]
	switch call := r.Header.Get("X-Vault-Token") + " " + r.Method + " " + kind; {
	case call == "secrets-birth GET metadata" && !there:
		w.WriteHeader(http.StatusNotFound)
	case call == "secrets-birth GET metadata":
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"current_version": 1,
			"versions": map[string]any{"1": map[string]any{"deletion_time": "", "destroyed": path == b.deleted}}}})
	case call == "secrets-birth POST data" && !there:
		if b.failAfter > 0 && b.writes == b.failAfter {
			b.failAfter = 0
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		var in struct {
			Options map[string]int
			Data    map[string]string
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		if cas, ok := in.Options["cas"]; !ok || cas != 0 {
			b.t.Errorf("the write of %s is not create-only", path)
		}
		b.writes++
		b.docs[path] = in.Data
		_, _ = w.Write([]byte(`{}`))
	case call == "workload GET data" && there && strings.HasPrefix(path, "mounted/ate-system/sa/birth/"):
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"data": doc}})
	default:
		b.t.Errorf("refused: %s %s", call, path)
		w.WriteHeader(http.StatusForbidden)
	}
}

func (b *roleBao) run() (out string, err error) {
	b.t.Helper()
	srv := httptest.NewServer(b)
	defer srv.Close()
	jwt := filepath.Join(b.t.TempDir(), "jwt")
	if err := os.WriteFile(jwt, []byte("the-jwt"), 0o600); err != nil {
		b.t.Fatal(err)
	}
	c := actorConfig{addr: srv.URL, jwtFile: jwt, birthRole: "secrets-birth", readRole: "workload",
		namespace: "ate-system", birthSA: "birth", apiSA: "api", idpSA: "idp", egressSA: "egress"}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	var log bytes.Buffer
	ev, err := untilDone(ctx, time.Millisecond, &log, func() ([]string, error) { return actorAttempt(ctx, c, srv.Client()) })
	return log.String() + strings.Join(ev, "\n"), err
}

// Every reader gets its parts and no other, all from one master.
func TestActorPoolsGiveEachReaderItsParts(t *testing.T) {
	b := &roleBao{t: t, docs: map[string]map[string]string{}}
	out, err := b.run()
	if err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string][]string{
		masterPath: {actorCA, actorJWT, mitmCA},
		apiPath:    {actorCA, actorJWT},
		idpPath:    {actorJWT},
		egressPath: {"actor-id-ca.crt", "egress-mitm-tls.crt", "egress-mitm-tls.key"},
		esoPath:    {"pool"},
	} {
		var got []string
		for k, v := range b.docs[path] {
			got = append(got, k)
			if strings.Contains(out, v) {
				t.Errorf("%s: the value of %s is in the output", path, k)
			}
		}
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Errorf("%s holds %v, want %v", path, got, want)
		}
	}
	if len(b.docs) != 5 {
		t.Errorf("%d entries, want 5", len(b.docs))
	}
	m := b.docs[masterPath]
	if b.docs[apiPath][actorJWT] != m[actorJWT] || b.docs[idpPath][actorJWT] != m[actorJWT] ||
		b.docs[apiPath][actorCA] != m[actorCA] || b.docs[esoPath]["pool"] != m[mitmCA] {
		t.Error("a copy differs from the master")
	}

	var tokens jwtPool
	if err := json.Unmarshal([]byte(m[actorJWT]), &tokens); err != nil || len(tokens.Authorities) != 1 {
		t.Fatalf("the token pool is not one authority (%v)", err)
	}
	a := tokens.Authorities[0]
	key, err := x509.ParsePKCS8PrivateKey(a.SigningKeyPKCS8)
	if ec, ok := key.(*ecdsa.PrivateKey); err != nil || !ok || ec.Params().Name != "P-256" || a.Algorithm != "ES256" || a.ID != tokens.ActiveForSigning {
		t.Errorf("the token authority is not one active ES256 key (%v)", err)
	}

	// The egress proxy's certificate and key belong together; its actor root
	// is the actors' CA.
	e := b.docs[egressPath]
	pair, err := tls.X509KeyPair([]byte(e["egress-mitm-tls.crt"]), []byte(e["egress-mitm-tls.key"]))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := pair.PrivateKey.(*ecdsa.PrivateKey); !ok || !pair.Leaf.IsCA {
		t.Error("the egress CA is not an ECDSA CA")
	}
	block, rest := pem.Decode([]byte(e["actor-id-ca.crt"]))
	if block == nil || block.Type != "CERTIFICATE" || len(rest) != 0 {
		t.Fatal("actor-id-ca.crt is not one certificate")
	}
	root, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	var actors pool
	if err := json.Unmarshal([]byte(m[actorCA]), &actors); err != nil || !bytes.Equal(actors.CAs[0].RootCertificateDER, block.Bytes) {
		t.Error("actor-id-ca.crt is not the root of the actors' CA")
	}
	if _, ok := root.PublicKey.(ed25519.PublicKey); !ok {
		t.Error("the actors' CA is not ED25519")
	}
}

// A run cut after any write is finished by the next attempt with the same keys.
func TestActorPoolsFinishACutRunFromTheMaster(t *testing.T) {
	for cut := 1; cut <= 4; cut++ {
		b := &roleBao{t: t, docs: map[string]map[string]string{}, failAfter: cut}
		out, err := b.run()
		if err != nil || b.writes != 5 || !strings.Contains(out, "status 503") {
			t.Fatalf("cut after %d: error %v, writes %d\n%s", cut, err, b.writes, out)
		}
		m := b.docs[masterPath]
		if b.docs[esoPath]["pool"] != m[mitmCA] || b.docs[idpPath][actorJWT] != m[actorJWT] {
			t.Errorf("cut after %d: a copy differs from the master", cut)
		}
	}
}

func TestActorPoolsLeaveWhatIsThere(t *testing.T) {
	b := &roleBao{t: t, docs: map[string]map[string]string{}}
	if _, err := b.run(); err != nil {
		t.Fatal(err)
	}
	b.writes = 0
	if out, err := b.run(); err != nil || b.writes != 0 || strings.Count(out, "left as it is") != 5 {
		t.Fatalf("error %v, writes %d\n%s", err, b.writes, out)
	}
	b.deleted = idpPath
	if _, err := b.run(); err == nil || !strings.Contains(err.Error(), "deleted") || b.writes != 0 {
		t.Fatalf("a deleted copy: error %v, writes %d", err, b.writes)
	}
}

func TestActorConfig(t *testing.T) {
	good := map[string]string{"BAO_ADDR": "https://store:8202/", "BAO_ROLE": "secrets-birth", "BAO_READ_ROLE": "workload",
		"JWT_FILE": "/jwt", "NAMESPACE": "ate-system", "BIRTH_SERVICE_ACCOUNT": "birth", "API_SERVER_SERVICE_ACCOUNT": "api",
		"IDP_SERVER_SERVICE_ACCOUNT": "idp", "EGRESS_SERVICE_ACCOUNT": "egress"}
	get := func(name, value string) func(string) string {
		return func(n string) string {
			if n == name {
				return value
			}
			return good[n]
		}
	}
	if c, err := actorConfigFrom(nil, get("", "")); err != nil || c.addr != "https://store:8202" {
		t.Fatalf("%+v, %v", c, err)
	}
	for name, value := range map[string]string{"BAO_ADDR": "", "BAO_READ_ROLE": "", "NAMESPACE": "a/b",
		"IDP_SERVER_SERVICE_ACCOUNT": "api", "EGRESS_SERVICE_ACCOUNT": "../x"} {
		if _, err := actorConfigFrom(nil, get(name, value)); err == nil {
			t.Errorf("%s=%q: no error", name, value)
		}
	}
	if _, err := actorConfigFrom([]string{"x"}, get("", "")); err == nil {
		t.Error("an argument: no error")
	}
}
