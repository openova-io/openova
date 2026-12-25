package handler

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/notifycallers"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/powerdns"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

func registerCaller(h *Handler, id string, admin bool) *httptest.ResponseRecorder {
	router := chi.NewRouter()
	router.Post("/api/v1/deployments/{id}/notification-caller", h.RegisterNotificationCaller)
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
	for name, status := range map[string]int{"taken": http.StatusNoContent, "the service fails": http.StatusInternalServerError} {
		t.Run(name, func(t *testing.T) {
			stub := startNoticeStub(t, noticeAnswer(status, ""))
			withNotifySeams(t, nil)
			// The helper waits until the wipe is done, whatever the service says.
			runStub5193Wipe(t, "notifywipe", &providers.WipeResult{TofuDestroyed: true, VerifiedZeroOrphans: true, ProviderPurge: map[string][]string{}})
			want := 1
			if status != http.StatusNoContent {
				want = notifyRemoveTries
			}
			waitForNotify(t, "the caller is removed or given up", func() bool { return len(stub.requests()) == want })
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
	stub := startNoticeStub(t, func(_ int, w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			dep.mu.Lock()
			dep.Status = "wiping"
			dep.mu.Unlock()
		}
		w.WriteHeader(http.StatusNoContent)
	})
	withNotifySeams(t, nil)
	if _, err := h.putNotifyCaller(context.Background(), dep); !errors.Is(err, errNotifyGone) {
		t.Errorf("err = %v", err)
	}
	waitForNotify(t, "the caller is removed again", func() bool {
		seen := stub.requests()
		return len(seen) == 2 && seen[1].method == http.MethodDelete
	})
}

type zoneList struct {
	stubPowerDNSClient
	zones []string
}

func (z *zoneList) ZoneExists(_ context.Context, name string) (bool, error) {
	for _, zone := range z.zones {
		if zone == name {
			return true, nil
		}
	}
	return false, nil
}

// TestPublishNotifyDomain: the records of the offered sender domain go into the
// closest zone that holds the name.
func TestPublishNotifyDomain(t *testing.T) {
	records := []powerdns.RRSet{{Name: "notify.parent.example.org.", Type: "TXT", TTL: 300, ChangeType: "REPLACE", Records: []powerdns.Record{{Content: `"v=spf1 -all"`}}}}
	prev := NotifyDomainRecords
	t.Cleanup(func() { NotifyDomainRecords = prev })
	asked := ""
	NotifyDomainRecords = func(_ context.Context, domain string) ([]powerdns.RRSet, error) {
		asked = domain
		return records, nil
	}
	dns := &zoneList{zones: []string{"example.org", "parent.example.org"}}
	h := &Handler{log: silentLogger(), powerdnsZoneClient: dns}
	if err := h.publishNotifyDomain(context.Background(), "notify.parent.example.org"); err != nil {
		t.Fatal(err)
	}
	if asked != "notify.parent.example.org" || len(dns.patches) != 1 || dns.patches[0].Zone != "parent.example.org" || !reflect.DeepEqual(dns.patches[0].RRSets, records) {
		t.Errorf("asked %q, wrote %+v", asked, dns.patches)
	}
	if err := h.publishNotifyDomain(context.Background(), "notify.example.net"); err == nil {
		t.Error("a domain outside every zone was taken")
	}
	records = nil
	if err := h.publishNotifyDomain(context.Background(), "notify.parent.example.org"); err == nil {
		t.Error("an empty records document was taken")
	}
	// Without a DNS client nothing is offered and nothing is repeated.
	if err := (&Handler{log: silentLogger()}).publishNotifyDomain(context.Background(), "notify.parent.example.org"); err != nil {
		t.Errorf("without a DNS client: %v", err)
	}
}
