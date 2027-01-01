package sessionkey

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	authnv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	fakek8s "k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"

	"github.com/openova-io/openova/core/services/shared/sessions"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/handoverjwt"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/released"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/sacaller/sacallertest"
)

const (
	testIssuer = "https://console.site.example"
	testCaller = "system:serviceaccount:catalyst:sovereign-ops"
	parentKey  = `{"kty":"RSA","use":"sig","alg":"RS256","n":"cGFyZW50","e":"AQAB"}`
)

type fixture struct {
	signer  *handoverjwt.Signer
	keyPath string
	cluster *fakek8s.Clientset
	cfg     *auth.Config
	route   *Route
}

// newFixture is an API with a stored key, its session check and a cluster
// whose TokenReview resolves every token to user. injected is the value of
// public.jwk of the published Secret; "" is a cluster without the Secret.
func newFixture(t *testing.T, user, injected string) *fixture {
	t.Helper()
	t.Setenv("SOVEREIGN_FQDN", "site.example")
	t.Setenv(cutoverNamespaceEnv, "")
	for _, env := range []string{"NAMESPACE", "NAME", "KEY"} {
		t.Setenv("CATALYST_HANDOVER_PUBKEY_SECRET_"+env, "")
	}
	f := &fixture{keyPath: filepath.Join(t.TempDir(), "private.pem")}
	t.Setenv("CATALYST_HANDOVER_SIGNER_PATH", f.keyPath)
	var err error
	if f.signer, err = handoverjwt.LoadOrGenerate(f.keyPath, "", testIssuer, 0); err != nil {
		t.Fatal(err)
	}
	objects := []k8sruntime.Object{}
	if injected == "own" {
		own, err := f.signer.PublicJWK()
		if err != nil {
			t.Fatal(err)
		}
		injected = string(own)
	}
	if injected != "" {
		objects = append(objects, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Namespace: "catalyst-system", Name: "catalyst-handover-jwt-public"},
			Data:       map[string][]byte{"public.jwk": []byte(injected), signersKey: []byte(`{"keys":[{"n":"b2xk"}]}`)},
		})
	}
	f.cluster = fakek8s.NewClientset(objects...)
	f.cluster.PrependReactor("create", "tokenreviews", func(a clienttesting.Action) (bool, k8sruntime.Object, error) {
		out := a.(clienttesting.CreateAction).GetObject().(*authnv1.TokenReview).DeepCopy()
		out.Status = authnv1.TokenReviewStatus{Authenticated: user != "", User: authnv1.UserInfo{Username: user}}
		return true, out, nil
	})
	f.cfg = &auth.Config{LocalSigner: f.signer, LocalIssuer: testIssuer}
	f.route = New(f.signer, func() (kubernetes.Interface, error) { return f.cluster, nil }, patchSecret, func() *auth.Config { return f.cfg }, nil)
	return f
}

func (f *fixture) call(t *testing.T, bearer string) (int, Renewal, string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/internal/session-key/renew", nil)
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	rec := httptest.NewRecorder()
	f.route.HandleRenew(rec, req)
	var out struct {
		Renewal
		Error string `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return rec.Code, out.Renewal, out.Error
}

func (f *fixture) session(t *testing.T) string {
	t.Helper()
	now := time.Now()
	token, err := f.signer.SignCustomClaims(jwt.MapClaims{"iss": testIssuer, "sub": "a@b.example", "email": "a@b.example",
		"typ": sessions.TypSession, "jti": "j", "iat": now.Unix(), "exp": now.Add(8 * time.Hour).Unix()})
	if err != nil {
		t.Fatal(err)
	}
	return token
}

func (f *fixture) accepted(token string) bool {
	_, err := f.cfg.ValidateToken(context.Background(), token)
	return err == nil
}

// published returns the modulus of public.jwk and those of signers.jwks.
func (f *fixture) published(t *testing.T) (string, []string) {
	t.Helper()
	sec, err := f.cluster.CoreV1().Secrets("catalyst-system").Get(context.Background(), "catalyst-handover-jwt-public", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	type jwk struct{ N string }
	value := func(k string) []byte {
		if v, ok := sec.StringData[k]; ok { // the fake cluster does not fold stringData into data
			return []byte(v)
		}
		return sec.Data[k]
	}
	var one jwk
	var set struct{ Keys []jwk }
	if err := errors.Join(json.Unmarshal(value("public.jwk"), &one), json.Unmarshal(value(signersKey), &set)); err != nil {
		t.Fatal(err)
	}
	ns := []string{}
	for _, k := range set.Keys {
		ns = append(ns, k.N)
	}
	return one.N, ns
}

func (f *fixture) modulus(t *testing.T) string {
	t.Helper()
	b, err := f.signer.PublicJWK()
	if err != nil {
		t.Fatal(err)
	}
	var k struct{ N string }
	if err := json.Unmarshal(b, &k); err != nil {
		t.Fatal(err)
	}
	return k.N
}

func TestAnOlderSessionIsRefusedAfterTheRenewal(t *testing.T) {
	f := newFixture(t, testCaller, parentKey)
	first := f.session(t)
	before, err := os.ReadFile(f.keyPath)
	if err != nil {
		t.Fatal(err)
	}
	if !f.accepted(first) {
		t.Fatal("the session is refused before the renewal")
	}
	code, one, msg := f.call(t, "projected")
	if code != http.StatusOK {
		t.Fatalf("renew = %d %s", code, msg)
	}
	after, err := os.ReadFile(f.keyPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) == string(after) {
		t.Fatal("the stored key is the one from before")
	}
	if one.Key != f.signer.KeyID() || one.Replaced == one.Key {
		t.Fatalf("the answer names %s and %s, the key in use is %s", one.Replaced, one.Key, f.signer.KeyID())
	}
	if f.accepted(first) || f.accepted(one.Probe) || !one.ExpiresAt.After(time.Now()) {
		t.Fatal("a session signed before the renewal is accepted after it")
	}
	second := f.session(t)
	if !f.accepted(second) {
		t.Fatal("a new sign-in is refused")
	}

	code, two, msg := f.call(t, "projected")
	if code != http.StatusOK || two.Replaced != one.Key || f.accepted(first) || f.accepted(second) || !f.accepted(f.session(t)) {
		t.Fatalf("a second run = %d %s, %+v", code, msg, two)
	}
}

// TestTheRenewalMarksTheRelease: after it the parent is refused also when the
// status document of the cutover is a new one that says nothing.
func TestTheRenewalMarksTheRelease(t *testing.T) {
	f := newFixture(t, testCaller, parentKey)
	empty := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "catalyst", Name: "self-sovereign-cutover-status"}}
	if err := f.cluster.Tracker().Add(empty); err != nil {
		t.Fatal(err)
	}
	gate := released.From(func() (kubernetes.Interface, error) { return f.cluster, nil })
	if err := gate(context.Background()); err != nil {
		t.Fatalf("before the renewal: %v", err)
	}
	if code, _, msg := f.call(t, "projected"); code != http.StatusOK {
		t.Fatalf("renew = %d %s", code, msg)
	}
	if err := gate(context.Background()); !errors.Is(err, released.ErrReleased) {
		t.Fatalf("after the renewal: %v", err)
	}
}

func TestAMarkThatCannotBeWrittenKeepsThePresentKey(t *testing.T) {
	f := newFixture(t, testCaller, parentKey)
	t.Setenv("CATALYST_HANDOVER_SIGNER_PATH", filepath.Join(t.TempDir(), "absent", "private.pem"))
	id := f.signer.KeyID()
	if code, _, msg := f.call(t, "projected"); code != http.StatusInternalServerError || msg != "renewal-failed" || f.signer.KeyID() != id {
		t.Fatalf("renew = %d %s", code, msg)
	}
}

func TestThePublishedKeysHoldTheNewKeyAndNoReplacedOne(t *testing.T) {
	f := newFixture(t, testCaller, parentKey)
	for range 2 {
		if code, _, msg := f.call(t, "projected"); code != http.StatusOK {
			t.Fatalf("renew = %d %s", code, msg)
		}
		if one, set := f.published(t); one != "cGFyZW50" || len(set) != 1 || set[0] != f.modulus(t) {
			t.Fatalf("public.jwk %s, signers.jwks %v; the key in use is %s", one, set, f.modulus(t))
		}
	}

	f = newFixture(t, testCaller, "own") // a Sovereign that was born without a parent's key
	if code, _, msg := f.call(t, "projected"); code != http.StatusOK {
		t.Fatalf("renew = %d %s", code, msg)
	}
	if one, set := f.published(t); one != f.modulus(t) || len(set) != 1 || set[0] != one {
		t.Fatalf("public.jwk %s, signers.jwks %v; the key in use is %s", one, set, f.modulus(t))
	}

	f = newFixture(t, testCaller, "") // nothing is published
	if code, _, msg := f.call(t, "projected"); code != http.StatusOK {
		t.Fatalf("renew without the Secret = %d %s", code, msg)
	}
}

// TestTheServicesGetTheNewKey: a service that takes a session itself reads the
// session check from the published Secret; after the renewal it accepts what
// this process accepts and nothing of the replaced key.
func TestTheServicesGetTheNewKey(t *testing.T) {
	f := newFixture(t, testCaller, parentKey)
	old := f.session(t)
	if code, _, msg := f.call(t, "projected"); code != http.StatusOK {
		t.Fatalf("renew = %d %s", code, msg)
	}
	sec, err := f.cluster.CoreV1().Secrets("catalyst-system").Get(context.Background(), "catalyst-handover-jwt-public", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	service, err := sessions.NewVerifier([]byte(sec.StringData[sessions.DocumentKey]), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := service.Verify(context.Background(), old); err == nil {
		t.Error("a service accepts a session of the replaced key")
	}
	if err := service.Verify(context.Background(), f.session(t)); err != nil {
		t.Errorf("a service refuses a session of the new key: %v", err)
	}
}

func TestAFailedPublicationKeepsThePresentKey(t *testing.T) {
	f := newFixture(t, testCaller, parentKey)
	f.cluster.PrependReactor("patch", "secrets", func(clienttesting.Action) (bool, k8sruntime.Object, error) {
		return true, nil, errors.New("the API server is away")
	})
	id, held := f.signer.KeyID(), f.session(t)
	if code, _, msg := f.call(t, "projected"); code != http.StatusInternalServerError || msg != "renewal-failed" {
		t.Fatalf("renew = %d %s", code, msg)
	}
	if f.signer.KeyID() != id || !f.accepted(held) {
		t.Fatal("a failed renewal changed the key in use")
	}
}

// TestACheckThatKeepsTheReplacedKeyFailsTheRenewal: a session check that took
// a copy of the key at start is found by the renewal itself.
func TestACheckThatKeepsTheReplacedKeyFailsTheRenewal(t *testing.T) {
	f := newFixture(t, testCaller, parentKey)
	pub, id := f.signer.VerificationKey()
	f.cfg = &auth.Config{LocalPublicKey: pub, LocalKeyID: id, LocalIssuer: testIssuer}
	if code, _, msg := f.call(t, "projected"); code != http.StatusInternalServerError || msg != "renewal-failed" {
		t.Fatalf("renew = %d %s", code, msg)
	}
}

// TestTheRouteTakesItsOwnToken: a token made for another service is refused.
func TestTheRouteTakesItsOwnToken(t *testing.T) {
	sacallertest.RouteTakesItsOwnToken(t, testCaller, released.CallerAudience, http.StatusOK, http.StatusBadGateway,
		func(t *testing.T, review clienttesting.ReactionFunc) int {
			f := newFixture(t, testCaller, parentKey)
			f.cluster.PrependReactor("create", "tokenreviews", review)
			code, _, _ := f.call(t, "projected")
			return code
		})
}

func TestOnlyTheCutoverStepRenews(t *testing.T) {
	for _, c := range []struct {
		name, user, bearer string
		change             func(*fixture)
		code               int
		err                string
	}{
		{"no token", testCaller, "", nil, 401, "missing-bearer"},
		{"another account", "system:serviceaccount:catalyst:default", "x", nil, 403, "unauthorized-sa"},
		{"the account of another namespace", "system:serviceaccount:acme:sovereign-ops", "x", nil, 403, "unauthorized-sa"},
		{"a token the cluster refuses", "", "x", nil, 502, "token-review-failed"},
		{"no session check", testCaller, "x", func(f *fixture) { f.route.sessions = func() *auth.Config { return nil } }, 503, "session-check-unavailable"},
		{"no signer", testCaller, "x", func(f *fixture) { f.route.signer = nil }, 503, "signer-unavailable"},
		{"not a Sovereign", testCaller, "x", func(*fixture) { t.Setenv("SOVEREIGN_FQDN", "") }, 503, "not-a-sovereign"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t, c.user, parentKey)
			id := f.signer.KeyID()
			if c.change != nil {
				c.change(f)
			}
			if code, _, msg := f.call(t, c.bearer); code != c.code || msg != c.err {
				t.Fatalf("renew = %d %s, want %d %s", code, msg, c.code, c.err)
			}
			if f.signer.KeyID() != id {
				t.Fatal("a refused call changed the key")
			}
		})
	}
}

// patchSecret writes as cmd/api/main.go does (patchHandoverSecret).
func patchSecret(ctx context.Context, core kubernetes.Interface, patch []byte) error {
	ns, name, _ := Target()
	_, err := core.CoreV1().Secrets(ns).Patch(ctx, name, types.StrategicMergePatchType, patch, metav1.PatchOptions{})
	return err
}
