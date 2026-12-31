// Tests for the ClusterMesh step of a multi-region Sovereign.
//
// The step only observes the mesh the Cilium chart builds in every
// region (meshstatus.Observe) and runs the cross-region work that waits
// on it: the follower input sync, the replica-auth Secret copies and the
// cnpg-pair gate flip once every region is fully meshed.
//
// Coverage:
//   - happy path: 2 regions that declare each other as a peer
//   - a region that declares no peer: its peers stay Connected=false and
//     the step returns no error
//   - idempotent re-run: same statuses, no write in kube-system
//   - single-region: the step returns (nil, nil) without touching any
//     client
//
// Tests use kfake.NewSimpleClientset with a per-region client wired via
// installClusterMeshClientFactory so no real cluster is needed.
package handler

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes"
	kfake "k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/helmwatch"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/lifecycle"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/meshstatus"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

// ── test helpers ────────────────────────────────────────────────────

// meshClusterName is the Cilium cluster name of the fake region at idx.
func meshClusterName(idx int) string { return "mesh-" + string(rune('a'+idx)) }

// buildFakeClusterMeshCluster returns a fake clientset of one region of
// an n-region mesh, holding what the Cilium chart renders there:
//   - kube-system/cilium-config with cluster-name and cluster-id
//   - a ready kube-system/clustermesh-apiserver Deployment
//   - when declaresPeers, the kube-system/cilium-clustermesh peer
//     configuration naming every other region (declareMeshPeers)
func buildFakeClusterMeshCluster(t *testing.T, idx, n int, declaresPeers bool) kubernetes.Interface {
	t.Helper()
	cs := kfake.NewSimpleClientset()
	ctx := context.Background()
	if _, err := cs.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{Name: meshstatus.Namespace},
	}, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatalf("create namespace: %v", err)
	}
	if _, err := cs.CoreV1().ConfigMaps(meshstatus.Namespace).Create(ctx, &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: meshstatus.ConfigMapName, Namespace: meshstatus.Namespace},
		Data: map[string]string{
			meshstatus.KeyClusterName: meshClusterName(idx),
			meshstatus.KeyClusterID:   strconv.Itoa(idx + 1),
		},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatalf("create cilium-config: %v", err)
	}
	replicas := int32(1)
	if _, err := cs.AppsV1().Deployments(meshstatus.Namespace).Create(ctx, &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: meshstatus.APIServerName, Namespace: meshstatus.Namespace},
		Spec:       appsv1.DeploymentSpec{Replicas: &replicas},
		Status:     appsv1.DeploymentStatus{ReadyReplicas: replicas},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatalf("create clustermesh-apiserver Deployment: %v", err)
	}
	if declaresPeers {
		if err := declareMeshPeers(ctx, cs, idx, n); err != nil {
			t.Fatalf("declare mesh peers: %v", err)
		}
	}
	return cs
}

// declareMeshPeers creates the region's cilium-clustermesh peer
// configuration with one entry per other region of the n-region mesh —
// what the Cilium chart renders from clustermesh.config. It returns an
// error instead of failing the test so a goroutine may call it.
func declareMeshPeers(ctx context.Context, cs kubernetes.Interface, idx, n int) error {
	data := map[string][]byte{}
	for j := 0; j < n; j++ {
		if j != idx {
			data[meshClusterName(j)] = []byte("endpoints: []\n")
		}
	}
	_, err := cs.CoreV1().Secrets(meshstatus.Namespace).Create(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: meshstatus.PeerConfigName, Namespace: meshstatus.Namespace},
		Data:       data,
	}, metav1.CreateOptions{})
	return err
}

// seedCNPGPairSourceSecrets pre-creates the namespace `cnpg` and the two
// primary-side CNPG replication-auth Secrets the slot-16b flip copies to
// every replica (#3254). Called on the PRIMARY fake clientset so the
// happy-path flip succeeds; tests that exercise the missing-source guard
// delete one before invoking the orchestrator.
func seedCNPGPairSourceSecrets(t *testing.T, cs kubernetes.Interface) {
	t.Helper()
	ctx := context.Background()
	if _, err := cs.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{Name: cnpgPairNamespace},
	}, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatalf("create cnpg namespace: %v", err)
	}
	secrets := map[string]map[string][]byte{
		cnpgPairReplicationCert: {"tls.crt": []byte("REPL-CERT"), "tls.key": []byte("REPL-KEY")},
		cnpgPairReplicationCA:   {"ca.crt": []byte("REPL-CA")},
	}
	for name, data := range secrets {
		typ := corev1.SecretTypeTLS
		if name == cnpgPairReplicationCA {
			typ = corev1.SecretTypeOpaque
		}
		if _, err := cs.CoreV1().Secrets(cnpgPairNamespace).Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: cnpgPairNamespace,
				Labels:    map[string]string{"cnpg.io/cluster": cnpgPairReleaseFullname + "-primary"},
			},
			Type: typ,
			Data: data,
		}, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
			t.Fatalf("create source Secret %s: %v", name, err)
		}
	}
}

// seedCNPGPairReplicaNamespace pre-creates the `cnpg` namespace on a
// replica fake clientset, matching production where slot 16b ships the
// Namespace unconditionally on every region. Without it the copy's
// Create would fail "namespaces \"cnpg\" not found" — but in the
// fake clientset Create into a missing namespace succeeds, so this is
// here for parity/clarity rather than strict necessity.
func seedCNPGPairReplicaNamespace(t *testing.T, cs kubernetes.Interface) {
	t.Helper()
	if _, err := cs.CoreV1().Namespaces().Create(context.Background(), &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{Name: cnpgPairNamespace},
	}, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatalf("create cnpg namespace on replica: %v", err)
	}
}

// seedSharedPGSourceSecrets seeds the 3 shared data instances'
// `<instance>-replication` + `<instance>-ca` Secrets on the PRIMARY (#3571)
// in the shared-data namespace, so the crossRegion flip's cross-cluster copy
// succeeds. Mirrors what CNPG mints once each shared engine's postgres
// initdb's.
func seedSharedPGSourceSecrets(t *testing.T, cs kubernetes.Interface) {
	t.Helper()
	ctx := context.Background()
	if _, err := cs.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{Name: sharedPGNamespace},
	}, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatalf("create shared-data namespace: %v", err)
	}
	for _, name := range sharedPGReplicaAuthSecrets {
		typ := corev1.SecretTypeTLS
		data := map[string][]byte{"tls.crt": []byte("SPG-" + name + "-CRT"), "tls.key": []byte("SPG-" + name + "-KEY")}
		if strings.HasSuffix(name, "-ca") {
			typ = corev1.SecretTypeOpaque
			data = map[string][]byte{"ca.crt": []byte("SPG-" + name + "-CA")}
		}
		if _, err := cs.CoreV1().Secrets(sharedPGNamespace).Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: sharedPGNamespace},
			Type:       typ,
			Data:       data,
		}, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
			t.Fatalf("create shared-pg source Secret %s: %v", name, err)
		}
	}
}

// seedSharedPGReplicaNamespace pre-creates `shared-data` on a replica fake
// clientset (slot 16a ships the Namespace unconditionally on every region).
func seedSharedPGReplicaNamespace(t *testing.T, cs kubernetes.Interface) {
	t.Helper()
	if _, err := cs.CoreV1().Namespaces().Create(context.Background(), &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{Name: sharedPGNamespace},
	}, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatalf("create shared-data namespace on replica: %v", err)
	}
}

// enableSharedPGInFixture flips SOVEREIGN_ENABLE_SHARED_PG=true on every
// region's bootstrap-kit Kustomization substitute AND seeds the shared-pg
// source Secrets on the primary + the shared-data namespace on each replica,
// so the #3571 shared-pg replica-auth sync runs on the crossRegion flip.
func enableSharedPGInFixture(t *testing.T, fx *testFixture) {
	t.Helper()
	// Re-seed each region's dynamic client with a substitute map that adds
	// the shared-pg flag.
	for kcPath := range fx.dynClients {
		sub := defaultBootstrapKitSubstitute()
		sub[clusterMeshSharedPGSubstituteKey] = "true"
		fx.dynClients[kcPath] = newFakeKustomizationDynClient(t, buildBootstrapKitKustomization(sub))
	}
	// Seed the shared-pg source Secrets on the primary, the namespace on
	// replicas.
	primaryCS := fx.clients[fx.primaryKubeconfigPath]
	seedSharedPGSourceSecrets(t, primaryCS)
	for kcPath, cs := range fx.clients {
		if kcPath != fx.primaryKubeconfigPath {
			seedSharedPGReplicaNamespace(t, cs)
		}
	}
}

// writeFakeKubeconfig drops a stub kubeconfig YAML into the directory
// at the path AutoEstablishClusterMesh expects. The content is parsed
// by helmwatch.NewKubernetesClientFromKubeconfig — but our test path
// short-circuits that by wiring a clusterMeshClientFactory below, so
// the YAML body is only required to satisfy the os.Stat existence
// check inside buildRegionSlots.
func writeFakeKubeconfig(t *testing.T, dir, depID, regionKey string) string {
	t.Helper()
	filename := depID + ".yaml"
	if regionKey != "" {
		filename = depID + "-" + regionKey + ".yaml"
	}
	path := filepath.Join(dir, filename)
	// A minimal valid YAML kubeconfig; the test factory intercepts the
	// build so the bytes don't need to point at a real cluster, but
	// helmwatch.NewKubernetesClientFromKubeconfig is invoked as a
	// fallback in production. Tests inject via the factory.
	body := []byte(`apiVersion: v1
kind: Config
clusters:
- name: test
  cluster:
    server: https://fake.test
contexts:
- name: test
  context:
    cluster: test
    user: test
current-context: test
users:
- name: test
  user: {}
`)
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatalf("write kubeconfig: %v", err)
	}
	return path
}

// testFixture wraps a Handler with the per-region fake clientsets
// pre-built. The handler's k8s client factory is monkeypatched via
// the package-private helper installClusterMeshClientFactory so we
// don't have to plumb a real kubeconfig parser.
type testFixture struct {
	dir                     string
	clients                 map[string]kubernetes.Interface // keyed by kubeconfig path
	dynClients              map[string]dynamic.Interface    // keyed by kubeconfig path (EVERY region — split-side flip patches all)
	primaryKubeconfigPath   string
	secondaryKubeconfigPath string // first secondary region's path ("" when single-region)
	dep                     *Deployment
	handler                 *Handler
}

// installClusterMeshClientFactory replaces helmwatch's kubeconfig
// parser at test time. Production reads the file then calls
// helmwatch.NewKubernetesClientFromKubeconfig; tests intercept by
// replacing the package-level helper via a small indirection in
// buildRegionSlots. For the test path we instead inject the clientset
// via a per-deployment override map.
//
// The override is implemented as a package-level variable in
// clustermesh.go that defaults to nil; tests set it to a map keyed by
// kubeconfig path. Production never touches this variable.
func installClusterMeshClientFactory(clients map[string]kubernetes.Interface) func() {
	prev := loadClusterMeshTestClientFactory()
	setClusterMeshTestClientFactory(func(kcPath string) (kubernetes.Interface, bool) {
		c, ok := clients[kcPath]
		return c, ok
	})
	return func() { setClusterMeshTestClientFactory(prev) }
}

// newTestFixture builds one fake region per entry of declaresPeers; an
// entry is true when that region's Cilium already declares every other
// region as a mesh peer.
func newTestFixture(t *testing.T, declaresPeers []bool) *testFixture {
	t.Helper()
	dir := t.TempDir()

	depID := "depclustermesh"
	clients := map[string]kubernetes.Interface{}
	regions := []provisioner.RegionSpec{}
	for i, declares := range declaresPeers {
		cloudRegion := "fsn1"
		if i == 1 {
			cloudRegion = "hel1"
		}
		if i == 2 {
			cloudRegion = "nbg1"
		}
		// Note: we let buildRegionSlots derive the key + name from
		// dep.Request.Regions, matching production.
		regions = append(regions, provisioner.RegionSpec{
			Provider:    "hetzner",
			CloudRegion: cloudRegion,
		})
		// Write a kubeconfig file at the expected path so the os.Stat
		// existence check passes; the factory intercepts the actual
		// parse.
		key := regionKeyFromSpec(regions[i], i)
		kcPath := writeFakeKubeconfig(t, dir, depID, key)
		cs := buildFakeClusterMeshCluster(t, i, len(declaresPeers), declares)
		// #3254: seed the cnpg-pair replica-auth Secrets on the PRIMARY
		// (idx 0) so the slot-16b flip's cross-cluster copy succeeds; seed
		// the `cnpg` namespace on each replica (matches slot 16b shipping
		// the Namespace unconditionally on every region). Tests exercising
		// the missing-source guard delete a source Secret afterwards.
		if i == 0 {
			seedCNPGPairSourceSecrets(t, cs)
		} else {
			seedCNPGPairReplicaNamespace(t, cs)
		}
		clients[kcPath] = cs
	}

	dep := &Deployment{
		ID:        depID,
		Status:    "ready",
		StartedAt: time.Now(),
		eventsCh:  make(chan provisioner.Event, 256),
		done:      make(chan struct{}),
		Request: provisioner.Request{
			SovereignFQDN:   "tcm.example.io",
			ClusterMeshName: "test-mesh",
			ClusterMeshID:   100,
			Regions:         regions,
		},
		Result: &provisioner.Result{
			SovereignFQDN:  "tcm.example.io",
			KubeconfigPath: filepath.Join(dir, depID+".yaml"),
		},
		secondaryKubeconfigPaths: map[string]string{},
	}
	// Populate secondaries map (the production path also sets this on
	// PutKubeconfig). The buildRegionSlots fallback handles missing
	// entries via filesystem stat, but explicit map entries are the
	// canonical path.
	for i := 1; i < len(regions); i++ {
		k := regionKeyFromSpec(regions[i], i)
		dep.secondaryKubeconfigPaths[k] = filepath.Join(dir, depID+"-"+k+".yaml")
	}

	// Per-region fake DYNAMIC clients — each carries the bootstrap-kit
	// Flux Kustomization the cnpg-pair gate flip (#3236) patches. Since
	// the chart-0.2.0 split-side topology, the flip lands on EVERY
	// region's Kustomization (each cluster renders its own half of the
	// pair), so every region gets its own seeded fake. Seeded with the
	// canonical 2-region substitute map cloud-init stamps on every
	// control plane (distinct non-empty SOVEREIGN_PRIMARY_REGION /
	// SOVEREIGN_REPLICA_REGION — the tftpl stamps both keys in the
	// shared block). Tests that exercise the precondition guard replace
	// entries before installing the factories.
	primaryKubeconfigPath := filepath.Join(dir, depID+".yaml")
	dynClients := map[string]dynamic.Interface{}
	secondaryKubeconfigPath := ""
	for i := range regions {
		key := regionKeyFromSpec(regions[i], i)
		kcPath := primaryKubeconfigPath
		if i > 0 {
			kcPath = filepath.Join(dir, depID+"-"+key+".yaml")
			if secondaryKubeconfigPath == "" {
				secondaryKubeconfigPath = kcPath
			}
		}
		dynClients[kcPath] = newFakeKustomizationDynClient(t,
			buildBootstrapKitKustomization(defaultBootstrapKitSubstitute()))
	}

	h := &Handler{log: silentLogger(), kubeconfigsDir: dir}
	return &testFixture{
		dir:                     dir,
		clients:                 clients,
		dynClients:              dynClients,
		primaryKubeconfigPath:   primaryKubeconfigPath,
		secondaryKubeconfigPath: secondaryKubeconfigPath,
		dep:                     dep,
		handler:                 h,
	}
}

// ── ClusterMesh-gated cnpg-pair enable (#3236) — test helpers ───────

// fluxReconcileRequestedAtAnnotation asks Flux to reconcile now.
const fluxReconcileRequestedAtAnnotation = "reconcile.fluxcd.io/requestedAt"

// Canonical region labels matching the shape cloud-init stamps into the
// bootstrap-kit substitute map on a 2-region prov (tftpl
// primary_region_canonical_label / replica_region_canonical_label).
const (
	testPrimaryRegionLabel = "hw-mea-rtz-prod"
	testReplicaRegionLabel = "hw-meb-rtz-prod"
)

// buildBootstrapKitKustomization returns the flux-system/bootstrap-kit
// Kustomization (kustomize.toolkit.fluxcd.io/v1) shaped like the one
// cloud-init applies (infra/providers/_shared/cloudinit-control-plane
// .tftpl flux-bootstrap.yaml), carrying the given postBuild.substitute
// map.
func buildBootstrapKitKustomization(substitute map[string]any) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "kustomize.toolkit.fluxcd.io/v1",
		"kind":       "Kustomization",
		"metadata": map[string]any{
			"name":      bootstrapKitKustomizationName,
			"namespace": fluxSystemNamespace,
		},
		"spec": map[string]any{
			"interval": "5m",
			"path":     "./clusters/_template/bootstrap-kit",
			"postBuild": map[string]any{
				"substitute": substitute,
			},
		},
	}}
}

// defaultBootstrapKitSubstitute mirrors the substitute keys a 2-region
// prov carries: distinct, non-empty primary/replica regions. The cnpg-
// pair gate key is ABSENT (the provisioner never registers it — Flux's
// inline `:-false` default keeps slot 16b off until the flip).
func defaultBootstrapKitSubstitute() map[string]any {
	return map[string]any{
		"SOVEREIGN_FQDN":                      "tcm.example.io",
		"SOVEREIGN_ENABLE_HOT_STANDBY":        "true",
		clusterMeshPrimaryRegionSubstituteKey: testPrimaryRegionLabel,
		clusterMeshReplicaRegionSubstituteKey: testReplicaRegionLabel,
	}
}

// newFakeKustomizationDynClient builds a fake dynamic client that knows
// the Flux Kustomization GVR — plus the HelmRelease GVR, so the follower-input
// retry can List flux-system HelmReleases against
// the same fake (an unregistered list GVR panics the dynamic fake) —
// seeded with the given objects.
func newFakeKustomizationDynClient(t *testing.T, objs ...runtime.Object) dynamic.Interface {
	t.Helper()
	scheme := runtime.NewScheme()
	scheme.AddKnownTypeWithName(schema.GroupVersionKind{
		Group: "kustomize.toolkit.fluxcd.io", Version: "v1", Kind: "Kustomization",
	}, &unstructured.Unstructured{})
	scheme.AddKnownTypeWithName(schema.GroupVersionKind{
		Group: "kustomize.toolkit.fluxcd.io", Version: "v1", Kind: "KustomizationList",
	}, &unstructured.UnstructuredList{})
	scheme.AddKnownTypeWithName(schema.GroupVersionKind{
		Group: helmReleaseGVR.Group, Version: helmReleaseGVR.Version, Kind: "HelmRelease",
	}, &unstructured.Unstructured{})
	scheme.AddKnownTypeWithName(schema.GroupVersionKind{
		Group: helmReleaseGVR.Group, Version: helmReleaseGVR.Version, Kind: "HelmReleaseList",
	}, &unstructured.UnstructuredList{})
	return dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme,
		map[schema.GroupVersionResource]string{
			fluxKustomizationGVR: "KustomizationList",
			helmReleaseGVR:       "HelmReleaseList",
		},
		objs...)
}

// installClusterMeshDynamicClientFactory mirrors
// installClusterMeshClientFactory for the dynamic-client path used by
// the cnpg-pair gate flip. Returns a restore func.
func installClusterMeshDynamicClientFactory(clients map[string]dynamic.Interface) func() {
	prev := loadClusterMeshTestDynamicClientFactory()
	setClusterMeshTestDynamicClientFactory(func(kcPath string) (dynamic.Interface, bool) {
		c, ok := clients[kcPath]
		return c, ok
	})
	return func() { setClusterMeshTestDynamicClientFactory(prev) }
}

// getBootstrapKitKustomization re-reads the Kustomization from the fake
// dynamic client so assertions observe post-patch state.
func getBootstrapKitKustomization(t *testing.T, dyn dynamic.Interface) *unstructured.Unstructured {
	t.Helper()
	ks, err := dyn.Resource(fluxKustomizationGVR).Namespace(fluxSystemNamespace).
		Get(context.Background(), bootstrapKitKustomizationName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Get bootstrap-kit Kustomization: %v", err)
	}
	return ks
}

// ── tests ───────────────────────────────────────────────────────────

// TestAutoEstablishClusterMesh_HappyPath_TwoRegions — both regions
// declare each other as a peer and run a ready clustermesh-apiserver;
// the step returns Connected=true on every PeerStatus.
func TestAutoEstablishClusterMesh_HappyPath_TwoRegions(t *testing.T) {
	fx := newTestFixture(t, []bool{true, true})
	restore := installClusterMeshClientFactory(fx.clients)
	defer restore()
	restoreDyn := installClusterMeshDynamicClientFactory(fx.dynClients)
	defer restoreDyn()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	statuses, err := fx.handler.AutoEstablishClusterMesh(ctx, fx.dep)
	if err != nil {
		t.Fatalf("AutoEstablishClusterMesh returned error: %v", err)
	}
	if len(statuses) != 2 {
		t.Fatalf("statuses len = %d, want 2", len(statuses))
	}
	for _, st := range statuses {
		if len(st.Peers) != 1 {
			t.Errorf("region %q peers len = %d, want 1", st.RegionKey, len(st.Peers))
		}
		for _, p := range st.Peers {
			if !p.Connected {
				t.Errorf("region %q peer %q Connected=false, error=%q",
					st.RegionKey, p.Name, p.Error)
			}
		}
		if st.ReadyAt.IsZero() {
			t.Errorf("region %q ReadyAt not stamped despite all peers connected", st.RegionKey)
		}
	}
}

// TestAutoEstablishClusterMesh_UnconfiguredPeerIsReportedInTheEventStream —
// region B declares no peer; the step marks B's peer as Connected=false,
// does NOT return an error, and says so in the event stream with B's key.
func TestAutoEstablishClusterMesh_UnconfiguredPeerIsReportedInTheEventStream(t *testing.T) {
	fx := newTestFixture(t, []bool{true, false})
	restore := installClusterMeshClientFactory(fx.clients)
	defer restore()
	restoreDyn := installClusterMeshDynamicClientFactory(fx.dynClients)
	defer restoreDyn()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	statuses, err := fx.handler.AutoEstablishClusterMesh(ctx, fx.dep)
	if err != nil {
		t.Fatalf("AutoEstablishClusterMesh returned error: %v", err)
	}
	if len(statuses) != 2 {
		t.Fatalf("statuses len = %d, want 2", len(statuses))
	}
	// At least one PeerStatus must reflect the unconfigured peer. Both
	// regions' Peers list contains the OTHER region, so we expect at
	// least one Connected=false.
	connectedFalse := 0
	for _, st := range statuses {
		for _, p := range st.Peers {
			if !p.Connected {
				connectedFalse++
			}
		}
	}
	if connectedFalse == 0 {
		t.Errorf("expected at least one Connected=false peer when one region declares no peer; got none")
	}

	// #3241 — the gap must be visible in the clustermesh-progress event
	// stream WITH the region's key, not only in server-side logs (G91
	// lesson).
	regionKey := regionKeyFromSpec(fx.dep.Request.Regions[1], 1)
	if !hasClusterMeshEvent(fx.dep, "info", regionKey, "sees 0/1 peers connected") {
		t.Errorf("expected an info clustermesh-progress event carrying region key %q + %q; events:\n%s",
			regionKey, "sees 0/1 peers connected", dumpClusterMeshEvents(fx.dep))
	}
	// The primary's key is empty: its line names it "primary".
	if !hasClusterMeshEvent(fx.dep, "info", `region "primary" sees `) || hasClusterMeshEvent(fx.dep, "info", `region ""`) {
		t.Errorf("expected the primary region by name; events:\n%s", dumpClusterMeshEvents(fx.dep))
	}
}

// TestAutoEstablishClusterMesh_DeliversTheNetworkRegistry: a link attempt of a
// deployment whose record reads failed, with no cluster cache, writes the
// network registry into both regions.
func TestAutoEstablishClusterMesh_DeliversTheNetworkRegistry(t *testing.T) {
	fx := newTestFixture(t, []bool{true, true})
	defer installClusterMeshClientFactory(fx.clients)()
	defer installClusterMeshDynamicClientFactory(fx.dynClients)()
	writeNetworkRegistryState(t, fx)
	fx.dep.Status = "failed"

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := fx.handler.AutoEstablishClusterMesh(ctx, fx.dep); err != nil {
		t.Fatal(err)
	}
	if got := regionsGivenTheRegistry(fx); got != 2 {
		t.Errorf("%d of 2 regions were given the network registry", got)
	}
}

// TestClusterMeshLoops_GiveNoRegistryToAWipedDeployment: the link attempt does
// not read the status, its loops do. A deployment that is being wiped or is
// wiped gets no network registry from them; a failed one, through the same
// loop, does.
func TestClusterMeshLoops_GiveNoRegistryToAWipedDeployment(t *testing.T) {
	for _, status := range []string{"wiping", "wiped", "failed"} {
		t.Run(status, func(t *testing.T) {
			fx := newTestFixture(t, []bool{true, true})
			defer installClusterMeshClientFactory(fx.clients)()
			defer installClusterMeshDynamicClientFactory(fx.dynClients)()
			writeNetworkRegistryState(t, fx)
			fx.dep.Status = status
			fx.handler.clusterMeshSteadyStateInterval = 10 * time.Millisecond

			done := make(chan struct{})
			go func() {
				defer close(done)
				if status != "failed" { // a failed deployment would start a second loop here
					fx.handler.retryStartupClusterMeshReconcile(fx.dep)
				}
				fx.handler.runClusterMeshSteadyStateHeal(fx.dep, nil)
			}()
			want := 0
			if status == "failed" {
				want = 2
				for end := time.Now().Add(20 * time.Second); regionsGivenTheRegistry(fx) < want && time.Now().Before(end); {
					time.Sleep(5 * time.Millisecond)
				}
				fx.dep.mu.Lock()
				fx.dep.Status = "wiped"
				fx.dep.mu.Unlock()
			}
			select {
			case <-done:
			case <-time.After(20 * time.Second):
				t.Fatal("the loops did not end for a wiped deployment")
			}
			time.Sleep(200 * time.Millisecond) // a loop started in the background would write by now
			if got := regionsGivenTheRegistry(fx); got != want {
				t.Errorf("%d regions were given the network registry, want %d", got, want)
			}
		})
	}
}

// writeNetworkRegistryState writes the state of each provider group of the
// deployment, whose registries together name both regions, where the parent
// keeps it.
func writeNetworkRegistryState(t *testing.T, fx *testFixture) {
	t.Helper()
	work := t.TempDir()
	t.Setenv("CATALYST_TOFU_WORKDIR", work)
	for _, g := range provisioner.ProviderGroups(&fx.dep.Request) {
		dir := filepath.Join(work, fx.dep.ID)
		if g.RegionIdx[0] > 0 {
			dir += "~r" + strconv.Itoa(g.RegionIdx[0])
		}
		var regions []string
		for _, i := range g.RegionIdx {
			regions = append(regions, fmt.Sprintf(`{"code":"region-%d","edgeAddress":"192.0.2.%d"}`, i, 20+i))
		}
		registry := strconv.Quote(`{"regions":[` + strings.Join(regions, ",") + `]}`)
		state := `{"version":4,"outputs":{"network_registry":{"type":"string","value":` + registry + `}},"resources":[]}`
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "terraform.tfstate"), []byte(state), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// regionsGivenTheRegistry counts the regions that got a write of the network
// registry.
func regionsGivenTheRegistry(fx *testFixture) int {
	n := 0
	for _, dyn := range fx.dynClients {
		wrote := false
		for _, a := range dyn.(*dynamicfake.FakeDynamicClient).Actions() {
			p, ok := a.(ktesting.PatchAction)
			wrote = wrote || ok && a.GetResource().Resource == "configmaps" && p.GetName() == lifecycle.NetworkRegistryName
		}
		if wrote {
			n++
		}
	}
	return n
}

// ── Level-triggered reconcile + silent-path kill (#3241) ────────────

// hasClusterMeshEvent reports whether the deployment's durable event
// buffer carries a clustermesh-progress event at the given level whose
// message contains EVERY substring.
func hasClusterMeshEvent(dep *Deployment, level string, substrs ...string) bool {
	for _, ev := range dep.snapshotEvents() {
		if ev.Phase != clusterMeshPhase {
			continue
		}
		if level != "" && ev.Level != level {
			continue
		}
		all := true
		for _, s := range substrs {
			if !strings.Contains(ev.Message, s) {
				all = false
				break
			}
		}
		if all {
			return true
		}
	}
	return false
}

// dumpClusterMeshEvents renders the clustermesh-progress events for
// failure messages.
func dumpClusterMeshEvents(dep *Deployment) string {
	var sb strings.Builder
	for _, ev := range dep.snapshotEvents() {
		if ev.Phase != clusterMeshPhase {
			continue
		}
		sb.WriteString(ev.Level)
		sb.WriteString(": ")
		sb.WriteString(ev.Message)
		sb.WriteString("\n")
	}
	return sb.String()
}

// waitForClusterMeshEvent polls the durable event buffer until an event
// matching level+substrings appears or the timeout elapses.
func waitForClusterMeshEvent(t *testing.T, dep *Deployment, timeout time.Duration, level string, substrs ...string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if hasClusterMeshEvent(dep, level, substrs...) {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("no %s clustermesh-progress event containing %v within %s; events:\n%s",
		level, substrs, timeout, dumpClusterMeshEvents(dep))
}

// watchAndStopSteadyStateOnConverged spawns a background watcher that, the
// moment the reconcile loop emits its final "reconcile loop complete"
// success event, flips the deployment out of "ready". #3583 changed
// runAutoEstablishClusterMesh so first-convergence hands off to the
// (blocking) steady-state heal phase instead of returning; tests that
// assert the bounded CONVERGENCE path (not the steady-state heal) use this
// to release the heal goroutine so runAutoEstablishClusterMesh returns.
// Returns a stop func that ends the watcher. The status flip happens AFTER
// convergence (the success event fires only once the retry loop converged),
// so it never short-circuits the convergence the test is exercising.
func watchAndStopSteadyStateOnConverged(fx *testFixture) func() {
	stop := make(chan struct{})
	go func() {
		ticker := time.NewTicker(5 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				if hasClusterMeshEvent(fx.dep, "info", "reconcile loop complete") {
					fx.dep.mu.Lock()
					if fx.dep.Status == "ready" {
						fx.dep.Status = "wiped"
					}
					fx.dep.mu.Unlock()
					return
				}
			}
		}
	}()
	return func() { close(stop) }
}

// TestAutoEstablishClusterMesh_RegionSlotFailureEmitsEventWithRegionKey
// — the hw126 silence shape (#3241): a region whose slot fails during
// buildRegionSlots (kubeconfig path empty / unreadable) used to enter
// the fan-out with err pre-set and produce ZERO events — the per-region
// steps all `continue`d past failed slots before their first emit, so the
// region simply vanished from the operator's stream while its peer reported
// "0/1 peers". Every per-region failure MUST emit a
// clustermesh-progress warn event carrying the region key + the error
// string.
func TestAutoEstablishClusterMesh_RegionSlotFailureEmitsEventWithRegionKey(t *testing.T) {
	fx := newTestFixture(t, []bool{true, true})
	// Break region B's kubeconfig resolution entirely: drop the
	// explicit map entry AND the on-disk file so buildRegionSlots's
	// filesystem fallback misses too — the slot enters the fan-out
	// with err pre-set ("kubeconfig path empty ...").
	regionKey := regionKeyFromSpec(fx.dep.Request.Regions[1], 1)
	brokenPath := fx.dep.secondaryKubeconfigPaths[regionKey]
	delete(fx.dep.secondaryKubeconfigPaths, regionKey)
	if err := os.Remove(brokenPath); err != nil {
		t.Fatalf("remove secondary kubeconfig: %v", err)
	}
	restore := installClusterMeshClientFactory(fx.clients)
	defer restore()
	restoreDyn := installClusterMeshDynamicClientFactory(fx.dynClients)
	defer restoreDyn()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	statuses, err := fx.handler.AutoEstablishClusterMesh(ctx, fx.dep)
	if err != nil {
		t.Fatalf("AutoEstablishClusterMesh returned error: %v", err)
	}
	if got := countFullyMeshedRegions(statuses); got != 0 {
		t.Errorf("fully meshed regions = %d, want 0 when one slot is broken", got)
	}

	// The pre-fan-out slot failure must surface with the region key +
	// error string.
	if !hasClusterMeshEvent(fx.dep, "warn", regionKey, "kubeconfig") {
		t.Errorf("expected a warn clustermesh-progress event carrying region key %q + the kubeconfig error; events:\n%s",
			regionKey, dumpClusterMeshEvents(fx.dep))
	}
	// And the failed region must get a terminal per-region line too —
	// the healthy region gets "sees N/M peers connected"; the broken one must
	// not end the attempt silently.
	if !hasClusterMeshEvent(fx.dep, "warn", regionKey, "skipped") {
		t.Errorf("expected a terminal warn event for skipped region %q; events:\n%s",
			regionKey, dumpClusterMeshEvents(fx.dep))
	}
}

// TestRunAutoEstablishClusterMesh_RetryConvergesAfterPeerConfigurationAppears
// — the level-triggered reconcile (#3241). Attempt 1 sees region-A
// (primary) with NO peer configured yet (its cilium-clustermesh Secret
// is not there) and ends partially meshed; the test then creates the
// Secret (the GitOps-rendered configuration "catching up") and the retry
// loop must converge to fully meshed, land the #3236 cnpg-pair flip, emit
// per-attempt progress events, and stop cleanly with a final success event.
func TestRunAutoEstablishClusterMesh_RetryConvergesAfterPeerConfigurationAppears(t *testing.T) {
	fx := newTestFixture(t, []bool{false, true})
	restore := installClusterMeshClientFactory(fx.clients)
	defer restore()
	restoreDyn := installClusterMeshDynamicClientFactory(fx.dynClients)
	defer restoreDyn()

	// Fast knobs: retry backoff so the loop converges in milliseconds.
	fx.handler.clusterMeshRetryInitialBackoff = 20 * time.Millisecond
	fx.handler.clusterMeshRetryMaxBackoff = 60 * time.Millisecond
	fx.handler.clusterMeshRetryBudget = 20 * time.Second
	fx.handler.clusterMeshAttemptTimeout = 5 * time.Second
	// #3583: convergence now hands off to the steady-state heal phase rather
	// than returning. Fast interval so the heal goroutine notices the
	// post-convergence status flip (below) and releases runAutoEstablish.
	fx.handler.clusterMeshSteadyStateInterval = 20 * time.Millisecond

	// #3583: once the loop reaches convergence (final success event) flip the
	// deployment out of "ready" so the steady-state heal phase exits and
	// runAutoEstablishClusterMesh returns — this test asserts the convergence
	// path, not the (separately-tested) steady-state heal.
	stopSteady := watchAndStopSteadyStateOnConverged(fx)
	defer stopSteady()

	// Once attempt 1 reports partial mesh, configure the missing peer —
	// the level-trigger's whole point is that a later-arriving
	// configuration still converges without any external re-trigger.
	flipDone := make(chan error, 1)
	go func() {
		deadline := time.Now().Add(15 * time.Second)
		for time.Now().Before(deadline) {
			if hasClusterMeshEvent(fx.dep, "warn", "retrying in") {
				flipDone <- declareMeshPeers(context.Background(), fx.clients[fx.primaryKubeconfigPath], 0, 2)
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
		flipDone <- fmt.Errorf("never observed a retry progress event")
	}()

	loopDone := make(chan struct{})
	go func() {
		fx.handler.runAutoEstablishClusterMesh(fx.dep)
		close(loopDone)
	}()
	select {
	case <-loopDone:
	case <-time.After(25 * time.Second):
		t.Fatalf("reconcile loop did not terminate; events:\n%s", dumpClusterMeshEvents(fx.dep))
	}
	if err := <-flipDone; err != nil {
		t.Fatalf("peer configuration goroutine: %v", err)
	}

	// Per-attempt progress event (attempt N, fullyMeshed X/Y).
	if !hasClusterMeshEvent(fx.dep, "warn", "attempt 1 ended with", "regions fully meshed", "retrying in") {
		t.Errorf("expected per-attempt retry progress event; events:\n%s", dumpClusterMeshEvents(fx.dep))
	}
	// Final success event — the loop stops cleanly once fully meshed.
	if !hasClusterMeshEvent(fx.dep, "info", "fully meshed (2/2 regions)", "reconcile loop complete") {
		t.Errorf("expected final success event after convergence; events:\n%s", dumpClusterMeshEvents(fx.dep))
	}

	// And the #3236 cnpg-pair flip landed on the converged attempt —
	// on BOTH regions' Kustomizations (split-side topology).
	for _, kcPath := range []string{fx.primaryKubeconfigPath, fx.secondaryKubeconfigPath} {
		ks := getBootstrapKitKustomization(t, fx.dynClients[kcPath])
		substitute, found, err := unstructured.NestedStringMap(ks.Object, "spec", "postBuild", "substitute")
		if err != nil || !found {
			t.Fatalf("region %q: read spec.postBuild.substitute: found=%v err=%v", kcPath, found, err)
		}
		if got := substitute[clusterMeshCNPGPairSubstituteKey]; got != "true" {
			t.Errorf("region %q: substitute[%s] = %q, want \"true\" after retry convergence",
				kcPath, clusterMeshCNPGPairSubstituteKey, got)
		}
	}
}

// TestRestoreFromStore_StartupKicksClusterMeshReconcile — #3241 part 2:
// a stored status=ready multi-region deployment whose Phase-1 already
// terminated gets the level-triggered reconcile loop kicked at
// catalyst-api startup (this is what heals an hw126-shaped Sovereign
// zero-touch on the next mothership roll — nothing else ever re-runs
// the mesh step before handover).
func TestRestoreFromStore_StartupKicksClusterMeshReconcile(t *testing.T) {
	t.Setenv("SOVEREIGN_FQDN", "") // mothership mode for chrootEnsureOrgPoolSeed
	dir := t.TempDir()

	depID := "depstartupmesh"
	regions := []provisioner.RegionSpec{
		{Provider: "hetzner", CloudRegion: "fsn1"},
		{Provider: "hetzner", CloudRegion: "hel1"},
	}
	clients := map[string]kubernetes.Interface{}
	for i := range regions {
		key := regionKeyFromSpec(regions[i], i)
		kcPath := writeFakeKubeconfig(t, dir, depID, key)
		cs := buildFakeClusterMeshCluster(t, i, len(regions), true)
		// #3254: seed the cnpg-pair replica-auth source Secrets on the
		// primary (idx 0) + the cnpg namespace on the replica, so the
		// slot-16b flip's cross-cluster copy succeeds and the gate flips.
		if i == 0 {
			seedCNPGPairSourceSecrets(t, cs)
		} else {
			seedCNPGPairReplicaNamespace(t, cs)
		}
		clients[kcPath] = cs
	}
	primaryKubeconfigPath := filepath.Join(dir, depID+".yaml")
	// EVERY region's Kustomization gets the split-side flip, so each
	// region needs its own seeded fake dynamic client.
	dynClients := map[string]dynamic.Interface{}
	for i := range regions {
		key := regionKeyFromSpec(regions[i], i)
		kcPath := primaryKubeconfigPath
		if i > 0 {
			kcPath = filepath.Join(dir, depID+"-"+key+".yaml")
		}
		dynClients[kcPath] = newFakeKustomizationDynClient(t,
			buildBootstrapKitKustomization(defaultBootstrapKitSubstitute()))
	}
	restore := installClusterMeshClientFactory(clients)
	defer restore()
	restoreDyn := installClusterMeshDynamicClientFactory(dynClients)
	defer restoreDyn()

	st, err := store.New(storeDirForBackgroundWriters(t))
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	phase1Done := time.Now().Add(-1 * time.Hour).UTC()
	rec := store.Record{
		ID:     depID,
		Status: "ready",
		Request: store.Redact(provisioner.Request{
			SovereignFQDN: "tsm.example.io",
			Regions:       regions,
		}),
		Result: &provisioner.Result{
			SovereignFQDN:    "tsm.example.io",
			KubeconfigPath:   primaryKubeconfigPath,
			Phase1FinishedAt: &phase1Done, // Phase-1 terminated → no watch resume; startup kick owns the re-establish
		},
		StartedAt:  time.Now().Add(-2 * time.Hour),
		FinishedAt: time.Now().Add(-90 * time.Minute),
	}
	if err := st.Save(rec); err != nil {
		t.Fatalf("store.Save: %v", err)
	}

	h := &Handler{log: silentLogger(), kubeconfigsDir: dir, store: st}
	h.clusterMeshRetryInitialBackoff = 20 * time.Millisecond
	h.clusterMeshRetryMaxBackoff = 60 * time.Millisecond
	h.clusterMeshRetryBudget = 20 * time.Second
	h.clusterMeshAttemptTimeout = 5 * time.Second

	h.restoreFromStore()

	val, ok := h.deployments.Load(depID)
	if !ok {
		t.Fatalf("deployment %q not restored", depID)
	}
	dep := val.(*Deployment)

	// Converged, the loop heals on; end it while this test's seams still stand.
	defer func() {
		sov340Release(t, h, dep)
		h.WaitOrphanReleases()
	}()

	// The startup-kicked loop must observe the mesh and converge —
	// success event lands on the rehydrated record's durable buffer.
	waitForClusterMeshEvent(t, dep, 10*time.Second, "info", "fully meshed (2/2 regions)", "reconcile loop complete")

	// The reconcile genuinely ran: the #3236 flip landed in both regions.
	for kcPath, dyn := range dynClients {
		ks := getBootstrapKitKustomization(t, dyn)
		substitute, _, _ := unstructured.NestedStringMap(ks.Object, "spec", "postBuild", "substitute")
		if got := substitute[clusterMeshCNPGPairSubstituteKey]; got != "true" {
			t.Errorf("region %q: substitute[%s] = %q, want \"true\" after startup reconcile (split-side: BOTH regions flip)",
				kcPath, clusterMeshCNPGPairSubstituteKey, got)
		}
	}
}

// TestShouldStartupClusterMeshReconcile_Guards — warn-and-skip
// per-deployment guards: single-region, non-ready, and
// missing-kubeconfig deployments never get the loop kicked.
func TestShouldStartupClusterMeshReconcile_Guards(t *testing.T) {
	dir := t.TempDir()
	h := &Handler{log: silentLogger(), kubeconfigsDir: dir}
	kcPath := filepath.Join(dir, "depguard.yaml")
	if err := os.WriteFile(kcPath, []byte("apiVersion: v1\nkind: Config\n"), 0o600); err != nil {
		t.Fatalf("write kubeconfig: %v", err)
	}
	twoRegions := []provisioner.RegionSpec{
		{Provider: "hetzner", CloudRegion: "fsn1"},
		{Provider: "hetzner", CloudRegion: "hel1"},
	}
	cases := []struct {
		name string
		dep  *Deployment
		want bool
	}{
		{
			name: "ready-two-region-kubeconfig-present",
			dep: &Deployment{ID: "g1", Status: "ready",
				Request: provisioner.Request{Regions: twoRegions},
				Result:  &provisioner.Result{KubeconfigPath: kcPath}},
			want: true,
		},
		{
			name: "single-region-skipped",
			dep: &Deployment{ID: "g2", Status: "ready",
				Request: provisioner.Request{Regions: twoRegions[:1]},
				Result:  &provisioner.Result{KubeconfigPath: kcPath}},
			want: false,
		},
		{
			name: "failed-status-skipped",
			dep: &Deployment{ID: "g3", Status: "failed",
				Request: provisioner.Request{Regions: twoRegions},
				Result:  &provisioner.Result{KubeconfigPath: kcPath}},
			want: false,
		},
		{
			name: "kubeconfig-missing-warn-and-skip",
			dep: &Deployment{ID: "g4", Status: "ready",
				Request: provisioner.Request{Regions: twoRegions},
				Result:  &provisioner.Result{KubeconfigPath: filepath.Join(dir, "absent.yaml")}},
			want: false,
		},
		{
			name: "result-nil-warn-and-skip",
			dep: &Deployment{ID: "g5", Status: "ready",
				Request: provisioner.Request{Regions: twoRegions}},
			want: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := h.shouldStartupClusterMeshReconcile(tc.dep); got != tc.want {
				t.Errorf("shouldStartupClusterMeshReconcile = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestShouldStartupClusterMeshReconcile_ConventionalFallback — the hw126
// (#3241) regression: a deployment record restored from the PVC loses the
// `omitempty` Result.KubeconfigPath FIELD, but the kubeconfig FILE always
// survives at the conventional `<kubeconfigsDir>/<id>.yaml`. The reconcile
// must derive that path (mirroring #3153's resume fallback) instead of
// emitting "primary kubeconfig path empty" and skipping forever. It must
// also stamp the resolved path back onto dep.Result so the downstream
// AutoEstablishClusterMesh fan-out (which re-reads dep.Result.KubeconfigPath)
// can reach the primary region.
func TestShouldStartupClusterMeshReconcile_ConventionalFallback(t *testing.T) {
	dir := t.TempDir()
	h := &Handler{log: silentLogger(), kubeconfigsDir: dir}
	twoRegions := []provisioner.RegionSpec{
		{Provider: "huawei", CloudRegion: "me-east-215-a"},
		{Provider: "huawei", CloudRegion: "me-east-215-b"},
	}
	const depID = "c986326a77d391d4"
	// Conventional primary file present on the PVC; record field empty.
	convPath := filepath.Join(dir, depID+".yaml")
	if err := os.WriteFile(convPath, []byte("apiVersion: v1\nkind: Config\n"), 0o600); err != nil {
		t.Fatalf("write conventional kubeconfig: %v", err)
	}

	t.Run("empty-field-result-present", func(t *testing.T) {
		dep := &Deployment{ID: depID, Status: "ready",
			Request: provisioner.Request{Regions: twoRegions},
			Result:  &provisioner.Result{}} // KubeconfigPath == ""
		if !h.shouldStartupClusterMeshReconcile(dep) {
			t.Fatalf("reconcile skipped despite conventional kubeconfig present at %s", convPath)
		}
		// READ-ONLY contract: resolvePrimaryKubeconfigPath must NOT stamp
		// the resolved path onto dep.Result — State() leaks the *Result
		// pointer to lock-free JSON marshals, and the mesh-reconcile
		// goroutine calling this would race them (#3241 -race regression).
		// The reconcile loop re-resolves the path on every attempt instead.
		if dep.Result.KubeconfigPath != "" {
			t.Errorf("read-only gate mutated dep.Result.KubeconfigPath: got %q", dep.Result.KubeconfigPath)
		}
	})

	t.Run("nil-result-conventional-present", func(t *testing.T) {
		dep := &Deployment{ID: depID, Status: "ready",
			Request: provisioner.Request{Regions: twoRegions}} // Result == nil
		if !h.shouldStartupClusterMeshReconcile(dep) {
			t.Fatalf("reconcile skipped on nil-Result despite conventional kubeconfig present")
		}
		if dep.Result != nil {
			t.Errorf("read-only gate allocated dep.Result: %+v", dep.Result)
		}
	})

	t.Run("empty-field-no-file-still-skips", func(t *testing.T) {
		// A different id whose conventional file does NOT exist must still
		// warn-and-skip (no spinning the retry budget against a phantom).
		dep := &Deployment{ID: "no-such-id", Status: "ready",
			Request: provisioner.Request{Regions: twoRegions},
			Result:  &provisioner.Result{}}
		if h.shouldStartupClusterMeshReconcile(dep) {
			t.Fatalf("reconcile should skip when neither field nor conventional file resolves")
		}
	})

	t.Run("empty-kubeconfigsDir-skips", func(t *testing.T) {
		// Without a configured kubeconfigsDir the conventional path can't
		// be derived — the original warn-and-skip must still hold.
		hNoDir := &Handler{log: silentLogger()}
		dep := &Deployment{ID: depID, Status: "ready",
			Request: provisioner.Request{Regions: twoRegions},
			Result:  &provisioner.Result{}}
		if hNoDir.shouldStartupClusterMeshReconcile(dep) {
			t.Fatalf("reconcile should skip when kubeconfigsDir is empty")
		}
	})
}

// TestStartupClusterMeshRetry_SelfHealsTransientKubeconfigMiss is the #4811
// regression: on a fresh 2-region Sovereign restore, restoreFromStore runs
// inside New() sometimes MILLISECONDS before the k8scache dir-load writes the
// primary kubeconfig file to the PVC. The record's omitempty
// Result.KubeconfigPath is empty and the conventional file is not yet on disk,
// so shouldStartupClusterMeshReconcile's os.Stat misses it and the one-shot
// gate returns false. The OLD code dropped the mesh reconcile forever, so the
// establish loop (and its steady-state heal that regenerates a stale
// clustermesh endpoint) never started and region-b stayed ClusterMesh 0/1
// across every OOM restart. The FIX starts a bounded retry that re-checks the
// gate and launches the establish the moment the kubeconfig lands.
func TestStartupClusterMeshRetry_SelfHealsTransientKubeconfigMiss(t *testing.T) {
	fx := newTestFixture(t, []bool{true, true})
	restore := installClusterMeshClientFactory(fx.clients)
	defer restore()
	restoreDyn := installClusterMeshDynamicClientFactory(fx.dynClients)
	defer restoreDyn()

	// Simulate the transient miss: the record lost its omitempty
	// Result.KubeconfigPath AND the conventional primary file is not yet on the
	// PVC when the reconcile is first evaluated.
	fx.dep.mu.Lock()
	fx.dep.Result.KubeconfigPath = ""
	fx.dep.mu.Unlock()
	if err := os.Remove(fx.primaryKubeconfigPath); err != nil {
		t.Fatalf("remove primary kubeconfig to simulate transient miss: %v", err)
	}

	// Precondition: the one-shot gate skips right now (the bug), but the dep IS
	// a ready multi-region mesh candidate — so the retry SHOULD arm.
	if fx.handler.shouldStartupClusterMeshReconcile(fx.dep) {
		t.Fatalf("precondition: gate must skip while the primary kubeconfig is absent")
	}
	if !fx.handler.clusterMeshReconcileStatusGate(fx.dep) {
		t.Fatalf("precondition: a ready 2-region dep must pass the status gate so the retry arms")
	}

	// Sub-second knobs so the retry re-checks and the establish converges in ms.
	fx.handler.clusterMeshStartupRetryInterval = 10 * time.Millisecond
	fx.handler.clusterMeshStartupRetryBudget = 10 * time.Second
	fx.handler.clusterMeshRetryInitialBackoff = 20 * time.Millisecond
	fx.handler.clusterMeshRetryMaxBackoff = 60 * time.Millisecond
	fx.handler.clusterMeshRetryBudget = 10 * time.Second
	fx.handler.clusterMeshAttemptTimeout = 5 * time.Second
	fx.handler.clusterMeshSteadyStateInterval = 20 * time.Millisecond

	// Arm the bounded retry — it must NOT establish yet (file still absent).
	go fx.handler.retryStartupClusterMeshReconcile(fx.dep)
	// The retry hands over to the establish loop, which heals on after it
	// converged; end both while this test's seams still stand.
	defer sov340Release(t, fx.handler, fx.dep)

	// The kubeconfig FILE lands on the PVC shortly after (k8scache dir-load
	// finishes). The retry's next poll now resolves it, passes the gate, and
	// launches the establish → the mesh converges.
	time.Sleep(40 * time.Millisecond)
	if hasClusterMeshEvent(fx.dep, "info", "reconcile loop complete") {
		t.Fatalf("establish fired before the kubeconfig landed — retry must not launch while the primary is unresolved")
	}
	// TestMain looks for a loop left behind by its name: it must know both.
	if len(clusterMeshLoopsLeft(0)) == 0 {
		t.Errorf("clusterMeshLoopsLeft does not see the standing retry loop")
	}
	writeFakeKubeconfig(t, fx.dir, fx.dep.ID, "") // re-creates <dir>/<id>.yaml (== fx.primaryKubeconfigPath)

	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if hasClusterMeshEvent(fx.dep, "info", "reconcile loop complete") {
			if len(clusterMeshLoopsLeft(0)) == 0 {
				t.Errorf("clusterMeshLoopsLeft does not see the standing establish loop")
			}
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("startup mesh reconcile never fired after the transient kubeconfig miss self-healed; events:\n%s", dumpClusterMeshEvents(fx.dep))
}

// TestBuildRegionSlots_SecondaryConventionalFallback documents + locks in
// the part-2 finding: secondary region kubeconfigs are resolved from the
// conventional `<kubeconfigsDir>/<id>-<region>-<idx>.yaml` filesystem path
// INDEPENDENTLY of the in-memory dep.secondaryKubeconfigPaths map (which is
// also emptied on a PVC restore). No code change is needed for secondaries —
// this test proves the existing pickPath fallback already derives them with
// the same naming the PUT path (?region=<k>) writes.
func TestBuildRegionSlots_SecondaryConventionalFallback(t *testing.T) {
	dir := t.TempDir()
	h := &Handler{log: silentLogger(), kubeconfigsDir: dir}
	const depID = "c986326a77d391d4"
	regions := []provisioner.RegionSpec{
		{Provider: "huawei", CloudRegion: "me-east-215-a"},
		{Provider: "huawei", CloudRegion: "me-east-215-b"},
	}
	primaryPath := filepath.Join(dir, depID+".yaml")
	// Secondary key per regionKeyFromSpec: "<cloudRegion>-<idx>" = "me-east-215-b-1".
	secondaryPath := filepath.Join(dir, depID+"-me-east-215-b-1.yaml")
	for _, p := range []string{primaryPath, secondaryPath} {
		if err := os.WriteFile(p, []byte("apiVersion: v1\nkind: Config\n"), 0o600); err != nil {
			t.Fatalf("write %s: %v", p, err)
		}
	}
	// Route both resolved paths through fake clientsets so the slot build
	// exercises path resolution without parsing a real kubeconfig.
	restore := installClusterMeshClientFactory(map[string]kubernetes.Interface{
		primaryPath:   kfake.NewSimpleClientset(),
		secondaryPath: kfake.NewSimpleClientset(),
	})
	defer restore()
	dep := &Deployment{ID: depID, Status: "ready",
		Request: provisioner.Request{Regions: regions}}

	// Empty secondaryPaths map mimics the post-restore state.
	slots := h.buildRegionSlots(dep, regions, nil, primaryPath, map[string]string{})
	if len(slots) != 2 {
		t.Fatalf("expected 2 slots, got %d", len(slots))
	}
	if slots[1].kubeconfigPath != secondaryPath {
		t.Errorf("secondary slot did not resolve conventional path: got %q want %q",
			slots[1].kubeconfigPath, secondaryPath)
	}
	if slots[1].err != nil {
		t.Errorf("secondary slot unexpectedly failed: %v", slots[1].err)
	}
}

// TestBuildRegionSlots_PrimaryConventionalFallback locks in the #3241 fix:
// after a catalyst-api restart / deploy-bot roll, dep.Result is not
// re-hydrated, so the passed-in primaryKubeconfigPath is "". Before the fix
// the PRIMARY slot (cluster=primaryMeshName) entered with an empty path →
// "kubeconfig path empty" → the secondary never peered with the primary →
// fullyMeshed=0 → SOVEREIGN_ENABLE_CNPG_PAIR stayed OFF (the live hw128
// failure). The primary kubeconfig survives at the conventional
// `<kubeconfigsDir>/<id>.yaml`, identical to how secondaries are recovered.
func TestBuildRegionSlots_PrimaryConventionalFallback(t *testing.T) {
	dir := t.TempDir()
	h := &Handler{log: silentLogger(), kubeconfigsDir: dir}
	const depID = "5cc5f21df5f64ea7"
	regions := []provisioner.RegionSpec{
		{Provider: "huawei", CloudRegion: "me-east-215-a"},
		{Provider: "huawei", CloudRegion: "me-east-215-b"},
	}
	primaryPath := filepath.Join(dir, depID+".yaml")
	// Secondary key per regionKeyFromSpec: "<cloudRegion>-<idx>" = "me-east-215-b-1".
	secondaryPath := filepath.Join(dir, depID+"-me-east-215-b-1.yaml")
	for _, p := range []string{primaryPath, secondaryPath} {
		if err := os.WriteFile(p, []byte("apiVersion: v1\nkind: Config\n"), 0o600); err != nil {
			t.Fatalf("write %s: %v", p, err)
		}
	}
	restore := installClusterMeshClientFactory(map[string]kubernetes.Interface{
		primaryPath:   kfake.NewSimpleClientset(),
		secondaryPath: kfake.NewSimpleClientset(),
	})
	defer restore()

	t.Run("empty-primary-path-resolves-conventional", func(t *testing.T) {
		dep := &Deployment{ID: depID, Status: "ready",
			Request: provisioner.Request{Regions: regions}}
		// Empty primaryKubeconfigPath mimics dep.Result==nil after a restart.
		slots := h.buildRegionSlots(dep, regions, nil, "", map[string]string{})
		if len(slots) != 2 {
			t.Fatalf("expected 2 slots, got %d", len(slots))
		}
		if slots[0].kubeconfigPath != primaryPath {
			t.Errorf("primary slot did not resolve conventional path: got %q want %q",
				slots[0].kubeconfigPath, primaryPath)
		}
		if slots[0].err != nil {
			t.Errorf("primary slot unexpectedly failed: %v", slots[0].err)
		}
	})

	t.Run("primary-file-absent-stays-empty", func(t *testing.T) {
		// A deployment id with no kubeconfig file on disk: the fallback
		// must NOT invent a path — behaviour is unchanged (empty → the
		// existing "kubeconfig path empty" error slot).
		dep := &Deployment{ID: "ghostdepnofile", Status: "ready",
			Request: provisioner.Request{Regions: regions}}
		slots := h.buildRegionSlots(dep, regions, nil, "", map[string]string{})
		if len(slots) != 2 {
			t.Fatalf("expected 2 slots, got %d", len(slots))
		}
		if slots[0].kubeconfigPath != "" {
			t.Errorf("primary slot should stay empty when no file present: got %q",
				slots[0].kubeconfigPath)
		}
		if slots[0].err == nil {
			t.Errorf("primary slot should carry the kubeconfig-path-empty error when no file present")
		}
	})
}

// TestAutoEstablishClusterMesh_Idempotent — a second invocation returns
// the same statuses and leaves every region's peer Secret as it was.
func TestAutoEstablishClusterMesh_Idempotent(t *testing.T) {
	fx := newTestFixture(t, []bool{true, true})
	restore := installClusterMeshClientFactory(fx.clients)
	defer restore()
	restoreDyn := installClusterMeshDynamicClientFactory(fx.dynClients)
	defer restoreDyn()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	first, err := fx.handler.AutoEstablishClusterMesh(ctx, fx.dep)
	if err != nil {
		t.Fatalf("first run: %v", err)
	}
	second, err := fx.handler.AutoEstablishClusterMesh(ctx, fx.dep)
	if err != nil {
		t.Fatalf("second run: %v", err)
	}
	if len(first) != len(second) {
		t.Fatalf("status len changed across runs: %d vs %d", len(first), len(second))
	}
	for i := range first {
		if first[i].RegionKey != second[i].RegionKey {
			t.Errorf("region key changed across runs at idx %d: %q vs %q",
				i, first[i].RegionKey, second[i].RegionKey)
		}
		if len(first[i].Peers) != len(second[i].Peers) {
			t.Errorf("peer count changed across runs for region %q: %d vs %d",
				first[i].RegionKey, len(first[i].Peers), len(second[i].Peers))
		}
	}
	// The step only reads: each region's Secret still holds exactly the
	// one peer entry the mesh declared, after both runs.
	for _, client := range fx.clients {
		secret, err := client.CoreV1().Secrets(meshstatus.Namespace).Get(context.Background(), meshstatus.PeerConfigName, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("Get cilium-clustermesh: %v", err)
		}
		if len(secret.Data) != 1 {
			t.Errorf("Secret entries len = %d, want 1 (the declared peer) after the re-run", len(secret.Data))
		}
	}
}

// TestAutoEstablishClusterMesh_SingleRegionSkips — len(Regions) < 2
// returns (nil, nil) immediately.
func TestAutoEstablishClusterMesh_SingleRegionSkips(t *testing.T) {
	dir := t.TempDir()
	dep := &Deployment{
		ID:        "dep-single",
		Status:    "ready",
		StartedAt: time.Now(),
		eventsCh:  make(chan provisioner.Event, 256),
		done:      make(chan struct{}),
		Request: provisioner.Request{
			SovereignFQDN: "tsingle.example.io",
			Regions: []provisioner.RegionSpec{
				{Provider: "hetzner", CloudRegion: "fsn1"},
			},
		},
		Result: &provisioner.Result{
			SovereignFQDN:  "tsingle.example.io",
			KubeconfigPath: filepath.Join(dir, "dep-single.yaml"),
		},
	}
	h := &Handler{log: silentLogger(), kubeconfigsDir: dir}
	statuses, err := h.AutoEstablishClusterMesh(context.Background(), dep)
	if err != nil {
		t.Fatalf("AutoEstablishClusterMesh returned error: %v", err)
	}
	if statuses != nil {
		t.Errorf("statuses = %+v, want nil for single-region deployment", statuses)
	}
}

// ── ClusterMesh-gated cnpg-pair enable (#3236) ──────────────────────

// requireFullyMeshed asserts every region's ReadyAt is stamped — the
// precondition the cnpg-pair flip tests rely on so a mesh regression
// doesn't masquerade as a gate-flip regression.
func requireFullyMeshed(t *testing.T, statuses []ClusterMeshStatus) {
	t.Helper()
	for _, st := range statuses {
		if st.ReadyAt.IsZero() {
			t.Fatalf("precondition: region %q not fully meshed (peers: %+v)", st.RegionKey, st.Peers)
		}
	}
}

// TestAutoEstablishClusterMesh_FullMeshFlipsCNPGPairGate — once the
// mesh is OBSERVED full across both regions, EVERY
// region's flux-system/bootstrap-kit Kustomization must carry
// postBuild.substitute.SOVEREIGN_ENABLE_CNPG_PAIR="true" plus the
// reconcile.fluxcd.io/requestedAt annotation so slot 16b (bp-cnpg-pair)
// deploys zero-touch on the next Flux reconcile. (#3236; the gate
// itself exists because of hw124/#3196 — see the slot header in
// clusters/_template/bootstrap-kit/16b-bp-cnpg-pair.yaml.) The
// all-regions scope is the chart-0.2.0 split-side topology: each
// cluster renders its own half of the pair, so a primary-only flip
// would leave the secondary rendering an empty release — no replica,
// no WAL stream.
func TestAutoEstablishClusterMesh_FullMeshFlipsCNPGPairGate(t *testing.T) {
	fx := newTestFixture(t, []bool{true, true})
	restore := installClusterMeshClientFactory(fx.clients)
	defer restore()
	restoreDyn := installClusterMeshDynamicClientFactory(fx.dynClients)
	defer restoreDyn()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	statuses, err := fx.handler.AutoEstablishClusterMesh(ctx, fx.dep)
	if err != nil {
		t.Fatalf("AutoEstablishClusterMesh returned error: %v", err)
	}
	requireFullyMeshed(t, statuses)

	for _, kcPath := range []string{fx.primaryKubeconfigPath, fx.secondaryKubeconfigPath} {
		ks := getBootstrapKitKustomization(t, fx.dynClients[kcPath])
		substitute, found, err := unstructured.NestedStringMap(ks.Object, "spec", "postBuild", "substitute")
		if err != nil || !found {
			t.Fatalf("region %q: read spec.postBuild.substitute: found=%v err=%v", kcPath, found, err)
		}
		if got := substitute[clusterMeshCNPGPairSubstituteKey]; got != "true" {
			t.Errorf("region %q: substitute[%s] = %q, want \"true\" once the mesh is full (split-side: BOTH regions must flip)",
				kcPath, clusterMeshCNPGPairSubstituteKey, got)
		}
		// The JSON merge patch must MERGE into the substitute map, never
		// replace it — clobbering SOVEREIGN_PRIMARY_REGION/… would fail the
		// chart's required-fail-fast and wedge the whole atomic apply.
		if got := substitute[clusterMeshPrimaryRegionSubstituteKey]; got != testPrimaryRegionLabel {
			t.Errorf("region %q: substitute[%s] = %q, want %q (patch clobbered sibling substitute keys)",
				kcPath, clusterMeshPrimaryRegionSubstituteKey, got, testPrimaryRegionLabel)
		}
		if got := substitute[clusterMeshReplicaRegionSubstituteKey]; got != testReplicaRegionLabel {
			t.Errorf("region %q: substitute[%s] = %q, want %q (patch clobbered sibling substitute keys)",
				kcPath, clusterMeshReplicaRegionSubstituteKey, got, testReplicaRegionLabel)
		}
		stamp := ks.GetAnnotations()[fluxReconcileRequestedAtAnnotation]
		if stamp == "" {
			t.Fatalf("region %q: annotation %q absent — Flux reconcile never requested", kcPath, fluxReconcileRequestedAtAnnotation)
		}
		if _, perr := time.Parse(time.RFC3339Nano, stamp); perr != nil {
			t.Errorf("region %q: annotation %q = %q is not RFC3339Nano: %v", kcPath, fluxReconcileRequestedAtAnnotation, stamp, perr)
		}
	}
}

// TestAutoEstablishClusterMesh_SecondaryKustomizationMissingBlocksFlip
// — the split-side flip is ALL-OR-NOTHING: when the secondary region's
// bootstrap-kit Kustomization is unreadable, the flip must be refused
// on the PRIMARY too. A half-flipped pair (primary half active,
// secondary gated OFF) is exactly the broken hw126 topology — primary
// Cluster waiting forever for a replica the secondary never renders.
func TestAutoEstablishClusterMesh_SecondaryKustomizationMissingBlocksFlip(t *testing.T) {
	fx := newTestFixture(t, []bool{true, true})
	// Secondary dyn client exists but has NO bootstrap-kit Kustomization
	// → the gather phase's Get fails for the secondary region.
	fx.dynClients[fx.secondaryKubeconfigPath] = newFakeKustomizationDynClient(t)
	restore := installClusterMeshClientFactory(fx.clients)
	defer restore()
	restoreDyn := installClusterMeshDynamicClientFactory(fx.dynClients)
	defer restoreDyn()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	statuses, err := fx.handler.AutoEstablishClusterMesh(ctx, fx.dep)
	if err != nil {
		t.Fatalf("AutoEstablishClusterMesh returned error: %v", err)
	}
	requireFullyMeshed(t, statuses)

	ks := getBootstrapKitKustomization(t, fx.dynClients[fx.primaryKubeconfigPath])
	substitute, _, _ := unstructured.NestedStringMap(ks.Object, "spec", "postBuild", "substitute")
	if got, ok := substitute[clusterMeshCNPGPairSubstituteKey]; ok {
		t.Errorf("substitute[%s] = %q on the PRIMARY — flip must be all-or-nothing when the secondary Kustomization is unreadable",
			clusterMeshCNPGPairSubstituteKey, got)
	}
	if stamp := ks.GetAnnotations()[fluxReconcileRequestedAtAnnotation]; stamp != "" {
		t.Errorf("annotation %q = %q set on the PRIMARY despite secondary gather failure",
			fluxReconcileRequestedAtAnnotation, stamp)
	}
}

// TestAutoEstablishClusterMesh_PartialMeshDoesNotFlipCNPGPairGate —
// region B never declares its peer, so the mesh is NOT full. The gate
// flip must NOT happen (🛑 hw124/#3196 anti-pattern guard: flipping on
// raw 2-region-ness — or on partial mesh — renders a replica that can
// never stream its basebackup).
func TestAutoEstablishClusterMesh_PartialMeshDoesNotFlipCNPGPairGate(t *testing.T) {
	fx := newTestFixture(t, []bool{true, false})
	restore := installClusterMeshClientFactory(fx.clients)
	defer restore()
	restoreDyn := installClusterMeshDynamicClientFactory(fx.dynClients)
	defer restoreDyn()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if _, err := fx.handler.AutoEstablishClusterMesh(ctx, fx.dep); err != nil {
		t.Fatalf("AutoEstablishClusterMesh returned error: %v", err)
	}

	ks := getBootstrapKitKustomization(t, fx.dynClients[fx.primaryKubeconfigPath])
	substitute, _, _ := unstructured.NestedStringMap(ks.Object, "spec", "postBuild", "substitute")
	if got, ok := substitute[clusterMeshCNPGPairSubstituteKey]; ok {
		t.Errorf("substitute[%s] = %q — gate flipped on PARTIAL mesh (hw124/#3196 anti-pattern)",
			clusterMeshCNPGPairSubstituteKey, got)
	}
	if stamp := ks.GetAnnotations()[fluxReconcileRequestedAtAnnotation]; stamp != "" {
		t.Errorf("annotation %q = %q set despite partial mesh — reconcile must not be requested",
			fluxReconcileRequestedAtAnnotation, stamp)
	}
}

// TestAutoEstablishClusterMesh_SubstitutePreconditionBlocksCNPGPairFlip
// — even on a fully-established mesh, the flip is refused when the
// substitute map's SOVEREIGN_PRIMARY_REGION / SOVEREIGN_REPLICA_REGION
// are absent, empty, or equal: the bp-cnpg-pair chart `required`s
// distinct non-empty regions when enabled=true, and a render failure
// inside the bootstrap-kit Kustomization fails the WHOLE atomic apply
// (0 HRs). A loud warning must be logged so the gap is debuggable.
func TestAutoEstablishClusterMesh_SubstitutePreconditionBlocksCNPGPairFlip(t *testing.T) {
	cases := []struct {
		name       string
		substitute map[string]any
	}{
		{
			name: "replica-region-missing",
			substitute: map[string]any{
				"SOVEREIGN_FQDN":                      "tcm.example.io",
				clusterMeshPrimaryRegionSubstituteKey: testPrimaryRegionLabel,
			},
		},
		{
			name: "regions-equal",
			substitute: map[string]any{
				"SOVEREIGN_FQDN":                      "tcm.example.io",
				clusterMeshPrimaryRegionSubstituteKey: testPrimaryRegionLabel,
				clusterMeshReplicaRegionSubstituteKey: testPrimaryRegionLabel,
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fx := newTestFixture(t, []bool{true, true})
			fx.dynClients[fx.primaryKubeconfigPath] = newFakeKustomizationDynClient(t,
				buildBootstrapKitKustomization(tc.substitute))
			var logBuf bytes.Buffer
			fx.handler.log = slog.New(slog.NewTextHandler(&logBuf, nil))
			restore := installClusterMeshClientFactory(fx.clients)
			defer restore()
			restoreDyn := installClusterMeshDynamicClientFactory(fx.dynClients)
			defer restoreDyn()

			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()

			statuses, err := fx.handler.AutoEstablishClusterMesh(ctx, fx.dep)
			if err != nil {
				t.Fatalf("AutoEstablishClusterMesh returned error: %v", err)
			}
			requireFullyMeshed(t, statuses)

			// All-or-nothing: the PRIMARY's failed precondition must
			// block the flip on the SECONDARY too (whose own substitute
			// map is healthy) — a half-flipped split-side pair is the
			// hw126 broken topology.
			for _, kcPath := range []string{fx.primaryKubeconfigPath, fx.secondaryKubeconfigPath} {
				ks := getBootstrapKitKustomization(t, fx.dynClients[kcPath])
				substitute, _, _ := unstructured.NestedStringMap(ks.Object, "spec", "postBuild", "substitute")
				if got, ok := substitute[clusterMeshCNPGPairSubstituteKey]; ok {
					t.Errorf("region %q: substitute[%s] = %q — gate flipped despite failed region precondition",
						kcPath, clusterMeshCNPGPairSubstituteKey, got)
				}
				if stamp := ks.GetAnnotations()[fluxReconcileRequestedAtAnnotation]; stamp != "" {
					t.Errorf("region %q: annotation %q = %q set despite failed region precondition",
						kcPath, fluxReconcileRequestedAtAnnotation, stamp)
				}
			}
			if !strings.Contains(logBuf.String(), "refusing to flip SOVEREIGN_ENABLE_CNPG_PAIR") {
				t.Errorf("expected loud warning containing %q in log output, got:\n%s",
					"refusing to flip SOVEREIGN_ENABLE_CNPG_PAIR", logBuf.String())
			}
		})
	}
}

// ── #3254: cross-cluster CNPG replica-auth Secret sync ──────────────

// getCNPGSecret reads a Secret from the cnpg namespace of a fake
// clientset, returning (nil, false) when absent.
func getCNPGSecret(t *testing.T, cs kubernetes.Interface, name string) (*corev1.Secret, bool) {
	t.Helper()
	s, err := cs.CoreV1().Secrets(cnpgPairNamespace).Get(context.Background(), name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, false
	}
	if err != nil {
		t.Fatalf("get Secret %s/%s: %v", cnpgPairNamespace, name, err)
	}
	return s, true
}

// assertGateFlipped/assertGateNotFlipped assert the SOVEREIGN_ENABLE_
// CNPG_PAIR substitute + reconcile annotation state on a region's
// bootstrap-kit Kustomization.
func assertGateFlipped(t *testing.T, dyn dynamic.Interface, region string) {
	t.Helper()
	ks := getBootstrapKitKustomization(t, dyn)
	substitute, _, _ := unstructured.NestedStringMap(ks.Object, "spec", "postBuild", "substitute")
	if got := substitute[clusterMeshCNPGPairSubstituteKey]; got != "true" {
		t.Errorf("region %q: substitute[%s] = %q, want \"true\"", region, clusterMeshCNPGPairSubstituteKey, got)
	}
	if stamp := ks.GetAnnotations()[fluxReconcileRequestedAtAnnotation]; stamp == "" {
		t.Errorf("region %q: reconcile annotation absent — Flux reconcile never requested", region)
	}
}

func assertGateNotFlipped(t *testing.T, dyn dynamic.Interface, region string) {
	t.Helper()
	ks := getBootstrapKitKustomization(t, dyn)
	substitute, _, _ := unstructured.NestedStringMap(ks.Object, "spec", "postBuild", "substitute")
	if got, ok := substitute[clusterMeshCNPGPairSubstituteKey]; ok {
		t.Errorf("region %q: substitute[%s] = %q — gate flipped when it must stay OFF", region, clusterMeshCNPGPairSubstituteKey, got)
	}
	if stamp := ks.GetAnnotations()[fluxReconcileRequestedAtAnnotation]; stamp != "" {
		t.Errorf("region %q: reconcile annotation = %q set when the flip must be refused", region, stamp)
	}
}

// TestAutoEstablishClusterMesh_FullMeshSyncsReplicaAuthSecretsThenFlips
// — happy path: a fully-meshed 2-region prov copies BOTH primary CNPG
// replica-auth Secrets (the `-replication` client cert + the `-ca`) onto
// the replica cluster's `cnpg` namespace AND THEN flips both regions'
// SOVEREIGN_ENABLE_CNPG_PAIR gates. Without the copy the replica Cluster
// CR's externalClusters sslKey/sslCert/sslRootCert refs would dangle and
// the WAL stream could never authenticate (#3254).
func TestAutoEstablishClusterMesh_FullMeshSyncsReplicaAuthSecretsThenFlips(t *testing.T) {
	fx := newTestFixture(t, []bool{true, true})
	restore := installClusterMeshClientFactory(fx.clients)
	defer restore()
	restoreDyn := installClusterMeshDynamicClientFactory(fx.dynClients)
	defer restoreDyn()

	// Sanity: the replica starts WITHOUT the source Secrets.
	replicaCS := fx.clients[fx.secondaryKubeconfigPath]
	for _, name := range cnpgPairReplicaAuthSecrets {
		if _, ok := getCNPGSecret(t, replicaCS, name); ok {
			t.Fatalf("precondition: replica unexpectedly already has Secret %s", name)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	statuses, err := fx.handler.AutoEstablishClusterMesh(ctx, fx.dep)
	if err != nil {
		t.Fatalf("AutoEstablishClusterMesh returned error: %v", err)
	}
	requireFullyMeshed(t, statuses)

	// Both source Secrets must now exist on the replica, byte-identical.
	primaryCS := fx.clients[fx.primaryKubeconfigPath]
	for _, name := range cnpgPairReplicaAuthSecrets {
		got, ok := getCNPGSecret(t, replicaCS, name)
		if !ok {
			t.Fatalf("replica missing copied Secret %s — replica WAL-stream auth would dangle", name)
		}
		src, _ := getCNPGSecret(t, primaryCS, name)
		for k, v := range src.Data {
			if string(got.Data[k]) != string(v) {
				t.Errorf("Secret %s key %q: replica=%q want %q (copy not byte-identical)", name, k, got.Data[k], v)
			}
		}
		if got.Type != src.Type {
			t.Errorf("Secret %s: replica Type=%q want %q", name, got.Type, src.Type)
		}
		// Server-side metadata must be stripped (no inherited UID).
		if got.UID == src.UID && src.UID != "" {
			t.Errorf("Secret %s: replica inherited the primary's UID %q — server-side metadata not stripped", name, got.UID)
		}
	}

	// AND the gate flipped on BOTH regions.
	assertGateFlipped(t, fx.dynClients[fx.primaryKubeconfigPath], "primary")
	assertGateFlipped(t, fx.dynClients[fx.secondaryKubeconfigPath], "secondary")
}

// TestAutoEstablishClusterMesh_SharedPGEnabled_SyncsSharedReplicaAuthThenFlips
// (#3571) — when SOVEREIGN_ENABLE_SHARED_PG=true the bp-postgres shared
// instances (shared-pg/-b/-c) ride the SAME crossRegion flip, so their
// `<instance>-replication`/`-ca` Secrets (namespace shared-data) must also be
// copied primary → replica before the gate flips. Assert all 6 land on the
// replica byte-identical AND the gate flips on both regions.
func TestAutoEstablishClusterMesh_SharedPGEnabled_SyncsSharedReplicaAuthThenFlips(t *testing.T) {
	fx := newTestFixture(t, []bool{true, true})
	enableSharedPGInFixture(t, fx)
	restore := installClusterMeshClientFactory(fx.clients)
	defer restore()
	restoreDyn := installClusterMeshDynamicClientFactory(fx.dynClients)
	defer restoreDyn()

	// Sanity: the replica starts WITHOUT the shared-pg source Secrets.
	replicaCS := fx.clients[fx.secondaryKubeconfigPath]
	for _, name := range sharedPGReplicaAuthSecrets {
		if _, err := replicaCS.CoreV1().Secrets(sharedPGNamespace).Get(context.Background(), name, metav1.GetOptions{}); err == nil {
			t.Fatalf("precondition: replica unexpectedly already has shared-pg Secret %s", name)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	statuses, err := fx.handler.AutoEstablishClusterMesh(ctx, fx.dep)
	if err != nil {
		t.Fatalf("AutoEstablishClusterMesh returned error: %v", err)
	}
	requireFullyMeshed(t, statuses)

	// All 6 shared-pg source Secrets must now exist on the replica, byte-identical.
	primaryCS := fx.clients[fx.primaryKubeconfigPath]
	for _, name := range sharedPGReplicaAuthSecrets {
		got, err := replicaCS.CoreV1().Secrets(sharedPGNamespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("replica missing copied shared-pg Secret %s — replica WAL-stream auth would dangle: %v", name, err)
		}
		src, _ := primaryCS.CoreV1().Secrets(sharedPGNamespace).Get(ctx, name, metav1.GetOptions{})
		for k, v := range src.Data {
			if string(got.Data[k]) != string(v) {
				t.Errorf("shared-pg Secret %s key %q: replica=%q want %q (copy not byte-identical)", name, k, got.Data[k], v)
			}
		}
	}

	// AND the gate flipped on BOTH regions (so the shared-pg replica halves render).
	assertGateFlipped(t, fx.dynClients[fx.primaryKubeconfigPath], "primary")
	assertGateFlipped(t, fx.dynClients[fx.secondaryKubeconfigPath], "secondary")
}

// TestAutoEstablishClusterMesh_SharedPGEnabled_MissingSourceRefusesReplicaFlip
// (#3571) — shared-pg ON but one shared engine's source Secret not yet minted
// (its postgres mid-bootstrap) → the replica side is refused (its gate stays
// OFF) while the primary side flips (stage 1). Mirrors the cnpg-pair
// missing-source guard, extended to the shared-pg secret set.
func TestAutoEstablishClusterMesh_SharedPGEnabled_MissingSourceRefusesReplicaFlip(t *testing.T) {
	fx := newTestFixture(t, []bool{true, true})
	enableSharedPGInFixture(t, fx)
	// Remove ONE shared-pg source Secret from the primary.
	primaryCS := fx.clients[fx.primaryKubeconfigPath]
	if err := primaryCS.CoreV1().Secrets(sharedPGNamespace).Delete(context.Background(), "shared-pg-b-replication", metav1.DeleteOptions{}); err != nil {
		t.Fatalf("delete shared-pg source Secret: %v", err)
	}
	var logBuf bytes.Buffer
	fx.handler.log = slog.New(slog.NewTextHandler(&logBuf, nil))
	restore := installClusterMeshClientFactory(fx.clients)
	defer restore()
	restoreDyn := installClusterMeshDynamicClientFactory(fx.dynClients)
	defer restoreDyn()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	statuses, err := fx.handler.AutoEstablishClusterMesh(ctx, fx.dep)
	if err != nil {
		t.Fatalf("AutoEstablishClusterMesh returned error: %v", err)
	}
	requireFullyMeshed(t, statuses)

	// Two-stage: primary flips, replica refused until the shared-pg auth lands.
	assertGateFlipped(t, fx.dynClients[fx.primaryKubeconfigPath], "primary")
	assertGateNotFlipped(t, fx.dynClients[fx.secondaryKubeconfigPath], "secondary")
	if !strings.Contains(logBuf.String(), "shared-pg replica-auth sync: source Secret unavailable on primary") {
		t.Errorf("expected a loud warning about the missing shared-pg source Secret, got:\n%s", logBuf.String())
	}
}

// TestAutoEstablishClusterMesh_SharedPGDisabled_DoesNotBlockFlip (#3571) —
// when SOVEREIGN_ENABLE_SHARED_PG is absent/false the shared instances render
// empty releases, CNPG never mints their Secrets, and the shared-pg sync must
// be SKIPPED entirely — the cnpg-pair flip proceeds even with NO shared-pg
// source Secrets present. This is the default-shape regression-lock.
func TestAutoEstablishClusterMesh_SharedPGDisabled_DoesNotBlockFlip(t *testing.T) {
	fx := newTestFixture(t, []bool{true, true})
	// Deliberately do NOT enable shared-pg and do NOT seed any shared-pg
	// Secret (the default fixture). The cnpg-pair sync still has its own
	// secrets seeded by newTestFixture.
	restore := installClusterMeshClientFactory(fx.clients)
	defer restore()
	restoreDyn := installClusterMeshDynamicClientFactory(fx.dynClients)
	defer restoreDyn()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	statuses, err := fx.handler.AutoEstablishClusterMesh(ctx, fx.dep)
	if err != nil {
		t.Fatalf("AutoEstablishClusterMesh returned error: %v", err)
	}
	requireFullyMeshed(t, statuses)

	// The gate flips on BOTH regions despite ZERO shared-pg Secrets present —
	// the shared-pg sync was skipped (flag off), not refused.
	assertGateFlipped(t, fx.dynClients[fx.primaryKubeconfigPath], "primary")
	assertGateFlipped(t, fx.dynClients[fx.secondaryKubeconfigPath], "secondary")
	// And no shared-pg Secret was conjured onto the replica.
	replicaCS := fx.clients[fx.secondaryKubeconfigPath]
	if _, err := replicaCS.CoreV1().Secrets(sharedPGNamespace).Get(ctx, "shared-pg-replication", metav1.GetOptions{}); err == nil {
		t.Errorf("shared-pg Secret appeared on the replica despite shared-pg being disabled")
	}
}

// TestAutoEstablishClusterMesh_MissingSourceSecretRefusesFlip — when the
// primary has NOT yet produced one of the CNPG replica-auth Secrets (its
// postgres is still bootstrapping — CNPG mints `-replication`/`-ca` only
// after initdb), the TWO-STAGE flip (#3241 first-flip deadlock) flips
// the PRIMARY side anyway (its Cluster has no dependency on those
// Secrets — it is what MINTS them) but REFUSES the replica side: its
// gate stays OFF and no Secret lands on the replica. The level-trigger
// re-run converges once the primary's Secret appears.
func TestAutoEstablishClusterMesh_MissingSourceSecretRefusesFlip(t *testing.T) {
	fx := newTestFixture(t, []bool{true, true})
	// Remove ONE source Secret from the primary (simulates postgres
	// mid-bootstrap).
	primaryCS := fx.clients[fx.primaryKubeconfigPath]
	if err := primaryCS.CoreV1().Secrets(cnpgPairNamespace).Delete(context.Background(), cnpgPairReplicationCert, metav1.DeleteOptions{}); err != nil {
		t.Fatalf("delete source Secret: %v", err)
	}
	var logBuf bytes.Buffer
	fx.handler.log = slog.New(slog.NewTextHandler(&logBuf, nil))
	restore := installClusterMeshClientFactory(fx.clients)
	defer restore()
	restoreDyn := installClusterMeshDynamicClientFactory(fx.dynClients)
	defer restoreDyn()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	statuses, err := fx.handler.AutoEstablishClusterMesh(ctx, fx.dep)
	if err != nil {
		t.Fatalf("AutoEstablishClusterMesh returned error: %v", err)
	}
	requireFullyMeshed(t, statuses)

	// Two-stage: the primary side flips (stage 1, unconditional); the
	// replica side is refused until its auth Secrets can be synced.
	assertGateFlipped(t, fx.dynClients[fx.primaryKubeconfigPath], "primary")
	assertGateNotFlipped(t, fx.dynClients[fx.secondaryKubeconfigPath], "secondary")
	// The OTHER source Secret (the -ca) must NOT have been partially
	// copied — the source read is all-or-nothing before any copy.
	replicaCS := fx.clients[fx.secondaryKubeconfigPath]
	if _, ok := getCNPGSecret(t, replicaCS, cnpgPairReplicationCA); ok {
		t.Errorf("replica got %s despite missing sibling source Secret — copy must be all-or-nothing", cnpgPairReplicationCA)
	}
	if !strings.Contains(logBuf.String(), "source Secret unavailable on primary") {
		t.Errorf("expected a loud warning about the missing source Secret, got:\n%s", logBuf.String())
	}
}

// TestAutoEstablishClusterMesh_ReplicaCopyFailureRefusesFlip — when the
// copy to the replica cluster fails (here: a reactor rejects the Secret
// write), the REPLICA side is refused: its gate stays OFF (a replica
// gate ON without its auth Secrets is the broken topology this guard
// prevents). The PRIMARY side flips regardless (stage 1 of the #3241
// two-stage flip — it has no dependency on the replica copy).
func TestAutoEstablishClusterMesh_ReplicaCopyFailureRefusesFlip(t *testing.T) {
	fx := newTestFixture(t, []bool{true, true})
	// Make every Secret write into the replica's cnpg namespace fail.
	replicaCS := fx.clients[fx.secondaryKubeconfigPath].(*kfake.Clientset)
	failWrite := func(action ktesting.Action) (bool, runtime.Object, error) {
		if action.GetNamespace() == cnpgPairNamespace {
			return true, nil, fmt.Errorf("injected replica Secret write failure")
		}
		return false, nil, nil
	}
	replicaCS.PrependReactor("create", "secrets", failWrite)
	replicaCS.PrependReactor("update", "secrets", failWrite)

	var logBuf bytes.Buffer
	fx.handler.log = slog.New(slog.NewTextHandler(&logBuf, nil))
	restore := installClusterMeshClientFactory(fx.clients)
	defer restore()
	restoreDyn := installClusterMeshDynamicClientFactory(fx.dynClients)
	defer restoreDyn()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	statuses, err := fx.handler.AutoEstablishClusterMesh(ctx, fx.dep)
	if err != nil {
		t.Fatalf("AutoEstablishClusterMesh returned error: %v", err)
	}
	requireFullyMeshed(t, statuses)

	assertGateFlipped(t, fx.dynClients[fx.primaryKubeconfigPath], "primary")
	assertGateNotFlipped(t, fx.dynClients[fx.secondaryKubeconfigPath], "secondary")
	if !strings.Contains(logBuf.String(), "copy to replica failed") {
		t.Errorf("expected a loud warning about the failed replica copy, got:\n%s", logBuf.String())
	}
}

// TestAutoEstablishClusterMesh_ReRunAfterSecretsAppearConverges — the
// hw126 22:38 state (#3241/#3236): the mesh is fully established on the
// FIRST attempt (both LBs present) but the slot-16b flip REFUSES because
// the primary postgres hasn't minted its replica-auth Secrets yet. The
// prior loop treated "mesh meshed" as converged and STOPPED, so the flip
// stayed unapplied until a manual catalyst-api restart.
//
// With the flip-convergence signal threaded out of
// enableCNPGPairAfterFullMesh, the reconcile loop must now treat
// "meshed but flip refused" as NOT-converged and keep retrying on its own
// backoff. This test drives the LOOP (runAutoEstablishClusterMesh) ONCE
// — no fresh kick — and proves it converges across two attempts: attempt
// 1 meshes + refuses the flip; a goroutine then mints the source Secret
// (the primary finishing initdb); attempt 2 copies both Secrets and flips
// both gates; the loop stops with the final success event.
func TestAutoEstablishClusterMesh_ReRunAfterSecretsAppearConverges(t *testing.T) {
	fx := newTestFixture(t, []bool{true, true})
	primaryCS := fx.clients[fx.primaryKubeconfigPath]
	// Source Secret missing at the start → attempt 1's flip refuses even
	// though the mesh is full (both regions declare their peer from the start).
	if err := primaryCS.CoreV1().Secrets(cnpgPairNamespace).Delete(context.Background(), cnpgPairReplicationCert, metav1.DeleteOptions{}); err != nil {
		t.Fatalf("delete source Secret: %v", err)
	}
	restore := installClusterMeshClientFactory(fx.clients)
	defer restore()
	restoreDyn := installClusterMeshDynamicClientFactory(fx.dynClients)
	defer restoreDyn()

	// Fast retry knobs so the loop's two attempts complete in milliseconds.
	fx.handler.clusterMeshRetryInitialBackoff = 20 * time.Millisecond
	fx.handler.clusterMeshRetryMaxBackoff = 60 * time.Millisecond
	fx.handler.clusterMeshRetryBudget = 20 * time.Second
	fx.handler.clusterMeshAttemptTimeout = 5 * time.Second
	// #3583: release the post-convergence steady-state heal phase so the loop
	// returns (this test asserts the convergence path).
	fx.handler.clusterMeshSteadyStateInterval = 20 * time.Millisecond
	stopSteady := watchAndStopSteadyStateOnConverged(fx)
	defer stopSteady()

	// Once attempt 1 reports "meshed but the cnpg-pair flip has not landed"
	// (the new retry shape), the primary postgres finishes initdb → CNPG
	// mints the Secret. The level-trigger's whole point: a later-appearing
	// Secret still converges with NO external re-kick.
	secretDone := make(chan error, 1)
	go func() {
		deadline := time.Now().Add(15 * time.Second)
		for time.Now().Before(deadline) {
			if hasClusterMeshEvent(fx.dep, "warn", "cnpg-pair flip has not landed", "retrying in") {
				_, err := primaryCS.CoreV1().Secrets(cnpgPairNamespace).Create(context.Background(), &corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: cnpgPairReplicationCert, Namespace: cnpgPairNamespace},
					Type:       corev1.SecretTypeTLS,
					Data:       map[string][]byte{"tls.crt": []byte("REPL-CERT-2"), "tls.key": []byte("REPL-KEY-2")},
				}, metav1.CreateOptions{})
				secretDone <- err
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
		secretDone <- fmt.Errorf("never observed the meshed-but-flip-pending retry event")
	}()

	loopDone := make(chan struct{})
	go func() {
		fx.handler.runAutoEstablishClusterMesh(fx.dep)
		close(loopDone)
	}()
	select {
	case <-loopDone:
	case <-time.After(25 * time.Second):
		t.Fatalf("reconcile loop did not terminate; events:\n%s", dumpClusterMeshEvents(fx.dep))
	}
	if err := <-secretDone; err != nil {
		t.Fatalf("source-Secret mint goroutine: %v", err)
	}

	// Attempt 1 emitted the meshed-but-flip-pending retry event (proves the
	// loop did NOT stop on mesh-only readiness — the hw126 regression).
	if !hasClusterMeshEvent(fx.dep, "warn", "cnpg-pair flip has not landed", "retrying in") {
		t.Errorf("expected a meshed-but-flip-pending retry event; events:\n%s", dumpClusterMeshEvents(fx.dep))
	}
	// Final success event — the loop stops cleanly only once the flip lands.
	if !hasClusterMeshEvent(fx.dep, "info", "fully meshed (2/2 regions)", "cnpg-pair flip landed", "reconcile loop complete") {
		t.Errorf("expected final success event after flip converged; events:\n%s", dumpClusterMeshEvents(fx.dep))
	}

	// The convergence happened: both replica-auth Secrets copied + both
	// gates flipped — within ONE loop invocation, no fresh kick.
	replicaCS := fx.clients[fx.secondaryKubeconfigPath]
	for _, name := range cnpgPairReplicaAuthSecrets {
		if _, ok := getCNPGSecret(t, replicaCS, name); !ok {
			t.Errorf("replica still missing Secret %s after source appeared", name)
		}
	}
	assertGateFlipped(t, fx.dynClients[fx.primaryKubeconfigPath], "primary")
	assertGateFlipped(t, fx.dynClients[fx.secondaryKubeconfigPath], "secondary")
}

// TestEnableCNPGPair_TwoStageFirstFlip locks in the #3241 first-flip
// fix: on a FRESH env the primary's replica-auth Secrets cannot exist
// yet (CNPG mints them only after the primary postgres initdb's, and
// that postgres only renders once the gate flips ON). Run 1 with the
// Secrets ABSENT must flip the PRIMARY region's Kustomization, leave
// the replica's OFF, and report NOT-converged. Run 2 with the Secrets
// present (initdb finished) must flip the replica too and converge.
// The pre-fix behaviour — sync gating ALL patches — left both regions
// OFF forever (the hw128 live deadlock).
func TestEnableCNPGPair_TwoStageFirstFlip(t *testing.T) {
	fx := newTestFixture(t, []bool{true, true})
	restore := installClusterMeshClientFactory(fx.clients)
	defer restore()
	restoreDyn := installClusterMeshDynamicClientFactory(fx.dynClients)
	defer restoreDyn()

	// Delete the fixture-seeded primary replica-auth Secrets — the
	// fresh-env state where the primary postgres has not initdb'd.
	primaryCS := fx.clients[fx.primaryKubeconfigPath]
	for _, name := range cnpgPairReplicaAuthSecrets {
		if err := primaryCS.CoreV1().Secrets(cnpgPairNamespace).Delete(
			context.Background(), name, metav1.DeleteOptions{}); err != nil {
			t.Fatalf("delete seeded secret %s: %v", name, err)
		}
	}

	gateOf := func(kcPath string) string {
		t.Helper()
		ks, err := fx.dynClients[kcPath].Resource(fluxKustomizationGVR).
			Namespace(fluxSystemNamespace).Get(context.Background(), bootstrapKitKustomizationName, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("get Kustomization (%s): %v", kcPath, err)
		}
		sub, _, _ := unstructured.NestedStringMap(ks.Object, "spec", "postBuild", "substitute")
		return sub[clusterMeshCNPGPairSubstituteKey]
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Run 1 — Secrets absent: primary flips ON, replica stays OFF,
	// flip reports not-converged so the level-trigger re-runs.
	_, converged, err := fx.handler.autoEstablishClusterMesh(ctx, fx.dep)
	if err != nil {
		t.Fatalf("run 1: %v", err)
	}
	if converged {
		t.Fatalf("run 1 reported converged despite missing replica-auth Secrets")
	}
	if g := gateOf(fx.primaryKubeconfigPath); g != "true" {
		t.Errorf("run 1: PRIMARY region gate = %q, want \"true\" (stage-1 unconditional)", g)
	}
	if g := gateOf(fx.secondaryKubeconfigPath); g == "true" {
		t.Errorf("run 1: REPLICA region gate flipped ON before its auth Secrets exist")
	}

	// Primary postgres "finishes initdb": re-seed the Secrets.
	seedCNPGPairSourceSecrets(t, primaryCS)

	// Run 2 — idempotent re-run converges: replica flips too.
	_, converged, err = fx.handler.autoEstablishClusterMesh(ctx, fx.dep)
	if err != nil {
		t.Fatalf("run 2: %v", err)
	}
	if !converged {
		t.Fatalf("run 2 not converged despite Secrets present")
	}
	if g := gateOf(fx.secondaryKubeconfigPath); g != "true" {
		t.Errorf("run 2: REPLICA region gate = %q, want \"true\"", g)
	}
}

// TestShouldStartupClusterMeshReconcile_RescuesTimeoutRecords locks in
// the #3285/hw130 doctrine gap: a Phase-1 TIMEOUT record ("components
// observed, none hard-failed") keeps converging under Flux and must
// NOT be abandoned by the mesh orchestrator — previously the gate's
// status=="ready" check excluded it forever (hw130 sat fully converged
// with 0/0 mesh). failed-by-TIMEOUT is rescuable; hard failures stay
// excluded.
func TestShouldStartupClusterMeshReconcile_RescuesTimeoutRecords(t *testing.T) {
	dir := t.TempDir()
	h := &Handler{log: silentLogger(), kubeconfigsDir: dir}
	const depID = "hw130timeoutrescue"
	if err := os.WriteFile(filepath.Join(dir, depID+".yaml"), []byte("apiVersion: v1\nkind: Config\n"), 0o600); err != nil {
		t.Fatalf("write kubeconfig: %v", err)
	}
	regions := []provisioner.RegionSpec{
		{Provider: "huawei", CloudRegion: "me-east-215-a"},
		{Provider: "huawei", CloudRegion: "me-east-215-b"},
	}
	mk := func(status, outcome string) *Deployment {
		return &Deployment{ID: depID, Status: status,
			Request: provisioner.Request{Regions: regions},
			Result:  &provisioner.Result{Phase1Outcome: outcome}}
	}
	if !h.shouldStartupClusterMeshReconcile(mk("failed", helmwatch.OutcomeTimeout)) {
		t.Errorf("failed+timeout record must be rescued (the hw130 abandonment)")
	}
	// #6040 INVERTED (was "must stay excluded"). OutcomeFailed means Phase 1
	// ran and WATCHED components to a terminal census — only possible while
	// both regions' apiservers answer — so it is a HelmRelease statement, not
	// a reachability statement. hw293 proved the cost of treating it as the
	// latter: one dormant chart over the #6004 1 MiB ceiling left BOTH regions
	// at "Found 0 cluster configurations" and 503'd half of every fresh TCP
	// connection through the gateway ELB. flux-not-reconciling stays excluded
	// below — that one IS a reachability statement.
	if !h.shouldStartupClusterMeshReconcile(mk("failed", helmwatch.OutcomeFailed)) {
		t.Errorf("failed+component-census record must be rescued (the hw293 abandonment, #6040)")
	}
	if h.shouldStartupClusterMeshReconcile(mk("failed", "flux-not-reconciling")) {
		t.Errorf("flux-not-reconciling record must stay excluded")
	}
	if !h.shouldStartupClusterMeshReconcile(mk("ready", helmwatch.OutcomeReady)) {
		t.Errorf("ready record must still pass")
	}
}

// ── #3583 steady-state self-heal + copy-skip-on-match ───────────────────

// TestCopySecretAcrossClusters_SkipsUpdateWhenUnchanged locks in the
// #3583 write-elision: copying a Secret that already matches the source on
// the destination must NOT issue an Update (so a steady-state heal pass
// stays a cheap Get+compare). A fake-clientset "update" reactor counts the
// Update calls: zero across an unchanged re-copy proves the write was
// elided; one more after the source drifts proves the heal write still
// fires.
func TestCopySecretAcrossClusters_SkipsUpdateWhenUnchanged(t *testing.T) {
	h := &Handler{log: silentLogger()}
	dst := kfake.NewSimpleClientset()
	var updates int
	dst.PrependReactor("update", "secrets", func(action ktesting.Action) (bool, runtime.Object, error) {
		updates++
		return false, nil, nil // fall through to the default tracker
	})
	ctx := context.Background()
	if _, err := dst.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{Name: sharedPGNamespace},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatalf("create namespace: %v", err)
	}

	src := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "shared-pg-replication", Namespace: sharedPGNamespace},
		Type:       corev1.SecretTypeTLS,
		Data:       map[string][]byte{"tls.crt": []byte("CRT-1"), "tls.key": []byte("KEY-1")},
	}

	// First copy creates the Secret (a Create, not an Update).
	// The create path must report changed=true: the caller records the
	// delivery, which restarts a follower release that stalled waiting for it.
	changed, err := h.copySecretAcrossClusters(ctx, src, dst, sharedPGNamespace)
	if err != nil {
		t.Fatalf("first copy (create): %v", err)
	}
	if !changed {
		t.Errorf("create path reported changed=false, want true — the delivery of a first copy would never be recorded")
	}
	if updates != 0 {
		t.Fatalf("create path issued %d Update(s), want 0", updates)
	}

	// Second copy with an IDENTICAL source must be a no-op — no Update, and
	// changed=false so a steady-state pass records no new delivery.
	changed, err = h.copySecretAcrossClusters(ctx, src, dst, sharedPGNamespace)
	if err != nil {
		t.Fatalf("second copy (unchanged): %v", err)
	}
	if changed {
		t.Errorf("unchanged re-copy reported changed=true, want false — every level-trigger pass would record a new delivery")
	}
	if updates != 0 {
		t.Errorf("unchanged re-copy issued %d Update(s), want 0 — write-elision regressed (a heal pass would churn the apiserver every interval)", updates)
	}

	// Now drift the source — the next copy MUST write (exactly one Update)
	// so a genuine heal still lands, and changed=true so the new bytes are
	// recorded as a delivery.
	drifted := src.DeepCopy()
	drifted.Data["tls.crt"] = []byte("CRT-2-HEALED")
	changed, err = h.copySecretAcrossClusters(ctx, drifted, dst, sharedPGNamespace)
	if err != nil {
		t.Fatalf("third copy (drifted): %v", err)
	}
	if !changed {
		t.Errorf("drifted re-copy reported changed=false, want true — a genuine rotation would never be recorded as a delivery")
	}
	if updates != 1 {
		t.Errorf("drifted re-copy issued %d Update(s), want exactly 1 — the heal Update never fired", updates)
	}
	afterHeal, err := dst.CoreV1().Secrets(sharedPGNamespace).Get(ctx, src.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get after heal copy: %v", err)
	}
	if string(afterHeal.Data["tls.crt"]) != "CRT-2-HEALED" {
		t.Errorf("drifted re-copy left stale bytes %q, want %q", afterHeal.Data["tls.crt"], "CRT-2-HEALED")
	}
}

// TestReplicaAuthCopyRecordsFollowerDelivery: the replication Secrets of the
// database-pair switch are the one follower input the API still copies, so
// the copy records its delivery for the follower heal
// (crossregion.HealReleases reads it to restart a release that stalled
// waiting for the Secret). A Create or a changed Update records the pass's
// start under the replica's region key and the Secret's "<namespace>/<name>";
// a replica that already holds the bytes records nothing.
func TestReplicaAuthCopyRecordsFollowerDelivery(t *testing.T) {
	ctx := context.Background()
	kinds := []struct {
		name      string
		namespace string
		secrets   []string
		sync      func(h *Handler, dep *Deployment, slots []regionSlot) bool
	}{
		{"cnpg-pair", cnpgPairNamespace, cnpgPairReplicaAuthSecrets, func(h *Handler, dep *Deployment, slots []regionSlot) bool {
			return h.syncCNPGPairReplicaAuthSecrets(ctx, dep, slots)
		}},
		{"shared-pg", sharedPGNamespace, sharedPGReplicaAuthSecrets, func(h *Handler, dep *Deployment, slots []regionSlot) bool {
			return h.syncSharedPGReplicaAuthSecrets(ctx, dep, slots)
		}},
	}
	seed := func(t *testing.T, cs *kfake.Clientset, namespace, name, payload string) {
		t.Helper()
		if _, err := cs.CoreV1().Secrets(namespace).Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
			Type:       corev1.SecretTypeOpaque,
			Data:       map[string][]byte{"tls.crt": []byte(payload + "-crt")},
		}, metav1.CreateOptions{}); err != nil {
			t.Fatalf("seed Secret %s/%s: %v", namespace, name, err)
		}
	}
	for _, k := range kinds {
		t.Run(k.name, func(t *testing.T) {
			primary := kfake.NewSimpleClientset()
			empty := kfake.NewSimpleClientset()
			same := kfake.NewSimpleClientset()
			drifted := kfake.NewSimpleClientset()
			for _, name := range k.secrets {
				seed(t, primary, k.namespace, name, "A")
				seed(t, same, k.namespace, name, "A")
				payload := "A"
				if name == k.secrets[0] {
					payload = "B"
				}
				seed(t, drifted, k.namespace, name, payload)
			}
			h := &Handler{log: silentLogger()}
			dep := &Deployment{ID: "dep-delivery"}
			slots := []regionSlot{
				{key: "", clientset: primary},
				{key: "region-empty", clientset: empty},
				{key: "region-same", clientset: same},
				{key: "region-drifted", clientset: drifted},
			}
			before := time.Now().UTC()
			if !k.sync(h, dep, slots) {
				t.Fatalf("%s sync refused with every source present", k.name)
			}
			after := time.Now().UTC()
			recorded := func(region, secret string) time.Time {
				return h.followerDeliveries.At(dep.ID, region, secret)
			}
			wantPassStart := func(region, secret string) {
				t.Helper()
				at := recorded(region, secret)
				if at.IsZero() || at.Before(before) || at.After(after) {
					t.Errorf("delivery of %q to %s = %v, want the pass's start within [%v, %v]", secret, region, at, before, after)
				}
			}
			wantNone := func(region, secret string) {
				t.Helper()
				if at := recorded(region, secret); !at.IsZero() {
					t.Errorf("delivery of %q to %s recorded at %v, want none: nothing was written there", secret, region, at)
				}
			}

			wantPassStart("region-empty", "")
			for _, name := range k.secrets {
				wantPassStart("region-empty", k.namespace+"/"+name)
			}
			wantNone("region-same", "")
			for _, name := range k.secrets {
				wantNone("region-same", k.namespace+"/"+name)
			}
			wantPassStart("region-drifted", "")
			wantPassStart("region-drifted", k.namespace+"/"+k.secrets[0])
			for _, name := range k.secrets[1:] {
				wantNone("region-drifted", k.namespace+"/"+name)
			}
			wantNone("", "")
			if first, last := recorded("region-empty", ""), recorded("region-drifted", ""); !first.Equal(last) {
				t.Errorf("one pass recorded two start times (%v, %v), want one", first, last)
			}
		})
	}
}

// TestRunClusterMeshSteadyStateHeal_ReCopiesDeletedReplicaSecret is the
// heart of #3583: after first convergence the steady-state heal phase
// keeps re-running the idempotent establish, so a replica-auth Secret that
// gets collaterally deleted out of the replica's namespace (the hw144
// shared-pg case, and the cnpg-pair case) is re-copied on the next pass —
// no catalyst-api restart required. Drives runClusterMeshSteadyStateHeal
// directly with a sub-second interval; deletes BOTH a shared-pg and a
// cnpg-pair replica Secret; asserts both reappear; then flips status away
// from "ready" to terminate the goroutine (the wipe path).
func TestRunClusterMeshSteadyStateHeal_ReCopiesDeletedReplicaSecret(t *testing.T) {
	fx := newTestFixture(t, []bool{true, true})
	enableSharedPGInFixture(t, fx)
	restore := installClusterMeshClientFactory(fx.clients)
	defer restore()
	restoreDyn := installClusterMeshDynamicClientFactory(fx.dynClients)
	defer restoreDyn()

	// Land first convergence: one establish copies every replica-auth Secret
	// and flips the gate. (This is the state the retry loop reaches right
	// before it hands off to the steady-state heal phase.)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := fx.handler.AutoEstablishClusterMesh(ctx, fx.dep); err != nil {
		t.Fatalf("initial establish: %v", err)
	}
	replicaCS := fx.clients[fx.secondaryKubeconfigPath]
	// Sanity: both a shared-pg and a cnpg-pair replica Secret are present.
	sharedVictim := sharedPGReplicaAuthSecrets[0]
	cnpgVictim := cnpgPairReplicaAuthSecrets[0]
	if _, err := replicaCS.CoreV1().Secrets(sharedPGNamespace).Get(ctx, sharedVictim, metav1.GetOptions{}); err != nil {
		t.Fatalf("precondition: shared-pg replica Secret %s should exist after first establish: %v", sharedVictim, err)
	}
	if _, ok := getCNPGSecret(t, replicaCS, cnpgVictim); !ok {
		t.Fatalf("precondition: cnpg-pair replica Secret %s should exist after first establish", cnpgVictim)
	}

	// hw144 shape: convergence churn collaterally deletes the replica-auth
	// Secrets out of the replica's namespaces.
	if err := replicaCS.CoreV1().Secrets(sharedPGNamespace).Delete(ctx, sharedVictim, metav1.DeleteOptions{}); err != nil {
		t.Fatalf("delete shared-pg replica Secret: %v", err)
	}
	if err := replicaCS.CoreV1().Secrets(cnpgPairNamespace).Delete(ctx, cnpgVictim, metav1.DeleteOptions{}); err != nil {
		t.Fatalf("delete cnpg-pair replica Secret: %v", err)
	}

	// Sub-second heal cadence so the next pass fires in milliseconds.
	fx.handler.clusterMeshSteadyStateInterval = 20 * time.Millisecond
	fx.handler.clusterMeshAttemptTimeout = 5 * time.Second

	healDone := make(chan struct{})
	go func() {
		fx.handler.runClusterMeshSteadyStateHeal(fx.dep, nil)
		close(healDone)
	}()

	// Poll for both Secrets to reappear — the steady-state pass self-heals.
	deadline := time.Now().Add(10 * time.Second)
	healed := false
	for time.Now().Before(deadline) {
		_, sErr := replicaCS.CoreV1().Secrets(sharedPGNamespace).Get(context.Background(), sharedVictim, metav1.GetOptions{})
		_, cOK := getCNPGSecret(t, replicaCS, cnpgVictim)
		if sErr == nil && cOK {
			healed = true
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !healed {
		t.Fatalf("steady-state heal did not re-copy the deleted replica Secrets;\nevents:\n%s", dumpClusterMeshEvents(fx.dep))
	}

	// The re-copied Secrets must be byte-identical to the primary source —
	// a hollow placeholder would not authenticate the WAL stream.
	primaryCS := fx.clients[fx.primaryKubeconfigPath]
	srcShared, err := primaryCS.CoreV1().Secrets(sharedPGNamespace).Get(context.Background(), sharedVictim, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get primary shared-pg source %s: %v", sharedVictim, err)
	}
	gotShared, err := replicaCS.CoreV1().Secrets(sharedPGNamespace).Get(context.Background(), sharedVictim, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get re-healed shared-pg replica %s: %v", sharedVictim, err)
	}
	for k, v := range srcShared.Data {
		if string(gotShared.Data[k]) != string(v) {
			t.Errorf("re-healed shared-pg Secret %s key %q: replica=%q want %q (heal copy not byte-identical)", sharedVictim, k, gotShared.Data[k], v)
		}
	}

	// Flip status away from ready (the wipe path) — the heal goroutine must
	// observe it and terminate promptly.
	fx.dep.mu.Lock()
	fx.dep.Status = "wiped"
	fx.dep.mu.Unlock()
	select {
	case <-healDone:
	case <-time.After(5 * time.Second):
		t.Fatalf("steady-state heal goroutine did not stop after status left ready")
	}
}

// TestRunClusterMeshSteadyStateHeal_StopsImmediatelyWhenNotReady proves the
// heal goroutine exits at once if the deployment already left status=ready
// before the first pass (a wipe that lands in the convergence→steady-state
// handoff window) — it must never hurl an establish at a tearing-down
// cluster.
func TestRunClusterMeshSteadyStateHeal_StopsImmediatelyWhenNotReady(t *testing.T) {
	fx := newTestFixture(t, []bool{true, true})
	restore := installClusterMeshClientFactory(fx.clients)
	defer restore()
	restoreDyn := installClusterMeshDynamicClientFactory(fx.dynClients)
	defer restoreDyn()

	fx.dep.mu.Lock()
	fx.dep.Status = "wiping"
	fx.dep.mu.Unlock()
	fx.handler.clusterMeshSteadyStateInterval = 1 * time.Hour // would block forever if entered

	done := make(chan struct{})
	go func() {
		fx.handler.runClusterMeshSteadyStateHeal(fx.dep, nil)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatalf("steady-state heal did not return immediately when status != ready at entry")
	}
}

// getSharedDataSecret reads a Secret from the shared-data namespace of a fake
// clientset, returning (nil, false) when absent.
func getSharedDataSecret(t *testing.T, cs kubernetes.Interface, name string) (*corev1.Secret, bool) {
	t.Helper()
	s, err := cs.CoreV1().Secrets(sharedPGNamespace).Get(context.Background(), name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, false
	}
	if err != nil {
		t.Fatalf("get Secret %s/%s: %v", sharedPGNamespace, name, err)
	}
	return s, true
}

// ── flux-system HelmRelease fixtures ──

// buildTestHelmRelease returns a flux-system HelmRelease (the unstructured
// shape the follower-input retry reads) carrying the given status conditions.
func buildTestHelmRelease(name string, conds ...map[string]any) *unstructured.Unstructured {
	condList := make([]any, 0, len(conds))
	for _, c := range conds {
		condList = append(condList, c)
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": helmReleaseGVR.Group + "/" + helmReleaseGVR.Version,
		"kind":       "HelmRelease",
		"metadata": map[string]any{
			"name":      name,
			"namespace": fluxSystemNamespace,
		},
		"status": map[string]any{"conditions": condList},
	}}
}

// hrCondition builds one status condition; a zero lastTransition omits the
// lastTransitionTime key entirely (the unprovable-age shape).
func hrCondition(typ, status, reason string, lastTransition time.Time) map[string]any {
	c := map[string]any{"type": typ, "status": status, "reason": reason}
	if !lastTransition.IsZero() {
		c["lastTransitionTime"] = lastTransition.UTC().Format(time.RFC3339)
	}
	return c
}

// getFluxSystemHelmRelease re-reads a flux-system HR from the fake dynamic
// client so assertions observe post-patch state.
func getFluxSystemHelmRelease(t *testing.T, dyn dynamic.Interface, name string) *unstructured.Unstructured {
	t.Helper()
	hr, err := dyn.Resource(helmReleaseGVR).Namespace(fluxSystemNamespace).
		Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Get HelmRelease %s: %v", name, err)
	}
	return hr
}

// keycloakAdminSecretNamespace / keycloakAdminSecretName — the host namespace and
// Secret of the keycloak master-realm admin credential. bp-keycloak generates it
// once and pushes it to every region (SEC-224), so catalyst-api copies it nowhere;
// the tests seed it only to prove the cross-region sync leaves it alone.
const (
	keycloakAdminSecretName      = "keycloak-admin"
	keycloakAdminSecretNamespace = "keycloak"
)

// seedKeycloakNamedSecret creates a keycloak admin Secret with the given name +
// data key in the host `keycloak` namespace (keycloakAdminSecretNamespace) on the
// given clientset — mirrors what the #4325 de-vcluster host keycloak install +
// #4344/#2914 chart templates materialise directly on the host.
func seedKeycloakNamedSecret(t *testing.T, cs kubernetes.Interface, name, key, value string) {
	t.Helper()
	ctx := context.Background()
	if _, err := cs.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{Name: keycloakAdminSecretNamespace},
	}, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatalf("create %s namespace: %v", keycloakAdminSecretNamespace, err)
	}
	if _, err := cs.CoreV1().Secrets(keycloakAdminSecretNamespace).Create(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: keycloakAdminSecretNamespace,
		},
		Type: corev1.SecretTypeOpaque,
		Data: map[string][]byte{key: []byte(value)},
	}, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatalf("create keycloak Secret %s: %v", name, err)
	}
}

// seedKeycloakAdminSecret seeds the primary `keycloak-admin` admin-password Secret
// (the master-realm credential config-cli reads).
func seedKeycloakAdminSecret(t *testing.T, cs kubernetes.Interface, adminPassword string) {
	t.Helper()
	seedKeycloakNamedSecret(t, cs, keycloakAdminSecretName, "admin-password", adminPassword)
}

// The #4158/#4915 Keycloak admin copy is gone: bp-keycloak pushes one value to
// every region (SEC-224). TestAutoEstablishClusterMesh_FollowerInputsCopiedBeforeMeshAndPair
// proves the orchestrator leaves the follower's copy alone.

// TestPatchSecondaryCrossRegionHosts — #4436. On a 2-region shared-pg
// Sovereign the CNPG primary's region-local `shared-pg-rw` Service exists ONLY
// in region-A; the SECONDARY region has no such Service, so keycloak/gitea/
// harbor (which dial the write host as a scalar) NXDOMAIN there. The post-mesh
// gate must re-stamp the SECONDARY region's bootstrap-kit substitute map to the
// ClusterMesh-global `shared-pg-mesh-rw` WRITE alias — self-healing stale (pre-
// #4159) envs whose substitute map carries the region-local `-rw` host (or omits
// the keycloak key entirely → the slot 09 default `shared-pg-rw` wins). The
// PRIMARY region's map is left untouched (its `-rw` Service resolves locally),
// and an own-cluster (non-shared-pg) Sovereign is skipped entirely.
func TestPatchSecondaryCrossRegionHosts(t *testing.T) {
	h := &Handler{log: silentLogger()}
	dep := &Deployment{ID: "dep4436"}

	primaryPath := "/kc/primary.yaml"
	secondaryPath := "/kc/secondary.yaml"
	slots := []regionSlot{
		{key: "", kubeconfigPath: primaryPath, clientset: kfake.NewSimpleClientset()},
		{key: testReplicaRegionLabel, kubeconfigPath: secondaryPath, clientset: kfake.NewSimpleClientset()},
	}
	meshHost := clusterMeshSharedPGMeshRWHost

	t.Run("stale-secondary-flips-to-mesh-rw-primary-untouched", func(t *testing.T) {
		// PRIMARY carries the region-local -rw host (correct for it) + shared-pg ON.
		primarySub := defaultBootstrapKitSubstitute()
		primarySub[clusterMeshSharedPGSubstituteKey] = "true"
		primarySub[clusterMeshGiteaPGHostSubstituteKey] = "shared-pg-rw.shared-data.svc.cluster.local"
		primarySub[clusterMeshHarborPGHostSubstituteKey] = "shared-pg-rw.shared-data.svc.cluster.local"
		// keycloak key DELIBERATELY ABSENT on the primary too (slot default wins).
		primaryDyn := newFakeKustomizationDynClient(t, buildBootstrapKitKustomization(primarySub))

		// SECONDARY (stale, pre-#4159): gitea/harbor carry the region-local -rw
		// host, keycloak key is ABSENT — exactly the live dep 4635277cae4ffed9 shape.
		secSub := defaultBootstrapKitSubstitute()
		secSub[clusterMeshSharedPGSubstituteKey] = "true"
		secSub[clusterMeshRegionRoleSubstituteKey] = "secondary"
		secSub[clusterMeshGiteaPGHostSubstituteKey] = "shared-pg-rw.shared-data.svc.cluster.local"
		secSub[clusterMeshHarborPGHostSubstituteKey] = "shared-pg-rw.shared-data.svc.cluster.local"
		secondaryDyn := newFakeKustomizationDynClient(t, buildBootstrapKitKustomization(secSub))

		restore := installClusterMeshDynamicClientFactory(map[string]dynamic.Interface{
			primaryPath:   primaryDyn,
			secondaryPath: secondaryDyn,
		})
		defer restore()

		h.patchSecondaryCrossRegionHosts(context.Background(), dep, slots)

		// SECONDARY: every write-host key now resolves to the mesh alias.
		secKS := getBootstrapKitKustomization(t, secondaryDyn)
		gotSub, _, _ := unstructured.NestedStringMap(secKS.Object, "spec", "postBuild", "substitute")
		for _, k := range []string{
			clusterMeshKeycloakPGHostSubstituteKey,
			clusterMeshGiteaPGHostSubstituteKey,
			clusterMeshHarborPGHostSubstituteKey,
		} {
			if got := gotSub[k]; got != meshHost {
				t.Errorf("secondary substitute[%s] = %q, want %q (region-local -rw NXDOMAINs the replica region)", k, got, meshHost)
			}
		}
		// #5406 — the SECONDARY's harbor redis flips to the ClusterMesh alias in
		// the same patch, so its Harbor session store is the ACTIVE region's.
		if got := gotSub[clusterMeshHarborRedisTypeSubstituteKey]; got != clusterMeshHarborRedisExternalType {
			t.Errorf("secondary substitute[%s] = %q, want %q (a region-local harbor redis splits every Harbor login, #5406)",
				clusterMeshHarborRedisTypeSubstituteKey, got, clusterMeshHarborRedisExternalType)
		}
		if got := gotSub[clusterMeshHarborRedisAddrSubstituteKey]; got != clusterMeshHarborRedisMeshAddr {
			t.Errorf("secondary substitute[%s] = %q, want %q", clusterMeshHarborRedisAddrSubstituteKey, got, clusterMeshHarborRedisMeshAddr)
		}
		// Sibling keys must survive the MERGE patch (never replaced).
		if got := gotSub[clusterMeshPrimaryRegionSubstituteKey]; got != testPrimaryRegionLabel {
			t.Errorf("secondary substitute[%s] = %q, want %q (merge patch clobbered a sibling key)", clusterMeshPrimaryRegionSubstituteKey, got, testPrimaryRegionLabel)
		}
		// Flux reconcile must be requested so the flip lands immediately.
		if stamp := secKS.GetAnnotations()[fluxReconcileRequestedAtAnnotation]; stamp == "" {
			t.Errorf("secondary: %q annotation absent — Flux reconcile never requested", fluxReconcileRequestedAtAnnotation)
		}

		// PRIMARY: untouched — keeps the region-local -rw host (resolves locally)
		// and the keycloak key stays ABSENT (no needless indirection).
		priKS := getBootstrapKitKustomization(t, primaryDyn)
		priSub, _, _ := unstructured.NestedStringMap(priKS.Object, "spec", "postBuild", "substitute")
		if got := priSub[clusterMeshGiteaPGHostSubstituteKey]; got != "shared-pg-rw.shared-data.svc.cluster.local" {
			t.Errorf("primary substitute[%s] = %q, want the region-local -rw host (primary must NOT be flipped to mesh)", clusterMeshGiteaPGHostSubstituteKey, got)
		}
		if _, present := priSub[clusterMeshKeycloakPGHostSubstituteKey]; present {
			t.Errorf("primary substitute[%s] should stay ABSENT (slot default resolves locally); patch wrongly touched the primary", clusterMeshKeycloakPGHostSubstituteKey)
		}
		// #5406 — the ACTIVE region must KEEP its own redis (`redis.type: internal`
		// renders the StatefulSet the merged global Service selects). Flipping the
		// primary to `external` would leave the Sovereign with NO redis at all.
		if _, present := priSub[clusterMeshHarborRedisTypeSubstituteKey]; present {
			t.Errorf("primary substitute[%s] should stay ABSENT — the active region OWNS the redis every region shares (#5406)", clusterMeshHarborRedisTypeSubstituteKey)
		}
		if stamp := priKS.GetAnnotations()[fluxReconcileRequestedAtAnnotation]; stamp != "" {
			t.Errorf("primary: %q annotation set — primary must not be patched/reconciled", fluxReconcileRequestedAtAnnotation)
		}
	})

	t.Run("already-mesh-rw-is-noop", func(t *testing.T) {
		secSub := defaultBootstrapKitSubstitute()
		secSub[clusterMeshSharedPGSubstituteKey] = "true"
		secSub[clusterMeshRegionRoleSubstituteKey] = "secondary"
		secSub[clusterMeshKeycloakPGHostSubstituteKey] = meshHost
		secSub[clusterMeshGiteaPGHostSubstituteKey] = meshHost
		secSub[clusterMeshHarborPGHostSubstituteKey] = meshHost
		secSub[clusterMeshHarborRedisTypeSubstituteKey] = clusterMeshHarborRedisExternalType
		secSub[clusterMeshHarborRedisAddrSubstituteKey] = clusterMeshHarborRedisMeshAddr
		secondaryDyn := newFakeKustomizationDynClient(t, buildBootstrapKitKustomization(secSub))
		primaryDyn := newFakeKustomizationDynClient(t, buildBootstrapKitKustomization(defaultBootstrapKitSubstitute()))

		restore := installClusterMeshDynamicClientFactory(map[string]dynamic.Interface{
			primaryPath:   primaryDyn,
			secondaryPath: secondaryDyn,
		})
		defer restore()

		h.patchSecondaryCrossRegionHosts(context.Background(), dep, slots)

		// No-op: nothing to change → no reconcile stamp (the merge patch never fired).
		secKS := getBootstrapKitKustomization(t, secondaryDyn)
		if stamp := secKS.GetAnnotations()[fluxReconcileRequestedAtAnnotation]; stamp != "" {
			t.Errorf("secondary already carries -mesh-rw on every key — expected a no-op, but a reconcile stamp %q was written", stamp)
		}
	})

	t.Run("own-cluster-shared-pg-off-skips-pg-hosts-but-still-flips-harbor-redis", func(t *testing.T) {
		// shared-pg DISABLED → keycloak/gitea/harbor dial their OWN <app>-pg-rw
		// hosts (resolve locally) → the PG-host keys must NOT be touched. The
		// harbor-redis keys ARE still flipped: harbor owns its redis in the
		// own-cluster topology too, and the split-session defect (#5406) is
		// identical there.
		secSub := defaultBootstrapKitSubstitute()
		secSub[clusterMeshRegionRoleSubstituteKey] = "secondary"
		// SOVEREIGN_ENABLE_SHARED_PG intentionally absent (own-cluster).
		secondaryDyn := newFakeKustomizationDynClient(t, buildBootstrapKitKustomization(secSub))
		primaryDyn := newFakeKustomizationDynClient(t, buildBootstrapKitKustomization(defaultBootstrapKitSubstitute()))

		restore := installClusterMeshDynamicClientFactory(map[string]dynamic.Interface{
			primaryPath:   primaryDyn,
			secondaryPath: secondaryDyn,
		})
		defer restore()

		h.patchSecondaryCrossRegionHosts(context.Background(), dep, slots)

		secKS := getBootstrapKitKustomization(t, secondaryDyn)
		gotSub, _, _ := unstructured.NestedStringMap(secKS.Object, "spec", "postBuild", "substitute")
		if _, present := gotSub[clusterMeshKeycloakPGHostSubstituteKey]; present {
			t.Errorf("own-cluster Sovereign: keycloak host key was wrongly stamped (shared-pg is OFF — apps dial their own local host)")
		}
		if _, present := gotSub[clusterMeshGiteaPGHostSubstituteKey]; present {
			t.Errorf("own-cluster Sovereign: gitea host key was wrongly stamped (shared-pg is OFF)")
		}
		if got := gotSub[clusterMeshHarborRedisTypeSubstituteKey]; got != clusterMeshHarborRedisExternalType {
			t.Errorf("own-cluster Sovereign: substitute[%s] = %q, want %q — the harbor-redis flip is NOT gated on shared-pg (#5406)",
				clusterMeshHarborRedisTypeSubstituteKey, got, clusterMeshHarborRedisExternalType)
		}
		if got := gotSub[clusterMeshHarborRedisAddrSubstituteKey]; got != clusterMeshHarborRedisMeshAddr {
			t.Errorf("own-cluster Sovereign: substitute[%s] = %q, want %q", clusterMeshHarborRedisAddrSubstituteKey, got, clusterMeshHarborRedisMeshAddr)
		}
	})

	t.Run("single-region-is-noop", func(t *testing.T) {
		// len(slots) == 1 → no secondary → return immediately, no panic.
		h.patchSecondaryCrossRegionHosts(context.Background(), dep, []regionSlot{{key: "", kubeconfigPath: primaryPath}})
	})
}

// TestClusterMeshReconcileStatusGate_ConsoleDowngradedRecord pins the #5253
// heal arm: a failed record whose Phase1Outcome is "ready" — the signature a
// pre-#5253 build persisted when the #4706 console gate downgraded a fully
// converged primary (hw276) — must be a mesh candidate, so a catalyst-api
// restart re-establishes ClusterMesh instead of leaving the cross-region
// topology inert forever. Genuine failures (any non-OutcomeReady,
// non-OutcomeTimeout Phase1Outcome) and single-region records stay excluded,
// and the existing ready + failed-by-TIMEOUT (#3317) arms are unchanged.
func TestClusterMeshReconcileStatusGate_ConsoleDowngradedRecord(t *testing.T) {
	h := &Handler{log: silentLogger()}
	regions := func(n int) []provisioner.RegionSpec {
		out := make([]provisioner.RegionSpec, n)
		for i := range out {
			out[i] = provisioner.RegionSpec{Provider: "huawei"}
		}
		return out
	}
	mk := func(status, outcome string, regionCount int) *Deployment {
		return &Deployment{
			ID:      "gate-5253",
			Status:  status,
			Request: provisioner.Request{Regions: regions(regionCount)},
			Result:  &provisioner.Result{Phase1Outcome: outcome},
		}
	}

	cases := []struct {
		name    string
		status  string
		outcome string
		regions int
		want    bool
	}{
		{"ready multi-region (baseline)", "ready", helmwatch.OutcomeReady, 2, true},
		{"failed+timeout multi-region (#3317 arm intact)", "failed", helmwatch.OutcomeTimeout, 2, true},
		{"failed+OutcomeReady multi-region (#5253 hw276 pre-fix shape)", "failed", helmwatch.OutcomeReady, 2, true},
		{"failed+OutcomeReady single-region", "failed", helmwatch.OutcomeReady, 1, false},
		// #6040: a component census is not a reachability statement — see
		// clusterMeshReconcileStatusGate's doc comment and the hw293 evidence.
		{"failed+OutcomeFailed multi-region (#6040 hw293 component-census shape)", "failed", helmwatch.OutcomeFailed, 2, true},
		{"failed+OutcomeFailed single-region (#6040 vacuity)", "failed", helmwatch.OutcomeFailed, 1, false},
		{"failed+flux-not-reconciling (genuine hard failure)", "failed", helmwatch.OutcomeFluxNotReconciling, 2, false},
		{"failed+storage-downgrade (#3971 replaces the outcome)", "failed", provisioner.ReasonDefaultStorageClassEphemeral, 2, false},
	}
	for _, c := range cases {
		if got := h.clusterMeshReconcileStatusGate(mk(c.status, c.outcome, c.regions)); got != c.want {
			t.Errorf("%s: gate=%v, want %v", c.name, got, c.want)
		}
	}
}

// ── the mesh step only observes ─────────────────────────────────────

// kubeSystemWrites returns every create, update, patch and delete call a
// fake region recorded in kube-system since its last ClearActions.
func kubeSystemWrites(t *testing.T, cs kubernetes.Interface) []string {
	t.Helper()
	fake, ok := cs.(*kfake.Clientset)
	if !ok {
		t.Fatalf("region client is %T, want *fake.Clientset", cs)
	}
	var writes []string
	for _, a := range fake.Actions() {
		switch a.GetVerb() {
		case "create", "update", "patch", "delete", "delete-collection":
			if a.GetNamespace() == meshstatus.Namespace {
				writes = append(writes, a.GetVerb()+" "+a.GetResource().Resource)
			}
		}
	}
	return writes
}

// TestAutoEstablishClusterMesh_WritesNothingInKubeSystem — the mesh step
// makes zero create, update, patch and delete calls in kube-system of any
// region, returns the statuses it read, and the steps after it (the
// cnpg-pair enable) run on the observed full mesh.
func TestAutoEstablishClusterMesh_WritesNothingInKubeSystem(t *testing.T) {
	fx := newTestFixture(t, []bool{true, true})
	for _, cs := range fx.clients {
		cs.(*kfake.Clientset).ClearActions()
	}
	restore := installClusterMeshClientFactory(fx.clients)
	defer restore()
	restoreDyn := installClusterMeshDynamicClientFactory(fx.dynClients)
	defer restoreDyn()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	statuses, cnpgPairConverged, err := fx.handler.autoEstablishClusterMesh(ctx, fx.dep)
	if err != nil {
		t.Fatalf("autoEstablishClusterMesh returned error: %v", err)
	}
	for kcPath, cs := range fx.clients {
		if w := kubeSystemWrites(t, cs); len(w) != 0 {
			t.Errorf("region %q: the mesh step wrote in kube-system: %v", kcPath, w)
		}
	}

	secondaryKey := regionKeyFromSpec(fx.dep.Request.Regions[1], 1)
	want := []ClusterMeshStatus{
		{RegionKey: "", ClusterName: "mesh-a", ClusterID: 1, Peers: []PeerStatus{{Name: "mesh-b", Connected: true}}},
		{RegionKey: secondaryKey, ClusterName: "mesh-b", ClusterID: 2, Peers: []PeerStatus{{Name: "mesh-a", Connected: true}}},
	}
	if len(statuses) != len(want) {
		t.Fatalf("statuses len = %d, want %d: %+v", len(statuses), len(want), statuses)
	}
	for i := range want {
		if statuses[i].ReadyAt.IsZero() {
			t.Errorf("region %q: ReadyAt not stamped although every peer is connected", statuses[i].RegionKey)
		}
		statuses[i].ReadyAt = time.Time{}
		if !reflect.DeepEqual(statuses[i], want[i]) {
			t.Errorf("status %d:\n got  %+v\n want %+v", i, statuses[i], want[i])
		}
	}

	if !cnpgPairConverged {
		t.Errorf("cnpgPairConverged = false, want true: the cnpg-pair enable must run on the observed full mesh")
	}
	assertGateFlipped(t, fx.dynClients[fx.primaryKubeconfigPath], "primary")
	assertGateFlipped(t, fx.dynClients[fx.secondaryKubeconfigPath], secondaryKey)
}

// TestAutoEstablishClusterMesh_UnconfiguredPeerStaysDisconnected — a peer
// that the mesh does not declare stays disconnected: the step writes no
// Secret entry for it and the cnpg-pair gate stays off.
func TestAutoEstablishClusterMesh_UnconfiguredPeerStaysDisconnected(t *testing.T) {
	fx := newTestFixture(t, []bool{true, false})
	for _, cs := range fx.clients {
		cs.(*kfake.Clientset).ClearActions()
	}
	restore := installClusterMeshClientFactory(fx.clients)
	defer restore()
	restoreDyn := installClusterMeshDynamicClientFactory(fx.dynClients)
	defer restoreDyn()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	statuses, cnpgPairConverged, err := fx.handler.autoEstablishClusterMesh(ctx, fx.dep)
	if err != nil {
		t.Fatalf("autoEstablishClusterMesh returned error: %v", err)
	}
	for kcPath, cs := range fx.clients {
		if w := kubeSystemWrites(t, cs); len(w) != 0 {
			t.Errorf("region %q: the mesh step wrote in kube-system: %v", kcPath, w)
		}
	}
	if n := countFullyMeshedRegions(statuses); n != 1 {
		t.Errorf("fully meshed regions = %d, want 1 (only the primary declares its peer): %+v", n, statuses)
	}
	if cnpgPairConverged {
		t.Errorf("cnpgPairConverged = true on a partial mesh")
	}
	assertGateNotFlipped(t, fx.dynClients[fx.primaryKubeconfigPath], "primary")
	assertGateNotFlipped(t, fx.dynClients[fx.secondaryKubeconfigPath], "secondary")
}
