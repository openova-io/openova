package crossregion

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	authnv1 "k8s.io/api/authentication/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	fakek8s "k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/kubeconfigrules"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/released"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/sacaller/sacallertest"
)

const stepAccount = "system:serviceaccount:catalyst:sovereign-ops"

// loginFixture is an API that keeps one kubeconfig for each of two further
// regions, both with the login "former-login".
type loginFixture struct {
	route     *LoginRoute
	files     map[string]string
	log       bytes.Buffer
	stored    []string
	published int
	fail      error // what Publish answers
}

func (f *loginFixture) Files() (map[string]string, error) { return f.files, nil }

func (f *loginFixture) Store(region, path string, doc []byte) error {
	f.stored = append(f.stored, region)
	return os.WriteFile(path, doc, 0o600)
}

func (f *loginFixture) Publish(context.Context) error {
	f.published++
	return f.fail
}

func loginDocument(token string) string {
	return "apiVersion: v1\nkind: Config\nclusters:\n- name: k\n  cluster: {server: 'https://peer.example.test:6443'}\ncontexts:\n- name: c\n  context: {cluster: k, user: u}\ncurrent-context: c\nusers:\n- name: u\n  user: {token: " + token + "}\n"
}

func newLoginFixture(t *testing.T, user string) *loginFixture {
	t.Helper()
	t.Setenv("SOVEREIGN_FQDN", "site.example")
	t.Setenv("CATALYST_CUTOVER_NAMESPACE", "")
	f := &loginFixture{files: map[string]string{}}
	for _, region := range []string{"r2", "r3"} {
		f.files[region] = filepath.Join(t.TempDir(), "d-"+region+".yaml")
		if err := os.WriteFile(f.files[region], []byte(loginDocument("former-login")), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	core := fakek8s.NewClientset()
	core.PrependReactor("create", "tokenreviews", func(a clienttesting.Action) (bool, k8sruntime.Object, error) {
		out := a.(clienttesting.CreateAction).GetObject().(*authnv1.TokenReview).DeepCopy()
		out.Status = authnv1.TokenReviewStatus{Authenticated: user != "", User: authnv1.UserInfo{Username: user}}
		return true, out, nil
	})
	f.route = &LoginRoute{Kept: f, Clients: func() (kubernetes.Interface, error) { return core, nil }, Log: textLog(&f.log),
		probe: func(context.Context, []byte) error { return nil }}
	return f
}

func (f *loginFixture) call(t *testing.T, bearer, body string) (int, string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/internal/region-logins/renew", strings.NewReader(body))
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	rec := httptest.NewRecorder()
	f.route.HandleRenew(rec, req)
	for _, said := range []string{rec.Body.String(), f.log.String()} {
		if strings.Contains(said, "new-login") || strings.Contains(said, "former-login") {
			t.Fatalf("a login is in what the route says: %s", said)
		}
	}
	return rec.Code, rec.Body.String()
}

func (f *loginFixture) token(t *testing.T, region string) string {
	t.Helper()
	raw, err := os.ReadFile(f.files[region])
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := kubeconfigrules.RESTConfig(raw)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Host != "https://peer.example.test:6443" {
		t.Fatalf("region %s is at %s", region, cfg.Host)
	}
	return cfg.BearerToken
}

const bothLogins = `{"logins":{"r2":"new-login-2","r3":"new-login-3"}}`

// TestTheRegionsAreReadWithTheirNewLogins: each stored kubeconfig carries the
// login of its own region and keeps its address; a repeat stores nothing and
// publishes again.
func TestTheRegionsAreReadWithTheirNewLogins(t *testing.T) {
	f := newLoginFixture(t, stepAccount)
	for n, changed := range [][]string{{"r2", "r3"}, {}} {
		code, body := f.call(t, "step", bothLogins)
		var got Renewed
		if err := json.Unmarshal([]byte(body), &got); err != nil || code != http.StatusOK {
			t.Fatalf("call %d: HTTP %d %s", n+1, code, body)
		}
		if want := (Renewed{Regions: []string{"r2", "r3"}, Changed: changed}); !reflect.DeepEqual(got, want) {
			t.Fatalf("call %d: %+v, want %+v", n+1, got, want)
		}
		if f.token(t, "r2") != "new-login-2" || f.token(t, "r3") != "new-login-3" {
			t.Fatalf("call %d: a kubeconfig does not carry its login", n+1)
		}
	}
	if len(f.stored) != 2 || f.published != 2 {
		t.Fatalf("stored %v, published %d times", f.stored, f.published)
	}
}

// TestNoKubeconfigChangesUntilEveryRegionIsReached: the last region refuses its
// new login, so the first one keeps its kubeconfig too.
func TestNoKubeconfigChangesUntilEveryRegionIsReached(t *testing.T) {
	f := newLoginFixture(t, stepAccount)
	f.route.probe = func(_ context.Context, doc []byte) error {
		if bytes.Contains(doc, []byte("new-login-3")) {
			return errors.New("Unauthorized")
		}
		return nil
	}
	code, body := f.call(t, "step", bothLogins)
	if code != http.StatusBadGateway || !strings.Contains(body, "region-not-reached") || !strings.Contains(body, "region r3") {
		t.Fatalf("HTTP %d %s", code, body)
	}
	if len(f.stored) != 0 || f.published != 0 || f.token(t, "r2") != "former-login" || f.token(t, "r3") != "former-login" {
		t.Fatalf("stored %v, published %d times", f.stored, f.published)
	}
}

// TestTheRouteTakesItsOwnToken: a token made for another service is refused.
func TestTheRouteTakesItsOwnToken(t *testing.T) {
	sacallertest.RouteTakesItsOwnToken(t, stepAccount, released.CallerAudience, http.StatusOK, http.StatusBadGateway,
		func(t *testing.T, review clienttesting.ReactionFunc) int {
			f := newLoginFixture(t, stepAccount)
			core := fakek8s.NewClientset()
			core.PrependReactor("create", "tokenreviews", review)
			f.route.Clients = func() (kubernetes.Interface, error) { return core, nil }
			code, _ := f.call(t, "step", bothLogins)
			return code
		})
}

// TestWhatTheLoginRouteRefuses: each refusal leaves every kubeconfig as it is.
func TestWhatTheLoginRouteRefuses(t *testing.T) {
	for name, tc := range map[string]struct {
		user, bearer, body string
		fqdn               string
		code               int
		want               string
	}{
		"no bearer":         {stepAccount, "", bothLogins, "site.example", 401, "missing-bearer"},
		"no Sovereign":      {stepAccount, "step", bothLogins, "", 503, "not-a-sovereign"},
		"a refused token":   {"", "step", bothLogins, "site.example", 502, "token-review-failed"},
		"another account":   {"system:serviceaccount:catalyst:other", "step", bothLogins, "site.example", 403, "unauthorized-sa"},
		"another namespace": {"system:serviceaccount:other:sovereign-ops", "step", bothLogins, "site.example", 403, "unauthorized-sa"},
		"no body":           {stepAccount, "step", "", "site.example", 400, "invalid-body"},
		"no login":          {stepAccount, "step", `{"logins":{}}`, "site.example", 400, "invalid-body"},
		"an empty login":    {stepAccount, "step", `{"logins":{"r2":" "}}`, "site.example", 500, "the login is empty"},
		"an unknown region": {stepAccount, "step", `{"logins":{"r2":"new-login-2","r9":"new-login-9"}}`, "site.example", 404, "unknown-region"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newLoginFixture(t, tc.user)
			t.Setenv("SOVEREIGN_FQDN", tc.fqdn)
			code, body := f.call(t, tc.bearer, tc.body)
			if code != tc.code || !strings.Contains(body, tc.want) {
				t.Fatalf("HTTP %d %s, want %d %s", code, body, tc.code, tc.want)
			}
			if len(f.stored) != 0 || f.token(t, "r2") != "former-login" {
				t.Fatalf("stored %v", f.stored)
			}
		})
	}
}

// TestALoginThatIsNotPublishedIsAnError: the step ends the former login only
// after the services have the new one.
func TestALoginThatIsNotPublishedIsAnError(t *testing.T) {
	f := newLoginFixture(t, stepAccount)
	f.fail = errors.New("the Secret is not written")
	if code, body := f.call(t, "step", bothLogins); code != http.StatusInternalServerError || !strings.Contains(body, "not-stored") {
		t.Fatalf("HTTP %d %s", code, body)
	}
}

// TestALoginProvesItselfAtItsRegion: the region is asked with the new login for
// the account of that login.
func TestALoginProvesItselfAtItsRegion(t *testing.T) {
	region := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path != "/api/v1/namespaces/kube-system/serviceaccounts/region-peer" || r.Header.Get("Authorization") != "Bearer new-login-2" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"Unauthorized","code":401}`))
			return
		}
		_, _ = w.Write([]byte(`{"kind":"ServiceAccount","apiVersion":"v1","metadata":{"name":"region-peer","namespace":"kube-system"}}`))
	}))
	defer region.Close()
	ca := base64.StdEncoding.EncodeToString(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: region.Certificate().Raw}))
	at := func(token string) []byte {
		return []byte(strings.ReplaceAll(loginDocument(token), "'https://peer.example.test:6443'", "'"+region.URL+"', certificate-authority-data: "+ca))
	}
	if err := probeLogin(context.Background(), at("new-login-2")); err != nil {
		t.Fatal(err)
	}
	if err := probeLogin(context.Background(), at("former-login")); !apierrors.IsUnauthorized(err) {
		t.Fatalf("a refused login: %v", err)
	}
}
