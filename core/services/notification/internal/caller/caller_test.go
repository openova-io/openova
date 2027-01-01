package caller

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/openova-io/openova/core/services/shared/tokenreview"
)

const (
	publicURL = "https://notify.example.org"
	subject   = "system:serviceaccount:catalyst-system:catalyst-api"
	admin     = "system:serviceaccount:catalyst-system:console"
)

type fixed struct{ now time.Time }

func (f *fixed) Now() time.Time { return f.now }

func start() *fixed { return &fixed{now: time.Unix(1_800_000_000, 0).UTC()} }

// signer is the key of one cluster of a child.
type signer struct {
	method  jwt.SigningMethod
	private any
	kid     string
	key     Key
}

func ecSigner(t *testing.T, cluster, kid string) signer {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	b32 := make([]byte, 32)
	x := encode(k.X.FillBytes(b32))
	y := encode(k.Y.FillBytes(b32))
	jwk := fmt.Sprintf(`{"kty":"EC","crv":"P-256","kid":%q,"use":"sig","alg":"ES256","x":%q,"y":%q}`, kid, x, y)
	return signer{jwt.SigningMethodES256, k, kid, Key{Cluster: cluster, JWK: json.RawMessage(jwk)}}
}

func rsaSigner(t *testing.T, cluster, kid string) signer {
	t.Helper()
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	jwk := fmt.Sprintf(`{"kty":"RSA","kid":%q,"use":"sig","alg":"RS256","n":%q,"e":"AQAB"}`, kid, encode(k.N.Bytes()))
	return signer{jwt.SigningMethodRS256, k, kid, Key{Cluster: cluster, JWK: json.RawMessage(jwk)}}
}

// claims are those of a good token for the child id.
func claims(c *fixed, id string) jwt.MapClaims {
	return jwt.MapClaims{
		"iss": "https://kubernetes.default.svc", "sub": subject, "aud": []string{publicURL + "/callers/" + id},
		"iat": c.now.Unix(), "nbf": c.now.Unix(), "exp": c.now.Add(10 * time.Minute).Unix(),
	}
}

func (s signer) sign(t *testing.T, c jwt.MapClaims) string {
	t.Helper()
	token := jwt.NewWithClaims(s.method, c)
	token.Header["kid"] = s.kid
	out, err := token.SignedString(s.private)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// memory is a Registry for the tests that need no database.
type memory struct {
	Registry
	set map[string]Registration
	err error
}

func (m memory) Get(_ context.Context, id string) (Registration, error) {
	r, ok := m.set[id]
	if m.err == nil && !ok {
		return r, ErrNotFound
	}
	return r, m.err
}

// cluster is this Sovereign's API server: it knows tokens by their text.
type cluster struct {
	users map[string]string
	err   error
	calls int
}

func (c *cluster) Review(_ context.Context, token string) (string, error) {
	c.calls++
	if c.err != nil {
		return "", c.err
	}
	if u, ok := c.users[token]; ok {
		return u, nil
	}
	return "", tokenreview.ErrTokenRejected
}

// inside is a token of this Sovereign: only its audience is ever read here.
func inside(name string) string {
	return "h." + encode([]byte(`{"aud":["notification"],"sub":"claimed-by-the-token"}`)) + "." + name
}

// product is a token of a service account as Kubernetes writes it.
func product(namespace, name, uid, signature string) string {
	return "h." + encode([]byte(`{"aud":["notification"],"kubernetes.io":{"namespace":"`+namespace+`","serviceaccount":{"name":"`+name+`","uid":"`+uid+`"}}}`)) + "." + signature
}

// Two Organizations of one name, one after the other: the same id, and another
// account behind it. A claim about another account than the review named, or a
// token that the review refuses, names none.
func TestAnAccountIsMoreThanItsName(t *testing.T) {
	const web = "system:serviceaccount:acme:web"
	first, later, odd := product("acme", "web", "uid-1", "a"), product("acme", "web", "uid-2", "b"), product("other", "web", "uid-3", "c")
	tokens := NewTokens(config(), &cluster{users: map[string]string{first: web, later: web, odd: web}}, memory{}, start())
	for token, account := range map[string]string{first: "uid-1", later: "uid-2", odd: ""} {
		got, err := tokens.Authenticate(context.Background(), token)
		if err != nil || got.ID != "organization/acme/web" || got.Account != account {
			t.Errorf("%+v, %v, want the account %q", got, err, account)
		}
	}
	wantErr(t, tokens, product("acme", "web", "uid-1", "forged"), ErrUnauthenticated)
}

func config() Config {
	return Config{PublicURL: publicURL, AdminSubjects: []string{admin}, OfferOutside: true}
}

func registered(s ...signer) Registration {
	r := Registration{DisplayName: "Example", Subject: subject}
	for _, one := range s {
		r.Keys = append(r.Keys, one.key)
	}
	return r
}

func wantErr(t *testing.T, a Authenticator, token string, want error) {
	t.Helper()
	c, err := a.Authenticate(context.Background(), token)
	if !errors.Is(err, want) {
		t.Errorf("err = %v, want %v", err, want)
	}
	if c != (Caller{}) {
		t.Errorf("a refusal named the caller %+v", c)
	}
	for _, part := range strings.Split(token, ".") {
		if err != nil && len(part) > 8 && strings.Contains(err.Error(), part) {
			t.Error("the error holds a part of the token")
		}
	}
}

func TestKeyOfAnotherCallerIsRefused(t *testing.T) {
	c := start()
	a, b := ecSigner(t, "one", "same-kid"), ecSigner(t, "one", "same-kid")
	children := memory{set: map[string]Registration{"child-a": registered(a), "child-b": registered(b)}}
	review := &cluster{}
	tokens := NewTokens(config(), review, children, c)

	got, err := tokens.Authenticate(context.Background(), a.sign(t, claims(c, "child-a")))
	if err != nil || got != (Caller{ID: "child-a", Kind: Sovereign, DisplayName: "Example"}) {
		t.Fatalf("child A with its own audience: %+v, %v", got, err)
	}
	wantErr(t, tokens, a.sign(t, claims(c, "child-b")), ErrUnauthenticated)
	if review.calls != 0 {
		t.Error("a child's token was sent to this Sovereign's API server")
	}
}

func TestTokenChecks(t *testing.T) {
	c := start()
	ec, rs, stranger := ecSigner(t, "one", "ec"), rsaSigner(t, "two", "rs"), ecSigner(t, "one", "unknown")
	children := memory{set: map[string]Registration{
		"child":   registered(ec, rs),
		"no-keys": registered(),
		"no-sub":  {DisplayName: "Example", Keys: []Key{ec.key}},
	}}
	tokens := NewTokens(config(), &cluster{}, children, c)
	for _, s := range []signer{ec, rs} {
		if _, err := tokens.Authenticate(context.Background(), s.sign(t, claims(c, "child"))); err != nil {
			t.Fatalf("a good %s token: %v", s.method.Alg(), err)
		}
	}

	with := func(name string, value any) jwt.MapClaims {
		m := claims(c, "child")
		if value == nil {
			delete(m, name)
		} else {
			m[name] = value
		}
		return m
	}
	der, err := x509.MarshalPKIXPublicKey(&rs.private.(*rsa.PrivateKey).PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	public := pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})
	good := ec.sign(t, claims(c, "child"))
	parts := strings.Split(good, ".")
	swapped := strings.Split(ec.sign(t, with("jti", "x")), ".")
	for name, token := range map[string]string{
		"expired":               ec.sign(t, with("exp", c.now.Add(-time.Minute).Unix())),
		"no expiry":             ec.sign(t, with("exp", nil)),
		"not yet valid":         ec.sign(t, with("nbf", c.now.Add(time.Minute).Unix())),
		"issued in the future":  ec.sign(t, with("iat", c.now.Add(time.Minute).Unix())),
		"none":                  signer{jwt.SigningMethodNone, jwt.UnsafeAllowNoneSignatureType, "ec", Key{}}.sign(t, claims(c, "child")),
		"HS256, public key PEM": signer{jwt.SigningMethodHS256, public, "rs", Key{}}.sign(t, claims(c, "child")),
		"HS256, public key DER": signer{jwt.SigningMethodHS256, der, "rs", Key{}}.sign(t, claims(c, "child")),
		"PS256":                 signer{jwt.SigningMethodPS256, rs.private, "rs", Key{}}.sign(t, claims(c, "child")),
		"wrong subject":         ec.sign(t, with("sub", "system:serviceaccount:default:default")),
		"no subject":            ec.sign(t, with("sub", nil)),
		"audience elsewhere":    ec.sign(t, with("aud", "https://other.example.org/callers/child")),
		"audience without id":   ec.sign(t, with("aud", publicURL+"/callers/")),
		"audience, longer id":   ec.sign(t, with("aud", publicURL+"/callers/child/x")),
		"two audiences":         ec.sign(t, with("aud", []string{publicURL + "/callers/child", "notification"})),
		"unknown caller":        ec.sign(t, claims(c, "nobody")),
		"unknown kid":           stranger.sign(t, claims(c, "child")),
		"no kid":                signer{ec.method, ec.private, "", Key{}}.sign(t, claims(c, "child")),
		"kid of another key":    signer{ec.method, ec.private, "rs", Key{}}.sign(t, claims(c, "child")),
		"no keys":               ec.sign(t, claims(c, "no-keys")),
		"no subject registered": ec.sign(t, claims(c, "no-sub")),
		"changed payload":       swapped[0] + "." + swapped[1] + "." + parts[2],
		"no signature":          parts[0] + "." + parts[1] + ".",
		"no token":              "",
		"dots":                  strings.Repeat(".", 1000),
		"too long":              good + strings.Repeat("A", maxToken),
	} {
		t.Run(name, func(t *testing.T) { wantErr(t, tokens, token, ErrUnauthenticated) })
	}
}

func TestModeParentServesNoChild(t *testing.T) {
	c := start()
	s := ecSigner(t, "one", "k")
	cfg := config()
	cfg.OfferOutside = false
	tokens := NewTokens(cfg, &cluster{}, memory{set: map[string]Registration{"child": registered(s)}}, c)
	wantErr(t, tokens, s.sign(t, claims(c, "child")), ErrUnauthenticated)
}

func TestOrganizationFromNamespace(t *testing.T) {
	review := &cluster{users: map[string]string{
		inside("org"):     "system:serviceaccount:acme:web",
		inside("other"):   "system:serviceaccount:acme:shop",
		inside("service"): "system:serviceaccount:org-services:billing",
		inside("admin"):   admin,
		inside("person"):  "somebody@example.org",
		inside("node"):    "system:node:one",
	}}
	tokens := NewTokens(config(), review, memory{}, start())
	for name, want := range map[string]Caller{
		"org":     {ID: "organization/acme/web", Kind: Organization, DisplayName: "acme"},
		"other":   {ID: "organization/acme/shop", Kind: Organization, DisplayName: "acme"},
		"service": {ID: "service/org-services/billing", Kind: Service, DisplayName: "billing"},
		"admin":   {ID: "service/catalyst-system/console", Kind: Service, DisplayName: "console", Admin: true},
	} {
		if got, err := tokens.Authenticate(context.Background(), inside(name)); err != nil || got != want {
			t.Errorf("%s: %+v, %v, want %+v", name, got, err, want)
		}
	}
	wantErr(t, tokens, inside("person"), ErrForbidden)
	wantErr(t, tokens, inside("node"), ErrForbidden)
	wantErr(t, tokens, inside("rejected"), ErrUnauthenticated)
}

// An outage is no refusal: the caller must be able to tell them apart.
func TestOutageIsNoRefusal(t *testing.T) {
	c := start()
	away := errors.New("away")
	s := ecSigner(t, "one", "k")
	tokens := NewTokens(config(), &cluster{err: away}, memory{err: away}, c)
	wantErr(t, tokens, inside("org"), away)
	wantErr(t, tokens, s.sign(t, claims(c, "child")), away)
}

func TestParseJWK(t *testing.T) {
	good := string(ecSigner(t, "one", "k").key.JWK)
	short := encode([]byte(strings.Repeat("\xff", 1024/8)))
	for name, jwk := range map[string]string{
		"nothing":          ``,
		"no kid":           strings.Replace(good, `"kid":"k"`, `"kid":""`, 1),
		"private part":     strings.Replace(good, `{`, `{"d":"AQ",`, 1),
		"for encryption":   strings.Replace(good, `"sig"`, `"enc"`, 1),
		"other curve":      strings.Replace(good, `P-256`, `P-384`, 1),
		"not on the curve": `{"kty":"EC","crv":"P-256","kid":"k","x":"AQ","y":"AQ"}`,
		"symmetric":        `{"kty":"oct","kid":"k","k":"AQ"}`,
		"RSA 1024":         fmt.Sprintf(`{"kty":"RSA","kid":"k","n":%q,"e":"AQAB"}`, short),
	} {
		if _, err := parseJWK(json.RawMessage(jwk)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// The example of RFC 7638, section 3.1.
	k, err := parseJWK(json.RawMessage(`{"kty":"RSA","kid":"2011-04-29","alg":"RS256","e":"AQAB","n":"0vx7agoebGcQSuuPiLJXZptN9nndrQmbXEps2aiAFbWhM78LhWx4cbbfAAtVT86zwu1RK7aPFFxuhDR1L6tSoc_BJECPebWKRXjBZCiFV4n3oknjhMstn64tZ_2W-5JsGY4Hc5n9yBXArwl93lqt7_RN5w6Cf0h4QyQ5v-65YGjQR0_FDW2QvzqY368QQMicAtaSqzs8KJZgnYb9c7d0zgdAZHzu6qMQvRL5hajrn1n91CbOpbISD08qNLyrdkt-bFTWhAI4vMQFh6WeZu0fM4lFd2NcRwr3XPksINHaQ-G_xBniIqbw0Ls1jF44-csFCur-kEgU8awapJzKnqDKgw"}`))
	if err != nil || encode(k.thumbprint) != "NzbLsXh8uDCcd-6MNwXF4W_7noWXFZAfHkxZsRGC9Xs" {
		t.Errorf("RFC 7638 example: thumbprint %s, %v", encode(k.thumbprint), err)
	}
}

func TestRoutesRefuse(t *testing.T) {
	c := start()
	s := ecSigner(t, "one", "k")
	review := &cluster{users: map[string]string{inside("org"): "system:serviceaccount:acme:web", inside("admin"): admin}}
	tokens := NewTokens(config(), review, memory{set: map[string]Registration{"child": registered(s)}}, c)
	mux := http.NewServeMux()
	Routes(mux, tokens, memory{}) // a write would panic: nothing below may reach one
	child := s.sign(t, claims(c, "child"))
	for name, x := range map[string]struct {
		method, path, token, body string
		status                    int
		code                      string
	}{
		"no token":             {"PUT", "/v1/callers/child", "", "{}", 401, "unauthenticated"},
		"an Organization":      {"PUT", "/v1/callers/child", inside("org"), "{}", 403, "forbidden"},
		"a child registers":    {"PUT", "/v1/callers/child", child, "{}", 403, "forbidden"},
		"a child removes":      {"DELETE", "/v1/callers/other", child, "", 403, "forbidden"},
		"an admin rotates":     {"PUT", "/v1/caller/keys", inside("admin"), "{}", 403, "forbidden"},
		"an unknown field":     {"PUT", "/v1/callers/child", inside("admin"), `{"suspnded":true}`, 422, "invalid-registration"},
		"a caller in the body": {"PUT", "/v1/caller/keys", child, `{"id":"other","keys":[]}`, 422, "invalid-registration"},
		"a body too large":     {"PUT", "/v1/caller/keys", child, `{"keys":[` + strings.Repeat(" ", maxBody) + `]}`, 422, "invalid-registration"},
	} {
		t.Run(name, func(t *testing.T) {
			w := send(mux, x.method, x.path, x.token, x.body)
			var body refusal
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || w.Code != x.status || body.Error != x.code {
				t.Errorf("%d %q (%v), want %d %q", w.Code, body.Error, err, x.status, x.code)
			}
		})
	}
}

func send(h http.Handler, method, path, token, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}
