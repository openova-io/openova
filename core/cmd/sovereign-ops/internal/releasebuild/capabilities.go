package releasebuild

import (
	"maps"
	"slices"
	"strings"

	"github.com/openova-io/openova/core/controllers/pkg/release"
)

// capabilitySets returns sets with one more set for each capability of a set
// that switches several on, and the variables each capability set switches on,
// by its index, joined by a blank.
//
// A capability set differs from the first set in nothing but variables that are
// off there and "true" in it. A set that changes anything else describes another
// kind of installation, and what it renders is of the base.
func capabilitySets(sets []map[string]string) ([]map[string]string, map[int]string) {
	out, only := slices.Clone(sets), map[int]string{}
	for i, set := range sets {
		on := switchedOnIn(sets[0], set)
		if len(on) == 0 {
			continue
		}
		only[i] = strings.Join(on, " ")
		if len(on) == 1 {
			continue
		}
		for _, variable := range on {
			alone := maps.Clone(sets[0])
			alone[variable] = "true"
			only[len(out)] = variable
			out = append(out, alone)
		}
	}
	return out, only
}

// switchedOnIn returns the variables set switches on over base, sorted, or none
// when set differs from base in anything else.
func switchedOnIn(base, set map[string]string) []string {
	var on []string
	for name, value := range set {
		was, stood := base[name]
		switch {
		case stood && was == value:
		case value == "true" && !release.SwitchedOn(was):
			on = append(on, name)
		default:
			return nil
		}
	}
	slices.Sort(on)
	return on
}

// capabilityImages gives each reference of images the capabilities it belongs
// to. One that any rendering of the base holds is of the base. One that a
// rendering with a single capability holds belongs to each such capability. One
// that shows only when several are on together belongs to all of these, so
// whichever is on brings it. An image one capability needs alone, and two others
// need only together, carries the first alone: the single renderings decide.
//
// The variables are the kit's, so the label is right only for a chart the kit
// alone installs: the Blueprint of such a chart is an unlisted
// platform-component. A model server an Organization installs for itself
// (ADR-0034 P6, offered later) needs its image copied without that variable.
func capabilityImages(images []found) []found {
	base, alone, together := map[string]bool{}, map[string][]string{}, map[string][]string{}
	for _, f := range images {
		switch on := strings.Fields(f.only); len(on) {
		case 0:
			base[f.value] = true
		case 1:
			alone[f.value] = append(alone[f.value], on...)
		default:
			together[f.value] = append(together[f.value], on...)
		}
	}
	out := make([]found, 0, len(images))
	for _, f := range images {
		on := alone[f.value]
		if len(on) == 0 {
			on = together[f.value]
		}
		if base[f.value] {
			on = nil
		}
		on = slices.Clone(on)
		slices.Sort(on)
		f.only = strings.Join(slices.Compact(on), " ")
		out = append(out, f)
	}
	return out
}
