// Node pools set by commit (SOV-710).
//
// An additional node pool of a Sovereign is one file of the fleet repository,
// clusters/<fqdn>/regions/<region-id>/platform/infrastructure/nodepools/<name>.yaml
// (contract C4, scope RegionPlatform, module infrastructure): a NodePool of
// namespace catalyst-infra filled from the template of its provider pack,
// infra/providers/<pack>/workspaces/nodepool.yaml (CLD-174, CLD-175). Flux
// applies the file and the pack's Composition makes it one unit Workspace of
// the module day2/nodepool. Nothing is written to the cluster.
//
// A pool has a fixed count, or bounds (ADR-0068, CLD-205): a smallest and a
// largest size between which the region's autoscaler writes the count. A pool
// is one or the other from its creation, and only a pack that implements
// poolScaler offers bounds. The commit that writes a pool with bounds also
// writes the pack's kit keys into the region's variables document, so the
// autoscaler runs exactly while such a pool is there. Every commit that adds or
// removes such a pool writes that document, so two of them at the same time
// cannot both land on what they read: the second is answered 409.
//
// The same commit lets the cloud's node program delete the node of a machine
// that is gone. A node that does not name its machine would be such a node, so
// the first pool with bounds waits until every node names one.
//
// The machines of a pool with bounds join with a token that ends, which the
// region's controller join-tokens makes and renews (package jointoken). While
// its record does not say that it works the route refuses bounds; a pool that
// has them already can still be emptied and removed.
//
//	GET    /api/v1/sovereign/pools                  the committed pools of every region and the pack's limits
//	PUT    /api/v1/sovereign/pools/{region}/{name}  {"replicas": n, "flavor": "...", "zone": "...", "minReplicas": a, "maxReplicas": b} adds a pool or sets its count and bounds
//	DELETE /api/v1/sovereign/pools/{region}/{name}  removes a pool whose count, or largest size, is 0
//
// Only the count and the bounds of a pool change: its flavor and zone are fixed at creation
// (a new pool replaces it). PUT and DELETE need a session of tier owner (see
// SovereignOwner) and answer 202 {"commit","paths"}; 400 {"error","field"}
// for a refused name, count, bound, flavor, zone or region; 409 when the pool cannot
// take the change, a file changed since it was read, or nodes of a pool with
// bounds that is to be removed are still there; 404 when DELETE finds
// no pool; 503 when the repository or, where the nodes decide, the cluster
// cannot be reached, or the commit library is not configured.
package lifecycle

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"path"
	"regexp"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/jointoken"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

const (
	// InfrastructureDir is the folder of a region's infrastructure intent;
	// each kind has a sub-folder named by its plural.
	InfrastructureDir = "platform/infrastructure"
	// NodePoolsDir is the folder of a region's node pools.
	NodePoolsDir = InfrastructureDir + "/nodepools"

	nodePoolAPIVersion = "compose.openova.io/v1alpha1"
	nodePoolNamespace  = "catalyst-infra"
	maxPoolBody        = 4 << 10
)

// poolName is the pool name the module day2/nodepool accepts (variable
// pool_name of both packs): it starts with a letter, at most 20 characters.
var poolName = regexp.MustCompile(`^[a-z]([a-z0-9-]{0,18}[a-z0-9])?$`)

// poolZone is the zone the module accepts; an empty zone is the region's.
var poolZone = regexp.MustCompile(`^(([A-Za-z0-9][-A-Za-z0-9_.]{0,61})?[A-Za-z0-9])$`)

// reservedPoolNames are the Workspaces of catalyst-infra that no file of the
// region folder declares: the base Workspace and the state canary.
var reservedPoolNames = map[string]bool{"sovereign-base": true, "state-canary": true}

// poolLimits are what the provider pack of this Sovereign accepts for a pool,
// the variables of its module infra/providers/<pack>/day2/nodepool. The pack
// states them (the capability providers.NodePoolTemplate); false when no
// adapter is registered under the pack or it offers no node pool template.
func (k *PoolsRoute) poolLimits() (providers.NodePoolLimits, bool) {
	t, ok, err := providers.As[providers.NodePoolTemplate](k.Pack)
	if err != nil || !ok {
		return providers.NodePoolLimits{}, false
	}
	return t.NodePoolLimits(), true
}

// poolScaler is an optional capability of a provider pack: its pools may have
// bounds, and these are the kit keys that turn the region's autoscaler on with
// the first such pool and off with the last. NodePoolLabel is the key of the
// label that names its pool on every node of one.
type poolScaler interface {
	NodePoolScaling() (on, off map[string]string)
	NodePoolLabel() string
}

func (k *PoolsRoute) scaler() (poolScaler, bool) {
	s, ok, err := providers.As[poolScaler](k.Pack)
	return s, ok && err == nil
}

// joinToken reads how the join token of the region's pools with bounds stands,
// and why no pool gets bounds now; "" when one may.
func (k *PoolsRoute) joinToken(ctx context.Context) (jointoken.Record, string) {
	const why = "A pool with a smallest and a largest size is not offered now: its machines join with a token that ends, and "
	const instead = ". Give the pool a fixed count."
	if k.Clients == nil {
		return jointoken.Record{}, why + "this installation does not make one" + instead
	}
	cs, err := k.Clients()
	if err != nil {
		return jointoken.Record{}, why + "the cluster that makes it cannot be reached" + instead
	}
	cm, err := cs.CoreV1().ConfigMaps(jointoken.Namespace).Get(ctx, jointoken.RecordConfigMap, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return jointoken.Record{}, why + "this installation does not make one" + instead
	}
	if err != nil {
		return jointoken.Record{}, why + "its record cannot be read" + instead
	}
	rec, err := jointoken.ParseRecord(cm)
	if err != nil {
		return jointoken.Record{}, why + "its record cannot be read" + instead
	}
	if ok, reason := rec.Ready(time.Now()); !ok {
		return rec, why + "it is not renewed: " + reason + instead
	}
	return rec, ""
}

// PoolsRoute serves the routes of node pools. With Git nil (the commit
// library is not configured) or no FQDN (the name of this Sovereign is not
// set) a request that passes its own checks is answered 503.
type PoolsRoute struct {
	Log  *slog.Logger
	Git  gitwrite.Writer
	FQDN string // this Sovereign's FQDN, the folder clusters/<fqdn>/
	Pack string // the provider pack of this Sovereign (CLOUD_PROVIDER)
	// Primary returns the primary region's id. Only the primary region runs
	// provider-opentofu and the composition function, so a pool is added in
	// no other region.
	Primary func() (string, bool)
	// Clients returns the client of the cluster this API runs in, the primary
	// region's: its nodes decide whether a pool is empty and whether every node
	// names its machine at the cloud, and it holds the record of the join token
	// of the pools with bounds.
	Clients func() (kubernetes.Interface, error)
	K3s     *OwnK3s // whether the own registry holds the k3s of a new machine
}

// Pool is one committed pool.
type Pool struct {
	Region   string `json:"region"`
	Name     string `json:"name"`
	Path     string `json:"path"`
	Flavor   string `json:"flavor,omitempty"`
	Zone     string `json:"zone"`
	Replicas int    `json:"replicas"` // with bounds: the size the pool started with
	*PoolBounds
	Error string `json:"error,omitempty"` // the file is not a NodePool this route reads
}

// PoolBounds are the smallest and the largest size of a pool that the region's
// autoscaler sizes; a pool without them has a fixed count.
type PoolBounds struct {
	Min int `json:"minReplicas"`
	Max int `json:"maxReplicas"`
}

func (k *PoolsRoute) primary() (string, bool) {
	if k.Primary == nil {
		return "", false
	}
	id, ok := k.Primary()
	return id, ok && id != ""
}

func (k *PoolsRoute) poolPath(region, name string) string {
	return "clusters/" + k.FQDN + "/regions/" + region + "/" + NodePoolsDir + "/" + name + ".yaml"
}

func (k *PoolsRoute) scope(region string) gitwrite.Scope {
	return gitwrite.RegionPlatform(k.FQDN, []string{"infrastructure"}, []string{region})
}

// scalingScope also reaches the region's variables document.
func (k *PoolsRoute) scalingScope(region string) gitwrite.Scope {
	return gitwrite.RegionPlatform(k.FQDN, []string{"infrastructure", "root"}, []string{region})
}

// List handles GET /api/v1/sovereign/pools.
func (k *PoolsRoute) List(w http.ResponseWriter, r *http.Request) {
	if auth.ClaimsFromContext(r.Context()) == nil {
		kitKeyRefuse(w, http.StatusUnauthorized, "unauthenticated", "", "the pools are read by a signed-in session")
		return
	}
	if !k.configured(w) {
		return
	}
	ctx := r.Context()
	regions, err := gitwrite.Regions(ctx, k.Git, FleetRepo, k.FQDN)
	if err != nil {
		gitRefuse(w, "list the regions", err)
		return
	}
	pools := []Pool{}
	for _, region := range regions {
		dir := "clusters/" + k.FQDN + "/regions/" + region + "/" + NodePoolsDir
		entries, err := k.Git.List(ctx, k.scope(region), FleetRepo, dir)
		if err != nil {
			gitRefuse(w, "list "+dir, err)
			return
		}
		for _, e := range entries {
			if e.IsDir || !strings.HasSuffix(e.Path, ".yaml") {
				continue
			}
			p := Pool{Region: region, Name: strings.TrimSuffix(path.Base(e.Path), ".yaml"), Path: e.Path}
			content, _, err := k.Git.Read(ctx, k.scope(region), FleetRepo, e.Path)
			if err != nil {
				gitRefuse(w, "read "+e.Path, err)
				return
			}
			if spec, err := readNodePool(content, p.Name); err != nil {
				p.Error = err.Error()
			} else {
				p.Flavor, p.Zone, p.Replicas, p.PoolBounds = spec.flavor, spec.zone, spec.replicas, spec.bounds
			}
			pools = append(pools, p)
		}
	}
	body := map[string]any{"pack": k.Pack, "regions": regions, "pools": pools}
	if id, ok := k.primary(); ok {
		body["primary"] = id
	}
	if limits, ok := k.poolLimits(); ok {
		body["flavorRule"] = limits.FlavorRule
		body["maxReplicas"] = limits.MaxReplicas
		if len(limits.Flavors) > 0 {
			body["flavors"] = limits.Flavors
		}
		if _, scales := k.scaler(); scales {
			token, refused := k.joinToken(ctx)
			body["bounds"] = refused == ""
			if refused != "" {
				body["boundsRefused"] = refused
			}
			if end := token.Expires(); !end.IsZero() {
				body["joinTokenExpires"] = end.UTC().Format(time.RFC3339)
			}
		} else {
			body["bounds"] = false
		}
	}
	writeJSON(w, http.StatusOK, body)
}

// Put handles PUT /api/v1/sovereign/pools/{region}/{name}.
func (k *PoolsRoute) Put(w http.ResponseWriter, r *http.Request) {
	claims, region, name, ok := k.ownerAndName(w, r, "a pool is set by a session of tier owner")
	if !ok {
		return
	}
	var req struct {
		Replicas *int    `json:"replicas"`
		Flavor   *string `json:"flavor"`
		Zone     *string `json:"zone"`
		Min      *int    `json:"minReplicas"`
		Max      *int    `json:"maxReplicas"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxPoolBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		kitKeyRefuse(w, http.StatusBadRequest, "bad-body", "", err.Error())
		return
	}
	pack, ok := k.poolLimits()
	if !ok {
		kitKeyRefuse(w, http.StatusConflict, "no-pool-template", "", fmt.Sprintf("the provider pack %q of this Sovereign offers no node pool template, so no pool is added on it", k.Pack))
		return
	}
	if req.Replicas == nil || *req.Replicas < 0 || *req.Replicas > pack.MaxReplicas {
		kitKeyRefuse(w, http.StatusBadRequest, "bad-replicas", "replicas", fmt.Sprintf("replicas is a whole number from 0 to %d on the pack %s", pack.MaxReplicas, k.Pack))
		return
	}
	var bounds *PoolBounds
	if req.Min != nil || req.Max != nil {
		if _, ok := k.scaler(); !ok {
			kitKeyRefuse(w, http.StatusBadRequest, "no-pool-bounds", "maxReplicas", fmt.Sprintf("a pool on the pack %s has a fixed count: the pack has no autoscaler for pools set by commit", k.Pack))
			return
		}
		if req.Min == nil || req.Max == nil || *req.Min < 0 || *req.Min > *req.Max || *req.Max > pack.MaxReplicas {
			kitKeyRefuse(w, http.StatusBadRequest, "bad-bounds", "maxReplicas", fmt.Sprintf("minReplicas and maxReplicas are given together, whole numbers from 0 to %d, the smallest not above the largest", pack.MaxReplicas))
			return
		}
		bounds = &PoolBounds{Min: *req.Min, Max: *req.Max}
		if bounds.Max != 0 {
			if _, refused := k.joinToken(r.Context()); refused != "" {
				kitKeyRefuse(w, http.StatusBadRequest, "no-pool-bounds", "maxReplicas", refused)
				return
			}
		}
		if *req.Replicas < bounds.Min || *req.Replicas > bounds.Max {
			kitKeyRefuse(w, http.StatusBadRequest, "bad-replicas", "replicas", fmt.Sprintf("replicas is the size the pool starts with, from minReplicas %d to maxReplicas %d", bounds.Min, bounds.Max))
			return
		}
	}
	if req.Flavor != nil && !pack.AcceptsFlavor(*req.Flavor) {
		kitKeyRefuse(w, http.StatusBadRequest, "bad-flavor", "flavor", fmt.Sprintf("the flavor of a pool on the pack %s is %s", k.Pack, pack.FlavorRule))
		return
	}
	if req.Zone != nil && *req.Zone != "" && !poolZone.MatchString(*req.Zone) {
		kitKeyRefuse(w, http.StatusBadRequest, "bad-zone", "zone", "zone is empty (the region's) or a zone name of letters, digits, '-', '_' and '.'")
		return
	}
	if !k.configured(w) {
		return
	}
	ctx := r.Context()
	if !k.knownRegion(w, r, region) {
		return
	}
	primary, ok := k.primary()
	if !ok {
		kitKeyRefuse(w, http.StatusConflict, "primary-unknown", "", "this API does not know the primary region (SOVEREIGN_REGIONS_JSON or SOVEREIGN_PRIMARY_REGION)")
		return
	}
	if region != primary {
		kitKeyRefuse(w, http.StatusBadRequest, "secondary-region", "region", "region "+region+" is not the primary region "+primary+": a secondary region runs neither provider-opentofu nor the composition function, so a pool there never composes")
		return
	}
	scope := k.scope(region)
	file := k.poolPath(region, name)
	change := gitwrite.Change{Scope: scope, Repo: FleetRepo, ChangeID: gitwrite.NewChangeID(), Via: gitwrite.ViaAPI}
	if claims.Email != "" {
		change.Author = gitwrite.Identity{Name: claims.Email, Email: claims.Email}
	}
	content, sha, err := k.Git.Read(ctx, scope, FleetRepo, file)
	var out []byte
	makes := true // the change can make a machine
	switch {
	case errors.Is(err, gitwrite.ErrNotFound):
		if req.Flavor == nil {
			kitKeyRefuse(w, http.StatusBadRequest, "bad-flavor", "flavor", "a new pool names its flavor: "+pack.FlavorRule)
			return
		}
		if bounds != nil {
			if _, refused := k.joinToken(ctx); refused != "" {
				kitKeyRefuse(w, http.StatusBadRequest, "no-pool-bounds", "maxReplicas", refused)
				return
			}
		}
		// The file must still be absent at the commit: another writer that
		// adds the same pool in between makes the commit 409.
		sha = gitwrite.AbsentSHA
		if owner, err := k.takenBy(r, region, name); err != nil {
			gitRefuse(w, "list "+InfrastructureDir, err)
			return
		} else if owner != "" {
			kitKeyRefuse(w, http.StatusConflict, "name-taken", "name", fmt.Sprintf("%q is the name of %s, whose Workspace in %s has that name; a pool takes another name", name, owner, nodePoolNamespace))
			return
		}
		zone := ""
		if req.Zone != nil {
			zone = *req.Zone
		}
		if out, err = renderNodePool(name, *req.Flavor, zone, *req.Replicas, bounds, change.ChangeID); err != nil {
			kitKeyRefuse(w, http.StatusInternalServerError, "render-failed", "", err.Error())
			return
		}
		change.Summary = fmt.Sprintf("pools: add %s/%s with %s", region, name, poolSize(*req.Replicas, bounds))
	case err != nil:
		gitRefuse(w, "read "+file, err)
		return
	default:
		spec, err := readNodePool(content, name)
		if err != nil {
			kitKeyRefuse(w, http.StatusConflict, "bad-document", "", file+": "+err.Error())
			return
		}
		if req.Flavor != nil && *req.Flavor != spec.flavor {
			kitKeyRefuse(w, http.StatusConflict, "fixed-at-creation", "flavor", fmt.Sprintf("the flavor of pool %s is %s and is fixed at creation; add a new pool and remove this one", name, spec.flavor))
			return
		}
		if req.Zone != nil && *req.Zone != spec.zone {
			kitKeyRefuse(w, http.StatusConflict, "fixed-at-creation", "zone", fmt.Sprintf("the zone of pool %s is %q and is fixed at creation; add a new pool and remove this one", name, spec.zone))
			return
		}
		if (bounds != nil) != (spec.bounds != nil) {
			kitKeyRefuse(w, http.StatusConflict, "fixed-at-creation", "maxReplicas", fmt.Sprintf("pool %s was created with %s, and whether a pool has bounds is fixed at creation; add a new pool and remove this one", name, poolSize(spec.replicas, spec.bounds)))
			return
		}
		makes = *req.Replicas > spec.replicas || bounds != nil && bounds.Max > spec.bounds.Max
		if out, err = setPoolSize(content, spec, *req.Replicas, bounds, change.ChangeID); err != nil {
			kitKeyRefuse(w, http.StatusConflict, "bad-document", "", file+": "+err.Error())
			return
		}
		change.Summary = fmt.Sprintf("pools: set %s/%s to %s", region, name, poolSize(*req.Replicas, bounds))
	}
	if makes {
		if f := k.K3s.refuseMissing(ctx, ""); f != nil {
			f.send(w)
			return
		}
	}
	change.Files = []gitwrite.FileChange{{Path: file, Op: gitwrite.OpUpsert, Content: out, IfMatch: sha}}
	if bounds != nil {
		if s, ok := k.scaler(); ok {
			on, _ := s.NodePoolScaling()
			vars, ok := k.readVariables(w, r, region)
			if !ok {
				return
			}
			switched, ok := vars.switchScaling(w, &change, on, sha == gitwrite.AbsentSHA)
			if !ok || switched && !k.nodesNameMachines(w, r) {
				return
			}
		}
	}
	k.commit(w, r, change, region, name)
}

// Delete handles DELETE /api/v1/sovereign/pools/{region}/{name}. A pool of
// the primary region is removed only at count 0 (with bounds: a largest size of
// 0), so that a removal never takes running nodes at once; a pool of a secondary region never composed
// and is removed as it is.
func (k *PoolsRoute) Delete(w http.ResponseWriter, r *http.Request) {
	claims, region, name, ok := k.ownerAndName(w, r, "a pool is removed by a session of tier owner")
	if !ok {
		return
	}
	if !k.configured(w) {
		return
	}
	if !k.knownRegion(w, r, region) {
		return
	}
	scope := k.scope(region)
	file := k.poolPath(region, name)
	content, sha, err := k.Git.Read(r.Context(), scope, FleetRepo, file)
	if errors.Is(err, gitwrite.ErrNotFound) {
		kitKeyRefuse(w, http.StatusNotFound, "no-pool", "name", "region "+region+" holds no pool "+name)
		return
	} else if err != nil {
		gitRefuse(w, "read "+file, err)
		return
	}
	spec, err := readNodePool(content, name)
	if err != nil {
		kitKeyRefuse(w, http.StatusConflict, "bad-document", "", file+": "+err.Error())
		return
	}
	primary, known := k.primary()
	if spec.bounds != nil && spec.bounds.Max != 0 && (!known || region == primary) {
		kitKeyRefuse(w, http.StatusConflict, "pool-not-empty", "maxReplicas", fmt.Sprintf("pool %s may hold up to %d nodes; set its bounds and its count to 0, wait for its nodes to leave, then remove it", name, spec.bounds.Max))
		return
	}
	if spec.replicas != 0 && (!known || region == primary) {
		kitKeyRefuse(w, http.StatusConflict, "pool-not-empty", "replicas", fmt.Sprintf("pool %s has %d nodes; set its count to 0, wait for its nodes to leave, then remove it", name, spec.replicas))
		return
	}
	s, scales := k.scaler()
	bounded := scales && spec.bounds != nil && known && region == primary
	if bounded && !k.poolIsEmpty(w, r, s.NodePoolLabel(), name) {
		return
	}
	change := gitwrite.Change{Scope: scope, Repo: FleetRepo, Summary: fmt.Sprintf("pools: remove %s/%s", region, name), ChangeID: gitwrite.NewChangeID(), Via: gitwrite.ViaAPI,
		Files: []gitwrite.FileChange{{Path: file, Op: gitwrite.OpDelete, IfMatch: sha}}}
	if claims.Email != "" {
		change.Author = gitwrite.Identity{Name: claims.Email, Email: claims.Email}
	}
	if bounded {
		// The document is read before the pools are listed: a pool that is
		// added after the list changes it, and this commit is then refused.
		vars, ok := k.readVariables(w, r, region)
		if !ok {
			return
		}
		more, err := k.otherBounded(r, region, name)
		if err != nil {
			gitRefuse(w, "list the pools of "+region, err)
			return
		}
		_, keys := s.NodePoolScaling()
		if more {
			keys = nil
		}
		if _, ok := vars.switchScaling(w, &change, keys, true); !ok {
			return
		}
	}
	k.commit(w, r, change, region, name)
}

// variablesDoc is a region's variables document as one request read it.
type variablesDoc struct {
	scope     gitwrite.Scope
	file, sha string
	content   []byte
}

// readVariables answers the request itself when it cannot read the document.
func (k *PoolsRoute) readVariables(w http.ResponseWriter, r *http.Request, region string) (variablesDoc, bool) {
	d := variablesDoc{scope: k.scalingScope(region), file: "clusters/" + k.FQDN + "/regions/" + region + "/" + VariablesFile}
	var err error
	d.content, d.sha, err = k.Git.Read(r.Context(), d.scope, FleetRepo, d.file)
	if errors.Is(err, gitwrite.ErrNotFound) {
		kitKeyRefuse(w, http.StatusConflict, "region-not-seeded", "region", "region "+region+" holds no "+VariablesFile+": its root is not seeded yet, so its autoscaler cannot be switched")
		return d, false
	} else if err != nil {
		gitRefuse(w, "read "+d.file, err)
		return d, false
	}
	return d, true
}

// switchScaling adds the kit keys to the change, so that the pool and the
// autoscaler that sizes it land in one commit, and reports whether a key
// changed. With mark the document is written even when it holds the keys
// already: the commit library compares a file with what was read only when the
// commit changes it, and that comparison is what orders two requests. It
// answers the request itself when it cannot.
func (d variablesDoc) switchScaling(w http.ResponseWriter, change *gitwrite.Change, keys map[string]string, mark bool) (switched, ok bool) {
	out, err := d.content, error(nil)
	for key, value := range keys {
		if out, err = setKitKey(out, key, value, change.ChangeID); err != nil {
			break
		}
	}
	switched = !bytes.Equal(out, d.content)
	if err == nil && mark && !switched {
		out, err = markChange(out, change.ChangeID)
	}
	if err != nil {
		kitKeyRefuse(w, http.StatusConflict, "bad-document", "", d.file+": "+err.Error())
		return false, false
	}
	if switched || mark {
		change.Scope = d.scope
		change.Files = append(change.Files, gitwrite.FileChange{Path: d.file, Op: gitwrite.OpUpsert, Content: out, IfMatch: d.sha})
	}
	return switched, true
}

// markChange sets the annotation catalyst.openova.io/change-id of a document.
func markChange(content []byte, changeID string) ([]byte, error) {
	var doc map[string]interface{}
	if err := yaml.Unmarshal(content, &doc); err != nil {
		return nil, fmt.Errorf("not YAML: %w", err)
	}
	meta, ok := doc["metadata"].(map[string]interface{})
	if !ok {
		return nil, errors.New("a document without metadata")
	}
	annotations, _ := meta["annotations"].(map[string]interface{})
	if annotations == nil {
		annotations = map[string]interface{}{}
	}
	annotations["catalyst.openova.io/change-id"] = changeID
	meta["annotations"] = annotations
	return yaml.Marshal(doc)
}

// nodesThat returns the names of the nodes of this cluster that carry the
// label selector and that want accepts. It answers 503 itself when the nodes
// cannot be read: what is not known is never taken for a yes.
func (k *PoolsRoute) nodesThat(w http.ResponseWriter, r *http.Request, selector string, want func(providerID string) bool) ([]string, bool) {
	err := errors.New("this API has no client of its cluster")
	var cs kubernetes.Interface
	if k.Clients != nil {
		cs, err = k.Clients()
	}
	var names []string
	if err == nil {
		ctx, cancel := context.WithTimeout(r.Context(), releaseReadTimeout)
		defer cancel()
		list, lerr := cs.CoreV1().Nodes().List(ctx, metav1.ListOptions{LabelSelector: selector})
		if err = lerr; err == nil {
			for _, n := range list.Items {
				if want(n.Spec.ProviderID) {
					names = append(names, n.Name)
				}
			}
		}
	}
	if err != nil {
		kitKeyRefuse(w, http.StatusServiceUnavailable, "cluster-unreachable", "", "the nodes of this cluster cannot be read: "+err.Error())
		return nil, false
	}
	return names, true
}

// nodesNameMachines refuses the switch that lets the cloud's node program
// delete nodes while a node does not name its machine at the cloud.
func (k *PoolsRoute) nodesNameMachines(w http.ResponseWriter, r *http.Request) bool {
	names, ok := k.nodesThat(w, r, "", func(id string) bool { return id == "" })
	if ok && len(names) > 0 {
		kitKeyRefuse(w, http.StatusConflict, "node-without-machine", "maxReplicas", "these nodes do not name their machine at the cloud yet: "+strings.Join(names, ", ")+"; the first pool with bounds lets the cloud's node program delete the node of a machine that is gone, and it is added when every node names one")
		return false
	}
	return ok
}

// poolIsEmpty refuses the removal of a pool with bounds whose nodes are still
// there: its largest size is 0, but the autoscaler drains its machines one after
// the other, and the removal would end the rest at once. A pool of a fixed count
// has no machine at count 0, and nothing removes the nodes of its ended machines
// while no pool with bounds runs the cloud's node program, so it is not asked.
func (k *PoolsRoute) poolIsEmpty(w http.ResponseWriter, r *http.Request, label, name string) bool {
	names, ok := k.nodesThat(w, r, label+"="+name, func(string) bool { return true })
	if ok && len(names) > 0 {
		kitKeyRefuse(w, http.StatusConflict, "pool-not-empty", "name", fmt.Sprintf("pool %s still has the nodes %s; each is drained first, and one whose Pods fit on no other node stays until they do or are removed. Remove the pool when they are gone", name, strings.Join(names, ", ")))
		return false
	}
	return ok
}

// otherBounded reports whether the region holds a pool with bounds beside
// name. A file that is no readable pool counts as one: the autoscaler is
// switched off only when nothing can need it.
func (k *PoolsRoute) otherBounded(r *http.Request, region, name string) (bool, error) {
	entries, err := k.Git.List(r.Context(), k.scope(region), FleetRepo, "clusters/"+k.FQDN+"/regions/"+region+"/"+NodePoolsDir)
	if err != nil {
		return false, err
	}
	for _, e := range entries {
		other := strings.TrimSuffix(path.Base(e.Path), ".yaml")
		if e.IsDir || !strings.HasSuffix(e.Path, ".yaml") || other == name {
			continue
		}
		content, _, err := k.Git.Read(r.Context(), k.scope(region), FleetRepo, e.Path)
		if err != nil {
			return false, err
		}
		if spec, err := readNodePool(content, other); err != nil || spec.bounds != nil {
			return true, nil
		}
	}
	return false, nil
}

// configured answers 503 when the route cannot reach the fleet repository:
// the commit library is not configured, or the name of this Sovereign, its
// folder clusters/<fqdn>/, is not set.
func (k *PoolsRoute) configured(w http.ResponseWriter) bool {
	switch {
	case k.Git == nil:
		kitKeyRefuse(w, http.StatusServiceUnavailable, "git-not-configured", "", "the commit library is not configured on this API")
	case k.FQDN == "":
		kitKeyRefuse(w, http.StatusServiceUnavailable, "git-not-configured", "", "the name of this Sovereign (SOVEREIGN_FQDN) is not set on this API, so its folder of the fleet repository is not known")
	default:
		return true
	}
	return false
}

// ownerAndName checks the session and the pool name of a writing request.
func (k *PoolsRoute) ownerAndName(w http.ResponseWriter, r *http.Request, refusal string) (*auth.Claims, string, string, bool) {
	claims := auth.ClaimsFromContext(r.Context())
	if !SovereignOwner(claims) {
		kitKeyRefuse(w, http.StatusForbidden, "forbidden", "", refusal)
		return nil, "", "", false
	}
	name := chi.URLParam(r, "name")
	if !poolName.MatchString(name) {
		kitKeyRefuse(w, http.StatusBadRequest, "bad-name", "name", "a pool name starts with a letter and has at most 20 lower-case letters, digits and '-', the last not '-'")
		return nil, "", "", false
	}
	if reservedPoolNames[name] {
		kitKeyRefuse(w, http.StatusBadRequest, "reserved-name", "name", fmt.Sprintf("%q is the name of a Workspace of %s that is not a pool", name, nodePoolNamespace))
		return nil, "", "", false
	}
	return claims, chi.URLParam(r, "region"), name, true
}

// knownRegion refuses a region that has no folder in the fleet repository.
func (k *PoolsRoute) knownRegion(w http.ResponseWriter, r *http.Request, region string) bool {
	all, err := gitwrite.Regions(r.Context(), k.Git, FleetRepo, k.FQDN)
	if err != nil {
		gitRefuse(w, "list the regions", err)
		return false
	}
	for _, id := range all {
		if id == region {
			return true
		}
	}
	kitKeyRefuse(w, http.StatusBadRequest, "unknown-region", "region", fmt.Sprintf("%q is not a region of %s", region, k.FQDN))
	return false
}

// takenBy returns the file of another infrastructure kind of the region
// whose object has the name: each such object composes a Workspace of the
// same name in catalyst-infra, which a pool's Workspace would collide with.
func (k *PoolsRoute) takenBy(r *http.Request, region, name string) (string, error) {
	base := "clusters/" + k.FQDN + "/regions/" + region + "/" + InfrastructureDir
	kinds, err := k.Git.List(r.Context(), k.scope(region), FleetRepo, base)
	if err != nil {
		return "", err
	}
	for _, kind := range kinds {
		if !kind.IsDir {
			continue
		}
		files, err := k.Git.List(r.Context(), k.scope(region), FleetRepo, kind.Path)
		if err != nil {
			return "", err
		}
		for _, f := range files {
			if !f.IsDir && path.Base(f.Path) == name+".yaml" {
				return f.Path, nil
			}
		}
	}
	return "", nil
}

func (k *PoolsRoute) commit(w http.ResponseWriter, r *http.Request, change gitwrite.Change, region, name string) {
	res, err := k.Git.Commit(r.Context(), change)
	if err != nil {
		gitRefuse(w, "commit", err)
		return
	}
	if k.Log != nil {
		k.Log.Info("node pool set by commit", "region", region, "pool", name, "summary", change.Summary, "commit", res.Commit, "committed", res.Committed)
	}
	paths := []string{}
	for _, f := range change.Files {
		paths = append(paths, f.Path)
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"commit": res.Commit, "paths": paths})
}

type nodePoolSpec struct {
	flavor, zone string
	replicas     int
	bounds       *PoolBounds // nil: a fixed count
}

// poolSize says a pool's size in a commit summary or a refusal.
func poolSize(replicas int, b *PoolBounds) string {
	if b == nil {
		return fmt.Sprint(replicas)
	}
	return fmt.Sprintf("%d, bounds %d to %d", replicas, b.Min, b.Max)
}

// wholeCount reads a count of a pool file; false when it is no whole number
// from 0.
func wholeCount(v interface{}) (int, bool) {
	n, ok := v.(float64)
	if !ok || n < 0 || n != math.Trunc(n) || n > math.MaxInt32 {
		return 0, false
	}
	return int(n), true
}

// readNodePool reads a committed pool: a NodePool named name with a whole
// count and, when it has bounds, both of them.
func readNodePool(content []byte, name string) (nodePoolSpec, error) {
	var doc map[string]interface{}
	if err := yaml.Unmarshal(content, &doc); err != nil {
		return nodePoolSpec{}, fmt.Errorf("not YAML: %w", err)
	}
	meta, _ := doc["metadata"].(map[string]interface{})
	if doc["apiVersion"] != nodePoolAPIVersion || doc["kind"] != "NodePool" || meta["name"] != name {
		return nodePoolSpec{}, fmt.Errorf("not the NodePool %s of %s", name, nodePoolAPIVersion)
	}
	spec, _ := doc["spec"].(map[string]interface{})
	n, ok := wholeCount(spec["replicas"])
	if !ok {
		return nodePoolSpec{}, errors.New("spec.replicas is not a whole number")
	}
	var bounds *PoolBounds
	if spec["minReplicas"] != nil || spec["maxReplicas"] != nil {
		smallest, okMin := wholeCount(spec["minReplicas"])
		largest, okMax := wholeCount(spec["maxReplicas"])
		if !okMin || !okMax {
			return nodePoolSpec{}, errors.New("spec.minReplicas and spec.maxReplicas are not two whole numbers")
		}
		bounds = &PoolBounds{Min: smallest, Max: largest}
	}
	flavor, _ := spec["flavor"].(string)
	zone, _ := spec["zone"].(string)
	return nodePoolSpec{flavor: flavor, zone: zone, replicas: n, bounds: bounds}, nil
}

// renderNodePool fills the template of the pack (both packs hold the same
// document), adds the bounds when the pool has them, and adds the label app.kubernetes.io/managed-by: flux and the
// annotation catalyst.openova.io/change-id.
func renderNodePool(name, flavor, zone string, replicas int, bounds *PoolBounds, changeID string) ([]byte, error) {
	spec := map[string]interface{}{
		"zone":     zone,
		"flavor":   flavor,
		"replicas": replicas,
		"labels":   map[string]interface{}{},
		"taints":   []interface{}{},
	}
	if bounds != nil {
		spec["minReplicas"], spec["maxReplicas"] = bounds.Min, bounds.Max
	}
	return yaml.Marshal(map[string]interface{}{
		"apiVersion": nodePoolAPIVersion,
		"kind":       "NodePool",
		"metadata": map[string]interface{}{
			"name":        name,
			"namespace":   nodePoolNamespace,
			"labels":      map[string]interface{}{"app.kubernetes.io/managed-by": "flux"},
			"annotations": map[string]interface{}{"catalyst.openova.io/change-id": changeID},
		},
		"spec": spec,
	})
}

// setPoolSize returns the document with spec.replicas and the bounds of a pool
// that has them set, and the annotation catalyst.openova.io/change-id set to
// changeID. When all are already current it returns the document unchanged, so
// the commit library makes no commit.
func setPoolSize(content []byte, current nodePoolSpec, replicas int, bounds *PoolBounds, changeID string) ([]byte, error) {
	if current.replicas == replicas && (bounds == nil || *current.bounds == *bounds) {
		return content, nil
	}
	var doc map[string]interface{}
	if err := yaml.Unmarshal(content, &doc); err != nil {
		return nil, fmt.Errorf("not YAML: %w", err)
	}
	meta, _ := doc["metadata"].(map[string]interface{})
	spec, _ := doc["spec"].(map[string]interface{})
	spec["replicas"] = replicas
	if bounds != nil {
		spec["minReplicas"], spec["maxReplicas"] = bounds.Min, bounds.Max
	}
	labels, _ := meta["labels"].(map[string]interface{})
	if labels == nil {
		labels = map[string]interface{}{}
	}
	labels["app.kubernetes.io/managed-by"] = "flux"
	meta["labels"] = labels
	annotations, _ := meta["annotations"].(map[string]interface{})
	if annotations == nil {
		annotations = map[string]interface{}{}
	}
	annotations["catalyst.openova.io/change-id"] = changeID
	meta["annotations"] = annotations
	return yaml.Marshal(doc)
}
