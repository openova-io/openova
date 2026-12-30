package suite

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// The Organization conformance (AIP-622). The model checks call the gateway
// for it and the agent checks look for their agents in it, so a run prepares
// it once, right before the first check that needs it: after the check that
// reboots a node, which stops on a container that still waits, and not at all
// in a run that selects none of these checks.
//
// The preparation is recorded as four steps CONF.1 to CONF.4:
//
//  1. the Organization exists and its state is done;
//  2. its agent runtime is Ready: the condition AgentRuntimeReady of the
//     Organization object, which the organization controller reads back from
//     the release it installed. An installation without the agent platform
//     says so there with the reason NoAgentPlatform, which ends the wait;
//  3. bp-agents-service-management is installed in it on the alias
//     conformance-echo, and the Application is Ready;
//  4. the Agents conformance-probe, which comes with the runtime, correlator,
//     investigator and scribe are Ready.
//
// Each step reads first and writes only what is missing, so the next run finds
// everything and changes nothing. The Organization is kept: no code of the
// suite removes it (fixtureRefuse). The writes go through the console API as
// the run's owner session; kubectl only reads.
//
// The steps judge nothing: the journey CONF is not part of a run's result. A
// check that needs what a step did not get fails by its own steps, and the
// record says here why.
const (
	conformanceJourney   = "CONF"
	conformanceBlueprint = "bp-agents-service-management"
	conformanceApp       = "agents-service-management"
	conformanceAlias     = "conformance-echo"
	conformanceNoRuntime = "NoAgentPlatform"
)

// conformanceChecks are the checks that call for, or look into, the
// Organization conformance.
var conformanceChecks = []string{aipG02ID, aipG03ID, aipG04ID, aipG05ID, aipG07ID, aipG08ID, aipG09ID, aipG11ID, aipG22ID,
	modelUsageID, prdG03ID, prdG04ID, prdG08ID}

// conformanceAgents are the agents the checks ask: the test agent of the agent
// runtime and the three of service management.
func conformanceAgents() []string { return append([]string{aipG07Agent}, aipG11Agents...) }

// conformanceFixture prepares the Organization conformance.
type conformanceFixture struct {
	kubectl kubectlFunc
	// runtime and agents are the longest waits of steps 2 and 4, every the
	// pause between two reads. An agent was Ready 9 to 19 seconds after it was
	// applied (docs/ledger/plan/spikes/AIP-030.md); the rest of its minutes is
	// for a node that fetches the archive of gVisor first.
	runtime, agents, every time.Duration
}

var conformancePrepare = conformanceFixture{kubectl: kube.Region.Run, runtime: 20 * time.Minute, agents: 5 * time.Minute, every: 10 * time.Second}

// conformanceOnce prepares the Organization conformance when check id needs
// it and the run has not prepared it yet. Only a run in the cloud has the
// console session the preparation writes with.
func (r *runner) conformanceOnce(ctx context.Context, cc *CheckContext, id string) {
	if r.conformancePrepared || cc.RunIn != RunInCloud || !slices.Contains(conformanceChecks, id) {
		return
	}
	r.conformancePrepared = true
	conformancePrepare.run(ctx, cc, checkRecorder{r: r, id: conformanceJourney})
}

func (f conformanceFixture) run(ctx context.Context, cc *CheckContext, rec StepRecorder) {
	step := func(n int, name string, fn func(ev Evidence) error) bool {
		return checkStep(rec, conformanceJourney, n, name, fn)
	}
	if !step(1, "the Organization "+aipG07Org+" exists and is done", func(ev Evidence) error {
		ev["organization"] = aipG07Org
		return EnsureOrganization(ctx, cc, aipG07Org)
	}) {
		return
	}
	if !step(2, "the Organization "+aipG07Org+" has its agent runtime", func(ev Evidence) error {
		return f.runtimeReady(ctx, cc, ev)
	}) {
		return
	}
	if !step(3, "the agents of service management are installed in "+aipG07Org, func(ev Evidence) error {
		created, err := conformanceInstall(ctx, cc)
		ev["application"], ev["created"] = aipG07Org+"/"+conformanceApp, created
		return err
	}) {
		return
	}
	step(4, "the Agents "+strings.Join(conformanceAgents(), ", ")+" of "+aipG07Org+" are Ready", func(ev Evidence) error {
		for _, agent := range conformanceAgents() {
			last, err := f.ready(ctx, cc, f.agents, "Ready", "", "-n", aipG07Org, "get", "agents.api.kagent.dev", agent)
			ev["ready_"+agent] = last
			if err != nil {
				return fmt.Errorf("the Agent %s/%s is not Ready: %w", aipG07Org, agent, err)
			}
		}
		return nil
	})
}

func (f conformanceFixture) runtimeReady(ctx context.Context, cc *CheckContext, ev Evidence) error {
	last, err := f.ready(ctx, cc, f.runtime, "AgentRuntimeReady", conformanceNoRuntime, "get", aipG04Orgs, aipG07Org)
	ev["agent_runtime"] = last
	if err != nil {
		return fmt.Errorf("the Organization %s has no agent runtime: %w", aipG07Org, err)
	}
	return nil
}

// ready waits until the object that get reads in the first region holds the
// condition of type kind with status True, and returns what it read last. The
// reason end, when it is not empty, ends the wait at once.
func (f conformanceFixture) ready(ctx context.Context, cc *CheckContext, wait time.Duration, kind, end string, get ...string) (string, error) {
	if len(cc.Regions) == 0 {
		return "", errors.New("the run has no region")
	}
	args := append(slices.Clone(get), "-o", `jsonpath={range .status.conditions[?(@.type=="`+kind+`")]}{.status}|{.reason}|{.message}{end}`)
	return poll(ctx, wait, f.every, func() (bool, string, error) {
		out, err := f.kubectl(cc.Regions[0], ctx, nil, args...)
		if err != nil {
			return false, strings.TrimSpace(err.Error()), nil
		}
		c := strings.SplitN(strings.TrimSpace(string(out)), "|", 3)
		if len(c) != 3 {
			return false, "there is no condition " + kind, nil
		}
		said := fmt.Sprintf("%s %s (%s): %s", kind, c[0], c[1], c[2])
		if end != "" && c[1] == end {
			return false, said, errors.New(said)
		}
		return c[0] == "True", said, nil
	})
}

// conformanceInstall installs the agents of service management in the
// Organization conformance unless the Application is there, waits until it is
// Ready and returns whether it was created now.
func conformanceInstall(ctx context.Context, cc *CheckContext) (bool, error) {
	if cc.Deploy == nil || cc.Deploy.ID == "" {
		return false, errors.New("the run names no deployment, so the Application cannot be read")
	}
	res, err := cc.API.Do(ctx, http.MethodGet, fixtureAppPath(cc, aipG07Org, conformanceApp), nil)
	switch {
	case err != nil:
		return false, err
	case res.Status == http.StatusOK:
		return false, fixtureAppReady(ctx, cc, aipG07Org, conformanceApp)
	case res.Status != http.StatusNotFound:
		return false, fmt.Errorf("GET of the Application %s/%s: HTTP %d (want 200 or 404): %s", aipG07Org, conformanceApp, res.Status, trunc(string(res.Body), 300))
	}
	return true, InstallBlueprint(ctx, cc, aipG07Org, conformanceBlueprint, conformanceApp, map[string]any{"modelAlias": conformanceAlias})
}
