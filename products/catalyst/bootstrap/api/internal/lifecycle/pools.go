// Node pools set by commit (SOV-710).
//
// An additional node pool of a Sovereign is one file of the fleet repository,
// clusters/<fqdn>/regions/<region-id>/platform/infrastructure/nodepools/<name>.yaml
// (contract C4, scope RegionPlatform, module infrastructure): a NodePool of
// namespace catalyst-infra filled from the template of its provider pack,
// infra/providers/<pack>/workspaces/nodepool.yaml (CLD-174, CLD-175). Flux
// applies the file and the pack's Composition makes it one unit Workspace of
// the module day2/nodepool with a fixed count; there is no scaling object and
// no mode. Nothing is written to the cluster.
//
//	GET    /api/v1/sovereign/pools                  the committed pools of every region and the pack's limits
//	PUT    /api/v1/sovereign/pools/{region}/{name}  {"replicas": n, "flavor": "...", "zone": "..."} adds a pool or sets its count
//	DELETE /api/v1/sovereign/pools/{region}/{name}  removes a pool whose count is 0
//
// Only the count of a pool changes: its flavor and zone are fixed at creation
// (a new pool replaces it). PUT and DELETE need a session of tier owner (see
// SovereignOwner) and answer 202 {"commit","paths"}; 400 {"error","field"}
// for a refused name, count, flavor, zone or region; 409 when the pool cannot
// take the change or a file changed since it was read; 404 when DELETE finds
// no pool; 503 when the repository cannot be reached or the commit library is
// not configured.
package lifecycle

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"path"
	"regexp"
	"strings"

	"github.com/go-chi/chi/v5"
	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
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
}

// Pool is one committed pool.
type Pool struct {
	Region   string `json:"region"`
	Name     string `json:"name"`
	Path     string `json:"path"`
	Flavor   string `json:"flavor,omitempty"`
	Zone     string `json:"zone"`
	Replicas int    `json:"replicas"`
	Error    string `json:"error,omitempty"` // the file is not a NodePool this route reads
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
				p.Flavor, p.Zone, p.Replicas = spec.flavor, spec.zone, spec.replicas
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
	switch {
	case errors.Is(err, gitwrite.ErrNotFound):
		if req.Flavor == nil {
			kitKeyRefuse(w, http.StatusBadRequest, "bad-flavor", "flavor", "a new pool names its flavor: "+pack.FlavorRule)
			return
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
		if out, err = renderNodePool(name, *req.Flavor, zone, *req.Replicas, change.ChangeID); err != nil {
			kitKeyRefuse(w, http.StatusInternalServerError, "render-failed", "", err.Error())
			return
		}
		change.Summary = fmt.Sprintf("pools: add %s/%s with %d", region, name, *req.Replicas)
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
		if out, err = setPoolReplicas(content, spec.replicas, *req.Replicas, change.ChangeID); err != nil {
			kitKeyRefuse(w, http.StatusConflict, "bad-document", "", file+": "+err.Error())
			return
		}
		change.Summary = fmt.Sprintf("pools: set %s/%s to %d", region, name, *req.Replicas)
	}
	change.Files = []gitwrite.FileChange{{Path: file, Op: gitwrite.OpUpsert, Content: out, IfMatch: sha}}
	k.commit(w, r, change, region, name)
}

// Delete handles DELETE /api/v1/sovereign/pools/{region}/{name}. A pool of
// the primary region is removed only at count 0, so that a removal never
// takes running nodes at once; a pool of a secondary region never composed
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
	if primary, ok := k.primary(); spec.replicas != 0 && (!ok || region == primary) {
		kitKeyRefuse(w, http.StatusConflict, "pool-not-empty", "replicas", fmt.Sprintf("pool %s has %d nodes; set its count to 0, wait for its nodes to leave, then remove it", name, spec.replicas))
		return
	}
	change := gitwrite.Change{Scope: scope, Repo: FleetRepo, Summary: fmt.Sprintf("pools: remove %s/%s", region, name), ChangeID: gitwrite.NewChangeID(), Via: gitwrite.ViaAPI,
		Files: []gitwrite.FileChange{{Path: file, Op: gitwrite.OpDelete, IfMatch: sha}}}
	if claims.Email != "" {
		change.Author = gitwrite.Identity{Name: claims.Email, Email: claims.Email}
	}
	k.commit(w, r, change, region, name)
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
	writeJSON(w, http.StatusAccepted, map[string]any{"commit": res.Commit, "paths": []string{change.Files[0].Path}})
}

type nodePoolSpec struct {
	flavor, zone string
	replicas     int
}

// readNodePool reads a committed pool: a NodePool named name with a whole
// count.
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
	n, ok := spec["replicas"].(float64)
	if !ok || n < 0 || n != math.Trunc(n) || n > math.MaxInt32 {
		return nodePoolSpec{}, errors.New("spec.replicas is not a whole number")
	}
	flavor, _ := spec["flavor"].(string)
	zone, _ := spec["zone"].(string)
	return nodePoolSpec{flavor: flavor, zone: zone, replicas: int(n)}, nil
}

// renderNodePool fills the template of the pack (both packs hold the same
// document) and adds the label app.kubernetes.io/managed-by: flux and the
// annotation catalyst.openova.io/change-id.
func renderNodePool(name, flavor, zone string, replicas int, changeID string) ([]byte, error) {
	return yaml.Marshal(map[string]interface{}{
		"apiVersion": nodePoolAPIVersion,
		"kind":       "NodePool",
		"metadata": map[string]interface{}{
			"name":        name,
			"namespace":   nodePoolNamespace,
			"labels":      map[string]interface{}{"app.kubernetes.io/managed-by": "flux"},
			"annotations": map[string]interface{}{"catalyst.openova.io/change-id": changeID},
		},
		"spec": map[string]interface{}{
			"zone":     zone,
			"flavor":   flavor,
			"replicas": replicas,
			"labels":   map[string]interface{}{},
			"taints":   []interface{}{},
		},
	})
}

// setPoolReplicas returns the document with spec.replicas set and the
// annotation catalyst.openova.io/change-id set to changeID. When the count is
// already current it returns the document unchanged, so the commit library
// makes no commit.
func setPoolReplicas(content []byte, current, replicas int, changeID string) ([]byte, error) {
	if current == replicas {
		return content, nil
	}
	var doc map[string]interface{}
	if err := yaml.Unmarshal(content, &doc); err != nil {
		return nil, fmt.Errorf("not YAML: %w", err)
	}
	meta, _ := doc["metadata"].(map[string]interface{})
	spec, _ := doc["spec"].(map[string]interface{})
	spec["replicas"] = replicas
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
