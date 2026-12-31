package controller

// tenant_identity_step_test.go — CTL-203: the identity step of the
// organization-controller, the one writer of an Organization's console
// callback on the client catalyst-ui of the Sovereign realm, and its condition
// IdentityReady.
//
// The first test is the rule of the condition as one table of every
// combination of its inputs, against the real Keycloak client and a stub of
// the Keycloak API. The second starts the controller's manager with the real
// SetupWithManager and sees the step run after the DNS step for each
// Organization the informer announces, with IdentityReady by value on the
// status of a pass that fails later, of two passes that finish (True and
// False) and of a pass that stops before the step. The third proves that two
// passes that fail with different error texts write the status once. The
// fourth proves that a known client secret reaches neither the status nor the
// log.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	toolscache "k8s.io/client-go/tools/cache"
	ctrl "sigs.k8s.io/controller-runtime"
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

func conditionOf(o *orgapi.Organization, typ string) *orgapi.Condition {
	for i := range o.Status.Conditions {
		if o.Status.Conditions[i].Type == typ {
			return &o.Status.Conditions[i]
		}
	}
	return nil
}

// kcStub is a stub of the Keycloak API of one realm with the client
// catalyst-ui: the token request is granted or refused with the error code
// invalid_client and an echo of the request in its description, or (echoInCode)
// with the echo in the error field itself, which is then no error code; the
// client is listed or not, with the callback already on it or not; a write of
// the client answers put.
type kcStub struct {
	token, client, registered bool
	echoInCode                bool
	put                       int
	callback                  string

	mu       sync.Mutex
	requests int
	puts     []string
}

func (s *kcStub) start(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		s.requests++
		s.mu.Unlock()
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/realms/sovereign/protocol/openid-connect/token":
			if !s.token {
				w.WriteHeader(http.StatusUnauthorized)
				if s.echoInCode {
					_, _ = fmt.Fprintf(w, `{"error":"refused: %s"}`, body)
					return
				}
				_, _ = fmt.Fprintf(w, `{"error":"invalid_client","error_description":"refused: %s"}`, body)
				return
			}
			_, _ = w.Write([]byte(`{"access_token":"t"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/admin/realms/sovereign/clients":
			if !s.client {
				_, _ = w.Write([]byte(`[]`))
				return
			}
			redirects, origins := []string{"https://console.hw307.omani.works/*"}, []string{"https://console.hw307.omani.works"}
			if s.registered {
				redirects, origins = append(redirects, s.callback), append(origins, strings.TrimSuffix(s.callback, "/*"))
			}
			_ = json.NewEncoder(w).Encode([]map[string]any{{"id": "uuid-ui", "clientId": "catalyst-ui", "redirectUris": redirects, "webOrigins": origins}})
		case r.Method == http.MethodPut && r.URL.Path == "/admin/realms/sovereign/clients/uuid-ui":
			s.mu.Lock()
			s.puts = append(s.puts, string(body))
			s.mu.Unlock()
			w.WriteHeader(s.put)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestIdentityReady_EveryCombination runs the identity step for every
// combination of its inputs: the Organization has a console host of its own or
// not; the token request is granted or refused; the realm holds the client
// catalyst-ui or not; the callback is already on the client or not; the write
// of the client answers 204 or 500. Each cell is checked against the rule
// below, which decides every cell (none is left to refuse):
//
//  1. no console host: Unknown NotAttempted, no request, no retry;
//  2. token refused: False KeycloakError, retry, no write;
//  3. no client: False ClientNotFound, retry, no write;
//  4. callback already on the client: True ClientRegistered, no write;
//  5. the write answered 204: True ClientRegistered; 500: False KeycloakError,
//     retry.
func TestIdentityReady_EveryCombination(t *testing.T) {
	type cell struct {
		host, token, client, registered bool
		put                             int
	}
	type want struct {
		status, reason string
		retry, write   bool
	}
	rule := func(c cell) want {
		switch {
		case !c.host:
			return want{"Unknown", "NotAttempted", false, false}
		case !c.token:
			return want{"False", "KeycloakError", true, false}
		case !c.client:
			return want{"False", "ClientNotFound", true, false}
		case c.registered:
			return want{"True", "ClientRegistered", false, false}
		case c.put == http.StatusNoContent:
			return want{"True", "ClientRegistered", false, true}
		default:
			return want{"False", "KeycloakError", true, true}
		}
	}
	const callback = "https://console.acme.omani.homes/*"
	cells := 0
	for _, host := range []bool{true, false} {
		for _, token := range []bool{true, false} {
			for _, client := range []bool{true, false} {
				for _, registered := range []bool{true, false} {
					for _, put := range []int{http.StatusNoContent, http.StatusInternalServerError} {
						c := cell{host, token, client, registered, put}
						cells++
						t.Run(fmt.Sprintf("host=%v/token=%v/client=%v/registered=%v/put=%d", host, token, client, registered, put), func(t *testing.T) {
							stub := &kcStub{token: token, client: client, registered: registered, put: put, callback: callback}
							r := &Reconciler{Log: logr.Discard(), Keycloak: NewLiveKeycloak(stub.start(t).URL, "sovereign", "org-controller-sa", "s"), OpenBaoListenerStage: "tls"}
							org := customerOrg()
							if !host {
								org.Spec.TenantPublic.ParentDomain = ""
							}
							cond, retry := r.identityStep(context.Background(), org)
							w := rule(c)
							if cond.Type != "IdentityReady" || cond.Status != w.status || cond.Reason != w.reason || retry != w.retry {
								t.Fatalf("got %s=%s %s retry=%v (%q), want %s %s retry=%v", cond.Type, cond.Status, cond.Reason, retry, cond.Message, w.status, w.reason, w.retry)
							}
							if host != strings.Contains(cond.Message, callback) {
								t.Fatalf("message %q: want the callback named exactly when the Organization has a console host", cond.Message)
							}
							stub.mu.Lock()
							defer stub.mu.Unlock()
							if (len(stub.puts) == 1) != w.write || len(stub.puts) > 1 || (!host && stub.requests != 0) {
								t.Fatalf("%d writes and %d requests, want one write: %v, and no request without a console host", len(stub.puts), stub.requests, w.write)
							}
							if w.write && !strings.Contains(stub.puts[0], callback) {
								t.Fatalf("the write %s does not carry the callback %s", stub.puts[0], callback)
							}
						})
					}
				}
			}
		}
	}
	if cells != 32 {
		t.Fatalf("%d cells, want 32", cells)
	}
	// A custom console subdomain registers the host the console route serves.
	stub := &kcStub{token: true, client: true, put: http.StatusNoContent}
	r := &Reconciler{Log: logr.Discard(), Keycloak: NewLiveKeycloak(stub.start(t).URL, "sovereign", "org-controller-sa", "s"), OpenBaoListenerStage: "tls"}
	org := customerOrg()
	org.Spec.TenantPublic.Subdomain = "shop"
	if cond, _ := r.identityStep(context.Background(), org); cond.Status != "True" || len(stub.puts) != 1 ||
		!strings.Contains(stub.puts[0], "https://console.shop.omani.homes/*") || !strings.Contains(cond.Message, "console.shop.omani.homes") {
		t.Fatalf("custom subdomain: %+v, writes %v; want the callback of console.shop.omani.homes", cond, stub.puts)
	}
}

// callLog is the order in which the PowerDNS and the Keycloak saw the steps.
type callLog struct {
	mu    sync.Mutex
	calls []string
}

func (l *callLog) add(s string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.calls = append(l.calls, s)
}

func (l *callLog) first(s string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	for i, c := range l.calls {
		if c == s {
			return i
		}
	}
	return -1
}

// all is a copy of the log taken under its lock: a manager may still be
// reconciling, and the PowerDNS and the Keycloak still adding, while a test
// reports the log.
func (l *callLog) all() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.calls...)
}

// orderedKeycloak records each registration in the call log; for gamma the
// realm holds no client catalyst-ui. The group of acme fails, after the step.
type orderedKeycloak struct {
	failingGroupKeycloak
	log *callLog
}

func (k orderedKeycloak) RegisterOrgConsoleRedirectURI(ctx context.Context, slug, poolTLD string) error {
	k.log.add("register " + slug)
	if slug == "gamma" {
		return fmt.Errorf("keycloak.RegisterOrgConsoleRedirectURI: client %q in realm %q: %w", catalystUIClientID, "sovereign", errClientNotFound)
	}
	return k.failingGroupKeycloak.RegisterOrgConsoleRedirectURI(ctx, slug, poolTLD)
}

func TestIdentityStep_TheManagerRunsTheStepAfterTheDNSStep(t *testing.T) {
	calls := &callLog{}
	pdns := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.add(r.Method + " " + r.URL.Path)
		if !emptyZone(w, r) {
			w.WriteHeader(http.StatusNoContent)
		}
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
		userAccessGVK:      &controllertest.FakeInformer{},
		rbacv1.SchemeGroupVersion.WithKind("RoleBinding"): &controllertest.FakeInformer{},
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
	// acme's pass fails after the step; beta's and gamma's finish; stopped's
	// stops before it.
	acme := orgNamed("acme", "acme", "omani.homes")
	stopped := orgNamed("stopped", "stopped-mismatch", "omani.homes")
	beta := orgNamed("beta", "beta", "omani.trade")
	gamma := orgNamed("gamma", "gamma", "omani.rest")
	r, _, kc := makeReconciler(t, acme.DeepCopyObject().(client.Object), stopped.DeepCopyObject().(client.Object),
		beta.DeepCopyObject().(client.Object), gamma.DeepCopyObject().(client.Object))
	cl := r.Client
	r.Keycloak = orderedKeycloak{failingGroupKeycloak{kc}, calls}
	localSwitch(t, pdns.URL, "k-local")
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
	for _, o := range []*orgapi.Organization{stopped, acme, beta, gamma} {
		orgInformer.Add(o)
	}

	got := map[string]*orgapi.Organization{}
	deadline := time.Now().Add(20 * time.Second)
	for {
		for _, name := range []string{"acme", "stopped", "beta", "gamma"} {
			o := &orgapi.Organization{}
			_ = cl.Get(context.Background(), client.ObjectKey{Name: name}, o)
			got[name] = o
		}
		// Only the status of a finished pass names the Gitea organization.
		if conditionOf(got["acme"], "IdentityReady") != nil && conditionOf(got["stopped"], "IdentityReady") != nil &&
			got["beta"].Status.GiteaOrg.Name == "beta" && got["gamma"].Status.GiteaOrg.Name == "gamma" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no IdentityReady within 20s: %+v", got)
		}
		time.Sleep(20 * time.Millisecond)
	}
	for _, c := range []struct {
		name, status, reason, message, ready string
	}{
		{"acme", "True", "ClientRegistered", "https://console.acme.omani.homes/*", "KeycloakGroupFailed"},
		{"beta", "True", "ClientRegistered", "https://console.beta.omani.trade/*", pendingBoundaryReason},
		{"gamma", "False", "ClientNotFound", "https://console.gamma.omani.rest/*", pendingBoundaryReason},
		{"stopped", "Unknown", "NotAttempted", "stopped before the identity step", "SlugMetadataMismatch"},
	} {
		cond := conditionOf(got[c.name], "IdentityReady")
		if cond == nil || cond.Status != c.status || cond.Reason != c.reason || !strings.Contains(cond.Message, c.message) {
			t.Errorf("%s IdentityReady = %+v, want %s %s naming %q", c.name, cond, c.status, c.reason, c.message)
		}
		if ready := got[c.name].Status.Conditions[0]; ready.Type != "Ready" || ready.Reason != c.ready {
			t.Errorf("%s Ready = %+v, want the reason %s of its pass", c.name, ready, c.ready)
		}
	}
	// The step runs after the DNS step that writes the console host, and never
	// for a pass that stopped before both.
	for slug, zone := range map[string]string{"acme": "omani.homes.", "beta": "omani.trade.", "gamma": "omani.rest."} {
		dns, id := calls.first("PATCH /api/v1/servers/localhost/zones/"+zone), calls.first("register "+slug)
		if dns < 0 || id < 0 || id < dns {
			t.Errorf("%s: the DNS write at %d, the registration at %d of %v; want the registration after the DNS write", slug, dns, id, calls.all())
		}
	}
	if calls.first("register stopped") >= 0 || calls.first("register stopped-mismatch") >= 0 {
		t.Errorf("a pass that stopped before the step registered a callback: %v", calls.all())
	}
}

// portKeycloak fails every registration with an error that names a new port,
// as a dial error does.
type portKeycloak struct {
	*fakeKeycloak
	n int
}

func (k *portKeycloak) RegisterOrgConsoleRedirectURI(context.Context, string, string) error {
	k.n++
	return fmt.Errorf("keycloak: GET clients: dial tcp 127.0.0.1:%d: connection refused", 40000+k.n)
}

func TestIdentityStep_TwoFailingPassesWriteTheStatusOnce(t *testing.T) {
	t.Setenv("CATALYST_ORG_DNS", "central")
	org := sampleOrg()
	org.Spec.TenantPublic.ParentDomain = "omani.homes"
	r, _, kc := makeReconciler(t, org)
	pk := &portKeycloak{fakeKeycloak: kc}
	r.Keycloak = pk
	ctx := context.Background()
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "acme"}}
	read := func() *orgapi.Organization {
		o := &orgapi.Organization{}
		if err := r.Get(ctx, client.ObjectKey{Name: "acme"}, o); err != nil {
			t.Fatalf("get: %v", err)
		}
		return o
	}
	// Warm up: the finalizer, then a status.
	for i := 0; i < 3; i++ {
		if _, err := r.Reconcile(ctx, req); err != nil {
			t.Fatalf("reconcile %d: %v", i, err)
		}
	}
	before := read()
	calls := pk.n
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	after := read()
	if pk.n != calls+1 {
		t.Fatalf("the pass made %d registrations, want 1", pk.n-calls)
	}
	cb, ca := conditionOf(before, "IdentityReady"), conditionOf(after, "IdentityReady")
	if ca == nil || ca.Status != "False" || ca.Reason != "KeycloakError" || strings.Contains(ca.Message, "127.0.0.1") {
		t.Fatalf("IdentityReady = %+v, want False KeycloakError with no error text", ca)
	}
	if after.ResourceVersion != before.ResourceVersion || *cb != *ca {
		t.Fatalf("a pass that failed as the one before wrote the status: resourceVersion %s → %s, %+v → %+v",
			before.ResourceVersion, after.ResourceVersion, cb, ca)
	}
}

func TestIdentityStep_NoSecretInTheStatusOrTheLog(t *testing.T) {
	t.Setenv("CATALYST_ORG_DNS", "central")
	const known = "kc-sa-4b1d-known-value" // the client secret of the service account
	// The token endpoint refuses and repeats the request, secret included: in the
	// description beside the code invalid_client, which is named; or in the error
	// field itself, which is then no code of RFC 6749 and is not named.
	for _, tc := range []struct {
		name       string
		echoInCode bool
		named      string
	}{
		{"the echo is in the description", false, "HTTP 401, invalid_client"},
		{"the echo is in the error field", true, "HTTP 401, no error code of RFC 6749"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub := &kcStub{token: false, echoInCode: tc.echoInCode}
			srv := stub.start(t)
			var mu sync.Mutex
			var logs bytes.Buffer
			logger := funcr.New(func(prefix, args string) {
				mu.Lock()
				defer mu.Unlock()
				logs.WriteString(prefix + " " + args + "\n")
			}, funcr.Options{Verbosity: 10})
			org := sampleOrg()
			org.Spec.TenantPublic.ParentDomain = "omani.homes"
			r, _, _ := makeReconciler(t, org)
			r.Log = logger
			r.Keycloak = NewLiveKeycloak(srv.URL, "sovereign", "org-controller-sa", known)
			ctx := logr.NewContext(context.Background(), logger)
			for i := 0; i < 2; i++ {
				if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: "acme"}}); err != nil {
					t.Fatalf("reconcile %d: %v", i, err)
				}
			}
			got := &orgapi.Organization{}
			if err := r.Get(ctx, client.ObjectKey{Name: "acme"}, got); err != nil {
				t.Fatalf("get: %v", err)
			}
			status, _ := json.Marshal(got.Status)
			mu.Lock()
			logged := logs.String()
			mu.Unlock()
			if c := conditionOf(got, "IdentityReady"); c == nil || c.Status != "False" || c.Reason != "KeycloakError" {
				t.Fatalf("IdentityReady = %+v, want False KeycloakError", c)
			}
			// The refusal reaches the status and the log by its status and code
			// only: the surfaces are read, and the secret the stub echoed is in
			// neither.
			if ready := got.Status.Conditions[0]; ready.Reason != "KeycloakGroupFailed" || !strings.Contains(ready.Message, tc.named) {
				t.Fatalf("Ready = %+v, want the refused token named as %q", ready, tc.named)
			}
			if !strings.Contains(logged, "identity step") || !strings.Contains(logged, tc.named) {
				t.Fatalf("the log did not record the identity step's refusal as %q: %s", tc.named, logged)
			}
			if strings.Contains(string(status), known) || strings.Contains(logged, known) {
				t.Fatalf("the client secret reached the status or the log:\nstatus %s\nlog %s", status, logged)
			}
		})
	}
}

// TestIdentityStep_ARefusalIsRetriedOnAReadyOrganization drives an Organization
// to Ready (its vCluster, boundary, console listeners and certificate are there) while the
// realm holds no client catalyst-ui: the pass asks to be run again although
// nothing else is missing. Once the client is there, the next pass registers
// the callback and asks for nothing.
func TestIdentityStep_ARefusalIsRetriedOnAReadyOrganization(t *testing.T) {
	t.Setenv("CATALYST_ORG_DNS", "central")
	r, _, kc := makeReconciler(t, poolOrg(),
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "acme"}},
		readyVClusterHR("acme"), boundaryLimitRange("acme"),
		boundaryResourceQuota("acme"), platformResourceQuota("acme"), consoleGateway())
	kc.consoleRegisterErr = fmt.Errorf("client %q: %w", catalystUIClientID, errClientNotFound)
	for i := 0; i < 4; i++ {
		if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: "acme"}}); err != nil {
			t.Fatalf("reconcile pass %d: %v", i+1, err)
		}
	}
	admitGatewayListeners(t, r)
	names, _ := orgConsoleTLSNamesForOrg(poolOrg())
	setCertStatus(t, r.Client, names.CertName, "issued")
	for _, c := range []struct {
		err            error
		status, reason string
		retry          bool
	}{
		{kc.consoleRegisterErr, "False", "ClientNotFound", true},
		{nil, "True", "ClientRegistered", false},
	} {
		kc.consoleRegisterErr = c.err
		res, got := reconcileToStatus(t, r, "acme")
		if ready := mustReadyCondition(t, got); ready.Status != "True" {
			t.Fatalf("Ready = %+v, want True: nothing but the identity step is missing", ready)
		}
		cond := conditionOf(&got, "IdentityReady")
		if cond == nil || cond.Status != c.status || cond.Reason != c.reason || (res.RequeueAfter != 0) != c.retry {
			t.Fatalf("IdentityReady = %+v and requeue %v, want %s %s and a retry: %v", cond, res.RequeueAfter, c.status, c.reason, c.retry)
		}
	}
}
