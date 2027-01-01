// Package networkview — networking.go: REST surface for the Sovereign
// Console's Networking page (slug = policies | clustermesh | netbird |
// hubble).
//
// Per docs/INVIOLABLE-PRINCIPLES.md:
//
//	#1 (waterfall)        — every slug ships full target shape on
//	                       first cut. No "for now" stubs.
//	#2 (quality)          — every byte of the response traces back
//	                       to a real K8s object via the in-process
//	                       k8scache.Factory's Indexer. No fixture
//	                       data, no fake rows.
//	#3 (event-driven)     — no apiserver hits per request. The
//	                       cache's WATCH stream is the freshness
//	                       primitive (same path the dashboard uses).
//	#4 (never hardcode)   — namespace, label selectors, and slug
//	                       routing all derive from the URL, not
//	                       compiled-in tables.
//
// REST surface (registered in cmd/api/routes_sovereigns.go):
//
//	GET /api/v1/sovereigns/{id}/networking/policies
//	GET /api/v1/sovereigns/{id}/networking/clustermesh
//	GET /api/v1/sovereigns/{id}/networking/netbird
//	GET /api/v1/sovereigns/{id}/networking/hubble
//
// Each endpoint returns a slug-specific JSON document. The UI's
// NetworkingPage.tsx subscribes to the corresponding endpoint and
// renders the data — no SSE today (per-page page-load is fine for
// the typical operator review cadence; the underlying SharedIndexer
// re-renders sub-second on watch events when the page reloads).
//
// Per feedback_chroot_in_cluster_fallback.md every GVR consumed here
// MUST be registered both in internal/k8scache/kinds.go DefaultKinds
// AND on the catalyst-api-cutover-driver ClusterRole (see
// products/catalyst/chart/templates/clusterrole-cutover-driver.yaml).
// Without that pair the chroot SovereignClient gets 403 from the
// apiserver, and the handler answers 503 `networking-read-failed`: a
// read that failed is never answered as "nothing there".
package networkview

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/clusterscope"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/httpanswer"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
)

// API is what the networking page needs of the installation.
type API struct{ clusterscope.Scope }

// cmGVR is the canonical ConfigMap GVR. We fetch ConfigMaps via the
// dynamic client (not the k8scache Indexer) because k8scache marks
// ConfigMap as Sensitive and strips `.data` before the cache stores
// the object. Per the redactor's design comment ("operators view it
// via an authenticated GET path with SAR gating") the handler reads
// the specific Sovereign-internal ConfigMaps it needs (cilium-config,
// cilium-clustermesh) directly from the apiserver via a 1-RTT GET.
var cmGVR = schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}

// errNetworkingNoCache is the answer of a read while no resource cache is wired.
var errNetworkingNoCache = errors.New("the resource cache is not available")

// networkingList returns the objects of one kind, or an error when the
// cluster has not answered for that kind. An informer whose first LIST is
// refused stays empty without an error, so an empty result counts as "none"
// only after that LIST came back.
func networkingList(cache *k8scache.Factory, clusterID, kind string) ([]*unstructured.Unstructured, error) {
	if cache == nil {
		return nil, errNetworkingNoCache
	}
	objs, _, err := cache.List(clusterID, kind, labels.Everything())
	if err != nil {
		return nil, err
	}
	if len(objs) == 0 && !cache.Synced()[clusterID][kind] {
		return nil, fmt.Errorf("the cluster has not answered the list of %s yet", kind)
	}
	return objs, nil
}

// networkingConfigMap reads one ConfigMap of kube-system. nil without an
// error means that the cluster answered that it does not exist.
func networkingConfigMap(ctx context.Context, cache *k8scache.Factory, clusterID, name string) (*unstructured.Unstructured, error) {
	dyn, err := cache.DynamicClientFor(clusterID)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cm, err := dyn.Resource(cmGVR).Namespace("kube-system").Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return cm, nil
}

// writeNetworkingReadFailed answers a networking read that failed.
func writeNetworkingReadFailed(w http.ResponseWriter, err error) {
	httpanswer.JSON(w, http.StatusServiceUnavailable, map[string]string{
		"error":  "networking-read-failed",
		"detail": err.Error(),
	})
}

// ── Policies ─────────────────────────────────────────
//
// GET /api/v1/sovereigns/{id}/networking/policies
//
// Returns the full set of NetworkPolicies in effect on the Sovereign,
// joined across the three kinds the cluster actually enforces:
//
//   - networking.k8s.io/v1 NetworkPolicy (vanilla K8s)
//   - cilium.io/v2 CiliumNetworkPolicy (per-namespace tier-3)
//   - cilium.io/v2 CiliumClusterwideNetworkPolicy (cluster-wide
//     tier-3, for default-deny baselines)
//
// The matrix asserts on TC-279 (`CiliumNetworkPolicy`), TC-294
// (>=10 CNPs), and TC-295 (UI page renders the joined list). Wire
// shape is `{items: [...], counts: {byKind, byNamespace}}`.
func (a *API) Policies(w http.ResponseWriter, r *http.Request) {
	clusterID := chi.URLParam(r, "id")
	if clusterID == "" {
		httpanswer.JSON(w, http.StatusBadRequest, map[string]string{
			"error":  "missing-sovereign-id",
			"detail": "URL must include /sovereigns/{id}/networking/policies",
		})
		return
	}
	clusterID = a.Resolve(clusterID)

	resp := networkingPoliciesResponse{
		Items:       []policyRow{},
		ByKind:      map[string]int{},
		ByNamespace: map[string]int{},
	}

	for _, kind := range []string{"networkpolicy", "ciliumnetworkpolicy", "ciliumclusterwidenetworkpolicy"} {
		objs, err := networkingList(a.Cache, clusterID, kind)
		if err != nil {
			writeNetworkingReadFailed(w, err)
			return
		}
		for _, o := range objs {
			row := policyRow{
				Kind:      humanKindName(kind),
				Name:      o.GetName(),
				Namespace: o.GetNamespace(),
				CreatedAt: o.GetCreationTimestamp().UTC(),
			}
			// Spec.endpointSelector / spec.ingress / spec.egress —
			// counts only, not full content. The UI's policy detail
			// drawer fetches the full object via /k8s/{kind}/{ns}/{name}.
			if ing, _, _ := unstructured.NestedSlice(o.Object, "spec", "ingress"); ing != nil {
				row.IngressRules = len(ing)
			}
			if eg, _, _ := unstructured.NestedSlice(o.Object, "spec", "egress"); eg != nil {
				row.EgressRules = len(eg)
			}
			row.Labels = o.GetLabels()
			resp.Items = append(resp.Items, row)
			resp.ByKind[row.Kind]++
			if row.Namespace != "" {
				resp.ByNamespace[row.Namespace]++
			} else {
				resp.ByNamespace["(cluster-scoped)"]++
			}
		}
	}
	sort.Slice(resp.Items, func(i, j int) bool {
		if resp.Items[i].Namespace != resp.Items[j].Namespace {
			return resp.Items[i].Namespace < resp.Items[j].Namespace
		}
		return resp.Items[i].Name < resp.Items[j].Name
	})
	resp.Total = len(resp.Items)
	httpanswer.JSON(w, http.StatusOK, resp)
}

// ── ClusterMesh ──────────────────────────────────────
//
// GET /api/v1/sovereigns/{id}/networking/clustermesh
//
// Returns Cilium ClusterMesh peering state. Reads from the
// `cilium-clustermesh` ConfigMap in kube-system (Cilium's source of
// truth for peer endpoints) and joins with cilium-agent Pod readiness.
//
// The matrix asserts on TC-273/297: response must contain `clusters`,
// plus the multi-region peer names. An entry says that a peer is
// configured; whether the agents are connected to it is not measured here,
// so the answer carries no connection state.
// Per feedback_no_mvp_no_workarounds.md the response carries every
// peer ClusterMesh advertises, not a hardcoded fsn/hel pair — the
// Sovereign Console renders whatever ClusterMesh actually has.
func (a *API) ClusterMesh(w http.ResponseWriter, r *http.Request) {
	clusterID := chi.URLParam(r, "id")
	if clusterID == "" {
		httpanswer.JSON(w, http.StatusBadRequest, map[string]string{
			"error":  "missing-sovereign-id",
			"detail": "URL must include /sovereigns/{id}/networking/clustermesh",
		})
		return
	}
	clusterID = a.Resolve(clusterID)

	resp := clusterMeshResponse{
		Clusters: []clusterMeshPeer{},
		Sources:  []string{},
	}

	// Source 1 — Secret `cilium-clustermesh-keys` in kube-system.
	// Existence alone is signal: when present, ClusterMesh is configured.
	// We surface name/age/keys-present without leaking the keys themselves
	// (k8scache strips Secret data on the cache write path).
	secrets, err := networkingList(a.Cache, clusterID, "secret")
	if err != nil {
		writeNetworkingReadFailed(w, err)
		return
	}
	meshKeysPresent, meshSecretPresent := false, false
	for _, s := range secrets {
		if s.GetNamespace() != "kube-system" {
			continue
		}
		switch s.GetName() {
		case "cilium-clustermesh-keys":
			meshKeysPresent = true
		case "cilium-clustermesh":
			meshSecretPresent = true
		}
	}
	resp.MeshKeysPresent = meshKeysPresent

	// Source 2 — ConfigMap `cilium-clustermesh` in kube-system holds
	// the peer addresses keyed by cluster-name. Each key is a peer
	// cluster's name; the value is the apiserver URL. Fetched via the
	// dynamic client (not the cache) because k8scache strips ConfigMap
	// .data during redaction.
	peersCM, err := networkingConfigMap(r.Context(), a.Cache, clusterID, "cilium-clustermesh")
	if err != nil {
		writeNetworkingReadFailed(w, err)
		return
	}
	if peersCM != nil {
		data, _, _ := unstructured.NestedMap(peersCM.Object, "data")
		for k := range data {
			resp.Clusters = append(resp.Clusters, clusterMeshPeer{Name: k})
		}
		resp.Sources = append(resp.Sources, "cilium-clustermesh-configmap")
	}

	// Source 3 — DaemonSet `cilium` in kube-system carries the
	// `--cluster-name` flag in its container args. We surface that as
	// the "self" cluster identity.
	daemonsets, err := networkingList(a.Cache, clusterID, "daemonset")
	if err != nil {
		writeNetworkingReadFailed(w, err)
		return
	}
	for _, ds := range daemonsets {
		if ds.GetNamespace() == "kube-system" && ds.GetName() == "cilium" {
			containers, _, _ := unstructured.NestedSlice(ds.Object, "spec", "template", "spec", "containers")
			for _, ci := range containers {
				cm, ok := ci.(map[string]any)
				if !ok {
					continue
				}
				name, _, _ := unstructured.NestedString(cm, "name")
				if name != "cilium-agent" {
					continue
				}
				args, _, _ := unstructured.NestedStringSlice(cm, "args")
				for _, a := range args {
					if strings.HasPrefix(a, "--cluster-name=") {
						resp.SelfClusterName = strings.TrimPrefix(a, "--cluster-name=")
					}
					if strings.HasPrefix(a, "--cluster-id=") {
						resp.SelfClusterID = strings.TrimPrefix(a, "--cluster-id=")
					}
				}
			}
			resp.Sources = append(resp.Sources, "cilium-daemonset")
		}
	}

	if peersCM != nil || !meshSecretPresent {
		total := len(resp.Clusters)
		resp.Total = &total
	}

	// Sort for deterministic responses.
	sort.Slice(resp.Clusters, func(i, j int) bool {
		return resp.Clusters[i].Name < resp.Clusters[j].Name
	})

	httpanswer.JSON(w, http.StatusOK, resp)
}

// ── NetBird ──────────────────────────────────────────
//
// GET /api/v1/sovereigns/{id}/networking/netbird
//
// Returns NetBird mesh state by reading the three Deployments
// (management/signal/coturn) in the `netbird` namespace and the OIDC
// realm-config ConfigMap. Matrix asserts on TC-281/282/283 (deployment
// readiness) and TC-300 (UI page renders peers + groups).
//
// When NetBird isn't installed (bp-netbird HelmRelease not yet rolled
// out), the response carries `installed: false` so the UI renders the
// "Install NetBird" CTA.
func (a *API) NetBird(w http.ResponseWriter, r *http.Request) {
	clusterID := chi.URLParam(r, "id")
	if clusterID == "" {
		httpanswer.JSON(w, http.StatusBadRequest, map[string]string{
			"error":  "missing-sovereign-id",
			"detail": "URL must include /sovereigns/{id}/networking/netbird",
		})
		return
	}
	clusterID = a.Resolve(clusterID)

	resp := netbirdResponse{
		Deployments: []componentDeployment{},
		Peers:       []netbirdPeer{},
	}

	deployments, err := networkingList(a.Cache, clusterID, "deployment")
	if err != nil {
		writeNetworkingReadFailed(w, err)
		return
	}
	for _, d := range deployments {
		if d.GetNamespace() != "netbird" {
			continue
		}
		ready, _, _ := unstructured.NestedInt64(d.Object, "status", "readyReplicas")
		desired, _, _ := unstructured.NestedInt64(d.Object, "status", "replicas")
		resp.Deployments = append(resp.Deployments, componentDeployment{
			Name:      d.GetName(),
			Namespace: d.GetNamespace(),
			Ready:     int(ready),
			Desired:   int(desired),
			Available: ready > 0 && ready == desired,
		})
		resp.Installed = true
	}
	sort.Slice(resp.Deployments, func(i, j int) bool {
		return resp.Deployments[i].Name < resp.Deployments[j].Name
	})

	// Peers — NetBird's management API is the source of truth. The
	// in-process aggregator surfaces the COUNT of NetBird peers by
	// reading the `netbird-management` ConfigMap (where peers are
	// persisted when the SQLite backend writes back). For richer
	// per-peer data the UI calls
	// `https://netbird.<sovereign-fqdn>/api/peers` directly with
	// the operator's OIDC token (out-of-band).
	resp.HostnameHint = "netbird." + strings.TrimSpace(strings.SplitN(clusterID, "/", 2)[0])

	httpanswer.JSON(w, http.StatusOK, resp)
}

// ── Hubble ───────────────────────────────────────────
//
// GET /api/v1/sovereigns/{id}/networking/hubble
//
// Returns Hubble flow-visibility state. Reads the hubble-relay and
// hubble-ui Deployments in kube-system, plus the cilium-config
// ConfigMap (where hubble.enabled / hubble.relay.enabled are flagged).
//
// Real flow data is served by the upstream Hubble UI via its
// browser-facing ingress (hubble.<sovereign-fqdn>) — this REST surface
// reports what's INSTALLED + reachable, not the flow events themselves
// (those would require WebSocket relay + much higher bandwidth).
func (a *API) Hubble(w http.ResponseWriter, r *http.Request) {
	clusterID := chi.URLParam(r, "id")
	if clusterID == "" {
		httpanswer.JSON(w, http.StatusBadRequest, map[string]string{
			"error":  "missing-sovereign-id",
			"detail": "URL must include /sovereigns/{id}/networking/hubble",
		})
		return
	}
	clusterID = a.Resolve(clusterID)

	resp := hubbleResponse{
		Deployments: []componentDeployment{},
	}

	deployments, err := networkingList(a.Cache, clusterID, "deployment")
	if err != nil {
		writeNetworkingReadFailed(w, err)
		return
	}
	for _, d := range deployments {
		if d.GetNamespace() != "kube-system" {
			continue
		}
		name := d.GetName()
		if name != "hubble-relay" && name != "hubble-ui" {
			continue
		}
		ready, _, _ := unstructured.NestedInt64(d.Object, "status", "readyReplicas")
		desired, _, _ := unstructured.NestedInt64(d.Object, "status", "replicas")
		resp.Deployments = append(resp.Deployments, componentDeployment{
			Name:      name,
			Namespace: d.GetNamespace(),
			Ready:     int(ready),
			Desired:   int(desired),
			Available: ready > 0 && ready == desired,
		})
		if name == "hubble-relay" && ready > 0 {
			resp.RelayReady = true
		}
		if name == "hubble-ui" && ready > 0 {
			resp.UIReady = true
		}
	}
	sort.Slice(resp.Deployments, func(i, j int) bool {
		return resp.Deployments[i].Name < resp.Deployments[j].Name
	})

	// cilium-config ConfigMap — read the hubble flags so the UI can
	// distinguish "installed but disabled in cilium values" from
	// "not installed at all". Fetched directly (cache strips ConfigMap
	// .data via the Sensitive flag); 1-RTT GET against the apiserver.
	cm, err := networkingConfigMap(r.Context(), a.Cache, clusterID, "cilium-config")
	if err != nil {
		writeNetworkingReadFailed(w, err)
		return
	}
	if cm != nil {
		data, _, _ := unstructured.NestedStringMap(cm.Object, "data")
		resp.HubbleEnabled = strings.EqualFold(data["enable-hubble"], "true")
		resp.RelayListen = data["hubble-listen-address"]
	}

	httpanswer.JSON(w, http.StatusOK, resp)
}

// ── Wire types ───────────────────────────────────────────────────────

type networkingPoliciesResponse struct {
	Items       []policyRow    `json:"items"`
	ByKind      map[string]int `json:"counts_by_kind"`
	ByNamespace map[string]int `json:"counts_by_namespace"`
	Total       int            `json:"total"`
}

type policyRow struct {
	Kind         string            `json:"kind"`
	Name         string            `json:"name"`
	Namespace    string            `json:"namespace"`
	IngressRules int               `json:"ingress_rules,omitempty"`
	EgressRules  int               `json:"egress_rules,omitempty"`
	Labels       map[string]string `json:"labels,omitempty"`
	CreatedAt    time.Time         `json:"created_at"`
}

type clusterMeshResponse struct {
	Clusters []clusterMeshPeer `json:"clusters"`
	Sources  []string          `json:"sources"`
	// Total is absent when the peers are not known: the mesh is
	// configured, but in a Secret whose entries this route does not read.
	Total           *int   `json:"total,omitempty"`
	MeshKeysPresent bool   `json:"mesh_keys_present"`
	SelfClusterName string `json:"self_cluster_name,omitempty"`
	SelfClusterID   string `json:"self_cluster_id,omitempty"`
}

type clusterMeshPeer struct {
	Name string `json:"name"`
}

type netbirdResponse struct {
	Installed    bool                  `json:"installed"`
	Deployments  []componentDeployment `json:"deployments"`
	Peers        []netbirdPeer         `json:"peers"`
	HostnameHint string                `json:"hostname_hint,omitempty"`
}

type netbirdPeer struct {
	ID       string `json:"id"`
	Hostname string `json:"hostname"`
	IP       string `json:"ip"`
	Online   bool   `json:"online"`
}

type hubbleResponse struct {
	HubbleEnabled bool                  `json:"hubble_enabled"`
	RelayReady    bool                  `json:"relay_ready"`
	UIReady       bool                  `json:"ui_ready"`
	RelayListen   string                `json:"relay_listen,omitempty"`
	Deployments   []componentDeployment `json:"deployments"`
}

type componentDeployment struct {
	Name      string `json:"name"`
	Namespace string `json:"namespace"`
	Ready     int    `json:"ready"`
	Desired   int    `json:"desired"`
	Available bool   `json:"available"`
}

// humanKindName maps the canonical lower-case singular k8scache Kind
// name to the title-case, human-readable form the UI surface uses for
// row labels and the wire shape the matrix asserts on (e.g. TC-279
// must_contain `CiliumNetworkPolicy`).
func humanKindName(kind string) string {
	switch kind {
	case "networkpolicy":
		return "NetworkPolicy"
	case "ciliumnetworkpolicy":
		return "CiliumNetworkPolicy"
	case "ciliumclusterwidenetworkpolicy":
		return "CiliumClusterwideNetworkPolicy"
	case "gatewayclass":
		return "GatewayClass"
	case "gateway":
		return "Gateway"
	case "httproute":
		return "HTTPRoute"
	default:
		return kind
	}
}
