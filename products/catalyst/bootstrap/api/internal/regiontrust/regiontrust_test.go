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
	"math/big"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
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
	ca        string
	peerCA    map[string]string // nil = the ConfigMap is not made yet
	rootPEM   string            // "" = the store holds no root
	root      *x509.Certificate
	rootKey   *ecdsa.PrivateKey
	keys      map[string]*ecdsa.PrivateKey
	issuer    map[string]*x509.Certificate
	sealed    bool
	noRole    bool
	calls     []string
}

func newRegion(t *testing.T, id string, peers ...string) *region {
	r := &region{t: t, id: id, peers: peers, peerCA: map[string]string{}, keys: map[string]*ecdsa.PrivateKey{}, issuer: map[string]*x509.Certificate{}}
	r.ca, _, _ = authority(t, id+" listener")
	return r
}

func (r *region) client() kubernetes.Interface {
	srv := httptest.NewServer(r)
	r.t.Cleanup(srv.Close)
	c, err := kubernetes.NewForConfig(&rest.Config{Host: srv.URL, ContentConfig: rest.ContentConfig{ContentType: "application/json"}})
	if err != nil {
		r.t.Fatal(err)
	}
	return c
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

func (r *region) configMap(name string, data map[string]string) obj {
	return obj{"kind": "ConfigMap", "apiVersion": "v1", "metadata": obj{"name": name, "namespace": "openbao"}, "data": data}
}

func (r *region) ServeHTTP(w http.ResponseWriter, q *http.Request) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, q.Method+" "+q.URL.Path)
	raw, _ := io.ReadAll(q.Body)
	const core, proxy = "/api/v1/namespaces/openbao/", "/api/v1/namespaces/openbao/services/https:openbao:8202/proxy/v1/"
	absent := obj{"kind": "Status", "apiVersion": "v1", "status": "Failure", "reason": "NotFound", "code": 404}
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
		reply(w, 200, r.configMap("openbao-listener-ca", map[string]string{"ca.crt": r.ca}))
	case p == core+"configmaps/openbao-listener-peer-ca" && r.peerCA != nil:
		if q.Method == http.MethodPut {
			var cm struct{ Data map[string]string }
			if err := json.Unmarshal(raw, &cm); err != nil {
				r.t.Error(err)
			}
			r.peerCA = cm.Data
		}
		reply(w, 200, r.configMap("openbao-listener-peer-ca", r.peerCA))
	case p == "/apis/batch/v1/namespaces/openbao/jobs":
		items := []obj{}
		if r.jobDomain != "" {
			env := []obj{}
			for k, v := range map[string]string{"PRIMARY_ADDR": "https://bao-one." + r.jobDomain, "DOMAIN": r.jobDomain, "REGION": r.jobRegion, "INTERMEDIATE_TTL": "8760h", "BAO_K8S_AUTH_PATH": "kubernetes", "BAO_ROLE": "pki-bootstrap"} {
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
		if r.issuer[mount] == nil {
			reply(w, 404, obj{"errors": []string{}})
			return
		}
		reply(w, 200, obj{"data": obj{"keys": []string{"one"}}})
	case "pki-root/ca/pem":
		if r.rootPEM == "" {
			w.WriteHeader(204)
			return
		}
		_, _ = w.Write([]byte(r.rootPEM))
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
		b, _ := pem.Decode([]byte(str("certificate")))
		cert, err := x509.ParseCertificate(b.Bytes)
		if err != nil || r.keys[mount] == nil || !r.keys[mount].PublicKey.Equal(cert.PublicKey) {
			reply(w, 400, obj{"errors": []string{"the certificate is of no key held here"}})
			return
		}
		r.issuer[mount] = cert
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
	var warned []string
	x := Exchange{DeploymentID: "dep", Primary: Region{Key: "primary", Client: primary.client()}, CallTimeout: 5 * time.Second,
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Emit: func(level, message string) {
			if level != "info" {
				warned = append(warned, message)
			}
		}}
	for _, f := range followers {
		x.Followers = append(x.Followers, Region{Key: "f-" + f.id, Client: f.client()})
	}
	x.Run(context.Background())
	return warned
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
		})
	}
}

func TestEachRegionGetsOnlyTheListenerAuthoritiesItLacks(t *testing.T) {
	one, two := pair(t)
	one.peers = []string{"three", "two"}
	three := newRegion(t, "three", "one", "two")
	three.peerCA = nil // its CronJob has not made the ConfigMap
	one.peerCA = map[string]string{"three.crt": "fetched\n", "ca.crt": one.ca + "fetched\n"}
	if w := pass(one, two, three); len(w) != 0 {
		t.Fatalf("warnings %v", w)
	}
	if one.peerCA["three.crt"] != "fetched\n" || one.peerCA["two.crt"] != two.ca || one.peerCA["ca.crt"] != one.ca+"fetched\n"+two.ca {
		t.Errorf("primary region: %v", one.peerCA)
	}
	if two.peerCA["one.crt"] != one.ca || two.peerCA["three.crt"] != "" || two.peerCA["ca.crt"] != two.ca+one.ca {
		t.Errorf("follower region: %v", two.peerCA)
	}
	if three.made("PUT") != 0 || three.made("POST /api/v1/namespaces/openbao/configmaps") != 0 {
		t.Error("the ConfigMap of the third region was written")
	}
	pass(one, two, three)
	if one.made("PUT") != 1 || two.made("PUT") != 1 {
		t.Error("a bundle that lacks nothing was written again")
	}
}

func TestAClientWithoutARestClientIsAnError(t *testing.T) {
	s := store{Exchange{CallTimeout: time.Second}, fake.NewSimpleClientset()}
	if _, err := s.hasIssuer(context.Background(), "pki"); err == nil {
		t.Error("no error")
	}
}
