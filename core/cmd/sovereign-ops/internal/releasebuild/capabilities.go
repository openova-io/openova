package releasebuild

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/openova-io/openova/core/controllers/pkg/release"
	"sigs.k8s.io/yaml"
)

// gateRelease is the kit's HelmRelease that fetches the images of a capability
// before the slots that name it in their dependsOn start (platform/capability-images).
// Its value gateList names the switches and their values, in the form of
// release.ParseCapabilities.
const (
	gateRelease = "flux-system/capability-images"
	gateList    = "capabilities"
)

// unlistedVisibility is spec.visibility of a Blueprint that no catalog shows
// and nobody installs: only the kit's slot does.
const unlistedVisibility = "unlisted"

// switchStates are the values of one slot behind the gate: with every switch of the
// gate off, over each value set of the build, and with one switch on alone.
type switchStates struct {
	off   []map[string]interface{}
	alone map[string][]map[string]interface{}
}

// readCapabilities reads the kit once more with every switch of the gate off
// and with each one on alone, over every value set, and gives each slot behind
// the gate its values there. A kit without the gate has no such slot: then
// every image of the release belongs to the base.
func (k *kitSources) readCapabilities(tree string, sets []map[string]string) error {
	gate := k.slotOf(gateRelease)
	if gate == nil {
		return nil
	}
	list, _ := gate.values[0][gateList].(string)
	named, err := release.ParseCapabilities(list)
	if err != nil {
		return fmt.Errorf("%s: %s: %w", gate.where, gateList, err)
	}
	names := make([]string, 0, len(named))
	for n := range named {
		names = append(names, n)
	}
	sort.Strings(names)
	var more []map[string]string
	var on []string // of more: the switch that is on alone, or ""
	for _, b := range sets {
		for _, turned := range append([]string{""}, names...) {
			set := map[string]string{}
			for name, v := range b {
				set[name] = v
			}
			for _, n := range names {
				set[n] = fmt.Sprint(n == turned)
			}
			more, on = append(more, set), append(on, turned)
		}
	}
	turned, err := readKit(tree, more)
	if err != nil {
		return err
	}
	// The gate must see each switch as the slots do, or it fetches nothing for
	// one that is on.
	for i, v := range turned.slotOf(gateRelease).values {
		list, _ := v[gateList].(string)
		state, err := release.ParseCapabilities(list)
		if err != nil {
			return fmt.Errorf("%s: %s: %w", gate.where, gateList, err)
		}
		for _, n := range names {
			if state[n] != (n == on[i]) {
				return fmt.Errorf("%s: %s does not follow the variable %s", gate.where, gateList, n)
			}
		}
	}
	for _, s := range k.slots {
		if !slices.Contains(s.dependsOn, gateRelease) {
			continue
		}
		// A release that takes values from elsewhere (layered holds the patches
		// of the kit too) is not decided: its images stay in the base.
		if len(s.layers) > 0 || len(s.layered) > 0 {
			continue
		}
		other := turned.slotOf(s.release)
		if other == nil || other.where != s.where {
			continue
		}
		st := &switchStates{alone: map[string][]map[string]interface{}{}}
		for i, values := range other.values {
			values, err := other.withTargets(i, values)
			if err != nil {
				return fmt.Errorf("%s: %w", s.where, err)
			}
			if on[i] == "" {
				st.off = append(st.off, values)
			} else {
				st.alone[on[i]] = append(st.alone[on[i]], values)
			}
		}
		s.states = st
	}
	return nil
}

// slotOf is the slot of the HelmRelease release (namespace/name), or nil.
func (k *kitSources) slotOf(release string) *slot {
	for _, s := range k.slots {
		if s.release == release {
			return s
		}
	}
	return nil
}

// unlistedCharts are the charts of the Blueprints that only the kit installs,
// by the reference of blueprintCharts.
func unlistedCharts(tree string, bps []found) (map[string]bool, error) {
	out := map[string]bool{}
	for _, f := range bps {
		raw, err := os.ReadFile(filepath.Join(tree, filepath.FromSlash(f.where))) // #nosec G304 -- a file of the extracted source tree
		if err != nil {
			return nil, err
		}
		var bp struct{ Spec struct{ Visibility string } }
		if err := yaml.Unmarshal(raw, &bp); err != nil {
			return nil, fmt.Errorf("%s: %w", f.where, err)
		}
		if bp.Spec.Visibility == unlistedVisibility {
			out[f.value] = true
		}
	}
	return out, nil
}

// capabilityImages are the images that the chart in dir starts only with a
// switch of the gate, each with the switches that start it alone.
//
// It decides only what it can prove, for an image that is wrongly left out is
// not there when a Pod needs it: every slot of the chart waits for the gate,
// nobody installs the chart another way, every rendering of it works, and with
// all the switches off it starts no image at all. Anything else gives no
// capability to any image of the chart, and an image that no single switch
// starts gets none either: those belong to the base. So does an image that
// nobody could copy after the cutover (later).
func (j *chartJob) capabilityImages(ctx context.Context, d deps, dir, dst string) map[string][]string {
	if !j.unlisted || len(j.slots) == 0 {
		return nil
	}
	n := 0
	images := func(s *slot, values map[string]interface{}) ([]string, bool) {
		n++
		file := filepath.Join(dst, fmt.Sprintf("switch-%d.yaml", n))
		b, err := yaml.Marshal(values)
		if err != nil || os.WriteFile(file, b, 0o600) != nil {
			return nil, false
		}
		text, err := d.render(ctx, d.kube, dir, s.releaseName, s.namespace, file)
		if err != nil {
			return nil, false
		}
		ims, err := imagesIn(text)
		return ims, err == nil
	}
	by := map[string][]string{}
	for _, s := range j.slots {
		if s.states == nil {
			return nil
		}
		for _, values := range s.states.off {
			if ims, ok := images(s, values); !ok || len(ims) > 0 {
				return nil
			}
		}
		for name, list := range s.states.alone {
			for _, values := range list {
				ims, ok := images(s, values)
				if !ok {
					return nil
				}
				for _, im := range ims {
					if j.later(im) && !slices.Contains(by[im], name) {
						by[im] = append(by[im], name)
					}
				}
			}
		}
	}
	for _, names := range by {
		sort.Strings(names)
	}
	return by
}

// below tells of an image whether it lies in the registry project of the release
// path. The hook that copies the images of a capability after the cutover writes
// with the login of release-sync, which may push into that project alone
// (platform/harbor/chart/templates/release-sync-login-job.yaml); the cutover
// itself writes into every project.
func (m mapper) below(releasePath string) func(image string) bool {
	project, _, _ := strings.Cut(releasePath, "/")
	return func(image string) bool {
		_, p, err := place(image, m.path)
		return err == nil && strings.HasPrefix(p, project+"/")
	}
}

// joined gives each reference of list the capabilities it has over the whole
// list: one mention that belongs to the base makes it an image of the base.
func joined(list []found) []found {
	base, by := map[string]bool{}, map[string][]string{}
	for _, f := range list {
		base[f.value] = base[f.value] || len(f.on) == 0
		by[f.value] = both(by[f.value], f.on)
	}
	out := append([]found(nil), list...)
	for i := range out {
		if out[i].on = by[out[i].value]; base[out[i].value] {
			out[i].on = nil
		}
	}
	return out
}

// both is the sorted union of a and b.
func both(a, b []string) []string {
	out := append(append([]string(nil), a...), b...)
	sort.Strings(out)
	return slices.Compact(out)
}
