package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"gopkg.in/yaml.v3"
	batchv1 "k8s.io/api/batch/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/cache/informertest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlconfig "sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/apis/v1alpha1"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/jointoken"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/operations"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/runner"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/modelkeys"
)

func TestParseControllers(t *testing.T) {
	for value, want := range map[string][]string{
		"inventory": {"inventory"}, "operations": {"operations"}, "operations, inventory": {"inventory", "operations"},
	} {
		if got, err := parseControllers(value); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("parseControllers(%q) = %v, %v; want %v", value, got, err, want)
		}
	}
	for _, bad := range []string{"", "patching", "inventory,inventory", "inventory,", " "} {
		if got, err := parseControllers(bad); err == nil {
			t.Errorf("parseControllers(%q) = %v, want an error", bad, got)
		}
	}
}

func TestRunRefusesUnknownController(t *testing.T) {
	if err := run([]string{"--controllers=patching"}); err == nil {
		t.Fatal("run accepted a controller this binary does not have")
	}
	if err := run(nil); err == nil {
		t.Fatal("run accepted an empty --controllers")
	}
}

func TestOperationsNeedsItsSettings(t *testing.T) {
	err := run([]string{"--controllers=operations"})
	if err == nil || !strings.Contains(err.Error(), "the controller operations needs --job-namespace") {
		t.Fatalf("run started the controller operations without its flags: %v", err)
	}
	good := operations.Settings{JobNamespace: "machine-ops", RunnerImage: "registry.example/machine-runner@sha256:0", EvidenceEndpoint: "https://s3.example",
		EvidenceRegion: "region-1", EvidenceBucket: "machine-evidence", Retention: 720 * time.Hour}
	if err := checkSettings(good); err != nil {
		t.Fatalf("checkSettings refused complete settings: %v", err)
	}
	withDB := good
	withDB.VulnerabilityDB = "harbor.example:8443/proxy/aquasecurity/trivy-db:2"
	if err := checkSettings(withDB); err != nil {
		t.Fatalf("checkSettings refused a database repository: %v", err)
	}
	inCluster := good
	inCluster.EvidenceEndpoint = "http://seaweedfs-s3.seaweedfs.svc.cluster.local:8333"
	if err := checkSettings(inCluster); err != nil {
		t.Fatalf("checkSettings refused plain http to a service of the cluster: %v", err)
	}
	for name, bad := range map[string]func(s operations.Settings) operations.Settings{
		"no job namespace": func(s operations.Settings) operations.Settings { s.JobNamespace = ""; return s },
		"no runner image":  func(s operations.Settings) operations.Settings { s.RunnerImage = ""; return s },
		"no endpoint":      func(s operations.Settings) operations.Settings { s.EvidenceEndpoint = ""; return s },
		"plain http":       func(s operations.Settings) operations.Settings { s.EvidenceEndpoint = "http://s3.example"; return s },
		"no region":        func(s operations.Settings) operations.Settings { s.EvidenceRegion = ""; return s },
		"no bucket":        func(s operations.Settings) operations.Settings { s.EvidenceBucket = ""; return s },
		"no retention":     func(s operations.Settings) operations.Settings { s.Retention = 0; return s },
		"a database repository that is a URL": func(s operations.Settings) operations.Settings {
			s.VulnerabilityDB = "https://registry.example/trivy-db"
			return s
		},
	} {
		if checkSettings(bad(good)) == nil {
			t.Errorf("checkSettings accepted settings with %s", name)
		}
	}
}

func TestRematchScheduleIsChecked(t *testing.T) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	if _, err := parseRematch(operations.DefaultRematchSchedule, now); err != nil {
		t.Fatalf("the default rematch schedule was refused: %v", err)
	}
	for _, bad := range []string{"", "30 3 * *", "61 3 * * *", "0 0 31 2 *"} {
		if _, err := parseRematch(bad, now); err == nil || !strings.HasPrefix(err.Error(), "--rematch-schedule: ") {
			t.Errorf("parseRematch(%q) = %v, want an error naming --rematch-schedule", bad, err)
		}
	}
}

// The kit slot that installs bp-machine-operations, and the chart's values, from the root of
// the repository.
var (
	kitSlot     = filepath.Join("..", "..", "..", "..", "..", "..", "clusters", "_template", "bootstrap-kit", "64-bp-machine-operations.yaml")
	chartValues = filepath.Join("..", "..", "..", "..", "..", "..", "platform", "machine-operations", "chart", "values.yaml")
	// kitVariable is a variable of Flux's substitution with its default, ${NAME:=default}.
	kitVariable = regexp.MustCompile(`\$\{([A-Z][A-Z0-9_]*):=([^}]*)\}`)
)

// kitValues reads the values of the HelmRelease of the kit slot after Flux's substitution:
// each ${NAME:=default} becomes vars[NAME], or its default when vars has no NAME.
func kitValues(t *testing.T, vars map[string]string) (namespace string, v kitSlotValues) {
	t.Helper()
	data, err := os.ReadFile(kitSlot) // #nosec G304 -- a fixed path of the repository
	if err != nil {
		t.Fatal(err)
	}
	data = kitVariable.ReplaceAllFunc(data, func(m []byte) []byte {
		sub := kitVariable.FindSubmatch(m)
		if value, ok := vars[string(sub[1])]; ok {
			return []byte(value)
		}
		return sub[2]
	})
	releases := 0
	for dec := yaml.NewDecoder(bytes.NewReader(data)); ; {
		var doc struct {
			Kind string `yaml:"kind"`
			Spec struct {
				TargetNamespace string        `yaml:"targetNamespace"`
				Values          kitSlotValues `yaml:"values"`
			} `yaml:"spec"`
		}
		if err := dec.Decode(&doc); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Fatalf("%s: %v", kitSlot, err)
		}
		if doc.Kind == "HelmRelease" {
			releases++
			namespace, v = doc.Spec.TargetNamespace, doc.Spec.Values
		}
	}
	if releases != 1 {
		t.Fatalf("%s holds %d HelmReleases, want 1", kitSlot, releases)
	}
	return namespace, v
}

// kitSlotValues are the values of the chart that the operations controller and its runner
// Jobs read (templates/deployment-operations.yaml); a value the kit slot does not set keeps
// the chart's default.
type kitSlotValues struct {
	Image  string `yaml:"image"`
	Runner struct {
		Image string `yaml:"image"`
	} `yaml:"runner"`
	Evidence struct {
		Endpoint string `yaml:"endpoint"`
		Region   string `yaml:"region"`
		Bucket   string `yaml:"bucket"`
	} `yaml:"evidence"`
	Runs struct {
		Retention string `yaml:"retention"`
	} `yaml:"runs"`
	VulnerabilityDb struct {
		Repository string `yaml:"repository"`
	} `yaml:"vulnerabilityDb"`
	Rematch struct {
		Schedule string `yaml:"schedule"`
	} `yaml:"rematch"`
	Events struct {
		NatsURL string `yaml:"natsURL"`
	} `yaml:"events"`
}

// TestKitSlotSettingsAreAccepted reads the HelmRelease of the kit slot that installs
// bp-machine-operations, with the chart's defaults for what it leaves out, and checks that
// the operations controller accepts the settings the chart passes it
// (templates/deployment-operations.yaml), and that the runner accepts the arguments of
// the match Job and of the Job of a node that the controller builds from them. A setting
// either refuses, such as an endpoint, stops the controller at start or fails every scan.
// It reads the slot with the defaults of its variables and with the values of contract C5.
//
// The slot names the catalyst-api and the machine-runner image by the tag of the commit
// each was built from. The acceptance of INF-160 runs this test on the source of each of
// those commits, so it judges the controller and the runner that the slot runs.
func TestKitSlotSettingsAreAccepted(t *testing.T) {
	data, err := os.ReadFile(chartValues) // #nosec G304 -- a fixed path of the repository
	if err != nil {
		t.Fatal(err)
	}
	var chart kitSlotValues
	if err := yaml.Unmarshal(data, &chart); err != nil {
		t.Fatalf("%s: %v", chartValues, err)
	}
	contract := map[string]string{"LOCAL_REGISTRY_HOST": "registry.sov.example.test", "REGISTRY_PATH_VULN_DB": "proxy-vulndb/aquasecurity/trivy-db"}
	for name, vars := range map[string]map[string]string{"the defaults": {}, "contract C5": contract} {
		namespace, v := kitValues(t, vars)
		retention, rematch := v.Runs.Retention, v.Rematch.Schedule
		if retention == "" {
			retention = chart.Runs.Retention
		}
		if rematch == "" {
			rematch = chart.Rematch.Schedule
		}
		keep, err := time.ParseDuration(retention)
		if err != nil {
			t.Fatalf("%s: runs.retention %q: %v", name, retention, err)
		}
		s := operations.Settings{JobNamespace: namespace, RunnerImage: v.Runner.Image, EvidenceEndpoint: v.Evidence.Endpoint,
			EvidenceRegion: v.Evidence.Region, EvidenceBucket: v.Evidence.Bucket, Retention: keep, VulnerabilityDB: v.VulnerabilityDb.Repository}
		if err := checkSettings(s); err != nil {
			t.Errorf("with %s the operations controller refuses the settings of %s: %v", name, kitSlot, err)
		}
		if _, err := parseRematch(rematch, time.Now()); err != nil {
			t.Errorf("with %s the operations controller refuses the rematch schedule: %v", name, err)
		}
		natsURL := v.Events.NatsURL
		if natsURL == "" {
			natsURL = chart.Events.NatsURL
		}
		if hold, err := migrationHold(natsURL); err != nil || hold == nil {
			t.Errorf("with %s the operations controller holds no machine under migration with events.natsURL %q: %v", name, natsURL, err)
		}
		if name == "contract C5" && s.VulnerabilityDB != "registry.sov.example.test/proxy-vulndb/aquasecurity/trivy-db" {
			t.Errorf("with %s vulnerabilityDb.repository is %q, not the repository of contract C5", name, s.VulnerabilityDB)
		}
		run := &v1alpha1.MachineRun{ObjectMeta: metav1.ObjectMeta{Namespace: "catalyst-infra", Name: "nodes-1"}}
		m := &v1alpha1.Machine{ObjectMeta: metav1.ObjectMeta{Namespace: "catalyst-infra", Name: "cp-1"}, Spec: v1alpha1.MachineSpec{ExternalID: "cp-1"},
			Status: v1alpha1.MachineStatus{OS: &v1alpha1.OS{Family: "ubuntu", Version: "24.04"}}}
		jobs := []*batchv1.Job{
			s.MatchJob(run, []string{"catalyst-infra/cp-1/nodes-1/sbom.cdx.json"}),
			s.NodeJob(run, m, []operations.Task{{Name: runner.TaskInventory, Args: s.TaskArgs(runner.TaskInventory, run, m, "", nil)}}),
		}
		for _, job := range jobs {
			for _, c := range job.Spec.Template.Spec.Containers {
				if _, err := runner.ParseArgs(c.Args); err != nil {
					t.Errorf("with %s the runner refuses the arguments of container %s of Job %s: %v", name, c.Name, job.Name, err)
				}
				if c.Image != v.Runner.Image {
					t.Errorf("with %s container %s of Job %s runs %q, not runner.image", name, c.Name, job.Name, c.Image)
				}
			}
		}
	}
	_, v := kitValues(t, nil)
	if !regexp.MustCompile(`^ghcr\.io/openova-io/openova/catalyst-api:[0-9a-f]{7}$`).MatchString(v.Image) {
		t.Errorf("%s gives image %q, not the catalyst-api image of a commit", kitSlot, v.Image)
	}
	if !regexp.MustCompile(`^ghcr\.io/openova-io/openova/machine-runner:[0-9a-f]{7}@sha256:[0-9a-f]{64}$`).MatchString(v.Runner.Image) {
		t.Errorf("%s gives runner.image %q, not the machine-runner image of a commit by its tag and digest", kitSlot, v.Runner.Image)
	}
}

// watchedKinds is a fake informer cache that records the kind of every informer a
// controller's watch asks for. The fake itself is not safe for concurrent use, and the
// watches of a controller start at once, so every call is serialized.
type watchedKinds struct {
	*informertest.FakeInformers
	mu    sync.Mutex
	kinds map[string]bool
}

func (w *watchedKinds) GetInformer(ctx context.Context, obj client.Object, opts ...cache.InformerGetOption) (cache.Informer, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if gvks, _, err := w.Scheme.ObjectKinds(obj); err == nil && len(gvks) > 0 {
		w.kinds[gvks[0].GroupKind().String()] = true
	}
	return w.FakeInformers.GetInformer(ctx, obj, opts...)
}

// take returns the kinds watched since the last call, sorted, and forgets them.
func (w *watchedKinds) take() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	kinds := make([]string, 0, len(w.kinds))
	for kind := range w.kinds {
		kinds = append(kinds, kind)
	}
	sort.Strings(kinds)
	w.kinds = map[string]bool{}
	return kinds
}

// recordingManager keeps every runnable added to the manager, the controllers among them.
type recordingManager struct {
	manager.Manager
	added []manager.Runnable
}

func (m *recordingManager) Add(r manager.Runnable) error {
	m.added = append(m.added, r)
	return m.Manager.Add(r)
}

// TestOperationsRegistersThePatchControllers sets up the controllers of "operations" on a
// manager whose cache is a fake, so no cluster is reached: the PatchPolicy, MaintenanceWindow
// and patch run controllers must be registered, each with the client it reads and writes
// through, and each must watch the kinds its reconcile depends on. A controller's watches are
// started by its warm-up, which returns once every watch holds its informer.
func TestOperationsRegistersThePatchControllers(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	informers := &watchedKinds{FakeInformers: &informertest.FakeInformers{Scheme: scheme}, kinds: map[string]bool{}}
	skipNameValidation, warmup := true, true
	mgr, err := ctrl.NewManager(&rest.Config{Host: "http://127.0.0.1:1"}, ctrl.Options{
		Scheme:                 scheme,
		Logger:                 logr.Discard(),
		Metrics:                metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress: "0",
		Controller:             ctrlconfig.Controller{SkipNameValidation: &skipNameValidation, EnableWarmup: &warmup},
		NewCache:               func(*rest.Config, cache.Options) (cache.Cache, error) { return informers, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	rec := &recordingManager{Manager: mgr}
	s := operations.Settings{JobNamespace: "machine-ops", RunnerImage: "registry.example/machine-runner@sha256:0", EvidenceEndpoint: "https://s3.example",
		EvidenceRegion: "region-1", EvidenceBucket: "machine-evidence", Retention: 720 * time.Hour}
	rematch, err := operations.ParseSchedule(operations.DefaultRematchSchedule)
	if err != nil {
		t.Fatal(err)
	}
	const hosted = `{"registry.example":{"^a/(.*)":"b/$1"}}`
	if err := setupOperations(rec, controllerFlags{ops: s, rematch: rematch, rematchText: operations.DefaultRematchSchedule, hostedRewrites: hosted}); err != nil {
		t.Fatalf("setupOperations: %v", err)
	}

	controllers := map[string]controller.Controller{}
	for _, r := range rec.added {
		if c, ok := r.(controller.Controller); ok {
			controllers[reflect.ValueOf(c).Elem().FieldByName("Name").String()] = c
		}
	}
	reconciler := func(name string) interface{} {
		c, ok := controllers[name]
		if !ok {
			t.Fatalf("the controller %q is not registered with the manager", name)
		}
		return reflect.ValueOf(c).Elem().FieldByName("Do").Interface()
	}
	if r, ok := reconciler("patch-policy").(*operations.PatchPolicyReconciler); !ok || r.Client == nil {
		t.Errorf("the controller patch-policy reconciles with %#v, not a PatchPolicyReconciler with a client", reconciler("patch-policy"))
	}
	if r, ok := reconciler("maintenance-window").(*operations.MaintenanceWindowReconciler); !ok || r.Client == nil {
		t.Errorf("the controller maintenance-window reconciles with %#v, not a MaintenanceWindowReconciler with a client", reconciler("maintenance-window"))
	}
	store := operations.BucketStore{Endpoint: s.EvidenceEndpoint, Region: s.EvidenceRegion, Bucket: s.EvidenceBucket, BindingDir: operations.EvidenceMountPath}
	switch r, ok := reconciler("machine-patch-run").(*operations.PatchRunReconciler); {
	case !ok || r.RunReconciler == nil:
		t.Errorf("the controller machine-patch-run reconciles with %#v, not a PatchRunReconciler over a run reconciler", reconciler("machine-patch-run"))
	case r.Client == nil || r.Reader == nil:
		t.Errorf("the patch run reconciler has the client %v and the reader %v; it needs both", r.Client, r.Reader)
	case r.Store != store || !reflect.DeepEqual(r.Settings, s):
		t.Errorf("the patch run reconciler has the store %#v and the settings %#v, not %#v and %#v", r.Store, r.Settings, store, s)
	}

	switch r, ok := reconciler("machine-test-run").(*operations.TestRunReconciler); {
	case !ok || r.RunReconciler == nil:
		t.Errorf("the controller machine-test-run reconciles with %#v, not a TestRunReconciler over a run reconciler", reconciler("machine-test-run"))
	case r.Client == nil || r.Reader == nil || r.Store != store || !reflect.DeepEqual(r.Settings, s):
		t.Errorf("the test run reconciler has the client %v, the reader %v, the store %#v and the settings %#v", r.Client, r.Reader, r.Store, r.Settings)
	}
	switch r, ok := reconciler("machine-test-scope").(*operations.TestScopeReconciler); {
	case !ok || r.RunReconciler == nil:
		t.Errorf("the controller machine-test-scope reconciles with %#v, not a TestScopeReconciler over a run reconciler", reconciler("machine-test-scope"))
	case r.Client == nil || !reflect.DeepEqual(r.Settings, s):
		t.Errorf("the test scope reconciler has the client %v and the settings %#v", r.Client, r.Settings)
	}

	if r, ok := reconciler("machine-worker").(*operations.WorkerReconciler); !ok || r.RunReconciler == nil || string(r.HostedRewrites) != hosted {
		t.Errorf("the controller machine-worker reconciles with %#v", reconciler("machine-worker"))
	}

	runs, windows, policies := v1alpha1.MachineRunKind.GroupKind().String(), v1alpha1.MaintenanceWindowKind.GroupKind().String(), v1alpha1.PatchPolicyKind.GroupKind().String()
	for name, want := range map[string][]string{
		"patch-policy":       {runs, windows, policies},
		"maintenance-window": {windows},
		"machine-patch-run":  {"Job.batch", runs, windows},
		"machine-test-run":   {"Job.batch", runs, windows, v1alpha1.TestScopeKind.GroupKind().String()},
		"machine-test-scope": {windows, v1alpha1.TestScopeKind.GroupKind().String()},
		"machine-worker":     {"Job.batch", v1alpha1.MachineWorkerKind.GroupKind().String(), "Node"},
	} {
		informers.take()
		warm, ok := controllers[name].(interface{ Warmup(context.Context) error })
		if !ok {
			t.Fatalf("the controller %q cannot start its watches before the manager starts", name)
		}
		ctx, cancel := context.WithCancel(context.Background())
		err := warm.Warmup(ctx)
		cancel()
		if err != nil {
			t.Fatalf("starting the watches of %q: %v", name, err)
		}
		if got := informers.take(); !reflect.DeepEqual(got, want) {
			t.Errorf("the controller %q watches %v, not %v", name, got, want)
		}
	}
}

// TestJoinTokensRegistersBothMakers sets up "join-tokens" as main does: the loop of the
// pools' token, on the leader alone and with a reader past the cache, and the controller of
// the tokens of enrolled machines, which logs in to OpenBao as its own role. Both take the
// cluster's certificate from the file every Pod gets.
func TestJoinTokensRegistersBothMakers(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	skipNameValidation := true
	mgr, err := ctrl.NewManager(&rest.Config{Host: "http://127.0.0.1:1"}, ctrl.Options{
		Scheme: scheme, Logger: logr.Discard(), Metrics: metricsserver.Options{BindAddress: "0"}, HealthProbeBindAddress: "0",
		Controller: ctrlconfig.Controller{SkipNameValidation: &skipNameValidation},
		NewCache: func(*rest.Config, cache.Options) (cache.Cache, error) {
			return &informertest.FakeInformers{Scheme: scheme}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	rec := &recordingManager{Manager: mgr}
	const addr = "https://openbao.openbao.svc.cluster.local:8202"
	if err := setupJoinTokens(rec, addr); err != nil {
		t.Fatal(err)
	}
	var pools *jointoken.Pools
	var workers *jointoken.Workers
	for _, r := range rec.added {
		switch r := r.(type) {
		case *jointoken.Pools:
			pools = r
		case controller.Controller:
			workers, _ = reflect.ValueOf(r).Elem().FieldByName("Do").Interface().(*jointoken.Workers)
		}
	}
	if pools == nil || workers == nil || len(rec.added) != 2 {
		t.Fatalf("join-tokens registers %d runnables, the pools %v and the workers %v", len(rec.added), pools, workers)
	}
	if !pools.NeedLeaderElection() || pools.Client == nil || pools.Reader == nil || pools.CA == nil || pools.Events == nil || pools.Now != nil {
		t.Errorf("the maker of the pools' token is %+v", pools)
	}
	vault, _ := workers.Vault.(*modelkeys.Bao)
	if workers.Client == nil || workers.CA == nil || workers.Events == nil || vault == nil || vault.Role != "machine-join-tokens" || vault.Addr != addr {
		t.Errorf("the maker of the machines' tokens is %+v with the store %+v", workers, vault)
	}
}

// TestOperationsErasesEnrolCredentialsThroughOpenBao sets up "operations" as main does: with an
// OpenBao address the run reconciler erases the one-time credential of an enrol run through
// OpenBao, logged in as role machine-controller with the projected token; without one it has
// no eraser.
func TestOperationsErasesEnrolCredentialsThroughOpenBao(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	for _, addr := range []string{"http://openbao.openbao.svc.cluster.local:8200", ""} {
		skipNameValidation := true
		mgr, err := ctrl.NewManager(&rest.Config{Host: "http://127.0.0.1:1"}, ctrl.Options{
			Scheme: scheme, Logger: logr.Discard(), Metrics: metricsserver.Options{BindAddress: "0"}, HealthProbeBindAddress: "0",
			Controller: ctrlconfig.Controller{SkipNameValidation: &skipNameValidation},
			NewCache: func(*rest.Config, cache.Options) (cache.Cache, error) {
				return &informertest.FakeInformers{Scheme: scheme}, nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		rec := &recordingManager{Manager: mgr}
		s := operations.Settings{JobNamespace: "machine-ops", RunnerImage: "registry.example/machine-runner@sha256:0", OpenBaoAddress: addr, Retention: 720 * time.Hour}
		rematch, err := operations.ParseSchedule(operations.DefaultRematchSchedule)
		if err != nil {
			t.Fatal(err)
		}
		if err := setupOperations(rec, controllerFlags{ops: s, rematch: rematch, rematchText: operations.DefaultRematchSchedule}); err != nil {
			t.Fatalf("setupOperations: %v", err)
		}
		var runs *operations.RunReconciler
		for _, r := range rec.added {
			if c, ok := r.(controller.Controller); ok && reflect.ValueOf(c).Elem().FieldByName("Name").String() == "machine-patch-run" {
				if p, ok := reflect.ValueOf(c).Elem().FieldByName("Do").Interface().(*operations.PatchRunReconciler); ok {
					runs = p.RunReconciler
				}
			}
		}
		if runs == nil {
			t.Fatal("no run reconciler is registered")
		}
		bao, _ := runs.Eraser.(*modelkeys.Bao)
		switch {
		case addr == "" && runs.Eraser != nil:
			t.Errorf("without an OpenBao address the run reconciler erases through %#v, not nothing", runs.Eraser)
		case addr == "":
		case bao == nil || bao.Addr != addr || bao.Role != "machine-controller" || bao.TokenFile != modelkeys.TokenFile || bao.HTTP == nil:
			t.Errorf("with OpenBao at %s the run reconciler erases through %#v, not OpenBao as role machine-controller with the token at %s", addr, runs.Eraser, modelkeys.TokenFile)
		}
	}
}

// TestOperationsHoldsMachinesUnderMigration sets up "operations" as main does: with --nats-url
// the hold of machines under migration runs with the manager and is the one the run
// reconciler asks; without it there is no hold; a URL that is not of NATS stops the start.
func TestOperationsHoldsMachinesUnderMigration(t *testing.T) {
	for _, bad := range []string{"http://nats.example:4222", "nats://", "nats-jetstream:4222"} {
		if _, err := migrationHold(bad); err == nil {
			t.Errorf("--nats-url %q is accepted", bad)
		}
	}
	err := run([]string{"--controllers=operations", "--job-namespace=machine-ops", "--runner-image=registry.example/machine-runner@sha256:0",
		"--evidence-endpoint=https://s3.example", "--evidence-region=region-1", "--evidence-bucket=machine-evidence", "--nats-url=http://nats.example:4222"})
	if err == nil || !strings.Contains(err.Error(), "--nats-url") {
		t.Errorf("run started the controller operations with a --nats-url that is not of NATS: %v", err)
	}
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	for _, natsURL := range []string{"nats://nats-jetstream.nats-system.svc.cluster.local:4222", "tls://nats.example:4222", ""} {
		hold, err := migrationHold(natsURL)
		if err != nil || (hold == nil) != (natsURL == "") || (hold != nil && hold.URL != natsURL) {
			t.Fatalf("--nats-url %q gives the hold %#v and %v", natsURL, hold, err)
		}
		skipNameValidation := true
		mgr, err := ctrl.NewManager(&rest.Config{Host: "http://127.0.0.1:1"}, ctrl.Options{
			Scheme: scheme, Logger: logr.Discard(), Metrics: metricsserver.Options{BindAddress: "0"}, HealthProbeBindAddress: "0",
			Controller: ctrlconfig.Controller{SkipNameValidation: &skipNameValidation},
			NewCache: func(*rest.Config, cache.Options) (cache.Cache, error) {
				return &informertest.FakeInformers{Scheme: scheme}, nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		rec := &recordingManager{Manager: mgr}
		s := operations.Settings{JobNamespace: "machine-ops", RunnerImage: "registry.example/machine-runner@sha256:0", Retention: 720 * time.Hour, Migration: hold}
		rematch, err := operations.ParseSchedule(operations.DefaultRematchSchedule)
		if err != nil {
			t.Fatal(err)
		}
		if err := setupOperations(rec, controllerFlags{ops: s, rematch: rematch, rematchText: operations.DefaultRematchSchedule}); err != nil {
			t.Fatalf("setupOperations: %v", err)
		}
		var added []*operations.MigrationHold
		var runs *operations.RunReconciler
		for _, r := range rec.added {
			if h, ok := r.(*operations.MigrationHold); ok {
				added = append(added, h)
			}
			if c, ok := r.(controller.Controller); ok && reflect.ValueOf(c).Elem().FieldByName("Name").String() == "machine-patch-run" {
				if p, ok := reflect.ValueOf(c).Elem().FieldByName("Do").Interface().(*operations.PatchRunReconciler); ok {
					runs = p.RunReconciler
				}
			}
		}
		switch {
		case runs == nil:
			t.Fatal("no run reconciler is registered")
		case runs.Settings.Migration != hold:
			t.Errorf("with --nats-url %q the run reconciler asks the hold %p, not %p", natsURL, runs.Settings.Migration, hold)
		case hold == nil && len(added) != 0:
			t.Errorf("without --nats-url the manager runs the holds %v", added)
		case hold != nil && (len(added) != 1 || added[0] != hold):
			t.Errorf("with --nats-url %q the manager runs the holds %v, not the one hold %p", natsURL, added, hold)
		}
	}

	t.Run("the arguments give the settings their hold", func(t *testing.T) {
		args := []string{"--controllers=operations", "--job-namespace=machine-ops", "--runner-image=registry.example/machine-runner@sha256:0",
			"--evidence-endpoint=https://s3.example", "--evidence-region=region-1", "--evidence-bucket=machine-evidence"}
		const natsURL = "nats://nats-jetstream.nats-system.svc.cluster.local:4222"
		now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
		f, err := parseFlags(append(args, "--nats-url="+natsURL), now)
		if err != nil || f.ops.Migration == nil || f.ops.Migration.URL != natsURL {
			t.Fatalf("with --nats-url %q the settings hold %#v, %v", natsURL, f.ops.Migration, err)
		}
		if f, err = parseFlags(args, now); err != nil || f.ops.Migration != nil {
			t.Fatalf("without --nats-url the settings hold %#v, %v", f.ops.Migration, err)
		}
	})
}
