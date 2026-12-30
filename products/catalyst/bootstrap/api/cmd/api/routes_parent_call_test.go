package main

import (
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	kfake "k8s.io/client-go/kubernetes/fake"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/handler"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/handoverjwt"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/openbao"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/released"
)

const (
	parentCallFQDN  = "child.example.test"
	kubeconfigRoute = "/api/v1/sovereign/secondary-kubeconfig"
)

// parentCallRoutes are the four calls the parent makes at hand-over, each
// with the purpose its token names (spelled out: it is a wire value) and a body
// its handler accepts.
var parentCallRoutes = []struct{ path, purpose, body string }{
	{"/api/v1/handover/tofu-archive", "handover-tofu-archive",
		`{"deploymentId":"dep-1","sovereignFqdn":"` + parentCallFQDN + `","capturedAt":"2026-12-01T00:00:00Z","files":{"terraform.tfstate":"e30="}}`},
	{"/api/v1/internal/deployments/import", "handover-deployments-import",
		`{"id":"dep-1","status":"ready","request":{"sovereignFQDN":"` + parentCallFQDN + `"}}`},
	{"/api/v1/internal/jobs/import", "handover-jobs-import",
		`{"deploymentId":"dep-1","sovereignFqdn":"` + parentCallFQDN + `","jobs":[{"id":"dep-1:install-cilium","deploymentId":"dep-1","jobName":"install-cilium","appId":"cilium","status":"pending","dependsOn":[]}],"executions":[]}`},
	{kubeconfigRoute, "handover-secondary-kubeconfig",
		`{"deploymentId":"dep-1","regionKey":"region-b-1","kubeconfigYaml":"x"}`},
}

// sovereign is a Sovereign's API behind its real router, with real stores.
type sovereign struct {
	router http.Handler
	root   string // the deployment and job stores
	seals  atomic.Int32
	// status is the status document of the cutover, which the release writes.
	status *corev1.ConfigMap
	down   atomic.Bool // the cluster does not answer
	log    logLines    // what the process writes
	start  func()      // starts the process again on the same stores
}

func newSovereign(t *testing.T, parentJWK []byte) *sovereign {
	t.Helper()
	s := &sovereign{root: t.TempDir(), status: &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: "catalyst", Name: "self-sovereign-cutover-status"},
		Data:       map[string]string{"custodyHolder": ""},
	}}
	keyFile := filepath.Join(t.TempDir(), "public.jwk")
	if err := os.WriteFile(keyFile, parentJWK, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CATALYST_HANDOVER_JWT_PUBLIC_PATH", keyFile)
	t.Setenv("CATALYST_OTECH_FQDN", parentCallFQDN)
	t.Setenv("SOVEREIGN_FQDN", parentCallFQDN)
	t.Setenv("CATALYST_DEPLOYMENTS_DIR", filepath.Join(s.root, "deployments"))
	t.Setenv("CATALYST_EXECUTIONS_DIR", filepath.Join(s.root, "executions"))
	t.Setenv("CATALYST_KUBECONFIGS_DIR", filepath.Join(s.root, "kubeconfigs"))

	bao := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.seals.Add(1)
		if r.Method == http.MethodGet { // the store is empty
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(bao.Close)
	c := openbao.New(bao.URL, "test-token")
	c.HTTP = bao.Client()

	s.start = func() {
		d := goldenDeps()
		d.log = s.log.logger()
		d.h = handler.New(d.log)
		d.h.SetOpenBao(c)
		d.parentGate = released.From(func() (kubernetes.Interface, error) {
			if s.down.Load() {
				return nil, errors.New("the cluster does not answer")
			}
			return kfake.NewSimpleClientset(s.status), nil
		})
		s.router = buildRouter(d)
	}
	s.start()
	return s
}

// written lists what the Sovereign holds: its files, and one line per call to
// the secret store.
func (s *sovereign) written(t *testing.T) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(s.root, func(path string, e fs.DirEntry, err error) error {
		if err == nil && !e.IsDir() {
			out = append(out, strings.TrimPrefix(path, s.root))
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	for range s.seals.Load() {
		out = append(out, "secret store")
	}
	return out
}

func (s *sovereign) post(path, body, token string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	s.router.ServeHTTP(w, r)
	return w
}

func newParentSigner(t *testing.T) (*handoverjwt.Signer, []byte) {
	t.Helper()
	priv, pub, err := handoverjwt.GenerateKeypair()
	if err != nil {
		t.Fatal(err)
	}
	s, err := handoverjwt.New(priv, "https://parent.example.test", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	return s, pub
}

func callToken(t *testing.T, s *handoverjwt.Signer, audience, purpose string, expires time.Duration) string {
	t.Helper()
	token, err := s.SignCustomClaims(jwt.MapClaims{
		"aud": audience, "purpose": purpose, "exp": time.Now().Add(expires).Unix(),
	})
	if err != nil {
		t.Fatal(err)
	}
	return token
}

// TestParentCallsRefuseEveryoneElse: each of the four routes answers 401 and
// writes nothing unless the request carries the parent's token for this
// Sovereign and for this route.
func TestParentCallsRefuseEveryoneElse(t *testing.T) {
	parent, jwk := newParentSigner(t)
	stranger, _ := newParentSigner(t)
	for i, route := range parentCallRoutes {
		tokens := map[string]string{
			"no token":            "",
			"not a token":         "x",
			"wrong signer":        callToken(t, stranger, parentCallFQDN, route.purpose, time.Minute),
			"expired":             callToken(t, parent, parentCallFQDN, route.purpose, -time.Minute),
			"wrong audience":      callToken(t, parent, "other.example.test", route.purpose, time.Minute),
			"no purpose":          callToken(t, parent, parentCallFQDN, "", time.Minute),
			"token of next route": callToken(t, parent, parentCallFQDN, parentCallRoutes[(i+1)%len(parentCallRoutes)].purpose, time.Minute),
			"token of last route": callToken(t, parent, parentCallFQDN, parentCallRoutes[(i+len(parentCallRoutes)-1)%len(parentCallRoutes)].purpose, time.Minute),
		}
		for name, token := range tokens {
			t.Run(route.purpose+"/"+name, func(t *testing.T) {
				s := newSovereign(t, jwk)
				w := s.post(route.path, route.body, token)
				if w.Code != http.StatusUnauthorized {
					t.Errorf("status = %d, want 401; body=%s", w.Code, w.Body.String())
				}
				var answer map[string]string
				if err := json.Unmarshal(w.Body.Bytes(), &answer); err != nil || !strings.HasSuffix(answer["error"], "-parent-token") || answer["detail"] == "" {
					t.Errorf("not the API's error shape: %s", w.Body.String())
				}
				if got := s.written(t); len(got) != 0 {
					t.Errorf("a refused call wrote %v", got)
				}
			})
		}
	}
}

// TestParentCallsServeTheParent: with the parent's token each route does what
// it did before.
func TestParentCallsServeTheParent(t *testing.T) {
	parent, jwk := newParentSigner(t)
	for _, route := range parentCallRoutes {
		t.Run(route.purpose, func(t *testing.T) {
			s := newSovereign(t, jwk)
			w := s.post(route.path, route.body, callToken(t, parent, parentCallFQDN, route.purpose, time.Minute))
			if route.path == kubeconfigRoute { // the router under test has no cluster cache
				reachedKubeconfigHandler(t, w)
				return
			}
			if w.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200; body=%s", w.Code, w.Body.String())
			}
			if len(s.written(t)) == 0 {
				t.Error("an accepted call wrote nothing")
			}
		})
	}
}

// TestParentCallsEndWithTheRelease: after the release each route answers 401
// with the reason and writes nothing, also once the process has started again
// and also on an installation that an earlier version released (custodyHolder
// alone). While the release state cannot be read the call is refused too, with
// the 503 the parent repeats.
func TestParentCallsEndWithTheRelease(t *testing.T) {
	parent, jwk := newParentSigner(t)
	for _, route := range parentCallRoutes {
		for name, mark := range map[string][2]string{
			"access revoked":   {"release.access-revoke", "done"},
			"key renewed":      {"release.session-key-renew", "done"},
			"earlier version":  {"custodyHolder", "self"},
			"state unreadable": {},
		} {
			t.Run(route.purpose+"/"+name, func(t *testing.T) {
				s := newSovereign(t, jwk)
				want, code := http.StatusUnauthorized, "released-from-parent"
				if mark[0] == "" {
					s.down.Store(true)
					want, code = http.StatusServiceUnavailable, "release-state-unavailable"
				} else {
					s.status.Data[mark[0]] = mark[1]
				}
				for range 2 {
					w := s.post(route.path, route.body, callToken(t, parent, parentCallFQDN, route.purpose, time.Minute))
					var answer map[string]string
					if err := json.Unmarshal(w.Body.Bytes(), &answer); err != nil || w.Code != want || answer["error"] != code || answer["detail"] == "" {
						t.Fatalf("%d %s, want %d %s", w.Code, w.Body.String(), want, code)
					}
					if got := s.written(t); len(got) != 0 {
						t.Fatalf("a refused call wrote %v", got)
					}
					s.start()
				}
			})
		}
	}
}

// reachedKubeconfigHandler: the answer is the kubeconfig handler's own, which
// says that this process has no cluster cache.
func reachedKubeconfigHandler(t *testing.T, w *httptest.ResponseRecorder) {
	t.Helper()
	if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "k8scache-unavailable") {
		t.Fatalf("the request did not reach the handler: %d %s", w.Code, w.Body.String())
	}
}

// TestSecondaryKubeconfigOnAParent: on a parent the caller is a region's
// first-boot script with the bearer of its deployment, which the handler
// checks; the parent's own token is not asked for.
func TestSecondaryKubeconfigOnAParent(t *testing.T) {
	_, jwk := newParentSigner(t)
	s := newSovereign(t, jwk)
	t.Setenv("SOVEREIGN_FQDN", "")
	reachedKubeconfigHandler(t, s.post(kubeconfigRoute, "{}", "a-deployment-bearer"))
}
