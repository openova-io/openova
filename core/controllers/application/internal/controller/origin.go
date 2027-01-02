package controller

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/openova-io/openova/core/controllers/pkg/validate"
)

const (
	// ReasonBlueprintNotOffered: the Application names a Blueprint that is not
	// listed for Organizations, and nobody who may install it did.
	ReasonBlueprintNotOffered = "BlueprintNotOffered"
	// ReasonPlatformParameter: the Application holds a parameter that the
	// platform alone writes, with a value the platform did not write.
	ReasonPlatformParameter = "PlatformParameter"
	// ReasonForeignEnvironment: the Application lies in one Organization and
	// names an Environment of another.
	ReasonForeignEnvironment = "ForeignEnvironment"
)

// judgeOrigin holds an Organization's Application to the rules of the console's
// door whatever way it came in: from the console, from an order or from a
// commit in the Organization's repository, which looks the same whoever wrote
// it. It returns the reason and the message of a refusal, or "".
//
// What the platform wrote itself, and what stood when the rule came, is in the
// record the platform keeps outside Git (validate.RecordName). Nothing in the
// Organization's repository proves either, a rendered release as little as any
// other file of it. While the platform has not recorded
// what stands (validate.StandingRecordName), an Application that stands goes on
// and a change waits; nothing is refused. parameters are the Application's own,
// before the controller adds what it derives from the Organization; standing
// are paths in them that are judged elsewhere (step 6.0).
//
// The platform's own Applications, in a namespace that is no Organization's,
// are not judged.
func (r *Reconciler) judgeOrigin(ctx context.Context, app, org, bp *unstructured.Unstructured, blueprint string, parameters map[string]interface{}, standing ...string) (reason, message string, err error) {
	slug, _, _ := unstructured.NestedString(org.Object, "spec", "slug")
	if slug == "" {
		slug = org.GetName()
	}
	if ns := app.GetNamespace(); ns != slug && ns != org.GetName() {
		if _, err := r.fetchOrganization(ctx, ns); isNotFound(err) {
			return "", "", nil
		} else if err != nil {
			return "", "", fmt.Errorf("fetch the Organization of the namespace %s: %w", ns, err)
		}
		return ReasonForeignEnvironment, fmt.Sprintf("the Application lies in the Organization %s and names an Environment of the Organization %s; name an Environment of its own Organization", ns, org.GetName()), nil
	}

	bpSpec, _, _ := unstructured.NestedMap(bp.Object, "spec")
	configSchema, _ := bpSpec["configSchema"].(map[string]interface{})
	visibility, _ := bpSpec["visibility"].(string)
	own := append(r.ownValuePaths(parameters), standing...)
	var open []validate.Leaf
	for _, leaf := range validate.PlatformLeaves(blueprint, configSchema, parameters) {
		if !atOrBelowAny(leaf.Path, own) {
			open = append(open, leaf)
		}
	}
	listed := validate.Listed(visibility)
	if listed && len(open) == 0 {
		return "", "", nil
	}

	recorded, complete, err := r.applicationRecord(ctx, app)
	if err != nil {
		return "", "", err
	}
	listed = listed || recorded[validate.BlueprintDigest(blueprint)]
	var refused []string
	for _, leaf := range open {
		if !recorded[leaf.Digest] {
			refused = append(refused, leaf.Path)
		}
	}
	switch {
	case listed && len(refused) == 0:
		return "", "", nil
	case !complete && standsUnchanged(app):
		return "", "", nil
	case !complete:
		return "", "", notRecordedYet(app)
	case !listed:
		return ReasonBlueprintNotOffered, fmt.Sprintf("the Blueprint %s is not offered to Organizations; name one from the catalog, or remove this Application and ask the sovereign-admin to install the Blueprint from the console", blueprint), nil
	}
	sort.Strings(refused)
	return ReasonPlatformParameter, fmt.Sprintf("the platform alone writes the parameters %s of the Blueprint %s, and it did not write these values; give a value that was changed the one it had before, and take out of the file only what was added to it now", strings.Join(refused, ", "), blueprint), nil
}

// notRecordedYet is the answer while the platform's record is not complete. A
// pass that ends with it is Degraded, so the Application is passed again; the
// record itself is not watched.
func notRecordedYet(app *unstructured.Unstructured) error {
	return fmt.Errorf("the platform has not recorded yet what stands in the Organization %s; until it has, this change waits and a release that runs goes on", app.GetNamespace())
}

// standsUnchanged reports whether this controller delivered the Application as
// it is now: its status says so for this generation. Only the platform's
// controllers may write the status; a file in Git carries none into the
// cluster, and a changed spec is a new generation.
func standsUnchanged(app *unstructured.Unstructured) bool {
	observed, found, _ := unstructured.NestedInt64(app.Object, "status", "observedGeneration")
	if !found || observed != app.GetGeneration() {
		return false
	}
	switch phase, _, _ := unstructured.NestedString(app.Object, "status", "phase"); phase {
	case PhaseReady, PhaseProvisioning:
		return true
	case PhaseDegraded:
		_, reason, _ := readReadyCondition(app)
		return slices.Contains(deliveredButNotWell, reason)
	}
	return false
}

// deliveredButNotWell are the reasons of a Degraded Application that was
// released and does not run well. Any other reason is one of a pass that
// stopped before it released anything (markDegraded).
var deliveredButNotWell = []string{
	ReasonDownstreamFailed, ReasonBackingUnrecoverable, ReasonBackingNotReady,
	ReasonEndpointNotServing, ReasonSynchronousStandbyMissing,
}

// applicationRecord is what the platform's API recorded about what it wrote
// into the Application, and whether it has recorded what stands in the
// Application's Organization. The second is read first: with it there, a
// missing record means that the platform wrote nothing.
func (r *Reconciler) applicationRecord(ctx context.Context, app *unstructured.Unstructured) (digests map[string]bool, complete bool, err error) {
	if r.Cfg.PlatformNamespace == "" {
		return nil, false, nil
	}
	_, complete, err = r.recordData(ctx, validate.StandingRecordName(app.GetNamespace()))
	if err != nil {
		return nil, false, err
	}
	data, _, err := r.recordData(ctx, validate.RecordName(app.GetNamespace(), app.GetName()))
	if err != nil {
		return nil, false, err
	}
	digests = make(map[string]bool, len(data))
	for digest := range data {
		digests[digest] = true
	}
	return digests, complete, nil
}

func (r *Reconciler) recordData(ctx context.Context, name string) (data map[string]interface{}, found bool, err error) {
	cm, err := r.Dynamic.Resource(configMapGVR).Namespace(r.Cfg.PlatformNamespace).Get(ctx, name, metav1.GetOptions{})
	if isNotFound(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("read the record %s: %w", name, err)
	}
	data, _, _ = unstructured.NestedMap(cm.Object, "data")
	return data, true, nil
}
