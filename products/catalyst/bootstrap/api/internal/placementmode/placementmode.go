// Package placementmode holds the placement mode of a new Application: the
// names of the modes, the modes a Blueprint allows, and the one choice among
// them.
//
// A Blueprint says two things about its modes. spec.topology names the ones it
// supports and its default for one and for several regions;
// spec.placementSchema.modes names the ones it may be placed in. When the
// choice read only the first and the admission only the second, a Blueprint
// whose two lists differed was given a mode by the one and refused by the
// other, for every installation of several regions and for ever. So the choice
// is made here, among the allowed modes, on the same Blueprint object the
// admission reads.
package placementmode

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
)

// The canonical names of the placement modes.
const (
	Singleton        = "singleton"
	ActiveActive     = "active-active"
	ActiveHotStandby = "active-hot-standby"
	ActivePassive    = "active-passive"
)

// CodeNotAllowed is the refusal of a mode the Blueprint does not allow. The
// Blueprint has to change before the same request can succeed: sending it again
// does not help.
const CodeNotAllowed = "placement-mode-not-allowed"

// CodeInvalidTopology is the refusal of a requested mode that is no mode, or
// not one the Blueprint supports.
const CodeInvalidTopology = "invalid-topology"

// Canonical maps the console's placement-editor spelling (single-region,
// active-hotstandby) onto the canonical names (#3648). Empty stays empty; an
// unknown value comes back trimmed, so that a refusal shows it as it was sent.
func Canonical(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case ActiveHotStandby, "active-hotstandby", "active_hot_standby":
		return ActiveHotStandby
	case ActivePassive, "active_passive":
		return ActivePassive
	case ActiveActive, "active_active":
		return ActiveActive
	case Singleton, "single-region", "single_region":
		return Singleton
	default:
		return strings.TrimSpace(raw)
	}
}

// SeveralRegions reports whether a canonical topology
// mode is a MULTI-REGION posture. Mirrors the frontend's MULTI_REGION_MODES
// (products/catalyst/bootstrap/ui/src/widgets/topology/modes.ts) — the same
// three classes, on the canonical vocabulary (#3375 DoD-1).
//
// `singleton` is deliberately absent: it is the one-region posture, and
// placement.Resolve hard-errors on a singleton carrying more than one region
// entry, so nothing here needs to second-guess it.
func SeveralRegions(canonicalMode string) bool {
	switch canonicalMode {
	case ActiveActive, ActiveHotStandby, ActivePassive:
		return true
	default:
		return false
	}
}

// Allowed reads spec.placementSchema.modes of a Blueprint object (the map under
// unstructured.Unstructured.Object) in the canonical names. A Blueprint that
// declares none allows singleton only.
func Allowed(bpObj map[string]any) []string {
	spec, _ := bpObj["spec"].(map[string]any)
	schema, _ := spec["placementSchema"].(map[string]any)
	raw, _ := schema["modes"].([]any)
	var out []string
	for _, m := range raw {
		s, _ := m.(string)
		if c := Canonical(s); c != "" && !slices.Contains(out, c) {
			out = append(out, c)
		}
	}
	if len(out) == 0 {
		return []string{Singleton}
	}
	return out
}

// Refusal is a mode that cannot be given, in the shape of the install route's
// own refusals.
type Refusal struct {
	Status  int
	Code    string
	Field   string
	Message string
}

// Check refuses a mode the Blueprint does not allow. An empty mode is not checked.
func Check(blueprint, mode string, allowed []string) *Refusal {
	if mode == "" || slices.Contains(allowed, mode) {
		return nil
	}
	return &Refusal{Status: http.StatusUnprocessableEntity, Code: CodeNotAllowed, Field: "placement.mode",
		Message: fmt.Sprintf("placement mode %q is not allowed by Blueprint %q (placementSchema.modes: %s)", mode, blueprint, strings.Join(allowed, ", "))}
}

// Choice is what is known about the mode of a new Application before its
// Blueprint's allowed modes are read.
type Choice struct {
	Requested    string   // the mode the caller asked for; "" leaves it to the Blueprint
	Supported    []string // spec.topology.supported
	MultiRegion  string   // spec.topology.defaults.multi-region
	SingleRegion string   // spec.topology.defaults.single-region
	Multi        bool     // the installation, or the consumer of a backing service, has several regions
	Follows      bool     // the regions are those of the consumer of this backing service, not the caller's own
}

// Among returns the mode of the new Application. A requested mode is kept or
// refused, never replaced. Without one it is the Blueprint's default when that
// is allowed, else the allowed mode that fits the installation: singleton fits
// every installation, any other mode needs several regions. No mode that fits is
// a refusal.
func (c Choice) Among(blueprint string, allowed []string) (string, *Refusal) {
	if mode := Canonical(c.Requested); mode != "" {
		if !c.supports(mode) {
			return "", &Refusal{Status: http.StatusBadRequest, Code: CodeInvalidTopology, Field: "topology",
				Message: fmt.Sprintf("topology %q not in supported %v", mode, c.Supported)}
		}
		return mode, Check(blueprint, mode, allowed)
	}
	if mode := c.preferred(); slices.Contains(allowed, mode) {
		return mode, nil
	}
	if slices.Contains(allowed, Singleton) {
		return Singleton, nil
	}
	if c.Multi {
		for _, mode := range allowed {
			if c.supports(mode) {
				return mode, nil
			}
		}
	}
	return "", &Refusal{Status: http.StatusUnprocessableEntity, Code: CodeNotAllowed, Field: "placement.mode",
		Message: fmt.Sprintf("Blueprint %q allows no placement mode that fits this installation (placementSchema.modes: %s; topology.supported: %s; several regions: %t)",
			blueprint, strings.Join(allowed, ", "), strings.Join(c.Supported, ", "), c.Multi)}
}

// Regions returns the regions for a mode Among gave. A backing service follows
// its consumer's regions, but a singleton runs in exactly one of them, the
// first (Refs #7067).
func (c Choice) Regions(mode string, regions []string) []string {
	if c.Follows && mode == Singleton && len(regions) > 1 {
		return regions[:1]
	}
	return regions
}

// preferred is the Blueprint's own answer, before its allowed modes are asked.
func (c Choice) preferred() string {
	switch {
	case c.Multi && c.MultiRegion != "":
		return Canonical(c.MultiRegion)
	case c.SingleRegion != "":
		return Canonical(c.SingleRegion)
	case len(c.Supported) > 0:
		return Canonical(c.Supported[0])
	}
	return Singleton
}

// supports: a Blueprint that declares no topology supports every mode there is.
func (c Choice) supports(mode string) bool {
	if len(c.Supported) == 0 {
		return slices.Contains([]string{Singleton, ActiveActive, ActiveHotStandby, ActivePassive}, mode)
	}
	return slices.ContainsFunc(c.Supported, func(s string) bool { return Canonical(s) == mode })
}

// Final reports whether a refusal with this code is for good: the same request
// can never succeed until the Blueprint itself changes, so nobody sends it
// again.
func Final(code string) bool { return code == CodeNotAllowed || code == CodeInvalidTopology }
