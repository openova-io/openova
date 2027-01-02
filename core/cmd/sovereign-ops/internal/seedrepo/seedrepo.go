// Package seedrepo is the subcommand seed-repo of sovereign-ops.
//
// seed-repo commits the root of one region into the Sovereign's own Git
// repository, once. It reads from the region's cluster the ConfigMap
// flux-system/sovereign-variables, the ConfigMap flux-system/sovereign-wiring
// when the region has one, and each Kustomization of RootKustomizations, and
// writes them with a kustomization.yaml that lists
// them into clusters/<fqdn>/regions/<region>/platform/root/, in one commit
// of the commit library gitwrite (contract C4, scope RegionPlatform, module
// root). <fqdn> is the value SOVEREIGN_FQDN of the ConfigMap. As contract C4
// asks, each file holds one object, is named <metadata.name>.yaml and carries
// the label app.kubernetes.io/managed-by and the annotation
// catalyst.openova.io/change-id.
//
// Git wins once the root is there: when platform/root/kustomization.yaml
// exists, seed-repo commits nothing, so a commit made after the seed is
// never overwritten. When the folder holds files but no kustomization.yaml,
// it fails and names them. It also fails, and commits nothing, when a key of
// one of the two ConfigMaps names a secret value.
//
// SOV-650: sovereign-wiring holds the keys of the site tunnel, the mesh and the
// database pair, which the parent writes on every paired region. It becomes
// sovereign-wiring.yaml in the same commit; a region without it gets no file
// and no line.
//
// A root Kustomization of an older release carries those keys in an inline
// postBuild.substitute map instead. It is committed unchanged, on the
// Kustomization that holds it: an inline value wins over the ConfigMaps for
// that Kustomization alone, so moving it into one would change the others.
// The run fails, and commits nothing, when an inline value is not a string or
// an inline key names a secret value; the error names the key, never the value.
//
// The parent writes the tunnel in passes, the first with no peer, and the mesh
// keys only when the tunnel answers in both directions. While the region has
// the tunnel but not the mesh key, the run is transient and commits nothing:
// Git would keep putting an unfinished tunnel back.
//
// SOV-510: with them it commits the catalogue source as the first boot created
// it, the OCIRepository flux-system/catalog (source-catalog.yaml), which reads
// the kit artifact and verifies it with the Secret flux-system/release-signing-key.
// That Secret is not committed: the commit library refuses every Secret object
// (contract C4), and the one the first boot created stays. A region whose first
// boot predates the kit artifact has no catalog and commits none.
//
// FND-142: the Job runs in the writer region only and seeds every region
// (SeedRegions, peers.go). A follower's root comes from the follower's own
// cluster, read through the kubeconfig the Secret
// catalyst/cutover-secondary-kubeconfigs holds for it, the peer access the last
// cutover step already uses. Every region's root is read before anything is
// committed, and all of them go into one commit: a follower that cannot be
// read fails the run, naming the region, and nothing is committed.
package seedrepo

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/firstboot"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/controllers/pkg/upstream/rings"
	"sigs.k8s.io/yaml"
)

// RootKustomizations are the Kustomizations in flux-system that the first
// boot creates. One that is absent (infrastructure-providers exists in the
// primary region only) is skipped.
var RootKustomizations = []string{"bootstrap-kit", "bootstrap-kit-crs", "sovereign-tls", "infrastructure-providers"}

// secretSuffixes and secretNameExceptions are rule 5 of contract C5: a key
// whose name ends in one of the suffixes names a secret value, except the
// listed names. They copy secretSuffixes and SecretNameExceptions of
// core/controllers/pkg/upstream, which this module does not import (it would
// bring the controller runtime into the image); TestRule5MatchesUpstream
// fails when the two differ.
var secretSuffixes = []string{"_KEY", "_TOKEN", "_PASSWORD", "_SECRET_VALUE"}
var secretNameExceptions = []string{"RELEASE_PUBLIC_KEY_B64", "SOVEREIGN_REGION_KEY"}

// dropMetadata, dropAnnotations and dropLabels are the metadata that the API
// server, a client or the first-boot root writes. They never go into Git. The
// annotation ssa: IfNotPresent tells the first-boot root to let go of an
// object that exists; in Git it would make Flux skip the committed object as
// well. wiring-requested says which wiring the Sovereign's API last asked a
// Kustomization to reconcile for; in Git it would put an old answer back. The
// two labels name the Kustomization that applied the live object,
// which is not the one that applies the committed object.
var dropMetadata = []string{"managedFields", "resourceVersion", "uid", "creationTimestamp", "generation",
	"selfLink", "finalizers", "ownerReferences", "deletionTimestamp", "deletionGracePeriodSeconds"}
var dropAnnotations = []string{"kubectl.kubernetes.io/last-applied-configuration", "reconcile.fluxcd.io/requestedAt",
	"kustomize.toolkit.fluxcd.io/ssa", "catalyst.openova.io/wiring-requested"}
var dropLabels = []string{"kustomize.toolkit.fluxcd.io/name", "kustomize.toolkit.fluxcd.io/namespace"}

// Cluster reads one object of the region's cluster. It returns nil and no
// error when the object does not exist, and an error that wraps
// ops.ErrTransient when the cluster did not answer.
type Cluster interface {
	Get(ctx context.Context, apiVersion, kind, namespace, name string) (map[string]interface{}, error)
}

// Seed runs seed-repo for one region. newWriter returns the commit library
// client for the Sovereign with the given FQDN. The evidence names the
// commit and each file written, or the file that shows the root is seeded.
func Seed(ctx context.Context, c Cluster, newWriter func(fqdn string) (gitwrite.Writer, error), region string, repo gitwrite.Repo) ([]string, error) {
	changeID := gitwrite.NewChangeID()
	r, err := readRoot(ctx, c, newWriter, region, repo, changeID)
	if err != nil {
		return nil, err
	}
	return commitRoots(ctx, []seedRoot{r}, repo, changeID)
}

// seedRoot is the root of one region as read from its cluster and not yet
// committed: either seeded (the evidence that its kustomization.yaml exists,
// and no file) or the files to write into its empty folder.
type seedRoot struct {
	region, fqdn, dir, seeded string
	w                         gitwrite.Writer
	files                     []gitwrite.FileChange
}

// commitSummary is the first line of the seed's commit. It is fixed: gitwrite
// refuses more than 72 characters, and the names of a Sovereign and of its
// regions have no such limit. The trailer Seeded-Roots names the folders.
const commitSummary = "seed-repo: write the root of each region not seeded yet"

// commitRoots writes the files of every root not seeded yet in ONE commit,
// so a seed is whole or absent. Nothing is committed when every root is
// seeded already. The evidence names the commit and each file written, then
// each root seeded already.
func commitRoots(ctx context.Context, roots []seedRoot, repo gitwrite.Repo, changeID string) ([]string, error) {
	var (
		seeded, regions, dirs []string
		files                 []gitwrite.FileChange
		w                     gitwrite.Writer
		fqdn                  string
	)
	for _, r := range roots {
		if r.seeded != "" {
			seeded = append(seeded, r.seeded)
			continue
		}
		regions, dirs, files = append(regions, r.region), append(dirs, r.dir), append(files, r.files...)
		w, fqdn = r.w, r.fqdn
	}
	if len(files) == 0 {
		return seeded, nil
	}
	ch := gitwrite.Change{Scope: gitwrite.RegionPlatform(fqdn, []string{"root"}, regions), Repo: repo, Summary: commitSummary,
		ChangeID: changeID, Via: gitwrite.ViaController, Files: files,
		Trailers: map[string]string{"Seeded-Roots": strings.Join(dirs, ", ")}}
	res, err := w.Commit(ctx, ch)
	if err != nil {
		return nil, gitError("commit "+strings.Join(dirs, ", "), err)
	}
	evidence := []string{"commit " + res.Commit}
	for _, f := range ch.Files {
		evidence = append(evidence, "wrote "+f.Path)
	}
	return append(evidence, seeded...), nil
}

// readRoot reads the root of one region from its cluster and builds the files
// that seed it, with the annotation change-id changeID; it commits nothing.
func readRoot(ctx context.Context, c Cluster, newWriter func(fqdn string) (gitwrite.Writer, error), region string,
	repo gitwrite.Repo, changeID string) (seedRoot, error) {
	vars, err := c.Get(ctx, "v1", "ConfigMap", "flux-system", "sovereign-variables")
	if err != nil {
		return seedRoot{}, fmt.Errorf("read ConfigMap flux-system/sovereign-variables: %w", err)
	}
	data, _ := vars["data"].(map[string]interface{})
	fqdn, _ := data["SOVEREIGN_FQDN"].(string)
	if vars == nil || fqdn == "" {
		return seedRoot{}, errors.New("ConfigMap flux-system/sovereign-variables does not exist or has no value SOVEREIGN_FQDN")
	}
	scope := gitwrite.RegionPlatform(fqdn, []string{"root"}, []string{region})
	if len(scope.Prefixes) != 1 {
		return seedRoot{}, fmt.Errorf("%q and %q do not name one region folder", fqdn, region)
	}
	dir := scope.Prefixes[0]
	w, err := newWriter(fqdn)
	if err != nil {
		return seedRoot{}, err
	}
	if _, sha, err := w.Read(ctx, scope, repo, dir+"kustomization.yaml"); err == nil {
		return seedRoot{region: region, seeded: "seeded already: " + dir + "kustomization.yaml is blob " + sha}, nil
	} else if !errors.Is(err, gitwrite.ErrNotFound) {
		return seedRoot{}, gitError("read "+dir+"kustomization.yaml", err)
	}
	entries, err := w.List(ctx, scope, repo, dir)
	if err != nil {
		return seedRoot{}, gitError("list "+dir, err)
	}
	if len(entries) > 0 {
		var names []string
		for _, e := range entries {
			names = append(names, e.Path)
		}
		sort.Strings(names)
		return seedRoot{}, fmt.Errorf("%s holds %s but no kustomization.yaml; seed-repo writes only into an empty folder", dir, strings.Join(names, ", "))
	}
	built := seedRoot{region: region, fqdn: fqdn, dir: dir, w: w}
	var resources []interface{}
	add := func(name string, obj map[string]interface{}) error {
		b, err := yaml.Marshal(obj)
		if err != nil {
			return fmt.Errorf("encode %s: %w", name, err)
		}
		built.files = append(built.files, gitwrite.FileChange{Path: dir + name, Op: gitwrite.OpUpsert, Content: b, IfMatch: gitwrite.AbsentSHA})
		resources = append(resources, name)
		return nil
	}
	cm, err := cleanConfigMap("sovereign-variables", vars, changeID)
	if err != nil {
		return seedRoot{}, err
	}
	if err := add("sovereign-variables.yaml", cm); err != nil {
		return seedRoot{}, err
	}
	wiring, err := c.Get(ctx, "v1", "ConfigMap", "flux-system", "sovereign-wiring")
	if err != nil {
		return seedRoot{}, fmt.Errorf("read ConfigMap flux-system/sovereign-wiring: %w", err)
	}
	if wiring != nil {
		cm, err := cleanConfigMap("sovereign-wiring", wiring, changeID)
		if err != nil {
			return seedRoot{}, err
		}
		if err := add("sovereign-wiring.yaml", cm); err != nil {
			return seedRoot{}, err
		}
	}
	cat, err := c.Get(ctx, "source.toolkit.fluxcd.io/v1", "OCIRepository", "flux-system", "catalog")
	if err != nil {
		return seedRoot{}, fmt.Errorf("read OCIRepository flux-system/catalog: %w", err)
	}
	if cat != nil {
		if err := add("source-catalog.yaml", withPullSecret(clean(cat, changeID), vars)); err != nil {
			return seedRoot{}, err
		}
	}
	for _, name := range RootKustomizations {
		obj, err := c.Get(ctx, "kustomize.toolkit.fluxcd.io/v1", "Kustomization", "flux-system", name)
		if err != nil {
			return seedRoot{}, fmt.Errorf("read Kustomization flux-system/%s: %w", name, err)
		}
		if obj == nil {
			continue
		}
		if err := checkInline(name, obj); err != nil {
			return seedRoot{}, err
		}
		out := clean(obj, changeID)
		if name == "bootstrap-kit" {
			if !tunnelFinished(wiring, obj) {
				return seedRoot{}, ops.Transient(fmt.Errorf("the site tunnel of region %s is not finished: ConfigMap flux-system/sovereign-wiring, or the inline map of Kustomization flux-system/%s, has the key %s but no %s; nothing is committed",
					region, name, tunnelEnabledKey, meshPeersKey))
			}
			if err := applyRings(out, data); err != nil {
				return seedRoot{}, err
			}
		}
		if err := add(name+".yaml", out); err != nil {
			return seedRoot{}, err
		}
	}
	if err := add("kustomization.yaml", map[string]interface{}{"apiVersion": "kustomize.config.k8s.io/v1beta1",
		"kind": "Kustomization", "resources": resources}); err != nil {
		return seedRoot{}, err
	}
	return built, nil
}

// withPullSecret names the kit's pull Secret in the source catalog where the
// first boot of an independent Sovereign's machine named its own: the kit has
// rendered that Secret by now, and it alone follows a new login of the registry.
func withPullSecret(cat, vars map[string]interface{}) map[string]interface{} {
	spec, _ := cat["spec"].(map[string]interface{})
	if secret, _ := spec["secretRef"].(map[string]interface{}); secret["name"] == firstboot.KitPullSecret {
		data, _ := vars["data"].(map[string]interface{})
		name, _ := data["REGISTRY_PULL_SECRET"].(string)
		spec["secretRef"] = map[string]interface{}{"name": cmp.Or(name, "ghcr-pull")}
	}
	return cat
}

// cleanConfigMap returns the ConfigMap name as it is committed: cleaned,
// without binaryData, and with the annotation that keeps Flux from substituting
// inside its values. It refuses a key that names a secret value.
func cleanConfigMap(name string, obj map[string]interface{}, changeID string) (map[string]interface{}, error) {
	data, _ := obj["data"].(map[string]interface{})
	keys := make([]string, 0, len(data))
	for k := range data {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if namesSecret(k) {
			return nil, fmt.Errorf("the key %s of ConfigMap flux-system/%s names a secret value; nothing is committed", k, name)
		}
	}
	cm := clean(obj, changeID)
	delete(cm, "binaryData")
	cm["metadata"].(map[string]interface{})["annotations"].(map[string]interface{})["kustomize.toolkit.fluxcd.io/substitute"] = "disabled"
	return cm, nil
}

// checkInline refuses an inline postBuild.substitute of the root Kustomization
// name that must not go into Git: one that is not a map of strings, or a key
// that names a secret value. The error names the key and never prints a value.
func checkInline(name string, obj map[string]interface{}) error {
	spec, _ := obj["spec"].(map[string]interface{})
	postBuild, _ := spec["postBuild"].(map[string]interface{})
	raw, ok := postBuild["substitute"]
	if !ok {
		return nil
	}
	inline, ok := raw.(map[string]interface{})
	if !ok {
		return fmt.Errorf("the inline postBuild.substitute of Kustomization flux-system/%s is not a map; nothing is committed", name)
	}
	keys := make([]string, 0, len(inline))
	for k := range inline {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if namesSecret(k) {
			return fmt.Errorf("the inline substitute key %s of Kustomization flux-system/%s names a secret value; nothing is committed", k, name)
		}
		if _, ok := inline[k].(string); !ok {
			return fmt.Errorf("the inline substitute key %s of Kustomization flux-system/%s is not a string; nothing is committed", k, name)
		}
	}
	return nil
}

// The keys that show how far the parent is with the site
// tunnel (package sitetunnel of catalyst-api): it writes the first with the
// tunnel's first pass, the second last, when the tunnel answers both ways.
const (
	tunnelEnabledKey = "SITE_TUNNEL_ENABLED"
	meshPeersKey     = "CILIUM_MESH_PEERS_JSON"
)

// tunnelFinished reports whether the region has no site tunnel, or one the
// parent has finished. Each key is read from the ConfigMap sovereign-wiring
// (nil when the region has none) and, where that has not the key, from the
// inline map of the Kustomization bootstrap-kit.
func tunnelFinished(wiring, kit map[string]interface{}) bool {
	data, _ := wiring["data"].(map[string]interface{})
	spec, _ := kit["spec"].(map[string]interface{})
	postBuild, _ := spec["postBuild"].(map[string]interface{})
	inline, _ := postBuild["substitute"].(map[string]interface{})
	value := func(key string) string {
		if v, ok := data[key].(string); ok {
			return v
		}
		v, _ := inline[key].(string)
		return v
	}
	return value(tunnelEnabledKey) != "true" || value(meshPeersKey) != ""
}

// namesSecret reports whether rule 5 of contract C5 refuses the key name.
func namesSecret(key string) bool {
	for _, e := range secretNameExceptions {
		if key == e {
			return false
		}
	}
	for _, s := range secretSuffixes {
		if strings.HasSuffix(key, s) {
			return true
		}
	}
	return false
}

// clean returns a copy of obj without status and the fields of
// dropMetadata, dropAnnotations and dropLabels, with the label
// app.kubernetes.io/managed-by flux and the annotation
// catalyst.openova.io/change-id that every committed object carries.
func clean(obj map[string]interface{}, changeID string) map[string]interface{} {
	out, meta, labels, annotations := map[string]interface{}{}, map[string]interface{}{}, map[string]interface{}{}, map[string]interface{}{}
	for k, v := range obj {
		out[k] = v
	}
	delete(out, "status")
	m, _ := obj["metadata"].(map[string]interface{})
	for k, v := range m {
		meta[k] = v
	}
	for _, k := range dropMetadata {
		delete(meta, k)
	}
	l, _ := m["labels"].(map[string]interface{})
	for k, v := range l {
		labels[k] = v
	}
	for _, k := range dropLabels {
		delete(labels, k)
	}
	a, _ := m["annotations"].(map[string]interface{})
	for k, v := range a {
		annotations[k] = v
	}
	for _, k := range dropAnnotations {
		delete(annotations, k)
	}
	labels["app.kubernetes.io/managed-by"] = "flux"
	annotations["catalyst.openova.io/change-id"] = changeID
	meta["labels"], meta["annotations"] = labels, annotations
	out["metadata"] = meta
	return out
}

// applyRings sets on the committed Kustomization bootstrap-kit the one delete
// patch for the rings that the key RINGS_DISABLED_JSON of the ConfigMap lists
// (SOV-765, one patch since SOV-153), and drops the ring patches the key no
// longer lists, so the committed kit switches off what the first boot
// switched off. A value that
// is not a list of switchable rings fails and nothing is committed. The spec
// is copied first: the object read from the cluster is never changed.
func applyRings(kit map[string]interface{}, data map[string]interface{}) error {
	raw, _ := data[rings.Key].(string)
	disabled, err := rings.Parse(raw)
	if err != nil {
		return fmt.Errorf("ConfigMap flux-system/sovereign-variables: %w; nothing is committed", err)
	}
	spec := map[string]interface{}{}
	if s, ok := kit["spec"].(map[string]interface{}); ok {
		for k, v := range s {
			spec[k] = v
		}
	}
	kit["spec"] = spec
	if err := rings.Apply(kit, disabled); err != nil {
		return fmt.Errorf("the Kustomization flux-system/bootstrap-kit: %w; nothing is committed", err)
	}
	return nil
}

// gitError describes a failed call to the commit library. A Git server that
// did not answer, and a file another writer created first, may be retried.
func gitError(what string, err error) error {
	err = fmt.Errorf("%s: %w", what, err)
	if errors.Is(err, gitwrite.ErrUnavailable) || gitwrite.IsConflict(err) {
		return ops.Transient(err)
	}
	return err
}
