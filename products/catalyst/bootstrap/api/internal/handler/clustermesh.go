// Package handler — the ClusterMesh step after Phase-1.
//
// What this does:
//
//   Cilium connects the regions of a multi-region Sovereign itself, from
//   the values the bootstrap kit renders. This step only READS the mesh
//   (meshstatus.Observe): in every region it reads the Cilium
//   configuration, the peer Secret `cilium-clustermesh` and the
//   clustermesh-apiserver Deployment, and it writes nothing into
//   kube-system. A region whose agents do not report every peer ready
//   loses ReadyAt (meshagents.Demote) and the reconcile loop reads again.
//
//   Around the read, the same pass copies the follower inputs from the
//   primary region to the followers, and flips the cnpg-pair gate once
//   every region is fully meshed. The shared-pg consumer connection
//   Secrets are not copied: the primary's bp-postgres pushes each role
//   password from OpenBao into the peer regions (SEC-238).
//
// Architecture invariants this respects:
//
//   A6 — Provider-agnostic. We pull region kubeconfigs from disk and
//        talk to whatever API server they describe. No provider-specific
//        API calls.
//
// Failure modes:
//
//   - region kubeconfig missing → log warning + record every peer as
//     Connected=false in the status, function returns nil (caller logs
//     + continues, the reconcile loop re-runs).
//   - peer not in the Secret or its clustermesh-apiserver not ready →
//     status Peer.Error set, Connected=false, no error returned.

package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/crossregion"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/helmwatch"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/lifecycle"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/meshagents"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/meshstatus"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

// ClusterMeshStatus and PeerStatus are the per-region summary of the mesh
// step, defined in package meshstatus, which reads them.
type (
	ClusterMeshStatus = meshstatus.ClusterMeshStatus
	PeerStatus        = meshstatus.PeerStatus
)

// clusterMeshAgents reads the agents of every region that has its peer configuration. Tests replace it.
var clusterMeshAgents = meshagents.Demote

// regionSlot is a per-region intermediate the orchestrator carries from
// the kubeconfig resolution to the mesh read.
type regionSlot struct {
	key            string               // the secondary region's key, "" for primary
	kubeconfigPath string               // on-disk path to the region's kubeconfig YAML
	clusterName    string               // Cilium cluster.name for this region
	clusterID      int                  // Cilium cluster.id (1..255)
	clientset      kubernetes.Interface // typed client built from kubeconfig
	err            error                // non-nil if the kubeconfig or client build failed
}

// clusterMeshConstants — module-level names and tunables.
const (
	clusterMeshCallTimeout = 30 * time.Second
	clusterMeshPhase       = "clustermesh-progress"
)

// Level-triggered ClusterMesh reconcile defaults (#3241). One Sovereign
// (c986326a77d391d4) proved a one-shot pass loses the race against the
// regions coming up: nothing ever re-ran the pass (next trigger =
// handover), so a healthy cluster stayed partially meshed forever — and
// the #3236 cnpg-pair flip correctly refused forever with it. The runAutoEstablishClusterMesh
// wrapper therefore loops until fully meshed: exponential backoff from
// the initial value, capped at the max, bounded by the total budget.
// The Handler fields clusterMeshRetry* override these for tests; zero
// falls back to the defaults below.
const (
	clusterMeshRetryInitialBackoffDefault = 1 * time.Minute
	clusterMeshRetryMaxBackoffDefault     = 5 * time.Minute
	clusterMeshRetryBudgetDefault         = 6 * time.Hour
	// Per-attempt bound on one pass: the early Secret syncs, the mesh
	// read and the cnpg-pair flip.
	clusterMeshAttemptTimeoutDefault = 20 * time.Minute

	// Steady-state heal cadence (#3583). After the retry loop first
	// converges (mesh fully established + #3236 cnpg-pair flip landed),
	// runAutoEstablishClusterMesh does NOT exit — it keeps re-running the
	// idempotent establish at this low frequency for as long as the
	// deployment stays status=ready, so a replica-auth Secret that gets
	// collaterally deleted from the replica's namespace (one Sovereign: convergence
	// churn's gitea/harbor uninstall-remediation loops wiped the freshly
	// copied shared-pg `<name>-replication`/`-ca` Secrets out of shared-data,
	// and nothing re-copied because the loop had already exited) is re-copied
	// on the next pass. The Handler field clusterMeshSteadyStateInterval
	// overrides this for tests; zero falls back to the default below.
	clusterMeshSteadyStateIntervalDefault = 5 * time.Minute

	// #4811 — startup mesh-reconcile retry cadence + budget. When
	// restoreFromStore finds a ready multi-region deployment whose primary
	// kubeconfig is unresolved (the k8scache dir-load race — the file is on the
	// PVC but os.Stat missed it by a few ms), retryStartupClusterMeshReconcile
	// re-evaluates shouldStartupClusterMeshReconcile on this interval and
	// launches the establish the first time it resolves, giving up after the
	// budget so a genuinely-lost kubeconfig stops instead of spinning forever.
	// The Handler fields clusterMeshStartupRetry* override these for tests;
	// zero falls back to the defaults below.
	clusterMeshStartupRetryIntervalDefault = 5 * time.Second
	clusterMeshStartupRetryBudgetDefault   = 3 * time.Minute
)

// ClusterMesh-gated cnpg-pair enable (#3236) — names of the Flux
// objects/keys the post-mesh gate flip touches. The bootstrap-kit
// Kustomization is the one cloud-init applies on every control plane
// (infra/providers/_shared/cloudinit-control-plane.tftpl,
// flux-bootstrap.yaml writeup); its postBuild.substitute map threads
// every Sovereign-shape value into clusters/_template/bootstrap-kit/*,
// including slot 16b's `cnpgPair.enabled:
// ${SOVEREIGN_ENABLE_CNPG_PAIR:-false}` gate.
const (
	bootstrapKitKustomizationName         = "bootstrap-kit"
	fluxSystemNamespace                   = "flux-system"
	clusterMeshCNPGPairSubstituteKey      = "SOVEREIGN_ENABLE_CNPG_PAIR"
	clusterMeshPrimaryRegionSubstituteKey = "SOVEREIGN_PRIMARY_REGION"
	clusterMeshReplicaRegionSubstituteKey = "SOVEREIGN_REPLICA_REGION"
	// clusterMeshRegionRoleSubstituteKey is each region's OWN role in the
	// pair ("primary" / "secondary"), stamped by cloud-init onto the
	// region's bootstrap-kit Kustomization. bp-cnpg-pair keys
	// `cnpgPair.side` off it; the two-stage flip (#3241 first-flip
	// deadlock) keys the patch ordering off it.
	clusterMeshRegionRoleSubstituteKey = "SOVEREIGN_REGION_ROLE"
	fluxReconcileRequestedAtAnnotation = "reconcile.fluxcd.io/requestedAt"
	// fluxReconcileForceAtAnnotation (#5261) — paired with requestedAt (same
	// token value), this is what makes helm-controller retry a HelmRelease whose
	// install/upgrade remediation retries are EXHAUSTED (Stalled=True). A bare
	// requestedAt bump only re-queues the object; the reconciler sees the
	// exhausted remediation budget and returns without acting. `flux reconcile
	// helmrelease --force` stamps exactly this pair.
	fluxReconcileForceAtAnnotation = "reconcile.fluxcd.io/forceAt"
	// fluxReconcileResetAtAnnotation — the token that CLEARS a HelmRelease's
	// install/upgrade failure counters. forceAt makes helm-controller act on an
	// unchanged release; resetAt is what lets it act again after the retry limit
	// was reached (Stalled=True, RetriesExceeded). #6795.
	fluxReconcileResetAtAnnotation = "reconcile.fluxcd.io/resetAt"

	// clusterMeshPeerClusterMeshNamesSubstituteKey (#4846, Refs #4656 #4275)
	// carries the Cilium ClusterMesh cluster.name(s) of the OTHER region(s)
	// for the region whose bootstrap-kit Kustomization it is stamped onto,
	// as a YAML flow-sequence string (e.g. `[<sovereign>-me-east-b]` on region-A;
	// `[<sovereign>-mesh]` on region-B). bp-postgres (16a/16c/16d) + bp-cnpg-pair
	// (16b) consume it as `crossRegionPeerClusters:
	// ${SOVEREIGN_PEER_CLUSTERMESH_NAMES:-[]}` to render the cross-region DR
	// CiliumNetworkPolicy that admits the ClusterMesh remote replica by
	// `io.cilium.k8s.policy.cluster` identity. This REPLACES the inert #4846
	// ipBlock: a k8s-NetworkPolicy ipBlock matches only a CIDR identity
	// (assigned solely to NON-endpoint IPs), so a ClusterMesh remote pod — a
	// KNOWN endpoint with its own pod identity — is `match none` → deny
	// (proven with cilium-dbg on one Sovereign). It is stamped alongside the
	// SOVEREIGN_ENABLE_CNPG_PAIR flip below (the crossRegion netpol half only
	// renders once that gate is on), so the CNP appears exactly when the
	// cross-region datapath activates; single-region provs never reach this
	// flip → the slot default `[]` → no CNP (byte-identical).
	clusterMeshPeerClusterMeshNamesSubstituteKey = "SOVEREIGN_PEER_CLUSTERMESH_NAMES"

	// Cross-region shared-pg WRITE-host substitute keys (#4436, Refs
	// #4159). On a 2-region shared-pg Sovereign the CNPG primary (the
	// region-local `shared-pg-rw` Service) lives ONLY in region-A; the
	// SECONDARY region runs the streaming replica and has NO `shared-pg-rw`
	// Service, so a secondary consumer that dials it NXDOMAINs
	// (`cannot resolve host shared-pg-rw…` — keycloak-0 CrashLoop, live on
	// dep 4635277cae4ffed9 region-B). keycloak/gitea/harbor read this host
	// as a scalar (bitnami externalDatabase.host / a plain env value, NOT a
	// secretKeyRef), so they can't pick up the topology-aware host the hub
	// Secret carries — the host must be flipped in the bootstrap-kit
	// substitute map. cloud-init #4159 already renders these as `-mesh-rw`
	// on the secondary for FRESH provs, but the substitute map is baked at
	// boot and never re-patched, so PRE-#4159 (stale) 2-region envs keep the
	// region-local `-rw` host (or omit the keycloak key entirely → the slot
	// default `:=shared-pg-rw` wins). The post-mesh gate re-stamps these to
	// the ClusterMesh-global `shared-pg-mesh-rw` WRITE alias so stale envs
	// self-heal AND fresh provs are belt-and-suspenders idempotent.
	clusterMeshSharedPGMeshRWHost          = "shared-pg-mesh-rw.shared-data.svc.cluster.local"
	clusterMeshKeycloakPGHostSubstituteKey = "SOVEREIGN_KEYCLOAK_PG_HOST"
	clusterMeshGiteaPGHostSubstituteKey    = "SOVEREIGN_GITEA_PG_HOST"
	clusterMeshHarborPGHostSubstituteKey   = "SOVEREIGN_HARBOR_PG_HOST"

	// Cross-region Harbor session/queue/cache store substitute keys (#5406).
	//
	// Harbor keeps its OIDC session in Redis db 0, its jobservice work queue in
	// db 1 and its registry blob-descriptor cache in db 2. On a 2-region
	// Sovereign ONE shared wildcard VIP fans registry.<fqdn> at BOTH regions'
	// envoys, so both regions' harbor-core serve — but upstream's default
	// `redis.type: internal` gave each region its OWN redis StatefulSet. A
	// session minted by whichever region handled /c/oidc/callback was invisible
	// to the other, so `/api/v2.0/users/current` 401'd on every request that
	// landed on the other region (measured live on dep 31106b6aa4a7e8e7:
	// region-A 200 + region-B 401 in the SAME second of one page-load).
	//
	// Harbor's OTHER two stateful stores are ALREADY anchored in the active
	// region — Postgres via clusterMeshHarborPGHostSubstituteKey above, blobs via
	// a single Object Storage bucket — so this brings Redis in line rather than
	// adding a new cross-region dependency. bp-harbor ≥1.2.45 publishes
	// `harbor-redis-mesh` as a Cilium ClusterMesh global Service on BOTH regions
	// (gated on SOVEREIGN_ENABLE_CNPG_PAIR, flipped by patchOne above); flipping
	// the SECONDARY's upstream `redis.type` to `external` is what removes its
	// duplicate redis AND repoints it at that merged Service — upstream ties both
	// behaviours to the one key.
	//
	// Stamped HERE rather than in cloud-init deliberately: the standby then boots
	// with its own local redis and flips to the shared one only once ClusterMesh
	// is proven established, so there is no bootstrap window where harbor-core
	// crashloops against an unresolvable mesh alias. Absent keys fall back to the
	// slot-19 defaults (`internal` / empty addr), so a single-region prov — which
	// never reaches this gate — renders byte-identically.
	clusterMeshHarborRedisTypeSubstituteKey = "SOVEREIGN_HARBOR_REDIS_TYPE"
	clusterMeshHarborRedisAddrSubstituteKey = "SOVEREIGN_HARBOR_REDIS_ADDR"
	// Upstream harbor.redis.external.addr wants host:port with no scheme.
	clusterMeshHarborRedisExternalType = "external"
	clusterMeshHarborRedisMeshAddr     = "harbor-redis-mesh.harbor.svc.cluster.local:6379"
)

// Cross-cluster CNPG replica-auth Secret sync (#3254, the prerequisite
// #3253's PR body flagged as unsolved). The bp-cnpg-pair replica Cluster
// CR — rendered on the SECONDARY region's cluster since chart 0.2.0's
// split-side topology (#3253) — streams its pg_basebackup/WAL from the
// primary over Cilium ClusterMesh and authenticates as the
// `streaming_replica` role with the PRIMARY cluster's CNPG-generated TLS
// material. Those Secrets are created by CNPG ONLY on the primary
// region's cluster (namespace `cnpg`); the replica chart's
// `externalClusters[].sslKey`/`sslCert`/`sslRootCert`
// (platform/cnpg-pair/chart/templates/replica-cluster.yaml ~L127-135)
// reference them BY NAME, so the same-named Secrets must also exist on
// the replica cluster. The chart comment claimed "ESO syncs this across
// clusters in production" but nothing did — so the slot-16b flip copies
// them here, primary → every replica, BEFORE enabling the gate.
//
// Names are DERIVED THE SAME WAY THE CHART DOES: the chart's
// `cnpg-pair.fullname` helper resolves to <releaseName>-<chartName>
// (releaseName `cnpg-pair` + chartName `bp-cnpg-pair`; the release name
// does not contain the chart name, so they concatenate →
// `cnpg-pair-bp-cnpg-pair`), and the externalClusters refs are
// `<fullname>-primary-replication` / `<fullname>-primary-ca`. The HR
// (clusters/_template/bootstrap-kit/16b-bp-cnpg-pair.yaml) pins
// releaseName=cnpg-pair + targetNamespace=cnpg, both stable; if either
// ever changes, these constants move in lockstep.
//
// 🛑 Cert ROTATION is NOT handled here: the copy is a point-in-time
// snapshot. The #3241 level-trigger re-runs AutoEstablishClusterMesh
// (and post-handover finalisation re-fires the flip), each of which
// re-copies the then-current bytes, so a rotation eventually propagates
// on a later establish run — but there is no dedicated watch/refresh. A
// long-lived rotation story (an ESO ClusterExternalSecret / reflector
// annotation that keeps the replica copy live) is follow-up
// (#3249-class).
const (
	cnpgPairNamespace       = "cnpg"
	cnpgPairReleaseFullname = "cnpg-pair-bp-cnpg-pair"
	cnpgPairReplicationCert = cnpgPairReleaseFullname + "-primary-replication"
	cnpgPairReplicationCA   = cnpgPairReleaseFullname + "-primary-ca"
)

// cnpgPairReplicaAuthSecrets — the exact Secret names the replica-side
// chart's externalClusters block references (sslKey/sslCert →
// `-primary-replication`, sslRootCert → `-primary-ca`). Copied primary →
// every replica region before the flip.
var cnpgPairReplicaAuthSecrets = []string{
	cnpgPairReplicationCert,
	cnpgPairReplicationCA,
}

// Cross-cluster CNPG replica-auth Secret sync for the SHARED-PG instances
// (#3571, Refs #3375 North-Star-4). bp-postgres 0.2.0 makes the 3 shared
// data instances (shared-pg / -b / -c) render the SAME bp-cnpg-pair
// split-side shape when topology.crossRegion flips on — and crossRegion is
// wired to the SAME SOVEREIGN_ENABLE_CNPG_PAIR substitute this flip patches.
// So when the gate flips, each shared instance's REPLICA half (rendered on
// the secondary cluster) streams WAL from its primary and authenticates with
// the primary's CNPG-generated `<instance>-replication` / `<instance>-ca`
// TLS Secrets — created by CNPG only on the PRIMARY cluster, in namespace
// `shared-data`. Exactly like the bp-cnpg-pair pair, those Secrets must also
// exist on the replica cluster (the replica chart references them by name
// from externalClusters.sslKey/sslCert/sslRootCert), so this flip copies
// them primary → every replica BEFORE enabling the gate.
//
// Names are DERIVED THE SAME WAY THE CHART DOES: a CNPG Cluster named
// `<instance>` generates `<instance>-replication` (streaming_replica client
// cert) + `<instance>-ca` (the cluster CA). The instance names are the slot
// releaseNames (16a→shared-pg, 16c→shared-pg-b, 16d→shared-pg-c) and the
// namespace is shared-data (the shared-pg slots' targetNamespace) — all
// stable; if any ever changes, these constants move in lockstep.
//
// CONDITIONAL: the shared-pg instances exist only when shared-pg is enabled
// (SOVEREIGN_ENABLE_SHARED_PG=true). When it is OFF the slots render empty
// releases, CNPG never mints these Secrets, and the sync SKIPS the whole
// group (so a non-shared-pg Sovereign's cnpg-pair flip is never blocked by
// absent shared-pg Secrets). Detected from the substitute map already
// gathered for the region precondition (clusterMeshSharedPGSubstituteKey).
const (
	clusterMeshSharedPGSubstituteKey = "SOVEREIGN_ENABLE_SHARED_PG"
	sharedPGNamespace                = "shared-data"
)

// sharedPGInstanceNames — the 3 shared data-instance Cluster names (= the
// slot releaseNames). Each contributes a `<name>-replication` + `<name>-ca`
// Secret pair to copy primary → every replica when crossRegion flips on.
var sharedPGInstanceNames = []string{
	"shared-pg",   // slot 16a — gitea / harbor / keycloak
	"shared-pg-b", // slot 16c — grafana / powerdns / powerdns-admin
	"shared-pg-c", // slot 16d — the Organization mesh / newapi / openova-flow
}

// sharedPGReplicaAuthSecrets — the per-instance `-replication` + `-ca` Secret
// names the bp-postgres replica-cluster.yaml externalClusters block
// references (sslKey/sslCert → `<instance>-replication`, sslRootCert →
// `<instance>-ca`). Built from sharedPGInstanceNames so the set stays in
// lockstep with the slot releaseNames.
var sharedPGReplicaAuthSecrets = func() []string {
	out := make([]string, 0, len(sharedPGInstanceNames)*2)
	for _, n := range sharedPGInstanceNames {
		out = append(out, n+"-replication", n+"-ca")
	}
	return out
}()

// fluxKustomizationGVR — kustomize.toolkit.fluxcd.io/v1 Kustomizations,
// addressed via the dynamic client (no Flux Go types vendored here).
var fluxKustomizationGVR = schema.GroupVersionResource{
	Group:    "kustomize.toolkit.fluxcd.io",
	Version:  "v1",
	Resource: "kustomizations",
}

// clusterMeshTestClientFactory — test-only hook. When set,
// buildRegionSlots routes its kubeconfig → clientset construction
// through this function instead of the production helmwatch parser.
// Tests inject fakes; production leaves it unset.
//
// Returning (nil, false) means "no override for this path, fall
// through to production". Returning (client, true) injects the fake.
//
// #4811 part-b: stored behind an atomic.Pointer rather than a bare
// package var. The establish reconcile loop (runAutoEstablishClusterMesh)
// READS this hook from a background goroutine that a prior test may leak
// past its own boundary (e.g. the bounded-retry self-heal test); the NEXT
// test's install/restore WRITES it. Under `go test -race` that unsynchronized
// read/write on a plain var is a reported data race that crashes the whole
// package binary (seen only in CI, where scheduling differs). The atomic
// load/store makes the seam race-free without any production lock on the hot
// path (production leaves the pointer nil → a single atomic load returning nil).
type clusterMeshClientFactory func(kubeconfigPath string) (kubernetes.Interface, bool)

var clusterMeshTestClientFactoryPtr atomic.Pointer[clusterMeshClientFactory]

func loadClusterMeshTestClientFactory() clusterMeshClientFactory {
	if p := clusterMeshTestClientFactoryPtr.Load(); p != nil {
		return *p
	}
	return nil
}

func setClusterMeshTestClientFactory(fn clusterMeshClientFactory) {
	if fn == nil {
		clusterMeshTestClientFactoryPtr.Store(nil)
		return
	}
	clusterMeshTestClientFactoryPtr.Store(&fn)
}

// clusterMeshTestDynamicClientFactory — test-only hook mirroring
// clusterMeshTestClientFactory for the DYNAMIC client the cnpg-pair
// gate flip (#3236) uses to patch the bootstrap-kit Flux Kustomization.
// Same contract + same atomic-pointer race-safety rationale as above.
type clusterMeshDynamicClientFactory func(kubeconfigPath string) (dynamic.Interface, bool)

var clusterMeshTestDynamicClientFactoryPtr atomic.Pointer[clusterMeshDynamicClientFactory]

func loadClusterMeshTestDynamicClientFactory() clusterMeshDynamicClientFactory {
	if p := clusterMeshTestDynamicClientFactoryPtr.Load(); p != nil {
		return *p
	}
	return nil
}

func setClusterMeshTestDynamicClientFactory(fn clusterMeshDynamicClientFactory) {
	if fn == nil {
		clusterMeshTestDynamicClientFactoryPtr.Store(nil)
		return
	}
	clusterMeshTestDynamicClientFactoryPtr.Store(&fn)
}

// AutoEstablishClusterMesh reads how far every region is meshed with its
// peers (it writes nothing into kube-system). Called from deployments.go
// AFTER phase1-watching reports all HRs Ready across all regions.
//
// Idempotent — re-running reads the mesh again; the Secret copies around
// the read converge. Caller writes to dep.Events for progress; this function
// returns the final mesh-status summary (per-region peer count +
// readiness).
//
// Returns one ClusterMeshStatus per region. A nil error indicates the
// orchestrator ran to completion (regardless of per-peer outcomes);
// per-peer failures are surfaced via PeerStatus.Error so the caller can
// re-trigger on a follow-up cycle.
//
// Single-region provs (len(dep.Request.Regions) < 2) skip the whole
// orchestrator — there is no peer to mesh with.
//
// This public wrapper preserves the (statuses, error) contract every
// call site + test relies on. The reconcile loop calls the internal
// autoEstablishClusterMesh directly so it can also observe whether the
// #3236 cnpg-pair flip landed (the missing convergence signal that left
// dep c986326a77d391d4 partially flipped — see runAutoEstablishClusterMesh).
func (h *Handler) AutoEstablishClusterMesh(ctx context.Context, dep *Deployment) ([]ClusterMeshStatus, error) {
	statuses, _, err := h.autoEstablishClusterMesh(ctx, dep)
	return statuses, err
}

// autoEstablishClusterMesh is the worker behind AutoEstablishClusterMesh.
// It returns the per-region statuses, an error, AND cnpgPairConverged —
// true when the deployment is fully converged from the cnpg-pair flip's
// point of view: single-region (no flip applicable), OR multi-region with
// the mesh fully established AND the slot-16b flip fully landed. It is
// false when the mesh is fully meshed but the flip refused/failed (e.g.
// the primary postgres hasn't minted its replica-auth Secrets yet — the
// exact state of dep c986326a77d391d4), so the reconcile loop keeps retrying instead of
// declaring victory on mesh-only readiness.
func (h *Handler) autoEstablishClusterMesh(ctx context.Context, dep *Deployment) ([]ClusterMeshStatus, bool, error) {
	if dep == nil {
		return nil, false, fmt.Errorf("autoEstablishClusterMesh: dep is nil")
	}

	// Resolve the primary kubeconfig path via the CONVENTIONAL fallback
	// (#3241): dep.Result.KubeconfigPath carries json `omitempty` and is
	// lost when a mothership roll / catalyst-api restart persists a
	// rehydrated record before PutKubeconfig stamped it — one Sovereign's exact
	// failure where the primary mesh slot got an empty path → "kubeconfig
	// path empty" → the secondary never peered → fullyMeshed=0 →
	// SOVEREIGN_ENABLE_CNPG_PAIR stayed OFF. resolvePrimaryKubeconfigPath
	// recovers the path from the PVC at `<kubeconfigsDir>/<id>.yaml` (guarded
	// by os.Stat) WITHOUT mutating dep.Result — a stamp from this goroutine
	// would race the other readers of the Result (it once raced the JSON of
	// State()); the resolved value is threaded into buildRegionSlots
	// explicitly instead. Called OUTSIDE the lock below — it takes dep.mu
	// itself (sync.Mutex is not reentrant). The returned bool is intentionally
	// ignored here: a genuinely-lost file leaves primaryKubeconfigPath ""
	// and buildRegionSlots' own primary fallback + the existing
	// kubeconfig-path-empty error slot handle it (the startup-reconcile gate
	// shouldStartupClusterMeshReconcile already warn-and-skips that case).
	primaryKubeconfigPath, _ := h.resolvePrimaryKubeconfigPath(dep)

	dep.mu.Lock()
	regions := append([]provisioner.RegionSpec(nil), dep.Request.Regions...)
	secondaryPaths := make(map[string]string, len(dep.secondaryKubeconfigPaths))
	for k, v := range dep.secondaryKubeconfigPaths {
		secondaryPaths[k] = v
	}
	dep.mu.Unlock()

	if len(regions) < 2 {
		h.log.Info("clustermesh: single-region deployment, skipping mesh establishment",
			"id", dep.ID,
			"regionCount", len(regions),
		)
		// Single-region: no peer mesh, no cnpg-pair flip — vacuously
		// converged so the loop's single-region branch never blocks.
		return nil, true, nil
	}

	slots := h.buildRegionSlots(dep, regions, primaryKubeconfigPath, secondaryPaths)
	if len(slots) < 2 {
		h.log.Warn("clustermesh: fewer than 2 reachable regions, skipping",
			"id", dep.ID,
			"reachableRegions", len(slots),
		)
		// Multi-region request but <2 reachable regions — the mesh cannot
		// be established, so this is NOT a converged state; the loop's
		// len(statuses)>=2 guard also rejects it, but report false so the
		// flip-convergence signal is never misread as success.
		return nil, false, nil
	}

	h.emitClusterMeshProgress(dep, "info",
		fmt.Sprintf("ClusterMesh auto-establish: starting fan-out across %d regions", len(slots)))

	// Surface slots that failed during buildRegionSlots (kubeconfig
	// path empty / unreadable / client-build failure) BEFORE the
	// fan-out. These slots enter the mesh read with err pre-set — on dep c986326a77d391d4
	// (#3241) region-A failed exactly here and produced ZERO events
	// while region-B reported 0/1 peers; the operator had no way to tell
	// the region's failure-
	// source from the stream. G91 lesson: a call whose failure has
	// domain meaning must never vanish into a server-side log only —
	// every per-region failure emits a clustermesh-progress warn event
	// carrying the region key + error string.
	for i := range slots {
		s := &slots[i]
		if s.err == nil {
			continue
		}
		h.log.Warn("clustermesh: region slot failed before fan-out",
			"id", dep.ID,
			"region", s.key,
			"cluster", s.clusterName,
			"err", s.err,
		)
		h.emitClusterMeshProgress(dep, "warn",
			fmt.Sprintf("ClusterMesh: region %q (cluster %q) unreachable before fan-out (%v) — peers will be marked disconnected", s.key, s.clusterName, s.err))
	}

	// #7902: the follower inputs travel early, before the mesh read, and what
	// failed in a follower before they arrived gets a fresh attempt (crossregion.InputSync).
	inputs := crossregion.InputSync{DeploymentID: dep.ID, Primary: slots[0].clientset, Copy: func(ctx context.Context, src *corev1.Secret, dst kubernetes.Interface, ns string) (bool, error) {
		return h.copySecretAcrossClusters(ctx, src, dst, ns) // no guard: the follower inputs are copied as before
	},
		Deliveries: &h.followerDeliveries, CallTimeout: clusterMeshCallTimeout, Log: h.log,
		Emit: func(level, msg string) { h.emitClusterMeshProgress(dep, level, msg) }}
	for i := 1; i < len(slots); i++ {
		s := &slots[i]
		inputs.Followers = append(inputs.Followers, crossregion.Follower{Key: s.key, Client: s.clientset,
			Dynamic: func() (dynamic.Interface, error) { return h.clusterMeshDynamicClient(s.kubeconfigPath) }})
	}
	inputs.Run(ctx)

	// The mesh step only reads the mesh (meshstatus.Observe): each region's
	// Cilium configuration, its peer Secret and its clustermesh-apiserver.
	// Cilium connects the regions itself; this step writes nothing into
	// kube-system.
	observed := make([]meshstatus.Region, len(slots))
	for i, s := range slots {
		observed[i] = meshstatus.Region{Key: s.key, Client: s.clientset, Err: s.err}
	}
	statuses := meshstatus.Observe(ctx, observed, time.Now().UTC())
	for i, s := range slots {
		if s.err != nil {
			h.emitClusterMeshProgress(dep, "warn",
				fmt.Sprintf("ClusterMesh: region %q skipped — region unreachable (%v); 0/%d peers connected", s.key, s.err, len(slots)-1))
			continue
		}
		connected := 0
		for _, p := range statuses[i].Peers {
			if p.Connected {
				connected++
			}
		}
		h.emitClusterMeshProgress(dep, "info",
			fmt.Sprintf("ClusterMesh: region %q sees %d/%d peers connected", s.key, connected, len(slots)-1))
	}

	// A region is fully meshed when its agents report every peer ready, not when its
	// peer configuration was written: the others lose ReadyAt here and the loop retries.
	for _, why := range clusterMeshAgents(ctx, statuses, func(key string) (string, kubernetes.Interface) {
		for _, s := range slots {
			if s.key == key {
				return s.kubeconfigPath, s.clientset
			}
		}
		return "", nil
	}, meshagents.NewExec) {
		h.emitClusterMeshProgress(dep, "warn", why)
	}
	// Stable order for the caller: the primary first, then the others by region key.
	sort.SliceStable(statuses, func(i, j int) bool {
		if statuses[i].RegionKey == "" {
			return true
		}
		if statuses[j].RegionKey == "" {
			return false
		}
		return statuses[i].RegionKey < statuses[j].RegionKey
	})

	totalReady := countFullyMeshedRegions(statuses)
	h.emitClusterMeshProgress(dep, "info",
		fmt.Sprintf("ClusterMesh auto-establish: completed (%d/%d regions fully meshed)", totalReady, len(statuses)))

	h.log.Info("clustermesh: orchestrator completed",
		"id", dep.ID,
		"regions", len(statuses),
		"fullyMeshed", totalReady,
	)

	// ── ClusterMesh-gated cnpg-pair enable (#3236) ──────────────────
	// 🛑 ANTI-PATTERN GUARD (#3196, one Sovereign): slot 16b (bp-cnpg-pair)
	// gates on its OWN substitute SOVEREIGN_ENABLE_CNPG_PAIR precisely
	// because flipping on raw 2-region-ness (SOVEREIGN_ENABLE_HOT_
	// STANDBY) rendered a replica that could never stream its
	// basebackup when the mesh wasn't actually wired. The flip below
	// therefore fires ONLY on the FULL-success path — every region's
	// ReadyAt stamped, i.e. every peer pair Connected — never on
	// partial success, never at bootstrap. Idempotent: re-running
	// patches the same key to the same value and merely re-requests a
	// reconcile.
	// cnpgPairConverged is true only when the mesh is fully established
	// AND the slot-16b flip lands on every region. When the mesh is meshed
	// but the flip refuses (e.g. the primary postgres hasn't minted its
	// replica-auth Secrets yet — the 22:38 state of dep c986326a77d391d4), this stays false
	// so the reconcile loop keeps retrying instead of stopping on
	// mesh-only readiness.
	cnpgPairConverged := false
	if totalReady == len(statuses) && len(statuses) >= 2 {
		cnpgPairConverged = h.enableCNPGPairAfterFullMesh(ctx, dep, slots)
	} else {
		h.log.Info("clustermesh: mesh not fully established — SOVEREIGN_ENABLE_CNPG_PAIR left untouched (slot 16b stays gated OFF)",
			"id", dep.ID,
			"fullyMeshed", totalReady,
			"regions", len(statuses),
		)
	}

	return statuses, cnpgPairConverged, nil
}

// buildPeerClusterMeshNamesValue returns the SOVEREIGN_PEER_CLUSTERMESH_NAMES
// substitute value for the region at slots[idx] — a YAML flow-sequence string
// listing EVERY OTHER region's Cilium cluster.name (the identity the
// cross-region DR CiliumNetworkPolicy matches via io.cilium.k8s.policy.cluster,
// #4846). Each slot's clusterName was already derived (buildRegionSlots) via
// provisioner.DeriveClusterMeshName (primary = `<label>-mesh`) /
// DeriveSecondaryClusterMeshName (`<stem>-<region-no-digits>`), so this reuses
// the SAME strings cilium-config carries on each cluster — the identity the
// remote pods actually present.
//
// Returns "[]" when there is no peer (single-region, or every other slot's
// clusterName is empty), so the chart renders NO CiliumNetworkPolicy. Emitted
// as a flow sequence (e.g. "[<sovereign>-me-east-b]") so the slot's
// `crossRegionPeerClusters: ${SOVEREIGN_PEER_CLUSTERMESH_NAMES:-[]}` substitutes
// to a valid YAML list.
func buildPeerClusterMeshNamesValue(slots []regionSlot, idx int) string {
	peers := make([]string, 0, len(slots))
	for j := range slots {
		if j == idx {
			continue
		}
		name := strings.TrimSpace(slots[j].clusterName)
		if name != "" {
			peers = append(peers, name)
		}
	}
	return "[" + strings.Join(peers, ",") + "]"
}

// enableCNPGPairAfterFullMesh flips the slot-16b gate on EVERY
// region's bootstrap-kit Flux Kustomization (the one cloud-init applies
// — infra/providers/_shared/cloudinit-control-plane.tftpl) by merging
// `spec.postBuild.substitute.SOVEREIGN_ENABLE_CNPG_PAIR: "true"` and
// stamping `reconcile.fluxcd.io/requestedAt` so Flux reconciles
// immediately instead of waiting out the 5m interval. The cross-region
// CNPG pair (clusters/_template/bootstrap-kit/16b-bp-cnpg-pair.yaml)
// then deploys zero-touch, correctly gated on CONFIRMED mesh readiness.
//
// ALL-REGIONS scope (chart 0.2.0 split-side topology): slot 16b is no
// longer a primary-only HR — it applies on every control plane with
// `cnpgPair.side: ${SOVEREIGN_REGION_ROLE:-primary}`, so side=primary
// renders the primary Cluster + mesh Service on cluster-A and
// side=replica renders the replica Cluster + failover-readiness probe
// on cluster-B. Flipping only the primary's Kustomization (the pre-
// split behaviour) would activate the primary half while the secondary
// keeps rendering an empty release — no replica, no WAL stream. The
// regionSlots passed in carry each region's kubeconfig path (on the
// full-success path that triggers this flip, every slot is reachable).
//
// Defense (non-negotiable, per the chart's required-fail-fast): the
// flip is REFUSED — for ALL regions, atomically — unless every
// region's substitute map carries non-empty, DISTINCT
// SOVEREIGN_PRIMARY_REGION / SOVEREIGN_REPLICA_REGION (cloud-init
// stamps both on every control plane of a 2-region prov). With
// enabled=true and a missing/equal region the bp-cnpg-pair chart
// render fails, and a render failure inside the bootstrap-kit
// Kustomization fails the WHOLE atomic apply → 0 HRs (the #2981/#2982
// fresh-prov wedge shape). Likewise, if ANY region's Kustomization is
// unreadable the whole flip is refused — atomically, before ANY patch.
//
// Patch ordering is TWO-STAGE (#3241 first-flip deadlock): the primary
// side flips unconditionally; the replica side flips only after the
// primary's replica-auth Secrets exist + sync (#3254). primary-ON /
// replica-pending is the INTENDED intermediate of a first flip — the
// primary postgres must initdb before CNPG can mint the Secrets the
// replica streams with. The pre-#3241 shape (sync gates ALL patches)
// deadlocked the first flip on a fresh env: the Secrets could never
// appear while the gate stayed OFF everywhere (live on one Sovereign). A refusal
// at either stage logs loudly and returns NOT-converged; the
// level-triggered reconcile / post-handover finalisation re-runs and
// converges.
//
// Scope: ONLY SOVEREIGN_ENABLE_CNPG_PAIR. The shared-pg flags
// (SOVEREIGN_ENABLE_SHARED_PG / *_PG_OWN_CLUSTER) are #3188 scope and
// are deliberately not touched here.
//
// Failure modes follow this file's convention: every failure is logged
// + surfaced as a clustermesh-progress warn event, never an error —
// the post-handover finalisation re-runs AutoEstablishClusterMesh and
// the flip converges then. A patch failure AFTER the gather phase is
// per-region (warn + continue): the merge patch is idempotent and the
// re-run converges the missed region.
//
// Returns true ONLY when the flip fully landed (every region's
// bootstrap-kit Kustomization patched ON). Any refusal/failure returns
// false so the #3241 level-trigger keeps retrying: on dep c986326a77d391d4 the mesh was
// fully established at 22:38 but the replica-auth Secrets had not been
// minted yet, so this function correctly refused — yet the reconcile
// loop treated "mesh meshed" as converged and STOPPED, leaving the flip
// permanently unapplied until a manual catalyst-api restart. Threading
// the outcome out lets runAutoEstablishClusterMesh keep the deployment
// NOT-converged until the flip lands.
func (h *Handler) enableCNPGPairAfterFullMesh(ctx context.Context, dep *Deployment, slots []regionSlot) bool {
	if len(slots) == 0 {
		h.log.Warn("clustermesh: cnpg-pair gate: no region slots — cannot reach any bootstrap-kit Kustomization",
			"id", dep.ID)
		return false
	}

	// ── Gather phase (all-or-nothing) ───────────────────────────────
	// Build a dynamic client + read the bootstrap-kit Kustomization in
	// EVERY region and verify the region-substitute precondition before
	// patching anything. Any gap refuses the whole flip — a half-
	// flipped split-side pair is the broken topology of dep c986326a77d391d4.
	type flipTarget struct {
		regionKey   string
		dyn         dynamic.Interface
		primarySide bool
		// sharedPGEnabled — the region's SOVEREIGN_ENABLE_SHARED_PG
		// substitute (#3571). When true the bp-postgres shared instances
		// (shared-pg/-b/-c) ALSO render the cnpg-pair split-side shape on
		// this crossRegion flip, so their `<instance>-replication`/`-ca`
		// Secrets must be synced primary → replica alongside bp-cnpg-pair's.
		sharedPGEnabled bool
		// peerClusterMeshNames (#4846) — the OTHER region(s)' Cilium
		// cluster.name(s) as a YAML flow-sequence string, stamped onto THIS
		// region's SOVEREIGN_PEER_CLUSTERMESH_NAMES substitute so the
		// bp-postgres / bp-cnpg-pair cross-region DR CiliumNetworkPolicy
		// admits the ClusterMesh remote replica by identity. Derived from the
		// slots' already-computed clusterName (buildPeerClusterMeshNamesValue).
		peerClusterMeshNames string
	}
	targets := make([]flipTarget, 0, len(slots))
	for i := range slots {
		s := &slots[i]
		regionLabel := s.key
		if regionLabel == "" {
			regionLabel = "primary"
		}
		if s.kubeconfigPath == "" {
			h.log.Warn("clustermesh: cnpg-pair gate: region kubeconfig path empty — cannot reach its bootstrap-kit Kustomization",
				"id", dep.ID, "region", regionLabel)
			h.emitClusterMeshProgress(dep, "warn",
				fmt.Sprintf("ClusterMesh: cnpg-pair enable skipped — region %q kubeconfig path empty; re-run converges", regionLabel))
			return false
		}
		dyn, err := h.clusterMeshDynamicClient(s.kubeconfigPath)
		if err != nil {
			h.log.Warn("clustermesh: cnpg-pair gate: dynamic client build failed",
				"id", dep.ID, "region", regionLabel, "err", err)
			h.emitClusterMeshProgress(dep, "warn",
				fmt.Sprintf("ClusterMesh: cnpg-pair enable skipped — region %q dynamic client build failed (%v); re-run converges", regionLabel, err))
			return false
		}

		getCtx, cancelGet := context.WithTimeout(ctx, clusterMeshCallTimeout)
		ks, err := dyn.Resource(fluxKustomizationGVR).Namespace(fluxSystemNamespace).
			Get(getCtx, bootstrapKitKustomizationName, metav1.GetOptions{})
		cancelGet()
		if err != nil {
			h.log.Warn("clustermesh: cnpg-pair gate: Get bootstrap-kit Kustomization failed",
				"id", dep.ID, "region", regionLabel, "err", err)
			h.emitClusterMeshProgress(dep, "warn",
				fmt.Sprintf("ClusterMesh: cnpg-pair enable skipped — region %q Get Kustomization %s/%s failed (%v); re-run converges",
					regionLabel, fluxSystemNamespace, bootstrapKitKustomizationName, err))
			return false
		}

		// #7902: the substitutes as Flux applies them (substituteFrom, then inline).
		substitute, err := crossregion.KitSubstitutes(ctx, s.clientset, ks, clusterMeshCallTimeout)
		if err != nil {
			h.log.Warn("clustermesh: refusing to flip SOVEREIGN_ENABLE_CNPG_PAIR — bootstrap-kit substitutes unreadable", "id", dep.ID, "region", regionLabel, "err", err)
			h.emitClusterMeshProgress(dep, "warn",
				fmt.Sprintf("ClusterMesh: cnpg-pair enable refused — region %q bootstrap-kit substitutes unreadable (%v); re-run converges", regionLabel, err))
			return false
		}
		primaryRegion := strings.TrimSpace(substitute[clusterMeshPrimaryRegionSubstituteKey])
		replicaRegion := strings.TrimSpace(substitute[clusterMeshReplicaRegionSubstituteKey])
		if primaryRegion == "" || replicaRegion == "" || primaryRegion == replicaRegion {
			h.log.Warn("clustermesh: refusing to flip SOVEREIGN_ENABLE_CNPG_PAIR — substitute region precondition failed (bp-cnpg-pair `required`s distinct non-empty regions; a render failure would fail the whole atomic bootstrap-kit apply → 0 HRs)",
				"id", dep.ID,
				"region", regionLabel,
				"primaryRegion", primaryRegion,
				"replicaRegion", replicaRegion,
			)
			h.emitClusterMeshProgress(dep, "warn",
				fmt.Sprintf("ClusterMesh: cnpg-pair enable REFUSED — region %q SOVEREIGN_PRIMARY_REGION=%q / SOVEREIGN_REPLICA_REGION=%q must be non-empty and distinct in the bootstrap-kit substitutes (spec.postBuild.substituteFrom, then spec.postBuild.substitute)",
					regionLabel, primaryRegion, replicaRegion))
			return false
		}
		// Classify the region's SIDE for the two-stage patch below. The
		// region's own role substitute is authoritative (cloud-init stamps
		// it; the chart's `cnpgPair.side` keys off the same value); when
		// absent fall back to the deployment model invariant — slot 0 IS
		// the primary region (mirrors the chart's `:-primary` default).
		role := strings.TrimSpace(substitute[clusterMeshRegionRoleSubstituteKey])
		if role == "" {
			if i == 0 {
				role = "primary"
			} else {
				role = "secondary"
			}
		}
		sharedPGEnabled := strings.EqualFold(strings.TrimSpace(substitute[clusterMeshSharedPGSubstituteKey]), "true")
		targets = append(targets, flipTarget{
			regionKey:            regionLabel,
			dyn:                  dyn,
			primarySide:          role == "primary",
			sharedPGEnabled:      sharedPGEnabled,
			peerClusterMeshNames: buildPeerClusterMeshNamesValue(slots, i),
		})
	}

	// ── Patch phase: TWO-STAGE (#3241 first-flip deadlock) ──────────
	// The primary-side Cluster CR has NO dependency on the replica-auth
	// Secrets — but the Secrets are minted by CNPG only AFTER the
	// primary postgres initdb's, and the primary postgres only renders
	// once its region's gate flips ON. Gating ALL patches on the Secret
	// sync (the pre-#3241 shape) therefore DEADLOCKED the FIRST flip on
	// a fresh env: one Sovereign sat with the level-trigger refusing forever
	// ("source Secret unavailable on primary — refusing flip") while
	// cnpg stayed empty in both regions. Dep c986326a77d391d4 never hit this because
	// its gate was already ON before the sync landed (#3254).
	//
	// Stage 1 flips every PRIMARY-side region unconditionally. Stage 2
	// (replica-side regions) stays gated on the replica-auth sync — a
	// half state there (gate flipped, auth Secrets missing) would
	// render a replica Cluster waiting forever on a secret it cannot
	// find. A Stage-2 refusal returns false so the level-trigger
	// re-runs: the primary initdb proceeds meanwhile, the Secrets
	// appear, the idempotent re-run syncs + flips the replicas.
	// JSON merge patch (RFC 7386) merges nested objects key-by-key, so
	// sibling substitute keys + existing annotations are preserved —
	// only the gate key and the reconcile-request stamp change.
	stamp := time.Now().UTC().Format(time.RFC3339Nano)
	// Per-region patch: SOVEREIGN_ENABLE_CNPG_PAIR is identical for every
	// region, but SOVEREIGN_PEER_CLUSTERMESH_NAMES (#4846) differs — each
	// region's substitute must carry the OTHER region(s)' Cilium cluster.name,
	// so the cross-region DR CiliumNetworkPolicy admits the correct remote
	// peer by identity. Both keys land in ONE merge patch so the CNP appears
	// atomically with the crossRegion netpol half it gates. The JSON merge
	// patch (RFC 7386) merges nested objects key-by-key, so sibling substitute
	// keys + existing annotations are preserved.
	patchOne := func(t flipTarget) bool {
		substitute := map[string]any{
			clusterMeshCNPGPairSubstituteKey: "true",
		}
		if t.peerClusterMeshNames != "" {
			substitute[clusterMeshPeerClusterMeshNamesSubstituteKey] = t.peerClusterMeshNames
		}
		patch := map[string]any{
			"metadata": map[string]any{
				"annotations": map[string]any{
					fluxReconcileRequestedAtAnnotation: stamp,
				},
			},
			"spec": map[string]any{
				"postBuild": map[string]any{
					"substitute": substitute,
				},
			},
		}
		patchBytes, err := json.Marshal(patch)
		if err != nil {
			h.log.Warn("clustermesh: cnpg-pair gate: marshal merge patch failed",
				"id", dep.ID, "region", t.regionKey, "err", err)
			return false
		}
		patchCtx, cancelPatch := context.WithTimeout(ctx, clusterMeshCallTimeout)
		_, patchErr := t.dyn.Resource(fluxKustomizationGVR).Namespace(fluxSystemNamespace).
			Patch(patchCtx, bootstrapKitKustomizationName, types.MergePatchType, patchBytes, metav1.PatchOptions{})
		cancelPatch()
		if patchErr != nil {
			h.log.Warn("clustermesh: cnpg-pair gate: Patch bootstrap-kit Kustomization failed",
				"id", dep.ID, "region", t.regionKey, "err", patchErr)
			h.emitClusterMeshProgress(dep, "warn",
				fmt.Sprintf("ClusterMesh: cnpg-pair enable incomplete — region %q Patch Kustomization %s/%s (%v); re-run converges",
					t.regionKey, fluxSystemNamespace, bootstrapKitKustomizationName, patchErr))
			return false
		}
		return true
	}

	primaryTotal, replicaTotal := 0, 0
	for _, t := range targets {
		if t.primarySide {
			primaryTotal++
		} else {
			replicaTotal++
		}
	}

	// Stage 1 — primary-side regions, unconditional.
	patched := 0
	for _, t := range targets {
		if t.primarySide && patchOne(t) {
			patched++
		}
	}
	if patched < primaryTotal {
		return false
	}

	// Stage 2 — replica-side regions, gated on the replica-auth sync
	// (#3254). No replica-side regions → nothing to gate.
	if replicaTotal > 0 {
		if !h.syncCNPGPairReplicaAuthSecrets(ctx, dep, slots) {
			h.log.Info("clustermesh: cnpg-pair two-stage flip — primary side ON, replica side awaiting the primary's replica-auth Secrets (initdb in progress); level-trigger re-run converges",
				"id", dep.ID,
				"primaryRegions", primaryTotal,
				"replicaRegions", replicaTotal,
			)
			h.emitClusterMeshProgress(dep, "info",
				fmt.Sprintf("ClusterMesh: cnpg-pair primary side enabled (%d region(s)); replica side waits for the primary postgres to mint its replication Secrets — re-run converges", primaryTotal))
			return false
		}
		// #3571: the bp-postgres SHARED instances (shared-pg/-b/-c) ride the
		// SAME crossRegion flip, so their replicas also need the primary's
		// `<instance>-replication`/`-ca` Secrets on the replica cluster. Sync
		// them too — but ONLY when shared-pg is enabled (else those Secrets
		// never exist and would falsely block the cnpg-pair flip). The
		// primary region's substitute is authoritative for the gate.
		sharedPGOn := false
		for _, t := range targets {
			if t.primarySide && t.sharedPGEnabled {
				sharedPGOn = true
				break
			}
		}
		if sharedPGOn && !h.syncSharedPGReplicaAuthSecrets(ctx, dep, slots) {
			h.log.Info("clustermesh: shared-pg two-stage flip — cnpg-pair replica-auth synced, shared-pg instances awaiting their primary replica-auth Secrets (initdb in progress); level-trigger re-run converges",
				"id", dep.ID,
				"primaryRegions", primaryTotal,
				"replicaRegions", replicaTotal,
			)
			h.emitClusterMeshProgress(dep, "info",
				fmt.Sprintf("ClusterMesh: shared-pg cross-region replicas wait for the shared engines' primary postgres to mint their replication Secrets (%d instance(s)) — re-run converges", len(sharedPGInstanceNames)))
			return false
		}
		for _, t := range targets {
			if !t.primarySide && patchOne(t) {
				patched++
			}
		}
		if sharedPGOn {
			// The Keycloak admin copy (#4158/#4915) runs in the early phase of
			// every pass since #7902 (crossregion.InputSync), not behind this stage.
			// #4436 (best-effort, never blocks): keycloak/gitea/harbor run on
			// EVERY region's control plane and dial the shared-pg WRITE host as a
			// scalar (bitnami externalDatabase.host / a plain env value). The
			// region-local `shared-pg-rw` Service exists ONLY in region-A, so a
			// SECONDARY region that dials it NXDOMAINs (`cannot resolve host
			// shared-pg-rw…` — keycloak-0 CrashLoop, live on dep 4635277cae4ffed9
			// region-B). cloud-init #4159 already renders these as `-mesh-rw` on
			// the secondary for FRESH provs, but the substitute map is baked at
			// boot and never re-patched → PRE-#4159 (stale) 2-region envs keep the
			// region-local `-rw` host (keycloak omits the key entirely → the slot
			// default `:=shared-pg-rw` wins). Re-stamp the secondary regions'
			// substitute maps to the ClusterMesh-global `shared-pg-mesh-rw` WRITE
			// alias so stale envs self-heal AND fresh provs stay idempotent. NEVER
			// gates the flip.
			h.patchSecondaryCrossRegionHosts(ctx, dep, slots)
		}
	}
	if patched == 0 {
		return false
	}

	h.log.Info("clustermesh: SOVEREIGN_ENABLE_CNPG_PAIR=true merged onto bootstrap-kit Kustomizations + Flux reconcile requested (split-side: every region renders its own half of the pair)",
		"id", dep.ID,
		"regionsPatched", patched,
		"regionsTotal", len(targets),
		"requestedAt", stamp,
	)
	h.emitClusterMeshProgress(dep, "info",
		fmt.Sprintf("ClusterMesh confirmed across all regions — enabled bp-cnpg-pair (slot 16b) via SOVEREIGN_ENABLE_CNPG_PAIR=true on %d/%d region Kustomizations and requested Flux reconcile", patched, len(targets)))

	// Fully landed ONLY when EVERY region's Kustomization patched ON. A
	// partial patch (some regions failed mid-loop) is a half-flipped
	// split-side pair — exactly the broken topology the gather phase
	// guards against — so report NOT-converged and let the level-trigger
	// re-run finish the remaining regions (the merge patch is idempotent).
	return patched == len(targets)
}

// syncCNPGPairReplicaAuthSecrets copies the primary cluster's CNPG
// replication-auth Secrets (cnpgPairReplicaAuthSecrets, namespace
// cnpgPairNamespace) onto EVERY replica region's cluster, so the
// replica-side bp-cnpg-pair Cluster CR can authenticate its
// pg_basebackup/WAL stream against the primary (the chart references
// these Secrets by name from `externalClusters[].sslKey`/`sslCert`/
// `sslRootCert` — see #3254). Returns true when the whole pair-side is
// satisfied (single-region — nothing to sync, vacuously true; OR every
// replica got every Secret), false to REFUSE the flip.
//
// All-or-nothing, matching the gather phase: a missing SOURCE Secret on
// the primary (the primary postgres is still bootstrapping — CNPG mints
// `-replication`/`-ca` only after initdb) or ANY per-replica copy
// failure refuses the entire flip and leaves the gate OFF everywhere
// (safe: empty Ready releases). The #3241 level-trigger + post-handover
// finalisation re-run AutoEstablishClusterMesh and converge once the
// primary's Secrets exist. Every refusal logs loudly AND emits a
// clustermesh-progress warn event, per this file's failure convention.
//
// slots[0] is the primary (regionKeyFromSpec returns "" for idx 0);
// slots[1:] are the replica regions. Each slot's typed clientset was
// built in buildRegionSlots; on the full-success path that gates this
// flip, every slot is reachable.
func (h *Handler) syncCNPGPairReplicaAuthSecrets(ctx context.Context, dep *Deployment, slots []regionSlot) bool {
	if len(slots) < 2 {
		// No replica region — nothing to sync. (AutoEstablishClusterMesh
		// only calls the flip on len(statuses) >= 2, so this is a guard,
		// not the live path.)
		return true
	}
	primary := &slots[0]
	if primary.clientset == nil {
		h.log.Warn("clustermesh: cnpg-pair replica-auth sync: primary clientset nil — refusing flip",
			"id", dep.ID)
		h.emitClusterMeshProgress(dep, "warn",
			"ClusterMesh: cnpg-pair enable refused — primary cluster client unavailable for replica-auth Secret sync; re-run converges")
		return false
	}

	// Read the source Secrets from the primary ONCE. A missing source =
	// the primary postgres has not initialised yet → refuse + converge
	// on a later run.
	sources := make([]*corev1.Secret, 0, len(cnpgPairReplicaAuthSecrets))
	for _, name := range cnpgPairReplicaAuthSecrets {
		getCtx, cancel := context.WithTimeout(ctx, clusterMeshCallTimeout)
		src, err := primary.clientset.CoreV1().Secrets(cnpgPairNamespace).Get(getCtx, name, metav1.GetOptions{})
		cancel()
		if err != nil {
			h.log.Warn("clustermesh: cnpg-pair replica-auth sync: source Secret unavailable on primary — refusing flip (primary postgres likely still bootstrapping)",
				"id", dep.ID, "namespace", cnpgPairNamespace, "secret", name, "err", err)
			h.emitClusterMeshProgress(dep, "warn",
				fmt.Sprintf("ClusterMesh: cnpg-pair enable refused — primary Secret %s/%s not ready (%v); the replica needs it for WAL-stream auth — re-run converges once the primary postgres initialises",
					cnpgPairNamespace, name, err))
			return false
		}
		sources = append(sources, src)
	}

	// Copy every source Secret onto every replica region. Any failure
	// refuses the whole flip (no partial state). A copy that creates or
	// changes a Secret in a replica records the delivery, so the follower
	// heal restarts a release of that region that stalled waiting for it.
	startedAt := time.Now().UTC()
	for i := 1; i < len(slots); i++ {
		replica := &slots[i]
		regionLabel := replica.key
		if regionLabel == "" {
			regionLabel = "secondary"
		}
		if replica.clientset == nil {
			h.log.Warn("clustermesh: cnpg-pair replica-auth sync: replica clientset nil — refusing flip",
				"id", dep.ID, "region", regionLabel)
			h.emitClusterMeshProgress(dep, "warn",
				fmt.Sprintf("ClusterMesh: cnpg-pair enable refused — replica region %q cluster client unavailable for replica-auth Secret sync; re-run converges", regionLabel))
			return false
		}
		for _, src := range sources {
			changed, err := h.copySecretAcrossClusters(ctx, src, replica.clientset, cnpgPairNamespace)
			if changed {
				h.followerDeliveries.Note(dep.ID, replica.key, cnpgPairNamespace+"/"+src.Name, startedAt)
			}
			if err != nil {
				h.log.Warn("clustermesh: cnpg-pair replica-auth sync: copy to replica failed — refusing flip",
					"id", dep.ID, "region", regionLabel, "namespace", cnpgPairNamespace, "secret", src.Name, "err", err)
				h.emitClusterMeshProgress(dep, "warn",
					fmt.Sprintf("ClusterMesh: cnpg-pair enable refused — copying Secret %s/%s to replica region %q failed (%v); re-run converges",
						cnpgPairNamespace, src.Name, regionLabel, err))
				return false
			}
		}
		h.log.Info("clustermesh: cnpg-pair replica-auth Secrets synced to replica region",
			"id", dep.ID, "region", regionLabel, "namespace", cnpgPairNamespace, "secrets", cnpgPairReplicaAuthSecrets)
	}

	h.emitClusterMeshProgress(dep, "info",
		fmt.Sprintf("ClusterMesh: synced cnpg-pair replica-auth Secrets (%s) primary → %d replica region(s) for WAL-stream auth",
			strings.Join(cnpgPairReplicaAuthSecrets, ", "), len(slots)-1))
	return true
}

// syncSharedPGReplicaAuthSecrets copies the primary cluster's CNPG
// replication-auth Secrets for the 3 SHARED data instances
// (sharedPGReplicaAuthSecrets, namespace sharedPGNamespace=shared-data) onto
// EVERY replica region's cluster, so each shared instance's replica-side
// Cluster CR (bp-postgres 0.2.0 split-side, #3571) can authenticate its
// pg_basebackup/WAL stream against its primary. Same contract +
// all-or-nothing semantics as syncCNPGPairReplicaAuthSecrets (the bp-cnpg-pair
// analogue), only the namespace + Secret-name set differ.
//
// Called ONLY when shared-pg is enabled (the caller gates on the primary
// region's SOVEREIGN_ENABLE_SHARED_PG substitute) — when OFF the shared
// instances render empty releases, CNPG never mints these Secrets, and this
// function is never reached, so a non-shared-pg Sovereign's cnpg-pair flip is
// never blocked by absent shared-pg Secrets.
//
// A missing SOURCE Secret on the primary (the shared engine's postgres is
// still bootstrapping — CNPG mints `<instance>-replication`/`-ca` only after
// initdb) or ANY per-replica copy failure refuses the whole flip and leaves
// the gate OFF everywhere (safe: empty Ready releases). The #3241
// level-trigger + post-handover finalisation re-run AutoEstablishClusterMesh
// and converge once the primaries' Secrets exist.
func (h *Handler) syncSharedPGReplicaAuthSecrets(ctx context.Context, dep *Deployment, slots []regionSlot) bool {
	if len(slots) < 2 {
		return true // no replica region — nothing to sync (guard, not live path)
	}
	primary := &slots[0]
	if primary.clientset == nil {
		h.log.Warn("clustermesh: shared-pg replica-auth sync: primary clientset nil — refusing flip",
			"id", dep.ID)
		h.emitClusterMeshProgress(dep, "warn",
			"ClusterMesh: shared-pg cross-region enable refused — primary cluster client unavailable for replica-auth Secret sync; re-run converges")
		return false
	}

	// Read the source Secrets from the primary ONCE. A missing source = the
	// shared engine's postgres has not initialised yet → refuse + converge.
	sources := make([]*corev1.Secret, 0, len(sharedPGReplicaAuthSecrets))
	for _, name := range sharedPGReplicaAuthSecrets {
		getCtx, cancel := context.WithTimeout(ctx, clusterMeshCallTimeout)
		src, err := primary.clientset.CoreV1().Secrets(sharedPGNamespace).Get(getCtx, name, metav1.GetOptions{})
		cancel()
		if err != nil {
			h.log.Warn("clustermesh: shared-pg replica-auth sync: source Secret unavailable on primary — refusing flip (shared engine postgres likely still bootstrapping)",
				"id", dep.ID, "namespace", sharedPGNamespace, "secret", name, "err", err)
			h.emitClusterMeshProgress(dep, "warn",
				fmt.Sprintf("ClusterMesh: shared-pg cross-region enable refused — primary Secret %s/%s not ready (%v); the replica needs it for WAL-stream auth — re-run converges once the shared engine postgres initialises",
					sharedPGNamespace, name, err))
			return false
		}
		sources = append(sources, src)
	}

	// Copy every source Secret onto every replica region. Any failure refuses
	// the whole flip (no partial state). A copy that creates or changes a
	// Secret in a replica records the delivery, as above.
	startedAt := time.Now().UTC()
	for i := 1; i < len(slots); i++ {
		replica := &slots[i]
		regionLabel := replica.key
		if regionLabel == "" {
			regionLabel = "secondary"
		}
		if replica.clientset == nil {
			h.log.Warn("clustermesh: shared-pg replica-auth sync: replica clientset nil — refusing flip",
				"id", dep.ID, "region", regionLabel)
			h.emitClusterMeshProgress(dep, "warn",
				fmt.Sprintf("ClusterMesh: shared-pg cross-region enable refused — replica region %q cluster client unavailable for replica-auth Secret sync; re-run converges", regionLabel))
			return false
		}
		for _, src := range sources {
			changed, err := h.copySecretAcrossClusters(ctx, src, replica.clientset, sharedPGNamespace)
			if changed {
				h.followerDeliveries.Note(dep.ID, replica.key, sharedPGNamespace+"/"+src.Name, startedAt)
			}
			if err != nil {
				h.log.Warn("clustermesh: shared-pg replica-auth sync: copy to replica failed — refusing flip",
					"id", dep.ID, "region", regionLabel, "namespace", sharedPGNamespace, "secret", src.Name, "err", err)
				h.emitClusterMeshProgress(dep, "warn",
					fmt.Sprintf("ClusterMesh: shared-pg cross-region enable refused — copying Secret %s/%s to replica region %q failed (%v); re-run converges",
						sharedPGNamespace, src.Name, regionLabel, err))
				return false
			}
		}
		h.log.Info("clustermesh: shared-pg replica-auth Secrets synced to replica region",
			"id", dep.ID, "region", regionLabel, "namespace", sharedPGNamespace, "secrets", sharedPGReplicaAuthSecrets)
	}

	h.emitClusterMeshProgress(dep, "info",
		fmt.Sprintf("ClusterMesh: synced shared-pg replica-auth Secrets (%s) primary → %d replica region(s) for WAL-stream auth",
			strings.Join(sharedPGReplicaAuthSecrets, ", "), len(slots)-1))
	return true
}

// patchSecondaryCrossRegionHosts re-stamps the cross-region shared-pg WRITE
// host onto every SECONDARY region's bootstrap-kit Kustomization substitute map
// (#4436, Refs #4159). keycloak/gitea/harbor run on every region's control
// plane and dial the write host as a SCALAR (bitnami externalDatabase.host / a
// plain env value — NOT a secretKeyRef, so they cannot pick up the topology-
// aware host the hub Secret carries the way grafana's hostPortKey does). The
// region-local `shared-pg-rw` Service exists ONLY where the primary Cluster runs
// (region-A), so a SECONDARY control plane that dials it gets NXDOMAIN (measured
// live on dep 4635277cae4ffed9 region-B: keycloak-0 CrashLoop `cannot resolve
// host shared-pg-rw…`). The ClusterMesh-global WRITE alias `shared-pg-mesh-rw`
// (bp-postgres publishes it on the primary as a `service.cilium.io/global`
// managed Service + a same-named replica stub) resolves in BOTH regions and
// routes writes to the CURRENT primary — and bp-continuum re-homes the `rw`
// selector on failover, so the host needs no change on promotion.
//
// cloud-init #4159 already renders these keys as `-mesh-rw` on the secondary for
// FRESH provs, but the substitute map is baked at boot and NEVER re-patched, so
// PRE-#4159 (stale) 2-region envs keep the region-local `-rw` host — or omit the
// keycloak key entirely, in which case the slot 09 default `:=shared-pg-rw`
// wins. Re-stamping at the post-mesh gate self-heals those stale envs AND is a
// belt-and-suspenders idempotent no-op on fresh provs (the merge patch only
// fires when a key is missing or still carries the region-local host).
//
// BEST-EFFORT — like crossregion.InputSync
// this NEVER blocks/refuses the cnpg-pair flip: a Get/Patch failure or a region
// whose substitute map already carries `-mesh-rw` is logged/skipped, and the
// #3241/#3583 level-trigger re-run converges it on a later pass. It returns
// nothing precisely so it can never wedge convergence.
//
// Scope guard for the PG-host keys: ONLY secondary regions whose substitute map
// carries SOVEREIGN_ENABLE_SHARED_PG=true. The PRIMARY region keeps its
// region-local `shared-pg-rw` (its `-rw` Service is local and resolves — flipping
// it to `-mesh-rw` would be a needless indirection), and an own-cluster
// (non-shared) Sovereign keeps its per-app `<app>-pg-rw` hosts. Single-region
// (len(slots)<2) is a no-op.
//
// ── #5406: also the cross-region Harbor session/queue/cache store ──────────
// The same "the standby's stateful backing lives in the active region" problem
// applies to Harbor's Redis, which holds the OIDC session (db 0), the
// jobservice work queue (db 1) and the registry blob-descriptor cache (db 2).
// Upstream's `redis.type: internal` default gave EACH region its own redis
// while ONE shared wildcard VIP fans registry.<fqdn> at both regions' envoys,
// so a session minted in one region 401'd in the other on a per-request basis
// (dep 31106b6aa4a7e8e7: region-A users/current 200 + region-B 401 in
// the same second of one page-load). bp-harbor ≥1.2.45 publishes
// `harbor-redis-mesh` as a Cilium ClusterMesh global Service on BOTH regions;
// this gate flips the SECONDARY's upstream redis to `external` pointing at it,
// which both removes the standby's duplicate redis and repoints it (upstream
// ties both behaviours to the one `redis.type` key).
//
// Those two keys are stamped OUTSIDE the shared-pg guard — harbor owns its
// redis in the own-cluster topology too, and the split-session defect is
// identical either way. They are stamped HERE rather than in cloud-init so the
// standby boots with its own local redis and flips to the shared one only once
// ClusterMesh is proven established — no crashloop window against an
// unresolvable mesh alias.
func (h *Handler) patchSecondaryCrossRegionHosts(ctx context.Context, dep *Deployment, slots []regionSlot) {
	if len(slots) < 2 {
		return // single-region — no secondary control plane to patch
	}
	// slots[0] is the primary (regionKeyFromSpec returns "" for idx 0); the
	// region-local `shared-pg-rw` resolves there, so skip it. Patch slots[1:].
	patchedRegions := make([]string, 0, len(slots)-1)
	for i := 1; i < len(slots); i++ {
		s := &slots[i]
		regionLabel := s.key
		if regionLabel == "" {
			regionLabel = fmt.Sprintf("region-%d", i)
		}
		if s.kubeconfigPath == "" {
			h.log.Warn("clustermesh: secondary PG-host patch: region kubeconfig path empty — skipping (best-effort, re-run converges)",
				"id", dep.ID, "region", regionLabel)
			continue
		}
		dyn, err := h.clusterMeshDynamicClient(s.kubeconfigPath)
		if err != nil {
			h.log.Warn("clustermesh: secondary PG-host patch: dynamic client build failed — skipping (best-effort, re-run converges)",
				"id", dep.ID, "region", regionLabel, "err", err)
			continue
		}
		getCtx, cancelGet := context.WithTimeout(ctx, clusterMeshCallTimeout)
		ks, err := dyn.Resource(fluxKustomizationGVR).Namespace(fluxSystemNamespace).
			Get(getCtx, bootstrapKitKustomizationName, metav1.GetOptions{})
		cancelGet()
		if err != nil {
			h.log.Warn("clustermesh: secondary PG-host patch: Get bootstrap-kit Kustomization failed — skipping (best-effort, re-run converges)",
				"id", dep.ID, "region", regionLabel, "err", err)
			continue
		}
		substitute, err := crossregion.KitSubstitutes(ctx, s.clientset, ks, clusterMeshCallTimeout)
		if err != nil {
			h.log.Warn("clustermesh: secondary PG-host patch: bootstrap-kit substitutes unreadable — skipping (best-effort, re-run converges)",
				"id", dep.ID, "region", regionLabel, "err", err)
			continue
		}
		sub := map[string]any{}

		// ── Harbor cross-region session/queue/cache store (#5406) ──────────
		// UNGATED by shared-pg: harbor owns its redis in BOTH the own-cluster
		// and the shared-pg topology, and the split-session defect is the same
		// either way. Only keys that are missing or still carry the region-local
		// value are patched, so this is a true no-op once healed.
		if strings.TrimSpace(substitute[clusterMeshHarborRedisTypeSubstituteKey]) != clusterMeshHarborRedisExternalType {
			sub[clusterMeshHarborRedisTypeSubstituteKey] = clusterMeshHarborRedisExternalType
		}
		if strings.TrimSpace(substitute[clusterMeshHarborRedisAddrSubstituteKey]) != clusterMeshHarborRedisMeshAddr {
			sub[clusterMeshHarborRedisAddrSubstituteKey] = clusterMeshHarborRedisMeshAddr
		}

		// Scope guard: the PG-host keys apply to shared-pg Sovereigns ONLY. An
		// own-cluster install dials per-app hosts (gitea-pg-rw.gitea, …) that
		// resolve locally — never touch those. The harbor-redis keys above are
		// deliberately outside this guard.
		if strings.EqualFold(strings.TrimSpace(substitute[clusterMeshSharedPGSubstituteKey]), "true") {
			// Build the merge patch ONLY for keys that are missing or still carry a
			// region-local (non-`-mesh-rw`) host — so the patch is a true no-op once
			// the map already carries the mesh host (fresh prov / already-healed).
			hostKeys := []string{
				clusterMeshKeycloakPGHostSubstituteKey,
				clusterMeshGiteaPGHostSubstituteKey,
				clusterMeshHarborPGHostSubstituteKey,
			}
			for _, k := range hostKeys {
				if strings.TrimSpace(substitute[k]) != clusterMeshSharedPGMeshRWHost {
					sub[k] = clusterMeshSharedPGMeshRWHost
				}
			}
		} else {
			h.log.Info("clustermesh: secondary cross-region patch: shared-pg not enabled on this region — PG hosts left alone (own-cluster hosts resolve locally); harbor-redis keys still evaluated",
				"id", dep.ID, "region", regionLabel)
		}

		if len(sub) == 0 {
			h.log.Info("clustermesh: secondary cross-region patch: substitute map already carries every cross-region value — no-op",
				"id", dep.ID, "region", regionLabel)
			continue
		}
		stamp := time.Now().UTC().Format(time.RFC3339Nano)
		patch := map[string]any{
			"metadata": map[string]any{
				"annotations": map[string]any{
					fluxReconcileRequestedAtAnnotation: stamp,
				},
			},
			"spec": map[string]any{
				"postBuild": map[string]any{
					"substitute": sub,
				},
			},
		}
		patchBytes, err := json.Marshal(patch)
		if err != nil {
			h.log.Warn("clustermesh: secondary PG-host patch: marshal merge patch failed — skipping (best-effort)",
				"id", dep.ID, "region", regionLabel, "err", err)
			continue
		}
		patchCtx, cancelPatch := context.WithTimeout(ctx, clusterMeshCallTimeout)
		_, patchErr := dyn.Resource(fluxKustomizationGVR).Namespace(fluxSystemNamespace).
			Patch(patchCtx, bootstrapKitKustomizationName, types.MergePatchType, patchBytes, metav1.PatchOptions{})
		cancelPatch()
		if patchErr != nil {
			h.log.Warn("clustermesh: secondary PG-host patch: Patch bootstrap-kit Kustomization failed — skipping (best-effort, re-run converges)",
				"id", dep.ID, "region", regionLabel, "err", patchErr)
			continue
		}
		keys := make([]string, 0, len(sub))
		for k := range sub {
			keys = append(keys, k)
		}
		h.log.Info("clustermesh: secondary cross-region patch: stamped shared-pg-mesh-rw WRITE host (keycloak/gitea/harbor DB, #4436) and/or the harbor-redis-mesh session store (#5406) onto the secondary region's bootstrap-kit Kustomization",
			"id", dep.ID, "region", regionLabel, "keys", keys, "pgHost", clusterMeshSharedPGMeshRWHost, "harborRedisAddr", clusterMeshHarborRedisMeshAddr, "requestedAt", stamp)
		patchedRegions = append(patchedRegions, regionLabel)
	}
	if len(patchedRegions) > 0 {
		h.emitClusterMeshProgress(dep, "info",
			fmt.Sprintf("ClusterMesh: flipped keycloak/gitea/harbor cross-region DB write host to %s and harbor's session/queue/cache store to %s on %d secondary region(s) (%s) — region-local shared-pg-rw NXDOMAINs the replica region (#4436) and a region-local harbor redis splits every Harbor login (#5406)",
				clusterMeshSharedPGMeshRWHost, clusterMeshHarborRedisMeshAddr, len(patchedRegions), strings.Join(patchedRegions, ", ")))
	}
}

// copySecretAcrossClusters create-or-updates a copy of src into the dst
// cluster under the given namespace, keeping src's name. Server-side and
// owner-scoped metadata (resourceVersion / UID / ownerReferences /
// managedFields / creationTimestamp / generation / selfLink) are
// stripped so the object is admissible on the destination; Data, Type,
// Labels, and (non-Kustomize) Annotations carry over. Idempotent: a
// re-run refreshes the destination's Data/Type from the current source
// bytes (which is what makes the #3241 level-trigger / #3583 steady-state
// re-run heal the copy). When the destination already matches the source
// (the common steady-state pass — nothing drifted) the Update is SKIPPED
// (#3583), so a heal pass is a cheap Get+compare that writes only on
// drift. The destination namespace is assumed to exist (slot 16b ships
// the `cnpg` Namespace unconditionally on every region).
//
// Returns changed=true ONLY when the destination bytes were actually
// written — a Create (the copy didn't exist) or an Update (the copy
// drifted). A steady-state match returns changed=false so a caller can
// gate a downstream side-effect (e.g. crossregion.InputSync's per-region
// change report) STRICTLY on a real change and never thrash on the level-trigger re-run.
// CLD-168: an existing destination a leave guard reports true for is not
// written (crossregion.ApplyGuardedCopy); the error is then
// crossregion.ErrOwnedByExternalSecret.
func (h *Handler) copySecretAcrossClusters(ctx context.Context, src *corev1.Secret, dst kubernetes.Interface, namespace string, leave ...func(*corev1.Secret) bool) (bool, error) {
	if src == nil {
		return false, fmt.Errorf("source Secret is nil")
	}
	desired := crossregion.CopyOf(src, namespace)
	callCtx, cancel := context.WithTimeout(ctx, clusterMeshCallTimeout)
	defer cancel()
	existing, err := dst.CoreV1().Secrets(namespace).Get(callCtx, src.Name, metav1.GetOptions{})
	if err != nil {
		if !apierrors.IsNotFound(err) {
			return false, fmt.Errorf("Get Secret %s/%s on replica: %w", namespace, src.Name, err)
		}
		if _, createErr := dst.CoreV1().Secrets(namespace).Create(callCtx, desired, metav1.CreateOptions{}); createErr != nil {
			if apierrors.IsAlreadyExists(createErr) {
				// Lost a race with another writer — fall through to update.
				return h.updateCopiedSecret(callCtx, desired, dst, namespace, leave...)
			}
			return false, fmt.Errorf("Create Secret %s/%s on replica: %w", namespace, src.Name, createErr)
		}
		return true, nil
	}
	// #3583: the destination already exists. On the common steady-state pass
	// the bytes match (nothing drifted) — skip the Update entirely so the
	// heal phase stays a cheap Get+compare and only writes when it is
	// genuinely re-healing. An Update on every pass would churn
	// resourceVersions for no reason and add needless apiserver load.
	// Update in place, orphaned: an owned copy is written too (#7922, crossregion.ApplyCopy).
	write, changed, left := crossregion.ApplyGuardedCopy(existing, desired, leave...)
	if left {
		return false, crossregion.ErrOwnedByExternalSecret
	}
	if !write {
		return false, nil
	}
	if _, updErr := dst.CoreV1().Secrets(namespace).Update(callCtx, existing, metav1.UpdateOptions{}); updErr != nil {
		return false, fmt.Errorf("Update Secret %s/%s on replica: %w", namespace, src.Name, updErr)
	}
	return changed, nil
}

// updateCopiedSecret is the create-raced-update fallback for
// copySecretAcrossClusters: re-Get to pick up the live resourceVersion,
// then Update with the desired Data/Type/Labels/Annotations. Returns
// changed=true only when it actually writes (matches copySecretAcrossClusters'
// contract so the race path never spuriously reports a change), and the
// copy's leave guards judge what the racing creator wrote (CLD-168).
func (h *Handler) updateCopiedSecret(ctx context.Context, desired *corev1.Secret, dst kubernetes.Interface, namespace string, leave ...func(*corev1.Secret) bool) (bool, error) {
	existing, err := dst.CoreV1().Secrets(namespace).Get(ctx, desired.Name, metav1.GetOptions{})
	if err != nil {
		return false, fmt.Errorf("Get Secret %s/%s on replica (race fallback): %w", namespace, desired.Name, err)
	}
	// #3583: the racing creator may have already written the desired bytes —
	// skip the redundant Update if so, unless it left the copy owned (#7922).
	write, changed, left := crossregion.ApplyGuardedCopy(existing, desired, leave...)
	if left {
		return false, crossregion.ErrOwnedByExternalSecret
	}
	if !write {
		return false, nil
	}
	if _, updErr := dst.CoreV1().Secrets(namespace).Update(ctx, existing, metav1.UpdateOptions{}); updErr != nil {
		return false, fmt.Errorf("Update Secret %s/%s on replica (race fallback): %w", namespace, desired.Name, updErr)
	}
	return changed, nil
}

// clusterMeshDynamicClient builds a dynamic.Interface for the cluster
// behind the given kubeconfig path, honouring the test-only factory
// override the same way buildRegionSlots does for typed clients.
func (h *Handler) clusterMeshDynamicClient(kubeconfigPath string) (dynamic.Interface, error) {
	if factory := loadClusterMeshTestDynamicClientFactory(); factory != nil {
		if d, ok := factory(kubeconfigPath); ok {
			return d, nil
		}
	}
	raw, err := os.ReadFile(kubeconfigPath)
	if err != nil {
		return nil, fmt.Errorf("read kubeconfig %q: %w", kubeconfigPath, err)
	}
	return helmwatch.NewDynamicClientFromKubeconfig(string(raw))
}

// buildRegionSlots gathers per-region clients + identity. The primary
// kubeconfig path is `<kubeconfigsDir>/<id>.yaml`; each secondary is
// `<kubeconfigsDir>/<id>-<region>.yaml`. The first non-empty region in
// dep.Request.Regions is treated as the primary.
//
// Regions whose kubeconfig is missing on disk are returned as
// already-failed slots so the per-peer status surfaces the gap.
func (h *Handler) buildRegionSlots(
	dep *Deployment,
	regions []provisioner.RegionSpec,
	primaryKubeconfigPath string,
	secondaryPaths map[string]string,
) []regionSlot {
	out := make([]regionSlot, 0, len(regions))

	// Index secondaries by the cloud region string (e.g. "hel1") and by
	// the suffixed key (e.g. "hel1-2") so we tolerate either form on
	// disk. spawnSecondaryRegionWatchers writes by the suffixed key.
	pickPath := func(key, cloudRegion string) string {
		if p, ok := secondaryPaths[key]; ok && p != "" {
			return p
		}
		if p, ok := secondaryPaths[cloudRegion]; ok && p != "" {
			return p
		}
		if h.kubeconfigsDir == "" {
			return ""
		}
		// Best-effort filesystem fallback: <dir>/<id>-<key>.yaml.
		candidate := filepath.Join(h.kubeconfigsDir, dep.ID+"-"+key+".yaml")
		if _, err := os.Stat(candidate); err == nil {
			return candidate
		}
		return ""
	}

	// Cilium cluster IDs are deterministic: primary gets the derived id,
	// each secondary gets primary+1, primary+2, … (matching infra
	// /hetzner/main.tf's allocation). When dep.Request.ClusterMeshID is
	// unset (operator submitted the canonical multi-region body without
	// pinning IDs), derive via the same hash main.tf uses so the
	// orchestrator + tofu + cilium-config agree byte-identically.
	// Caught on t125 (2026-05-16): primaryID stayed 0 → every peer's
	// clusterName fell back to dep.Request.ClusterMeshName which was
	// also empty → empty-string key in cilium-clustermesh Secret →
	// "Invalid value" Create rejection.
	primaryID := provisioner.DeriveClusterMeshID(dep.Request)

	// Derive primary mesh name once for consistent secondary suffixing.
	// Same trio of fallbacks as the per-region loop below, but lifted
	// out so secondaries don't re-derive on every iteration.
	primaryMeshName := strings.TrimSpace(dep.Request.ClusterMeshName)
	if primaryMeshName == "" {
		primaryMeshName = provisioner.DeriveClusterMeshName(dep.Request)
	}

	// pickPrimaryPath mirrors pickPath's filesystem fallback for the
	// PRIMARY slot. dep.Result.KubeconfigPath (the passed-in
	// primaryKubeconfigPath) is empty when catalyst-api restarted /
	// deploy-bot rolled and dep.Result wasn't re-hydrated — the exact
	// (#3241) failure on one Sovereign: the primary mesh slot (cluster=primaryMeshName)
	// got an empty path → "kubeconfig path empty" → the secondary never
	// peered with the primary → fullyMeshed=0 → SOVEREIGN_ENABLE_CNPG_PAIR
	// stayed OFF (blocks north-star row 1 region-kill). The secondaries
	// already survive this via pickPath's filesystem fallback; the primary
	// had none. The primary kubeconfig IS on the PVC at the deterministic
	// `<kubeconfigsDir>/<id>.yaml` (the jobs informer +
	// verify-sovereign-convergence.sh both read it there), so fall back to
	// it — guarded by h.kubeconfigsDir != "" + os.Stat, identical to the
	// secondary candidate's guard — even if dep.Result is nil/empty.
	pickPrimaryPath := func() string {
		if primaryKubeconfigPath != "" {
			return primaryKubeconfigPath
		}
		if h.kubeconfigsDir == "" {
			return ""
		}
		// Best-effort filesystem fallback: <dir>/<id>.yaml.
		candidate := filepath.Join(h.kubeconfigsDir, dep.ID+".yaml")
		if _, err := os.Stat(candidate); err == nil {
			return candidate
		}
		return ""
	}

	for idx, rs := range regions {
		key := regionKeyFromSpec(rs, idx)
		isPrimary := idx == 0
		kc := ""
		if isPrimary {
			kc = pickPrimaryPath()
		} else {
			kc = pickPath(key, rs.CloudRegion)
		}

		clusterName := strings.TrimSpace(rs.ClusterMeshName)
		if clusterName == "" {
			if isPrimary {
				clusterName = primaryMeshName
			} else {
				// Match tofu's `secondary_region_cluster_mesh_name`
				// local exactly: `<sovereign-stem>-<region-stem-no-digits>`
				// (e.g. `t129-nbg`). Tofu sets the SECONDARY's
				// cilium-config cluster.name to this value via
				// CLUSTER_MESH_NAME envsubst; the orchestrator MUST
				// use the same string as the peer-name key in
				// `cilium-clustermesh` so the agent's
				// `cilium/cluster-config/v1/<peer-name>` etcd query
				// hits an existing key. Caught on t129 (2026-05-16):
				// orchestrator used `<primary>-<region-key>` (e.g.
				// `t129-mesh-nbg1-1`) but actual cluster.name was
				// `t129-nbg` → agent got
				// `failed to retrieve cluster configuration: not found`.
				clusterName = provisioner.DeriveSecondaryClusterMeshName(dep.Request, rs)
			}
		}

		slot := regionSlot{
			key:            key,
			kubeconfigPath: kc,
			clusterName:    clusterName,
		}
		if isPrimary {
			slot.clusterID = primaryID
		} else if primaryID != 0 {
			slot.clusterID = primaryID + idx
		}

		if kc == "" {
			slot.err = fmt.Errorf("kubeconfig path empty (cloud-init may not have posted back yet)")
			out = append(out, slot)
			continue
		}

		// Test-only short-circuit: if a factory override is wired,
		// route the path through it. Production override is nil; the
		// fall-through reads the file and calls helmwatch.
		if factory := loadClusterMeshTestClientFactory(); factory != nil {
			if c, ok := factory(kc); ok {
				slot.clientset = c
				out = append(out, slot)
				continue
			}
		}
		raw, err := os.ReadFile(kc)
		if err != nil {
			slot.err = fmt.Errorf("read kubeconfig %q: %w", kc, err)
			out = append(out, slot)
			continue
		}
		client, err := helmwatch.NewKubernetesClientFromKubeconfig(string(raw))
		if err != nil {
			slot.err = fmt.Errorf("build client from kubeconfig: %w", err)
			out = append(out, slot)
			continue
		}
		slot.clientset = client
		out = append(out, slot)
	}
	return out
}

// regionKeyFromSpec returns the per-region key string used to disambiguate
// kubeconfig filenames + secondaryWatchers / secondaryKubeconfigPaths
// map keys. The primary region (idx 0) returns "" so its kubeconfig
// path stays `<dir>/<id>.yaml`.
func regionKeyFromSpec(rs provisioner.RegionSpec, idx int) string {
	if idx == 0 {
		return ""
	}
	// Convention used by tofu's `secondary_regions = { for i, r in
	// var.regions : "${r.cloudRegion}-${i}" => r if i > 0 }` AND by
	// PutKubeconfig (?region=<k>) AND by spawnSecondaryRegionWatchers
	// (scan of `<id>-<rest>.yaml`): the suffix is the ORIGINAL spec
	// index `i`, NOT `i+1`. With 3 regions (idx 0=primary, idx 1, idx 2)
	// the secondary keys are `<region>-1` and `<region>-2` respectively.
	// The prior `idx+1` here returned `<region>-2`/`<region>-3` and
	// missed the kubeconfigs cloud-init had stored under `-1`/`-2`,
	// silently producing empty peer entries and `fullyMeshed=0` —
	// caught on t124 (2026-05-16).
	return fmt.Sprintf("%s-%d", rs.CloudRegion, idx)
}

// countFullyMeshedRegions returns how many regions in the status
// summary reached the fully-meshed state (every peer Connected —
// AutoEstablishClusterMesh stamps ReadyAt exactly then). The
// runAutoEstablishClusterMesh reconcile loop uses this as its
// level-trigger condition (#3241): retry until the count equals the
// region total.
func countFullyMeshedRegions(statuses []ClusterMeshStatus) int {
	n := 0
	for _, st := range statuses {
		if !st.ReadyAt.IsZero() {
			n++
		}
	}
	return n
}

// resolvePrimaryKubeconfigPath resolves a deployment's primary kubeconfig
// path with the same CONVENTIONAL fallback #3153 added for the Phase-1
// resume (shouldResumePhase1 in deployments.go): Result.KubeconfigPath
// carries json `omitempty` and is lost when a mothership roll persists a
// rehydrated record before PutKubeconfig stamped it — but the kubeconfig
// FILE itself always survives on the PVC at `<kubeconfigsDir>/<id>.yaml`.
//
// Returns the resolved, stat-readable path and true. READ-ONLY with respect
// to dep.Result by design: it must NOT stamp the resolved path back onto
// dep.Result.KubeconfigPath. A write here from the mesh-reconcile
// goroutine (markPhase1Done → runAutoEstablishClusterMesh) races every
// reader of the Result; it raced the JSON of State() when State() handed
// out the live *Result (caught by -race in
// TestGetDeploymentEvents_ReturnsComponentEventsInBuffer). Callers that
// need the path persisted (shouldResumePhase1's startup-only resume)
// stamp it themselves under dep.mu; the mesh path threads the returned
// value into buildRegionSlots explicitly. The stat guard matches #3153
// exactly: a record whose file was genuinely lost across the restart
// (PVC unmount / wipe race) or whose kubeconfigsDir is unset returns
// ("", false) so the caller can warn-and-skip rather than spin a retry
// budget against a phantom path.
//
// #5131 — chroot self-materialize. On the in-cluster (chroot) Sovereign the
// mothership never posts the PRIMARY (local region-a) kubeconfig — only
// SECONDARY kubeconfigs arrive via POST /api/v1/sovereign/secondary-kubeconfig
// at handover — so the conventional file is absent and the os.Stat above
// missed forever, permanently skipping the ClusterMesh startup reconcile on a
// perfectly healthy 2-region Sovereign. When the primary file is absent AND
// we are the chroot that owns dep, materialize it from the in-cluster
// ServiceAccount (a NO-NETWORK build — see materializeChrootPrimaryKubeconfig)
// and re-stat. This is still dep.Result-write-free (it writes a FILE, not the
// record), so the -race contract above holds. Best-effort: a materialize
// failure keeps the honest ("", false) miss.
func (h *Handler) resolvePrimaryKubeconfigPath(dep *Deployment) (string, bool) {
	dep.mu.Lock()
	kubeconfigPath := ""
	if dep.Result != nil {
		kubeconfigPath = dep.Result.KubeconfigPath
	}
	dep.mu.Unlock()
	// The conventional PVC path is the deterministic materialize target: the
	// mothership's PutKubeconfig stamps this exact string, so on a chroot the
	// recorded field (when present) already equals it.
	conventional := ""
	if h.kubeconfigsDir != "" {
		conventional = filepath.Join(h.kubeconfigsDir, dep.ID+".yaml")
	}
	if kubeconfigPath == "" {
		kubeconfigPath = conventional
	}
	if kubeconfigPath == "" {
		return "", false
	}
	if _, err := os.Stat(kubeconfigPath); err == nil {
		return kubeconfigPath, true
	}
	// Primary file absent. On the chroot that owns dep, synthesize the local
	// cluster's kubeconfig from the in-cluster ServiceAccount and re-stat.
	if conventional != "" && h.materializeChrootPrimaryKubeconfig(dep, conventional) {
		if _, err := os.Stat(conventional); err == nil {
			return conventional, true
		}
	}
	return "", false
}

// shouldStartupClusterMeshReconcile reports whether a rehydrated
// deployment needs the level-triggered ClusterMesh reconcile loop
// kicked at catalyst-api startup (#3241): status=ready AND >1 region
// AND the primary kubeconfig file still readable on the PVC. This is
// what heals a Sovereign in the shape of dep c986326a77d391d4 zero-touch on the next
// mothership roll — Phase 1 terminated long ago, so nothing else ever
// re-fires the establish, and a partially-meshed cluster would
// otherwise stay partial until handover.
//
// The kubeconfig path is resolved with the #3153 conventional fallback
// (resolvePrimaryKubeconfigPath): a record restored from the PVC loses
// the `omitempty` Result.KubeconfigPath FIELD, but the kubeconfig FILE
// survives at `<kubeconfigsDir>/<id>.yaml` — without this fallback an
// affected Sovereign (shaped like dep c986326a77d391d4) would warn "primary kubeconfig path empty" and
// skip the mesh reconcile forever. The guard stays warn-and-skip, not
// fail: a record whose file was genuinely lost across the restart (PVC
// unmount / wipe race) returns false rather than spinning the whole
// retry budget. Fully-meshed deployments pass this check too — the
// loop's first attempt is a cheap idempotent re-run that confirms full
// mesh and exits.
func (h *Handler) shouldStartupClusterMeshReconcile(dep *Deployment) bool {
	if !h.clusterMeshReconcileStatusGate(dep) {
		return false
	}
	if _, ok := h.resolvePrimaryKubeconfigPath(dep); !ok {
		dep.mu.Lock()
		regionCount := len(dep.Request.Regions)
		dep.mu.Unlock()
		h.log.Warn("clustermesh: startup reconcile skipped — primary kubeconfig unresolved on ready multi-region deployment",
			"id", dep.ID,
			"regions", regionCount,
		)
		return false
	}
	return true
}

// clusterMeshReconcileStatusGate reports whether a rehydrated deployment's
// status + region count make it a candidate for the startup ClusterMesh
// reconcile — the STATUS/REGION half of shouldStartupClusterMeshReconcile,
// factored out for #4811 so restoreFromStore can tell "not a mesh candidate at
// all" (single-region, hard-failed) apart from "mesh candidate whose primary
// kubeconfig was merely UNRESOLVED at restore". The latter is a TRANSIENT
// condition — the kubeconfig FILE is on the PVC but the k8scache dir-load had
// not finished when restoreFromStore ran, so os.Stat missed it — and must be
// RETRIED (retryStartupClusterMeshReconcile) rather than skipped forever, which
// is exactly the bug that left region-b ClusterMesh 0/1 across every OOM
// restart.
//
// ready, OR failed-by-TIMEOUT (#3285, one Sovereign): a timeout record's cluster keeps
// converging under Flux — abandoning its mesh forever contradicted the
// never-wipe-a-timeout doctrine.
//
// #6040 also accepts failed+OutcomeFailed on a MULTI-REGION record — the
// component-census signature (dep a0077ba47e3720e5). OutcomeFailed means
// Phase 1 RAN and WATCHED components to a terminal census, which is only
// possible when both regions' apiservers answered throughout; it is a statement
// about HelmReleases, not about reachability. On that deployment exactly ONE of 67
// components failed — self-sovereign-cutover, DORMANT by design, failed solely
// because its Helm release Secret exceeded the 1 MiB object ceiling (#6004) —
// and that single row excluded the deployment from every mesh path, so
// `cilium-dbg troubleshoot clustermesh` reported "Found 0 cluster
// configurations" in BOTH regions 4h after a fully-materialised 2-region prov.
// The secondary's bp-catalyst-edge-routes Services select zero local Pods BY
// DESIGN and reach region-a only through the mesh, so an unmeshed secondary
// turns every gateway ELB member in region-b into a "no healthy upstream" 503:
// 12 of 24 fresh TCP connections failed on every hostname measured. This is the
// same correction #6015 made one branch up in markPhase1Done for the
// secondary-kubeconfig producer — a HelmRelease census must not decide whether
// a Sovereign is allowed to mesh its own peer region. The establish loop is
// idempotent, so an already-meshed record's first attempt confirms + exits.
//
// Outcomes that genuinely mean the cluster is NOT usable stay excluded and are
// pinned by the vacuity arms of TestClusterMeshReconcileStatusGate_
// ComponentCensusFailure6040: OutcomeFluxNotReconciling, the kubeconfig-missing
// and #3971 storage-downgrade reasons, and the EMPTY outcome of a record that
// never reached Phase 1 at all (a tofu-stage failure has no clusters to mesh).
//
// #5253 also accepts failed+OutcomeReady — the pre-#5253 console-downgrade
// signature (one Sovereign): the PRIMARY fully converged (OutcomeReady is granted only
// when every primary HelmRelease installed — the primary-converged proof) but
// the #4706 console-reachability gate latched the record "failed", which
// structurally excluded it from every mesh path, leaving the cross-region
// topology permanently inert (no mesh → no CNPG-pair flip → the replication
// Secrets are never copied). Under the current markPhase1Done a console-degraded record stays
// "ready" (surface-not-gate), so this arm matches only records PERSISTED by
// older builds — a catalyst-api restart now re-establishes their mesh instead
// of abandoning it. The establish loop is idempotent, so an already-meshed
// record's first attempt confirms + exits. Genuine failures still can't slip
// in: every other failed shape carries a non-OutcomeReady Phase1Outcome
// (kubeconfig-missing, flux-not-reconciling, OutcomeFailed, timeout, the
// #3971 storage downgrade stamps ReasonDefaultStorageClassEphemeral).
func (h *Handler) clusterMeshReconcileStatusGate(dep *Deployment) bool {
	dep.mu.Lock()
	status := dep.Status
	regionCount := len(dep.Request.Regions)
	outcome := ""
	if dep.Result != nil {
		outcome = dep.Result.Phase1Outcome
	}
	dep.mu.Unlock()
	rescuableTimeout := status == "failed" && outcome == helmwatch.OutcomeTimeout
	rescuableConsoleDowngrade := status == "failed" && outcome == helmwatch.OutcomeReady
	// #6040 — the component-census arm. See the doc comment above.
	rescuableComponentCensus := status == "failed" && outcome == helmwatch.OutcomeFailed
	if (status != "ready" && !rescuableTimeout && !rescuableConsoleDowngrade && !rescuableComponentCensus) || regionCount < 2 {
		return false
	}
	return true
}

// clusterMeshLoopMayContinue reports whether the establish/heal goroutines may
// keep running for a deployment in this lifecycle status (#6040).
//
// Widening clusterMeshReconcileStatusGate alone would have been a HALF-LANDED
// fix. Three separate places re-read dep.Status and stop the work, and two of
// them live INSIDE the loops rather than at the entry:
//
//	runAutoEstablishClusterMesh    stops the bounded retry loop  (phase1_watch.go)
//	runClusterMeshSteadyStateHeal  stops the unbounded heal loop (phase1_watch.go)
//
// Both previously tested `status != "ready"`, so a record admitted by the
// widened entry gate would still have abandoned the mesh after a single
// attempt — converging zero times on the shape of dep a0077ba47e3720e5.
//
// What those checks EXIST for is the wipe: once a deployment is wiping/wiped
// the kubeconfigs are gone or going, and hurling establish attempts at a
// tearing-down cluster is pointless and noisy. That invariant is preserved
// exactly — only the terminal Phase-1 statuses whose clusters are still
// standing are admitted. Everything pre-terminal (queued / provisioning /
// tofu-applying / phase1-watching) stays out too: the establish is a
// post-Phase-1 producer and its own entry gates own that ordering.
func clusterMeshLoopMayContinue(status string) bool {
	switch status {
	case "ready", "failed", "partial-failure", statusEveryRegionGate:
		return true
	default:
		return false
	}
}

// The names of the parent's standing loops in h.loops (SOV-340).
const (
	loopClusterMesh             = "clustermesh"
	loopClusterMeshStartupRetry = "clustermesh-startup-retry"
)

// standingLoops returns the names of the loops this process runs now for
// deployment id, sorted; empty when none runs. It is the one list a reader
// asks (SOV-340).
func (h *Handler) standingLoops(id string) []string {
	return h.loops.Standing(id)
}

// parentLoopPass says what loop does at its next pass for dep (SOV-340). On
// the Sovereign itself (chrootServesDeployment) the loops are its own and run
// on. On the parent it reads THAT Sovereign's hand-over state: handed over
// ends the loop, not handed over runs the pass, not known dials nothing and
// reads again at the next pass (lifecycle.NextPass logs the end or the skip).
func (h *Handler) parentLoopPass(dep *Deployment, loop string) lifecycle.Pass {
	if h.chrootServesDeployment(dep) {
		return lifecycle.PassRun
	}
	dep.mu.Lock()
	state := lifecycle.ReadHandover(dep.Result)
	dep.mu.Unlock()
	return lifecycle.NextPass(h.log, dep.ID, loop, state)
}

// retryStartupClusterMeshReconcile is the #4811 bounded self-heal for the
// TRANSIENT "primary kubeconfig unresolved at restore" race. restoreFromStore
// runs inside New(), sometimes milliseconds BEFORE the k8scache "loaded cluster
// from kubeconfigs dir" step writes the primary kubeconfig file to the PVC — so
// shouldStartupClusterMeshReconcile's resolvePrimaryKubeconfigPath os.Stat
// misses the file and the gate returns false. The old code dropped the mesh
// reconcile on the floor (a one-shot else-if), so the mesh loop — which
// carries the steady-state Secret copies and the mesh read — never started,
// and every OOM restart re-lost the same race.
//
// This goroutine re-evaluates shouldStartupClusterMeshReconcile(dep) on
// clusterMeshStartupRetryInterval and launches runAutoEstablishClusterMesh the
// FIRST time it passes, then returns (the establish loop owns convergence +
// steady-state from there; h.loops makes any double-start a no-op). On the
// parent it ends at the Sovereign's hand-over and launches nothing while that
// state is not known (SOV-340, parentLoopPass). It stops when the deployment
// leaves the ready/rescuable-timeout status gate (a wipe landed mid-wait — the
// kubeconfigs are gone).
//
// #5131 — the retry is LEVEL-triggered: it no longer gives up after a fixed
// budget with "next trigger is a catalyst-api restart". A ready multi-region
// Sovereign whose primary kubeconfig is momentarily unresolved (the #4811
// dir-load race) OR structurally unresolved until materialized (the #5131
// chroot case, where the mothership never posts the local region's kubeconfig)
// keeps re-checking until it resolves and self-heals without a pod restart. The
// only terminal edges are "resolved → launch establish" and "no longer a mesh
// candidate → stop"; the budget field is repurposed as a heartbeat-log cadence.
func (h *Handler) retryStartupClusterMeshReconcile(dep *Deployment) {
	wake, started := h.loops.Start(dep.ID, loopClusterMeshStartupRetry)
	if !started {
		return
	}
	defer h.loops.Stop(dep.ID, loopClusterMeshStartupRetry)
	defer func() {
		if r := recover(); r != nil {
			h.log.Error("clustermesh: startup reconcile retry panic recovered",
				"id", dep.ID,
				"panic", r,
			)
		}
	}()

	interval := h.clusterMeshStartupRetryInterval
	if interval <= 0 {
		interval = clusterMeshStartupRetryIntervalDefault
	}
	// #5131 — the retry is LEVEL-triggered, not a one-shot budget. It
	// re-evaluates the gate every `interval` and returns ONLY on a terminal
	// edge: the deployment leaving the ready/rescuable-timeout candidate set (a
	// wipe removed the kubeconfigs → nothing left to mesh), or the establish
	// loop launching. It NEVER gives up "until a catalyst-api restart" — a
	// transient miss (or, the #5131 chroot case, a primary kubeconfig that must
	// first be materialized from the in-cluster ServiceAccount) self-heals
	// without a pod restart. `clusterMeshStartupRetryBudget` is repurposed as
	// the heartbeat cadence: how often an unresolved-but-still-candidate
	// deployment re-logs that it is still waiting, so the level-triggered spin
	// stays observable without logging on every interval.
	heartbeat := h.clusterMeshStartupRetryBudget
	if heartbeat <= 0 {
		heartbeat = clusterMeshStartupRetryBudgetDefault
	}

	// A background context: lifecycle.Wait here only paces the loop by `interval`.
	// The stop condition is the candidate gate below, never a deadline — that
	// is what makes the retry level-triggered rather than restart-gated.
	ctx := context.Background()

	h.log.Info("clustermesh: startup reconcile deferred — primary kubeconfig unresolved at restore; retrying (level-triggered) until it resolves or the deployment leaves the mesh-candidate set",
		"id", dep.ID,
		"interval", interval,
		"heartbeat", heartbeat,
	)

	lastHeartbeat := time.Now()
	for attempt := 1; ; attempt++ {
		// Stop the moment the deployment stops being a mesh candidate — a wipe
		// mid-wait removes the kubeconfigs, so there is nothing left to mesh.
		if !h.clusterMeshReconcileStatusGate(dep) {
			h.log.Info("clustermesh: startup reconcile retry stopped — deployment no longer a ready multi-region mesh candidate",
				"id", dep.ID,
				"attempt", attempt,
			)
			return
		}
		switch h.parentLoopPass(dep, loopClusterMeshStartupRetry) {
		case lifecycle.PassEnd:
			return
		case lifecycle.PassSkip:
			_ = lifecycle.Wait(ctx, interval, wake)
			continue
		}
		if h.shouldStartupClusterMeshReconcile(dep) {
			h.log.Info("clustermesh: startup reconcile primary kubeconfig resolved — launching establish loop",
				"id", dep.ID,
				"attempt", attempt,
			)
			go h.runAutoEstablishClusterMesh(dep)
			return
		}
		if time.Since(lastHeartbeat) >= heartbeat {
			h.log.Warn("clustermesh: startup reconcile still waiting — primary kubeconfig unresolved; retrying on a level basis (no restart required)",
				"id", dep.ID,
				"attempts", attempt,
			)
			lastHeartbeat = time.Now()
		}
		_ = lifecycle.Wait(ctx, interval, wake)
	}
}

// emitClusterMeshProgress pushes a typed SSE event onto the deployment
// event bus so the canvas can render per-peer progress in real time.
// Phase is hardcoded to clusterMeshPhase ("clustermesh-progress") so
// the canvas reducer can filter on it.
func (h *Handler) emitClusterMeshProgress(dep *Deployment, level, msg string) {
	h.emitWatchEvent(dep, provisioner.Event{
		Time:    time.Now().UTC().Format(time.RFC3339),
		Phase:   clusterMeshPhase,
		Level:   level,
		Message: msg,
	})
}

// ── small helpers ───────────────────────────────────────────────────

// sleepCtx is context.Sleep — interruptible sleep. Returns ctx.Err()
// if the context is cancelled before the duration elapses.
func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
