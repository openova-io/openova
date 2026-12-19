package suite

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strconv"
	"strings"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// Check SOV-G18, Ring switch by commit: the rings a Sovereign has switched off
// are one key of its variables, RINGS_DISABLED_JSON, and one delete patch for
// them in the kit's Flux Kustomization (SOV-153), which the route
// PUT /api/v1/sovereign/rings changes in one commit and seed-repo writes first.
//
// For each region the check reads the ConfigMap flux-system/sovereign-variables,
// the Kustomization flux-system/bootstrap-kit and the HelmReleases of every
// namespace. A region fails when:
//
//   - sovereign-variables lacks RINGS_DISABLED_JSON, or its value is not a JSON
//     list of names;
//   - the rings of the delete patches of bootstrap-kit differ from that list. A
//     delete patch is the exact form the route and seed-repo write: a target of
//     only kind HelmRelease and label selector catalyst.openova.io/ring in
//     (<ring>,<ring>...), or catalyst.openova.io/ring=<ring> of a kit written
//     before SOV-153, and the patch ringSwitchDelete; a patch of any other
//     form names no ring;
//   - a HelmRelease labelled with a ring of the list still exists;
//   - no HelmRelease carries the ring label at all: the kit is not applied, and
//     the check never passes on a region it could not compare.
//
// It only runs `kubectl get`.
const ringSwitchID = "SOV-G18"

const (
	ringSwitchLabel = "catalyst.openova.io/ring"
	ringSwitchKey   = "RINGS_DISABLED_JSON"
	ringSwitchKit   = "bootstrap-kit"
	// ringSwitchDelete is the patch of a ring switched off, as rings.Patches of
	// core/controllers writes it (this module does not import that one).
	ringSwitchDelete = "$patch: delete\napiVersion: helm.toolkit.fluxcd.io/v2\nkind: HelmRelease\nmetadata:\n  name: any\n"
)

type ringSwitchCheck struct{}

func init() { RegisterCheck(ringSwitchCheck{}) }

func (ringSwitchCheck) ID() string { return ringSwitchID }

func (ringSwitchCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	for i, region := range cc.Regions {
		rec.Step(ringSwitchID+"."+strconv.Itoa(i+1), "region "+region.ID+" runs no HelmRelease of a ring its variables and its kit switch off", func(ev Evidence) error {
			return ringSwitchRegion(ctx, region, ev)
		})
	}
	return nil
}

// ringSwitchSelected returns the rings a delete patch's label selector names:
// catalyst.openova.io/ring in (<ring>,<ring>...), the one patch rings.Patches
// writes since SOV-153, or catalyst.openova.io/ring=<ring>, the patch per ring
// a kit written before holds. Any other selector names no ring.
func ringSwitchSelected(selector string) ([]string, bool) {
	if ring, ok := strings.CutPrefix(selector, ringSwitchLabel+"="); ok {
		return ringSwitchNames([]string{ring})
	}
	set, ok := strings.CutPrefix(selector, ringSwitchLabel+" in (")
	if !ok {
		return nil, false
	}
	set, ok = strings.CutSuffix(set, ")")
	if !ok {
		return nil, false
	}
	return ringSwitchNames(strings.Split(set, ","))
}

// ringSwitchNames reports false when a name is empty or carries a character
// of a selector's syntax.
func ringSwitchNames(names []string) ([]string, bool) {
	for _, n := range names {
		if n == "" || strings.ContainsAny(n, ",=!() ") {
			return nil, false
		}
	}
	return names, true
}

func ringSwitchRegion(ctx context.Context, region kube.Region, ev Evidence) error {
	maps, err := region.GetList(ctx, "configmaps", "flux-system")
	if err != nil {
		return err
	}
	value, found := "", false
	for _, m := range maps {
		if m.Name() == "sovereign-variables" {
			value, found = sovereignObjectStrings(m.Get("data"))[ringSwitchKey]
		}
	}
	if !found {
		return fmt.Errorf("region %s: ConfigMap flux-system/sovereign-variables has no %s", region.ID, ringSwitchKey)
	}
	var disabled []string
	if err := json.Unmarshal([]byte(value), &disabled); err != nil || disabled == nil {
		return fmt.Errorf("region %s: %s of sovereign-variables is %q, not a JSON list of rings", region.ID, ringSwitchKey, value)
	}
	sort.Strings(disabled)
	ev["disabled"] = disabled

	kits, err := region.GetList(ctx, "kustomizations.kustomize.toolkit.fluxcd.io", "flux-system")
	if err != nil {
		return err
	}
	patched, kitFound := []string{}, false
	for _, k := range kits {
		if k.Name() != ringSwitchKit {
			continue
		}
		kitFound = true
		for _, p := range k.Objects("spec", "patches") {
			target, _ := p.Get("target").(map[string]any)
			rings, ok := ringSwitchSelected(p.Str("target", "labelSelector"))
			if ok && len(target) == 2 && p.Str("target", "kind") == "HelmRelease" &&
				strings.TrimSpace(p.Str("patch")) == strings.TrimSpace(ringSwitchDelete) {
				patched = append(patched, rings...)
			}
		}
	}
	if !kitFound {
		return fmt.Errorf("region %s has no Kustomization flux-system/%s", region.ID, ringSwitchKit)
	}
	sort.Strings(patched)
	ev["patched"] = patched

	releases, err := region.GetList(ctx, "helmreleases.helm.toolkit.fluxcd.io", "")
	if err != nil {
		return err
	}
	labelled, running := 0, []string{}
	for _, r := range releases {
		labels, _ := r.Get("metadata", "labels").(map[string]any)
		ring, _ := labels[ringSwitchLabel].(string)
		if ring == "" {
			continue
		}
		labelled++
		if sovereignObjectHas(disabled, ring) {
			running = append(running, r.Namespace()+"/"+r.Name()+" ("+ring+")")
		}
	}
	sort.Strings(running)
	ev["labelled"] = labelled

	failures := []string{}
	if !reflect.DeepEqual(patched, disabled) {
		failures = append(failures, fmt.Sprintf("the delete patches of %s name the rings [%s], %s names [%s]",
			ringSwitchKit, strings.Join(patched, " "), ringSwitchKey, strings.Join(disabled, " ")))
	}
	if labelled == 0 {
		failures = append(failures, "no HelmRelease carries the label "+ringSwitchLabel+": the kit is not applied")
	}
	if len(running) > 0 {
		failures = append(failures, "HelmReleases of a ring switched off still exist: "+strings.Join(running, ", "))
	}
	if len(failures) > 0 {
		return fmt.Errorf("region %s: %s", region.ID, strings.Join(failures, "; "))
	}
	return nil
}
