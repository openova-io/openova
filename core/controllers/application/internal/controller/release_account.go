package controller

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	topo "github.com/openova-io/openova/core/controllers/application/internal/render"
	"github.com/openova-io/openova/core/controllers/pkg/gitea"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/controllers/pkg/regionfile"
	"github.com/openova-io/openova/core/controllers/pkg/upstream"
	"github.com/openova-io/openova/core/controllers/pkg/validate"
)

// commitReleaseAccount commits the account the Application's releases run as
// into the folder of every region they are placed in. It is a commit of its
// own, before the releases': a release never reaches a region ahead of its
// account. The file is the same for every Application of the namespace, so a
// second Application writes nothing, and no Application's removal removes it.
func (r *Reconciler) commitReleaseAccount(ctx context.Context, namespace, org, repo, branch string, files map[string][]byte) error {
	data, err := topo.ReleaseAccountFile(namespace)
	if err != nil {
		return err
	}
	var changes []gitwrite.FileChange
	for _, region := range r.Cfg.Regions.IDs() {
		if _, placed := files[region]; placed {
			changes = append(changes, gitwrite.FileChange{Path: topo.ReleaseAccountPath(region, namespace), Op: gitwrite.OpUpsert, Content: data})
		}
	}
	msg := "application-controller: release account of " + namespace
	if err := r.commitFiles(ctx, gitwrite.OrgRendered(), org, repo, branch, msg, changes); err != nil {
		return fmt.Errorf("commit the release account of %s: %w", namespace, err)
	}
	return nil
}

// unnamedParameters returns the parameters the Blueprint's schema does not
// name and the platform does not write itself, in two lists: those to refuse,
// and those the Application already runs with.
//
// The second list exists because parameters were not always judged: an
// Application installed before may hold a value the schema never named. Its
// release runs with that value, which stands in its committed file. Such a
// value keeps its effect as long as it is unchanged, and the status says so. A
// new name, or a changed value under an unnamed one, is refused.
func (r *Reconciler) unnamedParameters(ctx context.Context, app, org, bp *unstructured.Unstructured, orgRef string, spec appSpec, registry upstream.ImageRegistry) (refused, standing []string, err error) {
	bpSpec, _, _ := unstructured.NestedMap(bp.Object, "spec")
	schema, _ := bpSpec["configSchema"].(map[string]interface{})
	visibility, _ := bpSpec["visibility"].(string)
	unnamed := validate.Unnamed(schema, visibility, spec.Parameters, validate.PlatformParameters(spec.BlueprintName, bpSpec))
	if len(unnamed) == 0 {
		return nil, nil, nil
	}
	orgSlug := orgRef
	if s, _, _ := unstructured.NestedString(org.Object, "spec", "slug"); s != "" {
		orgSlug = s
	}
	committed, _, err := r.committedRelease(ctx, orgSlug, app)
	if err != nil {
		return nil, nil, err
	}
	// The committed values passed the same two steps, so the values are
	// compared as a chart receives them, before and after the cutover.
	want := withoutContractValues(registry.RewriteValues(spec.Parameters))
	have := registry.RewriteValues(committed)
	for _, path := range unnamed {
		w, inWant := validate.AtPath(want, path)
		h, inHave := validate.AtPath(have, path)
		if inWant && inHave && carries(h, w) {
			standing = append(standing, path)
		} else {
			refused = append(refused, path)
		}
	}
	return refused, standing, nil
}

// committedRelease is the chart of the Application's release and its values as
// its region files hold them; "" and nil when no region has a file. The legs of
// an Application share both, so the first file answers for all.
func (r *Reconciler) committedRelease(ctx context.Context, orgSlug string, app *unstructured.Unstructured) (values map[string]interface{}, chart string, err error) {
	for _, region := range r.Cfg.Regions.IDs() {
		path := regionfile.AppPath(region, app.GetName())
		f, err := r.Gitea.GetFile(ctx, orgSlug, r.Cfg.TenantRepoName, "main", path)
		if errors.Is(err, gitea.ErrFileNotFound) || (err != nil && r.GiteaErrors != nil && (r.GiteaErrors.IsNotFound(err) || r.GiteaErrors.IsOrgNotFound(err))) {
			continue
		}
		if err != nil {
			return nil, "", fmt.Errorf("read %s: %w", path, err)
		}
		data, err := f.Decoded()
		if err != nil {
			return nil, "", fmt.Errorf("read %s: %w", path, err)
		}
		objs, err := regionfile.Parse(data)
		if err != nil {
			return nil, "", fmt.Errorf("read %s: %w", path, err)
		}
		for _, o := range objs {
			if o.GetKind() != "HelmRelease" || o.GetNamespace() != app.GetNamespace() {
				continue
			}
			if chart == "" {
				chart, _, _ = unstructured.NestedString(o.Object, "spec", "chart", "spec", "chart")
			}
			if values, ok, _ := unstructured.NestedMap(o.Object, "spec", "values"); ok {
				return values, chart, nil
			}
		}
	}
	return nil, chart, nil
}

// carries reports whether have holds everything want says. The controller adds
// keys of its own beside a parameter (global.*, openova.*), so an object is
// compared by the keys want has.
func carries(have, want interface{}) bool {
	w, ok := want.(map[string]interface{})
	if !ok {
		return reflect.DeepEqual(have, want)
	}
	h, ok := have.(map[string]interface{})
	if !ok {
		return false
	}
	for k, v := range w {
		if hv, ok := h[k]; !ok || !carries(hv, v) {
			return false
		}
	}
	return true
}

// standingNote tells the owner about the parameters the Application still runs
// with although its Blueprint does not name them.
func standingNote(blueprint string, paths []string) string {
	if len(paths) == 0 {
		return ""
	}
	return fmt.Sprintf("the Blueprint %s does not name the parameters %s, set when the Application was installed; they stay in effect unchanged, and a change of them is refused", blueprint, strings.Join(paths, ", "))
}
