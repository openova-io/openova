package controller

import (
	"context"
	"fmt"
	"sort"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	topo "github.com/openova-io/openova/core/controllers/application/internal/render"
	"github.com/openova-io/openova/core/controllers/pkg/regionfile"
	"github.com/openova-io/openova/core/controllers/pkg/validate"
)

// withReleaseFences adds the release fence (render.ReleaseFence) of every
// HelmRelease in the region files. Both render paths end in these files, so
// this one call serves the topology fan-out and the per-region path.
//
// An error means that the names the Application owns could not be read in
// full. The caller must then commit nothing: a fence that lacks the name of
// the Application's own database cuts the Application from it.
func (r *Reconciler) withReleaseFences(ctx context.Context, app, bp *unstructured.Unstructured, spec appSpec, deliveries []*unstructured.Unstructured, files map[string][]byte) (map[string][]byte, error) {
	own, err := r.ownReleaseNames(ctx, app, bp, spec, deliveries)
	if err != nil {
		return nil, err
	}
	out := make(map[string][]byte, len(files))
	for region, data := range files {
		objs, err := regionfile.Parse(data)
		if err != nil {
			return nil, err
		}
		var fences []*unstructured.Unstructured
		for _, o := range objs {
			if o.GetKind() != "HelmRelease" {
				continue
			}
			fence, err := topo.ReleaseFence(o, own)
			if err != nil {
				return nil, err
			}
			fences = append(fences, fence)
		}
		if out[region], err = regionfile.Marshal(append(objs, fences...)); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// ownReleaseNames are the label values the pods of this Application may open
// in their own namespace: its releases in every region, the instances bound
// to it in spec.dependsOn, and the CNPG Clusters of all of them.
func (r *Reconciler) ownReleaseNames(ctx context.Context, app, bp *unstructured.Unstructured, spec appSpec, deliveries []*unstructured.Unstructured) ([]string, error) {
	names := map[string]bool{}
	undeclared := false // a Blueprint whose database names only the live read knows
	var badDeclaration error
	databases := func(bp *unstructured.Unstructured, release string, values map[string]interface{}) {
		clusters, declared, err := topo.DatabaseClusterNames(bp, release, values, r.Cfg.Regions.IDs())
		if err != nil {
			badDeclaration = err
		}
		if !declared {
			undeclared = true
		}
		for _, db := range clusters {
			names[db] = true
		}
	}

	// 1. The Application itself. A release that its status records and that is
	// not rendered now still runs until Flux has pruned it.
	for _, hr := range deliveries {
		release := topo.HelmReleaseName(hr)
		names[release] = true
		values, _, _ := unstructured.NestedMap(hr.Object, "spec", "values")
		databases(bp, release, values)
	}
	for _, recorded := range recordedReleaseNames(app) {
		for _, release := range recorded {
			names[release] = true
		}
	}

	// 2. The instances bound to it. An instance in another namespace is no
	// endpoint of this one, so the fence does not concern it.
	for _, d := range spec.DependsOn {
		if d.Namespace != "" && d.Namespace != app.GetNamespace() {
			continue
		}
		if err := r.addBoundInstance(ctx, app.GetNamespace(), d.Name, deliveries, names, databases); err != nil {
			return nil, err
		}
	}

	if badDeclaration != nil {
		return nil, fmt.Errorf("release fence: %w", badDeclaration)
	}

	// 3. The Clusters that run now under one of these releases. This is what
	// answers for a Blueprint without spec.manifests.databaseClusters.
	for _, release := range sortedNames(names) {
		l, err := r.Dynamic.Resource(CNPGClusterGVR).Namespace(app.GetNamespace()).
			List(ctx, metav1.ListOptions{LabelSelector: InstanceLabel + "=" + release})
		if backingKindAbsent(err) {
			break // This Sovereign serves no CNPG Cluster.
		}
		if err != nil {
			if !undeclared {
				break // Every Blueprint declares its Clusters: the names are known.
			}
			return nil, fmt.Errorf("release fence: read the databases of release %s: %w", release, err)
		}
		for i := range l.Items {
			names[l.Items[i].GetName()] = true
		}
	}
	return sortedNames(names), nil
}

func sortedNames(set map[string]bool) []string {
	out := make([]string, 0, len(set))
	for n := range set {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// addBoundInstance adds the names of one Application that spec.dependsOn
// binds. An instance that does not exist yet contributes the names the fan-out
// would give it, the same convention the HelmRelease's own dependsOn follows.
func (r *Reconciler) addBoundInstance(ctx context.Context, namespace, name string, deliveries []*unstructured.Unstructured, names map[string]bool, databases func(bp *unstructured.Unstructured, release string, values map[string]interface{})) error {
	releases := map[string]bool{name: true}
	for _, region := range r.Cfg.Regions.IDs() {
		releases[topo.HRNameFor(name, region)] = true
	}
	for _, hr := range deliveries {
		if cluster := hr.GetLabels()[topo.LabelCluster]; cluster != "" {
			releases[topo.HRNameFor(name, cluster)] = true
		}
	}

	target, err := r.Dynamic.Resource(ApplicationGVR).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil && !isNotFound(err) {
		return fmt.Errorf("release fence: read the bound instance %s: %w", name, err)
	}
	var bp *unstructured.Unstructured
	values := map[string]interface{}{}
	if err == nil {
		for _, recorded := range recordedReleaseNames(target) {
			for _, release := range recorded {
				releases[release] = true
			}
		}
		if hr, _, _ := unstructured.NestedString(target.Object, "spec", "helmRelease", "name"); hr != "" && isBootstrapOwned(target) {
			releases[hr] = true
		}
		if ref, _, _ := unstructured.NestedString(target.Object, "spec", "blueprintRef", "name"); ref != "" {
			bp, err = r.fetchBlueprint(ctx, ref)
			if err != nil && !isNotFound(err) {
				return fmt.Errorf("release fence: read the Blueprint of the bound instance %s: %w", name, err)
			}
			if err != nil {
				bp = nil // Without its Blueprint only the live read names its databases.
			} else if v, ok, _ := unstructured.NestedMap(bp.Object, "spec", "manifests", "values"); ok {
				values = v
			}
		}
		params, _, _ := unstructured.NestedMap(target.Object, "spec", "parameters")
		values = validate.Merge(values, params)
	}
	for release := range releases {
		names[release] = true
		databases(bp, release, values)
	}
	return nil
}
