package handler

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/notifycallers"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

func registerCaller(h *Handler, id string, admin bool) *httptest.ResponseRecorder {
	router := chi.NewRouter()
	router.Post("/api/v1/deployments/{id}/notification-caller", RegisterNotificationCaller(h))
	r := httptest.NewRequest(http.MethodPost, "/api/v1/deployments/"+id+"/notification-caller", nil)
	if admin {
		r = withAdmin(r)
	}
	w := httptest.NewRecorder()
	router.ServeHTTP(w, r)
	return w
}

func TestRegisterAnExistingChild(t *testing.T) {
	status := http.StatusNoContent
	stub := startNoticeStub(t, func(_ int, w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) })
	withNotifySeams(t, nil)
	dir := t.TempDir()
	h := &Handler{log: silentLogger(), kubeconfigsDir: dir}
	if err := os.WriteFile(filepath.Join(dir, "d1.yaml"), []byte(validKubeconfigYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	for id, state := range map[string]string{"d1": "ready", "d2": "ready", "d3": "wiped"} {
		h.deployments.Store(id, &Deployment{ID: id, Status: state, Request: provisioner.Request{SovereignFQDN: id + ".example.org"}})
	}

	if w := registerCaller(h, "d1", false); w.Code != http.StatusForbidden {
		t.Errorf("without the admin role: %d", w.Code)
	}
	if w := registerCaller(h, "none", true); w.Code != http.StatusNotFound {
		t.Errorf("an unknown deployment: %d", w.Code)
	}
	if n := len(stub.requests()); n != 0 {
		t.Fatalf("%d registrations before a permitted call", n)
	}
	if w := registerCaller(h, "d1", true); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"clusters":["primary"]`) {
		t.Errorf("an existing child: %d %s", w.Code, w.Body.String())
	}
	if got := registered(t, stub.requests()[0]); got != "primary=d1.yaml" {
		t.Errorf("registered %q", got)
	}
	if w := registerCaller(h, "d2", true); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "PUT /v1/callers/d2") {
		t.Errorf("without a kubeconfig: %d %s", w.Code, w.Body.String())
	}
	if w := registerCaller(h, "d3", true); w.Code != http.StatusConflict {
		t.Errorf("a wiped child: %d", w.Code)
	}
	status = http.StatusServiceUnavailable
	if w := registerCaller(h, "d1", true); w.Code != http.StatusBadGateway {
		t.Errorf("the service does not answer: %d", w.Code)
	}
	t.Setenv(notifycallers.EnvURL, "")
	if w := registerCaller(h, "d1", true); w.Code != http.StatusServiceUnavailable {
		t.Errorf("no service here: %d", w.Code)
	}
}

func TestWipeRemovesTheCaller(t *testing.T) {
	for name, fails := range map[string]int{"taken": 0, "the service fails for long": 12} {
		t.Run(name, func(t *testing.T) {
			stub := startNoticeStub(t, func(n int, w http.ResponseWriter, _ *http.Request) {
				if n <= fails {
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				w.WriteHeader(http.StatusNoContent)
			})
			withNotifySeams(t, nil)
			// The helper waits until the wipe is done, whatever the service says.
			runStub5193Wipe(t, "notifywipe", &providers.WipeResult{TofuDestroyed: true, VerifiedZeroOrphans: true, KindsRead: []string{"servers"}, ProviderPurge: map[string][]string{}})
			waitForNotify(t, "the caller is removed", func() bool { return len(stub.requests()) == fails+1 })
			if r := stub.requests()[0]; r.method != http.MethodDelete || r.path != "/v1/callers/notifywipe" {
				t.Errorf("called %s %s", r.method, r.path)
			}
		})
	}
}

// TestWipeDuringARegistration: a wipe that begins while the keys are on their
// way does not leave the caller behind.
func TestWipeDuringARegistration(t *testing.T) {
	dir := t.TempDir()
	h := &Handler{log: silentLogger(), kubeconfigsDir: dir}
	if err := os.WriteFile(filepath.Join(dir, "d1.yaml"), []byte(validKubeconfigYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	dep := &Deployment{ID: "d1", Status: "ready"}
	h.deployments.Store("d1", dep)
	stub := startNoticeStub(t, func(_ int, w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			dep.mu.Lock()
			dep.Status = "wiping"
			dep.mu.Unlock()
			notifyRegistrar(h).Remove("d1") // as the wipe does
		}
		w.WriteHeader(http.StatusNoContent)
	})
	withNotifySeams(t, nil)
	if _, err := notifyRegistrar(h).Put(context.Background(), notifyChild(h, dep)); err != nil {
		t.Errorf("err = %v", err)
	}
	if _, err := notifyRegistrar(h).Put(context.Background(), notifyChild(h, dep)); !errors.Is(err, notifycallers.ErrGone) {
		t.Errorf("after the wipe began: err = %v", err)
	}
	waitForNotify(t, "the caller is removed after its registration", func() bool {
		seen := stub.requests()
		return len(seen) == 2 && seen[1].method == http.MethodDelete
	})
}
