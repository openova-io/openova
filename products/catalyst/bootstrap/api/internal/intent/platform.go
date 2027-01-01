package intent

// The platform placement (CTL-174): the placement of every Application a
// platform chart seeds (label BootstrapOwnedLabel) is committed to Git, not
// patched in the cluster. It is one ConfigMap, PlacementName in namespace
// PlacementNamespace, at PlacementPath of the fleet repository (contract C4,
// 2.1; variant A of the plan entry, after spike CTL-170: no reader uses the
// chart-seeded Application of a follower region, so the writer region's intent
// path is enough). Each bootstrap-kit slot whose chart seeds an Application
// reads one key of it through valuesFrom (optional: a follower region has no
// such ConfigMap), "<HelmRelease name>.yaml", whose document is
//
//	bootstrapOwned:
//	  intent:
//	    placement: <spec.placement>
//	    regions: <spec.regions>
//
// and its chart renders the Application from bootstrapOwned.intent (CTL-172).
// The slots that read the ConfigMap, and the key each reads, are taken from
// their HelmReleases (ReadsPlacement), never from a list here. The ConfigMap
// carries the label reconcile.fluxcd.io/watch: Enabled, so helm-controller
// (Flux 2.8) reconciles each slot the moment the ConfigMap changes, and no
// reconcile.fluxcd.io/requestedAt nudge is needed
// (docs/ledger/plan/found/CTL-620.md).

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
)

const (
	// PlacementName and PlacementNamespace name the ConfigMap of the platform
	// placement; a HelmRelease reads a ConfigMap of its own namespace.
	PlacementName      = "platform-placement"
	PlacementNamespace = "flux-system"
	// FluxWatchLabel with FluxWatchEnabled makes helm-controller reconcile a
	// HelmRelease as soon as a ConfigMap it reads through valuesFrom changes.
	FluxWatchLabel   = "reconcile.fluxcd.io/watch"
	FluxWatchEnabled = "Enabled"
	// PlatformOrg is the org a DepsFunc is called with for the platform's own
	// intent: no Organization is adopted for it.
	PlatformOrg = ""
	// placementExportSummary is the first line of the commit of ExportPlacement.
	placementExportSummary = "Export platform placement"
	// fluxValuesKey is the key Flux reads when a valuesFrom entry names none.
	fluxValuesKey = "values.yaml"
)

// ErrNoPlacementKey: the HelmRelease that renders a chart-seeded Application
// does not read the platform placement, so its placement cannot be committed.
var ErrNoPlacementKey = errors.New("intent: the slot of the Application does not read the platform placement")

// PlacementPath returns the repository path of the platform placement of one
// Sovereign: clusters/<fqdn>/intent/platform/placement.yaml.
func PlacementPath(sovereignFQDN string) string {
	return "clusters/" + sovereignFQDN + "/intent/platform/placement.yaml"
}

// ChartSeeded reports whether obj is an Application a platform chart seeds.
func ChartSeeded(obj *unstructured.Unstructured) bool {
	return obj != nil && obj.GetLabels()[BootstrapOwnedLabel] == "true"
}

// SlotOf returns the namespace and name of the HelmRelease that renders the
// chart-seeded Application obj (spec.helmRelease; namespace flux-system when
// it names none); "" when obj is not chart-seeded or names no HelmRelease.
func SlotOf(obj *unstructured.Unstructured) (namespace, name string) {
	if !ChartSeeded(obj) {
		return "", ""
	}
	name, _, _ = unstructured.NestedString(obj.Object, "spec", "helmRelease", "name")
	namespace, _, _ = unstructured.NestedString(obj.Object, "spec", "helmRelease", "namespace")
	if namespace == "" {
		namespace = PlacementNamespace
	}
	return namespace, name
}

// ReadsPlacement returns the key of the platform placement that the
// HelmRelease hr reads through valuesFrom, and whether it reads one: an entry
// of kind ConfigMap and name PlacementName, in namespace PlacementNamespace.
func ReadsPlacement(hr *unstructured.Unstructured) (string, bool) {
	if hr == nil || hr.GetNamespace() != PlacementNamespace {
		return "", false
	}
	from, _, _ := unstructured.NestedSlice(hr.Object, "spec", "valuesFrom")
	for _, e := range from {
		m, _ := e.(map[string]interface{})
		if m["kind"] != "ConfigMap" || m["name"] != PlacementName {
			continue
		}
		if key, _ := m["valuesKey"].(string); key != "" {
			return key, true
		}
		return fluxValuesKey, true
	}
	return "", false
}

// slotValues is the document of one key: bootstrapOwned.intent with the
// placement and the regions that are set and not empty. With neither it is
// "bootstrapOwned: {intent: {}}": the chart renders as without the key.
func slotValues(placement interface{}, regions []string) (string, error) {
	in := map[string]interface{}{}
	switch p := placement.(type) {
	case nil:
	case string:
		if p != "" {
			in["placement"] = p
		}
	case map[string]interface{}:
		if len(p) > 0 {
			in["placement"] = p
		}
	default:
		return "", fmt.Errorf("%w: placement %v is neither a string nor an object", ErrInvalid, placement)
	}
	if len(regions) > 0 {
		in["regions"] = regions
	}
	b, err := yaml.Marshal(map[string]interface{}{"bootstrapOwned": map[string]interface{}{"intent": in}})
	return string(b), err
}

// liveValues is the document of one key from the live Application app, or
// the empty intent when app is nil.
func liveValues(app *unstructured.Unstructured) (string, error) {
	if app == nil {
		return slotValues(nil, nil)
	}
	placement, _, _ := unstructured.NestedFieldCopy(app.Object, "spec", "placement")
	regions, _, _ := unstructured.NestedStringSlice(app.Object, "spec", "regions")
	return slotValues(placement, regions)
}

// placementObject is the ConfigMap of the platform placement with data.
func placementObject(data map[string]interface{}) *unstructured.Unstructured {
	cm := &unstructured.Unstructured{Object: map[string]interface{}{"apiVersion": "v1", "kind": "ConfigMap", "data": data}}
	cm.SetName(PlacementName)
	cm.SetNamespace(PlacementNamespace)
	cm.SetLabels(map[string]string{ManagedByLabel: ManagedByValue, FluxWatchLabel: FluxWatchEnabled})
	return cm
}

// placementData reads the data of the platform placement from the bytes of its file.
func placementData(content []byte, path string) (map[string]interface{}, error) {
	cm, ok := parseFile(content)
	if !ok || cm.GetKind() != "ConfigMap" || cm.GetName() != PlacementName {
		return nil, fmt.Errorf("intent: %s holds no ConfigMap %s", path, PlacementName)
	}
	data, _, err := unstructured.NestedMap(cm.Object, "data")
	if err != nil {
		return nil, fmt.Errorf("intent: the data of %s: %w", path, err)
	}
	if data == nil {
		data = map[string]interface{}{}
	}
	return data, nil
}

// ExportPlacement makes the platform placement in Git hold the key of every
// HelmRelease of releases that reads it (ReadsPlacement): a key that is
// missing gets the placement and the regions of the live chart-seeded
// Application of apps that HelmRelease renders (SlotOf; the first by namespace
// and name when two name one), or the empty intent when none runs, so the
// chart renders its seed as before. A key that is present is never changed,
// and nothing is committed when none is missing or no HelmRelease reads the
// placement. The commit has the scope fleet-intent, Via controller and no
// author; a file that moved before it is read again, up to three times. It
// returns the HelmReleases whose key it added, sorted. It does not wait for
// Flux, and it uses d.Git and d.FQDN only.
func ExportPlacement(ctx context.Context, d Deps, apps, releases []*unstructured.Unstructured) ([]string, error) {
	if err := offerDeps(d); err != nil {
		return nil, err
	}
	keyOf := map[string]string{} // HelmRelease name -> the key it reads
	for _, hr := range releases {
		if key, ok := ReadsPlacement(hr); ok {
			keyOf[hr.GetName()] = key
		}
	}
	if len(keyOf) == 0 {
		return nil, nil
	}
	slots := make([]string, 0, len(keyOf))
	for name := range keyOf {
		slots = append(slots, name)
	}
	sort.Strings(slots)
	seeded := map[string]*unstructured.Unstructured{} // HelmRelease name -> its live Application
	live := slices.Clone(apps)
	sort.SliceStable(live, func(i, j int) bool {
		return live[i].GetNamespace()+"/"+live[i].GetName() < live[j].GetNamespace()+"/"+live[j].GetName()
	})
	for _, a := range live {
		if ns, name := SlotOf(a); ns == PlacementNamespace && name != "" && a.GetDeletionTimestamp() == nil && seeded[name] == nil {
			seeded[name] = a
		}
	}
	scope, path := gitwrite.FleetIntent(d.FQDN), PlacementPath(d.FQDN)
	for try := 0; ; try++ {
		st, err := readState(ctx, d, scope, OfferRepo, path)
		if err != nil {
			return nil, err
		}
		data, ifMatch := map[string]interface{}{}, gitwrite.AbsentSHA
		if st.exists {
			if data, err = placementData(st.content, path); err != nil {
				return nil, err
			}
			ifMatch = st.sha
		}
		var added []string
		for _, slot := range slots {
			if _, ok := data[keyOf[slot]]; ok {
				continue
			}
			doc, err := liveValues(seeded[slot])
			if err != nil {
				return nil, err
			}
			data[keyOf[slot]] = doc
			added = append(added, slot)
		}
		if len(added) == 0 {
			return nil, nil
		}
		changeID := gitwrite.NewChangeID()
		obj := placementObject(data)
		obj.SetAnnotations(map[string]string{ChangeIDAnnotation: changeID})
		content, err := Serialize(obj)
		if err != nil {
			return nil, err
		}
		_, err = d.Git.Commit(ctx, gitwrite.Change{Scope: scope, Repo: OfferRepo, Summary: placementExportSummary, ChangeID: changeID, Via: gitwrite.ViaController,
			Files: []gitwrite.FileChange{{Path: path, Op: gitwrite.OpUpsert, Content: content, IfMatch: ifMatch}}})
		if gitwrite.IsConflict(err) && try < updateRetries {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("intent: commit %s: %w", path, err)
		}
		return added, nil
	}
}

// UpdatePlacement commits placement and regions to the key of the platform
// placement that the HelmRelease release reads, the slot of the Application
// that changes; the other keys stay as they are. A release that reads no key
// is ErrNoPlacementKey. With ifMatch the file must have that blob SHA; without
// it a conflict is retried up to three times on the file read again. A file
// that does not exist yet (ExportPlacement has not run) is ErrNotReady: a
// ConfigMap with one key would fail every other slot that reads it. Submit
// waits up to SyncWait until the cache shows the ConfigMap carrying the
// change; helm-controller renders the Application from it after that.
func UpdatePlacement(ctx context.Context, d Deps, release *unstructured.Unstructured, placement interface{}, regions []string, ifMatch string, author gitwrite.Identity, via gitwrite.Via) (Outcome, error) {
	if err := offerDeps(d); err != nil {
		return Outcome{}, err
	}
	key, ok := ReadsPlacement(release)
	if !ok {
		return Outcome{}, ErrNoPlacementKey
	}
	doc, err := slotValues(placement, regions)
	if err != nil {
		return Outcome{}, err
	}
	scope, path := gitwrite.FleetIntent(d.FQDN), PlacementPath(d.FQDN)
	pathOf := func(*unstructured.Unstructured) string { return path }
	for try := 0; ; try++ {
		st, err := readState(ctx, d, scope, OfferRepo, path)
		if err != nil {
			return Outcome{}, err
		}
		if !st.exists {
			return Outcome{}, fmt.Errorf("%w: the platform placement %s is not exported yet", ErrNotReady, path)
		}
		data, err := placementData(st.content, path)
		if err != nil {
			return Outcome{}, err
		}
		data[key] = doc
		want := ifMatch
		if want == "" {
			want = st.sha
		}
		out, err := Submit(ctx, d, scope, OfferRepo, []*unstructured.Unstructured{placementObject(data)}, nil, pathOf, "Place "+release.GetName(), author, via, want, nil)
		if gitwrite.IsConflict(err) && ifMatch == "" && try < updateRetries {
			continue
		}
		return out, err
	}
}

// PlacementEdit is a PUT of an Application as the update route has it.
type PlacementEdit struct {
	Live      *unstructured.Unstructured // the Application as it runs
	Edited    *unstructured.Unstructured // Live with the edit of the request made on it
	Placement bool                       // the request sets the placement (mode and regions)
	Other     bool                       // the request sets a field the chart renders: parameters, version or display name
	Answer    any                        // the 200 body of a request that sets nothing
}

// EditPlacement answers the PUT e of a chart-seeded Application and reports
// true; for any other Application it writes nothing and reports false. A
// request that sets a field the chart renders is 409 managed-by-git with the
// HelmRelease that renders the Application (SlotOf), and so is a placement of
// an Application whose HelmRelease, as the cache holds it, reads no key of the
// platform placement; nothing is committed then. A request that sets nothing
// is 200 with e.Answer. Otherwise spec.placement and spec.regions of e.Edited
// are committed to the key that HelmRelease reads (UpdatePlacement, Via api,
// the If-Match of the request), and the answer is the 202 of convention 4.5
// for the ConfigMap: the Application changes when its chart renders the
// committed value. The cluster is never written.
func EditPlacement(w http.ResponseWriter, r *http.Request, deps DepsFunc, e PlacementEdit, author gitwrite.Identity) bool {
	if !ChartSeeded(e.Live) {
		return false
	}
	ns, slot := SlotOf(e.Live)
	if e.Other {
		refuseManaged(w, e.Live, slot, "a request changes only its placement and regions")
		return true
	}
	if !e.Placement {
		writeJSON(w, http.StatusOK, e.Answer)
		return true
	}
	d, err := Ready(r.Context(), deps, PlatformOrg)
	var out Outcome
	if err == nil {
		placement, _, _ := unstructured.NestedFieldCopy(e.Edited.Object, "spec", "placement")
		regions, _, _ := unstructured.NestedStringSlice(e.Edited.Object, "spec", "regions")
		out, err = UpdatePlacement(r.Context(), d, d.Cache.Get(d.ClusterID, "helmrelease", ns, slot), placement, regions, strings.Trim(r.Header.Get("If-Match"), `" `), author, gitwrite.ViaAPI)
	}
	switch {
	case errors.Is(err, ErrNoPlacementKey):
		refuseManaged(w, e.Live, slot, "it reads no key of the platform placement, so its placement cannot be committed")
		return true
	case errors.Is(err, ErrInvalid):
		err = fmt.Errorf("%w: %v", ErrNotConfigured, err)
	}
	if err != nil {
		WriteRefusal(w, err)
		return true
	}
	Answer(w, out, OfferRepo, http.StatusOK, nil)
	return true
}

// RefuseChartSeededDelete refuses the deletion of an Application its chart
// renders, with the 409 managed-by-git, and reports whether app is one: its
// HelmRelease would render it again, and a file of its own would give it a
// second writer.
func RefuseChartSeededDelete(w http.ResponseWriter, app *unstructured.Unstructured) bool {
	if !ChartSeeded(app) {
		return false
	}
	_, owner := SlotOf(app)
	refuseManaged(w, app, owner, "it is removed with that release, not by a request")
	return true
}

// refuseManaged writes the 409 managed-by-git of convention 4.5 for the
// chart-seeded Application app that HelmRelease owner renders.
func refuseManaged(w http.ResponseWriter, app *unstructured.Unstructured, owner, why string) {
	writeJSON(w, http.StatusConflict, map[string]any{"error": "managed-by-git", "owner": owner, "repo": OfferRepo.Owner + "/" + OfferRepo.Name,
		"message": fmt.Sprintf("Application %s/%s is rendered by HelmRelease %q: %s", app.GetNamespace(), app.GetName(), owner, why)})
}
