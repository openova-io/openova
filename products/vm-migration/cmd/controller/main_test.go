package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr/funcr"
	authenticationv1 "k8s.io/api/authentication/v1"
	batchv1 "k8s.io/api/batch/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/cache/informertest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	ctrlconfig "sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	migrationv1alpha1 "github.com/openova-io/openova/products/vm-migration/api/v1alpha1"
	"github.com/openova-io/openova/products/vm-migration/internal/controller/provider"
)

const (
	testWorker = "registry.example.test/vm-migration/vmcopy@sha256:0000000000000000000000000000000000000000000000000000000000000000"
	// chartLanding is what the chart renders into LANDING_JSON from its
	// default landing values (helm's toJson sorts the keys).
	chartLanding = `{"applyTimeoutSeconds":1800,"enabled":false,"firmware":["bios"],"fixedAddress":true,` +
		`"maxDisksPerWorker":0,"moduleSource":"","rehearsalCidr":"","rehearsalSubnetId":"",` +
		`"securityGroupIds":[],"varFiles":[],"volumeMode":"Block"}`
)

func fullEnv() map[string]string {
	return map[string]string{
		"POD_NAMESPACE": "vm-migration-system",
		"WRITER_REGION": "region-a",
		"REGISTRY_HOST": "registry.example.test",
		"WORKER_IMAGE":  testWorker,
		"WORKER_POOL":   "migration",
		"LANDING_JSON":  chartLanding,
	}
}

func getenv(env map[string]string) func(string) string {
	return func(name string) string { return env[name] }
}

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func TestLoadConfigReadsTheChartEnvironment(t *testing.T) {
	cfg, err := loadConfig(getenv(fullEnv()))
	if err != nil {
		t.Fatal(err)
	}
	want := config{
		Namespace:      "vm-migration-system",
		WriterRegion:   "region-a",
		RegistryHost:   "registry.example.test",
		WorkerImage:    testWorker,
		WorkerPool:     "migration",
		OpenBaoAddress: "http://openbao.openbao.svc.cluster.local:8200",
		Landing: landing{
			Enabled:             false,
			ModuleSource:        "",
			VarFiles:            []json.RawMessage{},
			VolumeMode:          "Block",
			MaxDisksPerWorker:   0,
			Firmware:            []string{"bios"},
			FixedAddress:        true,
			SecurityGroupIDs:    []string{},
			ApplyTimeoutSeconds: 1800,
		},
	}
	if !reflect.DeepEqual(cfg, want) {
		t.Fatalf("config =\n%+v\nwant\n%+v", cfg, want)
	}
}

func TestLoadConfigTrimsAndTakesTheOpenBaoOverride(t *testing.T) {
	env := fullEnv()
	env["WORKER_POOL"] = "  migration-large \n"
	env["OPENBAO_ADDRESS"] = " https://openbao.example.test:8200 "
	env["LANDING_JSON"] = `{"enabled":true,"moduleSource":"git::https://git.example.test/landing.git?ref=v1",` +
		`"varFiles":[{"source":"Inline","format":"HCL","inline":"x = 1"}],"volumeMode":"Filesystem",` +
		`"maxDisksPerWorker":2,"firmware":["bios","efi"],"fixedAddress":false,"securityGroupIds":["sg-1"],` +
		`"rehearsalSubnetId":"subnet-9","rehearsalCidr":"10.9.0.0/24","applyTimeoutSeconds":600}`
	cfg, err := loadConfig(getenv(env))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.WorkerPool != "migration-large" {
		t.Errorf("worker pool = %q, want migration-large", cfg.WorkerPool)
	}
	if cfg.OpenBaoAddress != "https://openbao.example.test:8200" {
		t.Errorf("OpenBao address = %q, want the override", cfg.OpenBaoAddress)
	}
	l := cfg.Landing
	if !l.Enabled || l.ModuleSource != "git::https://git.example.test/landing.git?ref=v1" || l.VolumeMode != "Filesystem" ||
		l.MaxDisksPerWorker != 2 || !reflect.DeepEqual(l.Firmware, []string{"bios", "efi"}) || l.FixedAddress ||
		!reflect.DeepEqual(l.SecurityGroupIDs, []string{"sg-1"}) || l.RehearsalSubnetID != "subnet-9" ||
		l.RehearsalCIDR != "10.9.0.0/24" || l.ApplyTimeoutSeconds != 600 {
		t.Errorf("landing = %+v", l)
	}
	if len(l.VarFiles) != 1 || string(l.VarFiles[0]) != `{"source":"Inline","format":"HCL","inline":"x = 1"}` {
		t.Errorf("varFiles = %s, want the one entry verbatim", l.VarFiles)
	}
}

func TestLoadConfigRefuses(t *testing.T) {
	cases := []struct {
		name string
		set  map[string]string
		want string
	}{
		{"no namespace", map[string]string{"POD_NAMESPACE": ""}, "the environment does not set POD_NAMESPACE"},
		{"no region", map[string]string{"WRITER_REGION": " "}, "the environment does not set WRITER_REGION"},
		{"no registry", map[string]string{"REGISTRY_HOST": ""}, "the environment does not set REGISTRY_HOST"},
		{"no worker image", map[string]string{"WORKER_IMAGE": ""}, "the environment does not set WORKER_IMAGE"},
		{"no worker pool", map[string]string{"WORKER_POOL": ""}, "the environment does not set WORKER_POOL"},
		{"no landing", map[string]string{"LANDING_JSON": ""}, "the environment does not set LANDING_JSON"},
		{"two missing, named in order", map[string]string{"LANDING_JSON": "", "WRITER_REGION": ""},
			"the environment does not set WRITER_REGION, LANDING_JSON"},
		{"worker image by tag", map[string]string{"WORKER_IMAGE": "registry.example.test/vmcopy:1.0"},
			`WORKER_IMAGE "registry.example.test/vmcopy:1.0" does not name its image by digest`},
		{"short digest", map[string]string{"WORKER_IMAGE": "registry.example.test/vmcopy@sha256:00"},
			"does not name its image by digest"},
		{"landing not JSON", map[string]string{"LANDING_JSON": "enabled: false"}, "LANDING_JSON is not the landing values"},
		{"enabled without disks", map[string]string{"LANDING_JSON": `{"enabled":true,"moduleSource":"git::m","volumeMode":"Block","maxDisksPerWorker":0}`},
			"landing.maxDisksPerWorker is 0 while landing.enabled is true"},
		{"enabled without module", map[string]string{"LANDING_JSON": `{"enabled":true,"moduleSource":" ","volumeMode":"Block","maxDisksPerWorker":1}`},
			"landing.moduleSource is empty while landing.enabled is true"},
		{"negative disks", map[string]string{"LANDING_JSON": `{"volumeMode":"Block","maxDisksPerWorker":-1}`},
			"landing.maxDisksPerWorker is -1, below 0"},
		{"volume mode", map[string]string{"LANDING_JSON": `{"volumeMode":"block"}`},
			`landing.volumeMode is "block", not Block or Filesystem`},
		{"no volume mode", map[string]string{"LANDING_JSON": `{}`}, `landing.volumeMode is "", not Block or Filesystem`},
		{"firmware", map[string]string{"LANDING_JSON": `{"volumeMode":"Block","firmware":["bios","uefi"]}`},
			`landing.firmware names "uefi", not bios or efi`},
		{"subnet without range", map[string]string{"LANDING_JSON": `{"volumeMode":"Block","rehearsalSubnetId":"subnet-9"}`},
			"landing.rehearsalSubnetId is set without landing.rehearsalCidr"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := fullEnv()
			for k, v := range tc.set {
				env[k] = v
			}
			cfg, err := loadConfig(getenv(env))
			if err == nil {
				t.Fatalf("accepted: %+v", cfg)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %q, want it to contain %q", err, tc.want)
			}
		})
	}
}

func TestLandingRulesReportEveryBreach(t *testing.T) {
	err := landing{Enabled: true, VolumeMode: "Raw", Firmware: []string{"uefi"}, RehearsalSubnetID: "s"}.validate()
	if err == nil {
		t.Fatal("accepted")
	}
	for _, want := range []string{
		`landing.volumeMode is "Raw"`,
		`landing.firmware names "uefi"`,
		"landing.maxDisksPerWorker is 0 while landing.enabled is true",
		"landing.moduleSource is empty while landing.enabled is true",
		"landing.rehearsalSubnetId is set without landing.rehearsalCidr",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not contain %q", err, want)
		}
	}
}

func TestLandingRulesAccept(t *testing.T) {
	for name, l := range map[string]landing{
		"enabled with disks":     {Enabled: true, ModuleSource: "git::m", VolumeMode: "Block", MaxDisksPerWorker: 2, Firmware: []string{"bios", "efi"}},
		"disabled with no disks": {VolumeMode: "Filesystem"},
		"subnet with range":      {VolumeMode: "Block", RehearsalSubnetID: "subnet-9", RehearsalCIDR: "10.9.0.0/24"},
	} {
		if err := l.validate(); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestManagerOptions(t *testing.T) {
	scheme, err := newScheme()
	if err != nil {
		t.Fatal(err)
	}
	o := managerOptions(scheme, "vm-migration-system")
	if o.Scheme != scheme {
		t.Error("the options do not carry the scheme")
	}
	if o.Metrics.BindAddress != ":8081" || o.HealthProbeBindAddress != ":8082" {
		t.Errorf("metrics %q, probes %q; want :8081 and :8082", o.Metrics.BindAddress, o.HealthProbeBindAddress)
	}
	if !o.LeaderElection || o.LeaderElectionID != "vm-migration-controller" ||
		o.LeaderElectionNamespace != "vm-migration-system" || !o.LeaderElectionReleaseOnCancel {
		t.Errorf("leader election = %v %q %q %v", o.LeaderElection, o.LeaderElectionID, o.LeaderElectionNamespace,
			o.LeaderElectionReleaseOnCancel)
	}
	if len(o.Cache.DefaultNamespaces) != 1 {
		t.Fatalf("cache namespaces = %v, want only vm-migration-system", o.Cache.DefaultNamespaces)
	}
	if _, ok := o.Cache.DefaultNamespaces["vm-migration-system"]; !ok {
		t.Fatalf("cache namespaces = %v, want only vm-migration-system", o.Cache.DefaultNamespaces)
	}
}

func TestSchemeKnowsTheMigrationKindsAndTokenReview(t *testing.T) {
	scheme, err := newScheme()
	if err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"SourceProvider", "TokenReview", "Job"} {
		found := false
		for gvk := range scheme.AllKnownTypes() {
			if gvk.Kind == kind {
				found = true
			}
		}
		if !found {
			t.Errorf("the scheme does not know %s", kind)
		}
	}
}

func TestProviderReconcilerTakesTheConfiguration(t *testing.T) {
	cfg := config{
		Namespace: "vm-migration-system", WriterRegion: "region-a", RegistryHost: "registry.example.test",
		WorkerImage: testWorker, WorkerPool: "migration", OpenBaoAddress: "https://openbao.example.test:8200",
	}
	c := fake.NewClientBuilder().Build()
	r := providerReconciler(c, cfg)
	want := provider.Config{
		Namespace: "vm-migration-system", RegistryHost: "registry.example.test", WorkerImage: testWorker,
		WorkerPool: "migration", OpenBaoAddress: "https://openbao.example.test:8200",
	}
	if r.Config != want {
		t.Errorf("config = %+v, want %+v", r.Config, want)
	}
	if r.Client != c {
		t.Error("the reconciler does not use the manager's client")
	}
	reg, ok := r.Library.(provider.Registry)
	if !ok {
		t.Fatalf("library checker = %T, want provider.Registry", r.Library)
	}
	if reg.HTTP == nil || reg.HTTP.Timeout != 30*time.Second {
		t.Errorf("library client = %+v, want a 30s timeout", reg.HTTP)
	}
}

// recordingManager notes the runnables and the checks added to it, and hands
// out client when it is set.
type recordingManager struct {
	manager.Manager
	added          []manager.Runnable
	healthz, ready []string
	client         client.Client
}

func (m *recordingManager) Add(r manager.Runnable) error {
	m.added = append(m.added, r)
	return m.Manager.Add(r)
}

func (m *recordingManager) AddHealthzCheck(name string, check healthz.Checker) error {
	m.healthz = append(m.healthz, name)
	return m.Manager.AddHealthzCheck(name, check)
}

func (m *recordingManager) AddReadyzCheck(name string, check healthz.Checker) error {
	m.ready = append(m.ready, name)
	return m.Manager.AddReadyzCheck(name, check)
}

func (m *recordingManager) GetClient() client.Client {
	if m.client != nil {
		return m.client
	}
	return m.Manager.GetClient()
}

func TestSetupManagerAddsTheChecksAndTheInternalServer(t *testing.T) {
	scheme, err := newScheme()
	if err != nil {
		t.Fatal(err)
	}
	skip := true
	// A manager that is never started, as in the test above.
	mgr, err := ctrl.NewManager(&rest.Config{Host: "http://127.0.0.1:1"}, ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress: "0",
		Controller:             ctrlconfig.Controller{SkipNameValidation: &skip},
		Logger:                 funcr.New(func(_, _ string) {}, funcr.Options{}),
	})
	if err != nil {
		t.Fatal(err)
	}
	var audiences [][]string
	c := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
		Create: func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.CreateOption) error {
			review, ok := obj.(*authenticationv1.TokenReview)
			if !ok {
				return errors.New("not a TokenReview")
			}
			audiences = append(audiences, review.Spec.Audiences)
			review.Status = authenticationv1.TokenReviewStatus{Authenticated: true, Audiences: review.Spec.Audiences}
			return nil
		},
	}).Build()
	rec := &recordingManager{Manager: mgr, client: c}
	cfg, err := loadConfig(getenv(fullEnv()))
	if err != nil {
		t.Fatal(err)
	}
	if err := setupManager(rec, cfg, quiet()); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(rec.healthz, []string{"ping"}) || !reflect.DeepEqual(rec.ready, []string{"ping"}) {
		t.Errorf("health checks %q, readiness checks %q; want ping and ping", rec.healthz, rec.ready)
	}
	var servers []internalServer
	var controllers []controller.Controller
	for _, r := range rec.added {
		if s, ok := r.(internalServer); ok {
			servers = append(servers, s)
		}
		if c, ok := r.(controller.Controller); ok {
			controllers = append(controllers, c)
		}
	}
	// setupManager registers the source provider reconciler itself.
	if len(controllers) != 1 {
		t.Errorf("%d controllers added by setupManager, want the source provider controller", len(controllers))
	}
	if len(servers) != 1 {
		t.Fatalf("%d internal servers added, want 1", len(servers))
	}
	s := servers[0]
	if s.addr != internalAddress || s.NeedLeaderElection() {
		t.Errorf("internal server on %q, leader only %v; want %q on every replica", s.addr, s.NeedLeaderElection(), internalAddress)
	}
	req := httptest.NewRequest("GET", "/internal/v1/providers/vc/machines", nil)
	req.Header.Set("Authorization", "Bearer t-1")
	w := httptest.NewRecorder()
	s.handler.ServeHTTP(w, req)
	if w.Code != http.StatusNotImplemented {
		t.Errorf("status = %d, want 501 (body %q)", w.Code, w.Body.String())
	}
	if !reflect.DeepEqual(audiences, [][]string{{Audience}}) {
		t.Errorf("token reviews with audiences %q, want one with %q through the manager's client", audiences, Audience)
	}
}

func TestRegisterReconcilersAddsTheSourceProviderController(t *testing.T) {
	scheme, err := newScheme()
	if err != nil {
		t.Fatal(err)
	}
	var logged []string
	skip := true
	// A manager that is never started: its address is unroutable, it binds
	// no port and it contacts no cluster.
	mgr, err := ctrl.NewManager(&rest.Config{Host: "http://127.0.0.1:1"}, ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress: "0",
		Controller:             ctrlconfig.Controller{SkipNameValidation: &skip},
		Logger:                 funcr.New(func(_, args string) { logged = append(logged, args) }, funcr.Options{}),
	})
	if err != nil {
		t.Fatal(err)
	}
	rec := &recordingManager{Manager: mgr}
	cfg, err := loadConfig(getenv(fullEnv()))
	if err != nil {
		t.Fatal(err)
	}
	if err := registerReconcilers(rec, cfg); err != nil {
		t.Fatal(err)
	}
	var controllers []controller.Controller
	for _, r := range rec.added {
		if c, ok := r.(controller.Controller); ok {
			controllers = append(controllers, c)
		}
	}
	if len(controllers) != 1 {
		t.Fatalf("%d controllers added, want 1", len(controllers))
	}
	controllers[0].GetLogger().Info("probe")
	if len(logged) != 1 || !strings.Contains(logged[0], `"controller"="sourceprovider"`) ||
		!strings.Contains(logged[0], `"controllerKind"="SourceProvider"`) {
		t.Fatalf("controller logger values = %q, want the sourceprovider controller of SourceProvider", logged)
	}
}

// lockedInformers is the fake cache of controller-runtime behind a lock, so
// the test reads the informers the controller asked for without a data race.
type lockedInformers struct {
	*informertest.FakeInformers
	mu sync.Mutex
}

func (c *lockedInformers) GetInformer(ctx context.Context, obj client.Object, opts ...cache.InformerGetOption) (cache.Informer, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.FakeInformers.GetInformer(ctx, obj, opts...)
}

func (c *lockedInformers) GetInformerForKind(ctx context.Context, gvk schema.GroupVersionKind, opts ...cache.InformerGetOption) (cache.Informer, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.FakeInformers.GetInformerForKind(ctx, gvk, opts...)
}

func (c *lockedInformers) kinds() map[schema.GroupVersionKind]bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	kinds := map[schema.GroupVersionKind]bool{}
	for gvk := range c.InformersByGVK {
		kinds[gvk] = true
	}
	return kinds
}

// TestControllerWatchesSourceProvidersAndTheirJobs starts the manager on a
// fake cache, with no cluster: the started controller watches SourceProvider
// (its For kind) and batch/v1 Job (its Owns kind), so the end of a ping Job,
// or its deletion when the Job's time to live runs out, triggers a reconcile.
func TestControllerWatchesSourceProvidersAndTheirJobs(t *testing.T) {
	scheme, err := newScheme()
	if err != nil {
		t.Fatal(err)
	}
	informers := &lockedInformers{FakeInformers: &informertest.FakeInformers{Scheme: scheme}}
	skip := true
	mgr, err := ctrl.NewManager(&rest.Config{Host: "http://127.0.0.1:1"}, ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress: "0",
		Controller:             ctrlconfig.Controller{SkipNameValidation: &skip},
		Logger:                 funcr.New(func(_, _ string) {}, funcr.Options{}),
		NewCache: func(*rest.Config, cache.Options) (cache.Cache, error) {
			return informers, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfig(getenv(fullEnv()))
	if err != nil {
		t.Fatal(err)
	}
	if err := registerReconcilers(mgr, cfg); err != nil {
		t.Fatal(err)
	}
	providerKind, err := apiutil.GVKForObject(&migrationv1alpha1.SourceProvider{}, scheme)
	if err != nil {
		t.Fatal(err)
	}
	want := map[schema.GroupVersionKind]bool{providerKind: true, batchv1.SchemeGroupVersion.WithKind("Job"): true}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- mgr.Start(ctx) }()
	deadline := time.Now().Add(10 * time.Second)
	got := informers.kinds()
	for !reflect.DeepEqual(got, want) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
		got = informers.kinds()
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("manager stopped with %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Error("manager did not stop")
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("the started controller watches %v, want %v", got, want)
	}
}

func TestRunRefusesABadEnvironmentBeforeItReachesACluster(t *testing.T) {
	env := fullEnv()
	env["WORKER_IMAGE"] = "registry.example.test/vmcopy:latest"
	err := run(context.Background(), getenv(env), quiet())
	if err == nil || !strings.Contains(err.Error(), "does not name its image by digest") {
		t.Fatalf("run = %v, want the digest refusal", err)
	}
}

type stubReviewer struct {
	valid  bool
	err    error
	tokens []string
}

func (s *stubReviewer) Review(_ context.Context, token string) (bool, error) {
	s.tokens = append(s.tokens, token)
	return s.valid, s.err
}

func TestInternalEndpoint(t *testing.T) {
	const machines = "/internal/v1/providers/vc/machines"
	cases := []struct {
		name       string
		method     string
		path       string
		auth       string
		valid      bool
		reviewErr  error
		wantStatus int
		wantBody   string
		wantTokens []string
	}{
		{"no header", "GET", machines, "", true, nil, 401, `{"error":"unauthenticated"}`, nil},
		{"basic", "GET", machines, "Basic dTpw", true, nil, 401, `{"error":"unauthenticated"}`, nil},
		{"empty bearer", "GET", machines, "Bearer  ", true, nil, 401, `{"error":"unauthenticated"}`, nil},
		{"refused token", "GET", machines, "Bearer t-bad", false, nil, 401, `{"error":"unauthenticated"}`, []string{"t-bad"}},
		{"review failed", "GET", machines, "Bearer t-1", false, errors.New("apiserver down"), 503,
			`{"error":"token-review-failed"}`, []string{"t-1"}},
		{"machines", "GET", machines, "Bearer t-1", true, nil, 501, `{"error":"not-implemented"}`, []string{"t-1"}},
		{"lower-case scheme", "GET", machines, "bearer t-1", true, nil, 501, `{"error":"not-implemented"}`, []string{"t-1"}},
		{"upper-case scheme", "GET", machines, "BEARER t-1", true, nil, 501, `{"error":"not-implemented"}`, []string{"t-1"}},
		{"scheme without a token", "GET", machines, "Bearer", true, nil, 401, `{"error":"unauthenticated"}`, nil},
		{"other path", "GET", "/internal/v1/providers", "Bearer t-1", true, nil, 404, "", []string{"t-1"}},
		{"wrong method", "POST", machines, "Bearer t-1", true, nil, 405, "", []string{"t-1"}},
		{"refused before routing", "GET", "/elsewhere", "", true, nil, 401, `{"error":"unauthenticated"}`, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rv := &stubReviewer{valid: tc.valid, err: tc.reviewErr}
			req := httptest.NewRequest(tc.method, tc.path, nil)
			if tc.auth != "" {
				req.Header.Set("Authorization", tc.auth)
			}
			w := httptest.NewRecorder()
			internalHandler(rv, quiet()).ServeHTTP(w, req)
			if w.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d (body %q)", w.Code, tc.wantStatus, w.Body.String())
			}
			if tc.wantBody != "" {
				if got := strings.TrimSpace(w.Body.String()); got != tc.wantBody {
					t.Errorf("body = %q, want %q", got, tc.wantBody)
				}
				if ct := w.Header().Get("Content-Type"); ct != "application/json" {
					t.Errorf("content type = %q", ct)
				}
			}
			if !reflect.DeepEqual(rv.tokens, tc.wantTokens) {
				t.Errorf("reviewed tokens = %q, want %q", rv.tokens, tc.wantTokens)
			}
		})
	}
}

func TestTokenReviewer(t *testing.T) {
	cases := []struct {
		name      string
		status    authenticationv1.TokenReviewStatus
		createErr error
		want      bool
		wantErr   bool
	}{
		{"valid for the audience", authenticationv1.TokenReviewStatus{Authenticated: true, Audiences: []string{"other", "vm-migration"}}, nil, true, false},
		{"another audience", authenticationv1.TokenReviewStatus{Authenticated: true, Audiences: []string{"other"}}, nil, false, false},
		{"no audience", authenticationv1.TokenReviewStatus{Authenticated: true}, nil, false, false},
		{"not authenticated", authenticationv1.TokenReviewStatus{Authenticated: false, Audiences: []string{"vm-migration"}}, nil, false, false},
		{"review not created", authenticationv1.TokenReviewStatus{}, errors.New("forbidden"), false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var sent []authenticationv1.TokenReviewSpec
			scheme, err := newScheme()
			if err != nil {
				t.Fatal(err)
			}
			c := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
				Create: func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.CreateOption) error {
					review, ok := obj.(*authenticationv1.TokenReview)
					if !ok {
						return errors.New("not a TokenReview")
					}
					sent = append(sent, review.Spec)
					if tc.createErr != nil {
						return tc.createErr
					}
					review.Status = tc.status
					return nil
				},
			}).Build()
			got, err := tokenReviewer{Client: c, Audience: Audience}.Review(context.Background(), "t-1")
			if (err != nil) != tc.wantErr || got != tc.want {
				t.Fatalf("review = %v, %v; want %v, error %v", got, err, tc.want, tc.wantErr)
			}
			want := []authenticationv1.TokenReviewSpec{{Token: "t-1", Audiences: []string{"vm-migration"}}}
			if !reflect.DeepEqual(sent, want) {
				t.Errorf("sent %+v, want %+v", sent, want)
			}
		})
	}
}

func TestInternalServerRunsOnEveryReplicaAndStops(t *testing.T) {
	s := internalServer{addr: "127.0.0.1:0", handler: http.NotFoundHandler()}
	if s.NeedLeaderElection() {
		t.Error("the internal endpoint waits for the leader election")
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Start(ctx) }()
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("start = %v after cancel, want nil", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the server did not stop")
	}
	if err := (internalServer{addr: "127.0.0.1:-1", handler: http.NotFoundHandler()}).Start(context.Background()); err == nil {
		t.Fatal("a bad address was accepted")
	}
}
