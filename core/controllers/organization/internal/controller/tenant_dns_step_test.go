package controller

// tenant_dns_step_test.go — CTL-202: the DNS step of the organization
// controller, the one writer of an Organization's names, and its condition
// DNSReady.
//
// The first test is the rule of the condition as one table of every
// combination of its inputs. The second starts the controller's manager with
// the real SetupWithManager and sees the step run for an Organization the
// informer announces: the names reach the PowerDNS and the status the pass
// writes carries DNSReady=True, also when a later step fails; the status of a
// pass that finishes carries the step's own DNSReady (here False ZoneNotServed,
// the PowerDNS answered 404); an Organization whose pass stops before the step
// carries DNSReady=Unknown and is written nothing.

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/rest"
	toolscache "k8s.io/client-go/tools/cache"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/cache/informertest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllertest"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/openova-io/openova/core/controllers/organization/internal/orgapi"
	"github.com/openova-io/openova/core/controllers/organization/internal/sourcehandover"
)

// countingPDNS answers every request with code and counts the requests.
type countingPDNS struct {
	mu   sync.Mutex
	n    int
	code int
}

func (s *countingPDNS) start(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		s.mu.Lock()
		s.n++
		s.mu.Unlock()
		w.WriteHeader(s.code)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func (s *countingPDNS) requests() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.n
}

// TestDNSReady_EveryCombination runs the DNS step for every combination of
// its inputs: the Organization has names of its own or not; the one switch is
// local or central; the key of the PowerDNS it names is readable or not; a
// central PowerDNS is configured or not; a console address is configured or
// not; the PowerDNS answers the write 204, 404 or 500. Each cell is checked
// against the rule below, which decides every cell (none is left to refuse):
//
//  1. no names: Unknown NotAttempted, no request, no retry;
//  2. local, key not readable: False KeyNotReadable, retry;
//  3. central, no central PowerDNS: False PowerDNSNotConfigured, no retry;
//  4. central, key not readable: False KeyNotReadable, retry;
//  5. no console address: False NoConsoleAddress, no retry;
//  6. the write answered 204: True RecordsWritten; 404: False ZoneNotServed,
//     retry; 500: False PowerDNSError, retry.
//
// A refused cell sends no request; a local cell never sends one to the
// central PowerDNS; a central cell never sends one to the local PowerDNS.
func TestDNSReady_EveryCombination(t *testing.T) {
	type cell struct {
		names, local, key, central, address bool
		answer                              int
	}
	type want struct {
		status, reason string
		retry, write   bool
	}
	rule := func(c cell) want {
		switch {
		case !c.names:
			return want{"Unknown", "NotAttempted", false, false}
		case c.local && !c.key:
			return want{"False", "KeyNotReadable", true, false}
		case !c.local && !c.central:
			return want{"False", "PowerDNSNotConfigured", false, false}
		case !c.local && !c.key:
			return want{"False", "KeyNotReadable", true, false}
		case !c.address:
			return want{"False", "NoConsoleAddress", false, false}
		case c.answer == http.StatusNoContent:
			return want{"True", "RecordsWritten", false, true}
		case c.answer == http.StatusNotFound:
			return want{"False", "ZoneNotServed", true, true}
		default:
			return want{"False", "PowerDNSError", true, true}
		}
	}
	cells := 0
	for _, names := range []bool{true, false} {
		for _, local := range []bool{true, false} {
			for _, key := range []bool{true, false} {
				for _, central := range []bool{true, false} {
					for _, address := range []bool{true, false} {
						for _, answer := range []int{http.StatusNoContent, http.StatusNotFound, http.StatusInternalServerError} {
							c := cell{names, local, key, central, address, answer}
							cells++
							name := fmt.Sprintf("names=%v/local=%v/key=%v/central=%v/address=%v/answer=%d", names, local, key, central, address, answer)
							t.Run(name, func(t *testing.T) {
								localPDNS, centralPDNS := &countingPDNS{code: answer}, &countingPDNS{code: answer}
								localURL, centralURL := localPDNS.start(t).URL, centralPDNS.start(t).URL
								r := &Reconciler{Log: logr.Discard()}
								if central {
									r.PoolPowerDNSURL = centralURL
								}
								if address {
									r.TenantConsoleLBIPv4 = "198.51.100.7"
								}
								if local {
									k := ""
									if key {
										k = "k-local"
									}
									localSwitch(t, localURL, k)
								} else {
									t.Setenv("CATALYST_ORG_DNS", "central")
									if key {
										r.PoolPowerDNSAPIKey = "k-central"
									}
								}
								org := customerOrg()
								if !names {
									org.Spec.TenantPublic.ParentDomain = ""
								}
								cond, retry := r.dnsStep(context.Background(), org)
								w := rule(c)
								if cond.Type != "DNSReady" || cond.Status != w.status || cond.Reason != w.reason || retry != w.retry || cond.Message == "" {
									t.Fatalf("got %s=%s %s retry=%v (%q), want %s %s retry=%v", cond.Type, cond.Status, cond.Reason, retry, cond.Message, w.status, w.reason, w.retry)
								}
								wrote, other := localPDNS.requests(), centralPDNS.requests()
								if !local {
									wrote, other = other, wrote
								}
								if other != 0 || (wrote == 1) != w.write || wrote > 1 {
									t.Fatalf("requests to the PowerDNS the switch names: %d, to the other: %d; want one write: %v and none to the other", wrote, other, w.write)
								}
							})
						}
					}
				}
			}
		}
	}
	if cells != 96 {
		t.Fatalf("%d cells, want 96", cells)
	}
}

// failingGroupKeycloak fails the step after the DNS step for the group /acme,
// so that pass writes its status through fail; every other pass goes on.
type failingGroupKeycloak struct{ *fakeKeycloak }

func (k failingGroupKeycloak) EnsureGroup(ctx context.Context, path string, attrs map[string][]string) (string, string, string, error) {
	if path == "/acme" {
		return "", "", "", fmt.Errorf("keycloak is down")
	}
	return k.fakeKeycloak.EnsureGroup(ctx, path, attrs)
}

func dnsReadyOf(o *orgapi.Organization) *orgapi.Condition {
	for i := range o.Status.Conditions {
		if o.Status.Conditions[i].Type == "DNSReady" {
			return &o.Status.Conditions[i]
		}
	}
	return nil
}

func TestDNSStep_TheManagerRunsTheStepForAnAnnouncedOrganization(t *testing.T) {
	t.Setenv("CATALYST_ORG_DNS", "central")
	var mu sync.Mutex
	var written []string
	pdns := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		written = append(written, r.Method+" "+r.URL.Path)
		mu.Unlock()
		if strings.HasSuffix(r.URL.Path, "/omani.trade.") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer pdns.Close()

	scheme := watchScheme(t)
	started := make(chan struct{})
	var once sync.Once
	orgInformer := &controllertest.FakeInformer{}
	informers := &informertest.FakeInformers{Scheme: scheme, InformersByGVK: map[schema.GroupVersionKind]toolscache.SharedIndexInformer{
		orgapi.GroupVersion.WithKind("Organization"): orgInformer,
		helmReleaseGVK:     &controllertest.FakeInformer{},
		gatewayGVK:         &controllertest.FakeInformer{},
		certificateGVK:     &controllertest.FakeInformer{},
		sourcehandover.GVK: &controllertest.FakeInformer{},
	}}
	skip := true
	mgr, err := manager.New(&rest.Config{Host: "http://127.0.0.1:1"}, manager.Options{
		Scheme: scheme,
		Logger: funcr.New(func(_, args string) {
			if strings.Contains(args, `"msg"="Starting workers"`) {
				once.Do(func() { close(started) })
			}
		}, funcr.Options{}),
		Metrics:    metricsserver.Options{BindAddress: "0"},
		Controller: config.Controller{SkipNameValidation: &skip},
		NewCache: func(*rest.Config, cache.Options) (cache.Cache, error) {
			return informers, nil
		},
	})
	if err != nil {
		t.Fatalf("manager: %v", err)
	}
	acme := orgNamed("acme", "acme", "omani.homes")
	stopped := orgNamed("stopped", "stopped-mismatch", "omani.rest")
	// beta's pass finishes: its status is the one the end of Reconcile writes.
	beta := orgNamed("beta", "beta", "omani.trade")
	r, _, kc := makeReconciler(t, acme.DeepCopyObject().(client.Object),
		stopped.DeepCopyObject().(client.Object), beta.DeepCopyObject().(client.Object))
	cl := r.Client
	r.Keycloak = failingGroupKeycloak{kc}
	r.PoolPowerDNSURL = pdns.URL
	r.PoolPowerDNSAPIKey = "k-central"
	r.TenantConsoleLBIPv4 = "198.51.100.7"
	if err := r.SetupWithManager(mgr); err != nil {
		t.Fatalf("SetupWithManager: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- mgr.Start(ctx) }()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	select {
	case <-started:
	case err := <-done:
		t.Fatalf("manager stopped before its controller started: %v", err)
	case <-time.After(20 * time.Second):
		t.Fatalf("the controller did not start within 20s")
	}

	orgInformer.Add(stopped)
	orgInformer.Add(acme)
	orgInformer.Add(beta)

	var got, gotStopped, gotBeta orgapi.Organization
	deadline := time.Now().Add(20 * time.Second)
	for {
		_ = cl.Get(context.Background(), client.ObjectKey{Name: "acme"}, &got)
		_ = cl.Get(context.Background(), client.ObjectKey{Name: "stopped"}, &gotStopped)
		_ = cl.Get(context.Background(), client.ObjectKey{Name: "beta"}, &gotBeta)
		// Only the status of a finished pass names the Gitea organization.
		if dnsReadyOf(&got) != nil && dnsReadyOf(&gotStopped) != nil && gotBeta.Status.GiteaOrg.Name == "beta" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no DNSReady within 20s: acme %+v, stopped %+v, beta %+v", got.Status.Conditions, gotStopped.Status.Conditions, gotBeta.Status.Conditions)
		}
		time.Sleep(20 * time.Millisecond)
	}
	// The finished pass carries the step's DNSReady, not NotAttempted and not
	// a True the step did not earn.
	if c := dnsReadyOf(&gotBeta); c == nil || c.Status != "False" || c.Reason != "ZoneNotServed" || !strings.Contains(c.Message, "omani.trade") {
		t.Fatalf("beta DNSReady = %+v, want the step's False ZoneNotServed naming the zone on the finished status", c)
	}
	if ready := gotBeta.Status.Conditions[0]; ready.Type != "Ready" || ready.Reason != pendingBoundaryReason {
		t.Fatalf("beta Ready = %+v, want the finished pass's %s", ready, pendingBoundaryReason)
	}
	if c := dnsReadyOf(&got); c.Status != "True" || c.Reason != "RecordsWritten" || !strings.Contains(c.Message, "omani.homes.") {
		t.Fatalf("acme DNSReady = %+v, want True RecordsWritten naming the zone", c)
	}
	if ready := got.Status.Conditions[0]; ready.Type != "Ready" || ready.Reason != "KeycloakGroupFailed" {
		t.Fatalf("acme Ready = %+v, want the failure of the step after the DNS step", ready)
	}
	if c := dnsReadyOf(&gotStopped); c.Status != "Unknown" || c.Reason != "NotAttempted" {
		t.Fatalf("stopped DNSReady = %+v, want Unknown NotAttempted", c)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(written) == 0 {
		t.Fatalf("the PowerDNS received no request")
	}
	for _, w := range written {
		if w != "PATCH /api/v1/servers/localhost/zones/omani.homes." && w != "PATCH /api/v1/servers/localhost/zones/omani.trade." {
			t.Fatalf("request %q, want only the PATCH of the zones of acme and beta (none for stopped)", w)
		}
	}
}
