package suite

import (
	"errors"
	"fmt"
	"strings"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// The one-region mode. A cloud pack is first proven by an installation with one
// region, which has no second kubeconfig, no mesh and no Standby. The mode is
// declared and never guessed: a two-region run that lost its second kubeconfig
// stops, it does not become a one-region run.

// singleRegionCapability is the word of --capabilities that selects the mode.
const singleRegionCapability = "single-region"

const multiRegionCapability = "multi-region"

// The topologies of an Application that the journeys use.
const (
	topologyTwoRegions = "active-hot-standby"
	topologyOneRegion  = "singleton"
)

// DefaultJourneys is the list of journeys of a run that names none. J3 and J4
// move the Primary to the other region, so a one-region run leaves them out.
func DefaultJourneys(capabilities string) string {
	if contains(splitList(capabilities), singleRegionCapability) {
		return "J1,J2,J5"
	}
	return "J1,J2,J3,J4,J5"
}

// singleRegionMode reports whether the run declares the one-region mode, and
// refuses a request that contradicts it.
func singleRegionMode(cfg Config) (bool, error) {
	caps := splitList(cfg.Capabilities)
	if !contains(caps, singleRegionCapability) {
		return false, nil
	}
	switch {
	case cfg.KubeconfigB != "":
		return false, errors.New("--kubeconfig-b is given with the capability single-region: a one-region Sovereign has no second cluster")
	case cfg.RegionB != "":
		return false, fmt.Errorf("--region-b %s is given with the capability single-region: a one-region Sovereign has no second region", cfg.RegionB)
	case contains(caps, multiRegionCapability):
		return false, errors.New("the capabilities single-region and multi-region are both declared: a Sovereign has one region or several, not both")
	}
	for _, j := range splitList(strings.ToUpper(cfg.Journeys)) {
		if j == "J3" || j == "J4" {
			return false, fmt.Errorf("journey %s is requested with the capability single-region: it moves the Primary to a second region, and there is none", j)
		}
	}
	return true, nil
}

// regions gives the regions of the run: A alone in the one-region mode, else A
// and B in that order. A and B are filled in by the discovery, so the list is
// asked for where it is used and never kept.
func (r *runner) regions() []kube.Region {
	if r.single {
		return []kube.Region{r.A}
	}
	return []kube.Region{r.A, r.B}
}

// regionIDs gives the ids of the regions of the run, in the order of regions.
func (r *runner) regionIDs() []string {
	var ids []string
	for _, reg := range r.regions() {
		ids = append(ids, reg.ID)
	}
	return ids
}

// topology is the topology that J1 creates the Application with.
func (r *runner) topology() string {
	if r.oneRegionApp() {
		return topologyOneRegion
	}
	return topologyTwoRegions
}

// title gives the title of a step: a run that places its Application in one
// region names one region.
func (r *runner) title(two, one string) string {
	if r.oneRegionApp() {
		return one
	}
	return two
}

// expectOnePrimary: the placement holds one target, the region of the run, and
// its role is Primary.
func expectOnePrimary(ts []Target, region string) error {
	if len(ts) != 1 || ts[0].Region != region || ts[0].Role != "Primary" {
		return fmt.Errorf("placement targets %+v: want exactly one, %s=Primary", ts, region)
	}
	return nil
}

// pickOneRegionEnvironment gives the Environment of a one-region run: the named
// one, or the Organization's only Environment on one region.
func pickOneRegionEnvironment(envs []EnvInfo, org, explicit string) (EnvInfo, error) {
	var own, fit []EnvInfo
	for _, e := range envs {
		if e.Org != org {
			continue
		}
		own = append(own, e)
		if e.Placement != multiRegionCapability && e.Regions <= 1 {
			fit = append(fit, e)
		}
	}
	if explicit != "" {
		for _, e := range fit {
			if e.Name == explicit {
				return e, nil
			}
		}
		return EnvInfo{}, fmt.Errorf("environment %s is not a one-region Environment of Organization %s (have %s)", explicit, org, envNames(own))
	}
	if len(fit) != 1 {
		return EnvInfo{}, fmt.Errorf("%d one-region Environments in Organization %s, exactly one expected (have %s) — pass --environment", len(fit), org, envNames(own))
	}
	return fit[0], nil
}
