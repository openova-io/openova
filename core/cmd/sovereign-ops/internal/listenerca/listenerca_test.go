package listenerca

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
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
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
)

// certificate returns a PEM certificate, an authority when ca is true, and
// the PEM of its private key.
func certificate(t *testing.T, name string, ca bool) (string, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: name},
		NotBefore:             time.Unix(0, 0),
		NotAfter:              time.Unix(1<<32, 0),
		IsCA:                  ca,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	kder, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})),
		string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kder}))
}

type applied struct {
	path string
	obj  struct {
		Metadata struct {
			Name        string            `json:"name"`
			Namespace   string            `json:"namespace"`
			Annotations map[string]string `json:"annotations"`
		} `json:"metadata"`
		Data map[string]string `json:"data"`
	}
}

const registryPath = "/api/v1/namespaces/flux-system/configmaps/sovereign-network-registry"

type fakeCluster struct {
	t        *testing.T
	existing map[string]interface{}
	registry map[string]interface{} // the region's network registry; nil = absent
	regErr   error
	gets     []string
	applies  []applied
	getErr   error
	applyErr error
}

func (f *fakeCluster) Get(_ context.Context, p string) (map[string]interface{}, error) {
	f.gets = append(f.gets, p)
	if p == registryPath {
		return f.registry, f.regErr
	}
	return f.existing, f.getErr
}

func (f *fakeCluster) Apply(_ context.Context, p string, body []byte) error {
	a := applied{path: p}
	if err := json.Unmarshal(body, &a.obj); err != nil {
		f.t.Fatal(err)
	}
	f.applies = append(f.applies, a)
	return f.applyErr
}

func caFile(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "ca.crt")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func noFetch(t *testing.T) Fetch {
	return func(context.Context, string) ([]byte, error) {
		t.Fatal("a region without peers fetched a peer")
		return nil, nil
	}
}

func TestRunWritesTheConfigMapFromTheCAFile(t *testing.T) {
	own, key := certificate(t, "listener", true)
	leaf, _ := certificate(t, "leaf", false)
	c := &fakeCluster{t: t}
	cfg := Config{CAFile: caFile(t, leaf+key+own), Namespace: "openbao", ReflectTo: []string{"keycloak", "external-secrets-system"}}
	ev, err := Run(context.Background(), cfg, c, noFetch(t))
	if err != nil {
		t.Fatal(err)
	}
	if len(c.applies) != 1 || len(c.gets) != 0 || len(ev) != 1 {
		t.Fatalf("applies %d, gets %d, evidence %v; want 1, 0, 1", len(c.applies), len(c.gets), ev)
	}
	a := c.applies[0]
	if a.path != "/api/v1/namespaces/openbao/configmaps/openbao-listener-ca" || a.obj.Metadata.Name != OwnName || a.obj.Metadata.Namespace != "openbao" {
		t.Fatalf("wrote %s %+v", a.path, a.obj.Metadata)
	}
	if got := a.obj.Data[Key]; got != own || len(a.obj.Data) != 1 {
		t.Fatalf("data %q; want only the authority %q", a.obj.Data, own)
	}
	if strings.Contains(a.obj.Data[Key], "PRIVATE KEY") {
		t.Fatal("a private key was copied")
	}
	want := map[string]string{
		// A mirror is allowed in any namespace (no allowed-namespaces list):
		// the listener issuer is refused outside the store's namespace (B5),
		// so a client namespace takes the public CA through a mirror.
		reflector + "reflection-allowed":         "true",
		reflector + "reflection-auto-enabled":    "true",
		reflector + "reflection-auto-namespaces": "keycloak,external-secrets-system",
	}
	if len(a.obj.Metadata.Annotations) != len(want) {
		t.Fatalf("annotations %v; want %v", a.obj.Metadata.Annotations, want)
	}
	for k, v := range want {
		if a.obj.Metadata.Annotations[k] != v {
			t.Fatalf("annotation %s = %q; want %q", k, a.obj.Metadata.Annotations[k], v)
		}
	}
}

// Without a reflect list the source still admits a mirror from any namespace
// (the CA is public, and a client namespace trusts the listener through its
// own mirror, SEC-330), but reflects into none by itself.
func TestRunWithoutAReflectListOnlyAllowsMirrors(t *testing.T) {
	own, _ := certificate(t, "listener", true)
	c := &fakeCluster{t: t}
	if _, err := Run(context.Background(), Config{CAFile: caFile(t, own), Namespace: "openbao"}, c, noFetch(t)); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"reflector.v1.k8s.emberstack.com/reflection-allowed": "true"}
	if len(c.applies) != 1 || !reflect.DeepEqual(c.applies[0].obj.Metadata.Annotations, want) {
		t.Fatalf("applies %+v; want one whose annotations are %v", c.applies, want)
	}
}

func TestRunRefusesAFileWithoutAnAuthority(t *testing.T) {
	leaf, key := certificate(t, "leaf", false)
	for name, content := range map[string]string{"leaf": leaf + key, "empty": "", "text": "not pem"} {
		c := &fakeCluster{t: t}
		_, err := Run(context.Background(), Config{CAFile: caFile(t, content), Namespace: "openbao"}, c, noFetch(t))
		if err == nil || errors.Is(err, ops.ErrTransient) || len(c.applies) != 0 {
			t.Fatalf("%s: err %v, applies %d; want a failure and no write", name, err, len(c.applies))
		}
	}
	c := &fakeCluster{t: t}
	_, err := Run(context.Background(), Config{CAFile: filepath.Join(t.TempDir(), "absent"), Namespace: "openbao"}, c, noFetch(t))
	if !errors.Is(err, ops.ErrTransient) || len(c.applies) != 0 {
		t.Fatalf("absent file: err %v, applies %d; want a transient error and no write", err, len(c.applies))
	}
}

func TestRunReportsAFailedWrite(t *testing.T) {
	own, _ := certificate(t, "listener", true)
	c := &fakeCluster{t: t, applyErr: errors.New("denied")}
	if _, err := Run(context.Background(), Config{CAFile: caFile(t, own), Namespace: "openbao"}, c, noFetch(t)); err == nil || !strings.Contains(err.Error(), "denied") {
		t.Fatalf("err %v; want the write's error", err)
	}
	c = &fakeCluster{t: t, getErr: errors.New("unreachable")}
	cfg := Config{CAFile: caFile(t, own), Namespace: "openbao", Peers: []string{"b"}, Domain: "example.test"}
	if _, err := Run(context.Background(), cfg, c, noFetch(t)); err == nil || !strings.Contains(err.Error(), "unreachable") || len(c.applies) != 1 {
		t.Fatalf("err %v, applies %d; want the read's error after the own write", err, len(c.applies))
	}
	c = &fakeCluster{t: t}
	fetch := func(context.Context, string) ([]byte, error) { return []byte(own), nil }
	if _, err := Run(context.Background(), cfg, c, fetch); err != nil || len(c.applies) != 2 {
		t.Fatalf("err %v, applies %d", err, len(c.applies))
	}
	c = &fakeCluster{t: t, applyErr: errors.New("denied")}
	if _, err := Run(context.Background(), cfg, c, fetch); err == nil || len(c.applies) != 1 {
		t.Fatalf("err %v, applies %d; want the first write's error and no second write", err, len(c.applies))
	}
}

func TestRunWritesThePeerBundle(t *testing.T) {
	own, _ := certificate(t, "a", true)
	b, bkey := certificate(t, "b", true)
	cc, _ := certificate(t, "c", true)
	served := map[string]string{
		"https://bao-b.example.test" + IssuerPath: b + bkey,
		"https://bao-c.example.test" + IssuerPath: cc,
	}
	var urls []string
	fetch := func(_ context.Context, u string) ([]byte, error) {
		urls = append(urls, u)
		return []byte(served[u]), nil
	}
	c := &fakeCluster{t: t}
	cfg := Config{CAFile: caFile(t, own), Namespace: "openbao", ReflectTo: []string{"keycloak"}, Peers: []string{"b", "c"}, Domain: "example.test"}
	ev, err := Run(context.Background(), cfg, c, fetch)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(urls, " ") != "https://bao-b.example.test"+IssuerPath+" https://bao-c.example.test"+IssuerPath {
		t.Fatalf("fetched %v", urls)
	}
	if len(c.gets) != 1 || c.gets[0] != "/api/v1/namespaces/openbao/configmaps/openbao-listener-peer-ca" {
		t.Fatalf("read %v", c.gets)
	}
	if len(c.applies) != 2 || len(ev) != 2 {
		t.Fatalf("applies %d evidence %v; want 2 and 2", len(c.applies), ev)
	}
	p := c.applies[1]
	if p.path != "/api/v1/namespaces/openbao/configmaps/openbao-listener-peer-ca" || p.obj.Metadata.Name != PeerName {
		t.Fatalf("wrote %s %s", p.path, p.obj.Metadata.Name)
	}
	if p.obj.Data["b.crt"] != b || p.obj.Data["c.crt"] != cc || p.obj.Data[Key] != own+b+cc || len(p.obj.Data) != 3 {
		t.Fatalf("peer data %v", p.obj.Data)
	}
	if p.obj.Metadata.Annotations[reflector+"reflection-auto-namespaces"] != "keycloak" {
		t.Fatalf("peer annotations %v", p.obj.Metadata.Annotations)
	}
	if !strings.Contains(ev[1], "2 of 2") {
		t.Fatalf("evidence %v", ev)
	}
}

func TestRunReportsASingleFailedPeer(t *testing.T) {
	own, _ := certificate(t, "a", true)
	b, _ := certificate(t, "b", true)
	fetch := func(_ context.Context, u string) ([]byte, error) {
		if strings.HasPrefix(u, "https://bao-b.") {
			return []byte(b), nil
		}
		return nil, errors.New("connection refused")
	}
	c := &fakeCluster{t: t}
	cfg := Config{CAFile: caFile(t, own), Namespace: "openbao", Peers: []string{"b", "c"}, Domain: "example.test"}
	_, err := Run(context.Background(), cfg, c, fetch)
	if !errors.Is(err, ops.ErrTransient) || !strings.Contains(err.Error(), "c: connection refused") {
		t.Fatalf("err %v; want a transient error naming the one peer not read", err)
	}
	if len(c.applies) != 2 {
		t.Fatalf("applies %d; want the own and the peer bundle written", len(c.applies))
	}
}

func TestRunKeepsThePeerAuthorityItLastRead(t *testing.T) {
	own, _ := certificate(t, "a", true)
	b, _ := certificate(t, "b", true)
	oldC, _ := certificate(t, "c", true)
	leaf, _ := certificate(t, "leaf", false)
	c := &fakeCluster{t: t, existing: map[string]interface{}{"data": map[string]interface{}{"c.crt": oldC, "d.crt": "rubbish"}}}
	fetch := func(_ context.Context, u string) ([]byte, error) {
		switch {
		case strings.HasPrefix(u, "https://bao-b."):
			return []byte(b), nil
		case strings.HasPrefix(u, "https://bao-c."):
			return nil, errors.New("connection refused")
		case strings.HasPrefix(u, "https://bao-d."):
			return []byte(leaf), nil
		}
		return nil, errors.New("connection refused")
	}
	cfg := Config{CAFile: caFile(t, own), Namespace: "openbao", Peers: []string{"b", "c", "d", "e"}, Domain: "example.test"}
	ev, err := Run(context.Background(), cfg, c, fetch)
	if !errors.Is(err, ops.ErrTransient) {
		t.Fatalf("err %v; want a transient error", err)
	}
	for _, r := range []string{"c: connection refused", "d: no certificate", "e: connection refused"} {
		if !strings.Contains(err.Error(), r) {
			t.Fatalf("err %v does not name %q", err, r)
		}
	}
	if strings.Contains(err.Error(), "b:") {
		t.Fatalf("err %v names the peer that was read", err)
	}
	if len(c.applies) != 2 {
		t.Fatalf("applies %d; want 2", len(c.applies))
	}
	d := c.applies[1].obj.Data
	if d["b.crt"] != b || d["c.crt"] != oldC || d[Key] != own+b+oldC || len(d) != 3 {
		t.Fatalf("peer data %v; want b read, c kept, d and e absent", d)
	}
	if len(ev) != 2 || !strings.Contains(ev[1], "2 of 4") {
		t.Fatalf("evidence %v", ev)
	}
}

// network is a registry that carries the authorities raw.
func network(raw string) map[string]interface{} {
	return map[string]interface{}{"data": map[string]interface{}{"NETWORK_REGISTRY_JSON": "{}", "PEER_LISTENER_AUTHORITIES_JSON": raw}}
}

func refused(context.Context, string) ([]byte, error) { return nil, errors.New("no such host") }

func TestRunTrustsAPeerBeforeItsPublicNameAnswers(t *testing.T) {
	own, _ := certificate(t, "a", true)
	b, bkey := certificate(t, "b", true)
	cc, _ := certificate(t, "c", true)
	leaf, _ := certificate(t, "leaf", false)
	raw, err := json.Marshal(map[string]string{"b": b + bkey, "c": cc, "d": leaf, "other": cc})
	if err != nil {
		t.Fatal(err)
	}
	c := &fakeCluster{t: t, registry: network(string(raw))}
	cfg := Config{CAFile: caFile(t, own), Namespace: "openbao", Peers: []string{"b", "c", "d"}, Domain: "example.test"}
	_, err = Run(context.Background(), cfg, c, refused)
	if !errors.Is(err, ops.ErrTransient) || !strings.Contains(err.Error(), "b: no such host") {
		t.Fatalf("err %v; want a transient error, the names do not answer", err)
	}
	d := c.applies[1].obj.Data
	if d["b.crt"] != b || d["c.crt"] != cc || d[Key] != own+b+cc || len(d) != 3 {
		t.Fatalf("peer data %v; want the authorities of the listed peers only, no key and no leaf", d)
	}
	if len(c.gets) != 2 || c.gets[1] != registryPath {
		t.Fatalf("read %v; want the registry once", c.gets)
	}
	for _, a := range c.applies {
		if a.path == registryPath {
			t.Fatal("the registry was written")
		}
	}
}

// The peer was made again: the bundle holds its old authority and the registry
// its new one. Both stay until the public name says which it is.
func TestRunAddsTheRegistrysAuthorityToTheOneKept(t *testing.T) {
	own, _ := certificate(t, "a", true)
	before, _ := certificate(t, "b", true)
	after, _ := certificate(t, "b", true)
	raw, err := json.Marshal(map[string]string{"b": after})
	if err != nil {
		t.Fatal(err)
	}
	cfg := Config{CAFile: caFile(t, own), Namespace: "openbao", Peers: []string{"b"}, Domain: "example.test"}
	for _, kept := range []string{before, before + after} {
		c := &fakeCluster{t: t, registry: network(string(raw)), existing: map[string]interface{}{"data": map[string]interface{}{"b.crt": kept}}}
		if _, err := Run(context.Background(), cfg, c, refused); !errors.Is(err, ops.ErrTransient) {
			t.Fatal(err)
		}
		if got := c.applies[1].obj.Data["b.crt"]; got != before+after {
			t.Fatalf("b.crt %q; want each authority once", got)
		}
		c.applies = nil
		answered := func(context.Context, string) ([]byte, error) { return []byte(after), nil }
		if _, err := Run(context.Background(), cfg, c, answered); err != nil || c.applies[1].obj.Data["b.crt"] != after {
			t.Fatalf("err %v; want only what the public name serves", err)
		}
	}
}

func TestRunWithoutAnAuthorityInTheRegistry(t *testing.T) {
	own, _ := certificate(t, "a", true)
	kept, _ := certificate(t, "b", true)
	cfg := Config{CAFile: caFile(t, own), Namespace: "openbao", Peers: []string{"b", "c"}, Domain: "example.test"}
	for name, tc := range map[string]struct {
		registry map[string]interface{}
		err      error
		says     string
	}{
		"no registry yet":    {},
		"no authority in it": {registry: network("")},
		"an empty object":    {registry: network("{}")},
		"not readable":       {err: errors.New("forbidden"), says: "the network registry: forbidden"},
		"not an object":      {registry: network("[]"), says: "is not an object of certificates"},
		"null":               {registry: network("null"), says: "is not an object of certificates"},
	} {
		c := &fakeCluster{t: t, registry: tc.registry, regErr: tc.err, existing: map[string]interface{}{"data": map[string]interface{}{"b.crt": kept}}}
		_, err := Run(context.Background(), cfg, c, refused)
		if !errors.Is(err, ops.ErrTransient) || !strings.Contains(err.Error(), tc.says) || strings.Contains(err.Error(), "the network registry:") != (tc.says != "") {
			t.Errorf("%s: err %v", name, err)
		}
		if len(c.applies) != 2 || c.applies[1].obj.Data["b.crt"] != kept || len(c.applies[1].obj.Data) != 2 || len(c.gets) != 2 {
			t.Errorf("%s: applies %+v, gets %v; want the kept authority written and one read of the registry", name, c.applies, c.gets)
		}
	}
}

func TestParse(t *testing.T) {
	cfg, err := Parse(nil, io.Discard)
	if err != nil || cfg.CAFile != "/etc/openbao-listener-tls/ca.crt" || cfg.Namespace != "openbao" || cfg.ReflectTo != nil || cfg.Peers != nil {
		t.Fatalf("defaults %+v %v", cfg, err)
	}
	cfg, err = Parse([]string{"--reflect-to", "keycloak,chargeback", "--peers", "fsn,nbg1", "--domain", "t01.omani.works", "--namespace", "bao"}, io.Discard)
	if err != nil || strings.Join(cfg.ReflectTo, " ") != "keycloak chargeback" || strings.Join(cfg.Peers, " ") != "fsn nbg1" || cfg.Domain != "t01.omani.works" || cfg.Namespace != "bao" {
		t.Fatalf("parsed %+v %v", cfg, err)
	}
	if cfg, err = Parse([]string{"--domain", "t01.omani.works"}, io.Discard); err != nil || cfg.Peers != nil {
		t.Fatalf("a domain without peers: %+v %v", cfg, err)
	}
	for _, args := range [][]string{
		{"--reflect-to", ".*"},
		{"--reflect-to", "[a-z]"},
		{"--reflect-to", "keycloak,,chargeback"},
		{"--reflect-to", "Keycloak"},
		{"--peers", "fsn"},
		{"--peers", "fsn", "--domain", "localhost"},
		{"--peers", "fsn,"},
		{"--namespace", "Open_Bao"},
		{"--unknown"},
		{"extra"},
	} {
		if _, err := Parse(args, io.Discard); err == nil {
			t.Fatalf("Parse(%v) accepted", args)
		}
	}
}

func TestMainOutsideAPod(t *testing.T) {
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	if _, err := Main(context.Background(), []string{"--reflect-to", ".*"}, io.Discard); err == nil || !strings.Contains(err.Error(), "not a DNS label") {
		t.Fatalf("err %v; want the flag refused", err)
	}
	if _, err := Main(context.Background(), nil, io.Discard); err == nil || !strings.Contains(err.Error(), "runs in a Pod of the region's cluster") {
		t.Fatalf("err %v; want the cluster missing", err)
	}
}

func TestSystemRootsRefusesAServerTheyDidNotSign(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "x") }))
	defer srv.Close()
	_, err := SystemRoots(5*time.Second)(context.Background(), srv.URL)
	var unknown x509.UnknownAuthorityError
	if !errors.As(err, &unknown) {
		t.Fatalf("err %v; want the server refused as signed by an unknown authority", err)
	}
}

func TestFetcherReadsOnlyAnAnswer200(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/missing" {
			http.NotFound(w, r)
			return
		}
		_, _ = io.WriteString(w, strings.Repeat("a", maxBody+10))
	}))
	defer srv.Close()
	f := fetcher(srv.Client())
	body, err := f(context.Background(), srv.URL+"/pem")
	if err != nil || len(body) != maxBody {
		t.Fatalf("read %d bytes, %v; want %d", len(body), err, maxBody)
	}
	if _, err := f(context.Background(), srv.URL+"/missing"); err == nil || !strings.Contains(err.Error(), "HTTP 404") {
		t.Fatalf("err %v; want HTTP 404", err)
	}
	if _, err := f(context.Background(), "https://bad host/"); err == nil {
		t.Fatal("a URL with a space was read")
	}
}
