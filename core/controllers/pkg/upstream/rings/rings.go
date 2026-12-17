// Package rings holds the closed list of the kit's rings and the one form a
// disabled ring takes in the kit's Flux Kustomization (SOV-765).
//
// A ring is switched off by a commit: the contract key RINGS_DISABLED_JSON of
// C5 lists the disabled rings, and the Kustomization that applies the kit
// carries one delete patch per disabled ring. The patch selects the ring's
// HelmReleases by the label every kit file carries
// (catalyst.openova.io/ring) and deletes them; a selector that matches nothing
// is no error, the Namespace and the HelmRepository of a ring stay, and
// switching a ring back on is a fresh install of its HelmReleases.
//
// The package uses the standard library only, so the contract package, the
// first-boot seeding of the Sovereign's repository and catalyst-api share it.
package rings

import (
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
)

// Label is the label every kit file carries with its ring.
const Label = "catalyst.openova.io/ring"

// Key is the contract key of C5 that lists the disabled rings as JSON.
const Key = "RINGS_DISABLED_JSON"

// Required are the rings that are never switched off: without them the
// Sovereign does not run.
var Required = []string{"foundation", "provider"}

// Switchable are the rings a Sovereign may switch off, in the kit's order.
var Switchable = []string{"observability", "security-scanning", "access", "ai", "commerce", "operations"}

// deletePatch is the strategic-merge patch that deletes every object the
// target selects. Its name is a placeholder: the target selects the objects.
const deletePatch = "$patch: delete\napiVersion: helm.toolkit.fluxcd.io/v2\nkind: HelmRelease\nmetadata:\n  name: any\n"

// Parse reads the value of RINGS_DISABLED_JSON. An empty value and "[]" are
// no disabled ring. It refuses a value that is not a JSON list of strings,
// null among them, and every list Validate refuses.
func Parse(raw string) ([]string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	var list *[]string
	if err := json.Unmarshal([]byte(raw), &list); err != nil {
		return nil, fmt.Errorf("%s is not a JSON list of ring names: %w", Key, err)
	}
	if list == nil {
		return nil, fmt.Errorf("%s is not a JSON list of ring names: %s", Key, raw)
	}
	if err := Validate(*list); err != nil {
		return nil, err
	}
	if len(*list) == 0 {
		return nil, nil
	}
	return *list, nil
}

// Validate refuses an unknown ring, a required ring and a ring named twice.
func Validate(list []string) error {
	seen := map[string]bool{}
	for _, r := range list {
		switch {
		case slices.Contains(Required, r):
			return fmt.Errorf("ring %q is required and is never switched off", r)
		case !slices.Contains(Switchable, r):
			return fmt.Errorf("ring %q is not a ring of the kit (rings: %s)", r, strings.Join(Switchable, ", "))
		case seen[r]:
			return fmt.Errorf("ring %q is named twice", r)
		}
		seen[r] = true
	}
	return nil
}

// Encode writes a list as the value of RINGS_DISABLED_JSON: sorted, and "[]"
// for no ring.
func Encode(list []string) string {
	sorted := slices.Clone(list)
	sort.Strings(sorted)
	if sorted == nil {
		sorted = []string{}
	}
	b, _ := json.Marshal(sorted)
	return string(b)
}

// Patches returns the delete patch of each disabled ring, sorted by ring, in
// the form of the entries of a Flux Kustomization's spec.patches.
func Patches(disabled []string) []interface{} {
	sorted := slices.Clone(disabled)
	sort.Strings(sorted)
	out := make([]interface{}, 0, len(sorted))
	for _, r := range sorted {
		out = append(out, map[string]interface{}{
			"target": map[string]interface{}{
				"kind":          "HelmRelease",
				"labelSelector": Label + "=" + r,
			},
			"patch": deletePatch,
		})
	}
	return out
}

// isRingPatch reports whether a spec.patches entry is the delete patch of a
// ring in the one form Patches writes: a target of exactly the kind
// HelmRelease and the label selector of one switchable ring, and the delete
// patch. Apply replaces those and leaves every other patch as it is, a patch
// someone else wrote on the ring label among them.
func isRingPatch(entry interface{}) bool {
	m, ok := entry.(map[string]interface{})
	if !ok || len(m) != 2 {
		return false
	}
	target, ok := m["target"].(map[string]interface{})
	if !ok || len(target) != 2 || target["kind"] != "HelmRelease" {
		return false
	}
	selector, _ := target["labelSelector"].(string)
	ring, ok := strings.CutPrefix(selector, Label+"=")
	patch, _ := m["patch"].(string)
	return ok && slices.Contains(Switchable, ring) && strings.TrimSpace(patch) == strings.TrimSpace(deletePatch)
}

// Apply sets the ring patches of a Flux Kustomization to the disabled list:
// it keeps every patch that is not a ring's, replaces the rings' patches and
// removes spec.patches when nothing is left. The ring patches take the place
// of the first ring patch, or the end when there is none, so applying the list
// a Kustomization already holds changes nothing. It fails when the object has
// no spec, and then changes nothing.
func Apply(kustomization map[string]interface{}, disabled []string) error {
	if err := Validate(disabled); err != nil {
		return err
	}
	spec, ok := kustomization["spec"].(map[string]interface{})
	if !ok {
		return fmt.Errorf("the Kustomization has no spec")
	}
	var patches []interface{}
	placed := false
	if existing, ok := spec["patches"].([]interface{}); ok {
		for _, p := range existing {
			switch {
			case !isRingPatch(p):
				patches = append(patches, p)
			case !placed:
				patches = append(patches, Patches(disabled)...)
				placed = true
			}
		}
	} else if spec["patches"] != nil {
		return fmt.Errorf("the Kustomization's spec.patches is not a list")
	}
	if !placed {
		patches = append(patches, Patches(disabled)...)
	}
	if len(patches) == 0 {
		delete(spec, "patches")
		return nil
	}
	spec["patches"] = patches
	return nil
}
