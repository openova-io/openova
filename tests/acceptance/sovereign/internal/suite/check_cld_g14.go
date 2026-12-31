package suite

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// Check CLD-G14, second provider, single region: full life cycle. A
// Sovereign provisioned in one region on Hetzner, the provider the platform
// proves second (ADR-0024), goes through the whole life cycle: it is
// provisioned, its kit is Ready, one Application is installed and deleted,
// and the wipe of the deployment before it left no orphan. A pass of this
// check on a fresh provision is the record that moves the Hetzner pack to
// lifecycle: proven (CLD-182). The steps:
//
//  1. The deployment under test is named (--deployment) and the run
//     reaches exactly one region of it.
//  2. PROVIDER of the bootstrap variables of that region is hetzner.
//  3. The Ready nodes of that region equal the nodes the deployment asked
//     for (--nodes-requested), and the deployment asked for no other region.
//  4. The Kustomizations flux-system/provider-pack and flux-system/
//     bootstrap-kit of that region are Ready at their current generation,
//     and so is every release provider-pack applied (the judgement of
//     CLD-G01 step 1), of which there is at least one.
//  5. Journey J1, which installs one Application, recorded steps in this run
//     and every one of them passed.
//  6. Journey J5, which deletes that Application, recorded steps in this run
//     and every one of them passed.
//  7. The wipe of the previous deployment left no orphan (the judgement of
//     FND-G13 step 1).
//
// Steps 2 to 4 judge the one region and are recorded only when the run
// reaches exactly one; with none or more, step 1 fails and steps 5 to 7 are
// still recorded. A value the run did not give, a list or a variable that
// cannot be read, and a journey that recorded no step fail their step: an
// absent value is never read as a pass.
const cldG14ID = "CLD-G14"

// cldG14Provider is the provider the check proves.
const cldG14Provider = "hetzner"

// cldG14Check is the life cycle of one single-region Sovereign on one
// provider. The gate that a run proves and its provider are values, so that
// every cloud is judged by the same seven steps (CLD-G16 and CLD-G20 are the others).
type cldG14Check struct {
	id, provider string

	get  func(kube.Region, context.Context, string, string, ...string) ([]kube.Object, error)
	vars func(context.Context, kube.Region) (map[string]string, string, error)
}

func init() {
	RegisterCheck(cldG14Check{id: cldG14ID, provider: cldG14Provider, get: kube.Region.GetList, vars: sovereignVariables})
}

func (c cldG14Check) ID() string { return c.id }

func (c cldG14Check) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	checkStep(rec, c.id, 1, "the run reaches exactly one region of the named deployment", func(ev Evidence) error {
		ids := []string{}
		for _, r := range cc.Regions {
			ids = append(ids, r.ID)
		}
		ev["regions"] = ids
		if cc.Deploy == nil || cc.Deploy.ID == "" {
			return errors.New("the run did not name the deployment under test (--deployment)")
		}
		ev["deployment_id"] = cc.Deploy.ID
		if len(ids) != 1 {
			return fmt.Errorf("the run reaches %d regions %v; a single-region life cycle reaches exactly one", len(ids), ids)
		}
		return nil
	})
	if len(cc.Regions) == 1 {
		region := cc.Regions[0]
		checkStep(rec, c.id, 2, "region "+region.ID+" was provisioned on "+c.provider, func(ev Evidence) error {
			vars, source, err := c.vars(ctx, region)
			if err != nil {
				return err
			}
			ev["source"], ev["provider"] = source, vars["PROVIDER"]
			if vars["PROVIDER"] != c.provider {
				return fmt.Errorf("PROVIDER of the %s of region %s is %q, not %q", source, region.ID, vars["PROVIDER"], c.provider)
			}
			return nil
		})
		checkStep(rec, c.id, 3, "the Ready nodes of region "+region.ID+" equal the nodes requested, and no other region was requested", func(ev Evidence) error {
			nodes, err := c.get(region, ctx, "nodes", "")
			if err != nil {
				return err
			}
			ready, notReady := readyNodes(nodes)
			ev["nodes"], ev["ready"], ev["not_ready"] = len(nodes), ready, notReady
			var requested map[string]int
			if cc.Deploy != nil {
				requested = cc.Deploy.NodesRequested
			}
			want, said := requested[region.ID]
			if !said {
				return fmt.Errorf("the run did not say how many nodes region %s was asked for (--nodes-requested)", region.ID)
			}
			ev["requested"] = want
			others := []string{}
			for id := range requested {
				if id != region.ID {
					others = append(others, id)
				}
			}
			sort.Strings(others)
			problems := []string{}
			if len(others) > 0 {
				problems = append(problems, fmt.Sprintf("the deployment also asked for the regions %v, so it is not a single-region deployment", others))
			}
			if ready != want {
				problems = append(problems, fmt.Sprintf("%d nodes are Ready in region %s and %d were requested", ready, region.ID, want))
			}
			if len(problems) > 0 {
				return errors.New(strings.Join(problems, "; "))
			}
			return nil
		})
		checkStep(rec, c.id, 4, "the Kustomizations provider-pack and bootstrap-kit of region "+region.ID+" are Ready at their current generation, and so is every release provider-pack applied", func(ev Evidence) error {
			ks, err := c.get(region, ctx, cldG01Ks, "flux-system")
			if err != nil {
				return err
			}
			hrs, err := c.get(region, ctx, cldG01HR, "flux-system")
			if err != nil {
				return err
			}
			if err := cldG01Ready(region.ID, ks, hrs, ev); err != nil {
				return err
			}
			if applied, _ := ev["releases_of_the_overlay"].([]string); len(applied) == 0 {
				return fmt.Errorf("region %s: %s applied no release", region.ID, cldG01Overlay)
			}
			return nil
		})
	}
	for i, j := range []struct{ journey, does string }{{"J1", "installed one Application"}, {"J5", "deleted that Application"}} {
		checkStep(rec, c.id, 5+i, "journey "+j.journey+" "+j.does+" and every one of its steps passed", func(ev Evidence) error {
			ev["journey"] = j.journey
			return priorPassed(cc.Prior, func(s *Step) bool { return s.Journey == j.journey }, "journey "+j.journey, ev)
		})
	}
	checkStep(rec, c.id, 7, "the wipe of the previous deployment left no orphan", func(ev Evidence) error {
		return previousWipeClean(cc.Deploy, ev)
	})
	return nil
}
