// secondary_kubeconfig_coverage_6015_test.go — #6015.
//
// Three defects, one shape: a Sovereign whose catalyst-api holds FEWER region
// kubeconfigs than the deployment declares answers exactly like a correct
// single-region one, and every guard downstream is scoped by the same step that
// lost the region.
//
// Measured live on hw293 (dep a0077ba47e3720e5, 2026-08-10):
//
//   - Phase-1 terminated `finalStatus=failed` on ONE HelmRelease out of 65 —
//     `self-sovereign-cutover`, the chart that installs DORMANT at slot 06a.
//     That gate skipped fireHandover AND runAutoEstablishClusterMesh, and both
//     producers of the chroot's kubeconfigs dir hang off those two.
//   - 🛑 The dir is NOT empty. It holds exactly ONE file,
//     `a0077ba47e3720e5.yaml` — the REGION-A config. Only the
//     `-me-east-215-b-1.yaml` secondary is missing, and region B's apiserver
//     answered 6 nodes to a direct query throughout: a missing CREDENTIAL, not
//     a reachability problem. Every assertion here is therefore about COVERAGE
//     (the kubeconfig/cluster set vs the DECLARED region set), never about
//     presence — a `dir is non-empty` / `pool == 0` check reads the region-A
//     file, passes, and leaves the defect live.
//   - `…/applications/bp-alloy/placement` returned ONE region-A Primary under
//     `derivedFromRuntime: true` while alloy ran 6 pods in A and 6 in B;
//     `cilium` (14/14) returned `targets: []` under the same flag.
//   - `onDiskSecondaryKubeconfigKeys` excludes the primary by design, so that
//     one-file dir yields a SHORT region set.
//
// Every assertion below is written to be RED against the pre-#6015 code:
//   - Coverage_*: pre-fix HandleApplicationPlacement hardcoded `true`.
//
// The Delivery_* tests went with the standing delivery loop they drove: the
// parent sends a Sovereign nothing on a period any more (SOV-340); the one-shot
// hand-over export is tested in peer_kubeconfig_sov141_test.go.
//
// Each negative case is paired with a CONTROL that shares its fixture shape and
// must stay GREEN, so a red negative proves the defect and not the harness.
package handler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

// ---------------------------------------------------------------------------
// Guard A — derivedFromRuntime must not be assertable from a narrow cache.
// ---------------------------------------------------------------------------

// THE NEGATIVE CASE, built first. A deployment that DECLARES two regions whose
// cache holds only region A must NOT claim its answer was runtime-derived: the
// one target it can see is indistinguishable from an honest singleton, and the
// FE has no other signal to fall back on.
//
// This is the exact hw293 `bp-alloy` shape — 6 pods in each region, one region
// visible.
func TestPlacementCoverage_TwoDeclaredOneCached_NotDerived_6015(t *testing.T) {
	depID := "a0077ba47e3720e5"
	regionA, regionB := "me-east-215-a", "me-east-215-b"

	h := newSingleClusterPlacementHandler(t, depID, regionA, regionB,
		[]*unstructured.Unstructured{
			placementFixturePod("alloy", "alloy-aaa", "alloy", regionA, ""),
		})

	resp := callPlacement(t, h, depID, "bp-alloy")

	if resp.DerivedFromRuntime {
		t.Fatalf("#6015: derivedFromRuntime must be FALSE when the cache covers %d of %d declared regions — "+
			"the lone region-A target reads identically to an honest singleton (targets=%+v)",
			resp.RegionsObserved, resp.RegionsDeclared, resp.Targets)
	}
	if resp.RegionsDeclared != 2 {
		t.Fatalf("#6015: regionsDeclared = %d, want 2 (the deployment record declares two regions)", resp.RegionsDeclared)
	}
	if resp.RegionsObserved != 1 {
		t.Fatalf("#6015: regionsObserved = %d, want 1 (only the region-A cluster is registered)", resp.RegionsObserved)
	}
}

// THE CONTROL for the test above — the SAME component, the SAME two-region
// deployment, but with BOTH region clusters in the cache. It must stay GREEN.
//
// Without this control the negative case is worthless: a coverage check that
// returns false for every fixture passes the negative test while breaking the
// product. This pins that the gate fires on the SHORTFALL, not on the fixture.
func TestPlacementCoverage_TwoDeclaredTwoCached_Derived_6015(t *testing.T) {
	depID := "a0077ba47e3720e5"
	regionA, regionB := "me-east-215-a", "me-east-215-b"

	h := newPlacementHandler(t, depID, regionA, regionB,
		[]*unstructured.Unstructured{placementFixturePod("alloy", "alloy-aaa", "alloy", regionA, "")},
		[]*unstructured.Unstructured{placementFixturePod("alloy", "alloy-bbb", "alloy", regionB, "")},
	)

	resp := callPlacement(t, h, depID, "bp-alloy")

	if !resp.DerivedFromRuntime {
		t.Fatalf("control: derivedFromRuntime must stay TRUE on full coverage (declared=%d observed=%d unobserved=%v)",
			resp.RegionsDeclared, resp.RegionsObserved, resp.UnobservedClusters)
	}
	if len(resp.Targets) != 2 {
		t.Fatalf("control: got %d targets want 2 — alloy runs in BOTH regions (%+v)", len(resp.Targets), resp.Targets)
	}
	if resp.RegionsObserved != 2 || resp.RegionsDeclared != 2 {
		t.Fatalf("control: declared/observed = %d/%d, want 2/2", resp.RegionsDeclared, resp.RegionsObserved)
	}
}

// The #5568 sibling the `k8sCache == nil` check structurally cannot see: the
// cache is PRESENT but the deployment's cluster is NOT REGISTERED in it. The
// List error is swallowed by `continue`, so pre-#6015 the handler answered
// `derivedFromRuntime: true` while its own cache said the cluster is unknown —
// exactly what QuarantineDeployment leaves behind on the mother (hw293:
// "deployment quarantined (terminal failure) … clustersRemoved: 2").
func TestPlacementCoverage_UnregisteredCluster_NotDerived_6015(t *testing.T) {
	depID := "a0077ba47e3720e5"

	// A live cache that holds SOMEBODY ELSE's clusters, so h.k8sCache != nil
	// and the #5568 early return does not fire, but nothing of this deployment.
	h := newPlacementHandler(t, "some-other-dep", "eu-central-1", "eu-west-1",
		[]*unstructured.Unstructured{placementFixturePod("apps", "x-aaa", "x", "eu-central-1", "")},
		[]*unstructured.Unstructured{},
	)
	h.deployments.Store(depID, &Deployment{
		ID: depID,
		Request: provisioner.Request{
			SovereignFQDN: "hw293.omantel.biz",
			Regions: []provisioner.RegionSpec{
				{CloudRegion: "me-east-215-a"},
				{CloudRegion: "me-east-215-b"},
			},
		},
	})

	resp := callPlacement(t, h, depID, "bp-alloy")

	if resp.DerivedFromRuntime {
		t.Fatalf("#6015/#5568: derivedFromRuntime must be FALSE when NONE of the deployment's clusters could be listed "+
			"(observed=%d unobserved=%v) — the empty answer is a cache miss, not a runtime observation",
			resp.RegionsObserved, resp.UnobservedClusters)
	}
	if resp.RegionsObserved != 0 {
		t.Fatalf("#6015: regionsObserved = %d, want 0 — no cluster of this deployment is registered", resp.RegionsObserved)
	}
}

// A genuinely SINGLE-region Sovereign must keep claiming a runtime derivation:
// declared 1, observed 1 is full coverage. Without this the fix would trade a
// false `true` for a false `false` on every single-region prov.
func TestPlacementCoverage_SingleRegionDeployment_StillDerived_6015(t *testing.T) {
	depID := "dep-single-region"
	regionA := "me-east-215-a"

	h := newSingleClusterPlacementHandler(t, depID, regionA, "",
		[]*unstructured.Unstructured{placementFixturePod("apps", "solo-xyz", "solo", regionA, "")})

	resp := callPlacement(t, h, depID, "solo")

	if !resp.DerivedFromRuntime {
		t.Fatalf("single-region: derivedFromRuntime must stay TRUE (declared=%d observed=%d) — 1 of 1 is FULL coverage",
			resp.RegionsDeclared, resp.RegionsObserved)
	}
	if len(resp.Targets) != 1 {
		t.Fatalf("single-region: got %d targets want 1 (%+v)", len(resp.Targets), resp.Targets)
	}
}

// THE DENOMINATOR. hw293's Sovereign never received the mother's record —
// handover never fired — so on the chroot the record is whatever
// chrootEnsureDeployment could synthesize, and that can carry ONE region while
// the Sovereign was provisioned with two. Taking the record as "declared" hands
// the coverage gate a denominator produced by the same blindness it exists to
// detect: declared 1, observed 1, gate satisfied, false singleton preserved.
//
// The declared count must therefore be the MAX of the record and the chart-
// baked CATALYST_CONFIGURED_REGIONS — an INDEPENDENT declaration the IaC writes
// into the `sovereign-fqdn` ConfigMap at provision time, verified live on hw293
// as `hw-me-east-215-a-rtz-prod,hw-me-east-215-b-rtz-prod` while the cache held
// ONE cluster and the record knew nothing.
//
// Falsifiable two ways: it is RED if the denominator comes from the record
// alone, AND red if the coverage comparison is dropped.
func TestPlacementCoverage_DeclaredCountIgnoresAnUndercountingRecord_6015(t *testing.T) {
	depID := "a0077ba47e3720e5"
	regionA := "me-east-215-a"

	t.Setenv("SOVEREIGN_FQDN", "hw293.omantel.biz")
	t.Setenv("CATALYST_CONFIGURED_REGIONS", "hw-me-east-215-a-rtz-prod,hw-me-east-215-b-rtz-prod")

	// regionB == "" → the stored record declares exactly ONE region, the
	// undercount a chroot-synthesized record produces.
	h := newSingleClusterPlacementHandler(t, depID, regionA, "",
		[]*unstructured.Unstructured{placementFixturePod("alloy", "alloy-aaa", "alloy", regionA, "")})

	// Premise check: the record really does undercount. Without this the test
	// could pass for the wrong reason.
	val, _ := h.deployments.Load(depID)
	if got := len(val.(*Deployment).Request.Regions); got != 1 {
		t.Fatalf("test premise broken: record declares %d regions, want 1", got)
	}

	resp := callPlacement(t, h, depID, "bp-alloy")

	if resp.RegionsDeclared != 2 {
		t.Fatalf("#6015: regionsDeclared = %d, want 2 from CATALYST_CONFIGURED_REGIONS — "+
			"a denominator taken from the undercounting record makes this gate unable to fail", resp.RegionsDeclared)
	}
	if resp.DerivedFromRuntime {
		t.Fatalf("#6015: derivedFromRuntime must be FALSE — the chart declares 2 regions, the cache covers 1")
	}
}

// newSingleClusterPlacementHandler mirrors newPlacementHandler but registers
// ONLY the primary region's cluster while the deployment record still declares
// two regions when regionB is non-empty. This is the hw293 cache shape.
func newSingleClusterPlacementHandler(t *testing.T, depID, regionA, regionB string, podsA []*unstructured.Unstructured) *Handler {
	t.Helper()

	r := k8scache.NewRegistry()
	_ = r.Add(k8scache.Kind{Name: "pod", GVR: schema.GroupVersionResource{Version: "v1", Resource: "pods"}, Namespaced: true})
	_ = r.Add(k8scache.Kind{Name: "namespace", GVR: schema.GroupVersionResource{Version: "v1", Resource: "namespaces"}, Namespaced: false})
	_ = r.Add(k8scache.Kind{Name: "node", GVR: schema.GroupVersionResource{Version: "v1", Resource: "nodes"}, Namespaced: false})

	dynA, coreA := dashFixtureClients(toRuntimeObjs(podsA)...)

	f, err := k8scache.NewFactory(k8scache.Config{
		Logger:   quietHandlerLogger(),
		Registry: r,
		Clusters: []k8scache.ClusterRef{{ID: depID, DynamicClient: dynA, CoreClient: coreA}},
	})
	if err != nil {
		t.Fatalf("NewFactory: %v", err)
	}
	if err := f.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(f.Stop)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		got, _, _ := f.List(depID, "pod", labels.Everything())
		if len(got) >= len(podsA) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	h := NewWithPDM(quietHandlerLogger(), &fakePDM{})
	h.SetK8sCache(f, k8scache.NewSARCache(), "")

	regions := []provisioner.RegionSpec{{CloudRegion: regionA}}
	if regionB != "" {
		regions = append(regions, provisioner.RegionSpec{CloudRegion: regionB})
	}
	h.deployments.Store(depID, &Deployment{
		ID:      depID,
		Request: provisioner.Request{SovereignFQDN: "hw293.omantel.biz", Regions: regions},
	})
	return h
}

// THE TRAP, pinned explicitly: on hw293 the kubeconfigs DIRECTORY is populated
// (one file, the region-A primary) while the region POOL is empty, because
// onDiskSecondaryKubeconfigKeys excludes the primary by design. Any guard
// phrased over the directory — "the dir is non-empty", "a kubeconfig exists" —
// reads the region-A file and passes while region B has no credential at all.
// A gate must compare against the DECLARED region set; the per-region writes of
// the console (the organization-controller since CTL-204) do so.
func TestOrgConsoleTLSPool_PopulatedDirCanStillYieldAnEmptyPool_6015(t *testing.T) {
	depID := "a0077ba47e3720e5"
	dir := t.TempDir()
	t.Setenv("CATALYST_K8SCACHE_KUBECONFIGS_DIR", dir)

	// The hw293 dir, verified live: region-A primary present, secondary absent.
	mustWrite(t, filepath.Join(dir, depID+".yaml"), "apiVersion: v1\nkind: Config\n")

	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("test premise broken: want exactly 1 file on disk, got %d (err=%v)", len(entries), err)
	}
	if pool := onDiskSecondaryKubeconfigKeys(dir, depID); len(pool) != 0 {
		t.Fatalf("pool must be EMPTY with no SECONDARY kubeconfig on disk (the primary is excluded by design), got %v", pool)
	}

	// After delivery the same enumeration must surface the region.
	mustWrite(t, filepath.Join(dir, depID+"-me-east-215-b-1.yaml"), "apiVersion: v1\nkind: Config\n")
	pool := onDiskSecondaryKubeconfigKeys(dir, depID)
	if len(pool) != 1 {
		t.Fatalf("pool must hold the delivered secondary region, got %v", pool)
	}
	if pool[0] != "me-east-215-b-1" {
		t.Fatalf("pool key = %v, want me-east-215-b-1", pool)
	}
}

// withChrootForwardClient routes the production forward client at the httptest
// server for the duration of the test, so the assertions bind to the REAL
// exportSecondaryKubeconfigsToChild rather than to a local re-implementation
// of it (a test that re-implements the production sender cannot fail on a
// defect in the production sender).
func withChrootForwardClient(t *testing.T, srv *httptest.Server) {
	t.Helper()
	// #6058 — swap through the guarded accessor. A plain assign here raced
	// a detached sender goroutine reading the same var.
	t.Cleanup(swapSecondaryKubeconfigForwardClient(func() *http.Client {
		return &http.Client{Timeout: 5 * time.Second, Transport: newRoundTripperToServer(srv)}
	}))
}

func waitForRegionPost(chroot *fakeChrootServer, region string, budget time.Duration) bool {
	deadline := time.Now().Add(budget)
	for time.Now().Before(deadline) {
		for _, r := range chroot.regionsPosted() {
			if r == region {
				return true
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	return false
}
