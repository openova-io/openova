package handler

import (
	"context"
	"errors"
	"maps"
	"os"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/kubernetes"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/crossregion"
)

// sovereignVariablesName is the ConfigMap the control-plane boot template
// writes every substitute into, and names in spec.postBuild.substituteFrom
// of the inline Kustomizations.
const sovereignVariablesName = "sovereign-variables"

// buildBootstrapKitKustomizationFromSource returns the bootstrap-kit
// Kustomization as a fresh installation has it: NO inline
// spec.postBuild.substitute, only substituteFrom references to the ConfigMaps
// flux-system/sovereign-variables and, after it, flux-system/sovereign-wiring.
func buildBootstrapKitKustomizationFromSource() *unstructured.Unstructured {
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
				"substituteFrom": []any{
					map[string]any{"kind": "ConfigMap", "name": sovereignVariablesName},
					map[string]any{"kind": "ConfigMap", "name": crossregion.WiringConfigMap, "optional": true},
				},
			},
		},
	}}
}

func seedSovereignVariables(t *testing.T, cs kubernetes.Interface, data map[string]string) {
	t.Helper()
	ctx := context.Background()
	_, _ = cs.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{Name: fluxSystemNamespace},
	}, metav1.CreateOptions{})
	if _, err := cs.CoreV1().ConfigMaps(fluxSystemNamespace).Create(ctx, &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: sovereignVariablesName, Namespace: fluxSystemNamespace},
		Data:       data,
	}, metav1.CreateOptions{}); err != nil {
		t.Fatalf("create %s: %v", sovereignVariablesName, err)
	}
}

// useVariablesConfigMapInFixture turns the fixture into the shape of a fresh
// installation: both regions' bootstrap-kit Kustomizations carry only
// substituteFrom, and each region's ConfigMap holds the values.
func useVariablesConfigMapInFixture(t *testing.T, fx *testFixture, extra map[string]string) {
	t.Helper()
	for kcPath := range fx.dynClients {
		fx.dynClients[kcPath] = newFakeKustomizationDynClient(t, buildBootstrapKitKustomizationFromSource())
		role := "primary"
		if kcPath != fx.primaryKubeconfigPath {
			role = "secondary"
		}
		data := map[string]string{
			"SOVEREIGN_FQDN":                      "tcm.example.io",
			clusterMeshPrimaryRegionSubstituteKey: testPrimaryRegionLabel,
			clusterMeshReplicaRegionSubstituteKey: testReplicaRegionLabel,
			clusterMeshRegionRoleSubstituteKey:    role,
		}
		for k, v := range extra {
			data[k] = v
		}
		seedSovereignVariables(t, fx.clients[kcPath], data)
	}
}

// wiredValues returns the values of ConfigMap sovereign-wiring in one region, and
// fails when the Kustomization bootstrap-kit got an inline map beside it.
func wiredValues(t *testing.T, fx *testFixture, kcPath string) map[string]string {
	t.Helper()
	ks := getBootstrapKitKustomization(t, fx.dynClients[kcPath])
	if inline, found, _ := unstructured.NestedMap(ks.Object, "spec", "postBuild", "substitute"); found {
		t.Errorf("%q: the Kustomization got the inline map %v; the wiring belongs into ConfigMap %s", kcPath, inline, crossregion.WiringConfigMap)
	}
	cm, err := fx.clients[kcPath].CoreV1().ConfigMaps(fluxSystemNamespace).Get(context.Background(), crossregion.WiringConfigMap, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		t.Fatalf("read ConfigMap %s: %v", crossregion.WiringConfigMap, err)
	}
	return cm.Data
}

// TestAutoEstablishClusterMesh_FlipsCNPGPairGateFromVariablesConfigMap is
// the #7902 defect-2 case: on a fresh installation the region keys live in
// the ConfigMap named by substituteFrom, not in an inline map. The switch
// must land in both regions. Before the repair the orchestrator refused it
// ("carries no postBuild.substitute map") on every attempt.
func TestAutoEstablishClusterMesh_FlipsCNPGPairGateFromVariablesConfigMap(t *testing.T) {
	fx := newTestFixture(t, []bool{true, true})
	useVariablesConfigMapInFixture(t, fx, nil)
	restore := installClusterMeshClientFactory(fx.clients)
	defer restore()
	restoreDyn := installClusterMeshDynamicClientFactory(fx.dynClients)
	defer restoreDyn()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	statuses, converged, err := fx.handler.autoEstablishClusterMesh(ctx, fx.dep)
	if err != nil {
		t.Fatalf("autoEstablishClusterMesh returned error: %v", err)
	}
	requireFullyMeshed(t, statuses)
	if !converged {
		t.Errorf("database-pair switch did not land: the orchestrator would retry for ever\nevents:\n%s", dumpClusterMeshEvents(fx.dep))
	}

	// The switch and the peer names stand together in ConfigMap
	// sovereign-wiring of both regions, and Flux was asked to read them.
	for _, kcPath := range []string{fx.primaryKubeconfigPath, fx.secondaryKubeconfigPath} {
		data := wiredValues(t, fx, kcPath)
		if data[clusterMeshCNPGPairSubstituteKey] != "true" || data[clusterMeshPeerClusterMeshNamesSubstituteKey] == "" {
			t.Errorf("region %q: ConfigMap %s = %v, want the database-pair switch with its peer names", kcPath, crossregion.WiringConfigMap, data)
		}
		ks := getBootstrapKitKustomization(t, fx.dynClients[kcPath])
		if ks.GetAnnotations()[fluxReconcileRequestedAtAnnotation] == "" {
			t.Errorf("region %q: no reconcile was requested", kcPath)
		}
		from, _, _ := unstructured.NestedSlice(ks.Object, "spec", "postBuild", "substituteFrom")
		if len(from) != 2 {
			t.Errorf("region %q: spec.postBuild.substituteFrom = %v, want both references kept", kcPath, from)
		}
	}
}

// TestPatchSecondaryCrossRegionHosts_ParentLeavesTheWiringToGit: once the seed
// committed the wiring, Flux owns the ConfigMap (its label). The parent has no
// Git writer, so it writes nothing to the cluster any more.
func TestPatchSecondaryCrossRegionHosts_ParentLeavesTheWiringToGit(t *testing.T) {
	fx := newTestFixture(t, []bool{true, true})
	useVariablesConfigMapInFixture(t, fx, map[string]string{clusterMeshSharedPGSubstituteKey: "true"})
	restoreDyn := installClusterMeshDynamicClientFactory(fx.dynClients)
	defer restoreDyn()
	follower := fx.clients[fx.secondaryKubeconfigPath]
	if _, err := follower.CoreV1().ConfigMaps(fluxSystemNamespace).Create(context.Background(), &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: crossregion.WiringConfigMap, Namespace: fluxSystemNamespace,
			Labels: map[string]string{"kustomize.toolkit.fluxcd.io/name": "sovereign-root"}},
		Data: map[string]string{clusterMeshHarborRedisTypeSubstituteKey: "older"},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	fx.handler.patchSecondaryCrossRegionHosts(context.Background(), fx.dep, []regionSlot{
		{key: "", kubeconfigPath: fx.primaryKubeconfigPath, clientset: fx.clients[fx.primaryKubeconfigPath]},
		{key: "hel1-1", kubeconfigPath: fx.secondaryKubeconfigPath, clientset: follower},
	})
	if data := wiredValues(t, fx, fx.secondaryKubeconfigPath); len(data) != 1 || data[clusterMeshHarborRedisTypeSubstituteKey] != "older" {
		t.Errorf("ConfigMap %s = %v: the parent wrote over what Git holds", crossregion.WiringConfigMap, data)
	}
}

// TestAutoEstablishClusterMesh_SharedPGReadFromVariablesConfigMap is the
// second key of the same reader: SOVEREIGN_ENABLE_SHARED_PG decides whether
// the shared engines' replication Secrets are copied to the follower. Read
// from the inline map alone it was never true, so the follower's replicas
// stayed on "missing specified client CA secret".
func TestAutoEstablishClusterMesh_SharedPGReadFromVariablesConfigMap(t *testing.T) {
	fx := newTestFixture(t, []bool{true, true})
	useVariablesConfigMapInFixture(t, fx, map[string]string{clusterMeshSharedPGSubstituteKey: "true"})
	primaryCS := fx.clients[fx.primaryKubeconfigPath]
	replicaCS := fx.clients[fx.secondaryKubeconfigPath]
	seedSharedPGSourceSecrets(t, primaryCS)
	seedSharedPGReplicaNamespace(t, replicaCS)
	restore := installClusterMeshClientFactory(fx.clients)
	defer restore()
	restoreDyn := installClusterMeshDynamicClientFactory(fx.dynClients)
	defer restoreDyn()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := fx.handler.AutoEstablishClusterMesh(ctx, fx.dep); err != nil {
		t.Fatalf("AutoEstablishClusterMesh returned error: %v", err)
	}
	for _, instance := range sharedPGInstanceNames {
		for _, suffix := range []string{"-replication", "-ca"} {
			if _, ok := getSharedDataSecret(t, replicaCS, instance+suffix); !ok {
				t.Errorf("follower has no %s%s: the shared-database key was not read from the ConfigMap", instance, suffix)
			}
		}
	}
}

// ADR-0048: on a Sovereign installed with a registry per region the follower's
// registry keeps its own database and session store: the function repoints only
// Keycloak and Gitea. Without the value it repoints all of them.
func TestPatchSecondaryCrossRegionHosts_RegistryPerRegion(t *testing.T) {
	const own = "harbor-pg-rw.harbor.svc.cluster.local"
	for _, perRegion := range []bool{true, false} {
		fx := newTestFixture(t, []bool{true, true})
		vars := map[string]string{
			clusterMeshSharedPGSubstituteKey:       "true",
			clusterMeshKeycloakPGHostSubstituteKey: "stale",
			clusterMeshGiteaPGHostSubstituteKey:    "stale",
			clusterMeshHarborPGHostSubstituteKey:   own,
		}
		if perRegion {
			vars[crossregion.RegistryPerRegionKey] = "true"
		}
		useVariablesConfigMapInFixture(t, fx, vars)
		restoreDyn := installClusterMeshDynamicClientFactory(fx.dynClients)
		slots := []regionSlot{
			{key: "", kubeconfigPath: fx.primaryKubeconfigPath, clientset: fx.clients[fx.primaryKubeconfigPath]},
			{key: "hel1-1", kubeconfigPath: fx.secondaryKubeconfigPath, clientset: fx.clients[fx.secondaryKubeconfigPath]},
		}
		fx.handler.patchSecondaryCrossRegionHosts(context.Background(), fx.dep, slots)
		restoreDyn()

		wired := wiredValues(t, fx, fx.secondaryKubeconfigPath)
		for _, k := range []string{clusterMeshKeycloakPGHostSubstituteKey, clusterMeshGiteaPGHostSubstituteKey} {
			if wired[k] != clusterMeshSharedPGMeshRWHost {
				t.Errorf("perRegion=%t: %s = %q, want the shared database's mesh host", perRegion, k, wired[k])
			}
		}
		want := map[string]string{
			clusterMeshHarborPGHostSubstituteKey:    clusterMeshSharedPGMeshRWHost,
			clusterMeshHarborRedisTypeSubstituteKey: clusterMeshHarborRedisExternalType,
			clusterMeshHarborRedisAddrSubstituteKey: clusterMeshHarborRedisMeshAddr,
		}
		for k, w := range want {
			got, held := wired[k]
			if perRegion && held {
				t.Errorf("a registry per region: %s = %q written on the follower", k, got)
			}
			if !perRegion && got != w {
				t.Errorf("without the value: %s = %q, want %q", k, got, w)
			}
		}
	}
}

// TestPatchSecondaryCrossRegionHosts_ReadsVariablesConfigMap: the follower's
// write-host values come from the ConfigMap on a fresh installation. The
// function must (a) run at all, and (b) write only the keys whose effective
// value is wrong: here the two Harbor store keys, not the three database
// hosts the boot template already set.
func TestPatchSecondaryCrossRegionHosts_ReadsVariablesConfigMap(t *testing.T) {
	fx := newTestFixture(t, []bool{true, true})
	useVariablesConfigMapInFixture(t, fx, map[string]string{
		clusterMeshSharedPGSubstituteKey:       "true",
		clusterMeshKeycloakPGHostSubstituteKey: clusterMeshSharedPGMeshRWHost,
		clusterMeshGiteaPGHostSubstituteKey:    clusterMeshSharedPGMeshRWHost,
		clusterMeshHarborPGHostSubstituteKey:   clusterMeshSharedPGMeshRWHost,
	})
	restoreDyn := installClusterMeshDynamicClientFactory(fx.dynClients)
	defer restoreDyn()

	slots := []regionSlot{
		{key: "", kubeconfigPath: fx.primaryKubeconfigPath, clientset: fx.clients[fx.primaryKubeconfigPath]},
		{key: "hel1-1", kubeconfigPath: fx.secondaryKubeconfigPath, clientset: fx.clients[fx.secondaryKubeconfigPath]},
	}
	fx.handler.patchSecondaryCrossRegionHosts(context.Background(), fx.dep, slots)

	wired := wiredValues(t, fx, fx.secondaryKubeconfigPath)
	if got := wired[clusterMeshHarborRedisTypeSubstituteKey]; got != clusterMeshHarborRedisExternalType {
		t.Errorf("follower wiring %s = %q, want %q (the function skipped a Kustomization without an inline map)",
			clusterMeshHarborRedisTypeSubstituteKey, got, clusterMeshHarborRedisExternalType)
	}
	if got := wired[clusterMeshHarborRedisAddrSubstituteKey]; got != clusterMeshHarborRedisMeshAddr {
		t.Errorf("follower wiring %s = %q, want %q", clusterMeshHarborRedisAddrSubstituteKey, got, clusterMeshHarborRedisMeshAddr)
	}
	for _, k := range []string{clusterMeshKeycloakPGHostSubstituteKey, clusterMeshGiteaPGHostSubstituteKey, clusterMeshHarborPGHostSubstituteKey} {
		if v, ok := wired[k]; ok {
			t.Errorf("follower wiring %s = %q written although the ConfigMap already holds the mesh host", k, v)
		}
	}
	// The primary is never patched.
	if data := wiredValues(t, fx, fx.primaryKubeconfigPath); data != nil {
		t.Errorf("the primary got the wiring %v; the function must leave the primary alone", data)
	}
}

// recordingGit is a crossregion.GitWiring that remembers what it was given.
type recordingGit struct{ got []map[string]string }

func (g *recordingGit) SetWiring(_ context.Context, _ kubernetes.Interface, values map[string]string) (bool, error) {
	g.got = append(g.got, values)
	return false, nil
}

// TestPatchSecondaryCrossRegionHosts_GivesGitTheValuesInForce: Git holds the
// follower's wiring and every value is in force in the cluster already. Git
// still gets every value, so one that is missing there is committed (SOV-628).
func TestPatchSecondaryCrossRegionHosts_GivesGitTheValuesInForce(t *testing.T) {
	want := map[string]string{
		clusterMeshKeycloakPGHostSubstituteKey:  clusterMeshSharedPGMeshRWHost,
		clusterMeshGiteaPGHostSubstituteKey:     clusterMeshSharedPGMeshRWHost,
		clusterMeshHarborPGHostSubstituteKey:    clusterMeshSharedPGMeshRWHost,
		clusterMeshHarborRedisTypeSubstituteKey: clusterMeshHarborRedisExternalType,
		clusterMeshHarborRedisAddrSubstituteKey: clusterMeshHarborRedisMeshAddr,
	}
	fx := newTestFixture(t, []bool{true, true})
	useVariablesConfigMapInFixture(t, fx, map[string]string{clusterMeshSharedPGSubstituteKey: "true"})
	follower := fx.clients[fx.secondaryKubeconfigPath]
	if _, err := follower.CoreV1().ConfigMaps(fluxSystemNamespace).Create(context.Background(), &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: crossregion.WiringConfigMap, Namespace: fluxSystemNamespace,
			Labels: map[string]string{"kustomize.toolkit.fluxcd.io/name": "sovereign-region"}},
		Data: want,
	}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	restoreDyn := installClusterMeshDynamicClientFactory(fx.dynClients)
	defer restoreDyn()
	git := &recordingGit{}
	fx.handler.WiringGit = git
	t.Setenv("SOVEREIGN_FQDN", fx.dep.Request.SovereignFQDN)

	fx.handler.patchSecondaryCrossRegionHosts(context.Background(), fx.dep, []regionSlot{
		{key: "", kubeconfigPath: fx.primaryKubeconfigPath, clientset: fx.clients[fx.primaryKubeconfigPath]},
		{key: "hel1-1", kubeconfigPath: fx.secondaryKubeconfigPath, clientset: follower},
	})

	if len(git.got) != 1 || !maps.Equal(git.got[0], want) {
		t.Errorf("Git got %v, want one call with %v", git.got, want)
	}
}

// deadGit is a crossregion.GitWiring whose server refuses every call.
type deadGit struct{ calls int }

func (g *deadGit) SetWiring(context.Context, kubernetes.Interface, map[string]string) (bool, error) {
	g.calls++
	return false, errors.New("the Git server does not answer")
}

// TestAutoEstablishClusterMesh_HealsReplicaSecretsWhileGitIsDown: the pair is
// converged and Flux owns the wiring. Git is down and the follower lost its
// replication Secrets: the next pass copies them again (SOV-628).
func TestAutoEstablishClusterMesh_HealsReplicaSecretsWhileGitIsDown(t *testing.T) {
	fx := newTestFixture(t, []bool{true, true})
	useVariablesConfigMapInFixture(t, fx, nil)
	defer installClusterMeshClientFactory(fx.clients)()
	defer installClusterMeshDynamicClientFactory(fx.dynClients)()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if _, ok, err := fx.handler.autoEstablishClusterMesh(ctx, fx.dep); err != nil || !ok {
		t.Fatalf("first pass: converged=%v err=%v", ok, err)
	}
	for _, cs := range fx.clients {
		cms := cs.CoreV1().ConfigMaps(fluxSystemNamespace)
		cm, err := cms.Get(ctx, crossregion.WiringConfigMap, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		cm.Labels = map[string]string{"kustomize.toolkit.fluxcd.io/name": "sovereign-region"}
		if _, err := cms.Update(ctx, cm, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	replica := fx.clients[fx.secondaryKubeconfigPath].CoreV1().Secrets("cnpg")
	copied, err := replica.List(ctx, metav1.ListOptions{})
	if err != nil || len(copied.Items) == 0 {
		t.Fatalf("no copied Secret: %v", err)
	}
	for _, s := range copied.Items {
		if err := replica.Delete(ctx, s.Name, metav1.DeleteOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	git := &deadGit{}
	fx.handler.WiringGit = git
	t.Setenv("SOVEREIGN_FQDN", fx.dep.Request.SovereignFQDN)

	_, converged, err := fx.handler.autoEstablishClusterMesh(ctx, fx.dep)
	if err != nil || !converged {
		t.Errorf("converged=%v err=%v, want a converged pair", converged, err)
	}
	healed, err := replica.List(ctx, metav1.ListOptions{})
	if err != nil || len(healed.Items) != len(copied.Items) {
		t.Errorf("%d of %d Secrets healed, err=%v", len(healed.Items), len(copied.Items), err)
	}
	if git.calls == 0 {
		t.Error("Git was never tried, so this proves nothing about its outage")
	}
}

// TestBootTemplateAndOrchestratorAgreeOnSubstituteLocation is the contract
// between the two sides of #7902 defect 2. The reader was left on the old
// location when the boot template moved the values; this fails when the
// template stops naming the ConfigMap the reader follows, or stops setting a
// key the orchestrator decides from.
func TestBootTemplateAndOrchestratorAgreeOnSubstituteLocation(t *testing.T) {
	raw, err := os.ReadFile("../../../../../../infra/providers/_shared/cloudinit-control-plane.tftpl")
	if err != nil {
		t.Skipf("boot template not in this build context (%v)", err)
	}
	tpl := string(raw)
	if !strings.Contains(tpl, "substituteFrom:") || !strings.Contains(tpl, "name: "+sovereignVariablesName) {
		t.Fatalf("the boot template no longer references ConfigMap %s through substituteFrom: move crossregion.KitSubstitutes with it", sovereignVariablesName)
	}
	for _, key := range []string{
		clusterMeshPrimaryRegionSubstituteKey,
		clusterMeshReplicaRegionSubstituteKey,
		clusterMeshRegionRoleSubstituteKey,
		clusterMeshSharedPGSubstituteKey,
	} {
		if !strings.Contains(tpl, key+":") && !strings.Contains(tpl, key+"=") {
			t.Errorf("the boot template no longer sets %s, which the ClusterMesh orchestrator decides from", key)
		}
	}
}
