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
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/rest"
	toolscache "k8s.io/client-go/tools/cache"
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
	"github.com/openova-io/openova/products/vm-migration/internal/controller/maps"
	"github.com/openova-io/openova/products/vm-migration/internal/controller/plan"
	"github.com/openova-io/openova/products/vm-migration/internal/controller/provider"
	landingmodule "github.com/openova-io/openova/products/vm-migration/internal/landing"
	"github.com/openova-io/openova/products/vm-migration/internal/validate"
)

const (
	testWorker = "registry.example.test/vm-migration/vmcopy@sha256:0000000000000000000000000000000000000000000000000000000000000000"
	// chartLanding is what the chart renders into LANDING_JSON from its
	// default landing values (helm's toJson sorts the keys).
	chartLanding = `{"applyTimeoutSeconds":1800,"enabled":false,"firmware":["bios"],"fixedAddress":true,` +
		`"image":"","machineImages":{},"maxDisksPerWorker":0,"moduleSource":"","rehearsalCidr":"","rehearsalSubnetId":"",` +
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
			MachineImages:       map[string]landingmodule.MachineImage{},
		},
		Database: validate.DefaultDatabasePattern,
	}
	if !reflect.DeepEqual(cfg, want) {
		t.Fatalf("config =\n%+v\nwant\n%+v", cfg, want)
	}
}

func TestLoadConfigTrimsAndTakesTheOpenBaoOverride(t *testing.T) {
	env := fullEnv()
	env["WORKER_POOL"] = "  migration-large \n"
	env["OPENBAO_ADDRESS"] = " https://openbao.example.test:8200 "
	env["DATABASE_NAME_PATTERN"] = " ^db- \n"
	env["WORKER_DEADLINE_SECONDS"] = " 172800 "
	env["SNAPSHOTS_STALE_AFTER_MINUTES"] = "45\n"
	env["LANDING_JSON"] = `{"enabled":true,"moduleSource":"git::https://git.example.test/landing.git?ref=v1",` +
		`"varFiles":[{"source":"Inline","format":"HCL","inline":"x = 1"}],"volumeMode":"Filesystem",` +
		`"maxDisksPerWorker":2,"firmware":["bios","efi"],"fixedAddress":false,"securityGroupIds":["sg-1"],` +
		`"rehearsalSubnetId":"subnet-9","rehearsalCidr":"10.9.0.0/24","applyTimeoutSeconds":600,` +
		`"image":"img","machineImages":{"img":{"refs":{"native":"r"}}}}`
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
	if cfg.Database != "^db-" {
		t.Errorf("database name pattern = %q, want the custom pattern ^db-", cfg.Database)
	}
	if mc := migrationConfig(cfg); mc.DeadlineSeconds != 172800 || mc.StaleAfterMinutes != 45 {
		t.Errorf("the Migration reconciler gets a deadline of %d s and a snapshot age of %d min, want 172800 and 45", mc.DeadlineSeconds, mc.StaleAfterMinutes)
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
		{"enabled without image", map[string]string{"LANDING_JSON": `{"enabled":true,"moduleSource":"git::m","volumeMode":"Block","maxDisksPerWorker":1,"image":" "}`},
			"landing.image is empty while landing.enabled is true"},
		{"negative disks", map[string]string{"LANDING_JSON": `{"volumeMode":"Block","maxDisksPerWorker":-1}`},
			"landing.maxDisksPerWorker is -1, below 0"},
		{"volume mode", map[string]string{"LANDING_JSON": `{"volumeMode":"block"}`},
			`landing.volumeMode is "block", not Block or Filesystem`},
		{"no volume mode", map[string]string{"LANDING_JSON": `{}`}, `landing.volumeMode is "", not Block or Filesystem`},
		{"firmware", map[string]string{"LANDING_JSON": `{"volumeMode":"Block","firmware":["bios","uefi"]}`},
			`landing.firmware names "uefi", not bios or efi`},
		{"subnet without range", map[string]string{"LANDING_JSON": `{"volumeMode":"Block","rehearsalSubnetId":"subnet-9"}`},
			"landing.rehearsalSubnetId is set without landing.rehearsalCidr"},
		{"database pattern that does not compile", map[string]string{"DATABASE_NAME_PATTERN": "(db"},
			`DATABASE_NAME_PATTERN "(db" is not a regular expression`},
		{"worker deadline of 0", map[string]string{"WORKER_DEADLINE_SECONDS": "0"}, `WORKER_DEADLINE_SECONDS "0" is not a whole number above 0`},
		{"worker deadline in exponent form", map[string]string{"WORKER_DEADLINE_SECONDS": "1e+06"}, `WORKER_DEADLINE_SECONDS "1e+06" is not a whole number above 0`},
		{"negative snapshot age", map[string]string{"SNAPSHOTS_STALE_AFTER_MINUTES": "-5"}, `SNAPSHOTS_STALE_AFTER_MINUTES "-5" is not a whole number above 0`},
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
		"landing.image is empty while landing.enabled is true",
		"landing.rehearsalSubnetId is set without landing.rehearsalCidr",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not contain %q", err, want)
		}
	}
}

func TestLandingRulesAccept(t *testing.T) {
	for name, l := range map[string]landing{
		"enabled with disks": {Enabled: true, ModuleSource: "git::m", VolumeMode: "Block", MaxDisksPerWorker: 2, Firmware: []string{"bios", "efi"},
			Image: "ubuntu-22", MachineImages: ubuntu()},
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
// out client, as the client and as the API reader, when it is set.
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

func (m *recordingManager) GetAPIReader() client.Reader {
	if m.client != nil {
		return m.client
	}
	return m.Manager.GetAPIReader()
}

func TestSetupManagerAddsTheChecksAndTheInternalServer(t *testing.T) {
	scheme, err := newScheme()
	if err != nil {
		t.Fatal(err)
	}
	skip := true
	informers := &lockedInformers{FakeInformers: &informertest.FakeInformers{Scheme: scheme}}
	// A manager that is never started, as in the test above, on a fake cache:
	// a field index asks the cache for its informer when it is added.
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
	if err := setupManager(rec, cfg, discoveryOf(allResources...), quiet()); err != nil {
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
	// setupManager registers the reconcilers itself.
	// The migration controller starts whatever the landing switch says.
	if len(controllers) != 6 {
		t.Errorf("%d controllers added by setupManager, want the source provider, network map, storage map, migration plan, migration wave and migration controllers", len(controllers))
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
	// The machines handler reads the provider through the API reader, which
	// has none named vc.
	if w.Code != http.StatusNotFound || strings.TrimSpace(w.Body.String()) != `{"error":"provider-not-found"}` {
		t.Errorf("status = %d, body %q; want 404 provider-not-found", w.Code, w.Body.String())
	}
	if !reflect.DeepEqual(audiences, [][]string{{Audience}}) {
		t.Errorf("token reviews with audiences %q, want one with %q through the manager's client", audiences, Audience)
	}
}

// TestRegisterReconcilersAddsTheSourceProviderController keeps its name: the
// map and plan controllers it now also checks are added next to the provider
// one.
func TestRegisterReconcilersAddsTheSourceProviderController(t *testing.T) {
	scheme, err := newScheme()
	if err != nil {
		t.Fatal(err)
	}
	var logged []string
	skip := true
	informers := &lockedInformers{FakeInformers: &informertest.FakeInformers{Scheme: scheme}}
	// A manager that is never started: its address is unroutable, it binds
	// no port and it contacts no cluster; its cache is the fake one.
	mgr, err := ctrl.NewManager(&rest.Config{Host: "http://127.0.0.1:1"}, ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress: "0",
		Controller:             ctrlconfig.Controller{SkipNameValidation: &skip},
		Logger:                 funcr.New(func(_, args string) { logged = append(logged, args) }, funcr.Options{}),
		NewCache: func(*rest.Config, cache.Options) (cache.Cache, error) {
			return informers, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	rec := &recordingManager{Manager: mgr}
	cfg, err := loadConfig(getenv(fullEnv()))
	if err != nil {
		t.Fatal(err)
	}
	if err := registerReconcilers(rec, cfg, discoveryOf(allResources...), quiet()); err != nil {
		t.Fatal(err)
	}
	var controllers []controller.Controller
	for _, r := range rec.added {
		if c, ok := r.(controller.Controller); ok {
			controllers = append(controllers, c)
		}
	}
	want := [][2]string{{"sourceprovider", "SourceProvider"}, {"networkmap", "NetworkMap"}, {"storagemap", "StorageMap"},
		{"migrationplan", "MigrationPlan"}, {"migrationwave", "MigrationWave"}, {"migration", "Migration"}}
	if len(controllers) != len(want) {
		t.Fatalf("%d controllers added, want %d", len(controllers), len(want))
	}
	for i, c := range controllers {
		c.GetLogger().Info("probe")
		if len(logged) != i+1 || !strings.Contains(logged[i], `"controller"="`+want[i][0]+`"`) ||
			!strings.Contains(logged[i], `"controllerKind"="`+want[i][1]+`"`) {
			t.Fatalf("controller %d logger values = %q, want the %s controller of %s", i, logged, want[i][0], want[i][1])
		}
	}

	// The map controllers find the maps that name a provider or a storage
	// class through these indexes; each must extract the value it is named by.
	nm := &migrationv1alpha1.NetworkMap{Spec: migrationv1alpha1.NetworkMapSpec{Provider: "vc"}}
	sm := &migrationv1alpha1.StorageMap{Spec: migrationv1alpha1.StorageMapSpec{Provider: "vc", Map: []migrationv1alpha1.StorageMapEntry{
		{Destination: migrationv1alpha1.StorageDestination{StorageClass: "fast"}},
		{Destination: migrationv1alpha1.StorageDestination{StorageClass: "slow"}},
		{Destination: migrationv1alpha1.StorageDestination{StorageClass: "fast"}},
	}}}
	mp := &migrationv1alpha1.MigrationPlan{Spec: migrationv1alpha1.MigrationPlanSpec{
		Provider: "vc", Map: migrationv1alpha1.PlanMaps{Network: "nets", Storage: "disks"},
	}}
	wantIndexes := map[string][]string{
		"NetworkMap " + maps.ProviderField:      {"vc"},
		"StorageMap " + maps.ProviderField:      {"vc"},
		"StorageMap " + maps.StorageClassField:  {"fast", "slow"},
		"MigrationPlan " + plan.ProviderField:   {"vc"},
		"MigrationPlan " + plan.NetworkMapField: {"nets"},
		"MigrationPlan " + plan.StorageMapField: {"disks"},
	}
	samples := map[string]client.Object{"NetworkMap": nm, "StorageMap": sm, "MigrationPlan": mp}
	indexes := informers.fieldIndexes()
	got := map[string][]string{}
	for key, extract := range indexes {
		got[key] = extract(samples[strings.Fields(key)[0]])
	}
	if !reflect.DeepEqual(got, wantIndexes) {
		t.Fatalf("field indexes extract %q, want %q", got, wantIndexes)
	}
}

func TestMapReconcilersReadPodsThroughTheAPIReader(t *testing.T) {
	scheme, err := newScheme()
	if err != nil {
		t.Fatal(err)
	}
	mgr, err := ctrl.NewManager(&rest.Config{Host: "http://127.0.0.1:1"}, ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress: "0",
		Logger:                 funcr.New(func(_, _ string) {}, funcr.Options{}),
	})
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfig(getenv(fullEnv()))
	if err != nil {
		t.Fatal(err)
	}
	nm, sm := mapReconcilers(mgr, cfg)
	want := maps.Config{Namespace: "vm-migration-system", WorkerImage: testWorker, WorkerPool: "migration"}
	if nm.Config != want || sm.Config != want {
		t.Errorf("configuration %+v and %+v, want %+v", nm.Config, sm.Config, want)
	}
	if nm.Client != mgr.GetClient() || sm.Client != mgr.GetClient() {
		t.Error("a map reconciler does not write through the manager's client")
	}
	// A cached pod can lag the Job seen finished; the API reader cannot.
	if nm.Pods != mgr.GetAPIReader() || sm.Pods != mgr.GetAPIReader() {
		t.Error("a map reconciler does not read pods through the manager's API reader")
	}
	if nm.Now != nil || sm.Now != nil {
		t.Error("a map reconciler runs on a clock other than the wall clock")
	}
}

// TestPlanReconcilerAndMachinesTakeTheConfiguration gives every field a value
// of its own, so a field left out of the wiring fails.
func TestPlanReconcilerAndMachinesTakeTheConfiguration(t *testing.T) {
	scheme, err := newScheme()
	if err != nil {
		t.Fatal(err)
	}
	mgr, err := ctrl.NewManager(&rest.Config{Host: "http://127.0.0.1:1"}, ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress: "0",
		Logger:                 funcr.New(func(_, _ string) {}, funcr.Options{}),
	})
	if err != nil {
		t.Fatal(err)
	}
	cfg := config{
		Namespace: "vm-migration-system", WriterRegion: "region-a", RegistryHost: "registry.example.test",
		WorkerImage: testWorker, WorkerPool: "migration", OpenBaoAddress: "https://openbao.example.test:8200",
		Landing: landing{Enabled: true, ModuleSource: "git::m", VolumeMode: "Block", MaxDisksPerWorker: 3, Firmware: []string{"bios", "efi"},
			Image: "ubuntu-22", MachineImages: ubuntu()},
		Database: "^db-",
	}
	asker, err := planAsker(mgr, cfg)
	if err != nil {
		t.Fatal(err)
	}
	log := quiet()
	plans, machines := planReconciler(asker), machinesOf(mgr, asker, log)
	want := plan.Config{
		Namespace: "vm-migration-system", WorkerImage: testWorker, WorkerPool: "migration", WriterRegion: "region-a",
		RegistryHost: "registry.example.test",
		Landing:      validate.Landing{Enabled: true, Image: "ubuntu-22", MaxDisksPerWorker: 3, Firmware: []string{"bios", "efi"}},
		Database:     "^db-",
	}
	for _, got := range []struct {
		who    string
		config plan.Config
		client client.Client
		pods   client.Reader
		logs   plan.Logs
	}{
		{"the plan reconciler", plans.Config, plans.Client, plans.Pods, plans.Logs},
		{"the machines endpoint", machines.Asker.Config, machines.Asker.Client, machines.Asker.Pods, machines.Asker.Logs},
	} {
		if !reflect.DeepEqual(got.config, want) {
			t.Errorf("%s is configured with\n%+v\nwant\n%+v", got.who, got.config, want)
		}
		if got.client != mgr.GetClient() {
			t.Errorf("%s does not write through the manager's client", got.who)
		}
		// A cached pod can lag the Job seen finished; the API reader cannot.
		if got.pods != mgr.GetAPIReader() {
			t.Errorf("%s does not read pods through the manager's API reader", got.who)
		}
		if l, ok := got.logs.(plan.PodLogs); !ok || l.Clientset == nil {
			t.Errorf("%s reads logs through %#v, want the Kubernetes API", got.who, got.logs)
		}
	}
	if plans.Now != nil {
		t.Error("the plan reconciler runs on a clock other than the wall clock")
	}
	if machines.Client != mgr.GetAPIReader() {
		t.Error("the machines endpoint does not read the provider through the manager's API reader")
	}
	if machines.Log != log {
		t.Error("the machines endpoint does not log to the controller's log")
	}
	if machines.Now == nil || reflect.ValueOf(machines.Now).Pointer() != reflect.ValueOf(time.Now).Pointer() {
		t.Error("the machines endpoint does not run on the wall clock")
	}
	if machines.Sleep == nil || reflect.ValueOf(machines.Sleep).Pointer() != reflect.ValueOf(sleep).Pointer() {
		t.Error("the machines endpoint does not wait with sleep")
	}
}

// lockedInformers is the fake cache of controller-runtime behind a lock, so
// the test reads the informers the controller asked for without a data race.
// Unlike the fake cache it keeps the field indexes added to it.
type lockedInformers struct {
	*informertest.FakeInformers
	mu      sync.Mutex
	indexes map[string]client.IndexerFunc
	// handlers counts the event handlers added to the informer of each kind:
	// one per watch of a started controller.
	handlers map[schema.GroupVersionKind]int
}

func (c *lockedInformers) IndexField(ctx context.Context, obj client.Object, field string, extract client.IndexerFunc) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	gvk, err := apiutil.GVKForObject(obj, c.Scheme)
	if err != nil {
		return err
	}
	if c.indexes == nil {
		c.indexes = map[string]client.IndexerFunc{}
	}
	c.indexes[gvk.Kind+" "+field] = extract
	return c.FakeInformers.IndexField(ctx, obj, field, extract)
}

func (c *lockedInformers) fieldIndexes() map[string]client.IndexerFunc {
	c.mu.Lock()
	defer c.mu.Unlock()
	indexes := map[string]client.IndexerFunc{}
	for key, extract := range c.indexes {
		indexes[key] = extract
	}
	return indexes
}

func (c *lockedInformers) GetInformer(ctx context.Context, obj client.Object, opts ...cache.InformerGetOption) (cache.Informer, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	i, err := c.FakeInformers.GetInformer(ctx, obj, opts...)
	if err != nil {
		return nil, err
	}
	gvk, err := apiutil.GVKForObject(obj, c.Scheme)
	if err != nil {
		return nil, err
	}
	return lockedInformer{Informer: i, cache: c, gvk: gvk}, nil
}

func (c *lockedInformers) GetInformerForKind(ctx context.Context, gvk schema.GroupVersionKind, opts ...cache.InformerGetOption) (cache.Informer, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	i, err := c.FakeInformers.GetInformerForKind(ctx, gvk, opts...)
	if err != nil {
		return nil, err
	}
	return lockedInformer{Informer: i, cache: c, gvk: gvk}, nil
}

// handlersOf is the count of event handlers added to the informer of gvk.
func (c *lockedInformers) handlersOf(gvk schema.GroupVersionKind) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.handlers[gvk]
}

// lockedInformer is a fake informer behind the lock of its cache: controllers
// that watch the same kind add their event handlers to its one informer at the
// same time, and the fake informer appends them without a lock of its own.
type lockedInformer struct {
	cache.Informer
	cache *lockedInformers
	gvk   schema.GroupVersionKind
}

func (i lockedInformer) AddEventHandler(h toolscache.ResourceEventHandler) (toolscache.ResourceEventHandlerRegistration, error) {
	i.cache.mu.Lock()
	defer i.cache.mu.Unlock()
	if i.cache.handlers == nil {
		i.cache.handlers = map[schema.GroupVersionKind]int{}
	}
	i.cache.handlers[i.gvk]++
	return i.Informer.AddEventHandler(h)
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

// TestControllerWatchesSourceProvidersAndTheirJobs starts the manager on
// a fake cache, with no cluster. The started controllers watch SourceProvider,
// the two map kinds and MigrationPlan (their For kinds) and batch/v1 Job
// (their Owns kind), so the end of a helper Job, or its deletion when the
// Job's time to live runs out, triggers a reconcile; the map controllers also
// watch SourceProvider and StorageClass, and the plan controller the provider
// and the maps, so a change of one checks the objects that name it again. No
// controller watches pods.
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
	if err := registerReconcilers(mgr, cfg, discoveryOf(allResources...), quiet()); err != nil {
		t.Fatal(err)
	}
	kind := migrationv1alpha1.GroupVersion.WithKind
	want := map[schema.GroupVersionKind]bool{
		kind("SourceProvider"): true, kind("NetworkMap"): true, kind("StorageMap"): true, kind("MigrationPlan"): true,
		kind("MigrationWave"): true, kind("Migration"): true,
		batchv1.SchemeGroupVersion.WithKind("Job"):            true,
		storagev1.SchemeGroupVersion.WithKind("StorageClass"): true,
		// The migration controller, which starts whatever the landing switch
		// says, also watches the copy's pods and claims and the Workspaces.
		{Version: "v1", Kind: "Pod"}:                                            true,
		{Version: "v1", Kind: "PersistentVolumeClaim"}:                          true,
		{Group: "opentofu.m.upbound.io", Version: "v1beta1", Kind: "Workspace"}: true,
	}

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

// listed stands for the machines handler: it answers with the provider the
// route named.
var listed = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{"provider": r.PathValue("name")})
})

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
		{"machines", "GET", machines, "Bearer t-1", true, nil, 200, `{"provider":"vc"}`, []string{"t-1"}},
		{"lower-case scheme", "GET", machines, "bearer t-1", true, nil, 200, `{"provider":"vc"}`, []string{"t-1"}},
		{"upper-case scheme", "GET", machines, "BEARER t-1", true, nil, 200, `{"provider":"vc"}`, []string{"t-1"}},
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
			internalHandler(rv, listed, quiet()).ServeHTTP(w, req)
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

// TestLoadConfigRefusesAVariableFileOfASecret: the controller holds no
// credential, so it does not start with a landing variable file that reads a
// Secret; ConfigMaps and inline files are accepted.
func TestLoadConfigRefusesAVariableFileOfASecret(t *testing.T) {
	landingWith := func(files string) map[string]string {
		env := fullEnv()
		env["LANDING_JSON"] = `{"volumeMode":"Block","varFiles":[` + files + `]}`
		return env
	}
	configMap := `{"source":"ConfigMapKey","format":"JSON","configMapKeyRef":{"name":"infrastructure-facts","key":"facts.auto.tfvars.json"}}`
	refused := `{"source":"SecretKey","format":"JSON","secretKeyRef":{"name":"sovereign-base-secret-inputs","key":"secret.auto.tfvars.json"}}`
	if _, err := loadConfig(getenv(landingWith(configMap + `,{"source":"Inline","inline":"x = 1"}`))); err != nil {
		t.Fatalf("a ConfigMap and an inline file are refused: %v", err)
	}
	_, err := loadConfig(getenv(landingWith(configMap + "," + refused)))
	if want := "landing.varFiles[1] reads a Secret: the migration controller holds no credential"; err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("a Secret variable file gives %v; want %q", err, want)
	}
}

// TestMigrationConfigTakesTheAddressRule: landing.fixedAddress reaches the
// Migration reconciler, which decides by it whose address a landed machine
// keeps.
func TestMigrationConfigTakesTheAddressRule(t *testing.T) {
	for value, fixed := range map[string]bool{"true": true, "false": false} {
		env := fullEnv()
		env["LANDING_JSON"] = `{"volumeMode":"Block","fixedAddress":` + value + `}`
		cfg, err := loadConfig(getenv(env))
		if err != nil {
			t.Fatal(err)
		}
		if got := migrationConfig(cfg).FixedAddress; got != fixed {
			t.Errorf("landing.fixedAddress %s reaches the Migration reconciler as %v", value, got)
		}
	}
}
