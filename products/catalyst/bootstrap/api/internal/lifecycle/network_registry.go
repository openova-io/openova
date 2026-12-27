// The network registry of a Sovereign reaches the cluster of every region (SOV-175).
//
// The output network_registry of the provider module exists only in the
// OpenTofu state of the deployment, on the parent. When a deployment is handed
// over, the step that reads that state (runPostHandoverStateDelivery, handler file
// phase1_watch.go) calls DeliverNetworkRegistry, which writes
// the output into the ConfigMap flux-system/sovereign-network-registry of each
// region of the deployment that the parent's cluster cache (k8scache) holds:
// the cluster <deploymentID> (the primary) and every <deploymentID>-<regionKey>.
//
// A deployment of several regions gets it before that (DeliverRegistryWhile),
// from the start of phase 1: the zones of the other regions, and with them the
// delegation the primary region's own install waits for, follow the address the
// registry gives. The registry written after a region is ready closes a circle.
//
// Every attempt of the parent to link the regions delivers it as well
// (DeliverRegistryOnce), over the attempt's own clients: the cluster cache holds
// no region of a deployment whose record reads failed, and the link is retried
// for such a deployment too.
//
// This file builds no client of its own: it takes the ones of the cluster cache
// or of the link attempt.
// The writer of the Sovereign object, `sovereign-ops sovereign-object`, runs
// in every region and copies the document into status.network. Nothing of it
// passes through the user data of a node.
//
// A Sovereign handed over before that hand-over step wrote the registry has
// no ConfigMap (#7938). ReconcileNetworkRegistry repairs that without the
// hand-over: in every region it reads the ConfigMap first and writes it, with
// the same server-side apply, only when it is absent or carries another
// document. The parent runs it for every ready deployment when it starts, and
// for one deployment on POST /api/v1/deployments/{id}/network-registry
// (network_registry_route.go).
//
// A later delivery adds the public listener authority of the region's peers
// under a key of its own (network_registry_authorities.go).
//
// The identity of every write is the one of the region's kubeconfig on the
// parent: ServiceAccount kube-system/parent-bootstrap of that region, bound to
// cluster-admin (infra/providers/_shared/cloudinit-control-plane.tftpl). No
// role of the parent's own chart is involved.
package lifecycle

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"sort"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providergroup"
)

// The ConfigMap that carries the registry, and its two keys. Both key names
// are Flux substitution names: the Kustomization of the writer substitutes the
// revision into the name of the writer's Job, so a new registry runs the
// writer again.
const (
	NetworkRegistryNamespace   = "flux-system"
	NetworkRegistryName        = "sovereign-network-registry"
	NetworkRegistryKey         = "NETWORK_REGISTRY_JSON"
	NetworkRegistryRevisionKey = "NETWORK_REGISTRY_REVISION"
	networkRegistryManager     = "catalyst-api/network-registry"
)

// ErrNoNetworkRegistry: the state was written by a module without the output.
var ErrNoNetworkRegistry = errors.New("the OpenTofu state holds no output network_registry")

// ErrNoClusterCache: the parent runs without its cluster cache.
var ErrNoClusterCache = errors.New("the parent has no cluster cache")

// ErrNoRegionCluster: the cluster cache holds no cluster of the deployment.
var ErrNoRegionCluster = errors.New("the cluster cache holds no cluster of deployment")

// networkRegistryRegionTimeout bounds the read and the write in one region, so
// a region that does not answer does not hold up the next one.
const networkRegistryRegionTimeout = 30 * time.Second

// earlyRegistryRetry is the pause between two passes of DeliverRegistryWhile
// (a variable for its test).
var earlyRegistryRetry = 15 * time.Second

var configMapsGVR = schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}

// NetworkRegistryFromState returns the value of the output network_registry of
// an OpenTofu state file: the registry as JSON text, exactly as the module
// wrote it.
func NetworkRegistryFromState(state []byte) (string, error) {
	var st struct {
		Outputs map[string]struct {
			Value json.RawMessage `json:"value"`
		} `json:"outputs"`
	}
	if err := json.Unmarshal(state, &st); err != nil {
		return "", fmt.Errorf("read the OpenTofu state: %w", err)
	}
	out, ok := st.Outputs["network_registry"]
	if !ok {
		return "", ErrNoNetworkRegistry
	}
	var doc string
	if err := json.Unmarshal(out.Value, &doc); err != nil {
		return "", fmt.Errorf("output network_registry is not a string: %w", err)
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(doc), &obj); err != nil {
		return "", fmt.Errorf("output network_registry is not a JSON object: %w", err)
	}
	return doc, nil
}

// NetworkRegistryConfigMap returns the ConfigMap that carries registry. The
// revision is the first 12 hexadecimal digits of the SHA-256 of the document.
func NetworkRegistryConfigMap(registry string) *unstructured.Unstructured {
	sum := sha256.Sum256([]byte(registry))
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata": map[string]any{
			"name":      NetworkRegistryName,
			"namespace": NetworkRegistryNamespace,
			"labels":    map[string]any{"app.kubernetes.io/managed-by": "catalyst-api"},
		},
		"data": map[string]any{
			NetworkRegistryKey:         registry,
			NetworkRegistryRevisionKey: hex.EncodeToString(sum[:])[:12],
		},
	}}
}

// Clusters is the part of the parent's cluster cache (k8scache.Factory) that
// the delivery uses: the registered cluster ids and the dynamic client of one.
type Clusters interface {
	Clusters() []string
	DynamicClientFor(clusterID string) (dynamic.Interface, error)
}

// NetworkRegistryClusters returns the clusters of the deployment among ids:
// <deploymentID> first, then each <deploymentID>-<regionKey> by name.
func NetworkRegistryClusters(ids []string, deploymentID string) []string {
	if deploymentID == "" {
		return nil
	}
	var primary, others []string
	for _, id := range ids {
		switch {
		case id == deploymentID:
			primary = append(primary, id)
		case strings.HasPrefix(id, deploymentID+"-") && len(id) > len(deploymentID)+1:
			others = append(others, id)
		}
	}
	sort.Strings(others)
	return append(primary, others...)
}

// ApplyFunc writes cm with the dynamic client of one cluster.
type ApplyFunc func(ctx context.Context, dyn dynamic.Interface, cm *unstructured.Unstructured) error

// DeliverNetworkRegistry reads the registry from state and writes its
// ConfigMap into every cluster of the deployment that clusters holds. It
// returns one line per cluster, "<cluster id>: <result>", for the log. A
// cluster that fails does not stop the others.
func DeliverNetworkRegistry(ctx context.Context, state []byte, deploymentID string, clusters Clusters, apply ApplyFunc) []string {
	registry, err := NetworkRegistryFromState(state)
	if err != nil {
		return []string{"not delivered: " + err.Error()}
	}
	ids, err := deploymentClusters(clusters, deploymentID)
	if err != nil {
		return []string{"not delivered: " + err.Error()}
	}
	cm := NetworkRegistryConfigMap(registry)
	rev := cm.Object["data"].(map[string]any)[NetworkRegistryRevisionKey]
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		dyn, err := clusters.DynamicClientFor(id)
		if err == nil {
			err = apply(ctx, dyn, cm.DeepCopy())
		}
		if err != nil {
			out = append(out, fmt.Sprintf("%s: %v", id, err))
			continue
		}
		out = append(out, fmt.Sprintf("%s: revision %s", id, rev))
	}
	return out
}

// deploymentClusters returns the clusters of the deployment that clusters
// holds, or ErrNoClusterCache or ErrNoRegionCluster.
func deploymentClusters(clusters Clusters, deploymentID string) ([]string, error) {
	if clusters == nil || (reflect.ValueOf(clusters).Kind() == reflect.Ptr && reflect.ValueOf(clusters).IsNil()) {
		return nil, ErrNoClusterCache
	}
	ids := NetworkRegistryClusters(clusters.Clusters(), deploymentID)
	if len(ids) == 0 {
		return nil, fmt.Errorf("%w %s", ErrNoRegionCluster, deploymentID)
	}
	return ids, nil
}

// RegionResult is what the reconcile did in one cluster of a deployment.
// Written is true when the ConfigMap was absent or carried another document
// and was written; Error says why the cluster was not judged.
type RegionResult struct {
	Cluster string `json:"cluster"`
	Written bool   `json:"written"`
	Error   string `json:"error,omitempty"`
}

// ReconcileNetworkRegistry reads the registry from state and, in every cluster
// of the deployment that clusters holds (the primary first), makes the
// ConfigMap carry it with EnsureNetworkRegistryConfigMap: a read, then a write
// only when the ConfigMap is absent or differs. It returns the revision and
// one result per cluster; a cluster that fails does not stop the others. The
// error is set when nothing could be judged: the state holds no registry
// (ErrNoNetworkRegistry or a read error), ErrNoClusterCache or
// ErrNoRegionCluster.
func ReconcileNetworkRegistry(ctx context.Context, state []byte, deploymentID string, clusters Clusters) (string, []RegionResult, error) {
	registry, err := NetworkRegistryFromState(state)
	if err != nil {
		return "", nil, err
	}
	ids, err := deploymentClusters(clusters, deploymentID)
	if err != nil {
		return "", nil, err
	}
	cm := NetworkRegistryConfigMap(registry)
	rev, _ := cm.Object["data"].(map[string]any)[NetworkRegistryRevisionKey].(string)
	out := make([]RegionResult, 0, len(ids))
	for _, id := range ids {
		res := RegionResult{Cluster: id}
		dyn, err := clusters.DynamicClientFor(id)
		if err == nil {
			regionCtx, cancel := context.WithTimeout(ctx, networkRegistryRegionTimeout)
			res.Written, err = EnsureNetworkRegistryConfigMap(regionCtx, dyn, cm.DeepCopy())
			cancel()
		}
		if err != nil {
			res.Error = err.Error()
		}
		out = append(out, res)
	}
	return rev, out, nil
}

// DeliverRegistryWhile returns the step that makes every region of the
// deployment rec carry the network registry, from the states in stateDir
// (wholeRegistryState). It runs passes while waiting reports true and ends at
// the first pass that finds or writes the registry in as many clusters as the
// request names regions: an apply may still run, a region's kubeconfig may
// reach the cluster cache late, and a call may fail. One log line per outcome
// that differs from the last.
func DeliverRegistryWhile(log *slog.Logger, stateDir string, rec DeploymentRecord, clusters Clusters, waiting func() bool) func() {
	return func() {
		ctx, last := context.Background(), ""
		for waiting() {
			var rev string
			var regions []RegionResult
			state, err := wholeRegistryState(stateDir, rec)
			if err == nil {
				rev, regions, err = ReconcileNetworkRegistry(ctx, state, rec.ID, clusters)
			}
			have := 0
			for _, region := range regions {
				if region.Error == "" {
					have++
				}
			}
			if line := fmt.Sprintf("%d of %d regions hold the registry: %+v, error %v", have, len(rec.Request.Regions), regions, err); line != last {
				log.Info("network-registry", "id", rec.ID, "trigger", "before-mesh", "revision", rev, "result", line)
				last = line
			}
			if err == nil && have >= len(rec.Request.Regions) {
				return
			}
			_ = Wait(ctx, earlyRegistryRetry, nil)
		}
	}
}

// RegionClusters are the clusters of one deployment that a caller reaches with
// clients of its own, by the ids the cluster cache gives them.
type RegionClusters []regionCluster

type regionCluster struct {
	id   string
	dial func() (dynamic.Interface, error)
}

// With returns r and the region of regionKey (empty for the primary) of the
// deployment. A region that unreachable says cannot be reached is not dialled:
// its error is its result.
func (r RegionClusters) With(deploymentID, regionKey string, unreachable error, dial func() (dynamic.Interface, error)) RegionClusters {
	id := deploymentID
	if regionKey != "" {
		id += "-" + regionKey
	}
	if unreachable != nil {
		dial = func() (dynamic.Interface, error) { return nil, unreachable }
	}
	return append(r, regionCluster{id: id, dial: dial})
}

// Clusters returns the ids.
func (r RegionClusters) Clusters() []string {
	out := make([]string, 0, len(r))
	for _, c := range r {
		out = append(out, c.id)
	}
	return out
}

// DynamicClientFor returns the client of clusterID.
func (r RegionClusters) DynamicClientFor(clusterID string) (dynamic.Interface, error) {
	for _, c := range r {
		if c.id == clusterID {
			return c.dial()
		}
	}
	return nil, fmt.Errorf("%w %s", ErrNoRegionCluster, clusterID)
}

// DeliverRegistryOnce is one pass of DeliverRegistryWhile for an attempt to
// link the regions: a region that holds the registry is read and not written,
// and a registry that is not whole reaches no region. It returns nothing: the
// link attempt goes on, and the next one runs the pass again. It logs what it
// wrote and what failed, and nothing when every region holds the registry.
func DeliverRegistryOnce(ctx context.Context, log *slog.Logger, stateDir string, rec DeploymentRecord, clusters Clusters) {
	var rev string
	var regions []RegionResult
	state, err := wholeRegistryState(stateDir, rec)
	if err == nil {
		rev, regions, err = ReconcileNetworkRegistry(ctx, state, rec.ID, clusters)
	}
	if err != nil {
		log.Warn("network-registry", "id", rec.ID, "trigger", "link", "result", "not delivered", "err", err)
		return
	}
	for _, region := range regions {
		switch {
		case region.Error != "":
			log.Warn("network-registry", "id", rec.ID, "trigger", "link", "revision", rev, "cluster", region.Cluster, "err", region.Error)
		case region.Written:
			log.Info("network-registry", "id", rec.ID, "trigger", "link", "revision", rev, "cluster", region.Cluster, "result", "written")
		}
	}
}

// wholeRegistryState returns the state of the deployment rec once its registry
// names every region of the request, each with its edge address. While the
// apply of one provider group runs, the merged state holds the regions of the
// others alone; a chart that renders with that registry takes a peer for
// absent, and one that renders without a peer's edge address leaves it out.
func wholeRegistryState(stateDir string, rec DeploymentRecord) ([]byte, error) {
	state, _, err := providergroup.DeliveredState(stateDir, rec.ID, rec.Request)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errNoOpenTofuState, err)
	}
	registry, err := NetworkRegistryFromState(state)
	if err != nil {
		return nil, err
	}
	var doc struct {
		Regions []struct {
			Code        string `json:"code"`
			EdgeAddress string `json:"edgeAddress"`
		} `json:"regions"`
	}
	if err := json.Unmarshal([]byte(registry), &doc); err != nil {
		return nil, fmt.Errorf("regions of the network registry: %w", err)
	}
	if have, want := len(doc.Regions), len(rec.Request.Regions); have < want {
		return nil, fmt.Errorf("the network registry names %d of %d regions", have, want)
	}
	for _, r := range doc.Regions {
		if r.EdgeAddress == "" {
			return nil, fmt.Errorf("the network registry names region %q without an edge address", r.Code)
		}
	}
	return state, nil
}

// EnsureNetworkRegistryConfigMap reads the ConfigMap of cm with dyn and writes
// cm with ApplyConfigMap only when the ConfigMap is absent or its revision or
// document differs from cm's. It reports whether it wrote. Its calls are a get
// and, at most, one patch, of that one ConfigMap.
func EnsureNetworkRegistryConfigMap(ctx context.Context, dyn dynamic.Interface, cm *unstructured.Unstructured) (bool, error) {
	live, err := dyn.Resource(configMapsGVR).Namespace(cm.GetNamespace()).Get(ctx, cm.GetName(), metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
	case err != nil:
		return false, err
	case sameRegistry(live, cm):
		return false, nil
	}
	if err := ApplyConfigMap(ctx, dyn, cm); err != nil {
		return false, err
	}
	return true, nil
}

// sameRegistry reports whether live carries the revision and the document of want.
func sameRegistry(live, want *unstructured.Unstructured) bool {
	for _, key := range []string{NetworkRegistryRevisionKey, NetworkRegistryKey} {
		have, found, err := unstructured.NestedString(live.Object, "data", key)
		wanted, _, _ := unstructured.NestedString(want.Object, "data", key)
		if err != nil || !found || have != wanted {
			return false
		}
	}
	return true
}

// ApplyConfigMap server-side-applies cm with dyn.
func ApplyConfigMap(ctx context.Context, dyn dynamic.Interface, cm *unstructured.Unstructured) error {
	return applyConfigMapAs(ctx, dyn, networkRegistryManager, cm)
}

// applyConfigMapAs is the one write of the registry. Each part of the registry
// has its manager, so an apply of one part keeps the other.
func applyConfigMapAs(ctx context.Context, dyn dynamic.Interface, manager string, cm *unstructured.Unstructured) error {
	body, err := cm.MarshalJSON()
	if err != nil {
		return err
	}
	force := true
	_, err = dyn.Resource(configMapsGVR).Namespace(cm.GetNamespace()).
		Patch(ctx, cm.GetName(), types.ApplyPatchType, body, metav1.PatchOptions{FieldManager: manager, Force: &force})
	return err
}
