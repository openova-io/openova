package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/notifycallers"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

// withNotifySeams reads one key per kubeconfig file, named after the file, and
// makes the pauses short. The API is that of a Sovereign with an own
// notification service, not a caller of its parent's.
func withNotifySeams(t *testing.T, read func(path string) ([]byte, error)) {
	t.Helper()
	waitForRegistrations(t) // a removal of an earlier test reads what is set here
	prevKeys, prevDelay, prevOwn := notifyJWKS, notifycallers.RetryDelay, notifycallers.OwnService
	notifycallers.OwnService = func() *notifycallers.Client { return notifycallers.FromEnv(os.Getenv) }
	notifycallers.RetryDelay = func(int) time.Duration { return time.Millisecond }
	notifyJWKS = func(_ context.Context, _ *Handler, path string) ([]byte, error) {
		if read != nil {
			return read(path)
		}
		return keyDocument(path), nil
	}
	t.Cleanup(func() {
		waitForRegistrations(t)
		notifyJWKS, notifycallers.RetryDelay, notifycallers.OwnService = prevKeys, prevDelay, prevOwn
	})
}

func keyDocument(path string) []byte {
	return []byte(fmt.Sprintf(`{"keys":[{"kid":%q}]}`, filepath.Base(path)))
}

func waitForNotify(t *testing.T, what string, done func() bool) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); !done(); time.Sleep(2 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("not reached: %s", what)
		}
	}
}

func waitForRegistrations(t *testing.T) {
	t.Helper()
	waitForNotify(t, "the registration loops end", notifycallers.Idle)
}

// registered gives "cluster=kid" of each key in the newest registration.
func registered(t *testing.T, r noticeRequest) string {
	t.Helper()
	var reg notifycallers.Registration
	if err := json.Unmarshal(r.body, &reg); err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, key := range reg.Keys {
		var jwk struct {
			Kid string `json:"kid"`
		}
		if err := json.Unmarshal(key.JWK, &jwk); err != nil {
			t.Fatal(err)
		}
		out = append(out, key.Cluster+"="+jwk.Kid)
	}
	return strings.Join(out, " ")
}

func putKubeconfigOK(t *testing.T, h *Handler, id, bearer, region string) {
	t.Helper()
	r := putReq(t, id, bearer, []byte(validKubeconfigYAML))
	if region != "" {
		r.URL.RawQuery = "region=" + region
	}
	w := httptest.NewRecorder()
	h.PutKubeconfig(w, r)
	if w.Code != http.StatusNoContent {
		t.Fatalf("PUT of region %q: %d %s", region, w.Code, w.Body.String())
	}
}

func TestKubeconfigPutRegistersEachRegion(t *testing.T) {
	hold := make(chan struct{})
	release := sync.OnceFunc(func() { close(hold) })
	stub := startNoticeStub(t, func(n int, w http.ResponseWriter, _ *http.Request) {
		if n == 1 {
			<-hold
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	// After the stub's own cleanup, so before it: a test that fails early must
	// not leave the stub waiting for the call it holds.
	t.Cleanup(release)
	h, _, id, bearer := makePutFixture(t, "phase1-watching")
	setRegions(t, h, id, "region-a", "region-b")
	withNotifySeams(t, nil)

	// The service holds the first call; both PUTs are answered all the same,
	// and the call that then fails is repeated.
	putKubeconfigOK(t, h, id, bearer, "")
	waitForNotify(t, "the first registration", func() bool { return len(stub.requests()) == 1 })
	putKubeconfigOK(t, h, id, bearer, "region-b-1")
	release()
	waitForRegistrations(t)

	seen := stub.requests()
	if len(seen) < 2 {
		t.Fatalf("%d registrations, want a repeat", len(seen))
	}
	for _, r := range seen {
		if r.method != http.MethodPut || r.path != "/v1/callers/"+id {
			t.Errorf("called %s %s", r.method, r.path)
		}
	}
	if got, want := registered(t, seen[0]), "primary="+id+".yaml"; got != want {
		t.Errorf("first registration %q, want %q", got, want)
	}
	if got, want := registered(t, seen[len(seen)-1]), "primary="+id+".yaml region-b-1="+id+"-region-b-1.yaml"; got != want {
		t.Errorf("last registration %q, want %q", got, want)
	}
}

// TestSecondaryKubeconfigRenewsTheRegistration: a further region hands its
// kubeconfig in through a handler of its own, long after the first region's
// registration is done. It renews it, and a kubeconfig sent again does too.
func TestSecondaryKubeconfigRenewsTheRegistration(t *testing.T) {
	stub := startNoticeStub(t, noticeAnswer(http.StatusNoContent, ""))
	h, _, id, bearer := makePutFixture(t, "phase1-watching")
	setRegions(t, h, id, "region-a", "region-b")
	h.k8sCache = newK8sCacheForUnreachableClusters(t)
	t.Setenv("SOVEREIGN_FQDN", "")
	t.Setenv("CATALYST_K8SCACHE_KUBECONFIGS_DIR", h.kubeconfigsDir)
	withNotifySeams(t, nil)

	putKubeconfigOK(t, h, id, bearer, "")
	waitForRegistrations(t)
	seen := stub.requests()
	if len(seen) != 1 {
		t.Fatalf("%d registrations after the first region, want 1", len(seen))
	}
	if got, want := registered(t, seen[0]), "primary="+id+".yaml"; got != want {
		t.Fatalf("first registration %q, want %q", got, want)
	}

	// The machine's own address: the cache's first look at the cluster ends at once.
	local, _ := rewriteKubeconfigServerHost(secondaryKubeconfigFixture, "127.0.0.1")
	for _, arrival := range []string{"second region", "second region again"} {
		before := len(stub.requests())
		body, err := json.Marshal(map[string]string{
			"deploymentId": id, "regionKey": "region-b-1", "kubeconfigYaml": local,
		})
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest(http.MethodPost, "/api/v1/sovereign/secondary-kubeconfig", bytes.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+bearer)
		w := httptest.NewRecorder()
		h.HandleSovereignSecondaryKubeconfig(w, r)
		if w.Code != http.StatusCreated {
			t.Fatalf("%s: %d %s", arrival, w.Code, w.Body.String())
		}
		waitForRegistrations(t)

		seen = stub.requests()
		if len(seen) != before+1 {
			t.Fatalf("%s: %d registrations, want %d", arrival, len(seen), before+1)
		}
		if got, want := registered(t, seen[before]), "primary="+id+".yaml region-b-1="+id+"-region-b-1.yaml"; got != want {
			t.Errorf("%s: registration %q, want %q", arrival, got, want)
		}
	}
}

// TestAClusterStoredTwiceIsRegisteredOnce: a repeated call at first boot stores
// the first region a second time, under the region's own name. The service
// refuses a set that holds one key twice, so the cluster is named once and the
// further region is registered as well.
func TestAClusterStoredTwiceIsRegisteredOnce(t *testing.T) {
	var stub *noticeStub
	stub = startNoticeStub(t, func(n int, w http.ResponseWriter, _ *http.Request) {
		kids := map[string]bool{}
		for _, key := range strings.Fields(registered(t, stub.requests()[n-1])) {
			_, kid, _ := strings.Cut(key, "=")
			if kids[kid] {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			kids[kid] = true
		}
		w.WriteHeader(http.StatusNoContent)
	})
	h, _, id, bearer := makePutFixture(t, "phase1-watching")
	setRegions(t, h, id, "region-a", "region-b")
	h.k8sCache = newK8sCacheForUnreachableClusters(t)
	t.Setenv("SOVEREIGN_FQDN", "")
	t.Setenv("CATALYST_K8SCACHE_KUBECONFIGS_DIR", h.kubeconfigsDir)
	// Both files of the first region lead to one cluster, so to one key.
	withNotifySeams(t, func(path string) ([]byte, error) {
		return keyDocument(strings.Replace(path, "-region-a-0.yaml", ".yaml", 1)), nil
	})

	putKubeconfigOK(t, h, id, bearer, "")
	waitForRegistrations(t)
	// The machine's own address: the cache's first look at the cluster ends at once.
	local, _ := rewriteKubeconfigServerHost(secondaryKubeconfigFixture, "127.0.0.1")
	for _, step := range []struct{ region, want string }{
		{"region-a-0", "primary=" + id + ".yaml"},
		{"region-b-1", "primary=" + id + ".yaml region-b-1=" + id + "-region-b-1.yaml"},
	} {
		before := len(stub.requests())
		body, err := json.Marshal(map[string]string{
			"deploymentId": id, "regionKey": step.region, "kubeconfigYaml": local,
		})
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest(http.MethodPost, "/api/v1/sovereign/secondary-kubeconfig", bytes.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+bearer)
		w := httptest.NewRecorder()
		h.HandleSovereignSecondaryKubeconfig(w, r)
		if w.Code != http.StatusCreated {
			t.Fatalf("%s: %d %s", step.region, w.Code, w.Body.String())
		}
		waitForRegistrations(t)
		seen := stub.requests()
		if len(seen) != before+1 {
			t.Errorf("after %s: %d registrations, want 1: a refused one is repeated", step.region, len(seen)-before)
		}
		if got := registered(t, seen[len(seen)-1]); got != step.want {
			t.Errorf("after %s: registration %q, want %q", step.region, got, step.want)
		}
	}
}

// TestRegistrationNamesTheAccountThatCalls: a child with its own mail server
// calls with its API (ADR-0045), one in the mode parent with its notification
// service. The mode is the one the create stored.
func TestRegistrationNamesTheAccountThatCalls(t *testing.T) {
	for mode, want := range map[string]string{
		"":       "system:serviceaccount:catalyst-system:catalyst-api-cutover-driver",
		"local":  "system:serviceaccount:catalyst-system:catalyst-api-cutover-driver",
		"parent": "system:serviceaccount:notification:notification",
		"relay":  "system:serviceaccount:notification:notification",
	} {
		t.Run("mode "+mode, func(t *testing.T) {
			stub := startNoticeStub(t, noticeAnswer(http.StatusNoContent, ""))
			h, _, id, bearer := makePutFixture(t, "phase1-watching")
			withNotifySeams(t, nil)
			dep := setRegions(t, h, id)
			dep.mu.Lock()
			dep.Request.MailMode = mode
			dep.mu.Unlock()
			putKubeconfigOK(t, h, id, bearer, "")
			waitForRegistrations(t)
			seen := stub.requests()
			if len(seen) == 0 {
				t.Fatal("not registered")
			}
			var reg notifycallers.Registration
			if err := json.Unmarshal(seen[len(seen)-1].body, &reg); err != nil {
				t.Fatal(err)
			}
			if reg.Subject != want {
				t.Errorf("subject %q, want %q", reg.Subject, want)
			}
		})
	}
}

// TestACallerOfItsParentRegistersNobody: the address of such an API is its
// parent's service, which is not the one to hold this Sovereign's children.
func TestACallerOfItsParentRegistersNobody(t *testing.T) {
	stub := startNoticeStub(t, noticeAnswer(http.StatusNoContent, ""))
	h, _, id, bearer := makePutFixture(t, "phase1-watching")
	own := notifycallers.OwnService
	withNotifySeams(t, nil)
	notifycallers.OwnService = own
	if own() != nil {
		t.Error("a caller has an own service")
	}
	putKubeconfigOK(t, h, id, bearer, "")
	waitForRegistrations(t)
	if seen := stub.requests(); len(seen) != 0 {
		t.Errorf("called %s %s", seen[0].method, seen[0].path)
	}
}

// TestRegistrationIsCompletedWhenARegionAnswersLate: the second region hands its
// kubeconfig in and its API then stays silent for longer than all the tries at
// the short pauses. The route names it, and once it answers both clusters are
// registered with no new login.
func TestRegistrationIsCompletedWhenARegionAnswersLate(t *testing.T) {
	stub := startNoticeStub(t, noticeAnswer(http.StatusNoContent, ""))
	h, _, id, bearer := makePutFixture(t, "phase1-watching")
	setRegions(t, h, id, "region-a", "region-b")
	var asked atomic.Int64
	var answers atomic.Bool
	withNotifySeams(t, func(path string) ([]byte, error) {
		if strings.Contains(path, "region-b-1") {
			asked.Add(1)
			if !answers.Load() {
				return nil, errors.New("no answer")
			}
		}
		return keyDocument(path), nil
	})
	t.Cleanup(func() { answers.Store(true) }) // a failed test ends its loop too

	putKubeconfigOK(t, h, id, bearer, "")
	waitForRegistrations(t)
	w := registerCaller(h, id, true)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"missing":["region-b-1"]`) {
		t.Errorf("before the second region's login: %d %s, want it named as missing", w.Code, w.Body.String())
	}

	putKubeconfigOK(t, h, id, bearer, "region-b-1")
	waitForNotify(t, "the second region is asked more than 60 times", func() bool { return asked.Load() > 62 })
	w = registerCaller(h, id, true)
	if w.Code != http.StatusBadGateway || !strings.Contains(w.Body.String(), `"missing":["region-b-1"]`) {
		t.Errorf("while the second region is silent: %d %s, want it named as missing", w.Code, w.Body.String())
	}
	for _, r := range stub.requests() {
		if got, want := registered(t, r), "primary="+id+".yaml"; got != want {
			t.Fatalf("registered %q while the second region is silent, want %q", got, want)
		}
	}

	answers.Store(true)
	waitForRegistrations(t)
	seen := stub.requests()
	if got, want := registered(t, seen[len(seen)-1]), "primary="+id+".yaml region-b-1="+id+"-region-b-1.yaml"; got != want {
		t.Errorf("last registration %q, want %q", got, want)
	}
	if w = registerCaller(h, id, true); !strings.Contains(w.Body.String(), `"clusters":["primary","region-b-1"],"id":"`+id+`","missing":[]`) {
		t.Errorf("complete registration: %s", w.Body.String())
	}
}

// TestRegistrationNeedsEveryRegion: a set without a region would lock that
// region out, so nothing is put until every region answered.
func TestRegistrationNeedsEveryRegion(t *testing.T) {
	stub := startNoticeStub(t, noticeAnswer(http.StatusNoContent, ""))
	h, _, id, bearer := makePutFixture(t, "phase1-watching")
	setRegions(t, h, id, "region-a", "region-b")
	tries := make(chan struct{}, 1000)
	withNotifySeams(t, func(path string) ([]byte, error) {
		if strings.HasSuffix(path, "-region-b-1.yaml") {
			tries <- struct{}{}
			if len(tries) < 3 {
				return nil, errors.New("not up yet")
			}
		}
		return keyDocument(path), nil
	})
	putKubeconfigOK(t, h, id, bearer, "")
	waitForRegistrations(t)
	putKubeconfigOK(t, h, id, bearer, "region-b-1")
	waitForRegistrations(t)
	if n := len(stub.requests()); n != 2 {
		t.Errorf("%d registrations, want one for each complete set", n)
	}
}

// TestRegistrationSurvivesARestart: an API that starts again finds the
// kubeconfigs on its disk and puts the whole set. The right of a child whose
// record is wiped is taken away again: the wipe may have stopped before it did.
func TestRegistrationSurvivesARestart(t *testing.T) {
	stub := startNoticeStub(t, noticeAnswer(http.StatusNoContent, ""))
	withNotifySeams(t, nil)
	dir := t.TempDir()
	h := &Handler{log: silentLogger(), kubeconfigsDir: dir}
	for _, name := range []string{"d1.yaml", "d1-region-b-1.yaml", "d3.yaml"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(validKubeconfigYAML), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for id, status := range map[string]string{"d1": "ready", "d2": "ready", "d3": "wiped"} {
		h.deployments.Store(id, &Deployment{ID: id, Status: status, Request: provisioner.Request{SovereignFQDN: id + ".example.org"}})
	}
	StartNotificationCallers(h)
	waitForRegistrations(t)
	var calls []string
	for _, r := range stub.requests() {
		calls = append(calls, r.method+" "+r.path)
		if r.method == http.MethodPut && registered(t, r) != "primary=d1.yaml region-b-1=d1-region-b-1.yaml" {
			t.Errorf("registered: %s", registered(t, r))
		}
	}
	sameSet(t, "calls after the start", calls, []string{"PUT /v1/callers/d1", "DELETE /v1/callers/d3"})
}

func TestKubeconfigPutWithoutAService(t *testing.T) {
	t.Setenv(notifycallers.EnvURL, "")
	h, _, id, bearer := makePutFixture(t, "phase1-watching")
	withNotifySeams(t, func(string) ([]byte, error) {
		t.Error("a Sovereign without a notification service read the keys of a child")
		return nil, errors.New("unexpected")
	})
	putKubeconfigOK(t, h, id, bearer, "")
}
