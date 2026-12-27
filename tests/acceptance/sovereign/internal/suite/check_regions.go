package suite

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"reflect"
	"sort"
	"strings"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/api"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// Check CMP-G24, every region lists its producers and the region figures sum
// to the Sovereign's (CMP-150). It only reads the compliance routes:
//
//  1. Route R18 names every region of the run (regionsNamed), each region
//     once, and each item lists the producers engine, scanner, sensor,
//     backup and machines, each once (the API lists the five for every
//     region, a region with no Machine as well), in one of the states
//     reporting, stale, not-reporting or not-known, with a reason exactly
//     when it is not reporting, one at
//     least reporting (a region of silent producers is not equipped); the
//     region's findings are delivered; the group "Platform conformance" has
//     a state, and counts and a result at least exactly when it reports.
//  2. For each axis, num and den of R1 with ?region= of each region of R18
//     sum to the unfiltered ones, each names its region, and the unfiltered
//     posture lists every region of R18 delivered; it is read before and
//     after, and a round whose two reads differ is read again, five at most.
//
// It makes no request on a timer.
const regionsID = "CMP-G24"

// regionsRounds is how many rounds step 2 reads at most.
const regionsRounds = 5

// regionsProducers are the producers route R18 lists for every region.
var regionsProducers = []string{"backup", "engine", "machines", "scanner", "sensor"}

type regionsCheck struct{}

func init() { RegisterCheck(regionsCheck{}) }

func (regionsCheck) ID() string { return regionsID }

// regionsItem is one region of route R18, as the check reads it.
type regionsItem struct {
	Cluster   string `json:"cluster"`
	State     string `json:"state"`
	Reason    string `json:"reason"`
	Producers []struct {
		Producer string `json:"producer"`
		State    string `json:"state"`
		Reason   string `json:"reason"`
	} `json:"producers"`
	Conformance *struct {
		Group   string `json:"group"`
		State   string `json:"state"`
		Counts  any    `json:"counts"`
		Results []any  `json:"results"`
	} `json:"conformance"`
}

// regionsPosture is what the check reads of a posture.
type regionsPosture struct {
	Cluster string `json:"cluster"`
	Axes    []struct {
		ID  string `json:"id"`
		Num int    `json:"num"`
		Den int    `json:"den"`
	} `json:"axes"`
	Regions []struct {
		Cluster string `json:"cluster"`
		State   string `json:"state"`
	} `json:"regions"`
}

// numbers are num and den of each axis of a posture.
func (p regionsPosture) numbers() map[string][2]int {
	out := map[string][2]int{}
	for _, a := range p.Axes {
		out[a.ID] = [2]int{a.Num, a.Den}
	}
	return out
}

var producerStates = map[string]bool{"reporting": true, "stale": true, "not-reporting": true, "not-known": true}

// listsItsProducers is step 1 for one region.
func (it regionsItem) listsItsProducers() error {
	if it.State != "delivered" {
		return fmt.Errorf("the findings of region %s are %s: %s", it.Cluster, it.State, it.Reason)
	}
	var names []string
	reporting := 0
	for _, p := range it.Producers {
		names = append(names, p.Producer)
		if !producerStates[p.State] || (p.State == "reporting") != (p.Reason == "") {
			return fmt.Errorf("region %s: the producer %s has the state %q and the reason %q", it.Cluster, p.Producer, p.State, p.Reason)
		}
		if p.State == "reporting" {
			reporting++
		}
	}
	sort.Strings(names)
	if !reflect.DeepEqual(names, regionsProducers) {
		return fmt.Errorf("region %s lists the producers %v, want %v", it.Cluster, names, regionsProducers)
	}
	if reporting == 0 {
		return fmt.Errorf("region %s: no producer is reporting: the region is not equipped", it.Cluster)
	}
	c := it.Conformance
	if c == nil || c.Group != "Platform conformance" || !producerStates[c.State] || c.State == "stale" || (c.State == "reporting") != (c.Counts != nil && len(c.Results) > 0) {
		return fmt.Errorf("region %s: the group Platform conformance is %+v", it.Cluster, c)
	}
	return nil
}

// regionsNamed returns the ids of the run's regions that R18's clusters do not
// name: the first cluster, the API's own, names the run's first region; another
// is a cluster whose id is the region's, or "<deployment>-<region>", where the
// API registers a further region under the key its pack posts the kubeconfig
// with, "<cloud region>-<position>": eu-west-1-1 for the second region
// aws-eu-west-1-rtz-prod.
func regionsNamed(run []kube.Region, clusters []string) []string {
	missing := []string{}
	for i, r := range run {
		named := i == 0 && len(clusters) > 0
		key := regionKeyOf(r.ID, i)
		for _, c := range clusters {
			named = named || r.ID != "" && (c == r.ID || strings.HasSuffix(c, "-"+r.ID)) || key != "" && strings.HasSuffix(c, "-"+key)
		}
		if !named {
			missing = append(missing, r.ID)
		}
	}
	return missing
}

// regionKeyOf is the registration key of the region at a position after the
// first: its id "<provider>-<cloud region>-rtz-prod" gives
// "<cloud region>-<position>"; any other id has none.
func regionKeyOf(id string, position int) string {
	label, canonical := strings.CutSuffix(id, "-rtz-prod")
	_, cloudRegion, _ := strings.Cut(label, "-")
	if !canonical || cloudRegion == "" || position == 0 {
		return ""
	}
	return fmt.Sprintf("%s-%d", cloudRegion, position)
}

// sumOfRegions is one round of step 2: the unfiltered posture before and
// after, and the sum of the regional ones; changed is true when the two
// unfiltered reads differ.
func sumOfRegions(ctx context.Context, c *api.Client, base string, regions []string) (whole regionsPosture, sum map[string][2]int, changed bool, err error) {
	var after regionsPosture
	if _, err = c.Get(ctx, base+"/posture", &whole); err != nil {
		return
	}
	sum = map[string][2]int{}
	for _, r := range regions {
		var p regionsPosture
		if _, err = c.Get(ctx, base+"/posture?region="+url.QueryEscape(r), &p); err != nil {
			return
		}
		if p.Cluster != r {
			err = fmt.Errorf("the posture of region %s names the cluster %q", r, p.Cluster)
			return
		}
		for id, n := range p.numbers() {
			sum[id] = [2]int{sum[id][0] + n[0], sum[id][1] + n[1]}
		}
	}
	if _, err = c.Get(ctx, base+"/posture", &after); err != nil {
		return
	}
	return whole, sum, !reflect.DeepEqual(whole.numbers(), after.numbers()), nil
}

func (regionsCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	base, err := complianceBase(cc)
	if err != nil {
		return err
	}
	var regions []string
	if !checkStep(rec, regionsID, 1, "route R18 lists every region of the run, each with its five producers and the group Platform conformance (GET .../compliance/clusters)", func(ev Evidence) error {
		var body struct {
			Items []regionsItem `json:"items"`
		}
		if _, err := cc.API.Get(ctx, base+"/clusters", &body); err != nil {
			return err
		}
		seen := map[string]bool{}
		for _, it := range body.Items {
			if seen[it.Cluster] {
				return fmt.Errorf("R18 lists the region %s twice", it.Cluster)
			}
			seen[it.Cluster] = true
			regions = append(regions, it.Cluster)
			if err := it.listsItsProducers(); err != nil {
				return err
			}
		}
		ev["regions"] = regions
		if missing := regionsNamed(cc.Regions, regions); len(missing) > 0 {
			return fmt.Errorf("R18 lists the regions %v, which do not name the regions %v of the run", regions, missing)
		}
		return nil
	}) {
		return nil
	}
	checkStep(rec, regionsID, 2, "for each axis, num and den of the posture of each region sum to the Sovereign's (GET .../compliance/posture?region=)", func(ev Evidence) error {
		for round := 1; round <= regionsRounds; round++ {
			whole, sum, changed, err := sumOfRegions(ctx, cc.API, base, regions)
			if err != nil {
				return err
			}
			ev["rounds"] = round
			if changed {
				continue
			}
			var listed []string
			for _, r := range whole.Regions {
				if r.State == "delivered" {
					listed = append(listed, r.Cluster)
				}
			}
			sort.Strings(listed)
			want := append([]string{}, regions...)
			sort.Strings(want)
			if !reflect.DeepEqual(listed, want) {
				return fmt.Errorf("the posture lists the delivered regions %v, R18 the regions %v", listed, want)
			}
			if got := whole.numbers(); len(got) == 0 || !reflect.DeepEqual(got, sum) {
				return fmt.Errorf("the Sovereign's num and den by axis are %v; the regions sum to %v", got, sum)
			}
			ev["axes"] = len(sum)
			return nil
		}
		return errors.New("the posture changed in each of " + fmt.Sprint(regionsRounds) + " rounds: " + strings.Join(regions, ", "))
	})
	return nil
}
