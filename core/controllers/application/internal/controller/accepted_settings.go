package controller

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/dynamic"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	"github.com/openova-io/openova/core/controllers/pkg/validate"
)

// ReasonVersionUnknown: the Application names a version of its Blueprint whose
// settings are not known here, and it is new or changed.
const ReasonVersionUnknown = "BlueprintVersionUnknown"

const (
	// ConditionSettingsOffered stands on an Application that runs with a
	// setting its Blueprint does not name (False), or with settings that
	// cannot be judged (Unknown), and says which; on no other Application.
	ConditionSettingsOffered = "SettingsOffered"
	// ReasonSettingNotOffered is the reason of its False.
	ReasonSettingNotOffered = "SettingNotOffered"
)

// SettingsRecorder keeps, in the status of each Blueprint, what each version
// the catalog accepted offers (validate.AcceptedSettings). It runs on a change
// of a Blueprint, and once for each at the start of the leader, and writes only
// when the record changes.
type SettingsRecorder struct {
	Dynamic dynamic.Interface
	// Applications lists the Applications of the Blueprint called name.
	Applications func(ctx context.Context, name string) ([]unstructured.Unstructured, error)
}

// Reconcile implements reconcile.Reconciler. A conflict with another writer of
// the object is an error, so the object is read and recorded again.
func (s *SettingsRecorder) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	blueprints := s.Dynamic.Resource(BlueprintGVR)
	bp, err := blueprints.Get(ctx, req.Name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return ctrl.Result{}, nil
	}
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("read the Blueprint %s: %w", req.Name, err)
	}
	apps, err := s.Applications(ctx, req.Name)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("list the Applications of the Blueprint %s: %w", req.Name, err)
	}
	inUse := map[string]bool{}
	for _, a := range apps {
		v, _, _ := unstructured.NestedString(a.Object, "spec", "blueprintRef", "version")
		inUse[v] = true
	}
	record, changed := validate.Accept(bp.Object, inUse)
	if !changed {
		return ctrl.Result{}, nil
	}
	bp = bp.DeepCopy()
	if err := unstructured.SetNestedSlice(bp.Object, record, "status", validate.AcceptedSettings); err != nil {
		return ctrl.Result{}, fmt.Errorf("record the settings of the Blueprint %s: %w", req.Name, err)
	}
	if _, err := blueprints.UpdateStatus(ctx, bp, metav1.UpdateOptions{}); err != nil && !apierrors.IsNotFound(err) {
		return ctrl.Result{}, fmt.Errorf("record the settings of the Blueprint %s: %w", req.Name, err)
	}
	return ctrl.Result{}, nil
}

// setupSettingsRecorder registers the recorder; Applications are read through
// the index the application controller registered.
func (w *Runner) setupSettingsRecorder(mgr ctrl.Manager) error {
	cache := mgr.GetCache()
	rec := &SettingsRecorder{Dynamic: w.R.Dynamic, Applications: func(ctx context.Context, name string) ([]unstructured.Unstructured, error) {
		list := &unstructured.UnstructuredList{}
		list.SetGroupVersionKind(applicationGVK.GroupVersion().WithKind("ApplicationList"))
		err := cache.List(ctx, list, client.MatchingFields{indexBlueprintRef: name})
		return list.Items, err
	}}
	return ctrl.NewControllerManagedBy(mgr).
		Named("blueprint-settings").
		For(newObject(blueprintGVK), builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Complete(rec)
}

// judgedBlueprint returns the Blueprint as the version the Application names
// offers it. known is false when this installation holds no record of that
// version: a new or a changed Application is then refused, and one that runs
// goes on with the values it has (standsAsItRuns).
func judgedBlueprint(bp *unstructured.Unstructured, version string) (judged *unstructured.Unstructured, known bool) {
	spec, ok := validate.SpecOf(bp.Object, version)
	out := &unstructured.Unstructured{Object: make(map[string]interface{}, len(bp.Object))}
	for k, v := range bp.Object {
		out.Object[k] = v
	}
	if ok {
		out.Object["spec"] = spec
		return out, true
	}
	// No schema of another version speaks for this one.
	current, _ := bp.Object["spec"].(map[string]interface{})
	none := make(map[string]interface{}, len(current))
	for k, v := range current {
		if k != "configSchema" {
			none[k] = v
		}
	}
	out.Object["spec"] = none
	return out, false
}

// releasedSettings is the field of an Application's status that holds the
// digests (validate.Leaves) of the parameters this controller released last. The
// release file in the Organization's repository proves none of them: the commit
// that changes the Application can write that file too (ADR-0078).
const releasedSettings = "releasedSettings"

// settingDigests are the digests of the parameters, for releasedSettings.
func settingDigests(blueprint string, own map[string]interface{}) []interface{} {
	out := []interface{}{}
	for _, leaf := range validate.Leaves(blueprint, own) {
		out = append(out, leaf.Digest)
	}
	slices.SortFunc(out, func(a, b interface{}) int { return strings.Compare(a.(string), b.(string)) })
	return out
}

// releasedBefore are the digests of what this controller released last of the
// same Blueprint; released is false when the version was another.
func releasedBefore(app *unstructured.Unstructured, blueprint, version string) (digests map[string]bool, released bool) {
	name, _, _ := unstructured.NestedString(app.Object, "status", "installedBlueprint", "name")
	was, _, _ := unstructured.NestedString(app.Object, "status", "installedBlueprint", "version")
	if name != blueprint || was != version {
		return nil, false
	}
	list, _, _ := unstructured.NestedStringSlice(app.Object, "status", releasedSettings)
	digests = make(map[string]bool, len(list))
	for _, d := range list {
		digests[d] = true
	}
	return digests, true
}

// standsAsItRuns reports whether the Application is what this controller
// released: the same version, and each parameter one it released or one the
// platform recorded as its own. What lies under no name of persons is judged by
// who wrote it (judgeOrigin), so the platform goes on binding and placing an
// Application of such a version. While the record is not complete, what it may
// still prove is an error and no refusal (ADR-0078). standing are the paths
// judgeOrigin need not judge again.
func (r *Reconciler) standsAsItRuns(ctx context.Context, app *unstructured.Unstructured, blueprint, version string, own map[string]interface{}, persons []string) (runs bool, standing []string, err error) {
	if standsUnchanged(app) {
		return true, validate.Unnamed(nil, own), nil
	}
	released, same := releasedBefore(app, blueprint, version)
	if !same {
		return false, nil, nil
	}
	recorded, complete, err := r.applicationRecord(ctx, app)
	if err != nil {
		return false, nil, err
	}
	for _, leaf := range validate.Leaves(blueprint, own) {
		switch {
		case released[leaf.Digest] || recorded[leaf.Digest]:
			standing = append(standing, leaf.Path)
		case atOrBelowAny(leaf.Path, persons) && !complete:
			return false, nil, notRecordedYet(app)
		case atOrBelowAny(leaf.Path, persons):
			return false, nil, nil
		}
	}
	return true, standing, nil
}

// runsWithThem reports whether the Application runs with the very parameters
// the schema refuses: a schema written after it was installed stops nothing
// that runs. When a parameter was taken away the schema judges the rest, but
// for a name it does not give: that one may stay or go by itself.
func (r *Reconciler) runsWithThem(ctx context.Context, app *unstructured.Unstructured, blueprint, version string, own map[string]interface{}, refused []string) (bool, error) {
	runs, _, err := r.standsAsItRuns(ctx, app, blueprint, version, own, validate.Unnamed(nil, own))
	if err != nil || !runs || standsUnchanged(app) {
		return runs, err
	}
	last, _, _ := unstructured.NestedSlice(app.Object, "status", releasedSettings)
	if len(last) > 0 && slices.Equal(last, settingDigests(blueprint, own)) {
		return true, nil
	}
	for _, e := range refused {
		if !strings.Contains(e, ": additionalProperties ") {
			return false, nil
		}
	}
	return true, nil
}

// versionNote tells the owner that the settings are not judged.
func versionNote(blueprint, version string) string {
	return fmt.Sprintf("the settings that version %s of the Blueprint %s offers are not known here; the Application runs on as it is, and a change of its settings needs a version the catalog holds", version, blueprint)
}

func organizationSlug(org *unstructured.Unstructured, orgRef string) string {
	if s, _, _ := unstructured.NestedString(org.Object, "spec", "slug"); s != "" {
		return s
	}
	return orgRef
}
