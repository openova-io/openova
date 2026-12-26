package regiontrust

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"io"
	"log/slog"
	"maps"
	"math/big"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/lifecycle"
)

const domain = "pair.example"

func authority(t *testing.T, name string) (string, *x509.Certificate, *ecdsa.PrivateKey) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: name}, NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, key.Public(), key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})), cert, key
}

// region is an API server with the OpenBao of one region behind its proxy.
type region struct {
	t         *testing.T
	mu        sync.Mutex
	id        string
	peers     []string
	jobDomain string // "" = no Job waits
	jobRegion string
	jobEnv    map[string]string // what the Job states otherwise than the chart
	ca        string
	registry  map[string]string // the network registry; nil = not delivered yet
	rootPEM   string            // "" = the store holds no root
	root      *x509.Certificate
	rootKey   *ecdsa.PrivateKey
	keys      map[string]*ecdsa.PrivateKey
	issuer    map[string]*x509.Certificate
	chain     map[string]string // what set-signed carried behind the certificate
	sealed    bool
	noRole    bool
	listener  bool // pki/ holds the listener's certificate, which has no key there
	calls     []string
}

func newRegion(t *testing.T, id string, peers ...string) *region {
	r := &region{t: t, id: id, peers: peers, registry: map[string]string{lifecycle.NetworkRegistryKey: "{}"}, keys: map[string]*ecdsa.PrivateKey{}, issuer: map[string]*x509.Certificate{}, chain: map[string]string{}}
	r.ca, _, _ = authority(t, id+" listener")
	return r
}

// cluster is the region as the parent reaches it.
func (r *region) cluster(key string) Region {
	srv := httptest.NewServer(r)
	r.t.Cleanup(srv.Close)
	// The parent's clients carry a request timeout; client-go then adds the
	// parameter "timeout" to every URL, also to one the API server proxies.
	cfg := &rest.Config{Host: srv.URL, Timeout: 30 * time.Second, ContentConfig: rest.ContentConfig{ContentType: "application/json"}}
	c, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		r.t.Fatal(err)
	}
	return Region{Key: key, Client: c, Dynamic: func() (dynamic.Interface, error) { return dynamic.NewForConfig(cfg) }}
}

// authorities is what the region's registry says of its peers.
func (r *region) authorities() map[string]string {
	r.mu.Lock()
	defer r.mu.Unlock()
	got := map[string]string{}
	if raw := r.registry[lifecycle.PeerAuthoritiesKey]; raw != "" {
		if err := json.Unmarshal([]byte(raw), &got); err != nil {
			r.t.Error(err)
		}
	}
	return got
}

func (r *region) made(sub string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, c := range r.calls {
		if strings.Contains(c, sub) {
			n++
		}
	}
	return n
}

func reply(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

type obj = map[string]any

func configMap(namespace, name string, data map[string]string) obj {
	return obj{"kind": "ConfigMap", "apiVersion": "v1", "metadata": obj{"name": name, "namespace": namespace, "uid": name}, "data": data}
}

func (r *region) ServeHTTP(w http.ResponseWriter, q *http.Request) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, q.Method+" "+q.URL.Path)
	raw, _ := io.ReadAll(q.Body)
	const core, proxy = "/api/v1/namespaces/openbao/", "/api/v1/namespaces/openbao/services/https:openbao:8202/proxy/v1/"
	absent := obj{"kind": "Status", "apiVersion": "v1", "status": "Failure", "reason": "NotFound", "message": q.URL.Path + " not found", "code": 404}
	switch p := q.URL.Path; {
	case strings.HasPrefix(p, proxy):
		r.openbao(w, q, strings.TrimPrefix(p, proxy), raw)
	case p == core+"services":
		items := []obj{}
		add := func(component, id string) {
			items = append(items, obj{"metadata": obj{"name": component + "-" + id, "labels": obj{componentLabel: component, regionLabel: id}}})
		}
		if r.id != "" {
			add(ownService, r.id)
		}
		for _, id := range r.peers {
			add(peerService, id)
		}
		reply(w, 200, obj{"kind": "ServiceList", "apiVersion": "v1", "items": items})
	case p == core+"configmaps/openbao-listener-ca":
		reply(w, 200, configMap("openbao", "openbao-listener-ca", map[string]string{"ca.crt": r.ca}))
	case p == "/api/v1/namespaces/flux-system/configmaps/sovereign-network-registry" && r.registry != nil:
		if q.Method == http.MethodPatch {
			var cm struct{ Data map[string]string }
			if err := json.Unmarshal(raw, &cm); err != nil {
				r.t.Error(err)
			}
			maps.Copy(r.registry, cm.Data)
		}
		reply(w, 200, configMap("flux-system", "sovereign-network-registry", r.registry))
	case p == "/apis/batch/v1/namespaces/openbao/jobs":
		items := []obj{}
		if r.jobDomain != "" {
			stated := map[string]string{"PRIMARY_ADDR": "https://bao-one." + r.jobDomain, "DOMAIN": r.jobDomain, "REGION": r.jobRegion, "INTERMEDIATE_TTL": "8760h", "BAO_K8S_AUTH_PATH": "kubernetes", "BAO_ROLE": "pki-bootstrap"}
			maps.Copy(stated, r.jobEnv)
			env := []obj{}
			for k, v := range stated {
				env = append(env, obj{"name": k, "value": v})
			}
			items = append(items, obj{"metadata": obj{"name": "openbao-pki-bootstrap-1"}, "spec": obj{"template": obj{"spec": obj{"containers": []obj{{"name": "bootstrap", "env": env}}}}}})
		}
		reply(w, 200, obj{"kind": "JobList", "apiVersion": "batch/v1", "items": items})
	case p == core+"serviceaccounts/openbao-pki-bootstrap/token":
		var tr struct{ Spec struct{ Audiences []string } }
		if err := json.Unmarshal(raw, &tr); err != nil || !slices.Equal(tr.Spec.Audiences, []string{"openbao"}) {
			r.t.Errorf("a token asked for audiences %v (%v)", tr.Spec.Audiences, err)
		}
		reply(w, 201, obj{"kind": "TokenRequest", "apiVersion": "authentication.k8s.io/v1", "status": obj{"token": "sa-" + r.id}})
	default:
		reply(w, 404, absent)
	}
}

func (r *region) openbao(w http.ResponseWriter, q *http.Request, path string, raw []byte) {
	if r.sealed {
		reply(w, 503, obj{"errors": []string{"Vault is sealed"}})
		return
	}
	in := map[string]any{}
	_ = json.Unmarshal(raw, &in)
	str := func(k string) string { s, _ := in[k].(string); return s }
	mount, _, _ := strings.Cut(path, "/")
	if q.Method == http.MethodPost && path != "auth/kubernetes/login" && q.Header.Get("X-Vault-Token") != "token-"+r.id {
		reply(w, 403, obj{"errors": []string{"permission denied"}})
		return
	}
	switch path {
	case "pki/issuers", "pki-partner/issuers":
		if q.URL.Query().Get("list") != "true" {
			r.t.Error("the issuers are read without the list parameter")
		}
		// As OpenBao 2.7.2 answers: an empty list is a 404, but a 200 without
		// keys as soon as the answer carries a warning.
		info := obj{}
		if r.issuer[mount] != nil {
			info["one"] = obj{"key_id": "key-one", "is_default": true}
		}
		if r.listener && mount == "pki" {
			info["two"] = obj{"key_id": "", "is_default": false}
		}
		var warnings []string
		if q.URL.Query().Has("timeout") {
			warnings = []string{"Endpoint ignored these unrecognized parameters: [timeout]"}
		}
		switch {
		case len(info) > 0:
			reply(w, 200, obj{"data": obj{"keys": slices.Sorted(maps.Keys(info)), "key_info": info}, "warnings": warnings})
		case warnings != nil:
			reply(w, 200, obj{"data": obj{}, "warnings": warnings})
		default:
			reply(w, 404, obj{"errors": []string{}})
		}
	case "pki-root/ca/pem":
		if r.rootPEM == "" {
			w.WriteHeader(204)
			return
		}
		_, _ = w.Write([]byte(r.rootPEM))
	case "pki/ca/pem":
		if r.issuer["pki"] == nil {
			w.WriteHeader(204)
			return
		}
		_ = pem.Encode(w, &pem.Block{Type: "CERTIFICATE", Bytes: r.issuer["pki"].Raw})
	case "auth/kubernetes/login":
		if r.noRole || str("jwt") != "sa-"+r.id || str("role") != "pki-bootstrap" {
			reply(w, 400, obj{"errors": []string{"invalid role name"}})
			return
		}
		reply(w, 200, obj{"auth": obj{"client_token": "token-" + r.id}})
	case "pki/intermediate/generate/internal", "pki-partner/intermediate/generate/internal":
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			r.t.Error(err)
		}
		r.keys[mount] = key
		der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{Subject: pkix.Name{CommonName: str("common_name")}}, key)
		if err != nil {
			r.t.Error(err)
		}
		reply(w, 200, obj{"data": obj{"csr": string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der}))}})
	case "pki-root/root/sign-intermediate":
		b, _ := pem.Decode([]byte(str("csr")))
		csr, err := x509.ParseCertificateRequest(b.Bytes)
		if err != nil || str("ttl") != "8760h" {
			r.t.Errorf("a request the root cannot sign: %v, lifetime %q", err, str("ttl"))
		}
		tpl := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: str("common_name")}, NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true}
		der, err := x509.CreateCertificate(rand.Reader, tpl, r.root, csr.PublicKey, r.rootKey)
		if err != nil {
			r.t.Error(err)
		}
		reply(w, 200, obj{"data": obj{"certificate": string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))}})
	case "pki/intermediate/set-signed", "pki-partner/intermediate/set-signed":
		b, rest := pem.Decode([]byte(str("certificate")))
		cert, err := x509.ParseCertificate(b.Bytes)
		if err != nil || r.keys[mount] == nil || !r.keys[mount].PublicKey.Equal(cert.PublicKey) {
			reply(w, 400, obj{"errors": []string{"the certificate is of no key held here"}})
			return
		}
		r.issuer[mount], r.chain[mount] = cert, strings.TrimSpace(string(rest))
		reply(w, 200, obj{"data": obj{}})
	case "auth/token/revoke-self":
		w.WriteHeader(204)
	default:
		reply(w, 404, obj{"errors": []string{"no handler for route"}})
	}
}

// pair is a primary region "one" that holds the root and a follower "two"
// whose Job waits, neither with any DNS name.
func pair(t *testing.T) (*region, *region) {
	one, two := newRegion(t, "one", "two"), newRegion(t, "two", "one")
	one.rootPEM, one.root, one.rootKey = authority(t, domain+" root")
	two.jobDomain, two.jobRegion = domain, "two"
	return one, two
}

// pass runs one exchange and returns the warnings it emitted.
func pass(primary *region, followers ...*region) []string {
	warned, _ := logged(primary, followers...)
	return warned
}

// logged is pass with the lines the exchange logged.
func logged(primary *region, followers ...*region) ([]string, string) {
	var warned []string
	var lines strings.Builder
	x := Exchange{DeploymentID: "dep", Primary: primary.cluster("primary"), CallTimeout: 5 * time.Second,
		Log: slog.New(slog.NewTextHandler(&lines, nil)), Emit: func(level, message string) {
			if level != "info" {
				warned = append(warned, message)
			}
		}}
	for _, f := range followers {
		x.Followers = append(x.Followers, f.cluster("f-"+f.id))
	}
	x.Run(context.Background())
	return warned, lines.String()
}

// The first pass of a new installation: both mounts of the follower are empty,
// its Job waits and no registry is delivered yet.
func TestEmptyMountsAreSignedBeforeTheRegistryExists(t *testing.T) {
	for name, listener := range map[string]bool{"empty": false, "only a certificate without its key": true} {
		t.Run(name, func(t *testing.T) {
			one, two := pair(t)
			one.registry, two.registry, two.listener = nil, nil, listener
			warned, lines := logged(one, two)
			if len(warned) != 0 {
				t.Errorf("warnings %v", warned)
			}
			if two.issuer["pki"] == nil || two.issuer["pki-partner"] == nil {
				t.Errorf("not signed; the log says:\n%s", lines)
			}
			if strings.Contains(lines, "vouch for") || !strings.Contains(lines, "sovereign-network-registry not found") {
				t.Errorf("want the missing registry alone, the log says:\n%s", lines)
			}
		})
	}
}

// A region that is left as it is says why, and a settled one says nothing.
func TestThePassSaysWhatItWaitsFor(t *testing.T) {
	for name, c := range map[string]struct {
		set  func(one, two *region)
		want []string
	}{
		"no Job asks": {func(_, two *region) { two.jobDomain = "" },
			[]string{"no Job of the region asks for an authority", "no vouched listener authority of region [two]"}},
		"no listener authority yet": {func(one, _ *region) { one.ca = "" },
			[]string{"no vouched listener authority of region [one]"}},
	} {
		t.Run(name, func(t *testing.T) {
			one, two := pair(t)
			c.set(one, two)
			warned, lines := logged(one, two)
			if len(warned) != 0 {
				t.Errorf("warnings %v", warned)
			}
			for _, w := range c.want {
				if !strings.Contains(lines, w) {
					t.Errorf("%q is not said, the log says:\n%s", w, lines)
				}
			}
		})
	}
	one, two := pair(t)
	pass(one, two)
	two.jobDomain = ""
	if _, lines := logged(one, two); lines != "" {
		t.Errorf("a settled pair still logs:\n%s", lines)
	}
}

func TestAFollowerWithoutAnyNameGetsItsAuthoritySigned(t *testing.T) {
	one, two := pair(t)
	if w := pass(one, two); len(w) != 0 {
		t.Fatalf("warnings %v", w)
	}
	for mount, name := range map[string]string{"pki": domain + " two intermediate", "pki-partner": domain + " two partner intermediate"} {
		c := two.issuer[mount]
		if c == nil {
			t.Fatalf("%s/ holds no issuer", mount)
		}
		if err := c.CheckSignatureFrom(one.root); err != nil || c.Subject.CommonName != name {
			t.Errorf("%s/ holds %q, signature by the root: %v", mount, c.Subject.CommonName, err)
		}
		// The regions trust one another by the root, so pki/ carries it; pki-partner/ stays alone.
		want := ""
		if mount == "pki" {
			want = strings.TrimSpace(one.rootPEM)
		}
		if two.chain[mount] != want {
			t.Errorf("%s/ carries %q behind its certificate, want %q", mount, two.chain[mount], want)
		}
	}
	if one.made("revoke-self") != 1 || two.made("revoke-self") != 1 {
		t.Error("a token was left behind")
	}
	pass(one, two)
	if n := two.made("generate"); n != 2 {
		t.Errorf("%d requests after a second pass, want the 2 of the first", n)
	}
}

// What the installation still brings is no warning and leaves no key behind.
func TestAnUnfinishedRegionIsLeftToTheNextPass(t *testing.T) {
	for name, set := range map[string]func(one, two *region){
		"the primary holds no root":          func(one, _ *region) { one.rootPEM = "" },
		"the primary binds no role":          func(one, _ *region) { one.noRole = true },
		"the primary's store is sealed":      func(one, _ *region) { one.sealed = true },
		"the primary renders no region":      func(one, _ *region) { one.id = "" },
		"the follower's store is sealed":     func(_, two *region) { two.sealed = true },
		"the follower binds no role":         func(_, two *region) { two.noRole = true },
		"the follower's Job is not made yet": func(_, two *region) { two.jobDomain = "" },
	} {
		t.Run(name, func(t *testing.T) {
			one, two := pair(t)
			set(one, two)
			if w := pass(one, two); len(w) != 0 {
				t.Errorf("warnings %v", w)
			}
			if two.made("generate") != 0 || one.made("sign-intermediate") != 0 {
				t.Error("a request was made")
			}
			if len(one.authorities()) != 0 || len(two.authorities()["two"]) != 0 {
				t.Error("the authority of a region that is not agreed on was delivered")
			}
		})
	}
}

func TestANameIsNotSignedForAnotherRegion(t *testing.T) {
	for name, set := range map[string]func(one, two *region){
		"the Job asks for another region":        func(_, two *region) { two.jobRegion = "three" },
		"the primary does not know the follower": func(one, _ *region) { one.peers = []string{"three"} },
		"the root is of another domain":          func(_, two *region) { two.jobDomain = "other.example" },
		"the follower says it is the primary":    func(_, two *region) { two.id, two.jobRegion = "one", "one" },
	} {
		t.Run(name, func(t *testing.T) {
			one, two := pair(t)
			set(one, two)
			if w := pass(one, two); len(w) != 1 || !strings.Contains(w[0], "refused") {
				t.Errorf("warnings %v, want one refusal", w)
			}
			if two.made("generate") != 0 || one.made("sign-intermediate") != 0 {
				t.Error("a request was made")
			}
			if len(one.authorities()) != 0 || len(two.authorities()["two"]) != 0 {
				t.Error("the authority of a region that is not agreed on was delivered")
			}
		})
	}
}

// Neither region has a public name here, so what the registry carries is all a
// region can know of its peer's store.
func TestEachRegionsRegistryGetsTheAuthoritiesOfItsPeers(t *testing.T) {
	one, two := pair(t)
	if w := pass(one, two); len(w) != 0 {
		t.Fatalf("warnings %v", w)
	}
	if got := one.authorities(); !maps.Equal(got, map[string]string{"two": two.ca}) {
		t.Errorf("primary region: %v", got)
	}
	if got := two.authorities(); !maps.Equal(got, map[string]string{"one": one.ca}) {
		t.Errorf("follower region: %v", got)
	}
	for _, r := range []*region{one, two} {
		if r.registry[lifecycle.NetworkRegistryKey] != "{}" {
			t.Errorf("region %s: the document changed", r.id)
		}
		if r.made("configmaps/openbao-listener-peer-ca") != 0 {
			t.Errorf("region %s: the parent touched the bundle the region's CronJob owns", r.id)
		}
	}
	pass(one, two)
	if one.made("PATCH") != 1 || two.made("PATCH") != 1 {
		t.Error("a registry that lacks nothing was written again")
	}
}

func TestARegionGetsOnlyItsOwnPeers(t *testing.T) {
	one, two := pair(t)
	one.peers = []string{"three", "two"}
	three := newRegion(t, "three", "one", "two")
	three.jobDomain, three.jobRegion = domain, "three"
	three.registry = nil // not delivered yet: made by the document's delivery only
	if w := pass(one, two, three); len(w) != 0 {
		t.Fatalf("warnings %v", w)
	}
	if got := one.authorities(); !maps.Equal(got, map[string]string{"two": two.ca, "three": three.ca}) {
		t.Errorf("primary region: %v", got)
	}
	if got := two.authorities(); !maps.Equal(got, map[string]string{"one": one.ca}) {
		t.Errorf("a region got the authority of one it does not list: %v", got)
	}
	if three.made("PATCH") != 0 {
		t.Error("a registry without its document was made")
	}
}

// A region whose authority another root signed is no region of this Sovereign,
// even with a name the primary knows and no Job that asks for anything.
func TestAnAuthorityOfAnotherRootIsNotDelivered(t *testing.T) {
	one, two := pair(t)
	if w := pass(one, two); len(w) != 0 {
		t.Fatalf("warnings %v", w)
	}
	delete(one.registry, lifecycle.PeerAuthoritiesKey)
	two.jobDomain = "" // the Job ended
	_, two.issuer["pki"], _ = authority(t, domain+" two intermediate")
	if w := pass(one, two); len(w) != 1 || !strings.Contains(w[0], "refused") {
		t.Errorf("warnings %v, want one refusal", w)
	}
	if got := one.authorities(); len(got) != 0 {
		t.Errorf("delivered %v", got)
	}
}

// What the primary signs, and the login it signs with, is not the follower's to
// choose: a Job that states another lifetime or login gets no signature.
func TestAFollowerDoesNotChooseTheLifetimeOrTheLogin(t *testing.T) {
	for name, set := range map[string]struct{ key, value string }{
		"a lifetime of ten years": {"INTERMEDIATE_TTL", "87600h"},
		"another login path":      {"BAO_K8S_AUTH_PATH", "other"},
		"another role":            {"BAO_ROLE", "openbao-config-admin"},
	} {
		t.Run(name, func(t *testing.T) {
			one, two := pair(t)
			two.jobEnv = map[string]string{set.key: set.value}
			if w := pass(one, two); len(w) != 1 || !strings.Contains(w[0], "refused") || !strings.Contains(w[0], set.value) {
				t.Errorf("warnings %v, want one refusal that names %q", w, set.value)
			}
			if one.made("POST") != 0 || two.made("POST") != 0 {
				t.Error("a login or a request was made")
			}
			if len(one.authorities()) != 0 {
				t.Error("the authority of a refused region was delivered")
			}
		})
	}
}

// The primary's root also signs what is no region's authority of this name: the
// signature alone does not say which region an authority is of.
func TestAnAuthorityOfAnotherNameIsNotDelivered(t *testing.T) {
	for _, name := range []string{domain + " three intermediate", domain + " two partner intermediate", "other.example two intermediate"} {
		t.Run(name, func(t *testing.T) {
			one, two := pair(t)
			two.jobDomain = "" // the Job ended
			_, own, key := authority(t, name)
			der, err := x509.CreateCertificate(rand.Reader, own, one.root, key.Public(), one.rootKey)
			if err != nil {
				t.Fatal(err)
			}
			if two.issuer["pki"], err = x509.ParseCertificate(der); err != nil {
				t.Fatal(err)
			}
			if w := pass(one, two); len(w) != 1 || !strings.Contains(w[0], "refused") || !strings.Contains(w[0], name) {
				t.Errorf("warnings %v, want one refusal that names %q", w, name)
			}
			if got := one.authorities(); len(got) != 0 {
				t.Errorf("delivered %v", got)
			}
		})
	}
}

func TestARegionWithoutAClientForItsRegistryIsAWarning(t *testing.T) {
	one, two := pair(t)
	var warned []string
	p, f := one.cluster("primary"), two.cluster("f-two")
	p.Dynamic = nil
	Exchange{DeploymentID: "dep", Primary: p, Followers: []Region{f}, CallTimeout: 5 * time.Second, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Emit: func(level, message string) {
			if level != "info" {
				warned = append(warned, message)
			}
		}}.Run(context.Background())
	if len(warned) != 1 || !strings.Contains(warned[0], "no client") {
		t.Errorf("warnings %v", warned)
	}
}

func TestAClientWithoutARestClientIsAnError(t *testing.T) {
	s := store{Exchange{CallTimeout: time.Second}, fake.NewSimpleClientset()}
	if _, err := s.hasIssuer(context.Background(), "pki"); err == nil {
		t.Error("no error")
	}
}
